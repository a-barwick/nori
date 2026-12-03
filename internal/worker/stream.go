package worker

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"sync"
	"time"

	"github.com/a-barwick/nori/internal/store"
	"github.com/a-barwick/nori/pkg/nori"
)

const (
	eventStreamBatchLimit   = 128
	eventStreamFallbackPoll = 100 * time.Millisecond
	ephemeralSubBufferSize  = 1024
	maxTrackedTurns         = 512
)

type streamSub struct {
	namespaceID    string
	agentID        string
	conversationID string
	ch             chan nori.Event
}

// StreamBroker fans out ephemeral in-memory streaming events (such as live
// token.delta chunks with Seq == 0) to active ReplayAndStream subscribers
// without persisting rows into nori_events.
type StreamBroker struct {
	mu         sync.RWMutex
	nextID     uint64
	subs       map[uint64]*streamSub
	subChanged chan struct{}
}

// NewStreamBroker constructs an empty in-memory StreamBroker.
func NewStreamBroker() *StreamBroker {
	return &StreamBroker{
		subs:       make(map[uint64]*streamSub),
		subChanged: make(chan struct{}),
	}
}

func (b *StreamBroker) notifySubChangeLocked() {
	if b.subChanged != nil {
		close(b.subChanged)
	}
	b.subChanged = make(chan struct{})
}

// WaitSubscribers blocks until at least minCount active subscribers are
// registered on b or ctx is cancelled.
func (b *StreamBroker) WaitSubscribers(ctx context.Context, minCount int) error {
	if b == nil || minCount <= 0 {
		return nil
	}
	for {
		b.mu.RLock()
		if len(b.subs) >= minCount {
			b.mu.RUnlock()
			return nil
		}
		ch := b.subChanged
		b.mu.RUnlock()
		select {
		case <-ctx.Done():
			return ctx.Err()
		case <-ch:
		}
	}
}

// Publish fans out ev (forcing Seq == 0) non-blockingly to every matching
// subscriber scoped by (NamespaceID, AgentID) and optional ConversationID.
func (b *StreamBroker) Publish(ev nori.Event) {
	if b == nil {
		return
	}
	ev.Seq = 0

	b.mu.RLock()
	defer b.mu.RUnlock()
	for _, sub := range b.subs {
		if sub.namespaceID != ev.NamespaceID || sub.agentID != ev.AgentID {
			continue
		}
		if sub.conversationID != "" && ev.ConversationID != "" && sub.conversationID != ev.ConversationID {
			continue
		}
		select {
		case sub.ch <- ev:
		default:
			// Drop ephemeral token deltas for stalled consumers rather than blocking the model stream.
		}
	}
}

// Subscribe registers an ephemeral event channel scoped to (scope.NamespaceID,
// scope.AgentID) and optional conversationID. Callers must invoke the returned
// unsubscribe function when finished.
func (b *StreamBroker) Subscribe(scope nori.Scope, conversationID string) (<-chan nori.Event, func()) {
	if b == nil {
		return nil, func() {}
	}
	ch := make(chan nori.Event, ephemeralSubBufferSize)
	sub := &streamSub{
		namespaceID:    scope.NamespaceID,
		agentID:        scope.AgentID,
		conversationID: conversationID,
		ch:             ch,
	}
	b.mu.Lock()
	b.nextID++
	id := b.nextID
	b.subs[id] = sub
	b.notifySubChangeLocked()
	b.mu.Unlock()

	var once sync.Once
	unsub := func() {
		once.Do(func() {
			b.mu.Lock()
			delete(b.subs, id)
			b.notifySubChangeLocked()
			b.mu.Unlock()
		})
	}
	return ch, unsub
}

// EventStream replays committed nori_events rows and streams live cross-process
// updates via Store.SubscribeEvents and RLS-scoped ListEventsSince queries,
// merged with live in-memory ephemeral events (Seq == 0) from StreamBroker.
type EventStream struct {
	store  store.Store
	mu     sync.RWMutex
	broker *StreamBroker
}

// NewEventStream constructs an EventStream backed by st.
func NewEventStream(st store.Store) *EventStream {
	return &EventStream{store: st}
}

// NewEventStreamWithBroker constructs an EventStream backed by st and an
// in-memory StreamBroker for ephemeral token.delta delivery.
func NewEventStreamWithBroker(st store.Store, broker *StreamBroker) *EventStream {
	return &EventStream{
		store:  st,
		broker: broker,
	}
}

