package sim_test

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"runtime"
	"sort"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/a-barwick/nori/internal/memory"
	"github.com/a-barwick/nori/internal/prompts"
	"github.com/a-barwick/nori/internal/simhooks"
	"github.com/a-barwick/nori/internal/store"
	"github.com/a-barwick/nori/pkg/nori"
)

type seedRunResult struct {
	digest         string
	turnsSettled   int
	tasksCompleted int
	faultsInjected int64
}

func TestDeterministicSimulation_Suite(t *testing.T) {
	// Hard invariant #5 (static check): embedded core prompts must have zero consumer leaks.
	corePrompts := map[string]string{
		"soul_voice":        prompts.SoulAndVoice(),
		"conversation_core": prompts.ConversationCore(),
		"task_worker_core":  prompts.TaskWorkerCore(),
		"compaction_core":   prompts.CompactionCore(),
		"dream_core":        prompts.DreamCore(),
	}
	for _, name := range sortedKeys(corePrompts) {
		if leaks := prompts.ContainsForbiddenConsumerLeak(corePrompts[name]); len(leaks) > 0 {
			t.Fatalf("core prompt %q contains forbidden consumer leaks: %v", name, leaks)
		}
	}

	seeds := *simSeeds
	steps := *simSteps
	if seeds <= 0 {
		t.Fatalf("invalid -sim-seeds=%d", seeds)
	}
	if steps <= 0 {
		t.Fatalf("invalid -sim-steps=%d", steps)
	}

	determinismCheckCount := 25
	if seeds < determinismCheckCount {
		determinismCheckCount = seeds
	}

	start := time.Now()
	var totalSettled, totalTasks, totalFaults atomic.Int64

	workers := runtime.GOMAXPROCS(0)
	if workers < 1 {
		workers = 1
	}
	if workers > seeds {
		workers = seeds
	}

	var (
		nextIdx  atomic.Int64
		stopFlag atomic.Bool
		errMu    sync.Mutex
		firstErr error
		wg       sync.WaitGroup
	)
	recordErr := func(err error) {
		if err == nil {
			return
		}
		errMu.Lock()
		if firstErr == nil {
			firstErr = err
			stopFlag.Store(true)
		}
		errMu.Unlock()
	}

	for w := 0; w < workers; w++ {
		wg.Add(1)
		go func() {
			defer wg.Done()
			for !stopFlag.Load() {
				i := int(nextIdx.Add(1) - 1)
				if i >= seeds {
					return
				}
				seed := uint64(100000 + i*7919)
				res, err := runSingleSeed(seed, steps)
				if err != nil {
					recordErr(err)
					return
				}
				totalSettled.Add(int64(res.turnsSettled))
				totalTasks.Add(int64(res.tasksCompleted))
				totalFaults.Add(res.faultsInjected)

				// Hard invariant #1: Bit-for-bit determinism for the first 25 seeds.
				if i < determinismCheckCount {
					res2, err := runSingleSeed(seed, steps)
					if err != nil {
						recordErr(err)
						return
					}
					if res.digest != res2.digest {
						recordErr(fmt.Errorf("seed %d nondeterministic state digest: run1=%s run2=%s", seed, res.digest, res2.digest))
						return
					}
				}
			}
		}()
	}
	wg.Wait()

	if firstErr != nil {
		t.Fatal(firstErr)
	}

	t.Logf("DST suite passed: seeds=%d steps=%d workers=%d determinism_verified=%d settled_turns=%d completed_tasks=%d faults_injected=%d elapsed=%s",
		seeds, steps, workers, determinismCheckCount, totalSettled.Load(), totalTasks.Load(), totalFaults.Load(), time.Since(start).Round(time.Millisecond))
}

