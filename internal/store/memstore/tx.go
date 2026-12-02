package memstore

import (
	"context"
	"errors"
	"fmt"
	"sort"
	"strings"
	"time"
	"unicode/utf8"

	"github.com/a-barwick/nori/internal/store"
	"github.com/a-barwick/nori/pkg/nori"
)

const quotaFloatEpsilon = 1e-9

var errTxClosed = errors.New("memstore: transaction already closed")

type memTx struct {
	idGen         func() string
	scope         nori.Scope
	data          *state
	pendingEvents []store.EventNotification
	closed        bool
}

func (t *memTx) checkOpen(ctx context.Context) error {
	if t.closed {
		return errTxClosed
	}
	return ctx.Err()
}

func canReadRecord(scope nori.Scope, rec store.Record) bool {
	if rec.NamespaceID != scope.NamespaceID || rec.AgentID != scope.AgentID {
		return false
	}
	switch rec.Visibility {
	case nori.VisibilityAgentShared:
		return true
	case nori.VisibilityActorPrivate:
		if scope.IsAdmin {
			return true
		}
		return scope.ActorID != "" &&
			rec.SourceActorID == scope.ActorID &&
			scope.EffectiveAudience() != nori.AudienceShared
	default:
		return false
	}
}

func canWriteRecord(scope nori.Scope, rec store.Record) bool {
	if rec.NamespaceID != scope.NamespaceID || rec.AgentID != scope.AgentID {
		return false
	}
	switch rec.Visibility {
	case nori.VisibilityAgentShared:
		return true
	case nori.VisibilityActorPrivate:
		if scope.IsAdmin {
			return true
		}
		return scope.ActorID != "" &&
			rec.SourceActorID == scope.ActorID &&
			scope.EffectiveAudience() != nori.AudienceShared
	default:
		return false
	}
}

func normalizeUTC(ts time.Time) time.Time {
	if ts.IsZero() {
		return time.Time{}
	}
	return ts.UTC()
}

// --- Records ---

func (t *memTx) GetRecord(ctx context.Context, kind, key string) (store.Record, error) {
	if err := t.checkOpen(ctx); err != nil {
		return store.Record{}, err
	}
	if kind == "" || key == "" {
		return store.Record{}, fmt.Errorf("%w: kind and key are required", nori.ErrInvalidID)
	}
	rk := recordKey{
		namespaceID: t.scope.NamespaceID,
		agentID:     t.scope.AgentID,
		kind:        kind,
		key:         key,
	}
	rec, ok := t.data.records[rk]
	if !ok || !canReadRecord(t.scope, rec) {
		return store.Record{}, nori.ErrNotFound
	}
	return cloneRecord(rec), nil
}

func (t *memTx) PutRecord(ctx context.Context, rec store.Record, opts store.PutRecordOpts) (store.Record, error) {
	if err := t.checkOpen(ctx); err != nil {
		return store.Record{}, err
	}
	if rec.Kind == "" || rec.Key == "" {
		return store.Record{}, fmt.Errorf("%w: record kind and key are required", nori.ErrInvalidID)
	}
	if utf8.RuneCountInString(rec.Kind) > nori.MaxIDLength {
		return store.Record{}, fmt.Errorf("%w: kind %q exceeds max length", nori.ErrInvalidID, rec.Kind)
	}
	if rec.NamespaceID != "" && rec.NamespaceID != t.scope.NamespaceID {
		return store.Record{}, nori.ErrUnauthorized
	}
	if rec.AgentID != "" && rec.AgentID != t.scope.AgentID {
		return store.Record{}, nori.ErrUnauthorized
	}
	rec.NamespaceID = t.scope.NamespaceID
	rec.AgentID = t.scope.AgentID

	if rec.Visibility == "" {
		rec.Visibility = nori.VisibilityAgentShared
	}
	if !rec.Visibility.Valid() {
		return store.Record{}, fmt.Errorf("%w: visibility %q", nori.ErrInvalidID, rec.Visibility)
	}
	if rec.SourceActorID != "" && !nori.ValidID(rec.SourceActorID) {
		return store.Record{}, fmt.Errorf("%w: source_actor_id %q", nori.ErrInvalidID, rec.SourceActorID)
	}
	if !canWriteRecord(t.scope, rec) {
		return store.Record{}, nori.ErrUnauthorized
	}

	rk := recordKey{
		namespaceID: rec.NamespaceID,
		agentID:     rec.AgentID,
		kind:        rec.Kind,
		key:         rec.Key,
	}

	existing, exists := t.data.records[rk]
	if exists {
		if !canReadRecord(t.scope, existing) {
			if opts.CreateOnly || opts.ExpectedRevision > 0 {
				return store.Record{}, nori.ErrConflict
			}
			return store.Record{}, nori.ErrUnauthorized
		}
		if opts.CreateOnly {
			return store.Record{}, nori.ErrConflict
		}
		if opts.ExpectedRevision > 0 && existing.Revision != opts.ExpectedRevision {
			return store.Record{}, nori.ErrConflict
		}
		rec.Revision = existing.Revision + 1
		if !existing.CreatedAt.IsZero() {
			rec.CreatedAt = existing.CreatedAt
		} else {
			rec.CreatedAt = normalizeUTC(rec.CreatedAt)
		}
		rec.UpdatedAt = normalizeUTC(rec.UpdatedAt)
		if rec.UpdatedAt.IsZero() {
			if !rec.CreatedAt.IsZero() {
				rec.UpdatedAt = rec.CreatedAt
			} else {
				rec.UpdatedAt = existing.UpdatedAt
			}
		}
	} else {
		if opts.ExpectedRevision > 0 {
			return store.Record{}, nori.ErrConflict
		}
		rec.Revision = 1
		rec.CreatedAt = normalizeUTC(rec.CreatedAt)
		rec.UpdatedAt = normalizeUTC(rec.UpdatedAt)
		if rec.UpdatedAt.IsZero() && !rec.CreatedAt.IsZero() {
			rec.UpdatedAt = rec.CreatedAt
		} else if rec.CreatedAt.IsZero() && !rec.UpdatedAt.IsZero() {
			rec.CreatedAt = rec.UpdatedAt
		}
	}

	rec.Payload = normalizeJSON(rec.Payload)

	t.data.records[rk] = cloneRecord(rec)
	return cloneRecord(rec), nil
}

