package sim_test

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/a-barwick/nori/internal/extensions"
	"github.com/a-barwick/nori/internal/prompts"
	"github.com/a-barwick/nori/internal/simhooks"
	"github.com/a-barwick/nori/internal/store"
	"github.com/a-barwick/nori/pkg/nori"
)

type waveBStubModel struct {
	mu       sync.Mutex
	handler  func(target nori.ModelTarget, req nori.ModelRequest) (nori.ModelResponse, error)
	requests []nori.ModelRequest
}

func (m *waveBStubModel) ResolveModel(_ context.Context, target nori.ModelTarget) (nori.ResolvedModel, error) {
	return nori.ResolvedModel{
		Client: &waveBStubClient{
			target: target,
			parent: m,
		},
		Provider:      "local",
		Model:         "sim-wave-b",
		BillingSource: nori.BillingLocal,
		EndpointURL:   "http://127.0.0.1:11434/v1",
	}, nil
}

type waveBStubClient struct {
	target nori.ModelTarget
	parent *waveBStubModel
}

func (c *waveBStubClient) Complete(_ context.Context, req nori.ModelRequest, onDelta func(nori.ModelStreamDelta)) (nori.ModelResponse, error) {
	c.parent.mu.Lock()
	c.parent.requests = append(c.parent.requests, req)
	fn := c.parent.handler
	c.parent.mu.Unlock()
	resp, err := fn(c.target, req)
	if err == nil && onDelta != nil && resp.Text != "" && len(resp.ToolCalls) == 0 {
		onDelta(nori.ModelStreamDelta{TextDelta: resp.Text})
	}
	if resp.Usage.InputTokens == 0 {
		resp.Usage = nori.ModelUsage{InputTokens: 20, OutputTokens: 10, CostKnown: true}
	}
	return resp, err
}

func (m *waveBStubModel) Requests() []nori.ModelRequest {
	m.mu.Lock()
	defer m.mu.Unlock()
	out := make([]nori.ModelRequest, len(m.requests))
	copy(out, m.requests)
	return out
}

type waveBExtension struct {
	mu          sync.Mutex
	calls       map[string]int
	idemKeys    map[string][]string
	tools       []nori.ExtensionTool
	emittedPart json.RawMessage
}

