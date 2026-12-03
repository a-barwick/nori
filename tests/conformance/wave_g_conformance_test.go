package conformance_test

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"math"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/a-barwick/nori/internal/llmguard"
	"github.com/a-barwick/nori/internal/store"
	"github.com/a-barwick/nori/internal/store/memstore"
	"github.com/a-barwick/nori/internal/store/postgres"
	"github.com/a-barwick/nori/pkg/nori"
	"github.com/a-barwick/nori/pkg/runtime"
)

type confWaveGResolver struct {
	mu      sync.Mutex
	reqs    []nori.ModelRequest
	resolve func(target nori.ModelTarget) (string, nori.RatePolicy)
	handler func(target nori.ModelTarget, req nori.ModelRequest) (nori.ModelResponse, error)
}

func (r *confWaveGResolver) ResolveModel(_ context.Context, target nori.ModelTarget) (nori.ResolvedModel, error) {
	var (
		effort string
		policy nori.RatePolicy
	)
	if r.resolve != nil {
		effort, policy = r.resolve(target)
	}
	return nori.ResolvedModel{
		Client:          &confWaveGClient{target: target, parent: r},
		Provider:        "local",
		Model:           "conf-wave-g",
		ReasoningEffort: effort,
		BillingSource:   nori.BillingLocal,
		RatePolicy:      policy,
		EndpointURL:     "http://127.0.0.1:11434/v1",
	}, nil
}

func (r *confWaveGResolver) Requests() []nori.ModelRequest {
	r.mu.Lock()
	defer r.mu.Unlock()
	out := make([]nori.ModelRequest, len(r.reqs))
	copy(out, r.reqs)
	return out
}

type confWaveGClient struct {
	target nori.ModelTarget
	parent *confWaveGResolver
}

