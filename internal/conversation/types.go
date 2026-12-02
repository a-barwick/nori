package conversation

import (
	"context"
	"encoding/json"
	"fmt"
	"strings"
	"time"

	"github.com/a-barwick/nori/internal/extensions"
	"github.com/a-barwick/nori/internal/llmguard"
	"github.com/a-barwick/nori/internal/memory"
	"github.com/a-barwick/nori/internal/permissions"
	"github.com/a-barwick/nori/internal/skills"
	"github.com/a-barwick/nori/internal/store"
	"github.com/a-barwick/nori/pkg/nori"
)

// DefaultContextTimeout is the default fail-open deadline for Surface.ContextProviders.
const DefaultContextTimeout = 500 * time.Millisecond

const (
	defaultLeaseTTL            = 30 * time.Second
	defaultMaxDirectToolRounds = 6
)

// DispatchArgs carries arguments for dispatching a new background task or subtask.
type DispatchArgs struct {
	Title       string
	Request     string
	ForTaskID   string
	QuestionID  string
	Attachments []nori.AttachmentMeta
	BudgetUSD   float64
}

// TaskCommandHandler executes outer-to-inner task control commands atomically
// inside the conversation settlement transaction.
type TaskCommandHandler interface {
	Dispatch(ctx context.Context, tx store.Tx, scope nori.Scope, audience nori.Audience, turn nori.Turn, args DispatchArgs) (nori.TaskRun, error)
	Steer(ctx context.Context, tx store.Tx, scope nori.Scope, taskID, text string, interrupt bool) (nori.TaskCommand, error)
	Answer(ctx context.Context, tx store.Tx, scope nori.Scope, taskID, questionID, answer string) (nori.TaskCommand, error)
	Stop(ctx context.Context, tx store.Tx, scope nori.Scope, taskID string) (nori.TaskCommand, error)
	Hold(ctx context.Context, tx store.Tx, scope nori.Scope, taskID, question string) (nori.TaskHold, error)
}

// EphemeralPublisher fans out non-persisted live streaming events (such as
// token.delta with Seq == 0) to active subscribers without touching nori_events.
type EphemeralPublisher interface {
	Publish(ev nori.Event)
}

// Config configures a conversation Runner.
type Config struct {
	Store               store.Store
	Guard               *llmguard.Guard
	Memory              *memory.Service
	Skills              *skills.Service
	Permissions         *permissions.Service
	Extensions          *extensions.Registry
	Surface             nori.Surface
	Clock               func() time.Time
	IDGen               func() string
	LeaseTTL            time.Duration
	ContextTimeout      time.Duration
	MaxDirectToolRounds int
	TaskCommands        TaskCommandHandler
	EphemeralStream     EphemeralPublisher
}

// defaultTaskCommandHandler provides a built-in fallback TaskCommandHandler
// when no external task.Runner has been wired via Config or SetTaskCommandHandler.
type defaultTaskCommandHandler struct {
	runner *Runner
}

func authorizeTaskCommand(scope nori.Scope, tr nori.TaskRun) error {
	if scope.IsAdmin {
		return nil
	}
	if tr.Origin.Audience == nori.AudiencePrivate {
		if scope.Audience == nori.AudienceShared {
			return nori.ErrUnauthorized
		}
		if tr.Origin.ActorID != "" && scope.ActorID != tr.Origin.ActorID {
			return nori.ErrUnauthorized
		}
	}
	return nil
}

