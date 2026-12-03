package nori

import (
	"encoding/json"
	"time"
)

// ConversationStatus tracks the lifecycle of a conversation.
type ConversationStatus string

const (
	ConversationActive   ConversationStatus = "active"
	ConversationArchived ConversationStatus = "archived"
)

// Conversation represents a single thread owned by an agent within a namespace.
type Conversation struct {
	NamespaceID  string             `json:"namespace_id"`
	AgentID      string             `json:"agent_id"`
	ID           string             `json:"id"`
	Audience     Audience           `json:"audience"`
	OwnerActorID string             `json:"owner_actor_id,omitempty"`
	Status       ConversationStatus `json:"status"`
	Revision     int64              `json:"revision"`
	Metadata     json.RawMessage    `json:"metadata,omitempty"`
	CreatedAt    time.Time          `json:"created_at"`
	UpdatedAt    time.Time          `json:"updated_at"`
}

// AttachmentMeta contains untrusted metadata for a user-supplied attachment.
type AttachmentMeta struct {
	ID          string `json:"id"`
	Name        string `json:"name"`
	ContentType string `json:"content_type"`
	SizeBytes   int64  `json:"size_bytes"`
}

// Input represents a single user message or notification queued for a conversation.
type Input struct {
	ID             string            `json:"id"`
	NamespaceID    string            `json:"namespace_id"`
	AgentID        string            `json:"agent_id"`
	ConversationID string            `json:"conversation_id"`
	ActorID        string            `json:"actor_id"`
	ActorName      string            `json:"actor_name,omitempty"`
	Kind           string            `json:"kind,omitempty"` // "user", "task_notification", "work_request", "intro", "reaction"
	Text           string            `json:"text"`
	Parts          []json.RawMessage `json:"parts,omitempty"`
	Attachments    []AttachmentMeta  `json:"attachments,omitempty"`
	ModelOverride  string            `json:"model_override,omitempty"`
	Metadata       json.RawMessage   `json:"metadata,omitempty"`
	IdempotencyKey string            `json:"idempotency_key,omitempty"`
	Priority       string            `json:"priority,omitempty"` // "normal" or "low"
	CreatedAt      time.Time         `json:"created_at"`
}

// MessageRole identifies the speaker of a persisted conversation message.
type MessageRole string

const (
	RoleSystem    MessageRole = "system"
	RoleUser      MessageRole = "user"
	RoleAssistant MessageRole = "assistant"
	RoleTool      MessageRole = "tool"
)

// MessageStatus tracks the settlement state of a message.
type MessageStatus string

const (
	MessageCompleted  MessageStatus = "completed"
	MessageFailed     MessageStatus = "failed"
	MessageCancelled  MessageStatus = "cancelled"
	MessageSuperseded MessageStatus = "superseded"
)

// MessageError describes a clean user-facing error attached to a failed message or turn.
type MessageError struct {
	Code      string `json:"code"`
	Message   string `json:"message"`
	Retryable bool   `json:"retryable"`
}

// MessageReaction represents an emoji reaction on a message.
type MessageReaction struct {
	Emoji     string    `json:"emoji"`
	ActorID   string    `json:"actor_id"`
	ActorRole string    `json:"actor_role"` // "user" or "assistant"
	UpdatedAt time.Time `json:"updated_at"`
}

// Message is a persisted message inside a conversation.
type Message struct {
	ID             string            `json:"id"`
	TurnID         string            `json:"turn_id,omitempty"`
	ConversationID string            `json:"conversation_id"`
	ActorID        string            `json:"actor_id,omitempty"`
	ActorName      string            `json:"actor_name,omitempty"`
	Role           MessageRole       `json:"role"`
	Text           string            `json:"text"`
	Parts          []json.RawMessage `json:"parts,omitempty"`
	Attachments    []AttachmentMeta  `json:"attachments,omitempty"`
	Metadata       json.RawMessage   `json:"metadata,omitempty"`
	RunID          string            `json:"run_id,omitempty"`
	ResultIDs      []string          `json:"result_ids,omitempty"`
	Status         MessageStatus     `json:"status,omitempty"`
	Reaction       *MessageReaction  `json:"reaction,omitempty"`
	Error          *MessageError     `json:"error,omitempty"`
	CreatedAt      time.Time         `json:"created_at"`
}