func (t *memTx) DeleteRecord(ctx context.Context, kind, key string, expectedRevision int64) error {
	if err := t.checkOpen(ctx); err != nil {
		return err
	}
	if kind == "" || key == "" {
		return fmt.Errorf("%w: kind and key are required", nori.ErrInvalidID)
	}
	rk := recordKey{
		namespaceID: t.scope.NamespaceID,
		agentID:     t.scope.AgentID,
		kind:        kind,
		key:         key,
	}
	existing, ok := t.data.records[rk]
	if !ok || !canReadRecord(t.scope, existing) {
		return nori.ErrNotFound
	}
	if expectedRevision > 0 && existing.Revision != expectedRevision {
		return nori.ErrConflict
	}
	delete(t.data.records, rk)
	return nil
}

func (t *memTx) ListRecords(ctx context.Context, opts store.ListRecordsOpts) ([]store.Record, error) {
	if err := t.checkOpen(ctx); err != nil {
		return nil, err
	}
	var out []store.Record
	for _, rec := range t.data.records {
		if !canReadRecord(t.scope, rec) {
			continue
		}
		if opts.Kind != "" && rec.Kind != opts.Kind {
			continue
		}
		if opts.KeyPrefix != "" && !strings.HasPrefix(rec.Key, opts.KeyPrefix) {
			continue
		}
		if opts.AfterKey != "" && rec.Key <= opts.AfterKey {
			continue
		}
		out = append(out, cloneRecord(rec))
	}
	sort.Slice(out, func(i, j int) bool {
		if out[i].Key != out[j].Key {
			return out[i].Key < out[j].Key
		}
		return out[i].Kind < out[j].Kind
	})
	if opts.Limit > 0 && len(out) > opts.Limit {
		out = out[:opts.Limit]
	}
	return out, nil
}

// --- Leases and wakes ---

func (t *memTx) AcquireLease(ctx context.Context, lk, workerID string, now time.Time, ttl time.Duration) (nori.Lease, error) {
	if err := t.checkOpen(ctx); err != nil {
		return nori.Lease{}, err
	}
	if !nori.ValidLaneKey(lk) {
		return nori.Lease{}, fmt.Errorf("%w: lane_key %q", nori.ErrInvalidID, lk)
	}
	if strings.TrimSpace(workerID) == "" {
		return nori.Lease{}, fmt.Errorf("%w: worker_id is required", nori.ErrInvalidID)
	}
	if ttl <= 0 {
		ttl = defaultLeaseTTL
	}
	nowUTC := now.UTC()

	k := laneKey{
		namespaceID: t.scope.NamespaceID,
		agentID:     t.scope.AgentID,
		laneKey:     lk,
	}
	if existing, ok := t.data.leases[k]; ok && existing.ExpiresAt.After(nowUTC) {
		return nori.Lease{}, nori.ErrLeaseHeld
	}

	lease := nori.Lease{
		NamespaceID: t.scope.NamespaceID,
		AgentID:     t.scope.AgentID,
		LaneKey:     lk,
		Token:       nextToken(t.idGen, t.data),
		WorkerID:    workerID,
		ExpiresAt:   nowUTC.Add(ttl),
		UpdatedAt:   nowUTC,
	}
	t.data.leases[k] = lease
	return lease, nil
}

