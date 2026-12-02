package usage

import (
	"context"
	"errors"
	"fmt"
	"math"
	"time"

	"github.com/a-barwick/nori/internal/store"
	"github.com/a-barwick/nori/pkg/nori"
	"github.com/google/uuid"
)

// WindowBucket returns a deterministic UTC bucket string for atomic quota
// accounting. When window <= 0 (or >= 24h), it defaults to daily YYYY-MM-DD.
// For 1h windows it formats YYYY-MM-DDTHH; for other sub-day windows it
// truncates to window (at least 1 minute) and formats YYYY-MM-DDTHH:MM.
func WindowBucket(now time.Time, window time.Duration) string {
	t := now.UTC()
	if window <= 0 || window >= 24*time.Hour {
		return t.Format("2006-01-02")
	}
	if window == time.Hour {
		return t.Format("2006-01-02T15")
	}
	if window < time.Minute {
		window = time.Minute
	}
	return t.Truncate(window).Format("2006-01-02T15:04")
}

var _ nori.QuotaGate = (*QuotaGate)(nil)

// QuotaGate enforces atomic pre-call budget reservations backed by Store
// transactions and writes usage ledger records.
type QuotaGate struct {
	store store.Store
	clock func() time.Time
}

// NewQuotaGate constructs a QuotaGate backed by st using clock (defaulting to
// time.Now().UTC() when nil).
func NewQuotaGate(st store.Store, clock func() time.Time) *QuotaGate {
	if clock == nil {
		clock = func() time.Time { return time.Now().UTC() }
	}
	return &QuotaGate{
		store: st,
		clock: clock,
	}
}

func (g *QuotaGate) now() time.Time {
	if g == nil || g.clock == nil {
		return time.Now().UTC()
	}
	return g.clock().UTC()
}

// Reserve atomically reserves estimated USD/tokens/calls against
// (namespace_id, window_bucket) inside a scoped storage transaction.
func (g *QuotaGate) Reserve(ctx context.Context, req nori.QuotaRequest) (nori.QuotaReservation, error) {
	if g == nil || g.store == nil {
		return nori.QuotaReservation{}, errors.New("usage: quota gate store is nil")
	}
	scope := nori.Scope{
		NamespaceID: req.NamespaceID,
		AgentID:     req.AgentID,
	}
	if err := scope.Validate(); err != nil {
		return nori.QuotaReservation{}, err
	}
	if math.IsNaN(req.EstimatedUSD) || math.IsInf(req.EstimatedUSD, 0) || req.EstimatedUSD < 0 {
		return nori.QuotaReservation{}, fmt.Errorf("%w: invalid estimated_usd", nori.ErrInvalidID)
	}
	if math.IsNaN(req.MaxUSD) || math.IsInf(req.MaxUSD, 0) || req.MaxUSD < 0 {
		return nori.QuotaReservation{}, fmt.Errorf("%w: invalid max_usd", nori.ErrInvalidID)
	}
	if req.EstimatedTokens < 0 || req.MaxTokens < 0 || req.EstimatedCalls < 0 || req.MaxCalls < 0 {
		return nori.QuotaReservation{}, fmt.Errorf("%w: negative quota values", nori.ErrInvalidID)
	}

	now := g.now()
	if req.WindowBucket == "" {
		req.WindowBucket = WindowBucket(now, req.WindowDuration)
	}
	if req.ReservationID == "" {
		req.ReservationID = "res_" + uuid.NewString()
	}
	if req.EstimatedCalls == 0 {
		req.EstimatedCalls = 1
	}

	var res nori.QuotaReservation
	err := g.store.WithTx(ctx, scope, func(tx store.Tx) error {
		var txErr error
		res, txErr = tx.ReserveQuota(ctx, req, now)
		return txErr
	})
	if err != nil {
		return nori.QuotaReservation{}, err
	}
	return res, nil
}

// Settle reconciles a prior quota reservation with actual call spend/tokens
// and releases unused reserved headroom.
func (g *QuotaGate) Settle(ctx context.Context, settle nori.QuotaSettlement) error {
	if g == nil || g.store == nil {
		return errors.New("usage: quota gate store is nil")
	}
	scope := nori.Scope{
		NamespaceID: settle.NamespaceID,
		AgentID:     settle.AgentID,
	}
	if err := scope.Validate(); err != nil {
		return err
	}
	if settle.ReservationID == "" {
		return fmt.Errorf("%w: reservation_id is required", nori.ErrInvalidID)
	}
	if math.IsNaN(settle.ActualUSD) || math.IsInf(settle.ActualUSD, 0) || settle.ActualUSD < 0 {
		settle.ActualUSD = 0
	}
	if settle.ActualTokens < 0 {
		settle.ActualTokens = 0
	}

	now := g.now()
	if settle.WindowBucket == "" {
		settle.WindowBucket = WindowBucket(now, 0)
	}

	return g.store.WithTx(ctx, scope, func(tx store.Tx) error {
		return tx.SettleQuota(ctx, settle, now)
	})
}

// RecordUsage persists a usage ledger entry inside a scoped storage transaction.
func (g *QuotaGate) RecordUsage(ctx context.Context, rec nori.UsageRecord) error {
	if g == nil || g.store == nil {
		return errors.New("usage: quota gate store is nil")
	}
	scope := nori.Scope{
		NamespaceID:    rec.NamespaceID,
		AgentID:        rec.AgentID,
		ConversationID: rec.ConversationID,
		ActorID:        rec.ActorID,
	}
	if err := scope.Validate(); err != nil {
		return err
	}

	now := g.now()
	if rec.ID == "" {
		rec.ID = "use_" + uuid.NewString()
	}
	if rec.CreatedAt.IsZero() {
		rec.CreatedAt = now
	}
	if rec.BillingSource == "" {
		if IsLocalModel(rec.Provider, rec.Model) {
			rec.BillingSource = nori.BillingLocal
		} else {
			rec.BillingSource = nori.BillingPlatform
		}
	}
	if !rec.BillingSource.Valid() {
		return fmt.Errorf("%w: billing_source %q", nori.ErrInvalidID, rec.BillingSource)
	}
	if !rec.CostKnown {
		if est, ok := EstimateCostUSD(rec.Provider, rec.Model, rec.InputTokens, rec.OutputTokens, rec.CacheReadTokens, rec.CacheWriteTokens); ok {
			rec.CostUSD = est
			rec.CostKnown = true
		}
	}

	return g.store.WithTx(ctx, scope, func(tx store.Tx) error {
		return tx.RecordUsage(ctx, rec)
	})
}

// Summarize aggregates usage totals for scope since the given timestamp.
func Summarize(ctx context.Context, st store.Store, scope nori.Scope, since time.Time) (nori.UsageSummary, error) {
	if st == nil {
		return nori.UsageSummary{}, errors.New("usage: store is nil")
	}
	if err := scope.Validate(); err != nil {
		return nori.UsageSummary{}, err
	}
	var summary nori.UsageSummary
	err := st.WithTx(ctx, scope, func(tx store.Tx) error {
		var txErr error
		summary, txErr = tx.SummarizeUsage(ctx, since)
		return txErr
	})
	if err != nil {
		return nori.UsageSummary{}, err
	}
	return summary, nil
}
