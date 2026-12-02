package task

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"strings"
	"time"

	"github.com/a-barwick/nori/internal/conversation"
	"github.com/a-barwick/nori/internal/extensions"
	"github.com/a-barwick/nori/internal/llmguard"
	"github.com/a-barwick/nori/internal/memory"
	"github.com/a-barwick/nori/internal/permissions"
	"github.com/a-barwick/nori/internal/skills"
	"github.com/a-barwick/nori/internal/store"
	"github.com/a-barwick/nori/pkg/nori"
	"github.com/google/uuid"
)

const (
	defaultLeaseTTL = 30 * time.Second
	defaultMaxSteps = 12

	// kindTaskState stores companion durable step history and paused tool
	// invocation state for a TaskRun inside nori_records.
	kindTaskState = "task_state"
)

// Config configures the durable background TaskRunner.
type Config struct {
	Store       store.Store
	Guard       *llmguard.Guard
	Memory      *memory.Service
	Skills      *skills.Service
	Permissions *permissions.Service
	Extensions  *extensions.Registry
	Surface     nori.Surface
	Clock       func() time.Time
	IDGen       func() string
	LeaseTTL    time.Duration
	MaxSteps    int
}

// Runner executes background TaskRuns step-by-step under per-task distributed
// leases and handles outer-to-inner task control commands.
type Runner struct {
	cfg Config
}

var _ conversation.TaskCommandHandler = (*Runner)(nil)

// NewRunner constructs a Runner with normalized defaults.
func NewRunner(cfg Config) *Runner {
	if cfg.Clock == nil {
		cfg.Clock = func() time.Time { return time.Now().UTC() }
	}
	if cfg.IDGen == nil {
		cfg.IDGen = func() string { return uuid.NewString() }
	}
	if cfg.LeaseTTL <= 0 {
		cfg.LeaseTTL = defaultLeaseTTL
	}
	if cfg.MaxSteps <= 0 {
		cfg.MaxSteps = defaultMaxSteps
	}
	if cfg.Extensions == nil {
		cfg.Extensions = extensions.NewRegistry(cfg.Surface.Extensions...)
	}
	if cfg.Permissions == nil && cfg.Store != nil {
		cfg.Permissions = permissions.NewService(cfg.Store, cfg.Clock)
	}
	return &Runner{cfg: cfg}
}

func (r *Runner) now() time.Time {
	return r.cfg.Clock().UTC()
}

func (r *Runner) nextID(prefix string) string {
	raw := strings.TrimSpace(r.cfg.IDGen())
	if raw == "" {
		raw = uuid.NewString()
	}
	id := prefix + "_" + sanitizeID(raw)
	if len(id) > nori.MaxIDLength {
		id = id[:nori.MaxIDLength]
	}
	return id
}

func sanitizeID(s string) string {
	var b strings.Builder
	b.Grow(len(s))
	for i := 0; i < len(s); i++ {
		c := s[i]
		if (c >= 'a' && c <= 'z') || (c >= 'A' && c <= 'Z') || (c >= '0' && c <= '9') || c == '.' || c == '_' || c == '-' {
			b.WriteByte(c)
		} else {
			b.WriteByte('_')
		}
	}
	if b.Len() == 0 {
		return "id"
	}
	return b.String()
}

type pausedToolCall struct {
	Step       int             `json:"step"`
	CallID     string          `json:"call_id"`
	ToolName   string          `json:"tool_name"`
	Arguments  json.RawMessage `json:"arguments,omitempty"`
	QuestionID string          `json:"question_id"`
}

type taskState struct {
	History    []nori.ChatMessage `json:"history,omitempty"`
	PausedTool *pausedToolCall    `json:"paused_tool,omitempty"`
	ChildParts []json.RawMessage  `json:"child_parts,omitempty"`
}

