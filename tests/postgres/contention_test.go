package postgres_test

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"math"
	"sort"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/a-barwick/nori/internal/conversation"
	"github.com/a-barwick/nori/internal/extensions"
	"github.com/a-barwick/nori/internal/llmguard"
	"github.com/a-barwick/nori/internal/memory"
	"github.com/a-barwick/nori/internal/permissions"
	"github.com/a-barwick/nori/internal/skills"
	"github.com/a-barwick/nori/internal/store"
	"github.com/a-barwick/nori/internal/store/postgres"
	"github.com/a-barwick/nori/internal/task"
	"github.com/a-barwick/nori/internal/usage"
	"github.com/a-barwick/nori/internal/worker"
	"github.com/a-barwick/nori/pkg/nori"
	"github.com/google/uuid"
)

type contentionModelResolver struct {
	callSeq atomic.Int64
}

func (r *contentionModelResolver) ResolveModel(_ context.Context, target nori.ModelTarget) (nori.ResolvedModel, error) {
	return nori.ResolvedModel{
		Client:        &contentionModelClient{resolver: r, target: target},
		Provider:      "local",
		Model:         "inkling-2-mini:latest",
		BillingSource: nori.BillingLocal,
		EndpointURL:   "http://127.0.0.1:11434/v1",
	}, nil
}

type contentionModelClient struct {
	resolver *contentionModelResolver
	target   nori.ModelTarget
}

func (c *contentionModelClient) Complete(
	_ context.Context,
	req nori.ModelRequest,
	onDelta func(nori.ModelStreamDelta),
) (nori.ModelResponse, error) {
	seq := c.resolver.callSeq.Add(1)
	var resp nori.ModelResponse

	switch req.Scope {
	case nori.ScopeCompaction:
		resp = nori.ModelResponse{
			Text:       `{"gist":"Hot namespace rolling summary.","core_upserts":[],"daily_log_entries":[],"summary_items":[]}`,
			StopReason: "stop",
		}
	case nori.ScopeDream:
		resp = nori.ModelResponse{
			Text:       `{"merges":[],"retirements":[]}`,
			StopReason: "stop",
		}
	default:
		var lastUser string
		for i := len(req.Messages) - 1; i >= 0; i-- {
			if req.Messages[i].Role == nori.RoleUser {
				lastUser = req.Messages[i].Content
				break
			}
		}
		if strings.Contains(lastUser, "[save_mem]") {
			args, _ := json.Marshal(map[string]any{
				"about":   "team",
				"section": "HotNamespace",
				"content": fmt.Sprintf("Fact from %s call %d", c.target.ConversationID, seq),
			})
			resp = nori.ModelResponse{
				Text: "Saved.",
				ToolCalls: []nori.ModelToolCall{{
					ID:        fmt.Sprintf("call_mem_%d", seq),
					Name:      "remember",
					Arguments: args,
				}},
				StopReason: "tool_calls",
			}
		} else {
			resp = nori.ModelResponse{
				Text:       fmt.Sprintf("Handled %s (#%d).", c.target.ConversationID, seq),
				StopReason: "stop",
			}
		}
	}

	resp.Usage = nori.ModelUsage{
		Provider:      "local",
		Model:         "inkling-2-mini:latest",
		BillingSource: nori.BillingLocal,
		InputTokens:   48,
		OutputTokens:  16,
		CostKnown:     true,
	}
	if onDelta != nil && resp.Text != "" {
		onDelta(nori.ModelStreamDelta{TextDelta: resp.Text})
		onDelta(nori.ModelStreamDelta{Done: true})
	}
	return resp, nil
}