// TurnStatus tracks the lifecycle of a single conversation turn.
type TurnStatus string

const (
	TurnPending   TurnStatus = "pending"
	TurnRunning   TurnStatus = "running"
	TurnCompleted TurnStatus = "completed"
	TurnFailed    TurnStatus = "failed"
	TurnCancelled TurnStatus = "cancelled"
)

// Turn records the execution and settlement of one Input.
type Turn struct {
	ID                 string            `json:"id"`
	InputID            string            `json:"input_id"`
	NamespaceID        string            `json:"namespace_id"`
	AgentID            string            `json:"agent_id"`
	ConversationID     string            `json:"conversation_id"`
	ActorID            string            `json:"actor_id"`
	ActorName          string            `json:"actor_name,omitempty"`
	Status             TurnStatus        `json:"status"`
	UserMessageID      string            `json:"user_message_id,omitempty"`
	AssistantMessageID string            `json:"assistant_message_id,omitempty"`
	ModelOverride      string            `json:"model_override,omitempty"`
	ReplyText          string            `json:"reply_text,omitempty"`
	Parts              []json.RawMessage `json:"parts,omitempty"`
	ToolCalls          []ModelToolCall   `json:"tool_calls,omitempty"`
	Commands           []TaskCommand     `json:"commands,omitempty"`
	MemoryExtracted    bool              `json:"memory_extracted,omitempty"`
	Error              *MessageError     `json:"error,omitempty"`
	CreatedAt          time.Time         `json:"created_at"`
	SettledAt          *time.Time        `json:"settled_at,omitempty"`
}

// Memory budget and layer constants shared across the engine and host surfaces.
const (
	// MaxCoreMemoryBytes caps total Core Memory content bytes per agent.
	MaxCoreMemoryBytes = 24 * 1024
	// MaxSingleMemoryBytes caps the byte size of a single Core Memory or Daily Log entry.
	MaxSingleMemoryBytes = 2000
	// MaxWorkingMemoryBytes caps the total byte size of Working Memory gist and items per conversation.
	MaxWorkingMemoryBytes = 16 * 1024
	// ForgottenRedactionPlaceholder replaces forgotten clauses in chat history at prompt-build time.
	ForgottenRedactionPlaceholder = "[forgotten at user's request]"

	MemoryLayerCore     = "core"
	MemoryLayerDailyLog = "daily_log"
	MemoryLayerWorking  = "working"
)

// CoreMemory is Layer 1 durable memory with audience-safe provenance and
// optimistic revision concurrency control.
type CoreMemory struct {
	ID            string     `json:"id"`
	NamespaceID   string     `json:"namespace_id"`
	AgentID       string     `json:"agent_id"`
	Visibility    Visibility `json:"visibility"`
	SourceActorID string     `json:"source_actor_id"`
	About         string     `json:"about"`
	Section       string     `json:"section,omitempty"`
	Content       string     `json:"content"`
	Quote         string     `json:"quote,omitempty"`
	SourceInputID string     `json:"source_input_id,omitempty"`
	Revision      int64      `json:"revision"`
	Pinned        bool       `json:"pinned,omitempty"`
	CreatedAt     time.Time  `json:"created_at"`
	UpdatedAt     time.Time  `json:"updated_at"`
}

// DailyLogEntry is Layer 2 episodic memory keyed by local date and visibility.
type DailyLogEntry struct {
	ID            string     `json:"id"`
	NamespaceID   string     `json:"namespace_id"`
	AgentID       string     `json:"agent_id"`
	Date          string     `json:"date"` // YYYY-MM-DD
	Visibility    Visibility `json:"visibility"`
	SourceActorID string     `json:"source_actor_id,omitempty"`
	Section       string     `json:"section"` // "Decisions", "Context", "Completed Work"
	About         string     `json:"about,omitempty"`
	Content       string     `json:"content"`
	Quote         string     `json:"quote,omitempty"`
	SourceInputID string     `json:"source_input_id,omitempty"`
	SourceTaskID  string     `json:"source_task_id,omitempty"`
	Revision      int64      `json:"revision,omitempty"`
	CreatedAt     time.Time  `json:"created_at"`
	UpdatedAt     time.Time  `json:"updated_at,omitempty"`
}

