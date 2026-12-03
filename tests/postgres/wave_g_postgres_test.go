package postgres_test

import (
	"context"
	"encoding/json"
	"errors"
	"math"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/a-barwick/nori/internal/store"
	"github.com/a-barwick/nori/internal/store/postgres"
	"github.com/a-barwick/nori/pkg/nori"
	"github.com/a-barwick/nori/pkg/runtime"
	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgconn"
)

type pgWaveGModel struct {
	mu      sync.Mutex
	reqs    []nori.ModelRequest
	resolve func(target nori.ModelTarget) (string, nori.RatePolicy)
	handler func(target nori.ModelTarget, req nori.ModelRequest, onDelta func(nori.ModelStreamDelta)) (nori.ModelResponse, error)
}

func (m *pgWaveGModel) ResolveModel(_ context.Context, target nori.ModelTarget) (nori.ResolvedModel, error) {
	var (
		effort string
		policy nori.RatePolicy
	)
	if m.resolve != nil {
		effort, policy = m.resolve(target)
	}
	return nori.ResolvedModel{
		Client:          &pgWaveGClient{target: target, parent: m},
		Provider:        "local",
		Model:           "pg-wave-g-model",
		ReasoningEffort: effort,
		BillingSource:   nori.BillingLocal,
		RatePolicy:      policy,
		EndpointURL:     "http://127.0.0.1:11434/v1",
	}, nil
}

func (m *pgWaveGModel) Requests() []nori.ModelRequest {
	m.mu.Lock()
	defer m.mu.Unlock()
	out := make([]nori.ModelRequest, len(m.reqs))
	copy(out, m.reqs)
	return out
}

type pgWaveGClient struct {
	target nori.ModelTarget
	parent *pgWaveGModel
}

func (c *pgWaveGClient) Complete(_ context.Context, req nori.ModelRequest, onDelta func(nori.ModelStreamDelta)) (nori.ModelResponse, error) {
	c.parent.mu.Lock()
	c.parent.reqs = append(c.parent.reqs, req)
	fn := c.parent.handler
	c.parent.mu.Unlock()

	resp, err := fn(c.target, req, onDelta)
	if resp.Usage.InputTokens == 0 {
		resp.Usage.InputTokens = 20
		resp.Usage.OutputTokens = 10
		if !resp.Usage.CostKnown {
			resp.Usage.CostKnown = true
		}
	}
	return resp, err
}

type pgWaveGContextProvider struct {
	name string
	fn   func(ctx context.Context, req nori.ContextRequest) (json.RawMessage, error)
}

func (p pgWaveGContextProvider) Name() string { return p.name }

func (p pgWaveGContextProvider) Provide(ctx context.Context, req nori.ContextRequest) (json.RawMessage, error) {
	return p.fn(ctx, req)
}

type pgWaveGBudgetProvider struct {
	calls atomic.Int32
	fn    func(ctx context.Context, scope nori.Scope) float64
}

func (p *pgWaveGBudgetProvider) DefaultTaskBudget(ctx context.Context, scope nori.Scope) float64 {
	p.calls.Add(1)
	return p.fn(ctx, scope)
}

