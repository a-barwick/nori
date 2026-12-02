package runtime

import (
	"context"
	"encoding/json"
	"errors"
	"strings"
	"time"

	"github.com/a-barwick/nori/internal/conversation"
	"github.com/a-barwick/nori/internal/extensions"
	"github.com/a-barwick/nori/internal/llmguard"
	"github.com/a-barwick/nori/internal/memory"
	"github.com/a-barwick/nori/internal/observability"
	"github.com/a-barwick/nori/internal/permissions"
	"github.com/a-barwick/nori/internal/prompts"
	"github.com/a-barwick/nori/internal/skills"
	"github.com/a-barwick/nori/internal/store"
	"github.com/a-barwick/nori/internal/store/memstore"
	"github.com/a-barwick/nori/internal/store/postgres"
	"github.com/a-barwick/nori/internal/task"
	"github.com/a-barwick/nori/internal/usage"
	"github.com/a-barwick/nori/internal/worker"
	"github.com/a-barwick/nori/pkg/nori"
	"github.com/google/uuid"
)

const (
	defaultLeaseTTL         = 30 * time.Second
	defaultPollInterval     = 50 * time.Millisecond
	defaultOutboxRetryDelay = 5 * time.Second
	defaultMaxTaskSteps     = 12
	defaultLocalModel       = "inkling-2-mini:latest"
)

// PostgresConfig configures a Postgres 18 StoreHandle opened under the
// non-owner, NOBYPASSRLS application role.
type PostgresConfig struct {
	MigratorURL      string
	AppURL           string
	ListenURL        string
	MaxConns         int32
	MinConns         int32
	StatementTimeout time.Duration
}

// StoreHandle is an opaque handle to a Nori persistence backend.
type StoreHandle struct {
	inner store.Store
}

// OpenPostgres connects to Postgres 18 under cfg.AppURL and enforces
// non-superuser / NOBYPASSRLS / non-owner role hygiene.
func OpenPostgres(ctx context.Context, cfg PostgresConfig) (*StoreHandle, error) {
	st, err := postgres.Open(ctx, postgres.Options{
		MigratorURL:      cfg.MigratorURL,
		AppURL:           cfg.AppURL,
		ListenURL:        cfg.ListenURL,
		MaxConns:         cfg.MaxConns,
		MinConns:         cfg.MinConns,
		StatementTimeout: cfg.StatementTimeout,
	})
	if err != nil {
		return nil, err
	}
	return &StoreHandle{inner: st}, nil
}

// MigratePostgres applies all embedded SQL migrations using migratorURL.
func MigratePostgres(ctx context.Context, migratorURL string) error {
	return postgres.Migrate(ctx, migratorURL)
}

// NewMemStore creates an in-memory StoreHandle with Postgres RLS parity.
func NewMemStore() *StoreHandle {
	return &StoreHandle{inner: memstore.New()}
}

// Close releases underlying store connections and event listeners.
func (h *StoreHandle) Close() error {
	if h == nil || h.inner == nil {
		return nil
	}
	return h.inner.Close()
}

// GuardOptions configures llmguard rate limits, concurrency caps, duplicate
// storm detection, circuit breakers, and request timeouts.
type GuardOptions struct {
	MaxTimeout                    time.Duration
	LocalMaxTimeout               time.Duration
	GlobalMaxPerMinute            int
	GlobalMaxInFlight             int
	LocalMaxInFlight              int
	DuplicateWindow               time.Duration
	DuplicateMax                  int
	AbortBreakerThreshold         int
	ProviderErrorBreakerThreshold int
	BreakerCooldown               time.Duration
}

// TracingOptions configures optional OpenInference OTLP trace export.
// Enabled defaults to false so zero spans are emitted unless explicitly opted in.
type TracingOptions struct {
	Enabled        bool
	Endpoint       string
	APIKey         string
	SpaceID        string
	ProjectName    string
	Environment    string
	CaptureContent bool
	MonthlySpanCap int64
}

// Options configures a Runtime instance.
type Options struct {
	WorkerID         string
	LeaseTTL         time.Duration
	PollInterval     time.Duration
	OutboxRetryDelay time.Duration
	Concurrency      int
	MaxTaskSteps     int
	Guard            GuardOptions
	Tracing          TracingOptions
}