// WorkingSummaryItem preserves a verbatim user quote inside Working Memory.
type WorkingSummaryItem struct {
	ID            string `json:"id"`
	Quote         string `json:"quote"`
	SourceInputID string `json:"source_input_id"`
	SourceActorID string `json:"source_actor_id,omitempty"`
	Kind          string `json:"kind,omitempty"`
	Text          string `json:"text"`
}

// WorkingMemory is Layer 3 per-conversation rolling compaction summary.
type WorkingMemory struct {
	NamespaceID       string               `json:"namespace_id"`
	AgentID           string               `json:"agent_id"`
	ConversationID    string               `json:"conversation_id"`
	Gist              string               `json:"gist"`
	Items             []WorkingSummaryItem `json:"items,omitempty"`
	DismissedItemIDs  []string             `json:"dismissed_item_ids,omitempty"`
	LastCompactedTurn string               `json:"last_compacted_turn,omitempty"`
	ByteSize          int                  `json:"byte_size,omitempty"`
	MaxBytes          int                  `json:"max_bytes,omitempty"`
	CoreBytes         int                  `json:"core_bytes,omitempty"`
	CoreBudgetBytes   int                  `json:"core_budget_bytes,omitempty"`
	Revision          int64                `json:"revision"`
	UpdatedAt         time.Time            `json:"updated_at"`
}

// MemoryTombstone records a durable suppression signature for a forgotten
// Core Memory or Daily Log entry so forgotten facts are scrubbed across
// memory layers, redacted at prompt-build time, and never resurrected.
type MemoryTombstone struct {
	ID             string     `json:"id"`
	NamespaceID    string     `json:"namespace_id"`
	AgentID        string     `json:"agent_id"`
	Visibility     Visibility `json:"visibility"`
	SourceActorID  string     `json:"source_actor_id,omitempty"`
	MemoryID       string     `json:"memory_id,omitempty"`
	LogDate        string     `json:"log_date,omitempty"`
	LogEntryID     string     `json:"log_entry_id,omitempty"`
	SourceInputID  string     `json:"source_input_id,omitempty"`
	SourceLayer    string     `json:"source_layer,omitempty"` // "core" or "daily_log"
	About          string     `json:"about,omitempty"`
	TextHash       string     `json:"text_hash"`
	Tokens         []string   `json:"tokens,omitempty"`
	SpecificTokens []string   `json:"specific_tokens,omitempty"`
	Phrases        []string   `json:"phrases,omitempty"`
	CreatedAt      time.Time  `json:"created_at"`
}

// MemorySearchHit represents a single audience-safe match returned by SearchMemories.
type MemorySearchHit struct {
	Layer          string     `json:"layer"` // "core", "daily_log", or "working"
	ID             string     `json:"id"`
	MemoryID       string     `json:"memory_id,omitempty"`
	Date           string     `json:"date,omitempty"`
	EntryID        string     `json:"entry_id,omitempty"`
	ConversationID string     `json:"conversation_id,omitempty"`
	ItemID         string     `json:"item_id,omitempty"`
	About          string     `json:"about,omitempty"`
	Section        string     `json:"section,omitempty"`
	Content        string     `json:"content"`
	Snippet        string     `json:"snippet"`
	Pinned         bool       `json:"pinned,omitempty"`
	Visibility     Visibility `json:"visibility,omitempty"`
	SourceActorID  string     `json:"source_actor_id,omitempty"`
	SourceInputID  string     `json:"source_input_id,omitempty"`
	SourceTaskID   string     `json:"source_task_id,omitempty"`
	Score          float64    `json:"score"`
	CreatedAt      time.Time  `json:"created_at,omitempty"`
	UpdatedAt      time.Time  `json:"updated_at,omitempty"`
}

// TaskStatus tracks the lifecycle of a background task run.
type TaskStatus string

