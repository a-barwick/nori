package postgres

import (
	"context"
	"errors"
	"fmt"
	"strings"
	"time"

	"github.com/a-barwick/nori/internal/store"
	"github.com/a-barwick/nori/pkg/nori"
	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"
)

func (t *pgStoreTx) AcquireLease(ctx context.Context, laneKey, workerID string, now time.Time, ttl time.Duration) (nori.Lease, error) {
	if !nori.ValidLaneKey(laneKey) {
		return nori.Lease{}, fmt.Errorf("%w: lane_key %q", nori.ErrInvalidID, laneKey)
	}
	if strings.TrimSpace(workerID) == "" {
		return nori.Lease{}, fmt.Errorf("%w: worker_id is required", nori.ErrInvalidID)
	}
	if ttl <= 0 {
		ttl = 30 * time.Second
	}

	nowUTC := now.UTC()
	expiresAt := nowUTC.Add(ttl)
	token := uuid.NewString()

	var lease nori.Lease
	err := t.tx.QueryRow(ctx, `
		INSERT INTO nori_task_leases (
			namespace_id, agent_id, lane_key, lease_token, worker_id, expires_at, updated_at
		) VALUES ($1, $2, $3, $4, $5, $6, $7)
		ON CONFLICT (namespace_id, agent_id, lane_key) DO UPDATE
		   SET lease_token = EXCLUDED.lease_token,
		       worker_id   = EXCLUDED.worker_id,
		       expires_at  = EXCLUDED.expires_at,
		       updated_at  = EXCLUDED.updated_at
		 WHERE nori_task_leases.expires_at <= $7
		RETURNING namespace_id, agent_id, lane_key, lease_token, worker_id, expires_at, updated_at
	`,
		t.scope.NamespaceID, t.scope.AgentID, laneKey, token, workerID, expiresAt, nowUTC,
	).Scan(
		&lease.NamespaceID,
		&lease.AgentID,
		&lease.LaneKey,
		&lease.Token,
		&lease.WorkerID,
		&lease.ExpiresAt,
		&lease.UpdatedAt,
	)
	if errors.Is(err, pgx.ErrNoRows) {
		return nori.Lease{}, nori.ErrLeaseHeld
	}
	if err != nil {
		return nori.Lease{}, mapPgError(err)
	}
	lease.ExpiresAt = lease.ExpiresAt.UTC()
	lease.UpdatedAt = lease.UpdatedAt.UTC()
	return lease, nil
}

func (t *pgStoreTx) RenewLease(ctx context.Context, laneKey, token string, now time.Time, ttl time.Duration) (nori.Lease, error) {
	if !nori.ValidLaneKey(laneKey) || token == "" {
		return nori.Lease{}, nori.ErrLeaseLost
	}
	if ttl <= 0 {
		ttl = 30 * time.Second
	}

	nowUTC := now.UTC()
	expiresAt := nowUTC.Add(ttl)

	var lease nori.Lease
	err := t.tx.QueryRow(ctx, `
		UPDATE nori_task_leases
		   SET expires_at = $5,
		       updated_at = $6
		 WHERE namespace_id = $1
		   AND agent_id     = $2
		   AND lane_key     = $3
		   AND lease_token  = $4
		   AND expires_at   > $6
		RETURNING namespace_id, agent_id, lane_key, lease_token, worker_id, expires_at, updated_at
	`,
		t.scope.NamespaceID, t.scope.AgentID, laneKey, token, expiresAt, nowUTC,
	).Scan(
		&lease.NamespaceID,
		&lease.AgentID,
		&lease.LaneKey,
		&lease.Token,
		&lease.WorkerID,
		&lease.ExpiresAt,
		&lease.UpdatedAt,
	)
	if errors.Is(err, pgx.ErrNoRows) {
		return nori.Lease{}, nori.ErrLeaseLost
	}
	if err != nil {
		return nori.Lease{}, mapPgError(err)
	}

	if _, err := t.tx.Exec(ctx, `
		UPDATE nori_wakes
		   SET due_at     = GREATEST(due_at, $4),
		       updated_at = $5
		 WHERE namespace_id = $1
		   AND agent_id     = $2
		   AND lane_key     = $3
	`, t.scope.NamespaceID, t.scope.AgentID, laneKey, expiresAt, nowUTC); err != nil {
		return nori.Lease{}, mapPgError(err)
	}

	lease.ExpiresAt = lease.ExpiresAt.UTC()
	lease.UpdatedAt = lease.UpdatedAt.UTC()
	return lease, nil
}

func (t *pgStoreTx) VerifyLease(ctx context.Context, laneKey, token string, now time.Time) (nori.Lease, error) {
	if !nori.ValidLaneKey(laneKey) || token == "" {
		return nori.Lease{}, nori.ErrLeaseLost
	}

	var lease nori.Lease
	err := t.tx.QueryRow(ctx, `
		SELECT namespace_id, agent_id, lane_key, lease_token, worker_id, expires_at, updated_at
		  FROM nori_task_leases
		 WHERE namespace_id = $1
		   AND agent_id     = $2
		   AND lane_key     = $3
		   AND lease_token  = $4
		   AND expires_at   > $5
	`, t.scope.NamespaceID, t.scope.AgentID, laneKey, token, now.UTC()).Scan(
		&lease.NamespaceID,
		&lease.AgentID,
		&lease.LaneKey,
		&lease.Token,
		&lease.WorkerID,
		&lease.ExpiresAt,
		&lease.UpdatedAt,
	)
	if errors.Is(err, pgx.ErrNoRows) {
		return nori.Lease{}, nori.ErrLeaseLost
	}
	if err != nil {
		return nori.Lease{}, mapPgError(err)
	}
	lease.ExpiresAt = lease.ExpiresAt.UTC()
	lease.UpdatedAt = lease.UpdatedAt.UTC()
	return lease, nil
}