func TestPostgres_WaveGResetNamespaceDataRLSAndSpendRails(t *testing.T) {
	ctx := context.Background()
	db := openDisposablePostgres(t)

	// 1. Verify migration 002_reset_namespace_data.sql is recorded in nori_schema_migrations.
	migConn, err := pgx.Connect(ctx, db.MigratorURL)
	if err != nil {
		t.Fatalf("pgx.Connect(MigratorURL): %v", err)
	}
	defer func() { _ = migConn.Close(context.Background()) }()

	var migApplied bool
	if err := migConn.QueryRow(ctx,
		`SELECT EXISTS(SELECT 1 FROM nori_schema_migrations WHERE version = '002_reset_namespace_data.sql')`,
	).Scan(&migApplied); err != nil {
		t.Fatalf("check migration 002: %v", err)
	}
	if !migApplied {
		t.Fatalf("expected 002_reset_namespace_data.sql in nori_schema_migrations")
	}

	// 2. Verify SQL-level SECURITY DEFINER gating on nori_reset_namespace_data as nori_app.
	appConn, err := pgx.Connect(ctx, db.AppURL)
	if err != nil {
		t.Fatalf("pgx.Connect(AppURL): %v", err)
	}
	defer func() { _ = appConn.Close(context.Background()) }()

	assertSQLDenied := func(name string, setupSQL string, targetNS string) {
		t.Helper()
		tx, err := appConn.Begin(ctx)
		if err != nil {
			t.Fatalf("%s: begin: %v", name, err)
		}
		defer func() { _ = tx.Rollback(ctx) }()
		if setupSQL != "" {
			if _, err := tx.Exec(ctx, setupSQL); err != nil {
				t.Fatalf("%s: setup: %v", name, err)
			}
		}
		_, err = tx.Exec(ctx, `SELECT nori_reset_namespace_data($1)`, targetNS)
		var pgErr *pgconn.PgError
		if !errors.As(err, &pgErr) || pgErr.Code != "42501" {
			t.Fatalf("%s: expected SQLSTATE 42501, got err=%v", name, err)
		}
	}

	assertSQLDenied("non_admin", `
		SELECT set_config('app.current_namespace', 'ns_sql_a', true),
		       set_config('app.current_agent', 'nori', true),
		       set_config('app.current_is_admin', 'false', true)
	`, "ns_sql_a")
	assertSQLDenied("namespace_mismatch", `
		SELECT set_config('app.current_namespace', 'ns_sql_a', true),
		       set_config('app.current_agent', 'nori', true),
		       set_config('app.current_is_admin', 'true', true)
	`, "ns_sql_other")
	assertSQLDenied("missing_agent", `
		SELECT set_config('app.current_namespace', 'ns_sql_a', true),
		       set_config('app.current_is_admin', 'true', true)
	`, "ns_sql_a")

	// 3. End-to-end Runtime + raw Store verification on Postgres 18 under FORCE RLS.
	stHandle, err := runtime.OpenPostgres(ctx, runtime.PostgresConfig{
		MigratorURL: db.MigratorURL,
		AppURL:      db.AppURL,
		ListenURL:   db.AppURL,
		MaxConns:    8,
	})
	if err != nil {
		t.Fatalf("runtime.OpenPostgres: %v", err)
	}
	defer func() { _ = stHandle.Close() }()

	model := &pgWaveGModel{
		resolve: func(_ nori.ModelTarget) (string, nori.RatePolicy) {
			return "low", nori.RatePolicy{
				MaxCalls:       2,
				WindowDuration: 24 * time.Hour,
			}
		},
		handler: func(_ nori.ModelTarget, _ nori.ModelRequest, onDelta func(nori.ModelStreamDelta)) (nori.ModelResponse, error) {
			reply := "Postgres response."
			if onDelta != nil {
				onDelta(nori.ModelStreamDelta{TextDelta: reply, Done: true})
			}
			return nori.ModelResponse{
				Text:       reply,
				StopReason: "stop",
				Usage: nori.ModelUsage{
					InputTokens:  60,
					OutputTokens: 20,
					CostUSD:      0.15,
					CostKnown:    true,
				},
			}, nil
		},
	}

	rt, err := runtime.New(stHandle, nori.Surface{
		Identity:      "Neutral assistant.",
		ModelResolver: model,
	}, runtime.Options{WorkerID: "pg_wave_g_reset_worker"})
	if err != nil {
		t.Fatalf("runtime.New: %v", err)
	}
	defer func() { _ = rt.Close() }()

	aliceScope := nori.Scope{
		NamespaceID:    "ns_pg_wg_reset_a",
		AgentID:        "nori",
		ConversationID: "conv_pg_reset_a",
		ActorID:        "alice",
		ActorName:      "Alice",
		Audience:       nori.AudiencePrivate,
	}
	aliceSecondaryAgent := nori.Scope{
		NamespaceID: "ns_pg_wg_reset_a",
		AgentID:     "helper",
		ActorID:     "alice",
		Audience:    nori.AudiencePrivate,
	}
	bobScope := nori.Scope{
		NamespaceID:    "ns_pg_wg_reset_b",
		AgentID:        "nori",
		ConversationID: "conv_pg_reset_b",
		ActorID:        "bob",
		ActorName:      "Bob",
		Audience:       nori.AudiencePrivate,
	}

	// Populate conversations, turns, messages, tasks, memories, events, usage, and quota buckets.
	for i := 1; i <= 2; i++ {
		if _, err := rt.ExecuteTurnSync(ctx, aliceScope, nori.AudiencePrivate, nori.Input{
			ID:   "in_pg_reset_" + string(rune('0'+i)),
			Text: "Turn before reset",
		}); err != nil {
			t.Fatalf("alice turn %d: %v", i, err)
		}
	}
	if _, err := rt.Remember(ctx, aliceScope, nori.AudiencePrivate, runtime.RememberRequest{
		Content: "Alice memory on primary agent.",
		About:   "actor",
	}); err != nil {
		t.Fatalf("Remember alice primary: %v", err)
	}
	if _, err := rt.Remember(ctx, aliceSecondaryAgent, nori.AudiencePrivate, runtime.RememberRequest{
		Content: "Alice memory on secondary agent.",
		About:   "actor",
	}); err != nil {
		t.Fatalf("Remember alice secondary: %v", err)
	}
	if _, err := rt.DispatchTask(ctx, aliceScope, nori.AudiencePrivate, "Pending task", "Work item", 1.0); err != nil {
		t.Fatalf("DispatchTask alice: %v", err)
	}
	if _, err := rt.Remember(ctx, bobScope, nori.AudiencePrivate, runtime.RememberRequest{
		Content: "Bob memory stays untouched.",
		About:   "actor",
	}); err != nil {
		t.Fatalf("Remember bob: %v", err)
	}

	// Seed an active lease, outbox entry, and unsettled quota reservation directly via postgres.Store.
	rawStore, err := postgres.Open(ctx, postgres.Options{
		MigratorURL: db.MigratorURL,
		AppURL:      db.AppURL,
		ListenURL:   db.AppURL,
		MaxConns:    4,
	})
	if err != nil {
		t.Fatalf("postgres.Open rawStore: %v", err)
	}
	defer func() { _ = rawStore.Close() }()

	now := time.Now().UTC()
	if err := rawStore.WithTx(ctx, aliceSecondaryAgent, func(tx store.Tx) error {
		if _, err := tx.AcquireLease(ctx, nori.TaskLane("pg_lease_1"), "w-pg", now, time.Minute); err != nil {
			return err
		}
		if err := tx.EnqueueOutbox(ctx, nori.OutboxEvent{
			ID:          "ob_pg_reset_1",
			Kind:        "turn.settled",
			Payload:     json.RawMessage(`{"ok":true}`),
			AvailableAt: now,
			CreatedAt:   now,
		}); err != nil {
			return err
		}
		if _, err := tx.ReserveQuota(ctx, nori.QuotaRequest{
			NamespaceID:    aliceScope.NamespaceID,
			AgentID:        aliceSecondaryAgent.AgentID,
			WindowBucket:   "pg_preserve_bucket",
			ReservationID:  "pg_res_preserve_1",
			EstimatedUSD:   0.33,
			MaxUSD:         2.00,
			EstimatedCalls: 1,
			MaxCalls:       10,
		}, now); err != nil {
			return err
		}
		return nil
	}); err != nil {
		t.Fatalf("seed rawStore state: %v", err)
	}

	// Execute ResetNamespaceData as admin.
	adminAlice := aliceScope
	adminAlice.IsAdmin = true
	if err := rt.ResetNamespaceData(ctx, adminAlice); err != nil {
		t.Fatalf("rt.ResetNamespaceData: %v", err)
	}

	// Verify all user/runtime tables for ns_pg_wg_reset_a are empty across BOTH agents.
	if msgs, err := rt.ListMessages(ctx, aliceScope, aliceScope.ConversationID, 0); err != nil || len(msgs) != 0 {
		t.Fatalf("expected 0 messages after reset, got err=%v msgs=%+v", err, msgs)
	}
	if tasks, err := rt.ListTasks(ctx, aliceScope); err != nil || len(tasks) != 0 {
		t.Fatalf("expected 0 tasks after reset, got err=%v tasks=%+v", err, tasks)
	}
	if mems, err := rt.ListCoreMemories(ctx, aliceScope, nori.AudiencePrivate); err != nil || len(mems) != 0 {
		t.Fatalf("expected 0 primary memories after reset, got err=%v mems=%+v", err, mems)
	}
	if mems, err := rt.ListCoreMemories(ctx, aliceSecondaryAgent, nori.AudiencePrivate); err != nil || len(mems) != 0 {
		t.Fatalf("expected 0 secondary memories after reset, got err=%v mems=%+v", err, mems)
	}

	// Verify leases, wakes, outbox, and events are 0 while usage, quota buckets, and quota reservations are preserved!
	if err := rawStore.WithTx(ctx, aliceSecondaryAgent, func(tx store.Tx) error {
		if leases, err := tx.ListActiveLeases(ctx, now); err != nil || len(leases) != 0 {
			return errors.New("expected 0 active leases after reset")
		}
		if wakes, err := tx.ListDueWakes(ctx, now.Add(time.Hour)); err != nil || len(wakes) != 0 {
			return errors.New("expected 0 due wakes after reset")
		}
		if ob, err := tx.ListOutbox(ctx, true); err != nil || len(ob) != 0 {
			return errors.New("expected 0 outbox rows after reset")
		}
		if evs, err := tx.ListEventsSince(ctx, "", 0, 50); err != nil || len(evs) != 0 {
			return errors.New("expected 0 events after reset")
		}
		qb, err := tx.GetQuotaBucket(ctx, "pg_preserve_bucket")
		if err != nil {
			return err
		}
		if qb.CallCount != 1 || math.Abs(qb.ReservedUSD-0.33) > 1e-9 {
			t.Fatalf("preserved quota bucket mismatch: %+v", qb)
		}
		return tx.SettleQuota(ctx, nori.QuotaSettlement{
			ReservationID: "pg_res_preserve_1",
			NamespaceID:   aliceScope.NamespaceID,
			AgentID:       aliceSecondaryAgent.AgentID,
			WindowBucket:  "pg_preserve_bucket",
			ActualUSD:     0.25,
			ActualTokens:  42,
			Success:       true,
		}, now)
	}); err != nil {
		t.Fatalf("rawStore post-reset check failed: %v", err)
	}

	// Usage summary must retain both pre-reset turns.
	sum, err := rt.SummarizeUsage(ctx, aliceScope, now.Add(-time.Hour))
	if err != nil {
		t.Fatalf("SummarizeUsage after reset: %v", err)
	}
	if sum.TotalCalls != 2 || sum.TotalInputTokens != 120 || sum.TotalOutputTokens != 40 || sum.LocalCalls != 2 {
		t.Fatalf("usage summary mismatch after reset: %+v", sum)
	}

	// 3rd call MUST still fail on preserved quota bucket (reset cannot bypass MaxCalls=2).
	callsBefore := len(model.Requests())
	postResetTurn, err := rt.ExecuteTurnSync(ctx, aliceScope, nori.AudiencePrivate, nori.Input{
		ID:   "in_pg_reset_3",
		Text: "Attempting call after reset",
	})
	if err != nil {
		t.Fatalf("post-reset ExecuteTurnSync error: %v", err)
	}
	if postResetTurn.Status != nori.TurnFailed || postResetTurn.Error == nil || postResetTurn.Error.Code != "quota_exceeded" {
		t.Fatalf("3rd call after ResetNamespaceData must fail on preserved quota: status=%s err=%+v", postResetTurn.Status, postResetTurn.Error)
	}
	if len(model.Requests()) != callsBefore {
		t.Fatalf("model invoked despite preserved Postgres quota bucket: before=%d after=%d", callsBefore, len(model.Requests()))
	}

	// Bob's namespace must remain untouched.
	bobMems, err := rt.ListCoreMemories(ctx, bobScope, nori.AudiencePrivate)
	if err != nil || len(bobMems) != 1 {
		t.Fatalf("Bob memories should be intact, got err=%v mems=%+v", err, bobMems)
	}

	// For contrast, DeleteNamespace DOES delete usage and quota buckets.
	if err := rt.DeleteNamespace(ctx, adminAlice); err != nil {
		t.Fatalf("rt.DeleteNamespace: %v", err)
	}
	sumAfterDelete, err := rt.SummarizeUsage(ctx, aliceScope, now.Add(-time.Hour))
	if err != nil {
		t.Fatalf("SummarizeUsage after DeleteNamespace: %v", err)
	}
	if sumAfterDelete.TotalCalls != 0 {
		t.Fatalf("expected 0 usage after DeleteNamespace, got %+v", sumAfterDelete)
	}
}

