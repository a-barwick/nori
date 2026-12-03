package simhooks

import (
	"context"
	"errors"
	"sync"
	"time"

	"github.com/a-barwick/nori/internal/store"
	"github.com/a-barwick/nori/pkg/nori"
)

var (
	// ErrFaultRead indicates a deterministically injected storage read error.
	ErrFaultRead = errors.New("simhooks: injected storage read fault")
	// ErrFaultWrite indicates a deterministically injected storage write error.
	ErrFaultWrite = errors.New("simhooks: injected storage write fault")
	// ErrFaultWakeClaim indicates a deterministically injected wake claim error.
	ErrFaultWakeClaim = errors.New("simhooks: injected wake claim fault")
	// ErrFaultOutbox indicates a deterministically injected outbox fault.
	ErrFaultOutbox = errors.New("simhooks: injected outbox fault")
	// ErrFaultCommit indicates a deterministically injected transaction commit rollback fault.
	ErrFaultCommit = errors.New("simhooks: injected commit rollback fault")

	_ store.Store = (*FaultStore)(nil)
	_ store.Tx    = (*faultTx)(nil)
)

// FaultConfig configures deterministic fault injection and hooks on FaultStore.
type FaultConfig struct {
	Enabled            bool
	ReadErrorRate      float64
	WriteErrorRate     float64
	ConflictRate       float64
	WakeClaimErrorRate float64
	OutboxErrorRate    float64
	CommitErrorRate    float64

	// BeforePutHook runs before PutRecord writes to the inner transaction, even
	// when random fault injection is disabled. Returning a non-nil error aborts
	// the PutRecord call (and rolls back the transaction when propagated).
	BeforePutHook func(rec store.Record) error
	// AfterTxHook runs after every WithTx attempt completes with the final error.
	AfterTxHook func(scope nori.Scope, err error)
	// OnFault is invoked whenever FaultStore injects an error.
	OnFault func(kind string, err error)
}

// FaultStats summarizes the deterministic faults injected by a FaultStore.
type FaultStats struct {
	ReadErrors   int64
	WriteErrors  int64
	Conflicts    int64
	WakeErrors   int64
	OutboxErrors int64
	CommitErrors int64
	HookErrors   int64
}

// Total returns the total count of injected faults across all categories.
func (s FaultStats) Total() int64 {
	return s.ReadErrors + s.WriteErrors + s.Conflicts + s.WakeErrors + s.OutboxErrors + s.CommitErrors + s.HookErrors
}

// FaultStore wraps any store.Store to inject seeded read, write, CAS conflict,
// wake claim, outbox, and commit rollback faults while preserving full
// transaction atomicity.
type FaultStore struct {
	inner store.Store
	rng   *SeededRNG

	mu    sync.RWMutex
	cfg   FaultConfig
	stats FaultStats
}

// NewFaultStore wraps inner with deterministic fault injection backed by rng.
func NewFaultStore(inner store.Store, rng *SeededRNG, cfg FaultConfig) *FaultStore {
	if rng == nil {
		rng = NewSeededRNG(1)
	}
	return &FaultStore{
		inner: inner,
		rng:   rng,
		cfg:   cfg,
	}
}

// Inner returns the wrapped store.Store.
func (f *FaultStore) Inner() store.Store {
	return f.inner
}

// SetConfig replaces the active FaultConfig.
func (f *FaultStore) SetConfig(cfg FaultConfig) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.cfg = cfg
}

// Config returns a copy of the active FaultConfig.
func (f *FaultStore) Config() FaultConfig {
	f.mu.RLock()
	defer f.mu.RUnlock()
	return f.cfg
}

// DisableFaults disables probabilistic fault injection while retaining hooks.
func (f *FaultStore) DisableFaults() {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.cfg.Enabled = false
}

// EnableFaults enables probabilistic fault injection using the configured rates.
func (f *FaultStore) EnableFaults() {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.cfg.Enabled = true
}

// Stats returns a snapshot of injected fault counters.
func (f *FaultStore) Stats() FaultStats {
	f.mu.RLock()
	defer f.mu.RUnlock()
	return f.stats
}

func (f *FaultStore) recordFault(kind string, err error) {
	f.mu.Lock()
	switch kind {
	case "read":
		f.stats.ReadErrors++
	case "write":
		f.stats.WriteErrors++
	case "conflict":
		f.stats.Conflicts++
	case "wake":
		f.stats.WakeErrors++
	case "outbox":
		f.stats.OutboxErrors++
	case "commit":
		f.stats.CommitErrors++
	case "hook":
		f.stats.HookErrors++
	}
	cb := f.cfg.OnFault
	f.mu.Unlock()
	if cb != nil {
		cb(kind, err)
	}
}