func (t *pgStoreTx) ReleaseLease(ctx context.Context, laneKey, token string) error {
	if !nori.ValidLaneKey(laneKey) || token == "" {
		return nori.ErrLeaseLost
	}

	tag, err := t.tx.Exec(ctx, `
		DELETE FROM nori_task_leases
		 WHERE namespace_id = $1
		   AND agent_id     = $2
		   AND lane_key     = $3
		   AND lease_token  = $4
	`, t.scope.NamespaceID, t.scope.AgentID, laneKey, token)
	if err != nil {
		return mapPgError(err)
	}
	if tag.RowsAffected() == 0 {
		return nori.ErrLeaseLost
	}
	return nil
}

func (t *pgStoreTx) ScheduleWake(ctx context.Context, laneKey string, dueAt, now time.Time, reason string) error {
	if !nori.ValidLaneKey(laneKey) {
		return fmt.Errorf("%w: lane_key %q", nori.ErrInvalidID, laneKey)
	}

	dueUTC := dueAt.UTC()
	nowUTC := now.UTC()

	_, err := t.tx.Exec(ctx, `
		INSERT INTO nori_wakes (
			namespace_id, agent_id, lane_key, due_at, reason, generation, created_at, updated_at
		) VALUES ($1, $2, $3, $4, $5, 1, $6, $6)
		ON CONFLICT (namespace_id, agent_id, lane_key) DO UPDATE
		   SET due_at     = LEAST(nori_wakes.due_at, EXCLUDED.due_at),
		       reason     = CASE WHEN EXCLUDED.reason <> '' THEN EXCLUDED.reason ELSE nori_wakes.reason END,
		       generation = nori_wakes.generation + 1,
		       updated_at = EXCLUDED.updated_at
	`, t.scope.NamespaceID, t.scope.AgentID, laneKey, dueUTC, reason, nowUTC)
	return mapPgError(err)
}

func (t *pgStoreTx) ClearWake(ctx context.Context, laneKey string) error {
	if !nori.ValidLaneKey(laneKey) {
		return fmt.Errorf("%w: lane_key %q", nori.ErrInvalidID, laneKey)
	}

	_, err := t.tx.Exec(ctx, `
		DELETE FROM nori_wakes
		 WHERE namespace_id = $1
		   AND agent_id     = $2
		   AND lane_key     = $3
	`, t.scope.NamespaceID, t.scope.AgentID, laneKey)
	return mapPgError(err)
}

func (t *pgStoreTx) ListActiveLeases(ctx context.Context, now time.Time) ([]nori.Lease, error) {
	rows, err := t.tx.Query(ctx, `
		SELECT namespace_id, agent_id, lane_key, lease_token, worker_id, expires_at, updated_at
		  FROM nori_task_leases
		 WHERE namespace_id = $1
		   AND agent_id     = $2
		   AND expires_at   > $3
		 ORDER BY lane_key ASC
	`, t.scope.NamespaceID, t.scope.AgentID, now.UTC())
	if err != nil {
		return nil, mapPgError(err)
	}
	defer rows.Close()

	var out []nori.Lease
	for rows.Next() {
		var l nori.Lease
		if err := rows.Scan(
			&l.NamespaceID,
			&l.AgentID,
			&l.LaneKey,
			&l.Token,
			&l.WorkerID,
			&l.ExpiresAt,
			&l.UpdatedAt,
		); err != nil {
			return nil, mapPgError(err)
		}
		l.ExpiresAt = l.ExpiresAt.UTC()
		l.UpdatedAt = l.UpdatedAt.UTC()
		out = append(out, l)
	}
	if err := rows.Err(); err != nil {
		return nil, mapPgError(err)
	}
	return out, nil
}

func (t *pgStoreTx) ListDueWakes(ctx context.Context, now time.Time) ([]store.WakeRecord, error) {
	rows, err := t.tx.Query(ctx, `
		SELECT namespace_id, agent_id, lane_key, due_at, reason, generation, created_at, updated_at
		  FROM nori_wakes
		 WHERE namespace_id = $1
		   AND agent_id     = $2
		   AND due_at      <= $3
		 ORDER BY due_at ASC, lane_key ASC
	`, t.scope.NamespaceID, t.scope.AgentID, now.UTC())
	if err != nil {
		return nil, mapPgError(err)
	}
	defer rows.Close()

	var out []store.WakeRecord
	for rows.Next() {
		var w store.WakeRecord
		if err := rows.Scan(
			&w.NamespaceID,
			&w.AgentID,
			&w.LaneKey,
			&w.DueAt,
			&w.Reason,
			&w.Generation,
			&w.CreatedAt,
			&w.UpdatedAt,
		); err != nil {
			return nil, mapPgError(err)
		}
		w.DueAt = w.DueAt.UTC()
		w.CreatedAt = w.CreatedAt.UTC()
		w.UpdatedAt = w.UpdatedAt.UTC()
		out = append(out, w)
	}
	if err := rows.Err(); err != nil {
		return nil, mapPgError(err)
	}
	return out, nil
}
