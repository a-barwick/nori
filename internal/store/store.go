package store

import (
	"context"
	"encoding/json"
	"time"

	"github.com/a-barwick/nori/pkg/nori"
)

// Well-known record kinds stored in nori_records.
const (
	KindConversation    = "conversation"
	KindInput           = "input"
	KindTurn            = "turn"
	KindMessage         = "message"
	KindCoreMemory      = "core_memory"
	KindDailyLog        = "daily_log"
	KindWorkingMemory   = "working_memory"
	KindMemoryTombstone = "memory_tombstone"
	KindTask            = "task"
	KindToolCall        = "tool_call"
	KindPermissionRule  = "permission_rule"
	KindSkill           = "skill"
)

// Record is a versioned, audience-scoped JSON document persisted in nori_records.
type Record struct {
	NamespaceID   string          `json:"namespace_id"`
	AgentID       string          `json:"agent_id"`
	Kind          string          `json:"kind"`
	Key           string          `json:"key"`
	Visibility    nori.Visibility `json:"visibility"`
	SourceActorID string          `json:"source_actor_id,omitempty"`
	Revision      int64           `json:"revision"`
	Payload       json.RawMessage `json:"payload"`
	CreatedAt     time.Time       `json:"created_at"`
	UpdatedAt     time.Time       `json:"updated_at"`
}

// PutRecordOpts controls optimistic concurrency and creation semantics.
type PutRecordOpts struct {
	// CreateOnly rejects the write with nori.ErrConflict if a record already exists.
	CreateOnly bool
	// ExpectedRevision requires the existing record revision to equal this value
	// when > 0, otherwise failing with nori.ErrConflict.
	ExpectedRevision int64
}

// ListRecordsOpts filters records returned in deterministic ascending key order.
type ListRecordsOpts struct {
	Kind      string
	KeyPrefix string
	AfterKey  string
	Limit     int
}

// WakeRecord represents a scheduled due wake inside a scoped transaction.
type WakeRecord struct {
	NamespaceID string    `json:"namespace_id"`
	AgentID     string    `json:"agent_id"`
	LaneKey     string    `json:"lane_key"`
	DueAt       time.Time `json:"due_at"`
	Reason      string    `json:"reason,omitempty"`
	Generation  int64     `json:"generation"`
	CreatedAt   time.Time `json:"created_at"`
	UpdatedAt   time.Time `json:"updated_at"`
}

// QuotaBucketState reports the current atomic counters for a (namespace_id, window_bucket).
type QuotaBucketState struct {
	NamespaceID    string    `json:"namespace_id"`
	WindowBucket   string    `json:"window_bucket"`
	ReservedUSD    float64   `json:"reserved_usd"`
	SettledUSD     float64   `json:"settled_usd"`
	ReservedTokens int64     `json:"reserved_tokens"`
	SettledTokens  int64     `json:"settled_tokens"`
	CallCount      int64     `json:"call_count"`
	UpdatedAt      time.Time `json:"updated_at"`
}

// EventNotification is a lightweight wakeup emitted when a new nori_events row commits.
// It carries zero message payload so listeners fetch rows through RLS-scoped reads.
type EventNotification struct {
	NamespaceID    string `json:"namespace_id"`
	AgentID        string `json:"agent_id"`
	ConversationID string `json:"conversation_id,omitempty"`
	Seq            int64  `json:"seq"`
}

// Store is the canonical persistence contract implemented identically by
// internal/store/postgres and internal/store/memstore.
type Store interface {
	// WithTx executes fn inside a transaction scoped strictly to scope.
	// It rejects empty or invalid NamespaceID/AgentID and enforces RLS on every query.
	WithTx(ctx context.Context, scope nori.Scope, fn func(tx Tx) error) error

	// ClaimDueWake atomically claims one due wake across namespaces without BYPASSRLS
	// (via SECURITY DEFINER nori_claim_due_wake on Postgres) using the injected now
	// timestamp and returning only (namespace_id, agent_id, lane_key, lease_token).
	ClaimDueWake(ctx context.Context, now time.Time, workerID string, leaseTTL time.Duration) (nori.WakeClaim, bool, error)

	// SubscribeEvents returns a channel receiving lightweight event notifications
	// whenever nori_events rows commit. The channel closes when ctx is cancelled.
	SubscribeEvents(ctx context.Context) (<-chan EventNotification, error)

	// DeleteNamespace cascades deletion across all nori tables for scope.NamespaceID.
	// Requires scope.IsAdmin == true.
	DeleteNamespace(ctx context.Context, scope nori.Scope) error

	// ResetNamespaceData deletes records, leases, wakes, outbox entries, and events
	// for scope.NamespaceID while strictly preserving usage ledger rows, quota
	// buckets, and quota reservations. Requires scope.IsAdmin == true.
	ResetNamespaceData(ctx context.Context, scope nori.Scope) error

	// Close releases underlying connections and background listeners.
	Close() error
}

// Tx represents an active RLS-scoped storage transaction.
type Tx interface {
	// Records
	GetRecord(ctx context.Context, kind, key string) (Record, error)
	PutRecord(ctx context.Context, rec Record, opts PutRecordOpts) (Record, error)
	DeleteRecord(ctx context.Context, kind, key string, expectedRevision int64) error
	ListRecords(ctx context.Context, opts ListRecordsOpts) ([]Record, error)

	// Leases and wakes
	AcquireLease(ctx context.Context, laneKey, workerID string, now time.Time, ttl time.Duration) (nori.Lease, error)
	RenewLease(ctx context.Context, laneKey, token string, now time.Time, ttl time.Duration) (nori.Lease, error)
	VerifyLease(ctx context.Context, laneKey, token string, now time.Time) (nori.Lease, error)
	ReleaseLease(ctx context.Context, laneKey, token string) error
	ScheduleWake(ctx context.Context, laneKey string, dueAt, now time.Time, reason string) error
	ClearWake(ctx context.Context, laneKey string) error
	ListActiveLeases(ctx context.Context, now time.Time) ([]nori.Lease, error)
	ListDueWakes(ctx context.Context, now time.Time) ([]WakeRecord, error)

	// Durable outbox
	EnqueueOutbox(ctx context.Context, event nori.OutboxEvent) error
	ClaimOutboxBatch(ctx context.Context, now time.Time, retryDelay time.Duration, limit int) ([]nori.OutboxEvent, error)
	MarkOutboxDelivered(ctx context.Context, eventID string, now time.Time) error
	ListOutbox(ctx context.Context, includeDelivered bool) ([]nori.OutboxEvent, error)

	// Cross-process events (SSE Last-Event-ID replay)
	AppendEvent(ctx context.Context, event nori.Event) (nori.Event, error)
	ListEventsSince(ctx context.Context, conversationID string, afterSeq int64, limit int) ([]nori.Event, error)

	// Usage ledger and atomic bucketed QuotaGate
	RecordUsage(ctx context.Context, rec nori.UsageRecord) error
	ListUsage(ctx context.Context, since time.Time, limit int) ([]nori.UsageRecord, error)
	SummarizeUsage(ctx context.Context, since time.Time) (nori.UsageSummary, error)
	ReserveQuota(ctx context.Context, req nori.QuotaRequest, now time.Time) (nori.QuotaReservation, error)
	SettleQuota(ctx context.Context, settle nori.QuotaSettlement, now time.Time) error
	GetQuotaBucket(ctx context.Context, windowBucket string) (QuotaBucketState, error)
}