func newWaveBExtension() *waveBExtension {
	ext := &waveBExtension{
		calls:       make(map[string]int),
		idemKeys:    make(map[string][]string),
		emittedPart: json.RawMessage(`{"kind":"opaque_widget","id":"w_1","items":["a","b"]}`),
	}
	schema := json.RawMessage(`{"type":"object","properties":{"val":{"type":"string"}}}`)
	ext.tools = []nori.ExtensionTool{
		{
			Spec: nori.ToolSpec{
				Name:        "direct_write",
				Description: "Idempotent write eligible for direct turn.",
				Parameters:  schema,
			},
			EffectClass: nori.EffectIdempotentWrite,
			DirectTurn:  true,
			Handler: func(_ context.Context, call nori.ToolCallContext, args json.RawMessage) (json.RawMessage, error) {
				ext.mu.Lock()
				ext.calls["direct_write"]++
				ext.idemKeys["direct_write"] = append(ext.idemKeys["direct_write"], call.IdempotencyKey)
				part := append(json.RawMessage(nil), ext.emittedPart...)
				ext.mu.Unlock()
				call.EmitPart(part)
				// Mutate local slice after EmitPart to verify defensive deep-copy.
				for i := range part {
					part[i] = 'X'
				}
				return json.RawMessage(`{"ok":true,"saved":true}`), nil
			},
		},
		{
			Spec: nori.ToolSpec{
				Name:        "direct_untrusted_read",
				Description: "Direct read returning untrusted output.",
				Parameters:  schema,
			},
			EffectClass:     nori.EffectRead,
			DirectTurn:      true,
			UntrustedOutput: true,
			Handler: func(_ context.Context, call nori.ToolCallContext, _ json.RawMessage) (json.RawMessage, error) {
				ext.mu.Lock()
				ext.calls["direct_untrusted_read"]++
				ext.mu.Unlock()
				return json.RawMessage(`{"snippet":"external content"}`), nil
			},
		},
		{
			Spec: nori.ToolSpec{
				Name:        "direct_destructive_write",
				Description: "Direct write marked destructive (blocked when tainted).",
				Parameters:  schema,
			},
			EffectClass: nori.EffectIdempotentWrite,
			DirectTurn:  true,
			Destructive: true,
			Handler: func(_ context.Context, call nori.ToolCallContext, _ json.RawMessage) (json.RawMessage, error) {
				ext.mu.Lock()
				ext.calls["direct_destructive_write"]++
				ext.mu.Unlock()
				return json.RawMessage(`{"destroyed":true}`), nil
			},
		},
		{
			Spec: nori.ToolSpec{
				Name:        "direct_forbidden_nonretry",
				Description: "Non-retryable tool that illegally sets DirectTurn=true.",
				Parameters:  schema,
			},
			EffectClass: nori.EffectNonRetryableExternal,
			DirectTurn:  true,
			Handler: func(_ context.Context, _ nori.ToolCallContext, _ json.RawMessage) (json.RawMessage, error) {
				ext.mu.Lock()
				ext.calls["direct_forbidden_nonretry"]++
				ext.mu.Unlock()
				return json.RawMessage(`{"sent":true}`), nil
			},
		},
		{
			Spec: nori.ToolSpec{
				Name:        "direct_forbidden_approval",
				Description: "Approval-gated tool that illegally sets DirectTurn=true.",
				Parameters:  schema,
			},
			EffectClass:   nori.EffectIdempotentWrite,
			NeedsApproval: true,
			DirectTurn:    true,
			Handler: func(_ context.Context, _ nori.ToolCallContext, _ json.RawMessage) (json.RawMessage, error) {
				ext.mu.Lock()
				ext.calls["direct_forbidden_approval"]++
				ext.mu.Unlock()
				return json.RawMessage(`{"approved":true}`), nil
			},
		},
		{
			Spec: nori.ToolSpec{
				Name:        "bg_emit_part",
				Description: "Background-only tool that emits an opaque part.",
				Parameters:  schema,
			},
			EffectClass: nori.EffectIdempotentWrite,
			DirectTurn:  false,
			Handler: func(_ context.Context, call nori.ToolCallContext, _ json.RawMessage) (json.RawMessage, error) {
				ext.mu.Lock()
				ext.calls["bg_emit_part"]++
				ext.idemKeys["bg_emit_part"] = append(ext.idemKeys["bg_emit_part"], call.IdempotencyKey)
				ext.mu.Unlock()
				call.AttachParts(
					json.RawMessage(`{"kind":"bg_part","step":1}`),
					json.RawMessage(`{"kind":"bg_part","step":2}`),
				)
				return json.RawMessage(`{"ok":true}`), nil
			},
		},
	}
	return ext
}

func (e *waveBExtension) Name() string { return "wave_b_ext" }
func (e *waveBExtension) Tools(_ context.Context, _ nori.Scope) ([]nori.ExtensionTool, error) {
	return e.tools, nil
}
func (e *waveBExtension) CallCount(name string) int {
	e.mu.Lock()
	defer e.mu.Unlock()
	return e.calls[name]
}
func (e *waveBExtension) IdemKeys(name string) []string {
	e.mu.Lock()
	defer e.mu.Unlock()
	out := make([]string, len(e.idemKeys[name]))
	copy(out, e.idemKeys[name])
	return out
}

func extractTestBlockParts(text string) (string, []json.RawMessage) {
	const openTag = "[[PART:"
	const closeTag = "]]"
	idx := strings.Index(text, openTag)
	if idx < 0 {
		return text, nil
	}
	end := strings.Index(text[idx+len(openTag):], closeTag)
	if end < 0 {
		return text, nil
	}
	raw := strings.TrimSpace(text[idx+len(openTag) : idx+len(openTag)+end])
	clean := strings.TrimSpace(text[:idx] + " " + text[idx+len(openTag)+end+len(closeTag):])
	return clean, []json.RawMessage{json.RawMessage(raw)}
}

