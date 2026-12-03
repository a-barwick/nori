package memstore

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"sort"
	"strings"
	"sync"
	"time"

	"github.com/a-barwick/nori/internal/store"
	"github.com/a-barwick/nori/pkg/nori"
)

const (
	defaultLeaseTTL      = 30 * time.Second
	eventChannelCapacity = 256
)

var (
	// ErrClosed is returned when an operation is attempted on a closed Store.
	ErrClosed = errors.New("memstore: store closed")

	_ store.Store = (*Store)(nil)
	_ store.Tx    = (*memTx)(nil)
)

type recordKey struct {
	namespaceID string
	agentID     string
	kind        string
	key         string
}

type laneKey struct {
	namespaceID string
	agentID     string
	laneKey     string
}

type outboxKey struct {
	namespaceID string
	agentID     string
	id          string
}

type eventKey struct {
	namespaceID string
	agentID     string
	id          string
}

type usageKey struct {
	namespaceID string
	agentID     string
	id          string
}

type quotaBucketKey struct {
	namespaceID  string
	windowBucket string
}

type quotaReservationKey struct {
	namespaceID   string
	reservationID string
}

type storedQuotaReservation struct {
	ID             string
	NamespaceID    string
	AgentID        string
	WindowBucket   string
	ReservedUSD    float64
	ReservedTokens int64
	ReservedCalls  int64
	Settled        bool
	ActualUSD      float64
	ActualTokens   int64
	Success        bool
	CreatedAt      time.Time
	SettledAt      *time.Time
}

type state struct {
	records           map[recordKey]store.Record
	leases            map[laneKey]nori.Lease
	wakes             map[laneKey]store.WakeRecord
	outbox            map[outboxKey]nori.OutboxEvent
	events            map[eventKey]nori.Event
	usage             map[usageKey]nori.UsageRecord
	quotaBuckets      map[quotaBucketKey]store.QuotaBucketState
	quotaReservations map[quotaReservationKey]storedQuotaReservation

	nextEventSeq int64
	nextTokenSeq uint64
}

func newState() *state {
	return &state{
		records:           make(map[recordKey]store.Record),
		leases:            make(map[laneKey]nori.Lease),
		wakes:             make(map[laneKey]store.WakeRecord),
		outbox:            make(map[outboxKey]nori.OutboxEvent),
		events:            make(map[eventKey]nori.Event),
		usage:             make(map[usageKey]nori.UsageRecord),
		quotaBuckets:      make(map[quotaBucketKey]store.QuotaBucketState),
		quotaReservations: make(map[quotaReservationKey]storedQuotaReservation),
	}
}

func (st *state) clone() *state {
	cp := &state{
		records:           make(map[recordKey]store.Record, len(st.records)),
		leases:            make(map[laneKey]nori.Lease, len(st.leases)),
		wakes:             make(map[laneKey]store.WakeRecord, len(st.wakes)),
		outbox:            make(map[outboxKey]nori.OutboxEvent, len(st.outbox)),
		events:            make(map[eventKey]nori.Event, len(st.events)),
		usage:             make(map[usageKey]nori.UsageRecord, len(st.usage)),
		quotaBuckets:      make(map[quotaBucketKey]store.QuotaBucketState, len(st.quotaBuckets)),
		quotaReservations: make(map[quotaReservationKey]storedQuotaReservation, len(st.quotaReservations)),
		nextEventSeq:      st.nextEventSeq,
		nextTokenSeq:      st.nextTokenSeq,
	}
	for k, v := range st.records {
		cp.records[k] = cloneRecord(v)
	}
	for k, v := range st.leases {
		cp.leases[k] = v
	}
	for k, v := range st.wakes {
		cp.wakes[k] = v
	}
	for k, v := range st.outbox {
		cp.outbox[k] = cloneOutboxEvent(v)
	}
	for k, v := range st.events {
		cp.events[k] = cloneEvent(v)
	}
	for k, v := range st.usage {
		cp.usage[k] = v
	}
	for k, v := range st.quotaBuckets {
		cp.quotaBuckets[k] = v
	}
	for k, v := range st.quotaReservations {
		cp.quotaReservations[k] = cloneQuotaReservation(v)
	}
	return cp
}

