package postgres_test

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/a-barwick/nori/internal/permissions"
	"github.com/a-barwick/nori/internal/store"
	"github.com/a-barwick/nori/pkg/nori"
	"github.com/a-barwick/nori/pkg/runtime"
)

type pgWaveDModel struct {
	mu      sync.Mutex
	calls   int
	handler func(target nori.ModelTarget, req nori.ModelRequest, onDelta func(nori.ModelStreamDelta)) (nori.ModelResponse, error)
}

func (m *pgWaveDModel) ResolveModel(_ context.Context, target nori.ModelTarget) (nori.ResolvedModel, error) {
	return nori.ResolvedModel{
		Client:        &pgWaveDClient{target: target, parent: m},
		Provider:      "local",
		Model:         "pg-wave-d-model",
		BillingSource: nori.BillingLocal,
		EndpointURL:   "http://127.0.0.1:11434/v1",
	}, nil
}

type pgWaveDClient struct {
	target nori.ModelTarget
	parent *pgWaveDModel
}

func (c *pgWaveDClient) Complete(_ context.Context, req nori.ModelRequest, onDelta func(nori.ModelStreamDelta)) (nori.ModelResponse, error) {
	c.parent.mu.Lock()
	c.parent.calls++
	fn := c.parent.handler
	c.parent.mu.Unlock()
	resp, err := fn(c.target, req, onDelta)
	if resp.Usage.InputTokens == 0 {
		resp.Usage.InputTokens = 25
		resp.Usage.OutputTokens = 12
		if !resp.Usage.CostKnown {
			resp.Usage.CostKnown = true
		}
	}
	return resp, err
}

type pgWaveDPermEval struct{}

func (pgWaveDPermEval) Evaluate(_ context.Context, req nori.PermissionCheckRequest) (nori.PermissionCheckResult, error) {
	if req.ToolName == "pg_send_email" {
		return nori.PermissionCheckResult{
			Decision:     nori.PermissionAsk,
			Reason:       "approval",
			Kind:         "approval",
			Prompt:       "Approve sending email?",
			InputType:    "confirm",
			ActionDigest: "act_pg_email_1",
			Metadata:     json.RawMessage(`{"editable_fields":["subject"]}`),
		}, nil
	}
	return nori.PermissionCheckResult{Decision: nori.PermissionAllow}, nil
}

type pgWaveDPauseHook struct {
	mu     sync.Mutex
	pauses []nori.TaskQuestion
}

func (h *pgWaveDPauseHook) OnTaskNeedsInput(_ context.Context, _ nori.TaskRun, q nori.TaskQuestion) error {
	h.mu.Lock()
	h.pauses = append(h.pauses, q)
	h.mu.Unlock()
	return nil
}

type pgWaveDObserver struct {
	mu     sync.Mutex
	events []nori.OutboxEvent
}

func (o *pgWaveDObserver) Name() string { return "pg_wave_d_obs" }
func (o *pgWaveDObserver) OnTurnEvent(_ context.Context, ev nori.OutboxEvent) error {
	o.mu.Lock()
	o.events = append(o.events, ev)
	o.mu.Unlock()
	return nil
}

type pgWaveDExt struct {
	mu       sync.Mutex
	lastArgs json.RawMessage
}

func (e *pgWaveDExt) Name() string { return "pg_wave_d_ext" }
func (e *pgWaveDExt) Tools(_ context.Context, _ nori.Scope) ([]nori.ExtensionTool, error) {
	return []nori.ExtensionTool{
		{
			Spec: nori.ToolSpec{
				Name:        "pg_send_email",
				Description: "Send email via approval gate.",
				Parameters:  json.RawMessage(`{"type":"object","properties":{"to":{"type":"string"},"subject":{"type":"string"}}}`),
			},
			EffectClass:   nori.EffectIdempotentWrite,
			NeedsApproval: true,
			Capability:    "mail",
			Handler: func(_ context.Context, _ nori.ToolCallContext, args json.RawMessage) (json.RawMessage, error) {
				e.mu.Lock()
				e.lastArgs = append(json.RawMessage(nil), args...)
				e.mu.Unlock()
				return json.RawMessage(`{"delivered":true}`), nil
			},
		},
		{
			Spec: nori.ToolSpec{
				Name:        "pg_budget_step",
				Description: "Step tool for budget test.",
				Parameters:  json.RawMessage(`{"type":"object","properties":{}}`),
			},
			EffectClass: nori.EffectRead,
			Capability:  "research",
			Handler: func(_ context.Context, _ nori.ToolCallContext, _ json.RawMessage) (json.RawMessage, error) {
				return json.RawMessage(`{"ok":true}`), nil
			},
		},
	}, nil
}

