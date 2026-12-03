package sim_test

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"math"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/a-barwick/nori/internal/conversation"
	"github.com/a-barwick/nori/internal/llmguard"
	"github.com/a-barwick/nori/internal/simhooks"
	"github.com/a-barwick/nori/internal/store"
	"github.com/a-barwick/nori/pkg/nori"
)

type waveGModel struct {
	mu      sync.Mutex
	reqs    []nori.ModelRequest
	resolve func(target nori.ModelTarget) (string, nori.RatePolicy)
	handler func(target nori.ModelTarget, req nori.ModelRequest) (nori.ModelResponse, error)
}

func (m *waveGModel) ResolveModel(_ context.Context, target nori.ModelTarget) (nori.ResolvedModel, error) {
	var (
		effort string
		policy nori.RatePolicy
	)
	if m.resolve != nil {
		effort, policy = m.resolve(target)
	}
	return nori.ResolvedModel{
		Client:          &waveGClient{target: target, parent: m},
		Provider:        "local",
		Model:           "sim-wave-g",
		ReasoningEffort: effort,
		BillingSource:   nori.BillingLocal,
		RatePolicy:      policy,
		EndpointURL:     "http://127.0.0.1:11434/v1",
	}, nil
}

func (m *waveGModel) Requests() []nori.ModelRequest {
	m.mu.Lock()
	defer m.mu.Unlock()
	out := make([]nori.ModelRequest, len(m.reqs))
	copy(out, m.reqs)
	return out
}

type waveGClient struct {
	target nori.ModelTarget
	parent *waveGModel
}

func (c *waveGClient) Complete(_ context.Context, req nori.ModelRequest, onDelta func(nori.ModelStreamDelta)) (nori.ModelResponse, error) {
	c.parent.mu.Lock()
	c.parent.reqs = append(c.parent.reqs, req)
	fn := c.parent.handler
	c.parent.mu.Unlock()

	resp, err := fn(c.target, req)
	if err == nil && onDelta != nil && resp.Text != "" && len(resp.ToolCalls) == 0 {
		onDelta(nori.ModelStreamDelta{TextDelta: resp.Text, Done: true})
	}
	if resp.Usage.InputTokens == 0 {
		resp.Usage.InputTokens = 20
		resp.Usage.OutputTokens = 10
		if !resp.Usage.CostKnown {
			resp.Usage.CostKnown = true
		}
	}
	return resp, err
}

type waveGContextProvider struct {
	name string
	fn   func(ctx context.Context, req nori.ContextRequest) (json.RawMessage, error)
}

func (p waveGContextProvider) Name() string { return p.name }

func (p waveGContextProvider) Provide(ctx context.Context, req nori.ContextRequest) (json.RawMessage, error) {
	return p.fn(ctx, req)
}

type waveGBudgetProvider struct {
	calls atomic.Int32
	fn    func(ctx context.Context, scope nori.Scope) float64
}

func (p *waveGBudgetProvider) DefaultTaskBudget(ctx context.Context, scope nori.Scope) float64 {
	p.calls.Add(1)
	return p.fn(ctx, scope)
}

