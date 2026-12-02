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

func (t *pgStoreTx) GetRecord(ctx context.Context, kind, key string) (store.Record, error) {
	if kind == "" || key == "" {
		return store.Record{}, fmt.Errorf("%w: kind and key are required", nori.ErrInvalidID)
	}

	var rec store.Record
	var vis string
	err := t.tx.QueryRow(ctx, `
		SELECT namespace_id, agent_id, kind, record_key, visibility, source_actor_id,
		       revision, payload, created_at, updated_at
		  FROM nori_records
		 WHERE namespace_id = $1
		   AND agent_id     = $2
		   AND kind         = $3
		   AND record_key   = $4
	`, t.scope.NamespaceID, t.scope.AgentID, kind, key).Scan(
		&rec.NamespaceID,
		&rec.AgentID,
		&rec.Kind,
		&rec.Key,
		&vis,
		&rec.SourceActorID,
		&rec.Revision,
		&rec.Payload,
		&rec.CreatedAt,
		&rec.UpdatedAt,
	)
	if errors.Is(err, pgx.ErrNoRows) {
		return store.Record{}, nori.ErrNotFound
	}
	if err != nil {
		return store.Record{}, mapPgError(err)
	}
	rec.Visibility = nori.Visibility(vis)
	rec.Payload = normalizeJSON(rec.Payload)
	rec.CreatedAt = rec.CreatedAt.UTC()
	rec.UpdatedAt = rec.UpdatedAt.UTC()
	return rec, nil
}

func (t *pgStoreTx) PutRecord(ctx context.Context, rec store.Record, opts store.PutRecordOpts) (store.Record, error) {
	if rec.Kind == "" || rec.Key == "" {
		return store.Record{}, fmt.Errorf("%w: kind and key are required", nori.ErrInvalidID)
	}
	if rec.NamespaceID != "" && rec.NamespaceID != t.scope.NamespaceID {
		return store.Record{}, nori.ErrUnauthorized
	}
	if rec.AgentID != "" && rec.AgentID != t.scope.AgentID {
		return store.Record{}, nori.ErrUnauthorized
	}
	if rec.Visibility == "" {
		rec.Visibility = nori.VisibilityAgentShared
	}
	if !rec.Visibility.Valid() {
		return store.Record{}, fmt.Errorf("%w: visibility %q", nori.ErrInvalidID, rec.Visibility)
	}
	if rec.SourceActorID != "" && !nori.ValidID(rec.SourceActorID) {
		return store.Record{}, fmt.Errorf("%w: source_actor_id %q", nori.ErrInvalidID, rec.SourceActorID)
	}

	now := rec.UpdatedAt
	if now.IsZero() {
		now = rec.CreatedAt
	}
	if now.IsZero() {
		now = time.Now().UTC()
	}
	now = now.UTC()

	createdAt := rec.CreatedAt
	if createdAt.IsZero() {
		createdAt = now
	} else {
		createdAt = createdAt.UTC()
	}

	payload := normalizeJSON(rec.Payload)

	var out store.Record
	var vis string
	var err error

	switch {
	case opts.CreateOnly:
		err = t.tx.QueryRow(ctx, `
			INSERT INTO nori_records (
				namespace_id, agent_id, kind, record_key,
				visibility, source_actor_id, revision, payload, created_at, updated_at
			) VALUES ($1, $2, $3, $4, $5, $6, 1, $7, $8, $9)
			RETURNING namespace_id, agent_id, kind, record_key, visibility, source_actor_id,
			          revision, payload, created_at, updated_at
		`,
			t.scope.NamespaceID, t.scope.AgentID, rec.Kind, rec.Key,
			string(rec.Visibility), rec.SourceActorID, payload, createdAt, now,
		).Scan(
			&out.NamespaceID, &out.AgentID, &out.Kind, &out.Key,
			&vis, &out.SourceActorID, &out.Revision, &out.Payload,
			&out.CreatedAt, &out.UpdatedAt,
		)
		if err != nil {
			return store.Record{}, mapPgError(err)
		}

	case opts.ExpectedRevision > 0:
		err = t.tx.QueryRow(ctx, `
			UPDATE nori_records
			   SET visibility      = $5,
			       source_actor_id = $6,
			       revision        = revision + 1,
			       payload         = $7,
			       updated_at      = $8
			 WHERE namespace_id = $1
			   AND agent_id     = $2
			   AND kind         = $3
			   AND record_key   = $4
			   AND revision     = $9
			RETURNING namespace_id, agent_id, kind, record_key, visibility, source_actor_id,
			          revision, payload, created_at, updated_at
		`,
			t.scope.NamespaceID, t.scope.AgentID, rec.Kind, rec.Key,
			string(rec.Visibility), rec.SourceActorID, payload, now, opts.ExpectedRevision,
		).Scan(
			&out.NamespaceID, &out.AgentID, &out.Kind, &out.Key,
			&vis, &out.SourceActorID, &out.Revision, &out.Payload,
			&out.CreatedAt, &out.UpdatedAt,
		)
		if errors.Is(err, pgx.ErrNoRows) {
			return store.Record{}, nori.ErrConflict
		}
		if err != nil {
			return store.Record{}, mapPgError(err)
		}

	default:
		err = t.tx.QueryRow(ctx, `
			INSERT INTO nori_records (
				namespace_id, agent_id, kind, record_key,
				visibility, source_actor_id, revision, payload, created_at, updated_at
			) VALUES ($1, $2, $3, $4, $5, $6, 1, $7, $8, $9)
			ON CONFLICT (namespace_id, agent_id, kind, record_key) DO UPDATE
			   SET visibility      = EXCLUDED.visibility,
			       source_actor_id = EXCLUDED.source_actor_id,
			       revision        = nori_records.revision + 1,
			       payload         = EXCLUDED.payload,
			       updated_at      = EXCLUDED.updated_at
			RETURNING namespace_id, agent_id, kind, record_key, visibility, source_actor_id,
			          revision, payload, created_at, updated_at
		`,
			t.scope.NamespaceID, t.scope.AgentID, rec.Kind, rec.Key,
			string(rec.Visibility), rec.SourceActorID, payload, createdAt, now,
		).Scan(
			&out.NamespaceID, &out.AgentID, &out.Kind, &out.Key,
			&vis, &out.SourceActorID, &out.Revision, &out.Payload,
			&out.CreatedAt, &out.UpdatedAt,
		)
		if err != nil {
			return store.Record{}, mapPgError(err)
		}
	}

	out.Visibility = nori.Visibility(vis)
	out.Payload = normalizeJSON(out.Payload)
	out.CreatedAt = out.CreatedAt.UTC()
	out.UpdatedAt = out.UpdatedAt.UTC()
	return out, nil
}

