package worker

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"time"

	"github.com/a-barwick/nori/internal/store"
	"github.com/a-barwick/nori/pkg/nori"
)

const (
	eventStreamBatchLimit   = 128
	eventStreamFallbackPoll = 100 * time.Millisecond
)

// EventStream replays committed nori_events rows and streams live cross-process
// updates via Store.SubscribeEvents and RLS-scoped ListEventsSince queries.
type EventStream struct {
	store store.Store
}

// NewEventStream constructs an EventStream backed by st.
func NewEventStream(st store.Store) *EventStream {
	return &EventStream{store: st}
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
		case notif, ok := <-notifyCh:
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
			return true, false, nil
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
		if conv.OwnerActorID != "" && scope.ActorID != conv.OwnerActorID {
			return false
		}
	}
	return true
}