// Dispatch creates a new background TaskRun, persists it inside tx, appends a
// task.created event, and schedules a wake on the task's lane.
func (r *Runner) Dispatch(
	ctx context.Context,
	tx store.Tx,
	scope nori.Scope,
	audience nori.Audience,
	turn nori.Turn,
	args conversation.DispatchArgs,
) (nori.TaskRun, error) {
	if err := scope.Validate(); err != nil {
		return nori.TaskRun{}, err
	}
	reqText := strings.TrimSpace(args.Request)
	if reqText == "" {
		return nori.TaskRun{}, fmt.Errorf("%w: task request is required", nori.ErrInvalidID)
	}
	if args.ForTaskID != "" && !nori.ValidID(args.ForTaskID) {
		return nori.TaskRun{}, fmt.Errorf("%w: parent task id %q", nori.ErrInvalidID, args.ForTaskID)
	}
	if args.QuestionID != "" && !nori.ValidID(args.QuestionID) {
		return nori.TaskRun{}, fmt.Errorf("%w: parent question id %q", nori.ErrInvalidID, args.QuestionID)
	}
	if audience == "" {
		audience = scope.EffectiveAudience()
	}

	if args.ForTaskID != "" {
		parent, _, err := getTaskTx(ctx, tx, args.ForTaskID)
		if err != nil {
			return nori.TaskRun{}, err
		}
		if !authorizeTaskCommand(scope, parent) {
			return nori.TaskRun{}, nori.ErrUnauthorized
		}
		if audience == nori.AudiencePrivate && parent.Origin.Audience == nori.AudienceShared {
			return nori.TaskRun{}, nori.ErrUnauthorized
		}
		if parent.Origin.Audience == nori.AudiencePrivate && audience == nori.AudienceShared {
			return nori.TaskRun{}, nori.ErrUnauthorized
		}
	}

	now := r.now()
	taskID := r.nextID("task")

	originConvID := turn.ConversationID
	if originConvID == "" {
		originConvID = scope.ConversationID
	}
	originActorID := turn.ActorID
	if originActorID == "" {
		originActorID = scope.ActorID
	}
	originActorName := turn.ActorName
	if originActorName == "" {
		originActorName = scope.ActorName
	}

	tr := nori.TaskRun{
		ID:               taskID,
		ParentTaskID:     args.ForTaskID,
		ParentQuestionID: args.QuestionID,
		NamespaceID:      scope.NamespaceID,
		AgentID:          scope.AgentID,
		Origin: nori.TaskOrigin{
			ConversationID: originConvID,
			TurnID:         turn.ID,
			InputID:        turn.InputID,
			ActorID:        originActorID,
			ActorName:      originActorName,
			Audience:       audience,
		},
		Request:     reqText,
		Attachments: cloneAttachments(args.Attachments),
		Status:      nori.TaskQueued,
		Step:        0,
		Revision:    1,
		BudgetUSD:   args.BudgetUSD,
		CreatedAt:   now,
		UpdatedAt:   now,
	}

	saved, err := putTaskTx(ctx, tx, tr, store.PutRecordOpts{CreateOnly: true})
	if err != nil {
		return nori.TaskRun{}, err
	}
	tr.Revision = saved.Revision

	if _, err := r.appendTaskEvent(ctx, tx, tr, "task.created", map[string]any{
		"task_id":            tr.ID,
		"status":             tr.Status,
		"request":            tr.Request,
		"parent_task_id":     tr.ParentTaskID,
		"parent_question_id": tr.ParentQuestionID,
	}, now); err != nil {
		return nori.TaskRun{}, err
	}

	if err := tx.ScheduleWake(ctx, nori.TaskLane(tr.ID), now, now, "task_created"); err != nil {
		return nori.TaskRun{}, err
	}

	return tr, nil
}

// Steer enqueues a CmdSteer command onto a non-terminal TaskRun with CAS and
// schedules an immediate task lane wake.
func (r *Runner) Steer(
	ctx context.Context,
	tx store.Tx,
	scope nori.Scope,
	taskID string,
	text string,
	interrupt bool,
) (nori.TaskCommand, error) {
	if err := scope.Validate(); err != nil {
		return nori.TaskCommand{}, err
	}
	if !nori.ValidID(taskID) {
		return nori.TaskCommand{}, fmt.Errorf("%w: task_id %q", nori.ErrInvalidID, taskID)
	}
	tr, rev, err := getTaskTx(ctx, tx, taskID)
	if err != nil {
		return nori.TaskCommand{}, err
	}
	if !authorizeTaskCommand(scope, tr) {
		return nori.TaskCommand{}, nori.ErrUnauthorized
	}
	if tr.Status.IsTerminal() {
		return nori.TaskCommand{}, nori.ErrBusy
	}

	now := r.now()
	cmd := nori.TaskCommand{
		ID:        r.nextID("cmd"),
		Kind:      nori.CmdSteer,
		TaskID:    taskID,
		Interrupt: interrupt,
		Text:      text,
		ActorID:   scope.ActorID,
		CreatedAt: now,
	}
	tr.PendingCommands = append(tr.PendingCommands, cmd)
	tr.UpdatedAt = now

	saved, err := putTaskTx(ctx, tx, tr, store.PutRecordOpts{ExpectedRevision: rev})
	if err != nil {
		return nori.TaskCommand{}, err
	}
	tr.Revision = saved.Revision

	if _, err := r.appendTaskEvent(ctx, tx, tr, "task.steered", map[string]any{
		"task_id":    tr.ID,
		"command_id": cmd.ID,
		"interrupt":  interrupt,
	}, now); err != nil {
		return nori.TaskCommand{}, err
	}

	if err := tx.ScheduleWake(ctx, nori.TaskLane(taskID), now, now, "task_steer"); err != nil {
		return nori.TaskCommand{}, err
	}
	return cmd, nil
}