// SetBroker attaches or replaces the in-memory StreamBroker on es.
func (es *EventStream) SetBroker(broker *StreamBroker) {
	if es == nil {
		return
	}
	es.mu.Lock()
	es.broker = broker
	es.mu.Unlock()
}

func (es *EventStream) getBroker() *StreamBroker {
	if es == nil {
		return nil
	}
	es.mu.RLock()
	b := es.broker
	es.mu.RUnlock()
	return b
}

// ReplayAndStream subscribes to lightweight event notifications BEFORE reading
// the committed snapshot so zero events are missed across the replay-to-live
// boundary. Events are delivered to onEvent in strictly ascending Seq order
// with deduplication starting after lastEventID.
func (es *EventStream) ReplayAndStream(
	ctx context.Context,
	scope nori.Scope,
	conversationID string,
	lastEventID int64,
	onEvent func(nori.Event) error,
) error {
	if es == nil || es.store == nil {
		return errors.New("worker: event stream store is nil")
	}
	if err := scope.Validate(); err != nil {
		return err
	}
	if conversationID != "" && !nori.ValidID(conversationID) {
		return fmt.Errorf("%w: conversation_id %q", nori.ErrInvalidID, conversationID)
	}
	if onEvent == nil {
		return errors.New("worker: event callback is nil")
	}

	convAuthCache := make(map[string]bool)
	if !scope.IsAdmin && conversationID != "" {
		if err := es.store.WithTx(ctx, scope, func(tx store.Tx) error {
			allowed, found, txErr := checkConversationAccessTx(ctx, tx, scope, conversationID)
			if txErr != nil {
				return txErr
			}
			if found {
				convAuthCache[conversationID] = allowed
				if !allowed {
					return nori.ErrUnauthorized
				}
			}
			return nil
		}); err != nil {
			return err
		}
	}

	// Subscribe BEFORE replaying so no event committed concurrently can fall
	// through the gap between snapshot replay and live streaming.
	notifyCh, err := es.store.SubscribeEvents(ctx)
	if err != nil {
		return err
	}

	var ephemeralCh <-chan nori.Event
	if broker := es.getBroker(); broker != nil {
		var unsub func()
		ephemeralCh, unsub = broker.Subscribe(scope, conversationID)
		defer unsub()
	}

	allowConversation := func(convID string) (bool, error) {
		if scope.IsAdmin {
			return true, nil
		}
		if convID == "" {
			return false, nil
		}
		if allowed, cached := convAuthCache[convID]; cached {
			return allowed, nil
		}
		// Fail CLOSED when conversation row is not found (Postgres RLS hides
		// another actor's private conversation record as not-found). Do not
		// cache not-found so conversations created later remain streamable.
		allowed := false
		err := es.store.WithTx(ctx, scope, func(tx store.Tx) error {
			ok, found, txErr := checkConversationAccessTx(ctx, tx, scope, convID)
			if txErr != nil {
				return txErr
			}
			if found {
				convAuthCache[convID] = ok
				allowed = ok
			}
			return nil
		})
		return allowed, err
	}

	completedTurns := make(map[string]bool)
	markTurnSettled := func(turnID string) {
		if turnID == "" {
			return
		}
		if len(completedTurns) >= maxTrackedTurns {
			clear(completedTurns)
		}
		completedTurns[turnID] = true
	}

	deliverEphemeral := func(ev nori.Event) error {
		if ev.NamespaceID != scope.NamespaceID || ev.AgentID != scope.AgentID {
			return nil
		}
		if conversationID != "" && ev.ConversationID != "" && ev.ConversationID != conversationID {
			return nil
		}
		if ev.Kind == "token.delta" && ev.TurnID != "" && completedTurns[ev.TurnID] {
			return nil
		}
		allowed, authErr := allowConversation(ev.ConversationID)
		if authErr != nil {
			return authErr
		}
		if !allowed {
			if conversationID != "" {
				return nori.ErrUnauthorized
			}
			return nil
		}
		ev.Seq = 0
		return onEvent(ev)
	}

	drainEphemeralPending := func() error {
		if ephemeralCh == nil {
			return nil
		}
		for {
			select {
			case ev, ok := <-ephemeralCh:
				if !ok {
					ephemeralCh = nil
					return nil
				}
				if err := deliverEphemeral(ev); err != nil {
					return err
				}
			default:
				return nil
			}
		}
	}

	cursor := lastEventID
	if cursor < 0 {
		cursor = 0
	}

	drain := func() error {
		for {
			if err := ctx.Err(); err != nil {
				return err
			}
			var batch []nori.Event
			var filtered []nori.Event
			if err := es.store.WithTx(ctx, scope, func(tx store.Tx) error {
				var txErr error
				batch, txErr = tx.ListEventsSince(ctx, conversationID, cursor, eventStreamBatchLimit)
				if txErr != nil {
					return txErr
				}
				if scope.IsAdmin {
					filtered = batch
					return nil
				}
				filtered = make([]nori.Event, 0, len(batch))
				for _, ev := range batch {
					if ev.ConversationID == "" {
						filtered = append(filtered, ev)
						continue
					}
					allowed, cached := convAuthCache[ev.ConversationID]
					if !cached {
						var found bool
						allowed, found, txErr = checkConversationAccessTx(ctx, tx, scope, ev.ConversationID)
						if txErr != nil {
							return txErr
						}
						if found {
							convAuthCache[ev.ConversationID] = allowed
						} else {
							allowed = true
						}
					}
					if !allowed {
						if conversationID != "" {
							return nori.ErrUnauthorized
						}
						continue
					}
					filtered = append(filtered, ev)
				}
				return nil
			}); err != nil {
				return err
			}
			if len(batch) > 0 {
				maxSeq := batch[len(batch)-1].Seq
				for _, ev := range filtered {
					if ev.Seq <= cursor {
						continue
					}
					cursor = ev.Seq
					if err := onEvent(ev); err != nil {
						return err
					}
					if ev.TurnID != "" && (ev.Kind == "turn.completed" || ev.Kind == "turn.failed" || ev.Kind == "turn.cancelled") {
						markTurnSettled(ev.TurnID)
					}
				}
				if maxSeq > cursor {
					cursor = maxSeq
				}
			}
			if len(batch) < eventStreamBatchLimit {
				return nil
			}
		}
	}

	// Initial replay of committed events since lastEventID.
	if err := drain(); err != nil {
		return err
	}

	ticker := time.NewTicker(eventStreamFallbackPoll)
	defer ticker.Stop()

	for {
		select {
		case <-ctx.Done():
			return ctx.Err()
		case ev, ok := <-ephemeralCh:
			if !ok {
				ephemeralCh = nil
				continue
			}
			if err := deliverEphemeral(ev); err != nil {
				return err
			}
		case notif, ok := <-notifyCh:
			if err := drainEphemeralPending(); err != nil {
				return err
			}
			if !ok {
				if ctx.Err() != nil {
					return ctx.Err()
				}
				if err := drain(); err != nil {
					return err
				}
				return nil
			}
			if notif.NamespaceID != scope.NamespaceID || notif.AgentID != scope.AgentID {
				continue
			}
			if conversationID != "" && notif.ConversationID != "" && notif.ConversationID != conversationID {
				continue
			}
			if notif.Seq > 0 && notif.Seq <= cursor {
				continue
			}
			if err := drain(); err != nil {
				return err
			}
		case <-ticker.C:
			if err := drainEphemeralPending(); err != nil {
				return err
			}
			if err := drain(); err != nil {
				return err
			}
		}
	}
}

func checkConversationAccessTx(ctx context.Context, tx store.Tx, scope nori.Scope, conversationID string) (allowed bool, found bool, err error) {
	rec, err := tx.GetRecord(ctx, store.KindConversation, conversationID)
	if err != nil {
		if errors.Is(err, nori.ErrNotFound) {
			return false, false, nil
		}
		return false, false, err
	}
	var conv nori.Conversation
	if err := json.Unmarshal(rec.Payload, &conv); err != nil {
		return false, true, fmt.Errorf("worker: decode conversation %q: %w", conversationID, err)
	}
	return canAccessConversation(scope, conv), true, nil
}

func canAccessConversation(scope nori.Scope, conv nori.Conversation) bool {
	if scope.IsAdmin {
		return true
	}
	if conv.Audience == nori.AudiencePrivate {
		if scope.Audience == nori.AudienceShared {
			return false
		}
		if conv.OwnerActorID == "" || scope.ActorID == "" || scope.ActorID != conv.OwnerActorID {
			return false
		}
	}
	return true
}