func (h *defaultTaskCommandHandler) Dispatch(
	ctx context.Context,
	tx store.Tx,
	scope nori.Scope,
	audience nori.Audience,
	turn nori.Turn,
	args DispatchArgs,
) (nori.TaskRun, error) {
	reqText := strings.TrimSpace(args.Request)
	if reqText == "" {
		return nori.TaskRun{}, fmt.Errorf("%w: dispatch request is required", nori.ErrInvalidID)
	}
	if args.ForTaskID != "" {
		if !nori.ValidID(args.ForTaskID) {
			return nori.TaskRun{}, fmt.Errorf("%w: for_task_id %q", nori.ErrInvalidID, args.ForTaskID)
		}
		parentRec, err := tx.GetRecord(ctx, store.KindTask, args.ForTaskID)
		if err != nil {
			return nori.TaskRun{}, err
		}
		var parent nori.TaskRun
		if err := json.Unmarshal(parentRec.Payload, &parent); err != nil {
			return nori.TaskRun{}, fmt.Errorf("conversation: decode parent task %q: %w", args.ForTaskID, err)
		}
		if err := authorizeTaskCommand(scope, parent); err != nil {
			return nori.TaskRun{}, err
		}
		if audience == nori.AudiencePrivate && parent.Origin.Audience == nori.AudienceShared {
			return nori.TaskRun{}, nori.ErrUnauthorized
		}
	}
	now := h.runner.now()
	taskID := h.runner.newID("task")
	taskRun := nori.TaskRun{
		ID:               taskID,
		Title:            strings.TrimSpace(args.Title),
		ParentTaskID:     args.ForTaskID,
		ParentQuestionID: args.QuestionID,
		NamespaceID:      scope.NamespaceID,
		AgentID:          scope.AgentID,
		Origin: nori.TaskOrigin{
			ConversationID: turn.ConversationID,
			TurnID:         turn.ID,
			InputID:        turn.InputID,
			ActorID:        turn.ActorID,
			ActorName:      turn.ActorName,
			Audience:       audience,
		},
		Request:     reqText,
		Attachments: args.Attachments,
		Status:      nori.TaskQueued,
		Step:        0,
		Revision:    1,
		BudgetUSD:   args.BudgetUSD,
		CreatedAt:   now,
		UpdatedAt:   now,
	}
	payload, err := json.Marshal(taskRun)
	if err != nil {
		return nori.TaskRun{}, fmt.Errorf("conversation: encode task: %w", err)
	}
	stored, err := tx.PutRecord(ctx, store.Record{
		NamespaceID:   scope.NamespaceID,
		AgentID:       scope.AgentID,
		Kind:          store.KindTask,
		Key:           taskRun.ID,
		Visibility:    nori.VisibilityAgentShared,
		SourceActorID: turn.ActorID,
		Payload:       payload,
		CreatedAt:     now,
		UpdatedAt:     now,
	}, store.PutRecordOpts{CreateOnly: true})
	if err != nil {
		return nori.TaskRun{}, err
	}
	taskRun.Revision = stored.Revision

	evPayload, _ := json.Marshal(map[string]any{
		"task_id":         taskRun.ID,
		"conversation_id": turn.ConversationID,
		"turn_id":         turn.ID,
		"status":          taskRun.Status,
	})
	if _, err := tx.AppendEvent(ctx, nori.Event{
		ID:             h.runner.newID("evt"),
		NamespaceID:    scope.NamespaceID,
		AgentID:        scope.AgentID,
		ConversationID: turn.ConversationID,
		TaskID:         taskRun.ID,
		TurnID:         turn.ID,
		Kind:           "task.created",
		Payload:        evPayload,
		CreatedAt:      now,
	}); err != nil {
		return nori.TaskRun{}, err
	}
	if err := tx.ScheduleWake(ctx, nori.TaskLane(taskRun.ID), now, now, "task_dispatched"); err != nil {
		return nori.TaskRun{}, err
	}
	return taskRun, nil
}

