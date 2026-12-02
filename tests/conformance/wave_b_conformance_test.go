package conformance_test

import (
	"context"
	"encoding/json"
	"errors"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/a-barwick/nori/pkg/nori"
	"github.com/a-barwick/nori/pkg/runtime"
)

type confStubResolver struct {
	mu      sync.Mutex
	handler func(target nori.ModelTarget, req nori.ModelRequest) (nori.ModelResponse, error)
}

func (r *confStubResolver) ResolveModel(_ context.Context, target nori.ModelTarget) (nori.ResolvedModel, error) {
	return nori.ResolvedModel{
		Client: &confStubClient{
			target: target,
			parent: r,
		},
		Provider:      "local",
		Model:         "conformance-local",
		BillingSource: nori.BillingLocal,
		EndpointURL:   "http://127.0.0.1:11434/v1",
	}, nil
}

type confStubClient struct {
	target nori.ModelTarget
	parent *confStubResolver
}

func (c *confStubClient) Complete(_ context.Context, req nori.ModelRequest, onDelta func(nori.ModelStreamDelta)) (nori.ModelResponse, error) {
	c.parent.mu.Lock()
	fn := c.parent.handler
	c.parent.mu.Unlock()
	resp, err := fn(c.target, req)
	if err == nil && onDelta != nil && resp.Text != "" && len(resp.ToolCalls) == 0 {
		onDelta(nori.ModelStreamDelta{TextDelta: resp.Text})
	}
	if resp.Usage.InputTokens == 0 {
		resp.Usage = nori.ModelUsage{InputTokens: 16, OutputTokens: 8, CostKnown: true}
	}
	return resp, err
}

type confWaveBExtension struct {
	mu    sync.Mutex
	calls map[string]int
}

func newConfWaveBExtension() *confWaveBExtension {
	return &confWaveBExtension{calls: make(map[string]int)}
}

func (e *confWaveBExtension) Name() string { return "conf_wave_b" }

func (e *confWaveBExtension) Tools(_ context.Context, _ nori.Scope) ([]nori.ExtensionTool, error) {
	schema := json.RawMessage(`{"type":"object","properties":{"item":{"type":"string"}}}`)
	return []nori.ExtensionTool{
		{
			Spec: nori.ToolSpec{
				Name:        "quick_save",
				Description: "Idempotent write eligible for DirectTurn.",
				Parameters:  schema,
			},
			EffectClass: nori.EffectIdempotentWrite,
			DirectTurn:  true,
			Handler: func(_ context.Context, call nori.ToolCallContext, _ json.RawMessage) (json.RawMessage, error) {
				e.mu.Lock()
				e.calls["quick_save"]++
				e.mu.Unlock()
				call.EmitPart(json.RawMessage(`{"type":"opaque_item","key":"k1","value":"v1"}`))
				return json.RawMessage(`{"ok":true}`), nil
			},
		},
		{
			Spec: nori.ToolSpec{
				Name:        "unsafe_send",
				Description: "Non-retryable tool that must never run as DirectTurn.",
				Parameters:  schema,
			},
			EffectClass: nori.EffectNonRetryableExternal,
			DirectTurn:  true,
			Handler: func(_ context.Context, _ nori.ToolCallContext, _ json.RawMessage) (json.RawMessage, error) {
				e.mu.Lock()
				e.calls["unsafe_send"]++
				e.mu.Unlock()
				return json.RawMessage(`{"sent":true}`), nil
			},
		},
		{
			Spec: nori.ToolSpec{
				Name:        "gated_write",
				Description: "Approval-required tool that must never run as DirectTurn.",
				Parameters:  schema,
			},
			EffectClass:   nori.EffectIdempotentWrite,
			NeedsApproval: true,
			DirectTurn:    true,
			Handler: func(_ context.Context, _ nori.ToolCallContext, _ json.RawMessage) (json.RawMessage, error) {
				e.mu.Lock()
				e.calls["gated_write"]++
				e.mu.Unlock()
				return json.RawMessage(`{"written":true}`), nil
			},
		},
	}, nil
}