func (c *confWaveGClient) Complete(_ context.Context, req nori.ModelRequest, onDelta func(nori.ModelStreamDelta)) (nori.ModelResponse, error) {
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

type confWaveGContextProvider struct {
	name string
	fn   func(ctx context.Context, req nori.ContextRequest) (json.RawMessage, error)
}

func (p confWaveGContextProvider) Name() string { return p.name }

func (p confWaveGContextProvider) Provide(ctx context.Context, req nori.ContextRequest) (json.RawMessage, error) {
	return p.fn(ctx, req)
}

type confWaveGBudgetProvider struct {
	calls atomic.Int32
	fn    func(ctx context.Context, scope nori.Scope) float64
}

func (p *confWaveGBudgetProvider) DefaultTaskBudget(ctx context.Context, scope nori.Scope) float64 {
	p.calls.Add(1)
	return p.fn(ctx, scope)
}

func TestWaveG_LLMGuardReasoningEffortConformance(t *testing.T) {
	ctx := context.Background()
	now := time.Date(2026, 12, 3, 14, 0, 0, 0, time.UTC)

	var (
		mu              sync.Mutex
		wireBodies      []map[string]any
		receivedEfforts []string
	)
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		var body map[string]any
		if err := json.NewDecoder(r.Body).Decode(&body); err != nil {
			http.Error(w, err.Error(), http.StatusBadRequest)
			return
		}
		mu.Lock()
		wireBodies = append(wireBodies, body)
		if eff, ok := body["reasoning_effort"].(string); ok {
			receivedEfforts = append(receivedEfforts, eff)
		} else {
			receivedEfforts = append(receivedEfforts, "")
		}
		mu.Unlock()

		w.Header().Set("Content-Type", "application/json")
		_, _ = w.Write([]byte(`{
			"id": "chatcmpl-waveg",
			"object": "chat.completion",
			"choices": [{"index": 0, "message": {"role": "assistant", "content": "ok"}, "finish_reason": "stop"}],
			"usage": {"prompt_tokens": 12, "completion_tokens": 4}
		}`))
	}))
	defer srv.Close()

	guard := llmguard.New(llmguard.Config{
		Now:             func() time.Time { return now },
		DuplicateWindow: 5 * time.Minute,
		DuplicateMax:    2,
	})
	client := llmguard.NewOpenAICompatClient(srv.URL+"/v1", "", "test-model", nori.BillingLocal, srv.Client())
	scope := nori.Scope{NamespaceID: "ns_conf_effort", AgentID: "nori"}

	baseReq := nori.ModelRequest{
		Scope:    nori.ScopeOuter,
		Model:    "test-model",
		Messages: []nori.ChatMessage{{Role: nori.RoleUser, Content: "same prompt"}},
	}

	// 1. Empty effort omits reasoning_effort on the wire.
	resolvedEmpty := nori.ResolvedModel{
		Client:        client,
		Provider:      "local",
		Model:         "test-model",
		BillingSource: nori.BillingLocal,
		EndpointURL:   srv.URL + "/v1",
	}
	if _, err := guard.Execute(ctx, scope, resolvedEmpty, baseReq, nil, nil); err != nil {
		t.Fatalf("empty effort Execute: %v", err)
	}

	// 2. ResolvedModel.ReasoningEffort propagates to ModelRequest and wire payload, and separates duplicate fingerprints.
	resolvedMedium := resolvedEmpty
	resolvedMedium.ReasoningEffort = "medium"
	for i := 0; i < 2; i++ {
		if _, err := guard.Execute(ctx, scope, resolvedMedium, baseReq, nil, nil); err != nil {
			t.Fatalf("medium effort Execute #%d: %v", i+1, err)
		}
	}
	if _, err := guard.Execute(ctx, scope, resolvedMedium, baseReq, nil, nil); !errors.Is(err, nori.ErrDuplicateStorm) {
		t.Fatalf("3rd medium effort Execute: got %v, want ErrDuplicateStorm", err)
	}

	// 3. Different reasoning effort ("high") does NOT collide with "medium" duplicate storm bucket.
	resolvedHigh := resolvedEmpty
	resolvedHigh.ReasoningEffort = "high"
	if _, err := guard.Execute(ctx, scope, resolvedHigh, baseReq, nil, nil); err != nil {
		t.Fatalf("high effort Execute must not collide with medium: %v", err)
	}

	// 4. Explicit req.ReasoningEffort overrides resolved.ReasoningEffort.
	explicitReq := baseReq
	explicitReq.ReasoningEffort = "low"
	if _, err := guard.Execute(ctx, scope, resolvedHigh, explicitReq, nil, nil); err != nil {
		t.Fatalf("explicit low effort Execute: %v", err)
	}

	mu.Lock()
	defer mu.Unlock()
	if _, hasField := wireBodies[0]["reasoning_effort"]; hasField {
		t.Fatalf("empty ReasoningEffort should omit reasoning_effort field, got %+v", wireBodies[0])
	}
	want := []string{"", "medium", "medium", "high", "low"}
	if len(receivedEfforts) != len(want) {
		t.Fatalf("receivedEfforts = %v, want %v", receivedEfforts, want)
	}
	for i := range want {
		if receivedEfforts[i] != want[i] {
			t.Fatalf("receivedEfforts[%d] = %q, want %q (all=%v)", i, receivedEfforts[i], want[i], receivedEfforts)
		}
	}
}