func (h *defaultTaskCommandHandler) Steer(
	ctx context.Context,
	tx store.Tx,
	scope nori.Scope,
	taskID, text string,
	interrupt bool,
) (nori.TaskCommand, error) {
	if !nori.ValidID(taskID) {
		return nori.TaskCommand{}, fmt.Errorf("%w: task_id %q", nori.ErrInvalidID, taskID)
	}
	rec, err := tx.GetRecord(ctx, store.KindTask, taskID)
	if err != nil {
		return nori.TaskCommand{}, err
	}
	var taskRun nori.TaskRun
	if err := json.Unmarshal(rec.Payload, &taskRun); err != nil {
		return nori.TaskCommand{}, fmt.Errorf("conversation: decode task %q: %w", taskID, err)
	}
	if err := authorizeTaskCommand(scope, taskRun); err != nil {
		return nori.TaskCommand{}, err
	}
	if taskRun.Status.IsTerminal() {
		return nori.TaskCommand{}, nori.ErrBusy
	}
	now := h.runner.now()
	cmd := nori.TaskCommand{
		ID:        h.runner.newID("cmd"),
		Kind:      nori.CmdSteer,
		TaskID:    taskID,
		Interrupt: interrupt,
		Text:      strings.TrimSpace(text),
		ActorID:   scope.ActorID,
		CreatedAt: now,
	}
	taskRun.PendingCommands = append(taskRun.PendingCommands, cmd)
	taskRun.Revision = rec.Revision + 1
	taskRun.UpdatedAt = now
	payload, err := json.Marshal(taskRun)
	if err != nil {
		return nori.TaskCommand{}, err
	}
	if _, err := tx.PutRecord(ctx, store.Record{
		NamespaceID:   scope.NamespaceID,
		AgentID:       scope.AgentID,
		Kind:          store.KindTask,
		Key:           taskID,
		Visibility:    nori.VisibilityAgentShared,
		SourceActorID: rec.SourceActorID,
		Payload:       payload,
		CreatedAt:     rec.CreatedAt,
		UpdatedAt:     now,
	}, store.PutRecordOpts{ExpectedRevision: rec.Revision}); err != nil {
		return nori.TaskCommand{}, err
	}
	if err := tx.ScheduleWake(ctx, nori.TaskLane(taskID), now, now, "task_steered"); err != nil {
		return nori.TaskCommand{}, err
	}
	return cmd, nil
}

func (h *defaultTaskCommandHandler) Answer(
	ctx context.Context,
	tx store.Tx,
	scope nori.Scope,
	taskID, questionID, answer string,
) (nori.TaskCommand, error) {
	if !nori.ValidID(taskID) {
		return nori.TaskCommand{}, fmt.Errorf("%w: task_id %q", nori.ErrInvalidID, taskID)
	}
	rec, err := tx.GetRecord(ctx, store.KindTask, taskID)
	if err != nil {
		return nori.TaskCommand{}, err
	}
	var taskRun nori.TaskRun
	if err := json.Unmarshal(rec.Payload, &taskRun); err != nil {
		return nori.TaskCommand{}, fmt.Errorf("conversation: decode task %q: %w", taskID, err)
	}
	if err := authorizeTaskCommand(scope, taskRun); err != nil {
		return nori.TaskCommand{}, err
	}
	if taskRun.Status.IsTerminal() {
		return nori.TaskCommand{}, nori.ErrBusy
	}
	if taskRun.CurrentQuestion == nil {
		return nori.TaskCommand{}, nori.ErrNotFound
	}
	if taskRun.CurrentQuestion.ID != questionID || taskRun.CurrentQuestion.Resolved {
		return nori.TaskCommand{}, nori.ErrBusy
	}
	now := h.runner.now()
	taskRun.CurrentQuestion.Resolved = true
	taskRun.CurrentQuestion.Answer = answer
	cmd := nori.TaskCommand{
		ID:         h.runner.newID("cmd"),
		Kind:       nori.CmdAnswer,
		TaskID:     taskID,
		QuestionID: questionID,
		Text:       answer,
		ActorID:    scope.ActorID,
		CreatedAt:  now,
	}
	taskRun.PendingCommands = append(taskRun.PendingCommands, cmd)
	if taskRun.Status == nori.TaskNeedsInput {
		taskRun.Status = nori.TaskRunning
	}
	taskRun.Revision = rec.Revision + 1
	taskRun.UpdatedAt = now
	payload, err := json.Marshal(taskRun)
	if err != nil {
		return nori.TaskCommand{}, err
	}
	if _, err := tx.PutRecord(ctx, store.Record{
		NamespaceID:   scope.NamespaceID,
		AgentID:       scope.AgentID,
		Kind:          store.KindTask,
		Key:           taskID,
		Visibility:    nori.VisibilityAgentShared,
		SourceActorID: rec.SourceActorID,
		Payload:       payload,
		CreatedAt:     rec.CreatedAt,
		UpdatedAt:     now,
	}, store.PutRecordOpts{ExpectedRevision: rec.Revision}); err != nil {
		return nori.TaskCommand{}, err
	}
	if err := tx.ScheduleWake(ctx, nori.TaskLane(taskID), now, now, "task_answered"); err != nil {
		return nori.TaskCommand{}, err
	}
	return cmd, nil
}