// Store is a thread-safe, deterministic in-memory reference implementation of
// store.Store with full transaction rollback and Postgres 18 RLS parity.
type Store struct {
	mu     sync.RWMutex
	data   *state
	idGen  func() string
	closed bool

	subMu     sync.RWMutex
	subClosed bool
	subs      map[uint64]chan store.EventNotification
	nextSubID uint64
	closeCh   chan struct{}
	closeOnce sync.Once
}

// New constructs an empty in-memory Store.
func New() *Store {
	return &Store{
		data:    newState(),
		subs:    make(map[uint64]chan store.EventNotification),
		closeCh: make(chan struct{}),
	}
}

// SetIDGenerator installs an optional deterministic token generator used for
// lease tokens. Passing nil restores the default deterministic monotonic sequence.
func (s *Store) SetIDGenerator(fn func() string) {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.idGen = fn
}

// Clone returns a thread-safe deep copy of all persisted state in the Store.
// The cloned store starts with an independent empty subscriber set.
func (s *Store) Clone() *Store {
	s.mu.RLock()
	defer s.mu.RUnlock()
	return &Store{
		data:    s.data.clone(),
		idGen:   s.idGen,
		subs:    make(map[uint64]chan store.EventNotification),
		closeCh: make(chan struct{}),
	}
}

// WithTx executes fn atomically on a snapshot working copy scoped strictly to
// scope. Returning any error rolls back all mutations and suppresses event
// notifications.
func (s *Store) WithTx(ctx context.Context, scope nori.Scope, fn func(tx store.Tx) error) error {
	if err := ctx.Err(); err != nil {
		return err
	}
	if err := scope.Validate(); err != nil {
		return err
	}

	s.mu.Lock()
	locked := true
	defer func() {
		if locked {
			s.mu.Unlock()
		}
	}()

	if s.closed {
		return ErrClosed
	}

	work := s.data.clone()
	tx := &memTx{
		idGen: s.idGen,
		scope: scope,
		data:  work,
	}

	err := func() error {
		defer func() {
			tx.closed = true
		}()
		return fn(tx)
	}()

	if err != nil {
		return err
	}
	if ctxErr := ctx.Err(); ctxErr != nil {
		return ctxErr
	}

	s.data = work
	pending := tx.pendingEvents
	locked = false
	s.mu.Unlock()

	s.publish(pending)
	return nil
}