func (t *memTx) RenewLease(ctx context.Context, lk, token string, now time.Time, ttl time.Duration) (nori.Lease, error) {
	if err := t.checkOpen(ctx); err != nil {
		return nori.Lease{}, err
	}
	if !nori.ValidLaneKey(lk) || token == "" {
		return nori.Lease{}, nori.ErrLeaseLost
	}
	if ttl <= 0 {
		ttl = defaultLeaseTTL
	}
	nowUTC := now.UTC()

	k := laneKey{
		namespaceID: t.scope.NamespaceID,
		agentID:     t.scope.AgentID,
		laneKey:     lk,
	}
	existing, ok := t.data.leases[k]
	if !ok || existing.Token != token || !existing.ExpiresAt.After(nowUTC) {
		return nori.Lease{}, nori.ErrLeaseLost
	}

	newExpiresAt := nowUTC.Add(ttl)
	existing.ExpiresAt = newExpiresAt
	existing.UpdatedAt = nowUTC
	t.data.leases[k] = existing

	if wake, hasWake := t.data.wakes[k]; hasWake {
		if newExpiresAt.After(wake.DueAt) {
			wake.DueAt = newExpiresAt
		}
		wake.UpdatedAt = nowUTC
		t.data.wakes[k] = wake
	}

	return existing, nil
}

func (t *memTx) VerifyLease(ctx context.Context, lk, token string, now time.Time) (nori.Lease, error) {
	if err := t.checkOpen(ctx); err != nil {
		return nori.Lease{}, err
	}
	if !nori.ValidLaneKey(lk) || token == "" {
		return nori.Lease{}, nori.ErrLeaseLost
	}
	nowUTC := now.UTC()

	k := laneKey{
		namespaceID: t.scope.NamespaceID,
		agentID:     t.scope.AgentID,
		laneKey:     lk,
	}
	existing, ok := t.data.leases[k]
	if !ok || existing.Token != token || !existing.ExpiresAt.After(nowUTC) {
		return nori.Lease{}, nori.ErrLeaseLost
	}
	return existing, nil
}

func (t *memTx) ReleaseLease(ctx context.Context, lk, token string) error {
	if err := t.checkOpen(ctx); err != nil {
		return err
	}
	if !nori.ValidLaneKey(lk) || token == "" {
		return nori.ErrLeaseLost
	}
	k := laneKey{
		namespaceID: t.scope.NamespaceID,
		agentID:     t.scope.AgentID,
		laneKey:     lk,
	}
	existing, ok := t.data.leases[k]
	if !ok || existing.Token != token {
		return nori.ErrLeaseLost
	}
	delete(t.data.leases, k)
	return nil
}

func (t *memTx) ScheduleWake(ctx context.Context, lk string, dueAt, now time.Time, reason string) error {
	if err := t.checkOpen(ctx); err != nil {
		return err
	}
	if !nori.ValidLaneKey(lk) {
		return fmt.Errorf("%w: lane_key %q", nori.ErrInvalidID, lk)
	}
	dueUTC := dueAt.UTC()
	nowUTC := now.UTC()

	k := laneKey{
		namespaceID: t.scope.NamespaceID,
		agentID:     t.scope.AgentID,
		laneKey:     lk,
	}
	if existing, ok := t.data.wakes[k]; ok {
		if dueUTC.Before(existing.DueAt) {
			existing.DueAt = dueUTC
		}
		if reason != "" {
			existing.Reason = reason
		}
		existing.Generation++
		existing.UpdatedAt = nowUTC
		t.data.wakes[k] = existing
		return nil
	}

	t.data.wakes[k] = store.WakeRecord{
		NamespaceID: t.scope.NamespaceID,
		AgentID:     t.scope.AgentID,
		LaneKey:     lk,
		DueAt:       dueUTC,
		Reason:      reason,
		Generation:  1,
		CreatedAt:   nowUTC,
		UpdatedAt:   nowUTC,
	}
	return nil
}