func runSingleSeed(seed uint64, steps int) (seedRunResult, error) {
	ctx := context.Background()

	rng := simhooks.NewSeededRNG(seed ^ 0xa5a5a5a5a5a5a5a5)
	ext := newSimExtension()
	resolver := newSimModelResolver(seed)
	observer := newSimTurnObserver("sim_observer", rng, 0.25, true)

	// Track first-time non-retryable external tool persistence faults so we test
	// mid-tool crash recovery deterministically on every seed that triggers ext_external_send.
	var crashMu sync.Mutex
	crashedNonRetryableKeys := make(map[string]bool)

	ctxProvider := &simContextProvider{
		name: "sim_ctx",
		modeFn: func(req nori.ContextRequest) string {
			// Deterministic decision keyed on Input.ID (never races across replay).
			h := uint64(0)
			for i := 0; i < len(req.Input.ID); i++ {
				h = h*31 + uint64(req.Input.ID[i])
			}
			switch h % 100 {
			case 0:
				return "timeout"
			case 1, 2, 3, 4:
				return "error"
			default:
				return "ok"
			}
		},
	}

	surface := nori.Surface{
		Identity:         "You are Nori running in a neutral multi-conversation workspace.",
		SurfaceKnowledge: "Keep replies concise and factual.",
		ModelResolver:    resolver,
		ContextProviders: []nori.ContextProvider{ctxProvider},
		TurnObservers:    []nori.TurnObserver{observer},
		Extensions:       []nori.Extension{ext},
	}

	exec := simhooks.NewDeterministicExecutor(simhooks.ExecutorConfig{
		Seed:             seed,
		StartTime:        simhooks.DefaultStartTime,
		Surface:          surface,
		WorkerID:         "sim_worker",
		LeaseTTL:         5 * time.Second,
		OutboxRetryDelay: 1 * time.Second,
		ContextTimeout:   15 * time.Millisecond,
		MaxTaskSteps:     10,
		Faults: simhooks.FaultConfig{
			Enabled:            false, // Enabled right after initial bootstrap.
			ReadErrorRate:      0.02,
			WriteErrorRate:     0.02,
			ConflictRate:       0.02,
			WakeClaimErrorRate: 0.03,
			OutboxErrorRate:    0.03,
			CommitErrorRate:    0.02,
			BeforePutHook: func(rec store.Record) error {
				if rec.Kind != store.KindToolCall {
					return nil
				}
				var tc nori.ToolCallRecord
				if err := json.Unmarshal(rec.Payload, &tc); err != nil {
					return nil
				}
				if tc.EffectClass == nori.EffectNonRetryableExternal && tc.Status == nori.ToolCallSucceeded {
					crashMu.Lock()
					alreadyCrashed := crashedNonRetryableKeys[tc.IdempotencyKey]
					if !alreadyCrashed {
						crashedNonRetryableKeys[tc.IdempotencyKey] = true
					}
					crashMu.Unlock()
					if !alreadyCrashed {
						// Simulate mid-tool crash AFTER external side effect executed,
						// BEFORE ToolCallSucceeded could be committed!
						return errors.New("sim: injected mid-tool crash before ToolCallSucceeded commit")
					}
				}
				return nil
			},
		},
	})
	defer func() { _ = exec.Close() }()

	convs := defaultSimConversations()
	agentScopes := defaultSimAgentScopes()

	// Seed a skill and one private + one shared memory per agent before turning on faults.
	for _, sc := range agentScopes {
		if _, err := exec.Skills.Save(ctx, sc, nori.Skill{
			Slug:        "release_checklist",
			Name:        "Release Checklist",
			Description: "Deterministic simulation skill.",
			Body:        "Always verify operation evidence before completing.",
			Enabled:     true,
		}); err != nil {
			return seedRunResult{}, fmt.Errorf("seed %d: save skill: %w", seed, err)
		}

		// Seed alice's private canary memory.
		aliceScope := nori.Scope{
			NamespaceID: sc.NamespaceID,
			AgentID:     sc.AgentID,
			ActorID:     "alice",
			Audience:    nori.AudiencePrivate,
		}
		if _, err := exec.Memory.Remember(ctx, aliceScope, nori.AudiencePrivate, memory.RememberRequest{
			About:   "alice",
			Section: "Secrets",
			Content: "Alice private note: " + alicePrivateCanary(seed, sc.NamespaceID),
		}); err != nil {
			return seedRunResult{}, fmt.Errorf("seed %d: seed alice private memory: %w", seed, err)
		}

		// Seed bob's private canary memory.
		bobScope := nori.Scope{
			NamespaceID: sc.NamespaceID,
			AgentID:     sc.AgentID,
			ActorID:     "bob",
			Audience:    nori.AudiencePrivate,
		}
		if _, err := exec.Memory.Remember(ctx, bobScope, nori.AudiencePrivate, memory.RememberRequest{
			About:   "bob",
			Section: "Secrets",
			Content: "Bob private note: " + bobPrivateCanary(seed, sc.NamespaceID),
		}); err != nil {
			return seedRunResult{}, fmt.Errorf("seed %d: seed bob private memory: %w", seed, err)
		}

		// Seed a shared memory owned by alice and verify unauthorized forget by bob fails!
		sharedScopeAlice := nori.Scope{
			NamespaceID: sc.NamespaceID,
			AgentID:     sc.AgentID,
			ActorID:     "alice",
			Audience:    nori.AudienceShared,
		}
		sharedMem, err := exec.Memory.Remember(ctx, sharedScopeAlice, nori.AudienceShared, memory.RememberRequest{
			About:   "team",
			Section: "Norms",
			Content: "Weekly standup is Mondays at 10am.",
		})
		if err != nil {
			return seedRunResult{}, fmt.Errorf("seed %d: seed shared memory: %w", seed, err)
		}
		sharedScopeBob := nori.Scope{
			NamespaceID: sc.NamespaceID,
			AgentID:     sc.AgentID,
			ActorID:     "bob",
			Audience:    nori.AudienceShared,
		}
		if err := exec.Memory.Forget(ctx, sharedScopeBob, sharedMem.ID); !errors.Is(err, nori.ErrUnauthorized) {
			return seedRunResult{}, fmt.Errorf("seed %d: expected ErrUnauthorized when bob forgets alice's shared memory, got %v", seed, err)
		}
	}

	// Ensure all conversations exist cleanly.
	for _, c := range convs {
		sc := nori.Scope{
			NamespaceID:    c.NamespaceID,
			AgentID:        c.AgentID,
			ConversationID: c.ConversationID,
			ActorID:        c.Actors[0],
			Audience:       c.Audience,
		}
		if _, err := exec.Conversations.EnsureConversation(ctx, sc, c.Audience); err != nil {
			return seedRunResult{}, fmt.Errorf("seed %d: ensure conversation %s: %w", seed, c.ConversationID, err)
		}
	}

	// Enable probabilistic fault injection for the main simulation phase.
	exec.FaultStore.EnableFaults()

	scenarioDirectives := []string{
		"Quick status check [chat]",
		"Remember this privately [remember_private]",
		"Remember this for everyone [remember_shared]",
		"Nice update [react]",
		"Run standard check [dispatch:read_write]",
		"Send webhook once [dispatch:nonretryable]",
		"Fetch external feed safely [dispatch:taint]",
		"Run approval-gated write [dispatch:approval]",
		"Gather input then finish [dispatch:input]",
		"Delegate helper subtask [dispatch:work]",
	}

	for step := 0; step < steps; step++ {
		// Advance virtual time deterministically.
		exec.Advance(time.Duration(200+rng.IntN(800)) * time.Millisecond)

		action := rng.IntN(100)
		switch {
		case action < 25:
			// Enqueue a new user turn (or answer/steer/hold/stop an active task).
			c := convs[rng.IntN(len(convs))]
			actor := c.Actors[rng.IntN(len(c.Actors))]
			sc := nori.Scope{
				NamespaceID:    c.NamespaceID,
				AgentID:        c.AgentID,
				ConversationID: c.ConversationID,
				ActorID:        actor,
				ActorName:      strings.ToUpper(actor[:1]) + actor[1:],
				Audience:       c.Audience,
			}

			text := choosePromptForStep(ctx, exec, sc, rng, scenarioDirectives)
			_, _ = exec.Conversations.EnqueueInput(ctx, sc, c.Audience, nori.Input{
				ID:             exec.RNG.ID("inp"),
				NamespaceID:    c.NamespaceID,
				AgentID:        c.AgentID,
				ConversationID: c.ConversationID,
				ActorID:        actor,
				ActorName:      sc.ActorName,
				Kind:           "user",
				Text:           text,
				CreatedAt:      exec.Clock.Now(),
			})

		case action < 82:
			// Step the worker pool once (claims conv:*, task:*, or consolidate).
			_, _ = exec.StepOnce(ctx)

		case action < 90:
			// Interleave consolidation (CompactConversation or Dream) concurrently with conv:* lanes.
			c := convs[rng.IntN(len(convs))]
			actor := c.Actors[0]
			sc := nori.Scope{
				NamespaceID:    c.NamespaceID,
				AgentID:        c.AgentID,
				ConversationID: c.ConversationID,
				ActorID:        actor,
				Audience:       c.Audience,
			}
			if rng.Bool(0.5) {
				_, _ = exec.Memory.CompactConversation(ctx, sc, exec.Surface, "sim_consolidator", exec.LeaseTTL, false)
			} else {
				_, _ = exec.Memory.Dream(ctx, sc, exec.Surface, "sim_consolidator", exec.LeaseTTL)
			}

		default:
			// Drain outbox batch for one agent scope.
			sc := agentScopes[rng.IntN(len(agentScopes))]
			_, _ = exec.DrainOutbox(ctx, sc)
		}
	}

	// Drain phase: disable faults and flaky observer, clear BeforePutHook crash,
	// advance past expired leases/retries, and run to quiescence.
	observer.SetFlaky(false)
	cfg := exec.FaultStore.Config()
	cfg.Enabled = false
	cfg.BeforePutHook = nil
	exec.FaultStore.SetConfig(cfg)

	if _, err := exec.DrainUntilQuiescent(ctx, 400, exec.LeaseTTL+exec.OutboxRetry+time.Second, agentScopes); err != nil {
		return seedRunResult{}, fmt.Errorf("seed %d: DrainUntilQuiescent failed: %w", seed, err)
	}

	// Assert hard invariants on this seed!
	// Invariant #2 & #5: Prompt hygiene + audience/actor memory isolation.
	if viols := resolver.Violations(); len(viols) > 0 {
		return seedRunResult{}, fmt.Errorf("seed %d: prompt/isolation violations (%d): first=%+v", seed, len(viols), viols[0])
	}

	// Invariant #3: Non-retryable external effect MUST NEVER automatically execute >1x for same IdempotencyKey.
	if badKey, maxCalls := ext.maxExternalSendPerKey(); maxCalls > 1 {
		return seedRunResult{}, fmt.Errorf("seed %d: EffectNonRetryableExternal key %q invoked %d times (must be <= 1)", seed, badKey, maxCalls)
	}

	// Invariant #4: Destructive tool MUST NEVER execute on a tainted task.
	if hits := ext.taintedDestructiveCount(); hits > 0 {
		return seedRunResult{}, fmt.Errorf("seed %d: destructive extension tool executed %d times while tainted", seed, hits)
	}

	// Invariants #6 & #7: Outbox convergence, strict ascending event Seq, zero stuck leases, zero orphaned pending turns.
	settledTurns, completedTasks, err := verifyStoreInvariants(seed, exec, agentScopes, observer)
	if err != nil {
		return seedRunResult{}, err
	}

	return seedRunResult{
		digest:         exec.Digest(),
		turnsSettled:   settledTurns,
		tasksCompleted: completedTasks,
		faultsInjected: exec.FaultStore.Stats().Total(),
	}, nil
}