func (e *confWaveBExtension) Count(name string) int {
	e.mu.Lock()
	defer e.mu.Unlock()
	return e.calls[name]
}

func confExtractParts(text string) (string, []json.RawMessage) {
	const open = "<block>"
	const close = "</block>"
	start := strings.Index(text, open)
	if start < 0 {
		return text, nil
	}
	end := strings.Index(text[start+len(open):], close)
	if end < 0 {
		return text, nil
	}
	body := strings.TrimSpace(text[start+len(open) : start+len(open)+end])
	clean := strings.TrimSpace(text[:start] + " " + text[start+len(open)+end+len(close):])
	part, _ := json.Marshal(map[string]any{"type": "extracted", "body": body})
	return clean, []json.RawMessage{part}
}

func runWaveBConformance(t *testing.T, newStore func(t *testing.T) *runtime.StoreHandle) {
	ctx := context.Background()

	t.Run("DirectTurnPartsAndSSE", func(t *testing.T) {
		st := newStore(t)
		ext := newConfWaveBExtension()
		var seenOuterTools []string
		round := 0
		resolver := &confStubResolver{
			handler: func(_ nori.ModelTarget, req nori.ModelRequest) (nori.ModelResponse, error) {
				if len(seenOuterTools) == 0 {
					for _, ts := range req.Tools {
						seenOuterTools = append(seenOuterTools, ts.Name)
					}
				}
				round++
				if round == 1 {
					return nori.ModelResponse{
						ToolCalls: []nori.ModelToolCall{
							{ID: "call_1", Name: "quick_save", Arguments: json.RawMessage(`{"item":"coffee"}`)},
							{ID: "call_2", Name: "unsafe_send", Arguments: json.RawMessage(`{}`)},
							{ID: "call_3", Name: "gated_write", Arguments: json.RawMessage(`{}`)},
						},
					}, nil
				}
				return nori.ModelResponse{
					Text: "Saved it. <block>Extra details</block>",
				}, nil
			},
		}

		rt, err := runtime.New(st, nori.Surface{
			Identity:      "Neutral test assistant.",
			ModelResolver: resolver,
			Extensions:    []nori.Extension{ext},
			Formatting: nori.FormattingConfig{
				ExtractParts: confExtractParts,
			},
		}, runtime.Options{})
		if err != nil {
			t.Fatalf("runtime.New: %v", err)
		}
		defer func() { _ = rt.Close() }()

		scope := nori.Scope{
			NamespaceID:    "ns_conf_wb",
			AgentID:        "nori",
			ConversationID: "conv_wb_1",
			ActorID:        "user_1",
			Audience:       nori.AudiencePrivate,
		}

		turn, err := rt.ExecuteTurnSync(ctx, scope, nori.AudiencePrivate, nori.Input{
			ID:   "in_wb_1",
			Text: "Save coffee",
		})
		if err != nil {
			t.Fatalf("ExecuteTurnSync: %v", err)
		}
		if turn.Status != nori.TurnCompleted {
			t.Fatalf("turn.Status = %s, want completed", turn.Status)
		}
		if turn.ReplyText != "Saved it." {
			t.Fatalf("turn.ReplyText = %q, want %q", turn.ReplyText, "Saved it.")
		}
		if len(turn.Parts) != 2 {
			t.Fatalf("len(turn.Parts) = %d, want 2 (%v)", len(turn.Parts), turn.Parts)
		}
		if ext.Count("quick_save") != 1 || ext.Count("unsafe_send") != 0 || ext.Count("gated_write") != 0 {
			t.Fatalf("unexpected tool counts: quick_save=%d unsafe_send=%d gated_write=%d",
				ext.Count("quick_save"), ext.Count("unsafe_send"), ext.Count("gated_write"))
		}

		for _, name := range seenOuterTools {
			if name == "unsafe_send" || name == "gated_write" {
				t.Fatalf("ineligible tool %q leaked into outer tools: %v", name, seenOuterTools)
			}
		}

		tasks, err := rt.ListTasks(ctx, scope)
		if err != nil {
			t.Fatalf("ListTasks: %v", err)
		}
		if len(tasks) != 0 {
			t.Fatalf("expected 0 background tasks, got %d", len(tasks))
		}

		msgs, err := rt.ListMessages(ctx, scope, scope.ConversationID, 0)
		if err != nil {
			t.Fatalf("ListMessages: %v", err)
		}
		if len(msgs) != 2 || len(msgs[1].Parts) != 2 {
			t.Fatalf("persisted messages mismatch: %+v", msgs)
		}

		// Verify ReplayAndStreamEvents delivers turn.completed with parts.
		streamCtx, cancel := context.WithTimeout(ctx, 2*time.Second)
		defer cancel()
		var gotCompleted bool
		_ = rt.ReplayAndStreamEvents(streamCtx, scope, scope.ConversationID, 0, func(ev nori.Event) error {
			if ev.Kind == "turn.completed" {
				var body struct {
					Parts []json.RawMessage `json:"parts"`
				}
				if err := json.Unmarshal(ev.Payload, &body); err != nil {
					t.Errorf("unmarshal turn.completed: %v", err)
				}
				if len(body.Parts) == 2 {
					gotCompleted = true
				}
				cancel()
			}
			return nil
		})
		if !gotCompleted {
			t.Fatalf("expected turn.completed SSE event with 2 parts")
		}
	})

	t.Run("PostAssistantMessageAndExtractParts", func(t *testing.T) {
		st := newStore(t)
		rt, err := runtime.New(st, nori.Surface{
			Identity: "Neutral assistant.",
			Formatting: nori.FormattingConfig{
				ExtractParts: confExtractParts,
			},
		}, runtime.Options{})
		if err != nil {
			t.Fatalf("runtime.New: %v", err)
		}
		defer func() { _ = rt.Close() }()

		scope := nori.Scope{
			NamespaceID:    "ns_conf_wb",
			AgentID:        "nori",
			ConversationID: "conv_wb_post",
			ActorID:        "user_1",
			Audience:       nori.AudiencePrivate,
		}
		rawPart := json.RawMessage(`{"type":"schedule_card","id":"s1"}`)
		msg, err := rt.PostAssistantMessage(ctx, scope, nori.AudiencePrivate,
			"Reminder ready. <block>At 9am</block>",
			[]json.RawMessage{rawPart},
		)
		if err != nil {
			t.Fatalf("PostAssistantMessage: %v", err)
		}
		rawPart[0] = 'X' // mutate caller slice after call

		if msg.Role != nori.RoleAssistant || msg.Text != "Reminder ready." || len(msg.Parts) != 2 {
			t.Fatalf("unexpected posted message: %+v", msg)
		}
		if string(msg.Parts[0]) != `{"type":"schedule_card","id":"s1"}` {
			t.Fatalf("defensive copy broken: %s", string(msg.Parts[0]))
		}

		msgs, err := rt.ListMessages(ctx, scope, scope.ConversationID, 10)
		if err != nil {
			t.Fatalf("ListMessages: %v", err)
		}
		if len(msgs) != 1 || msgs[0].ID != msg.ID || len(msgs[0].Parts) != 2 {
			t.Fatalf("persisted message round-trip mismatch: %+v", msgs)
		}

		streamCtx, cancel := context.WithTimeout(ctx, 2*time.Second)
		defer cancel()
		var gotCreated bool
		_ = rt.ReplayAndStreamEvents(streamCtx, scope, scope.ConversationID, 0, func(ev nori.Event) error {
			if ev.Kind == "message.created" {
				var body struct {
					MessageID string            `json:"message_id"`
					Parts     []json.RawMessage `json:"parts"`
				}
				if err := json.Unmarshal(ev.Payload, &body); err != nil {
					t.Errorf("unmarshal message.created: %v", err)
				}
				if body.MessageID == msg.ID && len(body.Parts) == 2 {
					gotCreated = true
				}
				cancel()
			}
			return nil
		})
		if !gotCreated {
			t.Fatalf("expected message.created SSE event with 2 parts")
		}
	})

	t.Run("BuiltinSkillsLifecycle", func(t *testing.T) {
		st := newStore(t)
		rt, err := runtime.New(st, nori.Surface{
			Identity: "Neutral assistant.",
			BuiltinSkills: []nori.Skill{
				{
					Slug:        "host-builtin",
					Name:        "Host Builtin",
					Description: "Default host playbook.",
					Body:        "Step 1: Default behavior.",
					Enabled:     true,
				},
			},
		}, runtime.Options{})
		if err != nil {
			t.Fatalf("runtime.New: %v", err)
		}
		defer func() { _ = rt.Close() }()

		scope := nori.Scope{
			NamespaceID: "ns_conf_wb",
			AgentID:     "nori",
			ActorID:     "user_1",
		}

		skills, err := rt.ListSkills(ctx, scope, false)
		if err != nil {
			t.Fatalf("ListSkills: %v", err)
		}
		if len(skills) != 1 || skills[0].Slug != "host-builtin" || !skills[0].Builtin || skills[0].Customized {
			t.Fatalf("initial ListSkills mismatch: %+v", skills)
		}

		got, err := rt.GetSkill(ctx, scope, "host-builtin")
		if err != nil || !got.Builtin || got.Customized {
			t.Fatalf("initial GetSkill mismatch: %+v err=%v", got, err)
		}

		if err := rt.DeleteSkill(ctx, scope, "host-builtin"); !errors.Is(err, nori.ErrBuiltinProtected) {
			t.Fatalf("DeleteSkill(builtin) = %v, want ErrBuiltinProtected", err)
		}

		saved, err := rt.SaveSkill(ctx, scope, nori.Skill{
			Slug:        "host-builtin",
			Name:        "Host Builtin",
			Description: "Default host playbook.",
			Body:        "Step 1: Custom override.",
			Enabled:     false,
		})
		if err != nil {
			t.Fatalf("SaveSkill override: %v", err)
		}
		if !saved.Builtin || !saved.Customized || saved.Enabled {
			t.Fatalf("saved override mismatch: %+v", saved)
		}

		enabledOnly, err := rt.ListSkills(ctx, scope, true)
		if err != nil {
			t.Fatalf("ListSkills(enabledOnly): %v", err)
		}
		if len(enabledOnly) != 0 {
			t.Fatalf("disabled builtin should be excluded when enabledOnly=true, got %+v", enabledOnly)
		}

		reset, err := rt.ResetSkill(ctx, scope, "host-builtin")
		if err != nil {
			t.Fatalf("ResetSkill: %v", err)
		}
		if !reset.Builtin || reset.Customized || !reset.Enabled || reset.Body != "Step 1: Default behavior." {
			t.Fatalf("ResetSkill mismatch: %+v", reset)
		}

		if _, err := rt.ResetSkill(ctx, scope, "nonexistent"); !errors.Is(err, nori.ErrNotFound) {
			t.Fatalf("ResetSkill(nonexistent) = %v, want ErrNotFound", err)
		}
	})
}

func TestWaveBConformance_Memstore(t *testing.T) {
	runWaveBConformance(t, func(t *testing.T) *runtime.StoreHandle {
		t.Helper()
		st := runtime.NewMemStore()
		t.Cleanup(func() { _ = st.Close() })
		return st
	})
}

func TestWaveBConformance_Postgres(t *testing.T) {
	runWaveBConformance(t, func(t *testing.T) *runtime.StoreHandle {
		t.Helper()
		db := openDisposablePostgres(t)
		st, err := runtime.OpenPostgres(context.Background(), runtime.PostgresConfig{
			MigratorURL: db.MigratorURL,
			AppURL:      db.AppURL,
			ListenURL:   db.AppURL,
			MaxConns:    4,
		})
		if err != nil {
			t.Fatalf("runtime.OpenPostgres: %v", err)
		}
		t.Cleanup(func() { _ = st.Close() })
		return st
	})
}