func (t *memTx) ClearWake(ctx context.Context, lk string) error {
	if err := t.checkOpen(ctx); err != nil {
		return err
	}
	if !nori.ValidLaneKey(lk) {
		return fmt.Errorf("%w: lane_key %q", nori.ErrInvalidID, lk)
	}
	k := laneKey{
		namespaceID: t.scope.NamespaceID,
		agentID:     t.scope.AgentID,
		laneKey:     lk,
	}
	delete(t.data.wakes, k)
	return nil
}

func (t *memTx) ListActiveLeases(ctx context.Context, now time.Time) ([]nori.Lease, error) {
	if err := t.checkOpen(ctx); err != nil {
		return nil, err
	}
	nowUTC := now.UTC()
	var out []nori.Lease
	for _, lease := range t.data.leases {
		if lease.NamespaceID != t.scope.NamespaceID || lease.AgentID != t.scope.AgentID {
			continue
		}
		if !lease.ExpiresAt.After(nowUTC) {
			continue
		}
		out = append(out, lease)
	}
	sort.Slice(out, func(i, j int) bool {
		return out[i].LaneKey < out[j].LaneKey
	})
	return out, nil
}

func (t *memTx) ListDueWakes(ctx context.Context, now time.Time) ([]store.WakeRecord, error) {
	if err := t.checkOpen(ctx); err != nil {
		return nil, err
	}
	nowUTC := now.UTC()
	var out []store.WakeRecord
	for _, wake := range t.data.wakes {
		if wake.NamespaceID != t.scope.NamespaceID || wake.AgentID != t.scope.AgentID {
			continue
		}
		if wake.DueAt.After(nowUTC) {
			continue
		}
		out = append(out, wake)
	}
	sort.Slice(out, func(i, j int) bool {
		if !out[i].DueAt.Equal(out[j].DueAt) {
			return out[i].DueAt.Before(out[j].DueAt)
		}
		return out[i].LaneKey < out[j].LaneKey
	})
	return out, nil
}

// --- Durable outbox ---

func (t *memTx) EnqueueOutbox(ctx context.Context, event nori.OutboxEvent) error {
	if err := t.checkOpen(ctx); err != nil {
		return err
	}
	if event.ID == "" {
		return fmt.Errorf("%w: outbox event id is required", nori.ErrInvalidID)
	}
	if !nori.ValidID(event.ID) {
		return fmt.Errorf("%w: event_id %q", nori.ErrInvalidID, event.ID)
	}
	if event.Kind == "" || utf8.RuneCountInString(event.Kind) > nori.MaxIDLength {
		return fmt.Errorf("%w: outbox kind %q is invalid", nori.ErrInvalidID, event.Kind)
	}
	if event.NamespaceID != "" && event.NamespaceID != t.scope.NamespaceID {
		return nori.ErrUnauthorized
	}
	if event.AgentID != "" && event.AgentID != t.scope.AgentID {
		return nori.ErrUnauthorized
	}
	if event.ConversationID != "" && !nori.ValidID(event.ConversationID) {
		return fmt.Errorf("%w: conversation_id %q", nori.ErrInvalidID, event.ConversationID)
	}
	if event.TurnID != "" && !nori.ValidID(event.TurnID) {
		return fmt.Errorf("%w: turn_id %q", nori.ErrInvalidID, event.TurnID)
	}
	if event.Attempts < 0 {
		return fmt.Errorf("%w: attempts must be non-negative", nori.ErrInvalidID)
	}
	event.NamespaceID = t.scope.NamespaceID
	event.AgentID = t.scope.AgentID

	k := outboxKey{
		namespaceID: event.NamespaceID,
		agentID:     event.AgentID,
		id:          event.ID,
	}
	if _, exists := t.data.outbox[k]; exists {
		return nil
	}

	event.CreatedAt = normalizeUTC(event.CreatedAt)
	event.AvailableAt = normalizeUTC(event.AvailableAt)
	if event.AvailableAt.IsZero() && !event.CreatedAt.IsZero() {
		event.AvailableAt = event.CreatedAt
	}
	event.DeliveredAt = cloneTimePtr(event.DeliveredAt)
	event.Payload = normalizeJSON(event.Payload)

	t.data.outbox[k] = event
	return nil
}