// Answer resolves a TaskRun's active CurrentQuestion (matching questionID
// exactly), appends CmdAnswer, transitions TaskNeedsInput -> TaskRunning, and
// schedules an immediate wake.
func (r *Runner) Answer(
	ctx context.Context,
	tx store.Tx,
	scope nori.Scope,
	taskID string,
	questionID string,
	answer string,
) (nori.TaskCommand, error) {
	if err := scope.Validate(); err != nil {
		return nori.TaskCommand{}, err
	}
	if !nori.ValidID(taskID) {
		return nori.TaskCommand{}, fmt.Errorf("%w: task_id %q", nori.ErrInvalidID, taskID)
	}
	if strings.TrimSpace(questionID) == "" {
		return nori.TaskCommand{}, fmt.Errorf("%w: question_id is required", nori.ErrInvalidID)
	}

	tr, rev, err := getTaskTx(ctx, tx, taskID)
	if err != nil {
		return nori.TaskCommand{}, err
	}
	if !authorizeTaskCommand(scope, tr) {
		return nori.TaskCommand{}, nori.ErrUnauthorized
	}
	if tr.Status.IsTerminal() {
		return nori.TaskCommand{}, nori.ErrBusy
	}
	if tr.CurrentQuestion == nil {
		return nori.TaskCommand{}, fmt.Errorf("%w: no active question for task %q", nori.ErrNotFound, taskID)
	}
	if tr.CurrentQuestion.ID != questionID || tr.CurrentQuestion.Resolved {
		return nori.TaskCommand{}, fmt.Errorf("%w: question %q does not match active unresolved question", nori.ErrBusy, questionID)
	}

	now := r.now()
	qCopy := *tr.CurrentQuestion
	qCopy.Resolved = true
	qCopy.Answer = answer
	tr.CurrentQuestion = &qCopy

	cmd := nori.TaskCommand{
		ID:         r.nextID("cmd"),
		Kind:       nori.CmdAnswer,
		TaskID:     taskID,
		QuestionID: questionID,
		Text:       answer,
		ActorID:    scope.ActorID,
		CreatedAt:  now,
	}
	tr.PendingCommands = append(tr.PendingCommands, cmd)
	if tr.Status == nori.TaskNeedsInput {
		tr.Status = nori.TaskRunning
	}
	tr.UpdatedAt = now

	saved, err := putTaskTx(ctx, tx, tr, store.PutRecordOpts{ExpectedRevision: rev})
	if err != nil {
		return nori.TaskCommand{}, err
	}
	tr.Revision = saved.Revision

	if _, err := r.appendTaskEvent(ctx, tx, tr, "task.answered", map[string]any{
		"task_id":     tr.ID,
		"question_id": questionID,
		"command_id":  cmd.ID,
	}, now); err != nil {
		return nori.TaskCommand{}, err
	}

	if err := tx.ScheduleWake(ctx, nori.TaskLane(taskID), now, now, "task_answer"); err != nil {
		return nori.TaskCommand{}, err
	}
	return cmd, nil
}