// WithTx executes fn inside the underlying store transaction wrapped by faultTx.
// Any injected write, conflict, hook, or commit fault causes the inner WithTx
// to roll back cleanly.
func (f *FaultStore) WithTx(ctx context.Context, scope nori.Scope, fn func(tx store.Tx) error) error {
	cfg := f.Config()

	err := f.inner.WithTx(ctx, scope, func(innerTx store.Tx) error {
		ftx := &faultTx{
			parent: f,
			inner:  innerTx,
		}
		if err := fn(ftx); err != nil {
			return err
		}
		cur := f.Config()
		if cur.Enabled && ftx.mutated && cur.CommitErrorRate > 0 && f.rng.Bool(cur.CommitErrorRate) {
			f.recordFault("commit", ErrFaultCommit)
			return ErrFaultCommit
		}
		return nil
	})

	if cfg.AfterTxHook != nil {
		cfg.AfterTxHook(scope, err)
	}
	return err
}

// ClaimDueWake delegates to the underlying store unless a wake claim fault fires.
func (f *FaultStore) ClaimDueWake(ctx context.Context, now time.Time, workerID string, leaseTTL time.Duration) (nori.WakeClaim, bool, error) {
	cfg := f.Config()
	if cfg.Enabled && cfg.WakeClaimErrorRate > 0 && f.rng.Bool(cfg.WakeClaimErrorRate) {
		f.recordFault("wake", ErrFaultWakeClaim)
		return nori.WakeClaim{}, false, ErrFaultWakeClaim
	}
	return f.inner.ClaimDueWake(ctx, now, workerID, leaseTTL)
}

// SubscribeEvents forwards directly to the underlying store.
func (f *FaultStore) SubscribeEvents(ctx context.Context) (<-chan store.EventNotification, error) {
	return f.inner.SubscribeEvents(ctx)
}

// DeleteNamespace forwards directly to the underlying store.
func (f *FaultStore) DeleteNamespace(ctx context.Context, scope nori.Scope) error {
	return f.inner.DeleteNamespace(ctx, scope)
}

// ResetNamespaceData forwards directly to the underlying store.
func (f *FaultStore) ResetNamespaceData(ctx context.Context, scope nori.Scope) error {
	return f.inner.ResetNamespaceData(ctx, scope)
}

// Close forwards directly to the underlying store.
func (f *FaultStore) Close() error {
	return f.inner.Close()
}

type faultTx struct {
	parent  *FaultStore
	inner   store.Tx
	mutated bool
}

func (t *faultTx) maybeReadFault() error {
	cfg := t.parent.Config()
	if cfg.Enabled && cfg.ReadErrorRate > 0 && t.parent.rng.Bool(cfg.ReadErrorRate) {
		t.parent.recordFault("read", ErrFaultRead)
		return ErrFaultRead
	}
	return nil
}

func (t *faultTx) maybeWriteFault(allowConflict bool) error {
	cfg := t.parent.Config()
	if !cfg.Enabled {
		return nil
	}
	if allowConflict && cfg.ConflictRate > 0 && t.parent.rng.Bool(cfg.ConflictRate) {
		t.parent.recordFault("conflict", nori.ErrConflict)
		return nori.ErrConflict
	}
	if cfg.WriteErrorRate > 0 && t.parent.rng.Bool(cfg.WriteErrorRate) {
		t.parent.recordFault("write", ErrFaultWrite)
		return ErrFaultWrite
	}
	return nil
}

func (t *faultTx) maybeOutboxFault() error {
	cfg := t.parent.Config()
	if cfg.Enabled && cfg.OutboxErrorRate > 0 && t.parent.rng.Bool(cfg.OutboxErrorRate) {
		t.parent.recordFault("outbox", ErrFaultOutbox)
		return ErrFaultOutbox
	}
	return nil
}

func (t *faultTx) GetRecord(ctx context.Context, kind, key string) (store.Record, error) {
	if err := t.maybeReadFault(); err != nil {
		return store.Record{}, err
	}
	return t.inner.GetRecord(ctx, kind, key)
}

func (t *faultTx) PutRecord(ctx context.Context, rec store.Record, opts store.PutRecordOpts) (store.Record, error) {
	cfg := t.parent.Config()
	if cfg.BeforePutHook != nil {
		if err := cfg.BeforePutHook(rec); err != nil {
			t.parent.recordFault("hook", err)
			return store.Record{}, err
		}
	}
	if err := t.maybeWriteFault(true); err != nil {
		return store.Record{}, err
	}
	out, err := t.inner.PutRecord(ctx, rec, opts)
	if err == nil {
		t.mutated = true
	}
	return out, err
}

func (t *faultTx) DeleteRecord(ctx context.Context, kind, key string, expectedRevision int64) error {
	if err := t.maybeWriteFault(true); err != nil {
		return err
	}
	err := t.inner.DeleteRecord(ctx, kind, key, expectedRevision)
	if err == nil {
		t.mutated = true
	}
	return err
}

func (t *faultTx) ListRecords(ctx context.Context, opts store.ListRecordsOpts) ([]store.Record, error) {
	if err := t.maybeReadFault(); err != nil {
		return nil, err
	}
	return t.inner.ListRecords(ctx, opts)
}

