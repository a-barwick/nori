package postgres_test

import (
	"context"
	"encoding/json"
	"errors"
	"reflect"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/a-barwick/nori/internal/conversation"
	"github.com/a-barwick/nori/internal/extensions"
	"github.com/a-barwick/nori/internal/llmguard"
	"github.com/a-barwick/nori/internal/memory"
	"github.com/a-barwick/nori/internal/permissions"
	"github.com/a-barwick/nori/internal/skills"
	"github.com/a-barwick/nori/internal/store"
	"github.com/a-barwick/nori/internal/task"
	"github.com/a-barwick/nori/internal/usage"
	"github.com/a-barwick/nori/internal/worker"
	"github.com/a-barwick/nori/pkg/nori"
	"github.com/a-barwick/nori/pkg/runtime"
)

type pgWaveBModel struct {
	mu      sync.Mutex
	handler func(target nori.ModelTarget, req nori.ModelRequest) (nori.ModelResponse, error)
}

func (m *pgWaveBModel) ResolveModel(_ context.Context, target nori.ModelTarget) (nori.ResolvedModel, error) {
	return nori.ResolvedModel{
		Client: &pgWaveBClient{
			target: target,
			parent: m,
		},
		Provider:      "local",
		Model:         "pg-wave-b-model",
		BillingSource: nori.BillingLocal,
		EndpointURL:   "http://127.0.0.1:11434/v1",
	}, nil
}

type pgWaveBClient struct {
	target nori.ModelTarget
	parent *pgWaveBModel
}

func (c *pgWaveBClient) Complete(_ context.Context, req nori.ModelRequest, _ func(nori.ModelStreamDelta)) (nori.ModelResponse, error) {
	c.parent.mu.Lock()
	fn := c.parent.handler
	c.parent.mu.Unlock()
	resp, err := fn(c.target, req)
	if resp.Usage.InputTokens == 0 {
		resp.Usage = nori.ModelUsage{InputTokens: 10, OutputTokens: 5, CostKnown: true}
	}
	return resp, err
}

type pgWaveBExt struct {
	mu    sync.Mutex
	calls map[string]int
}

func (e *pgWaveBExt) Name() string { return "pg_wave_b_ext" }

func (e *pgWaveBExt) Tools(_ context.Context, _ nori.Scope) ([]nori.ExtensionTool, error) {
	schema := json.RawMessage(`{"type":"object","properties":{"x":{"type":"string"}}}`)
	return []nori.ExtensionTool{
		{
			Spec:        nori.ToolSpec{Name: "pg_bg_parts_tool", Description: "Background tool emitting durable parts.", Parameters: schema},
			EffectClass: nori.EffectIdempotentWrite,
			DirectTurn:  false,
			Handler: func(_ context.Context, call nori.ToolCallContext, _ json.RawMessage) (json.RawMessage, error) {
				e.mu.Lock()
				e.calls["pg_bg_parts_tool"]++
				e.mu.Unlock()
				call.EmitPart(json.RawMessage(`{"type":"pg_part","origin":"tool","step":1}`))
				return json.RawMessage(`{"ok":true}`), nil
			},
		},
		{
			Spec:        nori.ToolSpec{Name: "pg_direct_tool", Description: "Direct idempotent tool.", Parameters: schema},
			EffectClass: nori.EffectIdempotentWrite,
			DirectTurn:  true,
			Handler: func(_ context.Context, call nori.ToolCallContext, _ json.RawMessage) (json.RawMessage, error) {
				e.mu.Lock()
				e.calls["pg_direct_tool"]++
				e.mu.Unlock()
				call.EmitPart(json.RawMessage(`{"type":"pg_direct_part","ok":true}`))
				return json.RawMessage(`{"done":true}`), nil
			},
		},
	}, nil
}

func (e *pgWaveBExt) Count(name string) int {
	e.mu.Lock()
	defer e.mu.Unlock()
	return e.calls[name]
}