const (
	TaskQueued     TaskStatus = "queued"
	TaskRunning    TaskStatus = "running"
	TaskNeedsInput TaskStatus = "needs_input"
	TaskPartial    TaskStatus = "partial"
	TaskCompleted  TaskStatus = "completed"
	TaskFailed     TaskStatus = "failed"
	TaskCancelled  TaskStatus = "cancelled"
)

// IsTerminal reports whether the task status cannot transition further.
func (s TaskStatus) IsTerminal() bool {
	return s == TaskCompleted || s == TaskFailed || s == TaskCancelled
}

// IsActive reports whether the task is currently live/in-flight (not terminal
// and not parked in a resumable partial state).
func (s TaskStatus) IsActive() bool {
	return s == TaskQueued || s == TaskRunning || s == TaskNeedsInput
}

// IsResumable reports whether a task stopped in a resumable partial state.
func (s TaskStatus) IsResumable() bool {
	return s == TaskPartial
}

// TaskOrigin records the conversation and actor that spawned a task.
type TaskOrigin struct {
	ConversationID string   `json:"conversation_id"`
	TurnID         string   `json:"turn_id,omitempty"`
	InputID        string   `json:"input_id,omitempty"`
	ActorID        string   `json:"actor_id"`
	ActorName      string   `json:"actor_name,omitempty"`
	Audience       Audience `json:"audience"`
}

// TaskCommandKind identifies outer-to-inner task control commands.
type TaskCommandKind string

const (
	CmdDispatch TaskCommandKind = "dispatch"
	CmdSteer    TaskCommandKind = "steer"
	CmdAnswer   TaskCommandKind = "answer"
	CmdStop     TaskCommandKind = "stop"
	CmdHold     TaskCommandKind = "hold"
	CmdContinue TaskCommandKind = "continue"
)

// TaskCommand records an accepted task control command.
type TaskCommand struct {
	ID              string          `json:"id"`
	Kind            TaskCommandKind `json:"kind"`
	TaskID          string          `json:"task_id"`
	QuestionID      string          `json:"question_id,omitempty"`
	Interrupt       bool            `json:"interrupt,omitempty"`
	Text            string          `json:"text,omitempty"`
	OptionIDs       []string        `json:"option_ids,omitempty"`
	EditedArguments json.RawMessage `json:"edited_arguments,omitempty"`
	Decision        string          `json:"decision,omitempty"`
	BudgetUSD       float64         `json:"budget_usd,omitempty"`
	Title           string          `json:"title,omitempty"`
	ActorID         string          `json:"actor_id,omitempty"`
	Applied         bool            `json:"applied,omitempty"`
	Incorporated    bool            `json:"incorporated,omitempty"`
	CreatedAt       time.Time       `json:"created_at"`
}

// TaskQuestionOption represents a structured option item on a TaskQuestion.
type TaskQuestionOption struct {
	ID          string `json:"id"`
	Label       string `json:"label"`
	Description string `json:"description,omitempty"`
}

// TaskQuestion represents a pending question, approval, or subtask work request.
type TaskQuestion struct {
	ID           string               `json:"id"`
	TaskID       string               `json:"task_id"`
	Reason       string               `json:"reason"` // "details", "approval", "work", etc.
	Kind         string               `json:"kind"`   // "user", "approval", "work", etc.
	Prompt       string               `json:"prompt"`
	InputType    string               `json:"input_type,omitempty"` // "text", "confirm", "choice", "multi_choice", "date"
	Options      []string             `json:"options,omitempty"`
	OptionItems  []TaskQuestionOption `json:"option_items,omitempty"`
	ToolName     string               `json:"tool_name,omitempty"`
	CallID       string               `json:"call_id,omitempty"`
	Arguments    json.RawMessage      `json:"arguments,omitempty"`
	ActionDigest string               `json:"action_digest,omitempty"`
	Metadata     json.RawMessage      `json:"metadata,omitempty"`
	Resolved     bool                 `json:"resolved,omitempty"`
	Answer       string               `json:"answer,omitempty"`
	CreatedAt    time.Time            `json:"created_at"`
}