// ClaimDueWake atomically claims the earliest due wake across all namespaces
// whose lane has no active unexpired lease at now.
func (s *Store) ClaimDueWake(ctx context.Context, now time.Time, workerID string, leaseTTL time.Duration) (nori.WakeClaim, bool, error) {
	if err := ctx.Err(); err != nil {
		return nori.WakeClaim{}, false, err
	}
	if strings.TrimSpace(workerID) == "" {
		return nori.WakeClaim{}, false, fmt.Errorf("%w: worker_id is required", nori.ErrInvalidID)
	}
	if leaseTTL <= 0 {
		leaseTTL = defaultLeaseTTL
	}
	nowUTC := now.UTC()

	s.mu.Lock()
	defer s.mu.Unlock()
	if s.closed {
		return nori.WakeClaim{}, false, ErrClosed
	}

	var candidates []store.WakeRecord
	for k, w := range s.data.wakes {
		if w.DueAt.After(nowUTC) {
			continue
		}
		if lease, hasLease := s.data.leases[k]; hasLease && lease.ExpiresAt.After(nowUTC) {
			continue
		}
		candidates = append(candidates, w)
	}
	if len(candidates) == 0 {
		return nori.WakeClaim{}, false, nil
	}

	sort.Slice(candidates, func(i, j int) bool {
		a, b := candidates[i], candidates[j]
		if !a.DueAt.Equal(b.DueAt) {
			return a.DueAt.Before(b.DueAt)
		}
		if a.NamespaceID != b.NamespaceID {
			return a.NamespaceID < b.NamespaceID
		}
		if a.AgentID != b.AgentID {
			return a.AgentID < b.AgentID
		}
		return a.LaneKey < b.LaneKey
	})

	chosen := candidates[0]
	k := laneKey{
		namespaceID: chosen.NamespaceID,
		agentID:     chosen.AgentID,
		laneKey:     chosen.LaneKey,
	}

	token := nextToken(s.idGen, s.data)
	expiresAt := nowUTC.Add(leaseTTL)

	s.data.leases[k] = nori.Lease{
		NamespaceID: chosen.NamespaceID,
		AgentID:     chosen.AgentID,
		LaneKey:     chosen.LaneKey,
		Token:       token,
		WorkerID:    workerID,
		ExpiresAt:   expiresAt,
		UpdatedAt:   nowUTC,
	}

	chosen.DueAt = expiresAt
	chosen.UpdatedAt = nowUTC
	s.data.wakes[k] = chosen

	return nori.WakeClaim{
		NamespaceID: chosen.NamespaceID,
		AgentID:     chosen.AgentID,
		LaneKey:     chosen.LaneKey,
		LeaseToken:  token,
	}, true, nil
}

// SubscribeEvents returns a channel receiving lightweight event notifications
// after the enclosing WithTx commits. The channel closes when ctx is cancelled
// or Store.Close is called.
func (s *Store) SubscribeEvents(ctx context.Context) (<-chan store.EventNotification, error) {
	if err := ctx.Err(); err != nil {
		return nil, err
	}

	s.subMu.Lock()
	if s.subClosed {
		s.subMu.Unlock()
		return nil, ErrClosed
	}
	ch := make(chan store.EventNotification, eventChannelCapacity)
	id := s.nextSubID
	s.nextSubID++
	s.subs[id] = ch
	s.subMu.Unlock()

	go func() {
		select {
		case <-ctx.Done():
		case <-s.closeCh:
		}
		s.subMu.Lock()
		if c, ok := s.subs[id]; ok {
			delete(s.subs, id)
			close(c)
		}
		s.subMu.Unlock()
	}()

	return ch, nil
}

// DeleteNamespace deletes all persisted state across all tables for
// scope.NamespaceID. Requires scope.IsAdmin == true.
func (s *Store) DeleteNamespace(ctx context.Context, scope nori.Scope) error {
	if err := ctx.Err(); err != nil {
		return err
	}
	if err := scope.Validate(); err != nil {
		return err
	}
	if !scope.IsAdmin {
		return nori.ErrUnauthorized
	}

	s.mu.Lock()
	defer s.mu.Unlock()
	if s.closed {
		return ErrClosed
	}

	ns := scope.NamespaceID
	for k := range s.data.records {
		if k.namespaceID == ns {
			delete(s.data.records, k)
		}
	}
	for k := range s.data.leases {
		if k.namespaceID == ns {
			delete(s.data.leases, k)
		}
	}
	for k := range s.data.wakes {
		if k.namespaceID == ns {
			delete(s.data.wakes, k)
		}
	}
	for k := range s.data.outbox {
		if k.namespaceID == ns {
			delete(s.data.outbox, k)
		}
	}
	for k := range s.data.events {
		if k.namespaceID == ns {
			delete(s.data.events, k)
		}
	}
	for k := range s.data.usage {
		if k.namespaceID == ns {
			delete(s.data.usage, k)
		}
	}
	for k := range s.data.quotaBuckets {
		if k.namespaceID == ns {
			delete(s.data.quotaBuckets, k)
		}
	}
	for k := range s.data.quotaReservations {
		if k.namespaceID == ns {
			delete(s.data.quotaReservations, k)
		}
	}

	return nil
}