// RememberRequest describes a durable Core Memory write or revision-checked update.
type RememberRequest struct {
	Content          string
	About            string
	Section          string
	ReplacesID       string
	Quote            string
	SourceInputID    string
	Pinned           bool
	ExpectedRevision int64
}

// CompactionResult summarizes the durable artifacts produced by CompactConversation.
type CompactionResult struct {
	CoreUpserts      []nori.CoreMemory
	DailyLogs        []nori.DailyLogEntry
	WorkingMemory    *nori.WorkingMemory
	ExtractedTurnIDs []string
}

// DreamResult summarizes the merges and retirements performed by Dream.
type DreamResult struct {
	MergedCount  int
	RetiredCount int
}

// Runtime is the clean public facade for hosting Nori in consumer servers and
// evaluation harnesses without exposing internal packages or test hooks.
type Runtime struct {
	store          store.Store
	surface        nori.Surface
	workerID       string
	leaseTTL       time.Duration
	guard          *llmguard.Guard
	permissions    *permissions.Service
	skills         *skills.Service
	extensions     *extensions.Registry
	memory         *memory.Service
	conversations  *conversation.Runner
	tasks          *task.Runner
	pool           *worker.Pool
	stream         *worker.EventStream
	shutdownTracer func(context.Context) error
}

// New constructs and wires a Runtime against st and surface.
func New(st *StoreHandle, surface nori.Surface, opts Options) (*Runtime, error) {
	if st == nil || st.inner == nil {
		return nil, errors.New("runtime: store handle is nil")
	}

	_, shutdownTracer, err := observability.InitTracer(context.Background(), observability.Config{
		Enabled:        opts.Tracing.Enabled,
		Endpoint:       opts.Tracing.Endpoint,
		APIKey:         opts.Tracing.APIKey,
		SpaceID:        opts.Tracing.SpaceID,
		ProjectName:    opts.Tracing.ProjectName,
		Environment:    opts.Tracing.Environment,
		CaptureContent: opts.Tracing.CaptureContent,
		MonthlySpanCap: opts.Tracing.MonthlySpanCap,
	})
	if err != nil {
		return nil, err
	}

	workerID := strings.TrimSpace(opts.WorkerID)
	if workerID == "" {
		workerID = "worker_" + uuid.NewString()
	}
	leaseTTL := opts.LeaseTTL
	if leaseTTL <= 0 {
		leaseTTL = defaultLeaseTTL
	}
	pollInterval := opts.PollInterval
	if pollInterval <= 0 {
		pollInterval = defaultPollInterval
	}
	outboxRetryDelay := opts.OutboxRetryDelay
	if outboxRetryDelay <= 0 {
		outboxRetryDelay = defaultOutboxRetryDelay
	}
	concurrency := opts.Concurrency
	if concurrency <= 0 {
		concurrency = 1
	}
	maxTaskSteps := opts.MaxTaskSteps
	if maxTaskSteps <= 0 {
		maxTaskSteps = defaultMaxTaskSteps
	}

	clock := func() time.Time { return time.Now().UTC() }
	idGen := func() string { return uuid.NewString() }

	if surface.QuotaGate == nil {
		surface.QuotaGate = usage.NewQuotaGate(st.inner, clock)
	}

	guard := llmguard.New(llmguard.Config{
		Now:                           clock,
		MaxTimeout:                    opts.Guard.MaxTimeout,
		LocalMaxTimeout:               opts.Guard.LocalMaxTimeout,
		GlobalMaxPerMinute:            opts.Guard.GlobalMaxPerMinute,
		GlobalMaxInFlight:             opts.Guard.GlobalMaxInFlight,
		LocalMaxInFlight:              opts.Guard.LocalMaxInFlight,
		DuplicateWindow:               opts.Guard.DuplicateWindow,
		DuplicateMax:                  opts.Guard.DuplicateMax,
		AbortBreakerThreshold:         opts.Guard.AbortBreakerThreshold,
		ProviderErrorBreakerThreshold: opts.Guard.ProviderErrorBreakerThreshold,
		BreakerCooldown:               opts.Guard.BreakerCooldown,
	})

	permSvc := permissions.NewService(st.inner, clock)
	skillSvc := skills.NewService(st.inner, clock, surface.BuiltinSkills...)
	extReg := extensions.NewRegistry(surface.Extensions...)
	memSvc := memory.NewService(st.inner, guard, clock, idGen)

	broker := worker.NewStreamBroker()

	convRunner := conversation.NewRunner(conversation.Config{
		Store:           st.inner,
		Guard:           guard,
		Memory:          memSvc,
		Skills:          skillSvc,
		Permissions:     permSvc,
		Extensions:      extReg,
		Surface:         surface,
		Clock:           clock,
		IDGen:           idGen,
		LeaseTTL:        leaseTTL,
		EphemeralStream: broker,
	})

	taskRunner := task.NewRunner(task.Config{
		Store:       st.inner,
		Guard:       guard,
		Memory:      memSvc,
		Skills:      skillSvc,
		Permissions: permSvc,
		Extensions:  extReg,
		Surface:     surface,
		Clock:       clock,
		IDGen:       idGen,
		LeaseTTL:    leaseTTL,
		MaxSteps:    maxTaskSteps,
	})
	convRunner.SetTaskCommandHandler(taskRunner)

	pool := worker.NewPool(worker.Config{
		Store:            st.inner,
		Conversations:    convRunner,
		Tasks:            taskRunner,
		Memory:           memSvc,
		Surface:          surface,
		WorkerID:         workerID,
		Clock:            clock,
		LeaseTTL:         leaseTTL,
		PollInterval:     pollInterval,
		OutboxRetryDelay: outboxRetryDelay,
		Concurrency:      concurrency,
	})

	stream := worker.NewEventStreamWithBroker(st.inner, broker)

	return &Runtime{
		store:          st.inner,
		surface:        surface,
		workerID:       workerID,
		leaseTTL:       leaseTTL,
		guard:          guard,
		permissions:    permSvc,
		skills:         skillSvc,
		extensions:     extReg,
		memory:         memSvc,
		conversations:  convRunner,
		tasks:          taskRunner,
		pool:           pool,
		stream:         stream,
		shutdownTracer: shutdownTracer,
	}, nil
}

