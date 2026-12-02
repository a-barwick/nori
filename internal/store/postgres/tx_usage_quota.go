package postgres

import (
	"context"
	"errors"
	"fmt"
	"strings"
	"time"

	"github.com/a-barwick/nori/internal/store"
	"github.com/a-barwick/nori/pkg/nori"
	"github.com/jackc/pgx/v5"
)

const quotaFloatEpsilon = 1e-9

func (t *pgStoreTx) RecordUsage(ctx context.Context, rec nori.UsageRecord) error {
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

	createdAt := rec.CreatedAt
	if createdAt.IsZero() {
		createdAt = time.Now().UTC()
	} else {
		createdAt = createdAt.UTC()
	}

	_, err := t.tx.Exec(ctx, `
		INSERT INTO nori_usage (
			namespace_id, agent_id, usage_id, actor_id, conversation_id, turn_id, task_id,
			scope, provider, model, billing_source,
			input_tokens, output_tokens, cache_read_tokens, cache_write_tokens,
			estimated_usd, cost_usd, cost_known, request_status, created_at
		) VALUES (
			$1, $2, $3, $4, $5, $6, $7,
			$8, $9, $10, $11,
			$12, $13, $14, $15,
			$16, $17, $18, $19, $20
		)
		ON CONFLICT (namespace_id, agent_id, usage_id) DO NOTHING
	`,
		t.scope.NamespaceID, t.scope.AgentID, rec.ID, rec.ActorID, rec.ConversationID, rec.TurnID, rec.TaskID,
		rec.Scope, rec.Provider, rec.Model, string(rec.BillingSource),
		rec.InputTokens, rec.OutputTokens, rec.CacheReadTokens, rec.CacheWriteTokens,
		rec.EstimatedUSD, rec.CostUSD, rec.CostKnown, rec.RequestStatus, createdAt,
	)
	return mapPgError(err)
}

func (t *pgStoreTx) ListUsage(ctx context.Context, since time.Time, limit int) ([]nori.UsageRecord, error) {
	var b strings.Builder
	b.WriteString(`
		SELECT usage_id, namespace_id, agent_id, actor_id, conversation_id, turn_id, task_id,
		       scope, provider, model, billing_source,
		       input_tokens, output_tokens, cache_read_tokens, cache_write_tokens,
		       estimated_usd, cost_usd, cost_known, request_status, created_at
		  FROM nori_usage
		 WHERE namespace_id = $1
		   AND agent_id     = $2
	`)
	args := []any{t.scope.NamespaceID, t.scope.AgentID}
	argN := 3

	if !since.IsZero() {
		fmt.Fprintf(&b, " AND created_at >= $%d", argN)
		args = append(args, since.UTC())
		argN++
	}
	b.WriteString(" ORDER BY created_at DESC, usage_id DESC")
	if limit > 0 {
		fmt.Fprintf(&b, " LIMIT $%d", argN)
		args = append(args, limit)
	}

	rows, err := t.tx.Query(ctx, b.String(), args...)
	if err != nil {
		return nil, mapPgError(err)
	}
	defer rows.Close()

	var out []nori.UsageRecord
	for rows.Next() {
		var u nori.UsageRecord
		var billing string
		if err := rows.Scan(
			&u.ID,
			&u.NamespaceID,
			&u.AgentID,
			&u.ActorID,
			&u.ConversationID,
			&u.TurnID,
			&u.TaskID,
			&u.Scope,
			&u.Provider,
			&u.Model,
			&billing,
			&u.InputTokens,
			&u.OutputTokens,
			&u.CacheReadTokens,
			&u.CacheWriteTokens,
			&u.EstimatedUSD,
			&u.CostUSD,
			&u.CostKnown,
			&u.RequestStatus,
			&u.CreatedAt,
		); err != nil {
			return nil, mapPgError(err)
		}
		u.BillingSource = nori.BillingSource(billing)
		u.CreatedAt = u.CreatedAt.UTC()
		out = append(out, u)
	}
	if err := rows.Err(); err != nil {
		return nil, mapPgError(err)
	}
	return out, nil
}

func (t *pgStoreTx) SummarizeUsage(ctx context.Context, since time.Time) (nori.UsageSummary, error) {
	var sinceArg *time.Time
	if !since.IsZero() {
		s := since.UTC()
		sinceArg = &s
	}

	sum := nori.UsageSummary{
		NamespaceID: t.scope.NamespaceID,
	}
	err := t.tx.QueryRow(ctx, `
		SELECT
			COUNT(*)::bigint,
			COALESCE(SUM(input_tokens), 0)::bigint,
			COALESCE(SUM(output_tokens), 0)::bigint,
			COALESCE(SUM(cache_read_tokens), 0)::bigint,
			COALESCE(SUM(cache_write_tokens), 0)::bigint,
			COALESCE(SUM(CASE WHEN billing_source = 'platform' THEN cost_usd ELSE 0 END), 0)::double precision,
			COALESCE(SUM(CASE WHEN billing_source = 'byok' THEN cost_usd ELSE 0 END), 0)::double precision,
			COALESCE(SUM(CASE WHEN billing_source = 'local' THEN 1 ELSE 0 END), 0)::bigint
		  FROM nori_usage
		 WHERE namespace_id = $1
		   AND agent_id     = $2
		   AND ($3::timestamptz IS NULL OR created_at >= $3)
	`, t.scope.NamespaceID, t.scope.AgentID, sinceArg).Scan(
		&sum.TotalCalls,
		&sum.TotalInputTokens,
		&sum.TotalOutputTokens,
		&sum.TotalCacheReadTokens,
		&sum.TotalCacheWriteTokens,
		&sum.PlatformUSD,
		&sum.BYOKUSD,
		&sum.LocalCalls,
	)
	if err != nil {
		return nori.UsageSummary{}, mapPgError(err)
	}
	return sum, nil
}