// TaskHold records a user follow-up question deferred until an unfinished task settles.
type TaskHold struct {
	ID             string    `json:"id"`
	TaskID         string    `json:"task_id"`
	ConversationID string    `json:"conversation_id"`
	ActorID        string    `json:"actor_id,omitempty"`
	Question       string    `json:"question"`
	Resolved       bool      `json:"resolved,omitempty"`
	CreatedAt      time.Time `json:"created_at"`
}

// TaskEvidence cites a verified operation or artifact supporting a task outcome.
type TaskEvidence struct {
	OperationID string `json:"operation_id"`
	Summary     string `json:"summary"`
	Verified    bool   `json:"verified"`
}

// TaskOutcome holds the structured completion result of a task.
type TaskOutcome struct {
	Title              string            `json:"title,omitempty"`
	Answer             string            `json:"answer"`
	Parts              []json.RawMessage `json:"parts,omitempty"`
	Evidence           []TaskEvidence    `json:"evidence,omitempty"`
	Unmet              []string          `json:"unmet,omitempty"`
	Incomplete         bool              `json:"incomplete,omitempty"`
	IncompleteReason   string            `json:"incomplete_reason,omitempty"` // "budget_exhausted" | "max_steps"
	OutcomeUnavailable bool              `json:"outcome_unavailable,omitempty"`
}

// TaskRun represents a background task executed by TaskRunner.
type TaskRun struct {
	ID                string           `json:"id"`
	Title             string           `json:"title,omitempty"`
	ParentTaskID      string           `json:"parent_task_id,omitempty"`
	ParentQuestionID  string           `json:"parent_question_id,omitempty"`
	ContinuesTaskID   string           `json:"continues_task_id,omitempty"`
	ContinuedByTaskID string           `json:"continued_by_task_id,omitempty"`
	NamespaceID       string           `json:"namespace_id"`
	AgentID           string           `json:"agent_id"`
	Origin            TaskOrigin       `json:"origin"`
	Request           string           `json:"request"`
	Attachments       []AttachmentMeta `json:"attachments,omitempty"`
	Status            TaskStatus       `json:"status"`
	Step              int              `json:"step"`
	Revision          int64            `json:"revision"`
	Tainted           bool             `json:"tainted,omitempty"`
	BudgetUSD         float64          `json:"budget_usd,omitempty"`
	SpentUSD          float64          `json:"spent_usd,omitempty"`
	CostUnknown       bool             `json:"cost_unknown,omitempty"`
	Progress          string           `json:"progress,omitempty"`
	CurrentQuestion   *TaskQuestion    `json:"current_question,omitempty"`
	PendingCommands   []TaskCommand    `json:"pending_commands,omitempty"`
	AppliedCommands   []TaskCommand    `json:"applied_commands,omitempty"`
	Holds             []TaskHold       `json:"holds,omitempty"`
	Outcome           *TaskOutcome     `json:"outcome,omitempty"`
	Error             string           `json:"error,omitempty"`
	CreatedAt         time.Time        `json:"created_at"`
	UpdatedAt         time.Time        `json:"updated_at"`
	CompletedAt       *time.Time       `json:"completed_at,omitempty"`
}

// ToolCallStatus tracks the durable execution state of a tool invocation.
type ToolCallStatus string

const (
	ToolCallStarted             ToolCallStatus = "started"
	ToolCallSucceeded           ToolCallStatus = "succeeded"
	ToolCallFailed              ToolCallStatus = "failed"
	ToolCallBlockedNonRetryable ToolCallStatus = "blocked_non_retryable"
)

// ToolCallRecord persists an idempotent tool execution record for crash recovery.
type ToolCallRecord struct {
	IdempotencyKey    string            `json:"idempotency_key"`
	TaskID            string            `json:"task_id"`
	Step              int               `json:"step"`
	CallID            string            `json:"call_id"`
	ToolName          string            `json:"tool_name"`
	EffectClass       EffectClass       `json:"effect_class"`
	OriginalArguments json.RawMessage   `json:"original_arguments,omitempty"`
	Arguments         json.RawMessage   `json:"arguments,omitempty"`
	Status            ToolCallStatus    `json:"status"`
	Result            json.RawMessage   `json:"result,omitempty"`
	Parts             []json.RawMessage `json:"parts,omitempty"`
	Error             string            `json:"error,omitempty"`
	CreatedAt         time.Time         `json:"created_at"`
	CompletedAt       *time.Time        `json:"completed_at,omitempty"`
}

