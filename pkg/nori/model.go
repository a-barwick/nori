package nori

import (
	"context"
	"encoding/json"
	"time"
)

// Call scope constants identify why a model call is being made.
const (
	ScopeOuter      = "outer"
	ScopeTask       = "task"
	ScopeCompaction = "compaction"
	ScopeExtract    = "extract"
	ScopeDream      = "dream"
	ScopeEval       = "eval"
	ScopeEvalJudge  = "eval_judge"
)

// ModelToolCall represents a tool call requested by a model.
type ModelToolCall struct {
	ID        string          `json:"id"`
	Name      string          `json:"name"`
	Arguments json.RawMessage `json:"arguments"`
}

// ChatMessage is a single message in a provider-neutral model prompt.
type ChatMessage struct {
	Role       MessageRole     `json:"role"`
	Content    string          `json:"content"`
	Name       string          `json:"name,omitempty"`
	ToolCallID string          `json:"tool_call_id,omitempty"`
	ToolCalls  []ModelToolCall `json:"tool_calls,omitempty"`
}

// ToolSpec defines a callable tool schema sent to a model.
// Implementations sort ToolSpecs deterministically by Name to preserve prompt caching.
type ToolSpec struct {
	Name        string          `json:"name"`
	Description string          `json:"description"`
	Parameters  json.RawMessage `json:"parameters"`
}

// ModelRequest is a provider-neutral chat completion request.
type ModelRequest struct {
	Scope           string            `json:"scope"`
	Model           string            `json:"model"`
	Messages        []ChatMessage     `json:"messages"`
	Tools           []ToolSpec        `json:"tools,omitempty"`
	Temperature     *float64          `json:"temperature,omitempty"`
	MaxOutputTokens int               `json:"max_output_tokens,omitempty"`
	ReasoningEffort string            `json:"reasoning_effort,omitempty"`
	Stream          bool              `json:"stream,omitempty"`
	Metadata        map[string]string `json:"metadata,omitempty"`
}

// ModelStreamDelta carries an incremental streaming output chunk.
type ModelStreamDelta struct {
	TextDelta     string         `json:"text_delta,omitempty"`
	ToolCallDelta *ModelToolCall `json:"tool_call_delta,omitempty"`
	Done          bool           `json:"done,omitempty"`
}

// ModelUsage reports token counts and cost returned by a model provider.
type ModelUsage struct {
	Provider         string        `json:"provider"`
	Model            string        `json:"model"`
	BillingSource    BillingSource `json:"billing_source"`
	InputTokens      int64         `json:"input_tokens"`
	OutputTokens     int64         `json:"output_tokens"`
	CacheReadTokens  int64         `json:"cache_read_tokens"`
	CacheWriteTokens int64         `json:"cache_write_tokens"`
	CostUSD          float64       `json:"cost_usd"`
	CostKnown        bool          `json:"cost_known"`
}

// ModelResponse is the final output of a model completion.
type ModelResponse struct {
	Text       string          `json:"text"`
	ToolCalls  []ModelToolCall `json:"tool_calls,omitempty"`
	StopReason string          `json:"stop_reason,omitempty"`
	Usage      ModelUsage      `json:"usage"`
}

// ModelClient invokes an underlying LLM provider or local loopback server.
type ModelClient interface {
	Complete(ctx context.Context, req ModelRequest, onDelta func(ModelStreamDelta)) (ModelResponse, error)
}

// RatePolicy configures per-target rate and spend limits enforced by llmguard and QuotaGate.
type RatePolicy struct {
	MaxPerMinute    int           `json:"max_per_minute,omitempty"`
	MaxPerHour      int           `json:"max_per_hour,omitempty"`
	MaxInFlight     int           `json:"max_in_flight,omitempty"`
	MaxEstimatedUSD float64       `json:"max_estimated_usd,omitempty"`
	MaxTokens       int64         `json:"max_tokens,omitempty"`
	MaxCalls        int64         `json:"max_calls,omitempty"`
	WindowDuration  time.Duration `json:"window_duration,omitempty"`
}

// ModelTarget identifies the caller context passed to a host ModelResolver.
type ModelTarget struct {
	NamespaceID    string `json:"namespace_id"`
	AgentID        string `json:"agent_id"`
	ActorID        string `json:"actor_id,omitempty"`
	ConversationID string `json:"conversation_id,omitempty"`
	Scope          string `json:"scope"`
	ModelOverride  string `json:"model_override,omitempty"`
}

// ResolvedModel is returned by the host's ModelResolver so nori stays free of
// consumer billing plans and key-storage logic.
type ResolvedModel struct {
	Client          ModelClient   `json:"-"`
	Provider        string        `json:"provider"`
	Model           string        `json:"model"`
	ReasoningEffort string        `json:"reasoning_effort,omitempty"`
	BillingSource   BillingSource `json:"billing_source"`
	RatePolicy      RatePolicy    `json:"rate_policy"`
	EndpointURL     string        `json:"endpoint_url,omitempty"`
	Credentials     []string      `json:"-"`
}
