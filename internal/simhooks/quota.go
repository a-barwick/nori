package simhooks

import (
	"context"

	"github.com/a-barwick/nori/pkg/nori"
)

var _ nori.QuotaGate = (*DeterministicQuotaGate)(nil)

// DeterministicQuotaGate wraps an underlying nori.QuotaGate (such as
// *usage.QuotaGate) and replaces randomly generated reservation and usage
// identifiers with deterministic SeededRNG identifiers so memstore.Digest() is
// bit-for-bit reproducible across simulation runs.
type DeterministicQuotaGate struct {
	inner nori.QuotaGate
	rng   *SeededRNG
}

// NewDeterministicQuotaGate wraps inner using rng for deterministic IDs.
func NewDeterministicQuotaGate(inner nori.QuotaGate, rng *SeededRNG) *DeterministicQuotaGate {
	return &DeterministicQuotaGate{
		inner: inner,
		rng:   rng,
	}
}

// Reserve assigns a deterministic ReservationID before delegating to inner.
func (g *DeterministicQuotaGate) Reserve(ctx context.Context, req nori.QuotaRequest) (nori.QuotaReservation, error) {
	if g.rng != nil {
		req.ReservationID = g.rng.ID("res")
	}
	return g.inner.Reserve(ctx, req)
}

// Settle delegates directly to inner using the reservation ID returned by Reserve.
func (g *DeterministicQuotaGate) Settle(ctx context.Context, settle nori.QuotaSettlement) error {
	return g.inner.Settle(ctx, settle)
}

// RecordUsage assigns a deterministic UsageRecord.ID before delegating to inner.
func (g *DeterministicQuotaGate) RecordUsage(ctx context.Context, rec nori.UsageRecord) error {
	if g.rng != nil && rec.ID == "" {
		rec.ID = g.rng.ID("use")
	}
	return g.inner.RecordUsage(ctx, rec)
}