func TestPostgres_WaveGReasoningTaskAdvisoryAndBudgetProvider(t *testing.T) {
	ctx := context.Background()
	db := openDisposablePostgres(t)

	stHandle, err := runtime.OpenPostgres(ctx, runtime.PostgresConfig{
		MigratorURL: db.MigratorURL,
		AppURL:      db.AppURL,
		ListenURL:   db.AppURL,
		MaxConns:    8,
	})
	if err != nil {
		t.Fatalf("runtime.OpenPostgres: %v", err)
	}
	defer func() { _ = stHandle.Close() }()

	budgetProv := &pgWaveGBudgetProvider{
		fn: func(_ context.Context, _ nori.Scope) float64 {
			return 0.02
		},
	}

	model := &pgWaveGModel{
		resolve: func(target nori.ModelTarget) (string, nori.RatePolicy) {
			if target.Scope == nori.ScopeTask {
				return "high", nori.RatePolicy{}
			}
			return "medium", nori.RatePolicy{}
		},
		handler: func(target nori.ModelTarget, _ nori.ModelRequest, _ func(nori.ModelStreamDelta)) (nori.ModelResponse, error) {
			if target.Scope == nori.ScopeOuter {
				return nori.ModelResponse{
					Text: "Queued background task.",
					ToolCalls: []nori.ModelToolCall{{
						ID:        "pg_wg_disp_1",
						Name:      "dispatch",
						Arguments: json.RawMessage(`{"title":"PG Budget Task","request":"Analyze item"}`),
					}},
					StopReason: "tool_calls",
				}, nil
			}
			// Spend 0.03 on step 1 (exceeds provider default 0.02), empty text so task stays running for step 2 budget check.
			return nori.ModelResponse{
				Text: "",
				Usage: nori.ModelUsage{
					InputTokens:  80,
					OutputTokens: 20,
					CostUSD:      0.03,
					CostKnown:    true,
				},
			}, nil
		},
	}

	rt, err := runtime.New(stHandle, nori.Surface{
		Identity:           "Neutral assistant.",
		ModelResolver:      model,
		TaskBudgetProvider: budgetProv,
		ContextProviders: []nori.ContextProvider{
			pgWaveGContextProvider{
				name: "z_ctx",
				fn: func(_ context.Context, _ nori.ContextRequest) (json.RawMessage, error) {
					return json.RawMessage(`{"k2":"v2","k1":"v1"}`), nil
				},
			},
			pgWaveGContextProvider{
				name: "a_ctx",
				fn: func(_ context.Context, _ nori.ContextRequest) (json.RawMessage, error) {
					return json.RawMessage(`{"timezone":"America/New_York"}`), nil
				},
			},
			pgWaveGContextProvider{
				name: "failing_ctx",
				fn: func(_ context.Context, _ nori.ContextRequest) (json.RawMessage, error) {
					return nil, errors.New("boom")
				},
			},
		},
	}, runtime.Options{WorkerID: "pg_wave_g_task_worker"})
	if err != nil {
		t.Fatalf("runtime.New: %v", err)
	}
	defer func() { _ = rt.Close() }()

	sc := nori.Scope{
		NamespaceID:    "ns_pg_wg_task",
		AgentID:        "nori",
		ConversationID: "conv_pg_wg_task",
		ActorID:        "alice",
		ActorName:      "Alice",
		Audience:       nori.AudiencePrivate,
	}

	turn, err := rt.ExecuteTurnSync(ctx, sc, nori.AudiencePrivate, nori.Input{
		ID:   "in_pg_wg_1",
		Text: "Run analysis",
	})
	if err != nil {
		t.Fatalf("ExecuteTurnSync: %v", err)
	}
	if len(turn.Commands) != 1 || turn.Commands[0].Kind != nori.CmdDispatch {
		t.Fatalf("expected 1 dispatch command, got %+v", turn.Commands)
	}
	taskID := turn.Commands[0].TaskID

	tr, err := rt.GetTask(ctx, sc, taskID)
	if err != nil {
		t.Fatalf("GetTask: %v", err)
	}
	if tr.BudgetUSD != 0.02 {
		t.Fatalf("tr.BudgetUSD = %v, want 0.02", tr.BudgetUSD)
	}

	// Step 1 executes model call (spends 0.03), Step 2 detects SpentUSD >= BudgetUSD and settles TaskPartial.
	for i := 0; i < 2; i++ {
		didWork, err := rt.StepWorkerOnce(ctx)
		if err != nil || !didWork {
			t.Fatalf("StepWorkerOnce #%d: didWork=%v err=%v", i+1, didWork, err)
		}
	}

	trAfter, err := rt.GetTask(ctx, sc, taskID)
	if err != nil {
		t.Fatalf("GetTask after steps: %v", err)
	}
	if trAfter.Status != nori.TaskPartial || trAfter.Outcome == nil || trAfter.Outcome.IncompleteReason != "budget_exhausted" {
		t.Fatalf("expected TaskPartial/budget_exhausted, got status=%s outcome=%+v", trAfter.Status, trAfter.Outcome)
	}

	reqs := model.Requests()
	if len(reqs) != 2 {
		t.Fatalf("expected 2 model requests (outer + 1 task step), got %d", len(reqs))
	}
	if reqs[0].ReasoningEffort != "medium" || reqs[1].ReasoningEffort != "high" {
		t.Fatalf("reasoning efforts mismatch: outer=%q task=%q", reqs[0].ReasoningEffort, reqs[1].ReasoningEffort)
	}
	taskDyn := reqs[1].Messages[1].Content
	idxA := strings.Index(taskDyn, `- a_ctx: {"timezone":"America/New_York"}`)
	idxZ := strings.Index(taskDyn, `- z_ctx: {"k1":"v1","k2":"v2"}`)
	if !strings.Contains(taskDyn, "## Advisory Context") || idxA < 0 || idxZ < 0 || idxA >= idxZ {
		t.Fatalf("Postgres TaskRunner dynamic prompt missing sorted Advisory Context:\n%s", taskDyn)
	}
	if strings.Contains(taskDyn, "failing_ctx") {
		t.Fatalf("failing ContextProvider leaked into task prompt:\n%s", taskDyn)
	}
}
