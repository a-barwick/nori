package nori

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"time"
)

// EffectClass classifies the side-effect safety of an Extension tool for crash recovery.
type EffectClass string

const (
	// EffectRead has no external side effects and may be safely retried after a crash.
	EffectRead EffectClass = "read"
	// EffectIdempotentWrite mutates state safely when retried with the same IdempotencyKey.
	EffectIdempotentWrite EffectClass = "idempotent_write"
	// EffectNonRetryableExternal triggers a non-idempotent external action; crash
	// recovery must never replay it automatically without explicit confirmation.
	EffectNonRetryableExternal EffectClass = "non_retryable_external"
)

// Valid reports whether e is a recognized EffectClass.
func (e EffectClass) Valid() bool {
	return e == EffectRead || e == EffectIdempotentWrite || e == EffectNonRetryableExternal
}

// ToolIdempotencyKey computes the deterministic key sha256(task_id, step, call_id)
// passed to Extensions and persisted in tool call records.
func ToolIdempotencyKey(taskID string, step int, callID string) string {
	sum := sha256.Sum256([]byte(fmt.Sprintf("%s\x00%d\x00%s", taskID, step, callID)))
	return hex.EncodeToString(sum[:])
}

// FormattingConfig declares output formatting capabilities of a host surface.
type FormattingConfig struct {
	// SupportsCards enables structured card formatting rules when supplied by a host surface.
	SupportsCards bool `json:"supports_cards,omitempty"`
	// MaxInlineWords sets the word threshold for short inline replies (default 200).
	MaxInlineWords int `json:"max_inline_words,omitempty"`
	// FormatInstructions holds optional host-supplied output format rules.
	FormatInstructions string `json:"format_instructions,omitempty"`
}

// ModelResolver resolves the model client, billing source, credentials, and
// rate policy for a given (namespace_id, agent_id, actor_id, scope).
type ModelResolver interface {
	ResolveModel(ctx context.Context, target ModelTarget) (ResolvedModel, error)
}

// QuotaGate enforces lock-free atomic budget reservations backed by
// (namespace_id, window_bucket) counters and records usage ledger rows.
type QuotaGate interface {
	Reserve(ctx context.Context, req QuotaRequest) (QuotaReservation, error)
	Settle(ctx context.Context, settle QuotaSettlement) error
	RecordUsage(ctx context.Context, rec UsageRecord) error
}

// ContextRequest passes per-turn metadata to a ContextProvider.
type ContextRequest struct {
	Scope    Scope     `json:"scope"`
	Audience Audience  `json:"audience"`
	Input    Input     `json:"input"`
	Now      time.Time `json:"now"`
}

// ContextProvider supplies advisory JSON context for a turn under a 500 ms
// deadline with a fail-open skip policy.
type ContextProvider interface {
	Name() string
	Provide(ctx context.Context, req ContextRequest) (json.RawMessage, error)
}

// TurnObserver receives durable callbacks dispatched from nori_outbox with
// at-least-once delivery and an event_id idempotency token.
type TurnObserver interface {
	Name() string
	OnTurnEvent(ctx context.Context, event OutboxEvent) error
}

// ToolCallContext provides deterministic execution metadata to an Extension tool.
type ToolCallContext struct {
	Scope          Scope       `json:"scope"`
	TaskID         string      `json:"task_id"`
	Step           int         `json:"step"`
	CallID         string      `json:"call_id"`
	IdempotencyKey string      `json:"idempotency_key"`
	EffectClass    EffectClass `json:"effect_class"`
	Tainted        bool        `json:"tainted"`
	Now            time.Time   `json:"now"`
}

// ExtensionTool defines one host-registered tool and its execution handler.
type ExtensionTool struct {
	Spec          ToolSpec
	EffectClass   EffectClass
	NeedsApproval bool
	// Destructive marks tools blocked during tainted runs after untrusted external reads.
	Destructive bool
	// UntrustedOutput marks tools whose output taints the task run (e.g. web search/fetch).
	UntrustedOutput bool
	Handler         func(ctx context.Context, call ToolCallContext, args json.RawMessage) (json.RawMessage, error)
}

// Extension supplies host-specific tools to the runtime.
type Extension interface {
	Name() string
	Tools(ctx context.Context, scope Scope) ([]ExtensionTool, error)
}

// Surface configures host identity, knowledge, formatting, models, quotas,
// advisory context providers, durable turn observers, and extensions.
type Surface struct {
	Identity         string
	SurfaceKnowledge string
	Formatting       FormattingConfig
	Capabilities     []string
	ModelResolver    ModelResolver
	QuotaGate        QuotaGate
	ContextProviders []ContextProvider
	TurnObservers    []TurnObserver
	Extensions       []Extension
}