func TestSim_WaveG_ReasoningEffortPropagationAndDuplicateStormFingerprint(t *testing.T) {
	ctx := context.Background()

	model := &waveGModel{
		resolve: func(target nori.ModelTarget) (string, nori.RatePolicy) {
			if target.Scope == nori.ScopeTask {
				return "high", nori.RatePolicy{}
			}
			return "low", nori.RatePolicy{}
		},
		handler: func(target nori.ModelTarget, req nori.ModelRequest) (nori.ModelResponse, error) {
			if target.Scope == nori.ScopeOuter {
				return nori.ModelResponse{
					Text: "Starting task now.",
					ToolCalls: []nori.ModelToolCall{{
						ID:        "tc_waveg_disp",
						Name:      "dispatch",
						Arguments: json.RawMessage(`{"title":"Check details","request":"Inspect report carefully"}`),
					}},
				}, nil
			}
			return nori.ModelResponse{
				ToolCalls: []nori.ModelToolCall{{
					ID:        "tc_waveg_done",
					Name:      "complete",
					Arguments: json.RawMessage(`{"title":"Check details","answer":"All checks passed."}`),
				}},
			}, nil
		},
	}

	exec := simhooks.NewDeterministicExecutor(simhooks.ExecutorConfig{
		Seed: 9701,
		Surface: nori.Surface{
			Identity:      "Neutral assistant.",
			ModelResolver: model,
		},
	})
	defer func() { _ = exec.Close() }()

	sc := nori.Scope{
		NamespaceID:    "ns_waveg_effort",
		AgentID:        "nori",
		ConversationID: "conv_effort",
		ActorID:        "alice",
		ActorName:      "Alice",
		Audience:       nori.AudiencePrivate,
	}

	if _, err := exec.Conversations.EnqueueInput(ctx, sc, nori.AudiencePrivate, nori.Input{
		ID:        "in_effort_1",
		Text:      "Please run a deep check.",
		CreatedAt: exec.Clock.Now(),
	}); err != nil {
		t.Fatalf("EnqueueInput: %v", err)
	}
	if _, err := exec.DrainUntilQuiescent(ctx, 20, time.Second, []nori.Scope{sc}); err != nil {
		t.Fatalf("DrainUntilQuiescent: %v", err)
	}

	reqs := model.Requests()
	if len(reqs) < 2 {
		t.Fatalf("expected at least 2 model requests (outer + task), got %d", len(reqs))
	}
	var sawOuterLow, sawTaskHigh bool
	for _, r := range reqs {
		if r.Scope == nori.ScopeOuter && r.ReasoningEffort == "low" {
			sawOuterLow = true
		}
		if r.Scope == nori.ScopeTask && r.ReasoningEffort == "high" {
			sawTaskHigh = true
		}
	}
	if !sawOuterLow || !sawTaskHigh {
		t.Fatalf("reasoning effort propagation mismatch: sawOuterLow=%v sawTaskHigh=%v reqs=%+v", sawOuterLow, sawTaskHigh, reqs)
	}

	// Verify duplicate-storm fingerprinting distinguishes ReasoningEffort and never overwrites explicit req.ReasoningEffort.
	now := time.Date(2026, 12, 3, 12, 0, 0, 0, time.UTC)
	guard := llmguard.New(llmguard.Config{
		Now:             func() time.Time { return now },
		DuplicateWindow: 5 * time.Minute,
		DuplicateMax:    2,
	})
	var seenEfforts []string
	stubClient := &waveGStubClient{
		fn: func(_ context.Context, req nori.ModelRequest) (nori.ModelResponse, error) {
			seenEfforts = append(seenEfforts, req.ReasoningEffort)
			return nori.ModelResponse{Text: "ok"}, nil
		},
	}
	baseReq := nori.ModelRequest{
		Scope:    nori.ScopeOuter,
		Model:    "sim-model",
		Messages: []nori.ChatMessage{{Role: nori.RoleUser, Content: "identical prompt"}},
	}
	resolvedLow := nori.ResolvedModel{
		Client:          stubClient,
		Provider:        "local",
		Model:           "sim-model",
		ReasoningEffort: "low",
		BillingSource:   nori.BillingLocal,
		EndpointURL:     "http://127.0.0.1:11434/v1",
	}
	resolvedHigh := resolvedLow
	resolvedHigh.ReasoningEffort = "high"

	for i := 0; i < 2; i++ {
		if _, err := guard.Execute(ctx, sc, resolvedLow, baseReq, nil, nil); err != nil {
			t.Fatalf("low effort call %d failed: %v", i+1, err)
		}
	}
	if _, err := guard.Execute(ctx, sc, resolvedLow, baseReq, nil, nil); !errors.Is(err, nori.ErrDuplicateStorm) {
		t.Fatalf("3rd low effort call: got err=%v, want ErrDuplicateStorm", err)
	}
	// Same prompt with ReasoningEffort="high" must NOT collide with "low".
	if _, err := guard.Execute(ctx, sc, resolvedHigh, baseReq, nil, nil); err != nil {
		t.Fatalf("high effort call must not collide with low effort fingerprint: %v", err)
	}
	// Explicit req.ReasoningEffort must take precedence over resolved.ReasoningEffort.
	explicitReq := baseReq
	explicitReq.ReasoningEffort = "minimal"
	if _, err := guard.Execute(ctx, sc, resolvedHigh, explicitReq, nil, nil); err != nil {
		t.Fatalf("explicit reasoning effort call failed: %v", err)
	}
	wantEfforts := []string{"low", "low", "high", "minimal"}
	if len(seenEfforts) != len(wantEfforts) {
		t.Fatalf("seenEfforts = %v, want %v", seenEfforts, wantEfforts)
	}
	for i := range wantEfforts {
		if seenEfforts[i] != wantEfforts[i] {
			t.Fatalf("seenEfforts[%d] = %q, want %q (all=%v)", i, seenEfforts[i], wantEfforts[i], seenEfforts)
		}
	}
}