func runHotNamespaceContention(tb testing.TB, numConvs, turnsPerConv, workerConcurrency int) (float64, time.Duration) {
	tb.Helper()
	db := openDisposablePostgres(tb)

	ctx, cancel := context.WithTimeout(context.Background(), 60*time.Second)
	defer cancel()

	// Re-open with higher pool concurrency to stress real Postgres row/advisory/CAS locks.
	st, err := postgres.Open(ctx, postgres.Options{
		MigratorURL: db.MigratorURL,
		AppURL:      db.AppURL,
		ListenURL:   db.AppURL,
		MaxConns:    24,
		MinConns:    4,
	})
	if err != nil {
		tb.Fatalf("postgres.Open(hot pool): %v", err)
	}
	tb.Cleanup(func() { _ = st.Close() })

	const (
		ns    = "ns_hot_contend"
		agent = "proj_hot"
	)
	nowFn := func() time.Time { return time.Now().UTC() }
	idGen := func() string { return "id_" + strings.ReplaceAll(uuid.NewString(), "-", "")[:16] }

	quotaGate := usage.NewQuotaGate(st, nowFn)
	surface := nori.Surface{
		Identity:      "Hot-namespace contention assistant.",
		ModelResolver: &contentionModelResolver{},
		QuotaGate:     quotaGate,
	}

	guard := llmguard.New(llmguard.Config{
		Now:                nowFn,
		GlobalMaxPerMinute: 100000,
		GlobalMaxInFlight:  128,
		DuplicateMax:       10000,
	})
	permSvc := permissions.NewService(st, nowFn)
	skillSvc := skills.NewService(st, nowFn)
	extReg := extensions.NewRegistry()
	memSvc := memory.NewService(st, guard, nowFn, idGen)

	convRunner := conversation.NewRunner(conversation.Config{
		Store:    st,
		Guard:    guard,
		Memory:   memSvc,
		Skills:   skillSvc,
		Surface:  surface,
		Clock:    nowFn,
		IDGen:    idGen,
		LeaseTTL: 10 * time.Second,
	})
	taskRunner := task.NewRunner(task.Config{
		Store:       st,
		Guard:       guard,
		Memory:      memSvc,
		Skills:      skillSvc,
		Permissions: permSvc,
		Extensions:  extReg,
		Surface:     surface,
		Clock:       nowFn,
		IDGen:       idGen,
		LeaseTTL:    10 * time.Second,
		MaxSteps:    8,
	})
	convRunner.SetTaskCommandHandler(taskRunner)

	// Start 2 independent WorkerPools sharing the same hot Postgres DB to simulate multi-node contention.
	workerCtx, stopWorkers := context.WithCancel(ctx)
	var workerWG sync.WaitGroup
	for pIdx := 0; pIdx < 2; pIdx++ {
		pool := worker.NewPool(worker.Config{
			Store:            st,
			Conversations:    convRunner,
			Tasks:            taskRunner,
			Memory:           memSvc,
			Surface:          surface,
			WorkerID:         fmt.Sprintf("hot_pool_%d", pIdx),
			Clock:            nowFn,
			LeaseTTL:         10 * time.Second,
			PollInterval:     10 * time.Millisecond,
			OutboxRetryDelay: 500 * time.Millisecond,
			Concurrency:      workerConcurrency,
		})
		workerWG.Add(1)
		go func() {
			defer workerWG.Done()
			_ = pool.Run(workerCtx)
		}()
	}
	defer func() {
		stopWorkers()
		workerWG.Wait()
	}()

	// Seed shared Core Memory that concurrent threads & consolidation touch.
	adminScope := nori.Scope{
		NamespaceID: ns,
		AgentID:     agent,
		ActorID:     "admin",
		Audience:    nori.AudienceShared,
		IsAdmin:     true,
	}
	seedMem, err := memSvc.Remember(ctx, adminScope, nori.AudienceShared, memory.RememberRequest{
		About:   "team",
		Section: "Baseline",
		Content: "Initial hot-namespace shared memory.",
	})
	if err != nil {
		tb.Fatalf("seed shared memory: %v", err)
	}

	// Track per-turn enqueue timestamps for latency measurement.
	type turnTiming struct {
		turnID   string
		enqueued time.Time
	}
	var timingMu sync.Mutex
	timings := make(map[string]time.Time, numConvs*turnsPerConv)

	totalExpectedTurns := numConvs * turnsPerConv
	startAll := time.Now()

	var wg sync.WaitGroup

	// 1. Spawn 16 concurrent conversations (conv_01..conv_16) enqueuing turns concurrently.
	for i := 1; i <= numConvs; i++ {
		convID := fmt.Sprintf("conv_%02d", i)
		actorID := fmt.Sprintf("actor_%02d", (i%4)+1)
		wg.Add(1)
		go func(cid, aid string, idx int) {
			defer wg.Done()
			sc := nori.Scope{
				NamespaceID:    ns,
				AgentID:        agent,
				ConversationID: cid,
				ActorID:        aid,
				Audience:       nori.AudienceShared,
			}
			for tIdx := 0; tIdx < turnsPerConv; tIdx++ {
				text := fmt.Sprintf("Concurrent message %d on %s", tIdx, cid)
				if tIdx == 0 && idx%2 == 0 {
					text += " [save_mem]"
				}
				enqTime := time.Now()
				turn, err := convRunner.EnqueueInput(ctx, sc, nori.AudienceShared, nori.Input{
					ID:             idGen(),
					NamespaceID:    ns,
					AgentID:        agent,
					ConversationID: cid,
					ActorID:        aid,
					Kind:           "user",
					Text:           text,
					CreatedAt:      nowFn(),
				})
				if err != nil {
					tb.Errorf("EnqueueInput(%s, %d): %v", cid, tIdx, err)
					return
				}
				timingMu.Lock()
				timings[turn.ID] = enqTime
				timingMu.Unlock()
			}
		}(convID, actorID, i)
	}

	// 2. Concurrent consolidation (CompactConversation & Dream under consolidate lane) +
	//    concurrent Core Memory optimistic CAS updates!
	for cIdx := 0; cIdx < 4; cIdx++ {
		wg.Add(1)
		go func(idx int) {
			defer wg.Done()
			sc := nori.Scope{
				NamespaceID:    ns,
				AgentID:        agent,
				ConversationID: fmt.Sprintf("conv_%02d", (idx%numConvs)+1),
				ActorID:        "admin",
				Audience:       nori.AudienceShared,
				IsAdmin:        true,
			}
			for round := 0; round < 3; round++ {
				// ErrLeaseHeld is expected and safe when another consolidator holds the lane.
				if round%2 == 0 {
					if _, err := memSvc.CompactConversation(ctx, sc, surface, fmt.Sprintf("consolidator_%d", idx), 2*time.Second, false); err != nil && !errors.Is(err, nori.ErrLeaseHeld) && !errors.Is(err, nori.ErrConflict) {
						tb.Errorf("CompactConversation unexpected error: %v", err)
					}
				} else {
					if _, err := memSvc.Dream(ctx, sc, surface, fmt.Sprintf("consolidator_%d", idx), 2*time.Second); err != nil && !errors.Is(err, nori.ErrLeaseHeld) && !errors.Is(err, nori.ErrConflict) {
						tb.Errorf("Dream unexpected error: %v", err)
					}
				}
				// Concurrent CAS attempt on seedMem: either succeeds or cleanly fails with ErrConflict!
				_, err := memSvc.Remember(ctx, adminScope, nori.AudienceShared, memory.RememberRequest{
					ReplacesID:       seedMem.ID,
					ExpectedRevision: seedMem.Revision,
					About:            "team",
					Section:          "Baseline",
					Content:          fmt.Sprintf("Updated by consolidator %d round %d", idx, round),
				})
				if err != nil && !errors.Is(err, nori.ErrConflict) {
					tb.Errorf("Core Memory CAS update unexpected error: %v", err)
				}
				time.Sleep(15 * time.Millisecond)
			}
		}(cIdx)
	}

	// 3. Concurrent atomic QuotaGate reservations against a strict ceiling in the same hot namespace!
	const (
		quotaBucket      = "contend_bucket_1"
		quotaMaxCalls    = int64(12)
		quotaMaxUSD      = 1.20
		quotaCallCostUSD = 0.10
		quotaGoroutines  = 24
	)
	var quotaAccepted atomic.Int64
	var quotaRejected atomic.Int64
	for qIdx := 0; qIdx < quotaGoroutines; qIdx++ {
		wg.Add(1)
		go func(idx int) {
			defer wg.Done()
			res, err := quotaGate.Reserve(ctx, nori.QuotaRequest{
				NamespaceID:    ns,
				AgentID:        agent,
				WindowBucket:   quotaBucket,
				ReservationID:  fmt.Sprintf("qres_%02d", idx),
				EstimatedUSD:   quotaCallCostUSD,
				MaxUSD:         quotaMaxUSD,
				EstimatedCalls: 1,
				MaxCalls:       quotaMaxCalls,
			})
			if err != nil {
				if errors.Is(err, nori.ErrQuotaExceeded) {
					quotaRejected.Add(1)
					return
				}
				tb.Errorf("QuotaGate.Reserve unexpected error: %v", err)
				return
			}
			quotaAccepted.Add(1)
			if err := quotaGate.Settle(ctx, nori.QuotaSettlement{
				ReservationID: res.ID,
				NamespaceID:   ns,
				AgentID:       agent,
				WindowBucket:  quotaBucket,
				ActualUSD:     quotaCallCostUSD,
				ActualTokens:  64,
				Success:       true,
			}); err != nil {
				tb.Errorf("QuotaGate.Settle(%s): %v", res.ID, err)
			}
		}(qIdx)
	}

	wg.Wait()

	// Wait for 100% of enqueued turns across all 16 conversations to settle!
	var latencies []time.Duration
	deadline := time.Now().Add(40 * time.Second)
	for {
		var completed int
		var doneLatencies []time.Duration
		err := st.WithTx(ctx, adminScope, func(tx store.Tx) error {
			recs, err := tx.ListRecords(ctx, store.ListRecordsOpts{Kind: store.KindTurn, Limit: 10000})
			if err != nil {
				return err
			}
			for _, rec := range recs {
				var tr nori.Turn
				if err := json.Unmarshal(rec.Payload, &tr); err != nil {
					return err
				}
				if tr.Status == nori.TurnCompleted {
					completed++
					if tr.SettledAt != nil {
						timingMu.Lock()
						enq, ok := timings[tr.ID]
						timingMu.Unlock()
						if ok {
							lat := tr.SettledAt.Sub(enq)
							if lat < 0 {
								lat = 0
							}
							doneLatencies = append(doneLatencies, lat)
						}
					}
				} else if tr.Status == nori.TurnFailed {
					return fmt.Errorf("turn %s failed: %+v", tr.ID, tr.Error)
				}
			}
			return nil
		})
		if err != nil {
			tb.Fatalf("poll hot namespace turns: %v", err)
		}
		if completed >= totalExpectedTurns {
			latencies = doneLatencies
			break
		}
		if time.Now().After(deadline) {
			tb.Fatalf("timed out waiting for 100%% turn completion: completed=%d/%d", completed, totalExpectedTurns)
		}
		time.Sleep(30 * time.Millisecond)
	}

	totalElapsed := time.Since(startAll)
	throughput := float64(totalExpectedTurns) / totalElapsed.Seconds()

	sort.Slice(latencies, func(i, j int) bool { return latencies[i] < latencies[j] })
	var p95 time.Duration
	if len(latencies) > 0 {
		idx := int(math.Ceil(0.95*float64(len(latencies)))) - 1
		if idx < 0 {
			idx = 0
		}
		if idx >= len(latencies) {
			idx = len(latencies) - 1
		}
		p95 = latencies[idx]
	}

	// Verify strict quota ceiling enforcement in Postgres!
	if got := quotaAccepted.Load(); got != quotaMaxCalls {
		tb.Fatalf("strict quota ceiling violated: accepted=%d want=%d rejected=%d", got, quotaMaxCalls, quotaRejected.Load())
	}
	if err := st.WithTx(ctx, adminScope, func(tx store.Tx) error {
		bucket, err := tx.GetQuotaBucket(ctx, quotaBucket)
		if err != nil {
			return err
		}
		if bucket.CallCount != quotaMaxCalls {
			return fmt.Errorf("quota bucket CallCount=%d want=%d", bucket.CallCount, quotaMaxCalls)
		}
		if bucket.SettledUSD > quotaMaxUSD+1e-6 {
			return fmt.Errorf("quota bucket SettledUSD=%f exceeded ceiling %f", bucket.SettledUSD, quotaMaxUSD)
		}
		if bucket.ReservedUSD > 1e-6 {
			return fmt.Errorf("quota bucket ReservedUSD=%f not fully released after settlement", bucket.ReservedUSD)
		}
		return nil
	}); err != nil {
		tb.Fatalf("verify quota bucket state: %v", err)
	}

	// Verify zero Core Memory CAS corruption!
	mems, err := memSvc.ListCoreMemories(ctx, adminScope, nori.AudienceShared)
	if err != nil {
		tb.Fatalf("ListCoreMemories after contention: %v", err)
	}
	if len(mems) < 1 {
		tb.Fatalf("expected at least seeded Core Memory after contention, got 0")
	}
	for _, m := range mems {
		if m.ID == "" || m.Content == "" || m.Revision < 1 {
			tb.Fatalf("corrupted Core Memory record: %+v", m)
		}
	}

	return throughput, p95
}

func TestPostgresHotNamespaceContention(t *testing.T) {
	throughput, p95 := runHotNamespaceContention(t, 16, 2, 4)
	t.Logf("Hot-namespace contention (16 convs x 2 turns + consolidate + atomic QuotaGate): throughput=%.1f turns/s p95=%s",
		throughput, p95.Round(time.Millisecond))
}

func BenchmarkPostgresHotNamespaceContention(b *testing.B) {
	for i := 0; i < b.N; i++ {
		throughput, p95 := runHotNamespaceContention(b, 16, 2, 4)
		b.ReportMetric(throughput, "turns/sec")
		b.ReportMetric(float64(p95.Milliseconds()), "p95_ms")
	}
}