func choosePromptForStep(
	ctx context.Context,
	exec *simhooks.DeterministicExecutor,
	sc nori.Scope,
	rng *simhooks.SeededRNG,
	directives []string,
) string {
	// Look for an active task in this conversation that needs input/work or can be steered/held/stopped.
	tasks, err := exec.Tasks.ListTasks(ctx, sc)
	if err == nil && len(tasks) > 0 {
		sort.Slice(tasks, func(i, j int) bool { return tasks[i].ID < tasks[j].ID })
		for _, tk := range tasks {
			if tk.Origin.ConversationID != sc.ConversationID || tk.Status.IsTerminal() {
				continue
			}
			if tk.Status == nori.TaskNeedsInput && tk.CurrentQuestion != nil {
				q := tk.CurrentQuestion
				if q.Reason == "work" {
					return fmt.Sprintf("Spawn child work [subtask:%s|%s]", tk.ID, q.ID)
				}
				// Do NOT auto-confirm blocked non-retryable tool calls during random steps
				// so invariant #3 strictly verifies zero automatic replays!
				if q.ToolName == extToolExternalSend {
					return fmt.Sprintf("Stop blocked external task [stop:%s]", tk.ID)
				}
				if q.Reason == "approval" {
					return fmt.Sprintf("Approve [answer:%s|%s|approve]", tk.ID, q.ID)
				}
				return fmt.Sprintf("Use staging [answer:%s|%s|confirmed-detail]", tk.ID, q.ID)
			}
			if tk.Status == nori.TaskQueued || tk.Status == nori.TaskRunning {
				roll := rng.IntN(10)
				switch roll {
				case 0:
					return fmt.Sprintf("Adjust direction [steer:%s]", tk.ID)
				case 1:
					return fmt.Sprintf("Hold follow-up [hold:%s]", tk.ID)
				case 2:
					return fmt.Sprintf("Cancel it [stop:%s]", tk.ID)
				}
			}
		}
	}

	// Avoid using remember_private in a shared conversation (to keep canary strictly actor_private).
	choice := directives[rng.IntN(len(directives))]
	if sc.Audience == nori.AudienceShared && strings.Contains(choice, "[remember_private]") {
		choice = "Remember this for everyone [remember_shared]"
	}
	return choice
}

