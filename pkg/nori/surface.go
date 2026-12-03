package nori

import (
	"bytes"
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
	// StripStreamTags lists XML-like tag names whose opening/closing markup is
	// stripped and held back during live token.delta streaming so raw markup
	// never flashes mid-stream. When empty and SupportsCards is true, structured
	// card tags are stripped automatically during streaming.
	StripStreamTags []string `json:"strip_stream_tags,omitempty"`
	// ExtractParts optionally extracts opaque structured message parts out of
	// assistant prose during turn settlement, task completion, and host-posted
	// assistant messages without coupling nori to host-specific markup syntax.
	ExtractParts func(text string) (cleanText string, parts []json.RawMessage) `json:"-"`
	// FallbackToolAck optionally formats a brief acknowledgment when a model
	// emits non-silent outer tool calls with empty text and those tool calls
	// succeed. When nil, the engine uses a neutral default acknowledgment.
	FallbackToolAck func(toolNames []string) string `json:"-"`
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
	Scope             Scope           `json:"scope"`
	TaskID            string          `json:"task_id"`
	Step              int             `json:"step"`
	CallID            string          `json:"call_id"`
	IdempotencyKey    string          `json:"idempotency_key"`
	EffectClass       EffectClass     `json:"effect_class"`
	Tainted           bool            `json:"tainted"`
	OriginalArguments json.RawMessage `json:"original_arguments,omitempty"`
	Now               time.Time       `json:"now"`

	partEmitter func(json.RawMessage)
}

// WithPartEmitter returns a shallow copy of call wired to emit opaque message
// parts to emit when the tool handler calls EmitPart or AttachParts.
func WithPartEmitter(call ToolCallContext, emit func(json.RawMessage)) ToolCallContext {
	call.partEmitter = emit
	return call
}

// EmitPart emits one opaque JSON message part to be persisted with the tool
// execution and attached to the settled assistant message. Invalid or empty
// JSON payloads are ignored; valid payloads are defensively deep-copied.
func (c ToolCallContext) EmitPart(part json.RawMessage) {
	if c.partEmitter == nil {
		return
	}
	trimmed := bytes.TrimSpace(part)
	if len(trimmed) == 0 || !json.Valid(trimmed) {
		return
	}
	var buf bytes.Buffer
	if err := json.Compact(&buf, trimmed); err == nil {
		cp := make(json.RawMessage, buf.Len())
		copy(cp, buf.Bytes())
		c.partEmitter(cp)
		return
	}
	cp := make(json.RawMessage, len(trimmed))
	copy(cp, trimmed)
	c.partEmitter(cp)
}

// AttachParts emits one or more opaque JSON message parts in order.
func (c ToolCallContext) AttachParts(parts ...json.RawMessage) {
	for _, p := range parts {
		c.EmitPart(p)
	}
}

// ExtensionTool defines one host-registered tool and its execution handler.
type ExtensionTool struct {
	Spec          ToolSpec
	EffectClass   EffectClass
	NeedsApproval bool
	// DirectTurn opts this tool into inline execution inside a foreground
	// ConversationRunner turn (eliminating background task dispatch latency).
	// Honored ONLY when (EffectClass == EffectRead || EffectClass == EffectIdempotentWrite)
	// and !NeedsApproval.
	DirectTurn bool
	// Destructive marks tools blocked during tainted runs after untrusted external reads.
	Destructive bool
	// UntrustedOutput marks tools whose output taints the task run (e.g. web search/fetch).
	UntrustedOutput bool
	// Capability groups related tools under a named capability for capability_load.
	Capability string
	// CapabilityTitle is a human-readable title for the capability group.
	CapabilityTitle string
	// CapabilityInstructions holds optional usage guidance returned by capability_load.
	CapabilityInstructions string
	// Discoverable defers exposing this tool's full schema in TaskRunner until
	// capability_load is called for its capability.
	Discoverable bool
	// Source identifies the host extension or integration providing this tool.
	Source  string
	Handler func(ctx context.Context, call ToolCallContext, args json.RawMessage) (json.RawMessage, error)
}