func (t *pgStoreTx) DeleteRecord(ctx context.Context, kind, key string, expectedRevision int64) error {
	if kind == "" || key == "" {
		return fmt.Errorf("%w: kind and key are required", nori.ErrInvalidID)
	}

	if expectedRevision > 0 {
		tag, err := t.tx.Exec(ctx, `
			DELETE FROM nori_records
			 WHERE namespace_id = $1
			   AND agent_id     = $2
			   AND kind         = $3
			   AND record_key   = $4
			   AND revision     = $5
		`, t.scope.NamespaceID, t.scope.AgentID, kind, key, expectedRevision)
		if err != nil {
			return mapPgError(err)
		}
		if tag.RowsAffected() == 1 {
			return nil
		}

		var exists bool
		if err := t.tx.QueryRow(ctx, `
			SELECT EXISTS(
				SELECT 1 FROM nori_records
				 WHERE namespace_id = $1
				   AND agent_id     = $2
				   AND kind         = $3
				   AND record_key   = $4
			)
		`, t.scope.NamespaceID, t.scope.AgentID, kind, key).Scan(&exists); err != nil {
			return mapPgError(err)
		}
		if exists {
			return nori.ErrConflict
		}
		return nori.ErrNotFound
	}

	tag, err := t.tx.Exec(ctx, `
		DELETE FROM nori_records
		 WHERE namespace_id = $1
		   AND agent_id     = $2
		   AND kind         = $3
		   AND record_key   = $4
	`, t.scope.NamespaceID, t.scope.AgentID, kind, key)
	if err != nil {
		return mapPgError(err)
	}
	if tag.RowsAffected() == 0 {
		return nori.ErrNotFound
	}
	return nil
}

func (t *pgStoreTx) ListRecords(ctx context.Context, opts store.ListRecordsOpts) ([]store.Record, error) {
	var b strings.Builder
	b.WriteString(`
		SELECT namespace_id, agent_id, kind, record_key, visibility, source_actor_id,
		       revision, payload, created_at, updated_at
		  FROM nori_records
		 WHERE namespace_id = $1
		   AND agent_id     = $2
	`)
	args := []any{t.scope.NamespaceID, t.scope.AgentID}
	argN := 3

	if opts.Kind != "" {
		fmt.Fprintf(&b, " AND kind = $%d", argN)
		args = append(args, opts.Kind)
		argN++
	}
	if opts.KeyPrefix != "" {
		fmt.Fprintf(&b, " AND starts_with(record_key, $%d)", argN)
		args = append(args, opts.KeyPrefix)
		argN++
	}
	if opts.AfterKey != "" {
		fmt.Fprintf(&b, " AND record_key > $%d", argN)
		args = append(args, opts.AfterKey)
		argN++
	}

	b.WriteString(" ORDER BY record_key ASC, kind ASC")
	if opts.Limit > 0 {
		fmt.Fprintf(&b, " LIMIT $%d", argN)
		args = append(args, opts.Limit)
	}

	rows, err := t.tx.Query(ctx, b.String(), args...)
	if err != nil {
		return nil, mapPgError(err)
	}
	defer rows.Close()

	var out []store.Record
	for rows.Next() {
		var rec store.Record
		var vis string
		if err := rows.Scan(
			&rec.NamespaceID,
			&rec.AgentID,
			&rec.Kind,
			&rec.Key,
			&vis,
			&rec.SourceActorID,
			&rec.Revision,
			&rec.Payload,
			&rec.CreatedAt,
			&rec.UpdatedAt,
		); err != nil {
			return nil, mapPgError(err)
		}
		rec.Visibility = nori.Visibility(vis)
		rec.Payload = normalizeJSON(rec.Payload)
		rec.CreatedAt = rec.CreatedAt.UTC()
		rec.UpdatedAt = rec.UpdatedAt.UTC()
		out = append(out, rec)
	}
	if err := rows.Err(); err != nil {
		return nil, mapPgError(err)
	}
	return out, nil
}