type waveGStubClient struct {
	fn func(ctx context.Context, req nori.ModelRequest) (nori.ModelResponse, error)
}

func (c *waveGStubClient) Complete(ctx context.Context, req nori.ModelRequest, _ func(nori.ModelStreamDelta)) (nori.ModelResponse, error) {
	return c.fn(ctx, req)
}

func TestSim_WaveG_TaskRunnerAdvisoryContextSortedAndFailOpen(t *testing.T) {
	ctx := context.Background()

	runOnce := func(seed uint64) (string, time.Duration) {
		var sawSlowCancelled atomic.Bool
		model := &waveGModel{
			handler: func(target nori.ModelTarget, _ nori.ModelRequest) (nori.ModelResponse, error) {
				if target.Scope != nori.ScopeTask {
					return nori.ModelResponse{Text: "ok"}, nil
				}
				return nori.ModelResponse{
					ToolCalls: []nori.ModelToolCall{{
						ID:        "tc_adv_done",
						Name:      "complete",
						Arguments: json.RawMessage(`{"title":"Advisory check","answer":"Done."}`),
					}},
				}, nil
			},
		}

		providers := []nori.ContextProvider{
			waveGContextProvider{
				name: "zeta_ctx",
				fn: func(_ context.Context, req nori.ContextRequest) (json.RawMessage, error) {
					return json.RawMessage(`{"z":2,"a":1,"scope_ns":"` + req.Scope.NamespaceID + `"}`), nil
				},
			},
			waveGContextProvider{
				name: "alpha_ctx",
				fn: func(_ context.Context, _ nori.ContextRequest) (json.RawMessage, error) {
					return json.RawMessage(`{"timezone":"America/Chicago","locale":"en-US"}`), nil
				},
			},
			waveGContextProvider{
				name: "slow_ctx",
				fn: func(pCtx context.Context, _ nori.ContextRequest) (json.RawMessage, error) {
					select {
					case <-pCtx.Done():
						sawSlowCancelled.Store(true)
						return nil, pCtx.Err()
					case <-time.After(3 * time.Second):
						return json.RawMessage(`{"late":true}`), nil
					}
				},
			},
			waveGContextProvider{
				name: "err_ctx",
				fn: func(_ context.Context, _ nori.ContextRequest) (json.RawMessage, error) {
					return nil, errors.New("provider failure")
				},
			},
			waveGContextProvider{
				name: "panic_ctx",
				fn: func(_ context.Context, _ nori.ContextRequest) (json.RawMessage, error) {
					panic("provider exploded")
				},
			},
			waveGContextProvider{
				name: "invalid_json_ctx",
				fn: func(_ context.Context, _ nori.ContextRequest) (json.RawMessage, error) {
					return json.RawMessage(`{broken-json`), nil
				},
			},
		}

		exec := simhooks.NewDeterministicExecutor(simhooks.ExecutorConfig{
			Seed:           seed,
			ContextTimeout: 40 * time.Millisecond,
			Surface: nori.Surface{
				Identity:         "Neutral assistant.",
				ModelResolver:    model,
				ContextProviders: providers,
			},
		})
		defer func() { _ = exec.Close() }()

		sc := nori.Scope{
			NamespaceID:    "ns_waveg_adv",
			AgentID:        "nori",
			ConversationID: "conv_adv",
			ActorID:        "alice",
			ActorName:      "Alice",
			Audience:       nori.AudiencePrivate,
		}

		if err := exec.FaultStore.WithTx(ctx, sc, func(tx store.Tx) error {
			_, err := exec.Tasks.Dispatch(ctx, tx, sc, nori.AudiencePrivate, nori.Turn{
				ID:             "turn_adv_1",
				ConversationID: sc.ConversationID,
				ActorID:        sc.ActorID,
				ActorName:      sc.ActorName,
			}, conversation.DispatchArgs{
				Title:   "Advisory check",
				Request: "Check advisory context",
			})
			return err
		}); err != nil {
			t.Fatalf("Dispatch: %v", err)
		}

		start := time.Now()
		didWork, err := exec.StepOnce(ctx)
		elapsed := time.Since(start)
		if err != nil || !didWork {
			t.Fatalf("StepOnce: didWork=%v err=%v", didWork, err)
		}

		reqs := model.Requests()
		if len(reqs) != 1 || len(reqs[0].Messages) < 2 {
			t.Fatalf("expected 1 task request with >= 2 messages, got %+v", reqs)
		}
		if !sawSlowCancelled.Load() {
			// Give the goroutine a brief moment to observe context cancellation after timeout.
			time.Sleep(15 * time.Millisecond)
		}
		return reqs[0].Messages[1].Content, elapsed
	}

	dyn1, elapsed := runOnce(9702)
	dyn2, _ := runOnce(9702)

	if elapsed > 500*time.Millisecond {
		t.Fatalf("slow ContextProvider stalled TaskRunner step for %s (ContextTimeout=40ms)", elapsed)
	}
	if dyn1 != dyn2 {
		t.Fatalf("TaskRunner dynamic context was not deterministic across identical seeds:\n--- run1 ---\n%s\n--- run2 ---\n%s", dyn1, dyn2)
	}

	alphaLine := `- alpha_ctx: {"locale":"en-US","timezone":"America/Chicago"}`
	zetaLine := `- zeta_ctx: {"a":1,"scope_ns":"ns_waveg_adv","z":2}`
	idxHeader := strings.Index(dyn1, "## Advisory Context")
	idxAlpha := strings.Index(dyn1, alphaLine)
	idxZeta := strings.Index(dyn1, zetaLine)
	if idxHeader < 0 || idxAlpha < 0 || idxZeta < 0 {
		t.Fatalf("missing expected Advisory Context lines in task dynamic prompt:\n%s", dyn1)
	}
	if !(idxHeader < idxAlpha && idxAlpha < idxZeta) {
		t.Fatalf("Advisory Context keys not deterministically sorted:\n%s", dyn1)
	}
	for _, forbidden := range []string{"slow_ctx", "err_ctx", "panic_ctx", "invalid_json_ctx"} {
		if strings.Contains(dyn1, forbidden) {
			t.Fatalf("failed/slow/invalid provider %q leaked into task prompt:\n%s", forbidden, dyn1)
		}
	}
}