// ResetNamespaceData deletes records, leases, wakes, outbox entries, and events
// for scope.NamespaceID while strictly preserving usage ledger rows, quota
// buckets, and quota reservations. Requires scope.IsAdmin == true.
func (s *Store) ResetNamespaceData(ctx context.Context, scope nori.Scope) error {
	if err := ctx.Err(); err != nil {
		return err
	}
	if err := scope.Validate(); err != nil {
		return err
	}
	if !scope.IsAdmin {
		return nori.ErrUnauthorized
	}

	s.mu.Lock()
	defer s.mu.Unlock()
	if s.closed {
		return ErrClosed
	}

	ns := scope.NamespaceID
	for k := range s.data.records {
		if k.namespaceID == ns {
			delete(s.data.records, k)
		}
	}
	for k := range s.data.leases {
		if k.namespaceID == ns {
			delete(s.data.leases, k)
		}
	}
	for k := range s.data.wakes {
		if k.namespaceID == ns {
			delete(s.data.wakes, k)
		}
	}
	for k := range s.data.outbox {
		if k.namespaceID == ns {
			delete(s.data.outbox, k)
		}
	}
	for k := range s.data.events {
		if k.namespaceID == ns {
			delete(s.data.events, k)
		}
	}

	return nil
}

// Close shuts down the store and closes all active event subscriber channels.
func (s *Store) Close() error {
	s.mu.Lock()
	s.closed = true
	s.mu.Unlock()

	s.subMu.Lock()
	s.subClosed = true
	s.closeOnce.Do(func() {
		close(s.closeCh)
	})
	for id, ch := range s.subs {
		delete(s.subs, id)
		close(ch)
	}
	s.subMu.Unlock()

	return nil
}

func (s *Store) publish(notifs []store.EventNotification) {
	if len(notifs) == 0 {
		return
	}
	s.subMu.RLock()
	defer s.subMu.RUnlock()
	for _, n := range notifs {
		for _, ch := range s.subs {
			select {
			case ch <- n:
			default:
			}
		}
	}
}

func nextToken(idGen func() string, st *state) string {
	if idGen != nil {
		if tok := idGen(); tok != "" {
			return tok
		}
	}
	st.nextTokenSeq++
	return fmt.Sprintf("lease_%016d", st.nextTokenSeq)
}

func normalizeJSON(raw json.RawMessage) json.RawMessage {
	if len(raw) == 0 {
		return json.RawMessage(`{}`)
	}
	var buf bytes.Buffer
	if err := json.Compact(&buf, raw); err == nil {
		return json.RawMessage(buf.Bytes())
	}
	cp := make(json.RawMessage, len(raw))
	copy(cp, raw)
	return cp
}

func cloneRawMessage(b json.RawMessage) json.RawMessage {
	if len(b) == 0 {
		return nil
	}
	cp := make(json.RawMessage, len(b))
	copy(cp, b)
	return cp
}

func cloneTimePtr(t *time.Time) *time.Time {
	if t == nil {
		return nil
	}
	v := t.UTC()
	return &v
}

func cloneRecord(r store.Record) store.Record {
	r.Payload = cloneRawMessage(r.Payload)
	return r
}

func cloneOutboxEvent(e nori.OutboxEvent) nori.OutboxEvent {
	e.Payload = cloneRawMessage(e.Payload)
	e.DeliveredAt = cloneTimePtr(e.DeliveredAt)
	return e
}

func cloneEvent(e nori.Event) nori.Event {
	e.Payload = cloneRawMessage(e.Payload)
	return e
}

func cloneQuotaReservation(r storedQuotaReservation) storedQuotaReservation {
	r.SettledAt = cloneTimePtr(r.SettledAt)
	return r
}