// DirectTurnEligible reports whether t is permitted to run inline inside a
// foreground ConversationRunner turn.
func (t ExtensionTool) DirectTurnEligible() bool {
	return t.DirectTurn &&
		!t.NeedsApproval &&
		(t.EffectClass == EffectRead || t.EffectClass == EffectIdempotentWrite)
}

// Extension supplies host-specific tools to the runtime.
type Extension interface {
	Name() string
	Tools(ctx context.Context, scope Scope) ([]ExtensionTool, error)
}

// PermissionDecision is the outcome of evaluating permissions for a tool invocation.
type PermissionDecision string

const (
	PermissionAllow PermissionDecision = "allow"
	PermissionAsk   PermissionDecision = "ask"
	PermissionDeny  PermissionDecision = "deny"
)

// PermissionCheckRequest supplies context for evaluating whether an extension
// tool invocation is allowed, denied, or requires user approval/input.
type PermissionCheckRequest struct {
	Scope          Scope           `json:"scope"`
	Task           TaskRun         `json:"task"`
	ConversationID string          `json:"conversation_id,omitempty"`
	TurnID         string          `json:"turn_id,omitempty"`
	Tool           ExtensionTool   `json:"-"`
	ToolName       string          `json:"tool_name"`
	CallID         string          `json:"call_id"`
	Step           int             `json:"step"`
	EffectClass    EffectClass     `json:"effect_class"`
	Arguments      json.RawMessage `json:"arguments,omitempty"`
	Tainted        bool            `json:"tainted,omitempty"`
}

// PermissionCheckResult is returned by Surface.PermissionEvaluator to allow,
// deny, or pause a tool call for user approval/interaction with structured metadata.
type PermissionCheckResult struct {
	Decision     PermissionDecision   `json:"decision"`
	Reason       string               `json:"reason,omitempty"`
	Kind         string               `json:"kind,omitempty"`
	Prompt       string               `json:"prompt,omitempty"`
	InputType    string               `json:"input_type,omitempty"`
	Options      []string             `json:"options,omitempty"`
	OptionItems  []TaskQuestionOption `json:"option_items,omitempty"`
	ActionDigest string               `json:"action_digest,omitempty"`
	Metadata     json.RawMessage      `json:"metadata,omitempty"`
	RuleID       string               `json:"rule_id,omitempty"`
}

// PermissionEvaluator allows a host surface to evaluate scoped standing
// permissions, compute action digests, and supply structured interaction
// payload metadata before an extension tool runs.
type PermissionEvaluator interface {
	Evaluate(ctx context.Context, req PermissionCheckRequest) (PermissionCheckResult, error)
}

// TaskPauseHook is an optional synchronous callback invoked after a TaskRun
// durably transitions to TaskNeedsInput. Durable task.needs_input events are
// also enqueued in nori_outbox for at-least-once TurnObserver delivery.
type TaskPauseHook interface {
	OnTaskNeedsInput(ctx context.Context, task TaskRun, question TaskQuestion) error
}

// UploadInspectRequest specifies an attachment inspection query (e.g. image/vision).
type UploadInspectRequest struct {
	Scope      Scope          `json:"scope"`
	TaskID     string         `json:"task_id"`
	UploadID   string         `json:"upload_id"`
	Attachment AttachmentMeta `json:"attachment"`
	Question   string         `json:"question"`
}

// UploadInspectResult holds the untrusted answer returned from inspecting an upload.
type UploadInspectResult struct {
	UploadID    string          `json:"upload_id"`
	Answer      string          `json:"answer"`
	ContentType string          `json:"content_type,omitempty"`
	Metadata    json.RawMessage `json:"metadata,omitempty"`
}

// UploadReadTextRequest specifies a byte-paged text read of an attached file.
type UploadReadTextRequest struct {
	Scope      Scope          `json:"scope"`
	TaskID     string         `json:"task_id"`
	UploadID   string         `json:"upload_id"`
	Attachment AttachmentMeta `json:"attachment"`
	Offset     int            `json:"offset,omitempty"`
	Limit      int            `json:"limit,omitempty"`
}