// Stop appends CmdStop onto taskID, cancels any non-terminal descendant
// subtasks with ParentTaskID == taskID, and schedules taskID's wake.
func (r *Runner) Stop(
	ctx context.Context,
	tx store.Tx,
	scope nori.Scope,
	taskID string,
) (nori.TaskCommand, error) {
	if err := scope.Validate(); err != nil {
		return nori.TaskCommand{}, err
	}
	if !nori.ValidID(taskID) {
		return nori.TaskCommand{}, fmt.Errorf("%w: task_id %q", nori.ErrInvalidID, taskID)
	}
	tr, rev, err := getTaskTx(ctx, tx, taskID)
	if err != nil {
		return nori.TaskCommand{}, err
	}
	if !authorizeTaskCommand(scope, tr) {
		return nori.TaskCommand{}, nori.ErrUnauthorized
	}
	if tr.Status.IsTerminal() {
		return nori.TaskCommand{}, nori.ErrBusy
	}

	now := r.now()
	cmd := nori.TaskCommand{
		ID:        r.nextID("cmd"),
		Kind:      nori.CmdStop,
		TaskID:    taskID,
		ActorID:   scope.ActorID,
		CreatedAt: now,
	}
	tr.PendingCommands = append(tr.PendingCommands, cmd)
	tr.UpdatedAt = now

	saved, err := putTaskTx(ctx, tx, tr, store.PutRecordOpts{ExpectedRevision: rev})
	if err != nil {
		return nori.TaskCommand{}, err
	}
	tr.Revision = saved.Revision

	if err := r.cancelChildSubtasksTx(ctx, tx, scope, taskID, now); err != nil {
		return nori.TaskCommand{}, err
	}

	if _, err := r.appendTaskEvent(ctx, tx, tr, "task.stop_requested", map[string]any{
		"task_id":    tr.ID,
		"command_id": cmd.ID,
	}, now); err != nil {
		return nori.TaskCommand{}, err
	}

	if err := tx.ScheduleWake(ctx, nori.TaskLane(taskID), now, now, "task_stop"); err != nil {
		return nori.TaskCommand{}, err
	}
	return cmd, nil
}

// Hold attaches a deferred user follow-up question onto an unfinished TaskRun
// without altering its status or ongoing execution.
func (r *Runner) Hold(
	ctx context.Context,
	tx store.Tx,
	scope nori.Scope,
	taskID string,
	question string,
) (nori.TaskHold, error) {
	if err := scope.Validate(); err != nil {
		return nori.TaskHold{}, err
	}
	if !nori.ValidID(taskID) {
		return nori.TaskHold{}, fmt.Errorf("%w: task_id %q", nori.ErrInvalidID, taskID)
	}
	q := strings.TrimSpace(question)
	if q == "" {
		return nori.TaskHold{}, fmt.Errorf("%w: hold question is required", nori.ErrInvalidID)
	}
	tr, rev, err := getTaskTx(ctx, tx, taskID)
	if err != nil {
		return nori.TaskHold{}, err
	}
	if !authorizeTaskCommand(scope, tr) {
		return nori.TaskHold{}, nori.ErrUnauthorized
	}
	if tr.Status.IsTerminal() {
		return nori.TaskHold{}, nori.ErrBusy
	}

	now := r.now()
	convID := scope.ConversationID
	if convID == "" {
		convID = tr.Origin.ConversationID
	}
	hold := nori.TaskHold{
		ID:             r.nextID("hold"),
		TaskID:         taskID,
		ConversationID: convID,
		ActorID:        scope.ActorID,
		Question:       q,
		CreatedAt:      now,
	}
	tr.Holds = append(tr.Holds, hold)
	tr.UpdatedAt = now

	saved, err := putTaskTx(ctx, tx, tr, store.PutRecordOpts{ExpectedRevision: rev})
	if err != nil {
		return nori.TaskHold{}, err
	}
	tr.Revision = saved.Revision

	if _, err := r.appendTaskEvent(ctx, tx, tr, "task.hold", map[string]any{
		"task_id": tr.ID,
		"hold_id": hold.ID,
	}, now); err != nil {
		return nori.TaskHold{}, err
	}
	return hold, nil
}

// GetTask loads a single TaskRun within scope.
func (r *Runner) GetTask(ctx context.Context, scope nori.Scope, taskID string) (nori.TaskRun, error) {
	if r == nil || r.cfg.Store == nil {
		return nori.TaskRun{}, errors.New("task: runner store is nil")
	}
	if err := scope.Validate(); err != nil {
		return nori.TaskRun{}, err
	}
	if !nori.ValidID(taskID) {
		return nori.TaskRun{}, fmt.Errorf("%w: task_id %q", nori.ErrInvalidID, taskID)
	}

	var out nori.TaskRun
	err := r.cfg.Store.WithTx(ctx, scope, func(tx store.Tx) error {
		tr, _, txErr := getTaskTx(ctx, tx, taskID)
		if txErr != nil {
			return txErr
		}
		if !authorizeTaskRead(scope, tr) {
			return nori.ErrUnauthorized
		}
		out = tr
		return nil
	})
	if err != nil {
		return nori.TaskRun{}, err
	}
	return out, nil
}