func TestPostgres_TaskPartsCrashRecoveryAndDirectTurn(t *testing.T) {
	ctx := context.Background()
	db := openDisposablePostgres(t)

	ext := &pgWaveBExt{calls: make(map[string]int)}
	model := &pgWaveBModel{
		handler: func(target nori.ModelTarget, req nori.ModelRequest) (nori.ModelResponse, error) {
			if target.Scope == nori.ScopeOuter {
				var lastUser string
				hasTool := false
				for _, m := range req.Messages {
					if m.Role == nori.RoleUser {
						lastUser = m.Content
					}
					if m.Role == nori.RoleTool {
						hasTool = true
					}
				}
				if strings.Contains(lastUser, "[input_kind=task_notification]") {
					return nori.ModelResponse{Text: "Task finished and parts preserved."}, nil
				}
				if strings.Contains(lastUser, "run direct") {
					if !hasTool {
						return nori.ModelResponse{
							ToolCalls: []nori.ModelToolCall{{ID: "dc_1", Name: "pg_direct_tool", Arguments: json.RawMessage(`{"x":"1"}`)}},
						}, nil
					}
					return nori.ModelResponse{Text: "Direct done."}, nil
				}
				return nori.ModelResponse{
					Text:      "Dispatching background work.",
					ToolCalls: []nori.ModelToolCall{{ID: "bg_disp", Name: "dispatch", Arguments: json.RawMessage(`{"request":"emit pg part"}`)}},
				}, nil
			}
			// Task worker scope:
			hasTool := false
			for _, m := range req.Messages {
				if m.Role == nori.RoleTool {
					hasTool = true
				}
			}
			if !hasTool {
				return nori.ModelResponse{
					ToolCalls: []nori.ModelToolCall{{ID: "pg_call_1", Name: "pg_bg_parts_tool", Arguments: json.RawMessage(`{}`)}},
				}, nil
			}
			return nori.ModelResponse{
				ToolCalls: []nori.ModelToolCall{{ID: "pg_done", Name: "complete", Arguments: json.RawMessage(`{"answer":"Recovered cleanly."}`)}},
			}, nil
		},
	}

	nowFn := func() time.Time { return time.Now().UTC() }
	surface := nori.Surface{
		Identity:      "Neutral postgres test assistant.",
		ModelResolver: model,
		QuotaGate:     usage.NewQuotaGate(db.Store, nowFn),
		Extensions:    []nori.Extension{ext},
		BuiltinSkills: []nori.Skill{
			{Slug: "pg-builtin", Name: "PG Builtin", Description: "Default", Body: "Default body", Enabled: true},
		},
	}

	guard := llmguard.New(llmguard.Config{Now: nowFn})
	permSvc := permissions.NewService(db.Store, nowFn)
	skillSvc := skills.NewService(db.Store, nowFn, surface.BuiltinSkills...)
	extReg := extensions.NewRegistry(surface.Extensions...)
	memSvc := memory.NewService(db.Store, guard, nowFn, nil)

	convRunner := conversation.NewRunner(conversation.Config{
		Store:       db.Store,
		Guard:       guard,
		Memory:      memSvc,
		Skills:      skillSvc,
		Permissions: permSvc,
		Extensions:  extReg,
		Surface:     surface,
		Clock:       nowFn,
		LeaseTTL:    2 * time.Second,
	})
	taskRunner := task.NewRunner(task.Config{
		Store:       db.Store,
		Guard:       guard,
		Memory:      memSvc,
		Skills:      skillSvc,
		Permissions: permSvc,
		Extensions:  extReg,
		Surface:     surface,
		Clock:       nowFn,
		LeaseTTL:    2 * time.Second,
		MaxSteps:    6,
	})
	convRunner.SetTaskCommandHandler(taskRunner)

	pool := worker.NewPool(worker.Config{
		Store:         db.Store,
		Conversations: convRunner,
		Tasks:         taskRunner,
		Memory:        memSvc,
		Surface:       surface,
		WorkerID:      "pg_worker_recovery",
		Clock:         nowFn,
		LeaseTTL:      2 * time.Second,
	})

	sc := nori.Scope{
		NamespaceID:    "ns_pg_wb",
		AgentID:        "nori",
		ConversationID: "conv_pg_crash",
		ActorID:        "alice",
		Audience:       nori.AudiencePrivate,
	}

	// 1. Dispatch a background task and simulate crash AFTER InvokeDurable
	// persisted ToolCallSucceeded + Parts in real Postgres 18, BEFORE TaskRunner
	// committed step 1.
	if _, err := convRunner.ExecuteTurnSync(ctx, sc, nori.AudiencePrivate, nori.Input{
		ID:   "in_pg_bg_1",
		Text: "run background task",
	}, "pg_worker_1"); err != nil {
		t.Fatalf("ExecuteTurnSync(bg): %v", err)
	}

	tasks, err := taskRunner.ListTasks(ctx, sc)
	if err != nil || len(tasks) != 1 {
		t.Fatalf("expected 1 task, got len=%d err=%v", len(tasks), err)
	}
	taskID := tasks[0].ID

	bgTool, ok, err := extReg.Lookup(ctx, sc, "pg_bg_parts_tool")
	if err != nil || !ok {
		t.Fatalf("Lookup pg_bg_parts_tool failed: ok=%v err=%v", ok, err)
	}
	rec, err := extensions.InvokeDurable(ctx, db.Store, nori.ToolCallContext{
		Scope:       sc,
		TaskID:      taskID,
		Step:        1,
		CallID:      "pg_call_1",
		EffectClass: bgTool.EffectClass,
		Now:         nowFn(),
	}, bgTool, json.RawMessage(`{}`), false)
	if err != nil {
		t.Fatalf("pre-crash InvokeDurable: %v", err)
	}
	if len(rec.Parts) != 1 {
		t.Fatalf("expected 1 part persisted on Postgres ToolCallRecord, got %d", len(rec.Parts))
	}

	// Drive recovery worker until task completes and task_notification turn settles.
	for i := 0; i < 20; i++ {
		didWork, err := pool.StepOnce(ctx)
		if err != nil {
			t.Fatalf("StepOnce(%d): %v", i, err)
		}
		if !didWork {
			break
		}
	}

	if ext.Count("pg_bg_parts_tool") != 1 {
		t.Fatalf("expected pg_bg_parts_tool executed exactly once (no replay on recovery), got %d", ext.Count("pg_bg_parts_tool"))
	}

	msgs, err := convRunner.ListMessages(ctx, sc, sc.ConversationID, 0)
	if err != nil {
		t.Fatalf("ListMessages: %v", err)
	}
	last := msgs[len(msgs)-1]
	if last.Role != nori.RoleAssistant || len(last.Parts) != 1 || !jsonEqual(last.Parts[0], `{"type":"pg_part","origin":"tool","step":1}`) {
		t.Fatalf("expected recovered tool part on final assistant message in Postgres, got %+v", last)
	}

	// 2. DirectTurn inline execution in Postgres without spawning a background task.
	directTurn, err := convRunner.ExecuteTurnSync(ctx, sc, nori.AudiencePrivate, nori.Input{
		ID:   "in_pg_direct_1",
		Text: "run direct",
	}, "pg_worker_1")
	if err != nil {
		t.Fatalf("ExecuteTurnSync(direct): %v", err)
	}
	if directTurn.Status != nori.TurnCompleted || len(directTurn.Parts) != 1 || !jsonEqual(directTurn.Parts[0], `{"type":"pg_direct_part","ok":true}`) {
		t.Fatalf("directTurn mismatch: %+v", directTurn)
	}
	if ext.Count("pg_direct_tool") != 1 {
		t.Fatalf("expected pg_direct_tool count=1, got %d", ext.Count("pg_direct_tool"))
	}
	tasksAfter, err := taskRunner.ListTasks(ctx, sc)
	if err != nil || len(tasksAfter) != 1 {
		t.Fatalf("DirectTurn must not spawn new tasks; expected 1 total task, got %d (err=%v)", len(tasksAfter), err)
	}

	// 3. Built-in skills override + delete protection + reset via Runtime facade over Postgres.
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

	rt, err := runtime.New(stHandle, surface, runtime.Options{})
	if err != nil {
		t.Fatalf("runtime.New: %v", err)
	}
	defer func() { _ = rt.Close() }()

	if _, err := rt.SaveSkill(ctx, sc, nori.Skill{
		Slug:    "pg-builtin",
		Name:    "PG Builtin",
		Body:    "Overridden in Postgres",
		Enabled: true,
	}); err != nil {
		t.Fatalf("SaveSkill: %v", err)
	}
	if err := rt.DeleteSkill(ctx, sc, "pg-builtin"); !errors.Is(err, nori.ErrBuiltinProtected) {
		t.Fatalf("DeleteSkill(builtin): want ErrBuiltinProtected, got %v", err)
	}
	resetSk, err := rt.ResetSkill(ctx, sc, "pg-builtin")
	if err != nil || !resetSk.Builtin || resetSk.Customized || resetSk.Body != "Default body" {
		t.Fatalf("ResetSkill mismatch: %+v err=%v", resetSk, err)
	}

	// Verify turn.completed event in Postgres nori_events contains parts for the direct turn.
	var foundDirectEv bool
	if err := db.Store.WithTx(ctx, sc, func(tx store.Tx) error {
		evs, err := tx.ListEventsSince(ctx, sc.ConversationID, 0, 100)
		if err != nil {
			return err
		}
		for _, ev := range evs {
			if ev.Kind == "turn.completed" && ev.TurnID == directTurn.ID {
				var body struct {
					Parts []json.RawMessage `json:"parts"`
				}
				if err := json.Unmarshal(ev.Payload, &body); err != nil {
					return err
				}
				if len(body.Parts) == 1 && jsonEqual(body.Parts[0], `{"type":"pg_direct_part","ok":true}`) {
					foundDirectEv = true
				}
			}
		}
		return nil
	}); err != nil {
		t.Fatalf("verify postgres turn.completed event: %v", err)
	}
	if !foundDirectEv {
		t.Fatalf("expected direct turn.completed event with parts in Postgres nori_events")
	}
}

func jsonEqual(raw json.RawMessage, want string) bool {
	var a, b any
	if err := json.Unmarshal(raw, &a); err != nil {
		return false
	}
	if err := json.Unmarshal([]byte(want), &b); err != nil {
		return false
	}
	return reflect.DeepEqual(a, b)
}