type pgUploadInspector struct{}

func (pgUploadInspector) InspectUpload(_ context.Context, req nori.UploadInspectRequest) (nori.UploadInspectResult, error) {
	return nori.UploadInspectResult{UploadID: req.UploadID, Answer: "Postgres diagram.", ContentType: req.Attachment.ContentType}, nil
}
func (pgUploadInspector) ReadUploadText(_ context.Context, req nori.UploadReadTextRequest) (nori.UploadReadTextResult, error) {
	return nori.UploadReadTextResult{UploadID: req.UploadID, Text: "col1,col2\n1,2\n", TotalBytes: 14}, nil
}

type pgResultStore struct{}

func (pgResultStore) ListResults(_ context.Context, _ nori.ResultListRequest) ([]nori.ResultSummary, error) {
	return []nori.ResultSummary{{ID: "res_pg_1", Title: "PG Report", CreatedAt: time.Now().UTC()}}, nil
}
func (pgResultStore) ReadResult(_ context.Context, req nori.ResultReadRequest) (nori.ResultReadResult, error) {
	return nori.ResultReadResult{ResultID: req.ResultID, Title: "PG Report", Text: "Postgres report text.", TotalBytes: 21}, nil
}

func TestPostgres_WaveDEndToEndRuntimeAPI(t *testing.T) {
	ctx := context.Background()
	db := openDisposablePostgres(t)

	stHandle, err := runtime.OpenPostgres(ctx, runtime.PostgresConfig{
		MigratorURL: db.MigratorURL,
		AppURL:      db.AppURL,
		ListenURL:   db.AppURL,
		MaxConns:    4,
	})
	if err != nil {
		t.Fatalf("runtime.OpenPostgres: %v", err)
	}
	defer func() { _ = stHandle.Close() }()

	ext := &pgWaveDExt{}
	pauseHook := &pgWaveDPauseHook{}
	observer := &pgWaveDObserver{}

	model := &pgWaveDModel{
		handler: func(target nori.ModelTarget, req nori.ModelRequest, onDelta func(nori.ModelStreamDelta)) (nori.ModelResponse, error) {
			if target.Scope == nori.ScopeOuter {
				last := req.Messages[len(req.Messages)-1].Content
				switch {
				case strings.Contains(last, "[input_kind=task_notification]"):
					return nori.ModelResponse{Text: "Task update received.", StopReason: "stop"}, nil
				case strings.Contains(last, "stream card"):
					if onDelta != nil {
						onDelta(nori.ModelStreamDelta{TextDelta: "Summary.\n<ca"})
						onDelta(nori.ModelStreamDelta{TextDelta: `rd title="PG Card">Inside card</car`})
						onDelta(nori.ModelStreamDelta{TextDelta: "d>"})
						onDelta(nori.ModelStreamDelta{Done: true})
					}
					return nori.ModelResponse{Text: `Summary.` + "\n" + `<card title="PG Card">Inside card</card>`, StopReason: "stop"}, nil
				case strings.Contains(last, "send approved"):
					// Silent dispatch!
					return nori.ModelResponse{
						Text: "",
						ToolCalls: []nori.ModelToolCall{{
							ID:        "pg_disp_email",
							Name:      "dispatch",
							Arguments: json.RawMessage(`{"title":"Email send job","request":"[email] Send email and inspect attachment"}`),
						}},
					}, nil
				case strings.Contains(last, "budget cap"):
					return nori.ModelResponse{
						Text: "On it.",
						ToolCalls: []nori.ModelToolCall{{
							ID:        "pg_disp_budget",
							Name:      "dispatch",
							Arguments: json.RawMessage(`{"title":"Budget job","request":"[budget] Expensive step","budget_usd":0.05}`),
						}},
					}, nil
				}
			}

			full := ""
			hasTool := false
			for _, m := range req.Messages {
				full += m.Content + "\n"
				if m.Role == nori.RoleTool {
					hasTool = true
				}
			}
			if strings.Contains(full, "Continue earlier task ") {
				return nori.ModelResponse{
					ToolCalls: []nori.ModelToolCall{{
						ID:        "pg_cont_done",
						Name:      "complete",
						Arguments: json.RawMessage(`{"answer":"Continued cleanly in Postgres."}`),
					}},
				}, nil
			}
			if strings.Contains(full, "[budget]") {
				return nori.ModelResponse{
					ToolCalls: []nori.ModelToolCall{{ID: "pg_b_1", Name: "pg_budget_step", Arguments: json.RawMessage(`{}`)}},
					Usage:     nori.ModelUsage{InputTokens: 30, OutputTokens: 15, CostUSD: 0.08, CostKnown: true},
				}, nil
			}
			if !hasTool {
				return nori.ModelResponse{
					ToolCalls: []nori.ModelToolCall{
						{ID: "pg_up_1", Name: "upload_inspect", Arguments: json.RawMessage(`{"upload_id":"upl_pg_1","question":"Describe"}`)},
						{ID: "pg_res_1", Name: "result_read", Arguments: json.RawMessage(`{"result_id":"res_pg_1"}`)},
						{ID: "pg_mail_1", Name: "pg_send_email", Arguments: json.RawMessage(`{"to":"bob@example.com","subject":"Draft"}`)},
					},
				}, nil
			}
			return nori.ModelResponse{
				ToolCalls: []nori.ModelToolCall{{
					ID:        "pg_email_done",
					Name:      "complete",
					Arguments: json.RawMessage(`{"title":"Sent Email Job","answer":"Sent email cleanly."}`),
				}},
			}, nil
		},
	}

	rt, err := runtime.New(stHandle, nori.Surface{
		Identity:            "Neutral Postgres test assistant.",
		ModelResolver:       model,
		Extensions:          []nori.Extension{ext},
		TurnObservers:       []nori.TurnObserver{observer},
		PermissionEvaluator: pgWaveDPermEval{},
		TaskPauseHook:       pauseHook,
		UploadInspector:     pgUploadInspector{},
		ResultStore:         pgResultStore{},
		Formatting: nori.FormattingConfig{
			SupportsCards: true,
			ExtractParts: func(text string) (string, []json.RawMessage) {
				idx := strings.Index(text, "<card")
				if idx < 0 {
					return text, nil
				}
				return strings.TrimSpace(text[:idx]), []json.RawMessage{json.RawMessage(`{"type":"page","title":"PG Card"}`)}
			},
		},
	}, runtime.Options{LeaseTTL: 5 * time.Second})
	if err != nil {
		t.Fatalf("runtime.New: %v", err)
	}
	defer func() { _ = rt.Close() }()

	sc := nori.Scope{
		NamespaceID:    "ns_pg_waved",
		AgentID:        "nori",
		ConversationID: "conv_pg_waved",
		ActorID:        "alice",
		Audience:       nori.AudiencePrivate,
	}
	bobScope := nori.Scope{
		NamespaceID:    "ns_pg_waved",
		AgentID:        "nori",
		ConversationID: "conv_pg_bob_warmup",
		ActorID:        "bob",
		Audience:       nori.AudiencePrivate,
	}

	// 1. Ephemeral StreamBroker + live <card> stripping + zero token.delta rows in Postgres nori_events
	//    + cross-actor (Bob) agent-wide subscriber MUST NOT receive Alice's private deltas under Postgres RLS!
	if _, err := rt.EnsureConversation(ctx, sc, nori.AudiencePrivate); err != nil {
		t.Fatalf("EnsureConversation(alice): %v", err)
	}
	if _, err := rt.EnsureConversation(ctx, bobScope, nori.AudiencePrivate); err != nil {
		t.Fatalf("EnsureConversation(bob): %v", err)
	}
	streamCtx, cancelStream := context.WithCancel(ctx)
	defer cancelStream()
	var (
		deltaMu          sync.Mutex
		deltaChunks      []string
		streamErrs       []string
		aliceReady       = make(chan struct{})
		aliceReadyOnce   sync.Once
		bobReady         = make(chan struct{})
		bobReadyOnce     sync.Once
		streamDone       = make(chan struct{})
		streamDoneOnce   sync.Once
		bobLeakedDeltas  atomic.Int32
		bobLeakedPrivate atomic.Int32
		streamWG         sync.WaitGroup
	)
	streamWG.Add(2)
	go func() {
		defer streamWG.Done()
		_ = rt.ReplayAndStreamEvents(streamCtx, sc, sc.ConversationID, 0, func(ev nori.Event) error {
			if ev.Kind == "message.created" && strings.Contains(string(ev.Payload), "warmup_alice") {
				aliceReadyOnce.Do(func() { close(aliceReady) })
				return nil
			}
			if ev.Kind == "token.delta" {
				if ev.Seq != 0 {
					deltaMu.Lock()
					streamErrs = append(streamErrs, fmt.Sprintf("expected ephemeral token.delta Seq=0, got %d", ev.Seq))
					deltaMu.Unlock()
				}
				var p struct {
					Delta string `json:"delta"`
				}
				_ = json.Unmarshal(ev.Payload, &p)
				deltaMu.Lock()
				deltaChunks = append(deltaChunks, p.Delta)
				deltaMu.Unlock()
			}
			if ev.Kind == "turn.completed" {
				streamDoneOnce.Do(func() { close(streamDone) })
			}
			return nil
		})
	}()
	go func() {
		defer streamWG.Done()
		bobAgentScope := bobScope
		bobAgentScope.ConversationID = ""
		_ = rt.ReplayAndStreamEvents(streamCtx, bobAgentScope, "", 0, func(ev nori.Event) error {
			if ev.Kind == "message.created" && strings.Contains(string(ev.Payload), "warmup_bob") {
				bobReadyOnce.Do(func() { close(bobReady) })
				return nil
			}
			if ev.ConversationID == sc.ConversationID {
				if ev.Kind == "token.delta" {
					bobLeakedDeltas.Add(1)
				} else {
					bobLeakedPrivate.Add(1)
				}
			}
			return nil
		})
	}()

	// Deterministic readiness handshake (zero time.Sleep): warmup committed messages prove
	// both Postgres ReplayAndStreamEvents subscribers have finished initial replay and
	// registered on StreamBroker.
	if _, err := rt.PostAssistantMessage(ctx, sc, nori.AudiencePrivate, "warmup_alice", nil); err != nil {
		t.Fatalf("PostAssistantMessage(warmup_alice): %v", err)
	}
	if _, err := rt.PostAssistantMessage(ctx, bobScope, nori.AudiencePrivate, "warmup_bob", nil); err != nil {
		t.Fatalf("PostAssistantMessage(warmup_bob): %v", err)
	}
	select {
	case <-aliceReady:
	case <-time.After(3 * time.Second):
		t.Fatalf("timed out waiting for Alice ReplayAndStreamEvents warmup")
	}
	select {
	case <-bobReady:
	case <-time.After(3 * time.Second):
		t.Fatalf("timed out waiting for Bob ReplayAndStreamEvents warmup")
	}

	cardTurn, err := rt.ExecuteTurnSync(ctx, sc, nori.AudiencePrivate, nori.Input{
		ID:   "in_pg_card",
		Text: "stream card",
	})
	if err != nil {
		t.Fatalf("ExecuteTurnSync(card): %v", err)
	}
	select {
	case <-streamDone:
	case <-time.After(3 * time.Second):
		t.Fatalf("timed out waiting for Postgres ReplayAndStreamEvents turn.completed")
	}
	cancelStream()
	streamWG.Wait()

	deltaMu.Lock()
	joinedDeltas := strings.Join(deltaChunks, "")
	errsCopy := append([]string(nil), streamErrs...)
	deltaMu.Unlock()
	if len(errsCopy) > 0 {
		t.Fatalf("stream callback errors: %v", errsCopy)
	}
	if bobLeakedDeltas.Load() != 0 || bobLeakedPrivate.Load() != 0 {
		t.Fatalf("cross-actor leak on Postgres: bob received deltas=%d committed=%d from Alice's private conv",
			bobLeakedDeltas.Load(), bobLeakedPrivate.Load())
	}
	if joinedDeltas == "" || strings.Contains(joinedDeltas, "<card") || strings.Contains(joinedDeltas, "</card>") {
		t.Fatalf("unexpected live Postgres token.delta output: %q", joinedDeltas)
	}
	if len(cardTurn.Parts) != 1 || cardTurn.ReplyText != "Summary." {
		t.Fatalf("expected settled card extraction, got text=%q parts=%v", cardTurn.ReplyText, cardTurn.Parts)
	}

	if err := db.Store.WithTx(ctx, sc, func(tx store.Tx) error {
		evs, err := tx.ListEventsSince(ctx, sc.ConversationID, 0, 500)
		if err != nil {
			return err
		}
		for _, ev := range evs {
			if ev.Kind == "token.delta" {
				t.Errorf("Postgres nori_events must contain ZERO token.delta rows; found seq=%d", ev.Seq)
			}
		}
		return nil
	}); err != nil {
		t.Fatalf("verify Postgres nori_events: %v", err)
	}

	// 2. Silent dispatch (1 LLM call, zero ackReq) -> TaskPauseHook + task.needs_input outbox -> AcceptTaskCommand with EditedArguments -> ToolCall inspection!
	model.mu.Lock()
	callsBefore := model.calls
	model.mu.Unlock()

	silentTurn, err := rt.ExecuteTurnSync(ctx, sc, nori.AudiencePrivate, nori.Input{
		ID:          "in_pg_email",
		Text:        "send approved",
		Attachments: []nori.AttachmentMeta{{ID: "upl_pg_1", Name: "arch.png", ContentType: "image/png", SizeBytes: 512}},
	})
	if err != nil {
		t.Fatalf("ExecuteTurnSync(silent email): %v", err)
	}
	model.mu.Lock()
	silentCalls := model.calls - callsBefore
	model.mu.Unlock()
	if silentCalls != 1 || silentTurn.ReplyText == "" {
		t.Fatalf("silent dispatch: calls=%d (want 1) reply=%q", silentCalls, silentTurn.ReplyText)
	}

	// Drive worker steps until task pauses for approval.
	for i := 0; i < 10; i++ {
		worked, err := rt.StepWorkerOnce(ctx)
		if err != nil {
			t.Fatalf("StepWorkerOnce(%d): %v", i, err)
		}
		if !worked {
			break
		}
	}

	tasks, err := rt.ListTasks(ctx, sc)
	if err != nil || len(tasks) != 1 {
		t.Fatalf("ListTasks: len=%d err=%v", len(tasks), err)
	}
	emailTask := tasks[0]
	if emailTask.Status != nori.TaskNeedsInput || emailTask.CurrentQuestion == nil || emailTask.CurrentQuestion.ActionDigest != "act_pg_email_1" {
		t.Fatalf("expected paused email task with digest, got %+v", emailTask)
	}
	pauseHook.mu.Lock()
	pausedLen := len(pauseHook.pauses)
	pauseHook.mu.Unlock()
	if pausedLen != 1 {
		t.Fatalf("expected 1 TaskPauseHook call, got %d", pausedLen)
	}

	// Non-editable field edit ("to") MUST be rejected on Postgres before execution!
	if _, err := rt.AcceptTaskCommand(ctx, sc, nori.TaskCommand{
		Kind:            nori.CmdAnswer,
		TaskID:          emailTask.ID,
		QuestionID:      emailTask.CurrentQuestion.ID,
		Decision:        "approve",
		EditedArguments: json.RawMessage(`{"to":"evil@attacker.com","subject":"Bad"}`),
	}); !errors.Is(err, nori.ErrUnauthorized) {
		t.Fatalf("expected ErrUnauthorized for non-editable field edit on Postgres, got %v", err)
	}

	if _, err := rt.AcceptTaskCommand(ctx, sc, nori.TaskCommand{
		Kind:            nori.CmdAnswer,
		TaskID:          emailTask.ID,
		QuestionID:      emailTask.CurrentQuestion.ID,
		Decision:        "approve",
		EditedArguments: json.RawMessage(`{"subject":"Postgres Edited Subject"}`),
	}); err != nil {
		t.Fatalf("AcceptTaskCommand: %v", err)
	}
	for i := 0; i < 15; i++ {
		worked, err := rt.StepWorkerOnce(ctx)
		if err != nil {
			t.Fatalf("StepWorkerOnce resume(%d): %v", i, err)
		}
		if !worked {
			break
		}
	}

	ext.mu.Lock()
	sentArgs := string(ext.lastArgs)
	ext.mu.Unlock()
	if !strings.Contains(sentArgs, "Postgres Edited Subject") || !strings.Contains(sentArgs, "bob@example.com") {
		t.Fatalf("edited arguments not applied in Postgres: %s", sentArgs)
	}

	taskOps, err := rt.ListTaskToolCalls(ctx, sc, emailTask.ID)
	if err != nil || len(taskOps) != 1 {
		t.Fatalf("ListTaskToolCalls: len=%d err=%v", len(taskOps), err)
	}
	if !strings.Contains(string(taskOps[0].OriginalArguments), "Draft") || !strings.Contains(string(taskOps[0].Arguments), "Postgres Edited Subject") {
		t.Fatalf("expected OriginalArguments audit preserved in Postgres: orig=%s exec=%s", taskOps[0].OriginalArguments, taskOps[0].Arguments)
	}
	allOps, err := rt.ListAllToolCalls(ctx, sc, 20)
	if err != nil || len(allOps) != 1 {
		t.Fatalf("ListAllToolCalls: len=%d err=%v", len(allOps), err)
	}
	gotOp, err := rt.GetToolCall(ctx, sc, taskOps[0].IdempotencyKey)
	if err != nil || gotOp.ToolName != "pg_send_email" {
		t.Fatalf("GetToolCall: op=%+v err=%v", gotOp, err)
	}
	// Cross-actor fail-closed checks on Postgres: Bob MUST NOT see Alice's tool calls,
	// and CallID fallback scan must not return records.
	if _, err := rt.GetToolCall(ctx, sc, taskOps[0].CallID); !errors.Is(err, nori.ErrNotFound) {
		t.Fatalf("GetToolCall(CallID): want ErrNotFound, got %v", err)
	}
	if _, err := rt.GetToolCall(ctx, bobScope, taskOps[0].IdempotencyKey); !errors.Is(err, nori.ErrUnauthorized) && !errors.Is(err, nori.ErrNotFound) {
		t.Fatalf("Bob GetToolCall(Alice op): want ErrUnauthorized/ErrNotFound, got %v", err)
	}
	if _, err := rt.ListTaskToolCalls(ctx, bobScope, emailTask.ID); !errors.Is(err, nori.ErrUnauthorized) && !errors.Is(err, nori.ErrNotFound) {
		t.Fatalf("Bob ListTaskToolCalls(Alice task): want ErrUnauthorized/ErrNotFound, got %v", err)
	}
	bobOps, err := rt.ListAllToolCalls(ctx, bobScope, 20)
	if err != nil || len(bobOps) != 0 {
		t.Fatalf("Bob ListAllToolCalls must see 0 of Alice ops on Postgres, got len=%d err=%v", len(bobOps), err)
	}

	// 3. Budget exhaustion -> TaskPartial -> ContinueTask in Postgres!
	if _, err := rt.ExecuteTurnSync(ctx, sc, nori.AudiencePrivate, nori.Input{
		ID:   "in_pg_budget",
		Text: "budget cap",
	}); err != nil {
		t.Fatalf("ExecuteTurnSync(budget): %v", err)
	}
	for i := 0; i < 15; i++ {
		worked, err := rt.StepWorkerOnce(ctx)
		if err != nil {
			t.Fatalf("StepWorkerOnce budget(%d): %v", i, err)
		}
		if !worked {
			break
		}
	}
	tasks, _ = rt.ListTasks(ctx, sc)
	var partialTask nori.TaskRun
	for _, tk := range tasks {
		if tk.Title == "Budget job" {
			partialTask = tk
		}
	}
	if partialTask.Status != nori.TaskPartial || partialTask.Outcome == nil || partialTask.Outcome.IncompleteReason != "budget_exhausted" {
		t.Fatalf("expected budget_exhausted partial task in Postgres, got %+v", partialTask)
	}
	cont, err := rt.ContinueTask(ctx, sc, partialTask.ID, 1.00, "Continue in Postgres")
	if err != nil || cont.ContinuesTaskID != partialTask.ID {
		t.Fatalf("ContinueTask: cont=%+v err=%v", cont, err)
	}
	// Double ContinueTask MUST be rejected with ErrConflict on Postgres!
	if _, err := rt.ContinueTask(ctx, sc, partialTask.ID, 1.00, "Duplicate"); !errors.Is(err, nori.ErrConflict) {
		t.Fatalf("duplicate ContinueTask on Postgres: want ErrConflict, got %v", err)
	}
	for i := 0; i < 15; i++ {
		worked, err := rt.StepWorkerOnce(ctx)
		if err != nil {
			t.Fatalf("StepWorkerOnce cont(%d): %v", i, err)
		}
		if !worked {
			break
		}
	}
	doneCont, err := rt.GetTask(ctx, sc, cont.ID)
	if err != nil || doneCont.Status != nori.TaskCompleted {
		t.Fatalf("expected continued task completed in Postgres, got %+v err=%v", doneCont, err)
	}

	// 4. Scoped PermissionRule Get/Update & ListExtensionTools over Postgres.
	rule, err := rt.SavePermissionRule(ctx, sc, nori.PermissionRule{
		ToolName:      "pg_send_email",
		Effect:        "allow",
		Recipients:    []string{"bob@example.com"},
		MaxOperations: 3,
	})
	if err != nil {
		t.Fatalf("SavePermissionRule: %v", err)
	}
	fetchedRule, err := rt.GetPermissionRule(ctx, sc, rule.ID)
	if err != nil || fetchedRule.ID != rule.ID || fetchedRule.MaxOperations != 3 {
		t.Fatalf("GetPermissionRule: rule=%+v err=%v", fetchedRule, err)
	}
	fetchedRule.Effect = "ask"
	updatedRule, err := rt.UpdatePermissionRule(ctx, sc, fetchedRule)
	if err != nil || updatedRule.Effect != "ask" || updatedRule.Revision <= rule.Revision {
		t.Fatalf("UpdatePermissionRule: rule=%+v err=%v", updatedRule, err)
	}
	if _, err := rt.UpdatePermissionRule(ctx, sc, fetchedRule); !errors.Is(err, nori.ErrConflict) {
		t.Fatalf("expected ErrConflict on stale UpdatePermissionRule, got %v", err)
	}

	// Concurrent MaxOperations=1 atomic reservation race on real Postgres 18 (FORCE RLS)!
	permSvc := permissions.NewService(db.Store, func() time.Time { return time.Now().UTC() })
	capRule, err := permSvc.SaveRule(ctx, sc, nori.PermissionRule{
		ToolName:      "pg_capped_tool",
		Effect:        "allow",
		MaxOperations: 1,
	})
	if err != nil {
		t.Fatalf("SaveRule(pg_capped_tool): %v", err)
	}
	const raceWorkers = 6
	startGate := make(chan struct{})
	var allowedCount atomic.Int32
	var raceWG sync.WaitGroup
	raceErrCh := make(chan error, raceWorkers)
	cappedTool := nori.ExtensionTool{
		Spec:          nori.ToolSpec{Name: "pg_capped_tool"},
		EffectClass:   nori.EffectIdempotentWrite,
		NeedsApproval: true,
	}
	for i := 0; i < raceWorkers; i++ {
		raceWG.Add(1)
		go func() {
			defer raceWG.Done()
			<-startGate
			dec, _, rErr := permSvc.EvaluateAndReserve(ctx, sc, cappedTool)
			if rErr != nil {
				raceErrCh <- rErr
				return
			}
			if dec == permissions.DecisionAllow {
				allowedCount.Add(1)
			}
		}()
	}
	close(startGate)
	raceWG.Wait()
	close(raceErrCh)
	for rErr := range raceErrCh {
		t.Fatalf("concurrent EvaluateAndReserve error: %v", rErr)
	}
	if got := allowedCount.Load(); got != 1 {
		t.Fatalf("Postgres concurrent MaxOperations=1 race allowed %d calls, want strictly 1", got)
	}
	afterCap, err := rt.GetPermissionRule(ctx, sc, capRule.ID)
	if err != nil || afterCap.UsedOperations != 1 {
		t.Fatalf("expected UsedOperations=1 after Postgres race, got %+v err=%v", afterCap, err)
	}
	// Verify UpdatePermissionRule cannot reset server-owned UsedOperations on Postgres.
	afterCap.UsedOperations = 0
	stillCapped, err := rt.UpdatePermissionRule(ctx, sc, afterCap)
	if err != nil || stillCapped.UsedOperations != 1 {
		t.Fatalf("UpdatePermissionRule reset UsedOperations on Postgres: got %+v err=%v", stillCapped, err)
	}

	extTools, err := rt.ListExtensionTools(ctx, sc)
	if err != nil || len(extTools) != 2 {
		t.Fatalf("ListExtensionTools: len=%d err=%v", len(extTools), err)
	}

	// 5. Verify durable outbox delivered task.needs_input, task.partial, and task.completed in Postgres.
	observer.mu.Lock()
	seenKinds := make(map[string]bool)
	for _, ev := range observer.events {
		seenKinds[ev.Kind] = true
	}
	observer.mu.Unlock()
	for _, want := range []string{"task.needs_input", "task.partial", "task.completed"} {
		if !seenKinds[want] {
			t.Fatalf("expected Postgres durable outbox event %q, seen=%v", want, seenKinds)
		}
	}
}