// Event is an ordered cross-process event stored in nori_events for SSE replay.
type Event struct {
	Seq            int64           `json:"seq"`
	ID             string          `json:"id"`
	NamespaceID    string          `json:"namespace_id"`
	AgentID        string          `json:"agent_id"`
	ConversationID string          `json:"conversation_id,omitempty"`
	TaskID         string          `json:"task_id,omitempty"`
	TurnID         string          `json:"turn_id,omitempty"`
	Kind           string          `json:"kind"`
	Payload        json.RawMessage `json:"payload,omitempty"`
	CreatedAt      time.Time       `json:"created_at"`
}

// OutboxEvent is a durable callback event stored in nori_outbox in the same
// transaction as turn settlement for at-least-once TurnObserver delivery.
type OutboxEvent struct {
	ID             string          `json:"event_id"`
	NamespaceID    string          `json:"namespace_id"`
	AgentID        string          `json:"agent_id"`
	ConversationID string          `json:"conversation_id,omitempty"`
	TurnID         string          `json:"turn_id,omitempty"`
	Kind           string          `json:"kind"`
	Payload        json.RawMessage `json:"payload,omitempty"`
	Attempts       int             `json:"attempts"`
	AvailableAt    time.Time       `json:"available_at"`
	DeliveredAt    *time.Time      `json:"delivered_at,omitempty"`
	CreatedAt      time.Time       `json:"created_at"`
}

// Lease represents an active distributed lane lease in nori_task_leases.
type Lease struct {
	NamespaceID string    `json:"namespace_id"`
	AgentID     string    `json:"agent_id"`
	LaneKey     string    `json:"lane_key"`
	Token       string    `json:"lease_token"`
	WorkerID    string    `json:"worker_id"`
	ExpiresAt   time.Time `json:"expires_at"`
	UpdatedAt   time.Time `json:"updated_at"`
}

// WakeClaim is the minimal tuple returned by nori_claim_due_wake.
// It deliberately contains zero record payload columns.
type WakeClaim struct {
	NamespaceID string `json:"namespace_id"`
	AgentID     string `json:"agent_id"`
	LaneKey     string `json:"lane_key"`
	LeaseToken  string `json:"lease_token"`
}

// BillingSource identifies how a model invocation is billed.
type BillingSource string

const (
	BillingPlatform BillingSource = "platform"
	BillingBYOK     BillingSource = "byok"
	BillingLocal    BillingSource = "local"
)

// Valid reports whether b is a supported billing source.
func (b BillingSource) Valid() bool {
	return b == BillingPlatform || b == BillingBYOK || b == BillingLocal
}

// UsageRecord records token and cost accounting in nori_usage.
type UsageRecord struct {
	ID               string        `json:"id"`
	NamespaceID      string        `json:"namespace_id"`
	AgentID          string        `json:"agent_id"`
	ActorID          string        `json:"actor_id,omitempty"`
	ConversationID   string        `json:"conversation_id,omitempty"`
	TurnID           string        `json:"turn_id,omitempty"`
	TaskID           string        `json:"task_id,omitempty"`
	Scope            string        `json:"scope"`
	Provider         string        `json:"provider"`
	Model            string        `json:"model"`
	BillingSource    BillingSource `json:"billing_source"`
	InputTokens      int64         `json:"input_tokens"`
	OutputTokens     int64         `json:"output_tokens"`
	CacheReadTokens  int64         `json:"cache_read_tokens"`
	CacheWriteTokens int64         `json:"cache_write_tokens"`
	EstimatedUSD     float64       `json:"estimated_usd,omitempty"`
	CostUSD          float64       `json:"cost_usd"`
	CostKnown        bool          `json:"cost_known"`
	RequestStatus    string        `json:"request_status"`
	CreatedAt        time.Time     `json:"created_at"`
}