// EnsureConversation creates or loads the conversation in scope with matching audience.
func (r *Runtime) EnsureConversation(ctx context.Context, scope nori.Scope, audience nori.Audience) (nori.Conversation, error) {
	return r.conversations.EnsureConversation(ctx, scope, audience)
}

// EnqueueInput atomically queues an input and pending turn and schedules a conversation wake.
func (r *Runtime) EnqueueInput(ctx context.Context, scope nori.Scope, audience nori.Audience, input nori.Input) (nori.Turn, error) {
	return r.conversations.EnqueueInput(ctx, scope, audience, input)
}

// ExecuteTurnSync enqueues and executes a single turn synchronously under this Runtime's worker ID.
func (r *Runtime) ExecuteTurnSync(ctx context.Context, scope nori.Scope, audience nori.Audience, input nori.Input) (nori.Turn, error) {
	return r.conversations.ExecuteTurnSync(ctx, scope, audience, input, r.workerID)
}

// PromoteConversation atomically re-parents open tasks from fromConvID to toConvID
// and archives fromConvID.
func (r *Runtime) PromoteConversation(ctx context.Context, scope nori.Scope, fromConvID, toConvID string) error {
	return r.conversations.PromoteConversation(ctx, scope, fromConvID, toConvID, r.workerID)
}

// PostAssistantMessage atomically appends a host-generated assistant message
// with optional opaque Parts and emits a message.created SSE event.
func (r *Runtime) PostAssistantMessage(
	ctx context.Context,
	scope nori.Scope,
	audience nori.Audience,
	text string,
	parts []json.RawMessage,
) (nori.Message, error) {
	return r.conversations.PostAssistantMessage(ctx, scope, audience, text, parts)
}

// ListMessages returns persisted messages for conversationID in chronological
// order (or the last limit messages when limit > 0).
func (r *Runtime) ListMessages(ctx context.Context, scope nori.Scope, conversationID string, limit int) ([]nori.Message, error) {
	return r.conversations.ListMessages(ctx, scope, conversationID, limit)
}