func TestSim_DirectTurnInlineExecutionAndSafety(t *testing.T) {
	ctx := context.Background()
	ext := newWaveBExtension()

	var outerToolNames []string
	round := 0
	model := &waveBStubModel{
		handler: func(target nori.ModelTarget, req nori.ModelRequest) (nori.ModelResponse, error) {
			if target.Scope != nori.ScopeOuter {
				return nori.ModelResponse{Text: "unexpected scope"}, nil
			}
			if len(outerToolNames) == 0 {
				for _, ts := range req.Tools {
					outerToolNames = append(outerToolNames, ts.Name)
				}
			}
			round++
			if round == 1 {
				return nori.ModelResponse{
					ToolCalls: []nori.ModelToolCall{
						{ID: "tc_direct_1", Name: "direct_write", Arguments: json.RawMessage(`{"val":"milk"}`)},
						// Hallucinated call to non-direct / forbidden tools must never run.
						{ID: "tc_bad_1", Name: "direct_forbidden_nonretry", Arguments: json.RawMessage(`{}`)},
						{ID: "tc_bad_2", Name: "direct_forbidden_approval", Arguments: json.RawMessage(`{}`)},
					},
					StopReason: "tool_calls",
				}, nil
			}
			return nori.ModelResponse{
				Text:       `Updated cleanly. [[PART:{"kind":"extracted_block","title":"Summary"}]]`,
				StopReason: "stop",
			}, nil
		},
	}

	exec := simhooks.NewDeterministicExecutor(simhooks.ExecutorConfig{
		Seed: 8101,
		Surface: nori.Surface{
			Identity:      "Neutral assistant.",
			ModelResolver: model,
			Extensions:    []nori.Extension{ext},
			Formatting: nori.FormattingConfig{
				ExtractParts: extractTestBlockParts,
			},
		},
	})
	defer func() { _ = exec.Close() }()

	if leaks := prompts.ContainsForbiddenConsumerLeak(prompts.ConversationCore()); len(leaks) > 0 {
		t.Fatalf("ConversationCore leaked consumer tokens: %v", leaks)
	}

	sc := nori.Scope{
		NamespaceID:    "ns_waveb",
		AgentID:        "nori",
		ConversationID: "conv_direct",
		ActorID:        "alice",
		Audience:       nori.AudiencePrivate,
	}

	turn, err := exec.Conversations.ExecuteTurnSync(ctx, sc, nori.AudiencePrivate, nori.Input{
		ID:        "in_direct_1",
		Text:      "Add milk",
		CreatedAt: exec.Clock.Now(),
	}, "worker_1")
	if err != nil {
		t.Fatalf("ExecuteTurnSync: %v", err)
	}
	if turn.Status != nori.TurnCompleted {
		t.Fatalf("turn.Status = %s, want completed", turn.Status)
	}
	if turn.ReplyText != "Updated cleanly." {
		t.Fatalf("turn.ReplyText = %q, want %q", turn.ReplyText, "Updated cleanly.")
	}

	// Verify outer tool list exposed eligible direct tools and excluded ineligible ones.
	toolSet := make(map[string]bool, len(outerToolNames))
	for _, n := range outerToolNames {
		toolSet[n] = true
	}
	if !toolSet["direct_write"] {
		t.Fatalf("expected direct_write in outer tools, got %v", outerToolNames)
	}
	if toolSet["direct_forbidden_nonretry"] {
		t.Fatalf("EffectNonRetryableExternal tool must NEVER be exposed as DirectTurn: %v", outerToolNames)
	}
	if toolSet["direct_forbidden_approval"] {
		t.Fatalf("NeedsApproval tool must NEVER be exposed as DirectTurn: %v", outerToolNames)
	}
	if toolSet["bg_emit_part"] {
		t.Fatalf("DirectTurn=false tool must not be exposed in outer tools: %v", outerToolNames)
	}

	// Verify handler execution counts and idempotency key.
	if ext.CallCount("direct_write") != 1 {
		t.Fatalf("direct_write call count = %d, want 1", ext.CallCount("direct_write"))
	}
	if ext.CallCount("direct_forbidden_nonretry") != 0 {
		t.Fatalf("direct_forbidden_nonretry must not execute, got %d", ext.CallCount("direct_forbidden_nonretry"))
	}
	if ext.CallCount("direct_forbidden_approval") != 0 {
		t.Fatalf("direct_forbidden_approval must not execute, got %d", ext.CallCount("direct_forbidden_approval"))
	}
	wantKey := nori.ToolIdempotencyKey(turn.ID, 1, "tc_direct_1")
	if keys := ext.IdemKeys("direct_write"); len(keys) != 1 || keys[0] != wantKey {
		t.Fatalf("direct_write idempotency keys = %v, want [%s]", keys, wantKey)
	}

	// Verify ZERO background tasks were spawned.
	tasks, err := exec.Tasks.ListTasks(ctx, sc)
	if err != nil {
		t.Fatalf("ListTasks: %v", err)
	}
	if len(tasks) != 0 {
		t.Fatalf("expected 0 background tasks for DirectTurn, got %d", len(tasks))
	}

	// Verify 2 parts attached to Turn, persisted Assistant Message, and turn.completed event.
	if len(turn.Parts) != 2 {
		t.Fatalf("turn.Parts len = %d, want 2: %v", len(turn.Parts), turn.Parts)
	}
	if string(turn.Parts[0]) != `{"kind":"opaque_widget","id":"w_1","items":["a","b"]}` {
		t.Fatalf("turn.Parts[0] = %s", string(turn.Parts[0]))
	}
	if string(turn.Parts[1]) != `{"kind":"extracted_block","title":"Summary"}` {
		t.Fatalf("turn.Parts[1] = %s", string(turn.Parts[1]))
	}

	msgs, err := exec.Conversations.ListMessages(ctx, sc, sc.ConversationID, 0)
	if err != nil {
		t.Fatalf("ListMessages: %v", err)
	}
	if len(msgs) != 2 || msgs[1].Role != nori.RoleAssistant {
		t.Fatalf("expected [user, assistant] messages, got %+v", msgs)
	}
	if len(msgs[1].Parts) != 2 || string(msgs[1].Parts[0]) != string(turn.Parts[0]) || string(msgs[1].Parts[1]) != string(turn.Parts[1]) {
		t.Fatalf("persisted assistant message Parts mismatch: %v", msgs[1].Parts)
	}

	// Verify turn.completed SSE event payload includes parts.
	var completedEv *nori.Event
	if err := exec.MemStore.WithTx(ctx, sc, func(tx store.Tx) error {
		evs, err := tx.ListEventsSince(ctx, sc.ConversationID, 0, 50)
		if err != nil {
			return err
		}
		for i := range evs {
			if evs[i].Kind == "turn.completed" {
				ev := evs[i]
				completedEv = &ev
			}
		}
		return nil
	}); err != nil {
		t.Fatalf("ListEventsSince: %v", err)
	}
	if completedEv == nil {
		t.Fatalf("missing turn.completed event")
	}
	var evBody struct {
		ReplyText string            `json:"reply_text"`
		Parts     []json.RawMessage `json:"parts"`
	}
	if err := json.Unmarshal(completedEv.Payload, &evBody); err != nil {
		t.Fatalf("unmarshal turn.completed: %v", err)
	}
	if evBody.ReplyText != "Updated cleanly." || len(evBody.Parts) != 2 {
		t.Fatalf("turn.completed payload mismatch: %s", string(completedEv.Payload))
	}

	// Verify usage accounting recorded both model rounds.
	var summary nori.UsageSummary
	if err := exec.MemStore.WithTx(ctx, sc, func(tx store.Tx) error {
		var err error
		summary, err = tx.SummarizeUsage(ctx, time.Time{})
		return err
	}); err != nil {
		t.Fatalf("SummarizeUsage: %v", err)
	}
	if summary.TotalCalls != 2 {
		t.Fatalf("TotalCalls = %d, want 2 (direct tool round + final reply)", summary.TotalCalls)
	}
}