// QuotaRequest specifies a pre-call atomic reservation against (namespace_id, window_bucket).
type QuotaRequest struct {
	NamespaceID     string        `json:"namespace_id"`
	AgentID         string        `json:"agent_id"`
	WindowBucket    string        `json:"window_bucket"`
	WindowDuration  time.Duration `json:"window_duration,omitempty"`
	ReservationID   string        `json:"reservation_id"`
	EstimatedUSD    float64       `json:"estimated_usd"`
	MaxUSD          float64       `json:"max_usd,omitempty"`
	EstimatedTokens int64         `json:"estimated_tokens,omitempty"`
	MaxTokens       int64         `json:"max_tokens,omitempty"`
	EstimatedCalls  int64         `json:"estimated_calls,omitempty"`
	MaxCalls        int64         `json:"max_calls,omitempty"`
}

// QuotaReservation represents an active pre-call budget reservation.
type QuotaReservation struct {
	ID             string  `json:"reservation_id"`
	NamespaceID    string  `json:"namespace_id"`
	WindowBucket   string  `json:"window_bucket"`
	ReservedUSD    float64 `json:"reserved_usd"`
	ReservedTokens int64   `json:"reserved_tokens"`
	ReservedCalls  int64   `json:"reserved_calls"`
}

// QuotaSettlement settles a prior QuotaReservation upon model stream close.
type QuotaSettlement struct {
	ReservationID string  `json:"reservation_id"`
	NamespaceID   string  `json:"namespace_id"`
	AgentID       string  `json:"agent_id"`
	WindowBucket  string  `json:"window_bucket"`
	ActualUSD     float64 `json:"actual_usd"`
	ActualTokens  int64   `json:"actual_tokens"`
	Success       bool    `json:"success"`
}

// UsageSummary aggregates usage counters for a namespace.
type UsageSummary struct {
	NamespaceID           string  `json:"namespace_id"`
	TotalCalls            int64   `json:"total_calls"`
	TotalInputTokens      int64   `json:"total_input_tokens"`
	TotalOutputTokens     int64   `json:"total_output_tokens"`
	TotalCacheReadTokens  int64   `json:"total_cache_read_tokens"`
	TotalCacheWriteTokens int64   `json:"total_cache_write_tokens"`
	PlatformUSD           float64 `json:"platform_usd"`
	BYOKUSD               float64 `json:"byok_usd"`
	LocalCalls            int64   `json:"local_calls"`
}

// PermissionRule defines a standing approval, prompt, or denial rule for tool execution.
type PermissionRule struct {
	ID             string     `json:"id"`
	Revision       int64      `json:"revision,omitempty"`
	NamespaceID    string     `json:"namespace_id"`
	AgentID        string     `json:"agent_id"`
	ToolName       string     `json:"tool_name"`
	Effect         string     `json:"effect"` // "allow", "ask", or "deny"
	ActorID        string     `json:"actor_id,omitempty"`
	Title          string     `json:"title,omitempty"`
	ActionClasses  []string   `json:"action_classes,omitempty"`
	ConnectionIDs  []string   `json:"connection_ids,omitempty"`
	Recipients     []string   `json:"recipients,omitempty"`
	ResourceIDs    []string   `json:"resource_ids,omitempty"`
	AutomationID   string     `json:"automation_id,omitempty"`
	ExpiresAt      *time.Time `json:"expires_at,omitempty"`
	MaxOperations  int        `json:"max_operations,omitempty"`
	UsedOperations int        `json:"used_operations,omitempty"`
	Summary        string     `json:"summary,omitempty"`
	CreatedAt      time.Time  `json:"created_at"`
	UpdatedAt      time.Time  `json:"updated_at,omitempty"`
}

// Skill represents a reusable playbook loaded by slug.
type Skill struct {
	Slug        string    `json:"slug"`
	Name        string    `json:"name"`
	Description string    `json:"description"`
	Body        string    `json:"body"`
	Enabled     bool      `json:"enabled"`
	Builtin     bool      `json:"builtin,omitempty"`
	Customized  bool      `json:"customized,omitempty"`
	UpdatedAt   time.Time `json:"updated_at"`
}