func runStoreResetNamespaceDataConformance(t *testing.T, st store.Store) {
	ctx := context.Background()
	now := time.Date(2026, 12, 3, 15, 0, 0, 0, time.UTC)

	scopeA1 := nori.Scope{NamespaceID: "ns_rst_a", AgentID: "agent_1", ActorID: "actor_a", Audience: nori.AudiencePrivate}
	scopeA2 := nori.Scope{NamespaceID: "ns_rst_a", AgentID: "agent_2", ActorID: "actor_a", Audience: nori.AudiencePrivate}
	scopeB1 := nori.Scope{NamespaceID: "ns_rst_b", AgentID: "agent_1", ActorID: "actor_b", Audience: nori.AudiencePrivate}

	seed := func(sc nori.Scope, tag string, reserveBucket bool) {
		if err := st.WithTx(ctx, sc, func(tx store.Tx) error {
			if _, err := tx.PutRecord(ctx, store.Record{
				Kind:          store.KindCoreMemory,
				Key:           "mem_" + tag,
				Visibility:    nori.VisibilityAgentShared,
				SourceActorID: sc.ActorID,
				Payload:       json.RawMessage(`{"tag":"` + tag + `"}`),
				CreatedAt:     now,
				UpdatedAt:     now,
			}, store.PutRecordOpts{CreateOnly: true}); err != nil {
				return err
			}
			if _, err := tx.AcquireLease(ctx, nori.ConversationLane("c_"+tag), "w-"+tag, now, time.Minute); err != nil {
				return err
			}
			if err := tx.ScheduleWake(ctx, nori.ConversationLane("c_"+tag), now, now, "rst"); err != nil {
				return err
			}
			if err := tx.EnqueueOutbox(ctx, nori.OutboxEvent{
				ID:          "ob-" + tag,
				Kind:        "turn.settled",
				Payload:     json.RawMessage(`{"tag":"` + tag + `"}`),
				AvailableAt: now,
				CreatedAt:   now,
			}); err != nil {
				return err
			}
			if _, err := tx.AppendEvent(ctx, nori.Event{
				ID:             "ev-" + tag,
				ConversationID: "c_" + tag,
				Kind:           "turn.completed",
				Payload:        json.RawMessage(`{"tag":"` + tag + `"}`),
				CreatedAt:      now,
			}); err != nil {
				return err
			}
			if err := tx.RecordUsage(ctx, nori.UsageRecord{
				ID:            "us-" + tag,
				Scope:         nori.ScopeOuter,
				Provider:      "local",
				Model:         "conf-model",
				BillingSource: nori.BillingLocal,
				InputTokens:   40,
				OutputTokens:  15,
				CostUSD:       0.08,
				CostKnown:     true,
				RequestStatus: "succeeded",
				CreatedAt:     now,
			}); err != nil {
				return err
			}
			if reserveBucket {
				if _, err := tx.ReserveQuota(ctx, nori.QuotaRequest{
					NamespaceID:    sc.NamespaceID,
					AgentID:        sc.AgentID,
					WindowBucket:   "2026-12-03",
					ReservationID:  "qr-" + tag,
					EstimatedUSD:   0.10,
					MaxUSD:         1.00,
					EstimatedCalls: 1,
					MaxCalls:       5,
				}, now); err != nil {
					return err
				}
			}
			return nil
		}); err != nil {
			t.Fatalf("seed %s failed: %v", tag, err)
		}
	}

	seed(scopeA1, "a1", true)
	seed(scopeA2, "a2", false)
	seed(scopeB1, "b1", true)

	// Validation & admin enforcement.
	if err := st.ResetNamespaceData(ctx, nori.Scope{NamespaceID: scopeA1.NamespaceID, IsAdmin: true}); !errors.Is(err, nori.ErrMissingScope) {
		t.Fatalf("ResetNamespaceData missing AgentID: got %v, want ErrMissingScope", err)
	}
	if err := st.ResetNamespaceData(ctx, scopeA1); !errors.Is(err, nori.ErrUnauthorized) {
		t.Fatalf("non-admin ResetNamespaceData: got %v, want ErrUnauthorized", err)
	}

	adminA := scopeA1
	adminA.IsAdmin = true
	if err := st.ResetNamespaceData(ctx, adminA); err != nil {
		t.Fatalf("admin ResetNamespaceData: %v", err)
	}

	// Both agents in ns_rst_a must have records, leases, wakes, outbox, and events wiped,
	// while usage ledger rows, quota buckets, and quota reservations remain intact!
	for _, sc := range []nori.Scope{scopeA1, scopeA2} {
		if err := st.WithTx(ctx, sc, func(tx store.Tx) error {
			if recs, err := tx.ListRecords(ctx, store.ListRecordsOpts{}); err != nil || len(recs) != 0 {
				return fmt.Errorf("%s records remain: len=%d err=%v", sc.AgentID, len(recs), err)
			}
			if leases, err := tx.ListActiveLeases(ctx, now); err != nil || len(leases) != 0 {
				return fmt.Errorf("%s leases remain: len=%d err=%v", sc.AgentID, len(leases), err)
			}
			if wakes, err := tx.ListDueWakes(ctx, now.Add(time.Hour)); err != nil || len(wakes) != 0 {
				return fmt.Errorf("%s wakes remain: len=%d err=%v", sc.AgentID, len(wakes), err)
			}
			if ob, err := tx.ListOutbox(ctx, true); err != nil || len(ob) != 0 {
				return fmt.Errorf("%s outbox remains: len=%d err=%v", sc.AgentID, len(ob), err)
			}
			if evs, err := tx.ListEventsSince(ctx, "", 0, 50); err != nil || len(evs) != 0 {
				return fmt.Errorf("%s events remain: len=%d err=%v", sc.AgentID, len(evs), err)
			}
			us, err := tx.ListUsage(ctx, now.Add(-time.Hour), 50)
			if err != nil || len(us) != 1 {
				return fmt.Errorf("%s usage must be preserved (want 1): len=%d err=%v", sc.AgentID, len(us), err)
			}
			return nil
		}); err != nil {
			t.Fatalf("ns_rst_a post-reset check failed: %v", err)
		}
	}

	// Verify quota bucket and reservation survived ResetNamespaceData in ns_rst_a.
	if err := st.WithTx(ctx, scopeA1, func(tx store.Tx) error {
		qb, err := tx.GetQuotaBucket(ctx, "2026-12-03")
		if err != nil {
			return fmt.Errorf("GetQuotaBucket: %w", err)
		}
		if qb.CallCount != 1 || math.Abs(qb.ReservedUSD-0.10) > 1e-9 {
			return fmt.Errorf("quota bucket not preserved: %+v", qb)
		}
		if err := tx.SettleQuota(ctx, nori.QuotaSettlement{
			ReservationID: "qr-a1",
			NamespaceID:   scopeA1.NamespaceID,
			AgentID:       scopeA1.AgentID,
			WindowBucket:  "2026-12-03",
			ActualUSD:     0.08,
			ActualTokens:  55,
			Success:       true,
		}, now); err != nil {
			return fmt.Errorf("SettleQuota after ResetNamespaceData failed: %w", err)
		}
		qbAfter, err := tx.GetQuotaBucket(ctx, "2026-12-03")
		if err != nil {
			return err
		}
		if qbAfter.ReservedUSD != 0 || math.Abs(qbAfter.SettledUSD-0.08) > 1e-9 || qbAfter.SettledTokens != 55 {
			return fmt.Errorf("quota bucket after settle mismatch: %+v", qbAfter)
		}
		return nil
	}); err != nil {
		t.Fatalf("ns_rst_a quota preservation check failed: %v", err)
	}

	// Verify ns_rst_b is completely untouched.
	if err := st.WithTx(ctx, scopeB1, func(tx store.Tx) error {
		if _, err := tx.GetRecord(ctx, store.KindCoreMemory, "mem_b1"); err != nil {
			return fmt.Errorf("ns_rst_b record missing: %w", err)
		}
		if evs, err := tx.ListEventsSince(ctx, "", 0, 50); err != nil || len(evs) != 1 {
			return fmt.Errorf("ns_rst_b events mismatch: len=%d err=%v", len(evs), err)
		}
		if us, err := tx.ListUsage(ctx, now.Add(-time.Hour), 50); err != nil || len(us) != 1 {
			return fmt.Errorf("ns_rst_b usage mismatch: len=%d err=%v", len(us), err)
		}
		return nil
	}); err != nil {
		t.Fatalf("ns_rst_b preservation check failed: %v", err)
	}
}