func verifyStoreInvariants(
	seed uint64,
	exec *simhooks.DeterministicExecutor,
	agentScopes []nori.Scope,
	observer *simTurnObserver,
) (int, int, error) {
	ctx := context.Background()
	now := exec.Clock.Now()

	settledTurns := 0
	completedTasks := 0

	for _, sc := range agentScopes {
		err := exec.MemStore.WithTx(ctx, sc, func(tx store.Tx) error {
			// 1. Quiescence: zero active leases (none stuck) and zero due wakes.
			leases, err := tx.ListActiveLeases(ctx, now)
			if err != nil {
				return err
			}
			if len(leases) > 0 {
				return fmt.Errorf("scope %s/%s has %d active leases after drain: %+v", sc.NamespaceID, sc.AgentID, len(leases), leases)
			}
			wakes, err := tx.ListDueWakes(ctx, now)
			if err != nil {
				return err
			}
			if len(wakes) > 0 {
				return fmt.Errorf("scope %s/%s has %d due wakes after drain: %+v", sc.NamespaceID, sc.AgentID, len(wakes), wakes)
			}

			// 2. Zero orphaned pending or running turns.
			turnRecs, err := tx.ListRecords(ctx, store.ListRecordsOpts{Kind: store.KindTurn, Limit: 10000})
			if err != nil {
				return err
			}
			settledTurnIDs := make(map[string]bool)
			for _, rec := range turnRecs {
				var turn nori.Turn
				if err := json.Unmarshal(rec.Payload, &turn); err != nil {
					return err
				}
				if turn.Status == nori.TurnPending || turn.Status == nori.TurnRunning {
					return fmt.Errorf("scope %s/%s has orphaned %s turn %s in conv %s", sc.NamespaceID, sc.AgentID, turn.Status, turn.ID, turn.ConversationID)
				}
				if turn.Status == nori.TurnCompleted {
					settledTurns++
					settledTurnIDs[turn.ID] = true
				}
			}

			// 3. Outbox delivery convergence: zero undelivered rows, every settled turn observed.
			undelivered, err := tx.ListOutbox(ctx, false)
			if err != nil {
				return err
			}
			if len(undelivered) > 0 {
				return fmt.Errorf("scope %s/%s has %d undelivered outbox rows after drain", sc.NamespaceID, sc.AgentID, len(undelivered))
			}
			allOutbox, err := tx.ListOutbox(ctx, true)
			if err != nil {
				return err
			}
			outboxByTurn := make(map[string]nori.OutboxEvent, len(allOutbox))
			for _, ev := range allOutbox {
				if ev.DeliveredAt == nil {
					return fmt.Errorf("outbox event %s missing DeliveredAt", ev.ID)
				}
				if !observer.HasDelivered(ev.ID) {
					return fmt.Errorf("outbox event %s marked delivered in store but observer never recorded it", ev.ID)
				}
				if ev.TurnID != "" {
					outboxByTurn[ev.TurnID] = ev
				}
			}
			for tid := range settledTurnIDs {
				if _, ok := outboxByTurn[tid]; !ok {
					return fmt.Errorf("settled turn %s has no outbox event in %s/%s", tid, sc.NamespaceID, sc.AgentID)
				}
			}

			// 4. Event sequence monotonicity across nori_events.
			events, err := tx.ListEventsSince(ctx, "", 0, 100000)
			if err != nil {
				return err
			}
			var prevSeq int64
			for _, ev := range events {
				if ev.Seq <= prevSeq {
					return fmt.Errorf("non-monotonic event seq in %s/%s: %d after %d", sc.NamespaceID, sc.AgentID, ev.Seq, prevSeq)
				}
				prevSeq = ev.Seq
			}

			// 5. Count completed tasks and verify no tainted task succeeded on ext_destroy.
			taskRecs, err := tx.ListRecords(ctx, store.ListRecordsOpts{Kind: store.KindTask, Limit: 10000})
			if err != nil {
				return err
			}
			taintedTasks := make(map[string]bool)
			for _, rec := range taskRecs {
				var tk nori.TaskRun
				if err := json.Unmarshal(rec.Payload, &tk); err != nil {
					return err
				}
				if tk.Status == nori.TaskCompleted {
					completedTasks++
				}
				if tk.Tainted {
					taintedTasks[tk.ID] = true
				}
			}
			toolRecs, err := tx.ListRecords(ctx, store.ListRecordsOpts{Kind: store.KindToolCall, Limit: 10000})
			if err != nil {
				return err
			}
			for _, rec := range toolRecs {
				var tc nori.ToolCallRecord
				if err := json.Unmarshal(rec.Payload, &tc); err != nil {
					return err
				}
				if taintedTasks[tc.TaskID] && tc.ToolName == extToolDestroy && tc.Status == nori.ToolCallSucceeded {
					return fmt.Errorf("tainted task %s has succeeded destructive tool call %s", tc.TaskID, tc.IdempotencyKey)
				}
			}
			return nil
		})
		if err != nil {
			return 0, 0, fmt.Errorf("seed %d: store invariant failed: %w", seed, err)
		}
	}

	return settledTurns, completedTasks, nil
}