// UploadReadTextResult holds a UTF-8 safe page of text read from an upload.
type UploadReadTextResult struct {
	UploadID    string `json:"upload_id"`
	Name        string `json:"name,omitempty"`
	ContentType string `json:"content_type,omitempty"`
	Text        string `json:"text"`
	Offset      int    `json:"offset"`
	NextOffset  int    `json:"next_offset,omitempty"`
	TotalBytes  int    `json:"total_bytes"`
	Truncated   bool   `json:"truncated"`
}

// UploadInspector provides host-backed attachment inspection and text reading
// for inner-loop upload_inspect and upload_read_text tools.
type UploadInspector interface {
	InspectUpload(ctx context.Context, req UploadInspectRequest) (UploadInspectResult, error)
	ReadUploadText(ctx context.Context, req UploadReadTextRequest) (UploadReadTextResult, error)
}

// ResultListRequest filters saved task results returned by ResultStore.
type ResultListRequest struct {
	Scope  Scope  `json:"scope"`
	Query  string `json:"query,omitempty"`
	Tag    string `json:"tag,omitempty"`
	TaskID string `json:"task_id,omitempty"`
	Limit  int    `json:"limit,omitempty"`
}

// ResultSummary is a compact metadata summary of a saved result.
type ResultSummary struct {
	ID          string    `json:"id"`
	TaskID      string    `json:"task_id,omitempty"`
	Kind        string    `json:"kind,omitempty"`
	Title       string    `json:"title,omitempty"`
	ContentType string    `json:"content_type,omitempty"`
	SizeBytes   int64     `json:"size_bytes,omitempty"`
	Preview     string    `json:"preview,omitempty"`
	URL         string    `json:"url,omitempty"`
	CreatedAt   time.Time `json:"created_at"`
}

// ResultReadRequest reads a saved result by ResultID or TaskID with optional byte paging.
type ResultReadRequest struct {
	Scope    Scope  `json:"scope"`
	ResultID string `json:"result_id,omitempty"`
	TaskID   string `json:"task_id,omitempty"`
	Offset   int    `json:"offset,omitempty"`
	Limit    int    `json:"limit,omitempty"`
}

// ResultReadResult holds a UTF-8 safe page of saved result text and metadata.
type ResultReadResult struct {
	ResultID   string    `json:"result_id,omitempty"`
	TaskID     string    `json:"task_id,omitempty"`
	Kind       string    `json:"kind,omitempty"`
	Title      string    `json:"title,omitempty"`
	URL        string    `json:"url,omitempty"`
	Text       string    `json:"text"`
	Offset     int       `json:"offset"`
	NextOffset int       `json:"next_offset,omitempty"`
	TotalBytes int       `json:"total_bytes"`
	Truncated  bool      `json:"truncated"`
	CreatedAt  time.Time `json:"created_at,omitempty"`
}

// ResultStore provides host-backed saved result search and reading for
// inner-loop result_list and result_read tools.
type ResultStore interface {
	ListResults(ctx context.Context, req ResultListRequest) ([]ResultSummary, error)
	ReadResult(ctx context.Context, req ResultReadRequest) (ResultReadResult, error)
}

// TaskBudgetProvider supplies an optional default per-task spending budget in USD
// when a dispatched task does not specify a positive BudgetUSD.
// Implementations are invoked under Config.ContextTimeout (default 500 ms) with
// fail-open fallback to 0.
type TaskBudgetProvider interface {
	DefaultTaskBudget(ctx context.Context, scope Scope) float64
}

// Surface configures host identity, knowledge, formatting, models, quotas,
// advisory context providers, durable turn observers, built-in skills,
// extensions, and optional host hooks.
type Surface struct {
	Identity            string
	SurfaceKnowledge    string
	Formatting          FormattingConfig
	Capabilities        []string
	BuiltinSkills       []Skill
	ModelResolver       ModelResolver
	QuotaGate           QuotaGate
	ContextProviders    []ContextProvider
	TurnObservers       []TurnObserver
	Extensions          []Extension
	PermissionEvaluator PermissionEvaluator
	TaskPauseHook       TaskPauseHook
	TaskBudgetProvider  TaskBudgetProvider
	UploadInspector     UploadInspector
	ResultStore         ResultStore
}