func (t *faultTx) AcquireLease(ctx context.Context, laneKey, workerID string, now time.Time, ttl time.Duration) (nori.Lease, error) {
	lease, err := t.inner.AcquireLease(ctx, laneKey, workerID, now, ttl)
	if err == nil {
		t.mutated = true
	}
	return lease, err
}

func (t *faultTx) RenewLease(ctx context.Context, laneKey, token string, now time.Time, ttl time.Duration) (nori.Lease, error) {
	lease, err := t.inner.RenewLease(ctx, laneKey, token, now, ttl)
	if err == nil {
		t.mutated = true
	}
	return lease, err
}

func (t *faultTx) VerifyLease(ctx context.Context, laneKey, token string, now time.Time) (nori.Lease, error) {
	return t.inner.VerifyLease(ctx, laneKey, token, now)
}

func (t *faultTx) ReleaseLease(ctx context.Context, laneKey, token string) error {
	err := t.inner.ReleaseLease(ctx, laneKey, token)
	if err == nil {
		t.mutated = true
	}
	return err
}

func (t *faultTx) ScheduleWake(ctx context.Context, laneKey string, dueAt, now time.Time, reason string) error {
	if err := t.maybeWriteFault(false); err != nil {
		return err
	}
	err := t.inner.ScheduleWake(ctx, laneKey, dueAt, now, reason)
	if err == nil {
		t.mutated = true
	}
	return err
}

func (t *faultTx) ClearWake(ctx context.Context, laneKey string) error {
	err := t.inner.ClearWake(ctx, laneKey)
	if err == nil {
		t.mutated = true
	}
	return err
}

func (t *faultTx) ListActiveLeases(ctx context.Context, now time.Time) ([]nori.Lease, error) {
	return t.inner.ListActiveLeases(ctx, now)
}

func (t *faultTx) ListDueWakes(ctx context.Context, now time.Time) ([]store.WakeRecord, error) {
	return t.inner.ListDueWakes(ctx, now)
}

func (t *faultTx) EnqueueOutbox(ctx context.Context, event nori.OutboxEvent) error {
	if err := t.maybeOutboxFault(); err != nil {
		return err
	}
	err := t.inner.EnqueueOutbox(ctx, event)
	if err == nil {
		t.mutated = true
	}
	return err
}

func (t *faultTx) ClaimOutboxBatch(ctx context.Context, now time.Time, retryDelay time.Duration, limit int) ([]nori.OutboxEvent, error) {
	if err := t.maybeOutboxFault(); err != nil {
		return nil, err
	}
	return t.inner.ClaimOutboxBatch(ctx, now, retryDelay, limit)
}

func (t *faultTx) MarkOutboxDelivered(ctx context.Context, eventID string, now time.Time) error {
	if err := t.maybeOutboxFault(); err != nil {
		return err
	}
	err := t.inner.MarkOutboxDelivered(ctx, eventID, now)
	if err == nil {
		t.mutated = true
	}
	return err
}

func (t *faultTx) ListOutbox(ctx context.Context, includeDelivered bool) ([]nori.OutboxEvent, error) {
	return t.inner.ListOutbox(ctx, includeDelivered)
}

func (t *faultTx) AppendEvent(ctx context.Context, event nori.Event) (nori.Event, error) {
	ev, err := t.inner.AppendEvent(ctx, event)
	if err == nil {
		t.mutated = true
	}
	return ev, err
}

func (t *faultTx) ListEventsSince(ctx context.Context, conversationID string, afterSeq int64, limit int) ([]nori.Event, error) {
	return t.inner.ListEventsSince(ctx, conversationID, afterSeq, limit)
}

func (t *faultTx) RecordUsage(ctx context.Context, rec nori.UsageRecord) error {
	err := t.inner.RecordUsage(ctx, rec)
	if err == nil {
		t.mutated = true
	}
	return err
}

func (t *faultTx) ListUsage(ctx context.Context, since time.Time, limit int) ([]nori.UsageRecord, error) {
	return t.inner.ListUsage(ctx, since, limit)
}

func (t *faultTx) SummarizeUsage(ctx context.Context, since time.Time) (nori.UsageSummary, error) {
	return t.inner.SummarizeUsage(ctx, since)
}

func (t *faultTx) ReserveQuota(ctx context.Context, req nori.QuotaRequest, now time.Time) (nori.QuotaReservation, error) {
	res, err := t.inner.ReserveQuota(ctx, req, now)
	if err == nil {
		t.mutated = true
	}
	return res, err
}

func (t *faultTx) SettleQuota(ctx context.Context, settle nori.QuotaSettlement, now time.Time) error {
	err := t.inner.SettleQuota(ctx, settle, now)
	if err == nil {
		t.mutated = true
	}
	return err
}

func (t *faultTx) GetQuotaBucket(ctx context.Context, windowBucket string) (store.QuotaBucketState, error) {
	return t.inner.GetQuotaBucket(ctx, windowBucket)
}