func TestSim_WaveG_TaskBudgetProviderDefaultAndEdgeCases(t *testing.T) {
	ctx := context.Background()

	// 1. Provider default applies when BudgetUSD <= 0, enforces budget_exhausted, and is bypassed when explicit BudgetUSD > 0.
	t.Run("DefaultAndOverrideAndEnforcement", func(t *testing.T) {
		budgetProv := &waveGBudgetProvider{
			fn: func(_ context.Context, _ nori.Scope) float64 {
				return 0.05
			},
		}
		var taskSteps int
		model := &waveGModel{
			handler: func(target nori.ModelTarget, _ nori.ModelRequest) (nori.ModelResponse, error) {
				if target.Scope == nori.ScopeOuter {
					return nori.ModelResponse{
						Text: "On it.",
						ToolCalls: []nori.ModelToolCall{{
							ID:        "tc_disp_default_budget",
							Name:      "dispatch",
							Arguments: json.RawMessage(`{"title":"Budgeted work","request":"Run expensive steps"}`),
						}},
					}, nil
				}
				taskSteps++
				return nori.ModelResponse{
					Text: "",
					Usage: nori.ModelUsage{
						InputTokens:  100,
						OutputTokens: 50,
						CostUSD:      0.06,
						CostKnown:    true,
					},
				}, nil
			},
		}

		exec := simhooks.NewDeterministicExecutor(simhooks.ExecutorConfig{
			Seed: 9703,
			Surface: nori.Surface{
				Identity:           "Neutral assistant.",
				ModelResolver:      model,
				TaskBudgetProvider: budgetProv,
			},
		})
		defer func() { _ = exec.Close() }()

		sc := nori.Scope{
			NamespaceID:    "ns_waveg_budget",
			AgentID:        "nori",
			ConversationID: "conv_budget",
			ActorID:        "alice",
			ActorName:      "Alice",
			Audience:       nori.AudiencePrivate,
		}

		turn, err := exec.Conversations.ExecuteTurnSync(ctx, sc, nori.AudiencePrivate, nori.Input{
			ID:        "in_budget_1",
			Text:      "Start budgeted work.",
			CreatedAt: exec.Clock.Now(),
		}, exec.WorkerID)
		if err != nil {
			t.Fatalf("ExecuteTurnSync: %v", err)
		}
		if len(turn.Commands) != 1 || turn.Commands[0].Kind != nori.CmdDispatch {
			t.Fatalf("expected 1 dispatch command, got %+v", turn.Commands)
		}
		defaultTaskID := turn.Commands[0].TaskID

		tr, err := exec.Tasks.GetTask(ctx, sc, defaultTaskID)
		if err != nil {
			t.Fatalf("GetTask: %v", err)
		}
		if tr.BudgetUSD != 0.05 {
			t.Fatalf("tr.BudgetUSD = %v, want 0.05 from TaskBudgetProvider", tr.BudgetUSD)
		}
		if got := budgetProv.calls.Load(); got != 1 {
			t.Fatalf("TaskBudgetProvider calls = %d, want 1", got)
		}

		// Explicit positive BudgetUSD must NOT invoke TaskBudgetProvider.
		var explicitTask nori.TaskRun
		if err := exec.FaultStore.WithTx(ctx, sc, func(tx store.Tx) error {
			var dErr error
			explicitTask, dErr = exec.Tasks.Dispatch(ctx, tx, sc, nori.AudiencePrivate, nori.Turn{
				ID:             "turn_explicit",
				ConversationID: sc.ConversationID,
				ActorID:        sc.ActorID,
			}, conversation.DispatchArgs{
				Title:     "Explicit budget",
				Request:   "Do explicit work",
				BudgetUSD: 1.25,
			})
			return dErr
		}); err != nil {
			t.Fatalf("explicit Dispatch: %v", err)
		}
		if explicitTask.BudgetUSD != 1.25 {
			t.Fatalf("explicitTask.BudgetUSD = %v, want 1.25", explicitTask.BudgetUSD)
		}
		if got := budgetProv.calls.Load(); got != 1 {
			t.Fatalf("TaskBudgetProvider should not be called for explicit positive budget; calls = %d", got)
		}

		// Step defaultTaskID twice: step 1 spends 0.06 (>= 0.05), step 2 halts as TaskPartial budget_exhausted.
		for i := 0; i < 6; i++ {
			didWork, sErr := exec.StepOnce(ctx)
			if sErr != nil {
				t.Fatalf("StepOnce %d: %v", i, sErr)
			}
			if !didWork {
				break
			}
			cur, gErr := exec.Tasks.GetTask(ctx, sc, defaultTaskID)
			if gErr == nil && cur.Status == nori.TaskPartial {
				break
			}
		}
		after, err := exec.Tasks.GetTask(ctx, sc, defaultTaskID)
		if err != nil {
			t.Fatalf("GetTask after steps: %v", err)
		}
		if after.Status != nori.TaskPartial || after.Outcome == nil || after.Outcome.IncompleteReason != "budget_exhausted" {
			t.Fatalf("expected TaskPartial/budget_exhausted under provider budget, got status=%s outcome=%+v", after.Status, after.Outcome)
		}
	})

	// 2. Fail-open to 0 on invalid/negative/NaN/Inf/panic/timeout provider responses.
	cases := []struct {
		name string
		fn   func(ctx context.Context, scope nori.Scope) float64
	}{
		{name: "zero", fn: func(context.Context, nori.Scope) float64 { return 0 }},
		{name: "negative", fn: func(context.Context, nori.Scope) float64 { return -2.5 }},
		{name: "nan", fn: func(context.Context, nori.Scope) float64 { return math.NaN() }},
		{name: "pos_inf", fn: func(context.Context, nori.Scope) float64 { return math.Inf(1) }},
		{name: "neg_inf", fn: func(context.Context, nori.Scope) float64 { return math.Inf(-1) }},
		{name: "panic", fn: func(context.Context, nori.Scope) float64 { panic("budget provider panic") }},
		{name: "timeout", fn: func(pCtx context.Context, _ nori.Scope) float64 {
			select {
			case <-pCtx.Done():
				return 9.99
			case <-time.After(3 * time.Second):
				return 9.99
			}
		}},
	}
	for idx, tc := range cases {
		t.Run("FailOpen_"+tc.name, func(t *testing.T) {
			exec := simhooks.NewDeterministicExecutor(simhooks.ExecutorConfig{
				Seed:           uint64(9710 + idx),
				ContextTimeout: 30 * time.Millisecond,
				Surface: nori.Surface{
					Identity:           "Neutral assistant.",
					TaskBudgetProvider: &waveGBudgetProvider{fn: tc.fn},
				},
			})
			defer func() { _ = exec.Close() }()

			sc := nori.Scope{
				NamespaceID:    "ns_waveg_budget_edge",
				AgentID:        "nori",
				ConversationID: "conv_edge_" + tc.name,
				ActorID:        "alice",
				Audience:       nori.AudiencePrivate,
			}

			start := time.Now()
			var tr nori.TaskRun
			err := exec.FaultStore.WithTx(ctx, sc, func(tx store.Tx) error {
				var dErr error
				tr, dErr = exec.Tasks.Dispatch(ctx, tx, sc, nori.AudiencePrivate, nori.Turn{
					ID:             "turn_" + tc.name,
					ConversationID: sc.ConversationID,
					ActorID:        sc.ActorID,
				}, conversation.DispatchArgs{
					Title:   "Edge case",
					Request: "Test edge case " + tc.name,
				})
				return dErr
			})
			elapsed := time.Since(start)
			if err != nil {
				t.Fatalf("Dispatch(%s): %v", tc.name, err)
			}
			if tr.BudgetUSD != 0 {
				t.Fatalf("Dispatch(%s): tr.BudgetUSD = %v, want 0", tc.name, tr.BudgetUSD)
			}
			if elapsed > 400*time.Millisecond {
				t.Fatalf("Dispatch(%s) stalled for %s (timeout=30ms)", tc.name, elapsed)
			}
		})
	}
}