// ReplayAndStreamEvents replays committed events after lastEventID and streams live
// cross-process updates in strictly ascending Seq order.
func (r *Runtime) ReplayAndStreamEvents(
	ctx context.Context,
	scope nori.Scope,
	conversationID string,
	lastEventID int64,
	onEvent func(nori.Event) error,
) error {
	return r.stream.ReplayAndStream(ctx, scope, conversationID, lastEventID, onEvent)
}

// RunWorker runs the worker pool until ctx is cancelled.
func (r *Runtime) RunWorker(ctx context.Context) error {
	return r.pool.Run(ctx)
}

// StepWorkerOnce claims and executes at most one due wake.
func (r *Runtime) StepWorkerOnce(ctx context.Context) (bool, error) {
	return r.pool.StepOnce(ctx)
}

// DrainOutbox delivers ready durable outbox events for scope to all TurnObservers.
func (r *Runtime) DrainOutbox(ctx context.Context, scope nori.Scope) (int, error) {
	return r.pool.DrainOutboxOnce(ctx, scope)
}

// Remember persists or revision-checks a Core Memory entry with audience-safe visibility.
func (r *Runtime) Remember(ctx context.Context, scope nori.Scope, audience nori.Audience, req RememberRequest) (nori.CoreMemory, error) {
	return r.memory.Remember(ctx, scope, audience, memory.RememberRequest{
		Content:          req.Content,
		About:            req.About,
		Section:          req.Section,
		ReplacesID:       req.ReplacesID,
		Quote:            req.Quote,
		SourceInputID:    req.SourceInputID,
		Pinned:           req.Pinned,
		ExpectedRevision: req.ExpectedRevision,
	})
}

// Forget removes a Core Memory entry when authorized by provenance or admin role.
func (r *Runtime) Forget(ctx context.Context, scope nori.Scope, memoryID string) error {
	return r.memory.Forget(ctx, scope, memoryID)
}

// ListCoreMemories returns audience-visible Core Memories in deterministic ID order.
func (r *Runtime) ListCoreMemories(ctx context.Context, scope nori.Scope, audience nori.Audience) ([]nori.CoreMemory, error) {
	return r.memory.ListCoreMemories(ctx, scope, audience)
}

// AppendDailyLog appends an audience-scoped episodic Daily Log entry.
func (r *Runtime) AppendDailyLog(ctx context.Context, scope nori.Scope, audience nori.Audience, entry nori.DailyLogEntry) (nori.DailyLogEntry, error) {
	return r.memory.AppendDailyLog(ctx, scope, audience, entry)
}

// ListDailyLogs returns audience-visible Daily Log entries within [fromDate, toDate].
func (r *Runtime) ListDailyLogs(ctx context.Context, scope nori.Scope, audience nori.Audience, fromDate, toDate string, limit int) ([]nori.DailyLogEntry, error) {
	return r.memory.ListDailyLogs(ctx, scope, audience, fromDate, toDate, limit)
}

// GetWorkingMemory returns the current rolling compaction Working Memory for conversationID.
func (r *Runtime) GetWorkingMemory(ctx context.Context, scope nori.Scope, conversationID string) (*nori.WorkingMemory, error) {
	return r.memory.GetWorkingMemory(ctx, scope, conversationID)
}

// CompactConversation runs pre-compaction extraction and working memory update under
// the agent's consolidate lane lease.
func (r *Runtime) CompactConversation(ctx context.Context, scope nori.Scope, extractOnly bool) (CompactionResult, error) {
	res, err := r.memory.CompactConversation(ctx, scope, r.surface, r.workerID, r.leaseTTL, extractOnly)
	if err != nil {
		return CompactionResult{}, err
	}
	return CompactionResult{
		CoreUpserts:      res.CoreUpserts,
		DailyLogs:        res.DailyLogs,
		WorkingMemory:    res.WorkingMemory,
		ExtractedTurnIDs: res.ExtractedTurnIDs,
	}, nil
}

// Dream runs periodic memory consolidation under the agent's consolidate lane lease.
func (r *Runtime) Dream(ctx context.Context, scope nori.Scope) (DreamResult, error) {
	res, err := r.memory.Dream(ctx, scope, r.surface, r.workerID, r.leaseTTL)
	if err != nil {
		return DreamResult{}, err
	}
	return DreamResult{
		MergedCount:  res.MergedCount,
		RetiredCount: res.RetiredCount,
	}, nil
}