// ListTasks returns all TaskRuns for scope in deterministic ascending ID order.
func (r *Runner) ListTasks(ctx context.Context, scope nori.Scope) ([]nori.TaskRun, error) {
	if r == nil || r.cfg.Store == nil {
		return nil, errors.New("task: runner store is nil")
	}
	if err := scope.Validate(); err != nil {
		return nil, err
	}

	var out []nori.TaskRun
	err := r.cfg.Store.WithTx(ctx, scope, func(tx store.Tx) error {
		recs, txErr := tx.ListRecords(ctx, store.ListRecordsOpts{Kind: store.KindTask})
		if txErr != nil {
			return txErr
		}
		out = make([]nori.TaskRun, 0, len(recs))
		for _, rec := range recs {
			var tr nori.TaskRun
			if uErr := json.Unmarshal(rec.Payload, &tr); uErr != nil {
				return fmt.Errorf("task: decode task %q: %w", rec.Key, uErr)
			}
			tr.Revision = rec.Revision
			if !authorizeTaskRead(scope, tr) {
				continue
			}
			out = append(out, tr)
		}
		return nil
	})
	if err != nil {
		return nil, err
	}
	return out, nil
}

func authorizeTaskRead(scope nori.Scope, tr nori.TaskRun) bool {
	if scope.IsAdmin {
		return true
	}
	if tr.Origin.Audience == nori.AudiencePrivate {
		if scope.Audience == nori.AudienceShared {
			return false
		}
		if scope.ActorID != "" && tr.Origin.ActorID != "" && scope.ActorID != tr.Origin.ActorID {
			return false
		}
	}
	return true
}

func authorizeTaskCommand(scope nori.Scope, tr nori.TaskRun) bool {
	if scope.IsAdmin {
		return true
	}
	if tr.Origin.Audience == nori.AudiencePrivate {
		if scope.Audience == nori.AudienceShared {
			return false
		}
		if tr.Origin.ActorID != "" && scope.ActorID != tr.Origin.ActorID {
			return false
		}
	}
	return true
}

func (r *Runner) cancelChildSubtasksTx(ctx context.Context, tx store.Tx, scope nori.Scope, rootTaskID string, now time.Time) error {
	recs, err := tx.ListRecords(ctx, store.ListRecordsOpts{Kind: store.KindTask})
	if err != nil {
		return err
	}
	type taskEntry struct {
		task nori.TaskRun
		rev  int64
	}
	byParent := make(map[string][]taskEntry)
	for _, rec := range recs {
		var tr nori.TaskRun
		if uErr := json.Unmarshal(rec.Payload, &tr); uErr != nil {
			continue
		}
		tr.Revision = rec.Revision
		if tr.ParentTaskID != "" {
			byParent[tr.ParentTaskID] = append(byParent[tr.ParentTaskID], taskEntry{task: tr, rev: rec.Revision})
		}
	}

	queue := []string{rootTaskID}
	visited := map[string]bool{rootTaskID: true}
	for len(queue) > 0 {
		parentID := queue[0]
		queue = queue[1:]
		for _, entry := range byParent[parentID] {
			child := entry.task
			if visited[child.ID] {
				continue
			}
			visited[child.ID] = true
			queue = append(queue, child.ID)

			if child.Status.IsTerminal() {
				continue
			}
			cmd := nori.TaskCommand{
				ID:           r.nextID("cmd"),
				Kind:         nori.CmdStop,
				TaskID:       child.ID,
				ActorID:      scope.ActorID,
				Applied:      true,
				Incorporated: true,
				CreatedAt:    now,
			}
			child.AppliedCommands = append(child.AppliedCommands, cmd)
			child.PendingCommands = nil
			child.Status = nori.TaskCancelled
			completedAt := now
			child.CompletedAt = &completedAt
			child.UpdatedAt = now
			if _, err := putTaskTx(ctx, tx, child, store.PutRecordOpts{ExpectedRevision: entry.rev}); err != nil {
				return err
			}
			if _, err := r.appendTaskEvent(ctx, tx, child, "task.cancelled", map[string]any{
				"task_id":        child.ID,
				"parent_task_id": child.ParentTaskID,
				"reason":         "parent_stopped",
			}, now); err != nil {
				return err
			}
			if err := tx.ClearWake(ctx, nori.TaskLane(child.ID)); err != nil {
				return err
			}
		}
	}
	return nil
}