func (t *memTx) ClaimOutboxBatch(ctx context.Context, now time.Time, retryDelay time.Duration, limit int) ([]nori.OutboxEvent, error) {
	if err := t.checkOpen(ctx); err != nil {
		return nil, err
	}
	if limit <= 0 {
		limit = 50
	}
	nowUTC := now.UTC()
	if retryDelay < 0 {
		retryDelay = 0
	}

	var candidates []nori.OutboxEvent
	for _, e := range t.data.outbox {
		if e.NamespaceID != t.scope.NamespaceID || e.AgentID != t.scope.AgentID {
			continue
		}
		if e.DeliveredAt != nil {
			continue
		}
		if e.AvailableAt.After(nowUTC) {
			continue
		}
		candidates = append(candidates, e)
	}

	sort.Slice(candidates, func(i, j int) bool {
		if !candidates[i].CreatedAt.Equal(candidates[j].CreatedAt) {
			return candidates[i].CreatedAt.Before(candidates[j].CreatedAt)
		}
		return candidates[i].ID < candidates[j].ID
	})
	if len(candidates) > limit {
		candidates = candidates[:limit]
	}

	out := make([]nori.OutboxEvent, 0, len(candidates))
	for _, e := range candidates {
		e.Attempts++
		e.AvailableAt = nowUTC.Add(retryDelay)
		k := outboxKey{
			namespaceID: e.NamespaceID,
			agentID:     e.AgentID,
			id:          e.ID,
		}
		t.data.outbox[k] = cloneOutboxEvent(e)
		out = append(out, cloneOutboxEvent(e))
	}
	return out, nil
}

func (t *memTx) MarkOutboxDelivered(ctx context.Context, eventID string, now time.Time) error {
	if err := t.checkOpen(ctx); err != nil {
		return err
	}
	if !nori.ValidID(eventID) {
		return fmt.Errorf("%w: event_id %q", nori.ErrInvalidID, eventID)
	}
	k := outboxKey{
		namespaceID: t.scope.NamespaceID,
		agentID:     t.scope.AgentID,
		id:          eventID,
	}
	e, ok := t.data.outbox[k]
	if !ok {
		return nori.ErrNotFound
	}
	if e.DeliveredAt == nil {
		delivered := now.UTC()
		e.DeliveredAt = &delivered
		t.data.outbox[k] = e
	}
	return nil
}

func (t *memTx) ListOutbox(ctx context.Context, includeDelivered bool) ([]nori.OutboxEvent, error) {
	if err := t.checkOpen(ctx); err != nil {
		return nil, err
	}
	var out []nori.OutboxEvent
	for _, e := range t.data.outbox {
		if e.NamespaceID != t.scope.NamespaceID || e.AgentID != t.scope.AgentID {
			continue
		}
		if !includeDelivered && e.DeliveredAt != nil {
			continue
		}
		out = append(out, cloneOutboxEvent(e))
	}
	sort.Slice(out, func(i, j int) bool {
		if !out[i].CreatedAt.Equal(out[j].CreatedAt) {
			return out[i].CreatedAt.Before(out[j].CreatedAt)
		}
		return out[i].ID < out[j].ID
	})
	return out, nil
}

// --- Cross-process events ---

func (t *memTx) AppendEvent(ctx context.Context, event nori.Event) (nori.Event, error) {
	if err := t.checkOpen(ctx); err != nil {
		return nori.Event{}, err
	}
	if event.ID == "" {
		return nori.Event{}, fmt.Errorf("%w: event id is required", nori.ErrInvalidID)
	}
	if !nori.ValidID(event.ID) {
		return nori.Event{}, fmt.Errorf("%w: event_id %q", nori.ErrInvalidID, event.ID)
	}
	if event.Kind == "" || utf8.RuneCountInString(event.Kind) > nori.MaxIDLength {
		return nori.Event{}, fmt.Errorf("%w: event kind %q is invalid", nori.ErrInvalidID, event.Kind)
	}
	if event.NamespaceID != "" && event.NamespaceID != t.scope.NamespaceID {
		return nori.Event{}, nori.ErrUnauthorized
	}
	if event.AgentID != "" && event.AgentID != t.scope.AgentID {
		return nori.Event{}, nori.ErrUnauthorized
	}
	if event.ConversationID != "" && !nori.ValidID(event.ConversationID) {
		return nori.Event{}, fmt.Errorf("%w: conversation_id %q", nori.ErrInvalidID, event.ConversationID)
	}
	if event.TaskID != "" && !nori.ValidID(event.TaskID) {
		return nori.Event{}, fmt.Errorf("%w: task_id %q", nori.ErrInvalidID, event.TaskID)
	}
	if event.TurnID != "" && !nori.ValidID(event.TurnID) {
		return nori.Event{}, fmt.Errorf("%w: turn_id %q", nori.ErrInvalidID, event.TurnID)
	}
	event.NamespaceID = t.scope.NamespaceID
	event.AgentID = t.scope.AgentID

	k := eventKey{
		namespaceID: event.NamespaceID,
		agentID:     event.AgentID,
		id:          event.ID,
	}
	if existing, ok := t.data.events[k]; ok {
		return cloneEvent(existing), nil
	}

	t.data.nextEventSeq++
	event.Seq = t.data.nextEventSeq
	event.CreatedAt = normalizeUTC(event.CreatedAt)
	event.Payload = normalizeJSON(event.Payload)

	t.data.events[k] = cloneEvent(event)
	t.pendingEvents = append(t.pendingEvents, store.EventNotification{
		NamespaceID:    event.NamespaceID,
		AgentID:        event.AgentID,
		ConversationID: event.ConversationID,
		Seq:            event.Seq,
	})
	return cloneEvent(event), nil
}