func (h *defaultTaskCommandHandler) Stop(
	ctx context.Context,
	tx store.Tx,
	scope nori.Scope,
	taskID string,
) (nori.TaskCommand, error) {
	if !nori.ValidID(taskID) {
		return nori.TaskCommand{}, fmt.Errorf("%w: task_id %q", nori.ErrInvalidID, taskID)
	}
	rec, err := tx.GetRecord(ctx, store.KindTask, taskID)
	if err != nil {
		return nori.TaskCommand{}, err
	}
	var taskRun nori.TaskRun
	if err := json.Unmarshal(rec.Payload, &taskRun); err != nil {
		return nori.TaskCommand{}, fmt.Errorf("conversation: decode task %q: %w", taskID, err)
	}
	if err := authorizeTaskCommand(scope, taskRun); err != nil {
		return nori.TaskCommand{}, err
	}
	if taskRun.Status.IsTerminal() {
		return nori.TaskCommand{}, nori.ErrBusy
	}
	now := h.runner.now()
	cmd := nori.TaskCommand{
		ID:        h.runner.newID("cmd"),
		Kind:      nori.CmdStop,
		TaskID:    taskID,
		ActorID:   scope.ActorID,
		CreatedAt: now,
	}
	taskRun.PendingCommands = append(taskRun.PendingCommands, cmd)
	taskRun.Revision = rec.Revision + 1
	taskRun.UpdatedAt = now
	payload, err := json.Marshal(taskRun)
	if err != nil {
		return nori.TaskCommand{}, err
	}
	if _, err := tx.PutRecord(ctx, store.Record{
		NamespaceID:   scope.NamespaceID,
		AgentID:       scope.AgentID,
		Kind:          store.KindTask,
		Key:           taskID,
		Visibility:    nori.VisibilityAgentShared,
		SourceActorID: rec.SourceActorID,
		Payload:       payload,
		CreatedAt:     rec.CreatedAt,
		UpdatedAt:     now,
	}, store.PutRecordOpts{ExpectedRevision: rec.Revision}); err != nil {
		return nori.TaskCommand{}, err
	}
	if err := tx.ScheduleWake(ctx, nori.TaskLane(taskID), now, now, "task_stopped"); err != nil {
		return nori.TaskCommand{}, err
	}
	return cmd, nil
}

func (h *defaultTaskCommandHandler) Hold(
	ctx context.Context,
	tx store.Tx,
	scope nori.Scope,
	taskID, question string,
) (nori.TaskHold, error) {
	if !nori.ValidID(taskID) {
		return nori.TaskHold{}, fmt.Errorf("%w: task_id %q", nori.ErrInvalidID, taskID)
	}
	rec, err := tx.GetRecord(ctx, store.KindTask, taskID)
	if err != nil {
		return nori.TaskHold{}, err
	}
	var taskRun nori.TaskRun
	if err := json.Unmarshal(rec.Payload, &taskRun); err != nil {
		return nori.TaskHold{}, fmt.Errorf("conversation: decode task %q: %w", taskID, err)
	}
	if err := authorizeTaskCommand(scope, taskRun); err != nil {
		return nori.TaskHold{}, err
	}
	if taskRun.Status.IsTerminal() {
		return nori.TaskHold{}, nori.ErrBusy
	}
	now := h.runner.now()
	hold := nori.TaskHold{
		ID:             h.runner.newID("hold"),
		TaskID:         taskID,
		ConversationID: scope.ConversationID,
		ActorID:        scope.ActorID,
		Question:       strings.TrimSpace(question),
		CreatedAt:      now,
	}
	taskRun.Holds = append(taskRun.Holds, hold)
	taskRun.Revision = rec.Revision + 1
	taskRun.UpdatedAt = now
	payload, err := json.Marshal(taskRun)
	if err != nil {
		return nori.TaskHold{}, err
	}
	if _, err := tx.PutRecord(ctx, store.Record{
		NamespaceID:   scope.NamespaceID,
		AgentID:       scope.AgentID,
		Kind:          store.KindTask,
		Key:           taskID,
		Visibility:    nori.VisibilityAgentShared,
		SourceActorID: rec.SourceActorID,
		Payload:       payload,
		CreatedAt:     rec.CreatedAt,
		UpdatedAt:     now,
	}, store.PutRecordOpts{ExpectedRevision: rec.Revision}); err != nil {
		return nori.TaskHold{}, err
	}
	return hold, nil
}