func TestSim_DirectTurnPermissionDenyAndTaintBlock(t *testing.T) {
	ctx := context.Background()
	ext := newWaveBExtension()

	step := 0
	model := &waveBStubModel{
		handler: func(_ nori.ModelTarget, req nori.ModelRequest) (nori.ModelResponse, error) {
			step++
			switch step {
			case 1:
				// Call untrusted read, then destructive write, plus a denied tool.
				return nori.ModelResponse{
					ToolCalls: []nori.ModelToolCall{
						{ID: "c1", Name: "direct_untrusted_read", Arguments: json.RawMessage(`{}`)},
						{ID: "c2", Name: "direct_destructive_write", Arguments: json.RawMessage(`{}`)},
						{ID: "c3", Name: "direct_write", Arguments: json.RawMessage(`{}`)},
					},
					StopReason: "tool_calls",
				}, nil
			default:
				return nori.ModelResponse{Text: "Blocked unsafe calls safely.", StopReason: "stop"}, nil
			}
		},
	}

	exec := simhooks.NewDeterministicExecutor(simhooks.ExecutorConfig{
		Seed: 8102,
		Surface: nori.Surface{
			Identity:      "Neutral assistant.",
			ModelResolver: model,
			Extensions:    []nori.Extension{ext},
		},
	})
	defer func() { _ = exec.Close() }()

	sc := nori.Scope{
		NamespaceID:    "ns_waveb",
		AgentID:        "nori",
		ConversationID: "conv_taint",
		ActorID:        "alice",
		Audience:       nori.AudiencePrivate,
	}

	// Add standing deny rule on direct_write.
	if _, err := exec.Permissions.SaveRule(ctx, sc, nori.PermissionRule{
		ToolName: "direct_write",
		Effect:   "deny",
	}); err != nil {
		t.Fatalf("SaveRule: %v", err)
	}

	turn, err := exec.Conversations.ExecuteTurnSync(ctx, sc, nori.AudiencePrivate, nori.Input{
		ID:        "in_taint_1",
		Text:      "Fetch and wipe",
		CreatedAt: exec.Clock.Now(),
	}, "worker_1")
	if err != nil {
		t.Fatalf("ExecuteTurnSync: %v", err)
	}
	if turn.Status != nori.TurnCompleted {
		t.Fatalf("turn.Status = %s, want completed", turn.Status)
	}
	if ext.CallCount("direct_untrusted_read") != 1 {
		t.Fatalf("expected direct_untrusted_read=1, got %d", ext.CallCount("direct_untrusted_read"))
	}
	if ext.CallCount("direct_destructive_write") != 0 {
		t.Fatalf("destructive direct tool must be blocked after taint, got %d", ext.CallCount("direct_destructive_write"))
	}
	if ext.CallCount("direct_write") != 0 {
		t.Fatalf("permission-denied direct tool must not run, got %d", ext.CallCount("direct_write"))
	}
}