func (t *memTx) ListEventsSince(ctx context.Context, conversationID string, afterSeq int64, limit int) ([]nori.Event, error) {
	if err := t.checkOpen(ctx); err != nil {
		return nil, err
	}
	var out []nori.Event
	for _, e := range t.data.events {
		if e.NamespaceID != t.scope.NamespaceID || e.AgentID != t.scope.AgentID {
			continue
		}
		if conversationID != "" && e.ConversationID != conversationID {
			continue
		}
		if e.Seq <= afterSeq {
			continue
		}
		out = append(out, cloneEvent(e))
	}
	sort.Slice(out, func(i, j int) bool {
		return out[i].Seq < out[j].Seq
	})
	if limit > 0 && len(out) > limit {
		out = out[:limit]
	}
	return out, nil
}

// --- Usage ledger & atomic bucketed QuotaGate ---

func (t *memTx) RecordUsage(ctx context.Context, rec nori.UsageRecord) error {
	if err := t.checkOpen(ctx); err != nil {
		return err
	}
	if rec.ID == "" {
		return fmt.Errorf("%w: usage id is required", nori.ErrInvalidID)
	}
	if !nori.ValidID(rec.ID) {
		return fmt.Errorf("%w: usage_id %q", nori.ErrInvalidID, rec.ID)
	}
	if rec.NamespaceID != "" && rec.NamespaceID != t.scope.NamespaceID {
		return nori.ErrUnauthorized
	}
	if rec.AgentID != "" && rec.AgentID != t.scope.AgentID {
		return nori.ErrUnauthorized
	}
	if rec.ActorID != "" && !nori.ValidID(rec.ActorID) {
		return fmt.Errorf("%w: actor_id %q", nori.ErrInvalidID, rec.ActorID)
	}
	if rec.ConversationID != "" && !nori.ValidID(rec.ConversationID) {
		return fmt.Errorf("%w: conversation_id %q", nori.ErrInvalidID, rec.ConversationID)
	}
	if rec.TurnID != "" && !nori.ValidID(rec.TurnID) {
		return fmt.Errorf("%w: turn_id %q", nori.ErrInvalidID, rec.TurnID)
	}
	if rec.TaskID != "" && !nori.ValidID(rec.TaskID) {
		return fmt.Errorf("%w: task_id %q", nori.ErrInvalidID, rec.TaskID)
	}
	if rec.BillingSource != "" && !rec.BillingSource.Valid() {
		return fmt.Errorf("%w: billing_source %q", nori.ErrInvalidID, rec.BillingSource)
	}
	if rec.InputTokens < 0 || rec.OutputTokens < 0 || rec.CacheReadTokens < 0 || rec.CacheWriteTokens < 0 {
		return fmt.Errorf("%w: token counts must be non-negative", nori.ErrInvalidID)
	}
	rec.NamespaceID = t.scope.NamespaceID
	rec.AgentID = t.scope.AgentID

	k := usageKey{
		namespaceID: rec.NamespaceID,
		agentID:     rec.AgentID,
		id:          rec.ID,
	}
	if _, exists := t.data.usage[k]; exists {
		return nil
	}
	rec.CreatedAt = normalizeUTC(rec.CreatedAt)
	t.data.usage[k] = rec
	return nil
}

func (t *memTx) ListUsage(ctx context.Context, since time.Time, limit int) ([]nori.UsageRecord, error) {
	if err := t.checkOpen(ctx); err != nil {
		return nil, err
	}
	sinceUTC := since.UTC()
	var out []nori.UsageRecord
	for _, u := range t.data.usage {
		if u.NamespaceID != t.scope.NamespaceID || u.AgentID != t.scope.AgentID {
			continue
		}
		if !since.IsZero() && u.CreatedAt.Before(sinceUTC) {
			continue
		}
		out = append(out, u)
	}
	sort.Slice(out, func(i, j int) bool {
		if !out[i].CreatedAt.Equal(out[j].CreatedAt) {
			return out[i].CreatedAt.After(out[j].CreatedAt)
		}
		return out[i].ID > out[j].ID
	})
	if limit > 0 && len(out) > limit {
		out = out[:limit]
	}
	return out, nil
}