// SavePermissionRule creates or updates a standing tool permission rule.
func (r *Runtime) SavePermissionRule(ctx context.Context, scope nori.Scope, rule nori.PermissionRule) (nori.PermissionRule, error) {
	return r.permissions.SaveRule(ctx, scope, rule)
}

// GetPermissionRule loads a standing permission rule by ID.
func (r *Runtime) GetPermissionRule(ctx context.Context, scope nori.Scope, ruleID string) (nori.PermissionRule, error) {
	return r.permissions.GetRule(ctx, scope, ruleID)
}

// UpdatePermissionRule updates an existing standing permission rule by ID.
func (r *Runtime) UpdatePermissionRule(ctx context.Context, scope nori.Scope, rule nori.PermissionRule) (nori.PermissionRule, error) {
	return r.permissions.UpdateRule(ctx, scope, rule)
}

// DeletePermissionRule removes a permission rule by ID.
func (r *Runtime) DeletePermissionRule(ctx context.Context, scope nori.Scope, ruleID string) error {
	return r.permissions.DeleteRule(ctx, scope, ruleID)
}

// ListPermissionRules lists permission rules visible in scope.
func (r *Runtime) ListPermissionRules(ctx context.Context, scope nori.Scope) ([]nori.PermissionRule, error) {
	return r.permissions.ListRules(ctx, scope)
}

// ListExtensionTools returns all resolved host extension tools visible in scope
// in deterministic ascending Spec.Name order.
func (r *Runtime) ListExtensionTools(ctx context.Context, scope nori.Scope) ([]nori.ExtensionTool, error) {
	if err := scope.Validate(); err != nil {
		return nil, err
	}
	return r.extensions.ResolveTools(ctx, scope)
}

// SaveSkill creates or updates a reusable skill playbook.
func (r *Runtime) SaveSkill(ctx context.Context, scope nori.Scope, skill nori.Skill) (nori.Skill, error) {
	return r.skills.Save(ctx, scope, skill)
}

// GetSkill loads a skill playbook by slug.
func (r *Runtime) GetSkill(ctx context.Context, scope nori.Scope, slug string) (nori.Skill, error) {
	return r.skills.Get(ctx, scope, slug)
}

// ListSkills returns skills for scope, optionally filtered to enabled skills.
func (r *Runtime) ListSkills(ctx context.Context, scope nori.Scope, enabledOnly bool) ([]nori.Skill, error) {
	return r.skills.List(ctx, scope, enabledOnly)
}

// DeleteSkill removes a user-defined skill playbook by slug. Returns
// nori.ErrBuiltinProtected when slug matches a host-supplied built-in skill.
func (r *Runtime) DeleteSkill(ctx context.Context, scope nori.Scope, slug string) error {
	return r.skills.Delete(ctx, scope, slug)
}

// ResetSkill resets a customized built-in skill back to its host-supplied
// default and returns the default skill.
func (r *Runtime) ResetSkill(ctx context.Context, scope nori.Scope, slug string) (nori.Skill, error) {
	return r.skills.Reset(ctx, scope, slug)
}

// GetTask loads a TaskRun by ID.
func (r *Runtime) GetTask(ctx context.Context, scope nori.Scope, taskID string) (nori.TaskRun, error) {
	return r.tasks.GetTask(ctx, scope, taskID)
}

// ListTasks returns all TaskRuns for scope in deterministic ascending ID order.
func (r *Runtime) ListTasks(ctx context.Context, scope nori.Scope) ([]nori.TaskRun, error) {
	return r.tasks.ListTasks(ctx, scope)
}

// AcceptTaskCommand applies a task control command (steer, answer, stop, hold,
// or in-place continue) to an active or partial task.
func (r *Runtime) AcceptTaskCommand(ctx context.Context, scope nori.Scope, cmd nori.TaskCommand) (nori.TaskCommand, error) {
	return r.tasks.AcceptCommand(ctx, scope, cmd)
}