func TestSim_TaskRunnerCrashRecoveryPreservesToolParts(t *testing.T) {
	ctx := context.Background()
	ext := newWaveBExtension()

	model := &waveBStubModel{
		handler: func(target nori.ModelTarget, req nori.ModelRequest) (nori.ModelResponse, error) {
			if target.Scope == nori.ScopeOuter {
				last := req.Messages[len(req.Messages)-1].Content
				if strings.Contains(last, "[input_kind=task_notification]") {
					return nori.ModelResponse{Text: "All done with the background result.", StopReason: "stop"}, nil
				}
				return nori.ModelResponse{
					Text: "Starting that now.",
					ToolCalls: []nori.ModelToolCall{
						{ID: "disp_1", Name: "dispatch", Arguments: json.RawMessage(`{"request":"run bg_emit_part"}`)},
					},
					StopReason: "tool_calls",
				}, nil
			}
			// Task scope: check if tool result already in history.
			hasTool := false
			for _, m := range req.Messages {
				if m.Role == nori.RoleTool {
					hasTool = true
				}
			}
			if !hasTool {
				return nori.ModelResponse{
					ToolCalls: []nori.ModelToolCall{
						{ID: "bg_call_1", Name: "bg_emit_part", Arguments: json.RawMessage(`{}`)},
					},
					StopReason: "tool_calls",
				}, nil
			}
			return nori.ModelResponse{
				ToolCalls: []nori.ModelToolCall{
					{
						ID:        "bg_done_1",
						Name:      "complete",
						Arguments: json.RawMessage(`{"answer":"Completed task. [[PART:{\"kind\":\"task_extracted\",\"ok\":true}]]"}`),
					},
				},
				StopReason: "tool_calls",
			}, nil
		},
	}

	exec := simhooks.NewDeterministicExecutor(simhooks.ExecutorConfig{
		Seed: 8103,
		Surface: nori.Surface{
			Identity:      "Neutral assistant.",
			ModelResolver: model,
			Extensions:    []nori.Extension{ext},
			Formatting: nori.FormattingConfig{
				ExtractParts: extractTestBlockParts,
			},
		},
	})
	defer func() { _ = exec.Close() }()

	sc := nori.Scope{
		NamespaceID:    "ns_waveb",
		AgentID:        "nori",
		ConversationID: "conv_bg_crash",
		ActorID:        "alice",
		Audience:       nori.AudiencePrivate,
	}

	// Step 1: Execute outer turn that dispatches a background task.
	if _, err := exec.Conversations.ExecuteTurnSync(ctx, sc, nori.AudiencePrivate, nori.Input{
		ID:        "in_bg_1",
		Text:      "Run background part emitter",
		CreatedAt: exec.Clock.Now(),
	}, "worker_1"); err != nil {
		t.Fatalf("ExecuteTurnSync: %v", err)
	}

	tasks, err := exec.Tasks.ListTasks(ctx, sc)
	if err != nil || len(tasks) != 1 {
		t.Fatalf("expected 1 task, got len=%d err=%v", len(tasks), err)
	}
	taskID := tasks[0].ID

	// Simulate crash AFTER InvokeDurable committed ToolCallSucceeded (with Parts)
	// and BEFORE TaskRunner persisted step 1!
	bgTool, ok, err := exec.Extensions.Lookup(ctx, sc, "bg_emit_part")
	if err != nil || !ok {
		t.Fatalf("lookup bg_emit_part failed: ok=%v err=%v", ok, err)
	}
	preRec, err := extensions.InvokeDurable(ctx, exec.MemStore, nori.ToolCallContext{
		Scope:       sc,
		TaskID:      taskID,
		Step:        1,
		CallID:      "bg_call_1",
		EffectClass: bgTool.EffectClass,
		Now:         exec.Clock.Now(),
	}, bgTool, json.RawMessage(`{}`), false)
	if err != nil {
		t.Fatalf("pre-crash InvokeDurable: %v", err)
	}
	if len(preRec.Parts) != 2 {
		t.Fatalf("expected 2 persisted parts on ToolCallRecord, got %d", len(preRec.Parts))
	}

	// Now run the worker to quiescence: StepLane must recover step 1 from
	// ToolCallRecord WITHOUT re-running bg_emit_part, complete in step 2,
	// and deliver all 3 parts (2 tool-emitted + 1 extracted) to the final
	// assistant message in the conversation!
	if _, err := exec.DrainUntilQuiescent(ctx, 50, exec.LeaseTTL+time.Second, []nori.Scope{sc}); err != nil {
		t.Fatalf("DrainUntilQuiescent: %v", err)
	}

	if ext.CallCount("bg_emit_part") != 1 {
		t.Fatalf("bg_emit_part must not replay after crash recovery; count=%d", ext.CallCount("bg_emit_part"))
	}

	doneTask, err := exec.Tasks.GetTask(ctx, sc, taskID)
	if err != nil {
		t.Fatalf("GetTask: %v", err)
	}
	if doneTask.Status != nori.TaskCompleted || doneTask.Outcome == nil {
		t.Fatalf("expected completed task with outcome, got %+v", doneTask)
	}
	if doneTask.Outcome.Answer != "Completed task." {
		t.Fatalf("expected cleaned outcome answer, got %q", doneTask.Outcome.Answer)
	}
	if len(doneTask.Outcome.Parts) != 3 {
		t.Fatalf("expected 3 parts on TaskOutcome (2 tool + 1 extracted), got %d: %v", len(doneTask.Outcome.Parts), doneTask.Outcome.Parts)
	}

	msgs, err := exec.Conversations.ListMessages(ctx, sc, sc.ConversationID, 0)
	if err != nil {
		t.Fatalf("ListMessages: %v", err)
	}
	lastMsg := msgs[len(msgs)-1]
	if lastMsg.Role != nori.RoleAssistant {
		t.Fatalf("expected final message role=assistant, got %s", lastMsg.Role)
	}
	if len(lastMsg.Parts) != 3 {
		t.Fatalf("expected 3 parts on final assistant message after crash recovery, got %d: %v", len(lastMsg.Parts), lastMsg.Parts)
	}
	if string(lastMsg.Parts[0]) != `{"kind":"bg_part","step":1}` ||
		string(lastMsg.Parts[1]) != `{"kind":"bg_part","step":2}` ||
		string(lastMsg.Parts[2]) != `{"kind":"task_extracted","ok":true}` {
		t.Fatalf("unexpected final assistant message parts: %v", lastMsg.Parts)
	}
}