func (t *memTx) SummarizeUsage(ctx context.Context, since time.Time) (nori.UsageSummary, error) {
	if err := t.checkOpen(ctx); err != nil {
		return nori.UsageSummary{}, err
	}
	sinceUTC := since.UTC()
	var matched []nori.UsageRecord
	for _, u := range t.data.usage {
		if u.NamespaceID != t.scope.NamespaceID || u.AgentID != t.scope.AgentID {
			continue
		}
		if !since.IsZero() && u.CreatedAt.Before(sinceUTC) {
			continue
		}
		matched = append(matched, u)
	}
	sort.Slice(matched, func(i, j int) bool {
		if !matched[i].CreatedAt.Equal(matched[j].CreatedAt) {
			return matched[i].CreatedAt.Before(matched[j].CreatedAt)
		}
		return matched[i].ID < matched[j].ID
	})

	sum := nori.UsageSummary{
		NamespaceID: t.scope.NamespaceID,
	}
	for _, u := range matched {
		sum.TotalCalls++
		sum.TotalInputTokens += u.InputTokens
		sum.TotalOutputTokens += u.OutputTokens
		sum.TotalCacheReadTokens += u.CacheReadTokens
		sum.TotalCacheWriteTokens += u.CacheWriteTokens
		switch u.BillingSource {
		case nori.BillingPlatform:
			sum.PlatformUSD += u.CostUSD
		case nori.BillingBYOK:
			sum.BYOKUSD += u.CostUSD
		case nori.BillingLocal:
			sum.LocalCalls++
		}
	}
	return sum, nil
}

func (t *memTx) ReserveQuota(ctx context.Context, req nori.QuotaRequest, now time.Time) (nori.QuotaReservation, error) {
	if err := t.checkOpen(ctx); err != nil {
		return nori.QuotaReservation{}, err
	}
	if req.NamespaceID != "" && req.NamespaceID != t.scope.NamespaceID {
		return nori.QuotaReservation{}, nori.ErrUnauthorized
	}
	if req.AgentID != "" && req.AgentID != t.scope.AgentID {
		return nori.QuotaReservation{}, nori.ErrUnauthorized
	}
	if req.WindowBucket == "" || utf8.RuneCountInString(req.WindowBucket) > nori.MaxIDLength {
		return nori.QuotaReservation{}, fmt.Errorf("%w: window_bucket %q is invalid", nori.ErrInvalidID, req.WindowBucket)
	}
	if req.ReservationID == "" {
		return nori.QuotaReservation{}, fmt.Errorf("%w: reservation_id is required", nori.ErrInvalidID)
	}
	if !nori.ValidID(req.ReservationID) {
		return nori.QuotaReservation{}, fmt.Errorf("%w: reservation_id %q", nori.ErrInvalidID, req.ReservationID)
	}

	rk := quotaReservationKey{
		namespaceID:   t.scope.NamespaceID,
		reservationID: req.ReservationID,
	}
	if existing, ok := t.data.quotaReservations[rk]; ok {
		return nori.QuotaReservation{
			ID:             existing.ID,
			NamespaceID:    existing.NamespaceID,
			WindowBucket:   existing.WindowBucket,
			ReservedUSD:    existing.ReservedUSD,
			ReservedTokens: existing.ReservedTokens,
			ReservedCalls:  existing.ReservedCalls,
		}, nil
	}

	estUSD := req.EstimatedUSD
	if estUSD < 0 {
		estUSD = 0
	}
	estTokens := req.EstimatedTokens
	if estTokens < 0 {
		estTokens = 0
	}
	estCalls := req.EstimatedCalls
	if estCalls <= 0 {
		estCalls = 1
	}

	bk := quotaBucketKey{
		namespaceID:  t.scope.NamespaceID,
		windowBucket: req.WindowBucket,
	}
	bucket := t.data.quotaBuckets[bk]
	bucket.NamespaceID = t.scope.NamespaceID
	bucket.WindowBucket = req.WindowBucket

	if req.MaxUSD > 0 && bucket.SettledUSD+bucket.ReservedUSD+estUSD > req.MaxUSD+quotaFloatEpsilon {
		return nori.QuotaReservation{}, nori.ErrQuotaExceeded
	}
	if req.MaxTokens > 0 && bucket.SettledTokens+bucket.ReservedTokens+estTokens > req.MaxTokens {
		return nori.QuotaReservation{}, nori.ErrQuotaExceeded
	}
	if req.MaxCalls > 0 && bucket.CallCount+estCalls > req.MaxCalls {
		return nori.QuotaReservation{}, nori.ErrQuotaExceeded
	}

	nowUTC := now.UTC()
	bucket.ReservedUSD += estUSD
	bucket.ReservedTokens += estTokens
	bucket.CallCount += estCalls
	bucket.UpdatedAt = nowUTC
	t.data.quotaBuckets[bk] = bucket

	res := storedQuotaReservation{
		ID:             req.ReservationID,
		NamespaceID:    t.scope.NamespaceID,
		AgentID:        t.scope.AgentID,
		WindowBucket:   req.WindowBucket,
		ReservedUSD:    estUSD,
		ReservedTokens: estTokens,
		ReservedCalls:  estCalls,
		CreatedAt:      nowUTC,
	}
	t.data.quotaReservations[rk] = res

	return nori.QuotaReservation{
		ID:             res.ID,
		NamespaceID:    res.NamespaceID,
		WindowBucket:   res.WindowBucket,
		ReservedUSD:    res.ReservedUSD,
		ReservedTokens: res.ReservedTokens,
		ReservedCalls:  res.ReservedCalls,
	}, nil
}