func TestSim_WaveG_ResetNamespaceDataPreservesUsageAndQuota(t *testing.T) {
	ctx := context.Background()

	model := &waveGModel{
		resolve: func(_ nori.ModelTarget) (string, nori.RatePolicy) {
			return "", nori.RatePolicy{
				MaxCalls:       2,
				WindowDuration: 24 * time.Hour,
			}
		},
		handler: func(_ nori.ModelTarget, _ nori.ModelRequest) (nori.ModelResponse, error) {
			return nori.ModelResponse{
				Text: "Recorded response.",
				Usage: nori.ModelUsage{
					Provider:      "local",
					Model:         "sim-wave-g",
					BillingSource: nori.BillingLocal,
					InputTokens:   50,
					OutputTokens:  25,
					CostUSD:       0.12,
					CostKnown:     true,
				},
			}, nil
		},
	}

	exec := simhooks.NewDeterministicExecutor(simhooks.ExecutorConfig{
		Seed: 9720,
		Surface: nori.Surface{
			Identity:      "Neutral assistant.",
			ModelResolver: model,
		},
	})
	defer func() { _ = exec.Close() }()

	now := exec.Clock.Now()
	scopeA := nori.Scope{
		NamespaceID:    "ns_waveg_reset_a",
		AgentID:        "nori",
		ConversationID: "conv_a",
		ActorID:        "alice",
		ActorName:      "Alice",
		Audience:       nori.AudiencePrivate,
	}
	scopeAHelper := nori.Scope{
		NamespaceID: "ns_waveg_reset_a",
		AgentID:     "helper",
		ActorID:     "alice",
		Audience:    nori.AudiencePrivate,
	}
	scopeB := nori.Scope{
		NamespaceID:    "ns_waveg_reset_b",
		AgentID:        "nori",
		ConversationID: "conv_b",
		ActorID:        "bob",
		ActorName:      "Bob",
		Audience:       nori.AudiencePrivate,
	}

	// Execute 2 turns in ns_a (hits MaxCalls=2 quota bucket) and 1 turn in ns_b.
	for i := 1; i <= 2; i++ {
		if _, err := exec.Conversations.ExecuteTurnSync(ctx, scopeA, nori.AudiencePrivate, nori.Input{
			ID:        fmt.Sprintf("in_a_%d", i),
			Text:      fmt.Sprintf("hello %d", i),
			CreatedAt: now,
		}, exec.WorkerID); err != nil {
			t.Fatalf("scopeA turn %d: %v", i, err)
		}
	}
	if _, err := exec.Conversations.ExecuteTurnSync(ctx, scopeB, nori.AudiencePrivate, nori.Input{
		ID:        "in_b_1",
		Text:      "hello bob",
		CreatedAt: now,
	}, exec.WorkerID); err != nil {
		t.Fatalf("scopeB turn 1: %v", err)
	}

	// Seed memories, tasks, leases, wakes, outbox, events, and an unsettled quota reservation across agents in ns_a.
	if err := exec.FaultStore.WithTx(ctx, scopeAHelper, func(tx store.Tx) error {
		if _, err := tx.PutRecord(ctx, store.Record{
			Kind:          store.KindCoreMemory,
			Key:           "mem_helper_1",
			Visibility:    nori.VisibilityAgentShared,
			SourceActorID: scopeAHelper.ActorID,
			Payload:       json.RawMessage(`{"content":"helper memory"}`),
			CreatedAt:     now,
			UpdatedAt:     now,
		}, store.PutRecordOpts{CreateOnly: true}); err != nil {
			return err
		}
		if _, err := tx.AcquireLease(ctx, nori.TaskLane("task_helper_1"), "w1", now, time.Minute); err != nil {
			return err
		}
		if err := tx.ScheduleWake(ctx, nori.TaskLane("task_helper_1"), now, now, "reset_test"); err != nil {
			return err
		}
		if err := tx.EnqueueOutbox(ctx, nori.OutboxEvent{
			ID:          "ob_helper_1",
			Kind:        "task.completed",
			Payload:     json.RawMessage(`{"ok":true}`),
			AvailableAt: now,
			CreatedAt:   now,
		}); err != nil {
			return err
		}
		if _, err := tx.ReserveQuota(ctx, nori.QuotaRequest{
			NamespaceID:    scopeAHelper.NamespaceID,
			AgentID:        scopeAHelper.AgentID,
			WindowBucket:   "custom_bucket_1",
			ReservationID:  "res_unsettled_1",
			EstimatedUSD:   0.25,
			MaxUSD:         1.00,
			EstimatedCalls: 1,
			MaxCalls:       5,
		}, now); err != nil {
			return err
		}
		return nil
	}); err != nil {
		t.Fatalf("seed scopeAHelper: %v", err)
	}

	// Non-admin and invalid scope checks.
	if err := exec.FaultStore.ResetNamespaceData(ctx, scopeA); !errors.Is(err, nori.ErrUnauthorized) {
		t.Fatalf("non-admin ResetNamespaceData: got %v, want ErrUnauthorized", err)
	}
	if err := exec.FaultStore.ResetNamespaceData(ctx, nori.Scope{NamespaceID: scopeA.NamespaceID, IsAdmin: true}); !errors.Is(err, nori.ErrMissingScope) {
		t.Fatalf("missing AgentID ResetNamespaceData: got %v, want ErrMissingScope", err)
	}

	// Admin ResetNamespaceData on ns_a.
	adminA := scopeA
	adminA.IsAdmin = true
	if err := exec.FaultStore.ResetNamespaceData(ctx, adminA); err != nil {
		t.Fatalf("admin ResetNamespaceData: %v", err)
	}

	// Verify all records, leases, wakes, outbox, and events are wiped across ALL agents in ns_a,
	// while usage ledger, quota buckets, and quota reservations remain strictly intact.
	for _, sc := range []nori.Scope{scopeA, scopeAHelper} {
		if err := exec.FaultStore.WithTx(ctx, sc, func(tx store.Tx) error {
			if recs, err := tx.ListRecords(ctx, store.ListRecordsOpts{}); err != nil || len(recs) != 0 {
				return fmt.Errorf("agent %s records remain: len=%d err=%v", sc.AgentID, len(recs), err)
			}
			if leases, err := tx.ListActiveLeases(ctx, now); err != nil || len(leases) != 0 {
				return fmt.Errorf("agent %s leases remain: len=%d err=%v", sc.AgentID, len(leases), err)
			}
			if wakes, err := tx.ListDueWakes(ctx, now.Add(time.Hour)); err != nil || len(wakes) != 0 {
				return fmt.Errorf("agent %s wakes remain: len=%d err=%v", sc.AgentID, len(wakes), err)
			}
			if ob, err := tx.ListOutbox(ctx, true); err != nil || len(ob) != 0 {
				return fmt.Errorf("agent %s outbox remains: len=%d err=%v", sc.AgentID, len(ob), err)
			}
			if evs, err := tx.ListEventsSince(ctx, "", 0, 50); err != nil || len(evs) != 0 {
				return fmt.Errorf("agent %s events remain: len=%d err=%v", sc.AgentID, len(evs), err)
			}
			return nil
		}); err != nil {
			t.Fatalf("post-reset wipe check: %v", err)
		}
	}

	// Verify usage ledger & quota bucket + reservation are strictly preserved in ns_a!
	if err := exec.FaultStore.WithTx(ctx, scopeA, func(tx store.Tx) error {
		usageRows, err := tx.ListUsage(ctx, now.Add(-time.Hour), 50)
		if err != nil {
			return err
		}
		if len(usageRows) != 2 {
			return fmt.Errorf("expected 2 preserved usage rows, got %d", len(usageRows))
		}
		sum, err := tx.SummarizeUsage(ctx, now.Add(-time.Hour))
		if err != nil {
			return err
		}
		if sum.TotalCalls != 2 || sum.TotalInputTokens != 100 || sum.TotalOutputTokens != 50 {
			return fmt.Errorf("preserved usage summary mismatch: %+v", sum)
		}
		qb, err := tx.GetQuotaBucket(ctx, "custom_bucket_1")
		if err != nil {
			return fmt.Errorf("GetQuotaBucket(custom_bucket_1): %w", err)
		}
		if qb.CallCount != 1 || math.Abs(qb.ReservedUSD-0.25) > 1e-9 {
			return fmt.Errorf("preserved quota bucket mismatch: %+v", qb)
		}
		return nil
	}); err != nil {
		t.Fatalf("preserved spend-rail verification failed: %v", err)
	}

	// Settling pre-reset reservation under its owning agent must still succeed (proving nori_quota_reservations was preserved).
	if err := exec.FaultStore.WithTx(ctx, scopeAHelper, func(tx store.Tx) error {
		if err := tx.SettleQuota(ctx, nori.QuotaSettlement{
			ReservationID: "res_unsettled_1",
			NamespaceID:   scopeA.NamespaceID,
			AgentID:       scopeAHelper.AgentID,
			WindowBucket:  "custom_bucket_1",
			ActualUSD:     0.20,
			ActualTokens:  30,
			Success:       true,
		}, now); err != nil {
			return fmt.Errorf("SettleQuota on pre-reset reservation: %w", err)
		}
		qbAfter, err := tx.GetQuotaBucket(ctx, "custom_bucket_1")
		if err != nil {
			return err
		}
		if qbAfter.ReservedUSD != 0 || math.Abs(qbAfter.SettledUSD-0.20) > 1e-9 {
			return fmt.Errorf("post-settle quota bucket mismatch: %+v", qbAfter)
		}
		return nil
	}); err != nil {
		t.Fatalf("preserved reservation settle failed: %v", err)
	}

	callsBefore := len(model.Requests())
	// Attempting a 3rd turn in ns_a after reset MUST still settle as TurnFailed (quota exceeded) because MaxCalls=2 was preserved!
	postResetTurn, err := exec.Conversations.ExecuteTurnSync(ctx, scopeA, nori.AudiencePrivate, nori.Input{
		ID:        "in_a_post_reset",
		Text:      "trying to bypass quota after reset",
		CreatedAt: now,
	}, exec.WorkerID)
	if err != nil {
		t.Fatalf("post-reset 3rd turn ExecuteTurnSync error: %v", err)
	}
	if postResetTurn.Status != nori.TurnFailed || postResetTurn.Error == nil || postResetTurn.Error.Code != "quota_exceeded" {
		t.Fatalf("post-reset 3rd turn must fail on preserved quota bucket, got status=%s err=%+v", postResetTurn.Status, postResetTurn.Error)
	}
	if len(model.Requests()) != callsBefore {
		t.Fatalf("model was invoked despite preserved quota limit: before=%d after=%d", callsBefore, len(model.Requests()))
	}

	// Verify ns_b is completely untouched.
	msgsB, err := exec.Conversations.ListMessages(ctx, scopeB, scopeB.ConversationID, 0)
	if err != nil || len(msgsB) != 2 {
		t.Fatalf("ns_b messages should remain intact (len=2), got err=%v msgs=%+v", err, msgsB)
	}
}