func (r *Runner) appendTaskEvent(ctx context.Context, tx store.Tx, tr nori.TaskRun, kind string, payload any, now time.Time) (nori.Event, error) {
	raw, err := json.Marshal(payload)
	if err != nil {
		return nori.Event{}, err
	}
	ev := nori.Event{
		ID:             r.nextID("evt"),
		NamespaceID:    tr.NamespaceID,
		AgentID:        tr.AgentID,
		ConversationID: tr.Origin.ConversationID,
		TaskID:         tr.ID,
		TurnID:         tr.Origin.TurnID,
		Kind:           kind,
		Payload:        raw,
		CreatedAt:      now,
	}
	return tx.AppendEvent(ctx, ev)
}

func getTaskTx(ctx context.Context, tx store.Tx, taskID string) (nori.TaskRun, int64, error) {
	rec, err := tx.GetRecord(ctx, store.KindTask, taskID)
	if err != nil {
		return nori.TaskRun{}, 0, err
	}
	var tr nori.TaskRun
	if err := json.Unmarshal(rec.Payload, &tr); err != nil {
		return nori.TaskRun{}, 0, fmt.Errorf("task: decode task %q: %w", taskID, err)
	}
	tr.Revision = rec.Revision
	return tr, rec.Revision, nil
}

func putTaskTx(ctx context.Context, tx store.Tx, tr nori.TaskRun, opts store.PutRecordOpts) (store.Record, error) {
	payload, err := json.Marshal(tr)
	if err != nil {
		return store.Record{}, fmt.Errorf("task: encode task %q: %w", tr.ID, err)
	}
	rec := store.Record{
		NamespaceID:   tr.NamespaceID,
		AgentID:       tr.AgentID,
		Kind:          store.KindTask,
		Key:           tr.ID,
		Visibility:    nori.VisibilityAgentShared,
		SourceActorID: tr.Origin.ActorID,
		Payload:       payload,
		CreatedAt:     tr.CreatedAt,
		UpdatedAt:     tr.UpdatedAt,
	}
	return tx.PutRecord(ctx, rec, opts)
}

func getTaskStateTx(ctx context.Context, tx store.Tx, taskID string) (taskState, int64, error) {
	rec, err := tx.GetRecord(ctx, kindTaskState, taskID)
	if err != nil {
		if errors.Is(err, nori.ErrNotFound) {
			return taskState{}, 0, nil
		}
		return taskState{}, 0, err
	}
	var st taskState
	if err := json.Unmarshal(rec.Payload, &st); err != nil {
		return taskState{}, 0, fmt.Errorf("task: decode task state %q: %w", taskID, err)
	}
	return st, rec.Revision, nil
}

func putTaskStateTx(ctx context.Context, tx store.Tx, tr nori.TaskRun, st taskState, expectedRev int64, now time.Time) error {
	payload, err := json.Marshal(st)
	if err != nil {
		return fmt.Errorf("task: encode task state %q: %w", tr.ID, err)
	}
	rec := store.Record{
		NamespaceID:   tr.NamespaceID,
		AgentID:       tr.AgentID,
		Kind:          kindTaskState,
		Key:           tr.ID,
		Visibility:    nori.VisibilityAgentShared,
		SourceActorID: tr.Origin.ActorID,
		Payload:       payload,
		CreatedAt:     now,
		UpdatedAt:     now,
	}
	opts := store.PutRecordOpts{}
	if expectedRev > 0 {
		opts.ExpectedRevision = expectedRev
	}
	_, err = tx.PutRecord(ctx, rec, opts)
	return err
}

func cloneAttachments(in []nori.AttachmentMeta) []nori.AttachmentMeta {
	if len(in) == 0 {
		return nil
	}
	out := make([]nori.AttachmentMeta, len(in))
	copy(out, in)
	return out
}