func (t *memTx) SettleQuota(ctx context.Context, settle nori.QuotaSettlement, now time.Time) error {
	if err := t.checkOpen(ctx); err != nil {
		return err
	}
	if settle.NamespaceID != "" && settle.NamespaceID != t.scope.NamespaceID {
		return nori.ErrUnauthorized
	}
	if settle.AgentID != "" && settle.AgentID != t.scope.AgentID {
		return nori.ErrUnauthorized
	}
	if settle.ReservationID == "" {
		return fmt.Errorf("%w: reservation_id is required", nori.ErrInvalidID)
	}
	if !nori.ValidID(settle.ReservationID) {
		return fmt.Errorf("%w: reservation_id %q", nori.ErrInvalidID, settle.ReservationID)
	}

	rk := quotaReservationKey{
		namespaceID:   t.scope.NamespaceID,
		reservationID: settle.ReservationID,
	}
	res, ok := t.data.quotaReservations[rk]
	if !ok {
		return nori.ErrNotFound
	}
	if res.Settled {
		return nil
	}

	actualUSD := settle.ActualUSD
	if actualUSD < 0 {
		actualUSD = 0
	}
	actualTokens := settle.ActualTokens
	if actualTokens < 0 {
		actualTokens = 0
	}

	nowUTC := now.UTC()
	bk := quotaBucketKey{
		namespaceID:  t.scope.NamespaceID,
		windowBucket: res.WindowBucket,
	}
	bucket := t.data.quotaBuckets[bk]
	bucket.NamespaceID = t.scope.NamespaceID
	bucket.WindowBucket = res.WindowBucket
	bucket.ReservedUSD -= res.ReservedUSD
	if bucket.ReservedUSD < quotaFloatEpsilon {
		bucket.ReservedUSD = 0
	}
	bucket.SettledUSD += actualUSD
	bucket.ReservedTokens -= res.ReservedTokens
	if bucket.ReservedTokens < 0 {
		bucket.ReservedTokens = 0
	}
	bucket.SettledTokens += actualTokens
	bucket.UpdatedAt = nowUTC
	t.data.quotaBuckets[bk] = bucket

	settledAt := nowUTC
	res.Settled = true
	res.ActualUSD = actualUSD
	res.ActualTokens = actualTokens
	res.Success = settle.Success
	res.SettledAt = &settledAt
	t.data.quotaReservations[rk] = res
	return nil
}

func (t *memTx) GetQuotaBucket(ctx context.Context, windowBucket string) (store.QuotaBucketState, error) {
	if err := t.checkOpen(ctx); err != nil {
		return store.QuotaBucketState{}, err
	}
	if windowBucket == "" || utf8.RuneCountInString(windowBucket) > nori.MaxIDLength {
		return store.QuotaBucketState{}, fmt.Errorf("%w: window_bucket %q is invalid", nori.ErrInvalidID, windowBucket)
	}
	bk := quotaBucketKey{
		namespaceID:  t.scope.NamespaceID,
		windowBucket: windowBucket,
	}
	if bucket, ok := t.data.quotaBuckets[bk]; ok {
		return bucket, nil
	}
	return store.QuotaBucketState{
		NamespaceID:  t.scope.NamespaceID,
		WindowBucket: windowBucket,
	}, nil
}