func (t *pgStoreTx) ReserveQuota(ctx context.Context, req nori.QuotaRequest, now time.Time) (nori.QuotaReservation, error) {
	if req.NamespaceID != "" && req.NamespaceID != t.scope.NamespaceID {
		return nori.QuotaReservation{}, nori.ErrUnauthorized
	}
	if req.AgentID != "" && req.AgentID != t.scope.AgentID {
		return nori.QuotaReservation{}, nori.ErrUnauthorized
	}
	if req.WindowBucket == "" {
		return nori.QuotaReservation{}, fmt.Errorf("%w: window_bucket is required", nori.ErrInvalidID)
	}
	if req.ReservationID == "" {
		return nori.QuotaReservation{}, fmt.Errorf("%w: reservation_id is required", nori.ErrInvalidID)
	}
	if !nori.ValidID(req.ReservationID) {
		return nori.QuotaReservation{}, fmt.Errorf("%w: reservation_id %q", nori.ErrInvalidID, req.ReservationID)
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

	nowUTC := now.UTC()

	// Step 1: Claim idempotency slot in nori_quota_reservations first so concurrent
	// retries with the same reservation_id never double-increment the bucket.
	var insertedID string
	err := t.tx.QueryRow(ctx, `
		INSERT INTO nori_quota_reservations (
			namespace_id, window_bucket, reservation_id, agent_id,
			reserved_usd, reserved_tokens, reserved_calls, settled, created_at
		) VALUES ($1, $2, $3, $4, $5, $6, $7, false, $8)
		ON CONFLICT (namespace_id, reservation_id) DO NOTHING
		RETURNING reservation_id
	`,
		t.scope.NamespaceID, req.WindowBucket, req.ReservationID, t.scope.AgentID,
		estUSD, estTokens, estCalls, nowUTC,
	).Scan(&insertedID)
	if errors.Is(err, pgx.ErrNoRows) {
		// Existing reservation found: return idempotently without mutating the bucket.
		var existing nori.QuotaReservation
		if err := t.tx.QueryRow(ctx, `
			SELECT reservation_id, namespace_id, window_bucket, reserved_usd, reserved_tokens, reserved_calls
			  FROM nori_quota_reservations
			 WHERE namespace_id   = $1
			   AND reservation_id = $2
		`, t.scope.NamespaceID, req.ReservationID).Scan(
			&existing.ID,
			&existing.NamespaceID,
			&existing.WindowBucket,
			&existing.ReservedUSD,
			&existing.ReservedTokens,
			&existing.ReservedCalls,
		); err != nil {
			return nori.QuotaReservation{}, mapPgError(err)
		}
		return existing, nil
	}
	if err != nil {
		return nori.QuotaReservation{}, mapPgError(err)
	}

	// Step 2: Atomic conditional upsert on (namespace_id, window_bucket).
	// Under Postgres READ COMMITTED, concurrent callers serialize on the bucket row
	// conflict and re-evaluate the WHERE ceiling against committed totals.
	var newReservedUSD float64
	err = t.tx.QueryRow(ctx, `
		INSERT INTO nori_quota_buckets (
			namespace_id, window_bucket,
			reserved_usd, settled_usd,
			reserved_tokens, settled_tokens,
			call_count, updated_at
		)
		SELECT $1, $2, $3, 0, $4, 0, $5, $6
		 WHERE ($7::double precision <= 0 OR $3::double precision <= $7::double precision + $10::double precision)
		   AND ($8::bigint <= 0 OR $4::bigint <= $8::bigint)
		   AND ($9::bigint <= 0 OR $5::bigint <= $9::bigint)
		ON CONFLICT (namespace_id, window_bucket) DO UPDATE
		   SET reserved_usd    = nori_quota_buckets.reserved_usd + EXCLUDED.reserved_usd,
		       reserved_tokens = nori_quota_buckets.reserved_tokens + EXCLUDED.reserved_tokens,
		       call_count      = nori_quota_buckets.call_count + EXCLUDED.call_count,
		       updated_at      = EXCLUDED.updated_at
		 WHERE ($7::double precision <= 0 OR nori_quota_buckets.settled_usd + nori_quota_buckets.reserved_usd + EXCLUDED.reserved_usd <= $7::double precision + $10::double precision)
		   AND ($8::bigint <= 0 OR nori_quota_buckets.settled_tokens + nori_quota_buckets.reserved_tokens + EXCLUDED.reserved_tokens <= $8::bigint)
		   AND ($9::bigint <= 0 OR nori_quota_buckets.call_count + EXCLUDED.call_count <= $9::bigint)
		RETURNING reserved_usd
	`,
		t.scope.NamespaceID, req.WindowBucket,
		estUSD, estTokens, estCalls, nowUTC,
		req.MaxUSD, req.MaxTokens, req.MaxCalls, quotaFloatEpsilon,
	).Scan(&newReservedUSD)
	if errors.Is(err, pgx.ErrNoRows) {
		// Clean up reservation slot in case the caller catches ErrQuotaExceeded
		// inside a larger transaction without rolling back.
		_, _ = t.tx.Exec(ctx, `
			DELETE FROM nori_quota_reservations
			 WHERE namespace_id   = $1
			   AND reservation_id = $2
		`, t.scope.NamespaceID, req.ReservationID)
		return nori.QuotaReservation{}, nori.ErrQuotaExceeded
	}
	if err != nil {
		return nori.QuotaReservation{}, mapPgError(err)
	}

	return nori.QuotaReservation{
		ID:             req.ReservationID,
		NamespaceID:    t.scope.NamespaceID,
		WindowBucket:   req.WindowBucket,
		ReservedUSD:    estUSD,
		ReservedTokens: estTokens,
		ReservedCalls:  estCalls,
	}, nil
}

func (t *pgStoreTx) SettleQuota(ctx context.Context, settle nori.QuotaSettlement, now time.Time) error {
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

	actualUSD := settle.ActualUSD
	if actualUSD < 0 {
		actualUSD = 0
	}
	actualTokens := settle.ActualTokens
	if actualTokens < 0 {
		actualTokens = 0
	}
	nowUTC := now.UTC()

	var windowBucket string
	var reservedUSD float64
	var reservedTokens int64
	err := t.tx.QueryRow(ctx, `
		UPDATE nori_quota_reservations
		   SET settled       = true,
		       actual_usd    = $3,
		       actual_tokens = $4,
		       settled_at    = $5
		 WHERE namespace_id   = $1
		   AND reservation_id = $2
		   AND settled        = false
		RETURNING window_bucket, reserved_usd, reserved_tokens
	`, t.scope.NamespaceID, settle.ReservationID, actualUSD, actualTokens, nowUTC).Scan(
		&windowBucket, &reservedUSD, &reservedTokens,
	)
	if errors.Is(err, pgx.ErrNoRows) {
		var exists bool
		if err := t.tx.QueryRow(ctx, `
			SELECT EXISTS(
				SELECT 1 FROM nori_quota_reservations
				 WHERE namespace_id   = $1
				   AND reservation_id = $2
			)
		`, t.scope.NamespaceID, settle.ReservationID).Scan(&exists); err != nil {
			return mapPgError(err)
		}
		if exists {
			// Already settled: idempotent no-op.
			return nil
		}
		return nori.ErrNotFound
	}
	if err != nil {
		return mapPgError(err)
	}

	_, err = t.tx.Exec(ctx, `
		UPDATE nori_quota_buckets
		   SET reserved_usd    = CASE WHEN reserved_usd - $3 < $8 THEN 0 ELSE reserved_usd - $3 END,
		       settled_usd     = settled_usd + $4,
		       reserved_tokens = GREATEST(0, reserved_tokens - $5),
		       settled_tokens  = settled_tokens + $6,
		       updated_at      = $7
		 WHERE namespace_id  = $1
		   AND window_bucket = $2
	`,
		t.scope.NamespaceID, windowBucket,
		reservedUSD, actualUSD, reservedTokens, actualTokens, nowUTC, quotaFloatEpsilon,
	)
	return mapPgError(err)
}

func (t *pgStoreTx) GetQuotaBucket(ctx context.Context, windowBucket string) (store.QuotaBucketState, error) {
	if windowBucket == "" {
		return store.QuotaBucketState{}, fmt.Errorf("%w: window_bucket is required", nori.ErrInvalidID)
	}

	var b store.QuotaBucketState
	err := t.tx.QueryRow(ctx, `
		SELECT namespace_id, window_bucket,
		       reserved_usd, settled_usd,
		       reserved_tokens, settled_tokens,
		       call_count, updated_at
		  FROM nori_quota_buckets
		 WHERE namespace_id  = $1
		   AND window_bucket = $2
	`, t.scope.NamespaceID, windowBucket).Scan(
		&b.NamespaceID,
		&b.WindowBucket,
		&b.ReservedUSD,
		&b.SettledUSD,
		&b.ReservedTokens,
		&b.SettledTokens,
		&b.CallCount,
		&b.UpdatedAt,
	)
	if errors.Is(err, pgx.ErrNoRows) {
		return store.QuotaBucketState{
			NamespaceID:  t.scope.NamespaceID,
			WindowBucket: windowBucket,
		}, nil
	}
	if err != nil {
		return store.QuotaBucketState{}, mapPgError(err)
	}
	b.UpdatedAt = b.UpdatedAt.UTC()
	return b, nil
}