// ContinueTask creates a continuation TaskRun linked via ContinuesTaskID from a
// partial, failed, or cancelled task with an updated spending budget.
func (r *Runtime) ContinueTask(ctx context.Context, scope nori.Scope, taskID string, budgetUSD float64, note string) (nori.TaskRun, error) {
	return r.tasks.ContinueTask(ctx, scope, taskID, budgetUSD, note)
}

// ListTaskToolCalls returns all durable ToolCallRecords for taskID in chronological order.
func (r *Runtime) ListTaskToolCalls(ctx context.Context, scope nori.Scope, taskID string) ([]nori.ToolCallRecord, error) {
	return r.tasks.ListTaskToolCalls(ctx, scope, taskID)
}

// ListAllToolCalls returns durable ToolCallRecords visible in scope ordered newest-first.
func (r *Runtime) ListAllToolCalls(ctx context.Context, scope nori.Scope, limit int) ([]nori.ToolCallRecord, error) {
	return r.tasks.ListAllToolCalls(ctx, scope, limit)
}

// GetToolCall loads a durable ToolCallRecord by IdempotencyKey (operation_id) or CallID.
func (r *Runtime) GetToolCall(ctx context.Context, scope nori.Scope, id string) (nori.ToolCallRecord, error) {
	return r.tasks.GetToolCall(ctx, scope, id)
}

// SummarizeUsage aggregates token and cost counters in scope since the given timestamp.
func (r *Runtime) SummarizeUsage(ctx context.Context, scope nori.Scope, since time.Time) (nori.UsageSummary, error) {
	return usage.Summarize(ctx, r.store, scope, since)
}

// DeleteNamespace cascades deletion across all Nori tables for scope.NamespaceID.
// Requires scope.IsAdmin == true.
func (r *Runtime) DeleteNamespace(ctx context.Context, scope nori.Scope) error {
	return r.store.DeleteNamespace(ctx, scope)
}

// Close flushes and shuts down optional telemetry exporters owned by this Runtime.
func (r *Runtime) Close() error {
	if r == nil || r.shutdownTracer == nil {
		return nil
	}
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	return r.shutdownTracer(ctx)
}

type localInklingResolver struct {
	client *llmguard.OpenAICompatClient
	model  string
}

func (r *localInklingResolver) ResolveModel(_ context.Context, _ nori.ModelTarget) (nori.ResolvedModel, error) {
	return nori.ResolvedModel{
		Client:        r.client,
		Provider:      "local",
		Model:         r.model,
		BillingSource: nori.BillingLocal,
		EndpointURL:   r.client.BaseURL(),
	}, nil
}

// NewLocalInklingResolver returns a ModelResolver targeting a local Inkling Mini 2
// / Ollama OpenAI-compatible server (defaulting to NORI_LOCAL_MODEL_URL or
// http://127.0.0.1:11434/v1 and inkling-2-mini:latest).
func NewLocalInklingResolver(baseURL, model string) nori.ModelResolver {
	client := llmguard.NewLocalInklingClient(baseURL, model, nil)
	m := strings.TrimSpace(model)
	if m == "" {
		m = defaultLocalModel
	}
	return &localInklingResolver{
		client: client,
		model:  m,
	}
}

// BuildConversationPrompt constructs the deterministic provider-neutral chat
// prompt for an outer conversation turn.
func BuildConversationPrompt(
	surface nori.Surface,
	scope nori.Scope,
	audience nori.Audience,
	now time.Time,
	modelName string,
	coreMemories []nori.CoreMemory,
	activeTasks []nori.TaskRun,
	recentHistory []nori.Message,
	advisory map[string]json.RawMessage,
	input nori.Input,
) []nori.ChatMessage {
	return prompts.BuildConversationMessages(prompts.ConversationPromptInput{
		Surface:         surface,
		Scope:           scope,
		Audience:        audience,
		Now:             now,
		ModelName:       modelName,
		CoreMemories:    coreMemories,
		ActiveTasks:     activeTasks,
		RecentHistory:   recentHistory,
		AdvisoryContext: advisory,
		CurrentInput:    input,
	})
}

// CoreConversationTools returns the deterministically sorted core outer-loop
// conversation tool specifications.
func CoreConversationTools() []nori.ToolSpec {
	return prompts.ConversationTools()
}
