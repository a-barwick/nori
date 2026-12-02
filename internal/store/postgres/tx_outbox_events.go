package postgres

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"sort"
	"strings"
	"time"

	"github.com/a-barwick/nori/internal/store"
	"github.com/a-barwick/nori/pkg/nori"
	"github.com/jackc/pgx/v5"
)

func (t *pgStoreTx) EnqueueOutbox(ctx context.Context, event nori.OutboxEvent) error {
	if event.ID == "" {
		return fmt.Errorf("%w: outbox event id is required", nori.ErrInvalidID)
	}
	if !nori.ValidID(event.ID) {
		return fmt.Errorf("%w: event_id %q", nori.ErrInvalidID, event.ID)
	}
	if event.Kind == "" {
		return fmt.Errorf("%w: outbox kind is required", nori.ErrInvalidID)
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

	createdAt := event.CreatedAt
	if createdAt.IsZero() {
		createdAt = time.Now().UTC()
	} else {
		createdAt = createdAt.UTC()
	}

	availableAt := event.AvailableAt
	if availableAt.IsZero() {
		availableAt = createdAt
	} else {
		availableAt = availableAt.UTC()
	}

	var deliveredAt *time.Time
	if event.DeliveredAt != nil {
		d := event.DeliveredAt.UTC()
		deliveredAt = &d
	}

	_, err := t.tx.Exec(ctx, `
		INSERT INTO nori_outbox (
			namespace_id, agent_id, event_id, conversation_id, turn_id,
			kind, payload, attempts, available_at, delivered_at, created_at
		) VALUES ($1, $2, $3, $4, $5, $6, $7, $8, $9, $10, $11)
		ON CONFLICT (namespace_id, agent_id, event_id) DO NOTHING
	`,
		t.scope.NamespaceID, t.scope.AgentID, event.ID, event.ConversationID, event.TurnID,
		event.Kind, normalizeJSON(event.Payload), event.Attempts, availableAt, deliveredAt, createdAt,
	)
	return mapPgError(err)
}

func (t *pgStoreTx) ClaimOutboxBatch(ctx context.Context, now time.Time, retryDelay time.Duration, limit int) ([]nori.OutboxEvent, error) {
	if limit <= 0 {
		limit = 50
	}
	if retryDelay < 0 {
		retryDelay = 0
	}
	nowUTC := now.UTC()
	nextAvailable := nowUTC.Add(retryDelay)

	rows, err := t.tx.Query(ctx, `
		WITH due AS (
			SELECT namespace_id, agent_id, event_id
			  FROM nori_outbox
			 WHERE namespace_id = $1
			   AND agent_id     = $2
			   AND delivered_at IS NULL
			   AND available_at <= $3
			 ORDER BY created_at ASC, event_id ASC
			 LIMIT $4
			 FOR UPDATE SKIP LOCKED
		)
		UPDATE nori_outbox o
		   SET attempts     = o.attempts + 1,
		       available_at = $5
		  FROM due
		 WHERE o.namespace_id = due.namespace_id
		   AND o.agent_id     = due.agent_id
		   AND o.event_id     = due.event_id
		RETURNING o.event_id, o.namespace_id, o.agent_id, o.conversation_id, o.turn_id,
		          o.kind, o.payload, o.attempts, o.available_at, o.delivered_at, o.created_at
	`, t.scope.NamespaceID, t.scope.AgentID, nowUTC, limit, nextAvailable)
	if err != nil {
		return nil, mapPgError(err)
	}
	defer rows.Close()

	var out []nori.OutboxEvent
	for rows.Next() {
		ev, err := scanOutboxEvent(rows)
		if err != nil {
			return nil, mapPgError(err)
		}
		out = append(out, ev)
	}
	if err := rows.Err(); err != nil {
		return nil, mapPgError(err)
	}

	sort.Slice(out, func(i, j int) bool {
		if !out[i].CreatedAt.Equal(out[j].CreatedAt) {
			return out[i].CreatedAt.Before(out[j].CreatedAt)
		}
		return out[i].ID < out[j].ID
	})
	return out, nil
}

func (t *pgStoreTx) MarkOutboxDelivered(ctx context.Context, eventID string, now time.Time) error {
	if !nori.ValidID(eventID) {
		return fmt.Errorf("%w: event_id %q", nori.ErrInvalidID, eventID)
	}

	tag, err := t.tx.Exec(ctx, `
		UPDATE nori_outbox
		   SET delivered_at = COALESCE(delivered_at, $4)
		 WHERE namespace_id = $1
		   AND agent_id     = $2
		   AND event_id     = $3
	`, t.scope.NamespaceID, t.scope.AgentID, eventID, now.UTC())
	if err != nil {
		return mapPgError(err)
	}
	if tag.RowsAffected() == 0 {
		return nori.ErrNotFound
	}
	return nil
}

func (t *pgStoreTx) ListOutbox(ctx context.Context, includeDelivered bool) ([]nori.OutboxEvent, error) {
	query := `
		SELECT event_id, namespace_id, agent_id, conversation_id, turn_id,
		       kind, payload, attempts, available_at, delivered_at, created_at
		  FROM nori_outbox
		 WHERE namespace_id = $1
		   AND agent_id     = $2
	`
	if !includeDelivered {
		query += " AND delivered_at IS NULL"
	}
	query += " ORDER BY created_at ASC, event_id ASC"

	rows, err := t.tx.Query(ctx, query, t.scope.NamespaceID, t.scope.AgentID)
	if err != nil {
		return nil, mapPgError(err)
	}
	defer rows.Close()

	var out []nori.OutboxEvent
	for rows.Next() {
		ev, err := scanOutboxEvent(rows)
		if err != nil {
			return nil, mapPgError(err)
		}
		out = append(out, ev)
	}
	if err := rows.Err(); err != nil {
		return nil, mapPgError(err)
	}
	return out, nil
}

func scanOutboxEvent(row pgx.Row) (nori.OutboxEvent, error) {
	var ev nori.OutboxEvent
	if err := row.Scan(
		&ev.ID,
		&ev.NamespaceID,
		&ev.AgentID,
		&ev.ConversationID,
		&ev.TurnID,
		&ev.Kind,
		&ev.Payload,
		&ev.Attempts,
		&ev.AvailableAt,
		&ev.DeliveredAt,
		&ev.CreatedAt,
	); err != nil {
		return nori.OutboxEvent{}, err
	}
	ev.Payload = normalizeJSON(ev.Payload)
	ev.AvailableAt = ev.AvailableAt.UTC()
	ev.CreatedAt = ev.CreatedAt.UTC()
	if ev.DeliveredAt != nil {
		d := ev.DeliveredAt.UTC()
		ev.DeliveredAt = &d
	}
	return ev, nil
}

func (t *pgStoreTx) AppendEvent(ctx context.Context, event nori.Event) (nori.Event, error) {
	if event.ID == "" {
		return nori.Event{}, fmt.Errorf("%w: event id is required", nori.ErrInvalidID)
	}
	if !nori.ValidID(event.ID) {
		return nori.Event{}, fmt.Errorf("%w: event_id %q", nori.ErrInvalidID, event.ID)
	}
	if event.Kind == "" {
		return nori.Event{}, fmt.Errorf("%w: event kind is required", nori.ErrInvalidID)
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

	createdAt := event.CreatedAt
	if createdAt.IsZero() {
		createdAt = time.Now().UTC()
	} else {
		createdAt = createdAt.UTC()
	}

	var out nori.Event
	err := t.tx.QueryRow(ctx, `
		INSERT INTO nori_events (
			namespace_id, agent_id, event_id, conversation_id, task_id, turn_id, kind, payload, created_at
		) VALUES ($1, $2, $3, $4, $5, $6, $7, $8, $9)
		ON CONFLICT (namespace_id, agent_id, event_id) DO NOTHING
		RETURNING seq, event_id, namespace_id, agent_id, conversation_id, task_id, turn_id, kind, payload, created_at
	`,
		t.scope.NamespaceID, t.scope.AgentID, event.ID, event.ConversationID,
		event.TaskID, event.TurnID, event.Kind, normalizeJSON(event.Payload), createdAt,
	).Scan(
		&out.Seq,
		&out.ID,
		&out.NamespaceID,
		&out.AgentID,
		&out.ConversationID,
		&out.TaskID,
		&out.TurnID,
		&out.Kind,
		&out.Payload,
		&out.CreatedAt,
	)
	if errors.Is(err, pgx.ErrNoRows) {
		// Idempotent replay of existing event_id.
		if err := t.tx.QueryRow(ctx, `
			SELECT seq, event_id, namespace_id, agent_id, conversation_id, task_id, turn_id, kind, payload, created_at
			  FROM nori_events
			 WHERE namespace_id = $1
			   AND agent_id     = $2
			   AND event_id     = $3
		`, t.scope.NamespaceID, t.scope.AgentID, event.ID).Scan(
			&out.Seq,
			&out.ID,
			&out.NamespaceID,
			&out.AgentID,
			&out.ConversationID,
			&out.TaskID,
			&out.TurnID,
			&out.Kind,
			&out.Payload,
			&out.CreatedAt,
		); err != nil {
			return nori.Event{}, mapPgError(err)
		}
		out.Payload = normalizeJSON(out.Payload)
		out.CreatedAt = out.CreatedAt.UTC()
		return out, nil
	}
	if err != nil {
		return nori.Event{}, mapPgError(err)
	}

	out.Payload = normalizeJSON(out.Payload)
	out.CreatedAt = out.CreatedAt.UTC()

	notifBytes, err := json.Marshal(store.EventNotification{
		NamespaceID:    out.NamespaceID,
		AgentID:        out.AgentID,
		ConversationID: out.ConversationID,
		Seq:            out.Seq,
	})
	if err != nil {
		return nori.Event{}, fmt.Errorf("postgres: marshal event notification: %w", err)
	}
	if _, err := t.tx.Exec(ctx, `SELECT pg_notify('nori_events', $1)`, string(notifBytes)); err != nil {
		return nori.Event{}, mapPgError(err)
	}

	return out, nil
}

func (t *pgStoreTx) ListEventsSince(ctx context.Context, conversationID string, afterSeq int64, limit int) ([]nori.Event, error) {
	var b strings.Builder
	b.WriteString(`
		SELECT seq, event_id, namespace_id, agent_id, conversation_id, task_id, turn_id, kind, payload, created_at
		  FROM nori_events
		 WHERE namespace_id = $1
		   AND agent_id     = $2
		   AND seq          > $3
	`)
	args := []any{t.scope.NamespaceID, t.scope.AgentID, afterSeq}
	argN := 4

	if conversationID != "" {
		fmt.Fprintf(&b, " AND conversation_id = $%d", argN)
		args = append(args, conversationID)
		argN++
	}
	b.WriteString(" ORDER BY seq ASC")
	if limit > 0 {
		fmt.Fprintf(&b, " LIMIT $%d", argN)
		args = append(args, limit)
	}

	rows, err := t.tx.Query(ctx, b.String(), args...)
	if err != nil {
		return nil, mapPgError(err)
	}
	defer rows.Close()

	var out []nori.Event
	for rows.Next() {
		var ev nori.Event
		if err := rows.Scan(
			&ev.Seq,
			&ev.ID,
			&ev.NamespaceID,
			&ev.AgentID,
			&ev.ConversationID,
			&ev.TaskID,
			&ev.TurnID,
			&ev.Kind,
			&ev.Payload,
			&ev.CreatedAt,
		); err != nil {
			return nil, mapPgError(err)
		}
		ev.Payload = normalizeJSON(ev.Payload)
		ev.CreatedAt = ev.CreatedAt.UTC()
		out = append(out, ev)
	}
	if err := rows.Err(); err != nil {
		return nil, mapPgError(err)
	}
	return out, nil
}