func TestWaveG_StoreResetNamespaceDataConformance_Memstore(t *testing.T) {
	st := memstore.New()
	t.Cleanup(func() { _ = st.Close() })
	runStoreResetNamespaceDataConformance(t, st)
}

func TestWaveG_StoreResetNamespaceDataConformance_Postgres(t *testing.T) {
	db := openDisposablePostgres(t)
	st, err := postgres.Open(context.Background(), postgres.Options{
		MigratorURL: db.MigratorURL,
		AppURL:      db.AppURL,
		ListenURL:   db.AppURL,
		MaxConns:    4,
	})
	if err != nil {
		t.Fatalf("postgres.Open: %v", err)
	}
	t.Cleanup(func() { _ = st.Close() })
	runStoreResetNamespaceDataConformance(t, st)
}

func runWaveGConformance(t *testing.T, newStore func(t *testing.T) *runtime.StoreHandle) {
	ctx := context.Background()

	t.Run("ReasoningTaskAdvisoryBudgetAndResetNamespaceData", func(t *testing.T) {
		st := newStore(t)

		budgetProv := &confWaveGBudgetProvider{
			fn: func(_ context.Context, _ nori.Scope) float64 {
				return 2.50
			},
		}
		resolver := &confWaveGResolver{
			resolve: func(target nori.ModelTarget) (string, nori.RatePolicy) {
				if target.Scope == nori.ScopeTask {
					return "high", nori.RatePolicy{MaxCalls: 2, WindowDuration: 24 * time.Hour}
				}
				return "medium", nori.RatePolicy{MaxCalls: 2, WindowDuration: 24 * time.Hour}
			},
			handler: func(target nori.ModelTarget, _ nori.ModelRequest) (nori.ModelResponse, error) {
				if target.Scope == nori.ScopeOuter {
					return nori.ModelResponse{
						Text: "Dispatching your task.",
						ToolCalls: []nori.ModelToolCall{{
							ID:        "tc_conf_wg_disp",
							Name:      "dispatch",
							Arguments: json.RawMessage(`{"title":"Wave G Task","request":"Summarize context"}`),
						}},
						Usage: nori.ModelUsage{InputTokens: 30, OutputTokens: 12, CostUSD: 0.04, CostKnown: true},
					}, nil
				}
				return nori.ModelResponse{
					ToolCalls: []nori.ModelToolCall{{
						ID:        "tc_conf_wg_done",
						Name:      "complete",
						Arguments: json.RawMessage(`{"title":"Wave G Task","answer":"Task finished cleanly."}`),
					}},
					Usage: nori.ModelUsage{InputTokens: 45, OutputTokens: 18, CostUSD: 0.07, CostKnown: true},
				}, nil
			},
		}

		rt, err := runtime.New(st, nori.Surface{
			Identity:           "Neutral assistant.",
			ModelResolver:      resolver,
			TaskBudgetProvider: budgetProv,
			ContextProviders: []nori.ContextProvider{
				confWaveGContextProvider{
					name: "b_provider",
					fn: func(_ context.Context, _ nori.ContextRequest) (json.RawMessage, error) {
						return json.RawMessage(`{"z":1,"a":2}`), nil
					},
				},
				confWaveGContextProvider{
					name: "a_provider",
					fn: func(_ context.Context, _ nori.ContextRequest) (json.RawMessage, error) {
						return json.RawMessage(`{"tz":"UTC"}`), nil
					},
				},
			},
		}, runtime.Options{WorkerID: "conf_wave_g_worker"})
		if err != nil {
			t.Fatalf("runtime.New: %v", err)
		}
		defer func() { _ = rt.Close() }()

		aliceScope := nori.Scope{
			NamespaceID:    "ns_conf_wave_g_a",
			AgentID:        "nori",
			ConversationID: "conv_wg_a",
			ActorID:        "alice",
			ActorName:      "Alice",
			Audience:       nori.AudiencePrivate,
		}
		otherScope := nori.Scope{
			NamespaceID:    "ns_conf_wave_g_b",
			AgentID:        "nori",
			ConversationID: "conv_wg_b",
			ActorID:        "bob",
			ActorName:      "Bob",
			Audience:       nori.AudiencePrivate,
		}

		if _, err := rt.Remember(ctx, aliceScope, nori.AudiencePrivate, runtime.RememberRequest{
			Content: "Alice likes concise answers.",
			About:   "actor",
		}); err != nil {
			t.Fatalf("Remember alice: %v", err)
		}
		if _, err := rt.Remember(ctx, otherScope, nori.AudiencePrivate, runtime.RememberRequest{
			Content: "Bob likes detailed notes.",
			About:   "actor",
		}); err != nil {
			t.Fatalf("Remember bob: %v", err)
		}

		// Run outer turn (1st quota call), which dispatches a background task with default budget from TaskBudgetProvider.
		turn, err := rt.ExecuteTurnSync(ctx, aliceScope, nori.AudiencePrivate, nori.Input{
			ID:   "in_conf_wg_1",
			Text: "Please handle this in background.",
		})
		if err != nil {
			t.Fatalf("ExecuteTurnSync: %v", err)
		}
		if len(turn.Commands) != 1 || turn.Commands[0].Kind != nori.CmdDispatch {
			t.Fatalf("expected 1 dispatch command, got %+v", turn.Commands)
		}
		taskID := turn.Commands[0].TaskID

		trBefore, err := rt.GetTask(ctx, aliceScope, taskID)
		if err != nil {
			t.Fatalf("GetTask: %v", err)
		}
		if trBefore.BudgetUSD != 2.50 {
			t.Fatalf("dispatched task BudgetUSD = %v, want 2.50", trBefore.BudgetUSD)
		}

		// Step background task (2nd quota call) to completion.
		didWork, err := rt.StepWorkerOnce(ctx)
		if err != nil || !didWork {
			t.Fatalf("StepWorkerOnce task: didWork=%v err=%v", didWork, err)
		}

		reqs := resolver.Requests()
		if len(reqs) != 2 {
			t.Fatalf("expected 2 model requests (outer + task), got %d", len(reqs))
		}
		if reqs[0].ReasoningEffort != "medium" || reqs[1].ReasoningEffort != "high" {
			t.Fatalf("reasoning efforts mismatch: outer=%q task=%q", reqs[0].ReasoningEffort, reqs[1].ReasoningEffort)
		}
		taskDyn := reqs[1].Messages[1].Content
		idxA := strings.Index(taskDyn, `- a_provider: {"tz":"UTC"}`)
		idxB := strings.Index(taskDyn, `- b_provider: {"a":2,"z":1}`)
		if !strings.Contains(taskDyn, "## Advisory Context") || idxA < 0 || idxB < 0 || idxA >= idxB {
			t.Fatalf("task dynamic context missing sorted Advisory Context:\n%s", taskDyn)
		}

		// Also verify Runtime.DispatchTask honors TaskBudgetProvider when budgetUSD == 0 and overrides when > 0.
		trDefault, err := rt.DispatchTask(ctx, aliceScope, nori.AudiencePrivate, "Default", "Run default budget", 0)
		if err != nil {
			t.Fatalf("DispatchTask default: %v", err)
		}
		if trDefault.BudgetUSD != 2.50 {
			t.Fatalf("DispatchTask default BudgetUSD = %v, want 2.50", trDefault.BudgetUSD)
		}
		trExplicit, err := rt.DispatchTask(ctx, aliceScope, nori.AudiencePrivate, "Explicit", "Run explicit budget", 4.25)
		if err != nil {
			t.Fatalf("DispatchTask explicit: %v", err)
		}
		if trExplicit.BudgetUSD != 4.25 {
			t.Fatalf("DispatchTask explicit BudgetUSD = %v, want 4.25", trExplicit.BudgetUSD)
		}

		// Non-admin ResetNamespaceData must fail closed.
		if err := rt.ResetNamespaceData(ctx, aliceScope); !errors.Is(err, nori.ErrUnauthorized) {
			t.Fatalf("non-admin ResetNamespaceData: got %v, want ErrUnauthorized", err)
		}

		// Admin ResetNamespaceData wipes messages, tasks, and memories while preserving usage & quota rails.
		adminAlice := aliceScope
		adminAlice.IsAdmin = true
		if err := rt.ResetNamespaceData(ctx, adminAlice); err != nil {
			t.Fatalf("admin ResetNamespaceData: %v", err)
		}

		if msgs, err := rt.ListMessages(ctx, aliceScope, aliceScope.ConversationID, 0); err != nil || len(msgs) != 0 {
			t.Fatalf("expected 0 messages after reset, got err=%v msgs=%+v", err, msgs)
		}
		if tasks, err := rt.ListTasks(ctx, aliceScope); err != nil || len(tasks) != 0 {
			t.Fatalf("expected 0 tasks after reset, got err=%v tasks=%+v", err, tasks)
		}
		if mems, err := rt.ListCoreMemories(ctx, aliceScope, nori.AudiencePrivate); err != nil || len(mems) != 0 {
			t.Fatalf("expected 0 core memories after reset, got err=%v mems=%+v", err, mems)
		}

		sum, err := rt.SummarizeUsage(ctx, aliceScope, time.Now().UTC().Add(-time.Hour))
		if err != nil {
			t.Fatalf("SummarizeUsage after reset: %v", err)
		}
		if sum.TotalCalls != 2 || sum.TotalInputTokens != 75 || sum.TotalOutputTokens != 30 {
			t.Fatalf("usage summary not preserved after reset: %+v", sum)
		}

		// 3rd call must still fail on preserved quota bucket (MaxCalls=2 preserved across ResetNamespaceData).
		callsBefore := len(resolver.Requests())
		postResetTurn, err := rt.ExecuteTurnSync(ctx, aliceScope, nori.AudiencePrivate, nori.Input{
			ID:   "in_conf_wg_after_reset",
			Text: "Should still be quota-limited.",
		})
		if err != nil {
			t.Fatalf("post-reset ExecuteTurnSync error: %v", err)
		}
		if postResetTurn.Status != nori.TurnFailed || postResetTurn.Error == nil || postResetTurn.Error.Code != "quota_exceeded" {
			t.Fatalf("post-reset turn must fail on preserved quota bucket: status=%s err=%+v", postResetTurn.Status, postResetTurn.Error)
		}
		if len(resolver.Requests()) != callsBefore {
			t.Fatalf("model invoked despite preserved quota bucket: before=%d after=%d", callsBefore, len(resolver.Requests()))
		}

		// Other namespace must remain completely untouched.
		otherMems, err := rt.ListCoreMemories(ctx, otherScope, nori.AudiencePrivate)
		if err != nil || len(otherMems) != 1 {
			t.Fatalf("other namespace core memories should remain intact, got err=%v mems=%+v", err, otherMems)
		}
	})
}

func TestWaveGConformance_Memstore(t *testing.T) {
	runWaveGConformance(t, func(t *testing.T) *runtime.StoreHandle {
		t.Helper()
		st := runtime.NewMemStore()
		t.Cleanup(func() { _ = st.Close() })
		return st
	})
}

func TestWaveGConformance_Postgres(t *testing.T) {
	runWaveGConformance(t, func(t *testing.T) *runtime.StoreHandle {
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