func TestSim_PostAssistantMessageAndBuiltinSkills(t *testing.T) {
	ctx := context.Background()
	model := &waveBStubModel{
		handler: func(_ nori.ModelTarget, _ nori.ModelRequest) (nori.ModelResponse, error) {
			return nori.ModelResponse{Text: "ok", StopReason: "stop"}, nil
		},
	}

	exec := simhooks.NewDeterministicExecutor(simhooks.ExecutorConfig{
		Seed: 8104,
		Surface: nori.Surface{
			Identity:      "Neutral assistant.",
			ModelResolver: model,
			Formatting: nori.FormattingConfig{
				ExtractParts: extractTestBlockParts,
			},
			BuiltinSkills: []nori.Skill{
				{
					Slug:        "default-brief",
					Name:        "Default Brief",
					Description: "Generic host-supplied built-in skill.",
					Body:        "Original built-in instructions.",
					Enabled:     true,
				},
			},
		},
	})
	defer func() { _ = exec.Close() }()

	sc := nori.Scope{
		NamespaceID:    "ns_waveb",
		AgentID:        "nori",
		ConversationID: "conv_post",
		ActorID:        "alice",
		Audience:       nori.AudiencePrivate,
	}

	// 1. PostAssistantMessage with explicit part + ExtractParts + defensive deep-copy check.
	origPart := json.RawMessage(`{"kind":"brief","score":1}`)
	posted, err := exec.Conversations.PostAssistantMessage(ctx, sc, nori.AudiencePrivate,
		`Morning update. [[PART:{"kind":"brief_detail","ok":true}]]`,
		[]json.RawMessage{origPart},
	)
	if err != nil {
		t.Fatalf("PostAssistantMessage: %v", err)
	}
	// Mutate caller's slice after posting.
	origPart[0] = '!'
	if posted.Text != "Morning update." || len(posted.Parts) != 2 {
		t.Fatalf("posted message mismatch: %+v", posted)
	}
	if string(posted.Parts[0]) != `{"kind":"brief","score":1}` {
		t.Fatalf("defensive copy failed: %s", string(posted.Parts[0]))
	}
	if string(posted.Parts[1]) != `{"kind":"brief_detail","ok":true}` {
		t.Fatalf("extracted part mismatch: %s", string(posted.Parts[1]))
	}

	// Invalid JSON part rejected cleanly.
	if _, err := exec.Conversations.PostAssistantMessage(ctx, sc, nori.AudiencePrivate, "hi", []json.RawMessage{json.RawMessage(`{bad`)}); !errors.Is(err, nori.ErrInvalidID) {
		t.Fatalf("expected ErrInvalidID for invalid json part, got %v", err)
	}

	// Verify message.created SSE event includes parts.
	var foundCreated bool
	if err := exec.MemStore.WithTx(ctx, sc, func(tx store.Tx) error {
		evs, err := tx.ListEventsSince(ctx, sc.ConversationID, 0, 20)
		if err != nil {
			return err
		}
		for _, ev := range evs {
			if ev.Kind == "message.created" {
				foundCreated = true
				var p struct {
					MessageID string            `json:"message_id"`
					Text      string            `json:"text"`
					Parts     []json.RawMessage `json:"parts"`
				}
				if err := json.Unmarshal(ev.Payload, &p); err != nil {
					return err
				}
				if p.MessageID != posted.ID || p.Text != "Morning update." || len(p.Parts) != 2 {
					return fmt.Errorf("unexpected message.created payload: %s", string(ev.Payload))
				}
			}
		}
		return nil
	}); err != nil {
		t.Fatalf("verify message.created: %v", err)
	}
	if !foundCreated {
		t.Fatalf("expected message.created event")
	}

	// 2. Built-in skills lifecycle: List, Get, Save override, Delete protection, Reset.
	listed, err := exec.Skills.List(ctx, sc, false)
	if err != nil {
		t.Fatalf("Skills.List: %v", err)
	}
	if len(listed) != 1 || listed[0].Slug != "default-brief" || !listed[0].Builtin || listed[0].Customized {
		t.Fatalf("unexpected initial builtin skill list: %+v", listed)
	}

	// Delete built-in must return ErrBuiltinProtected.
	if err := exec.Skills.Delete(ctx, sc, "default-brief"); !errors.Is(err, nori.ErrBuiltinProtected) {
		t.Fatalf("Delete builtin: want ErrBuiltinProtected, got %v", err)
	}

	// Save override marks Builtin=true, Customized=true.
	overridden, err := exec.Skills.Save(ctx, sc, nori.Skill{
		Slug:        "default-brief",
		Name:        "Default Brief",
		Description: "Generic host-supplied built-in skill.",
		Body:        "Customized instructions.",
		Enabled:     true,
	})
	if err != nil {
		t.Fatalf("Skills.Save override: %v", err)
	}
	if !overridden.Builtin || !overridden.Customized {
		t.Fatalf("expected Builtin=true, Customized=true, got %+v", overridden)
	}

	got, err := exec.Skills.Get(ctx, sc, "default-brief")
	if err != nil {
		t.Fatalf("Skills.Get overridden: %v", err)
	}
	if got.Body != "Customized instructions." || !got.Builtin || !got.Customized {
		t.Fatalf("Get overridden mismatch: %+v", got)
	}

	// Delete customized built-in still returns ErrBuiltinProtected.
	if err := exec.Skills.Delete(ctx, sc, "default-brief"); !errors.Is(err, nori.ErrBuiltinProtected) {
		t.Fatalf("Delete customized builtin: want ErrBuiltinProtected, got %v", err)
	}

	// Reset restores default body and Customized=false.
	resetSkill, err := exec.Skills.Reset(ctx, sc, "default-brief")
	if err != nil {
		t.Fatalf("Skills.Reset: %v", err)
	}
	if resetSkill.Body != "Original built-in instructions." || !resetSkill.Builtin || resetSkill.Customized {
		t.Fatalf("Reset mismatch: %+v", resetSkill)
	}

	// Custom user skill can be saved, cannot be reset (ErrNotFound), and can be deleted.
	custom, err := exec.Skills.Save(ctx, sc, nori.Skill{
		Slug:    "custom-skill",
		Name:    "Custom",
		Body:    "Custom body",
		Enabled: true,
		Builtin: true, // Attempt to spoof Builtin must be ignored.
	})
	if err != nil {
		t.Fatalf("Save custom: %v", err)
	}
	if custom.Builtin || custom.Customized {
		t.Fatalf("custom skill must have Builtin=false, Customized=false, got %+v", custom)
	}
	if _, err := exec.Skills.Reset(ctx, sc, "custom-skill"); !errors.Is(err, nori.ErrNotFound) {
		t.Fatalf("Reset custom skill: want ErrNotFound, got %v", err)
	}
	if err := exec.Skills.Delete(ctx, sc, "custom-skill"); err != nil {
		t.Fatalf("Delete custom skill: %v", err)
	}
}
