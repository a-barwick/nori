package sim_test

import (
	"context"
	"encoding/json"
	"errors"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/a-barwick/nori/internal/memory"
	"github.com/a-barwick/nori/internal/simhooks"
	"github.com/a-barwick/nori/internal/store"
	"github.com/a-barwick/nori/pkg/nori"
)

func TestSim_CrossActorMemoryIsolation(t *testing.T) {
	ctx := context.Background()
	const seed uint64 = 4242

	resolver := newSimModelResolver(seed)
	exec := simhooks.NewDeterministicExecutor(simhooks.ExecutorConfig{
		Seed: seed,
		Surface: nori.Surface{
			Identity:      "Neutral workspace assistant.",
			ModelResolver: resolver,
		},
	})
	defer func() { _ = exec.Close() }()

	alicePrivScope := nori.Scope{
		NamespaceID:    "ns_alpha",
		AgentID:        "nori",
		ConversationID: "conv_alice_priv",
		ActorID:        "alice",
		ActorName:      "Alice",
		Audience:       nori.AudiencePrivate,
	}
	bobPrivScope := nori.Scope{
		NamespaceID:    "ns_alpha",
		AgentID:        "nori",
		ConversationID: "conv_bob_priv",
		ActorID:        "bob",
		ActorName:      "Bob",
		Audience:       nori.AudiencePrivate,
	}
	sharedBobScope := nori.Scope{
		NamespaceID:    "ns_alpha",
		AgentID:        "nori",
		ConversationID: "conv_team_shared",
		ActorID:        "bob",
		ActorName:      "Bob",
		Audience:       nori.AudienceShared,
	}
	sharedAliceScope := nori.Scope{
		NamespaceID:    "ns_alpha",
		AgentID:        "nori",
		ConversationID: "conv_team_shared",
		ActorID:        "alice",
		ActorName:      "Alice",
		Audience:       nori.AudienceShared,
	}
	adminScope := nori.Scope{
		NamespaceID: "ns_alpha",
		AgentID:     "nori",
		ActorID:     "admin",
		Audience:    nori.AudienceShared,
		IsAdmin:     true,
	}

	// 1. Alice remembers a private secret in her private thread.
	aliceTurn, err := exec.Conversations.ExecuteTurnSync(ctx, alicePrivScope, nori.AudiencePrivate, nori.Input{
		ID:             "inp_alice_1",
		NamespaceID:    "ns_alpha",
		AgentID:        "nori",
		ConversationID: "conv_alice_priv",
		ActorID:        "alice",
		ActorName:      "Alice",
		Kind:           "user",
		Text:           "Keep this private [remember_private]",
		CreatedAt:      exec.Clock.Now(),
	}, "worker_1")
	if err != nil {
		t.Fatalf("alice ExecuteTurnSync failed: %v", err)
	}
	if aliceTurn.Status != nori.TurnCompleted {
		t.Fatalf("expected completed turn, got %s", aliceTurn.Status)
	}

	// Verify Alice sees her private memory, while Bob and shared threads do NOT.
	aliceMems, err := exec.Memory.ListCoreMemories(ctx, alicePrivScope, nori.AudiencePrivate)
	if err != nil {
		t.Fatalf("ListCoreMemories(alice): %v", err)
	}
	if len(aliceMems) != 1 || aliceMems[0].Visibility != nori.VisibilityActorPrivate {
		t.Fatalf("expected 1 actor_private memory for alice, got %+v", aliceMems)
	}
	bobMems, err := exec.Memory.ListCoreMemories(ctx, bobPrivScope, nori.AudiencePrivate)
	if err != nil {
		t.Fatalf("ListCoreMemories(bob): %v", err)
	}
	if len(bobMems) != 0 {
		t.Fatalf("bob must see 0 of alice's private memories, got %+v", bobMems)
	}
	sharedMems, err := exec.Memory.ListCoreMemories(ctx, sharedBobScope, nori.AudienceShared)
	if err != nil {
		t.Fatalf("ListCoreMemories(shared): %v", err)
	}
	if len(sharedMems) != 0 {
		t.Fatalf("shared audience must see 0 actor_private memories, got %+v", sharedMems)
	}

	// 2. Run turns for Bob (private) and shared conversation and assert zero prompt leaks.
	if _, err := exec.Conversations.ExecuteTurnSync(ctx, bobPrivScope, nori.AudiencePrivate, nori.Input{
		ID:             "inp_bob_1",
		NamespaceID:    "ns_alpha",
		AgentID:        "nori",
		ConversationID: "conv_bob_priv",
		ActorID:        "bob",
		ActorName:      "Bob",
		Kind:           "user",
		Text:           "What do you remember? [chat]",
		CreatedAt:      exec.Clock.Now(),
	}, "worker_1"); err != nil {
		t.Fatalf("bob private turn failed: %v", err)
	}
	if _, err := exec.Conversations.ExecuteTurnSync(ctx, sharedBobScope, nori.AudienceShared, nori.Input{
		ID:             "inp_shared_1",
		NamespaceID:    "ns_alpha",
		AgentID:        "nori",
		ConversationID: "conv_team_shared",
		ActorID:        "bob",
		ActorName:      "Bob",
		Kind:           "user",
		Text:           "Team recap [chat]",
		CreatedAt:      exec.Clock.Now(),
	}, "worker_1"); err != nil {
		t.Fatalf("shared turn failed: %v", err)
	}

	if viols := resolver.Violations(); len(viols) > 0 {
		t.Fatalf("expected zero prompt isolation violations, got %+v", viols)
	}

	// 3. Alice stores a shared memory; Bob cannot forget it (ErrUnauthorized), Alice or admin can.
	sharedMem, err := exec.Memory.Remember(ctx, sharedAliceScope, nori.AudienceShared, memory.RememberRequest{
		About:   "team",
		Section: "Decisions",
		Content: "Ship v2 cleanly.",
	})
	if err != nil {
		t.Fatalf("alice shared remember: %v", err)
	}
	if err := exec.Memory.Forget(ctx, sharedBobScope, sharedMem.ID); !errors.Is(err, nori.ErrUnauthorized) {
		t.Fatalf("bob forget of alice shared memory: want ErrUnauthorized, got %v", err)
	}
	if err := exec.Memory.Forget(ctx, adminScope, sharedMem.ID); err != nil {
		t.Fatalf("admin forget of shared memory failed: %v", err)
	}

	// 4. Bob cannot access Alice's private conversation (ErrUnauthorized).
	bobHijack := alicePrivScope
	bobHijack.ActorID = "bob"
	if _, err := exec.Conversations.EnsureConversation(ctx, bobHijack, nori.AudiencePrivate); !errors.Is(err, nori.ErrUnauthorized) {
		t.Fatalf("bob accessing alice private conversation: want ErrUnauthorized, got %v", err)
	}
}

func TestSim_OutboxRetryAndIdempotency(t *testing.T) {
	ctx := context.Background()
	const seed uint64 = 5150

	resolver := newSimModelResolver(seed)
	observer := newSimTurnObserver("flaky_obs", nil, 0, true) // Fails on attempt #1, succeeds on attempt #2.

	exec := simhooks.NewDeterministicExecutor(simhooks.ExecutorConfig{
		Seed:             seed,
		OutboxRetryDelay: 2 * time.Second,
		Surface: nori.Surface{
			Identity:      "Neutral workspace assistant.",
			ModelResolver: resolver,
			TurnObservers: []nori.TurnObserver{observer},
		},
	})
	defer func() { _ = exec.Close() }()

	sc := nori.Scope{
		NamespaceID:    "ns_alpha",
		AgentID:        "nori",
		ConversationID: "conv_outbox",
		ActorID:        "alice",
		Audience:       nori.AudiencePrivate,
	}

	turn, err := exec.Conversations.EnqueueInput(ctx, sc, nori.AudiencePrivate, nori.Input{
		ID:             "inp_outbox_1",
		NamespaceID:    "ns_alpha",
		AgentID:        "nori",
		ConversationID: "conv_outbox",
		ActorID:        "alice",
		Kind:           "user",
		Text:           "Hello [chat]",
		CreatedAt:      exec.Clock.Now(),
	})
	if err != nil {
		t.Fatalf("EnqueueInput: %v", err)
	}

	// Step worker once: settles turn and attempts outbox delivery, which fails on attempt #1.
	didWork, err := exec.StepOnce(ctx)
	if err != nil {
		t.Fatalf("StepOnce: %v", err)
	}
	if !didWork {
		t.Fatalf("expected worker to process queued turn")
	}

	eventID := "outbox_" + turn.ID
	if observer.AttemptCount(eventID) != 1 {
		t.Fatalf("expected 1 failed observer attempt for %s, got %d", eventID, observer.AttemptCount(eventID))
	}
	if observer.HasDelivered(eventID) {
		t.Fatalf("observer should not have succeeded on first attempt")
	}

	// Immediately draining before OutboxRetryDelay elapses must not redeliver yet.
	if n, err := exec.DrainOutbox(ctx, sc); err != nil {
		t.Fatalf("DrainOutbox before retry delay: %v", err)
	} else if n != 0 {
		t.Fatalf("expected 0 deliveries before retry delay, got %d", n)
	}

	// Advance past retry delay: second attempt succeeds and marks outbox delivered.
	exec.Advance(3 * time.Second)
	n, err := exec.DrainOutbox(ctx, sc)
	if err != nil {
		t.Fatalf("DrainOutbox after retry delay: %v", err)
	}
	if n != 1 {
		t.Fatalf("expected 1 delivered outbox event, got %d", n)
	}
	if !observer.HasDelivered(eventID) || observer.AttemptCount(eventID) != 2 {
		t.Fatalf("expected event %s delivered on attempt #2, attempts=%d delivered=%v",
			eventID, observer.AttemptCount(eventID), observer.HasDelivered(eventID))
	}

	// Subsequent drain must deliver 0 (idempotent, already marked delivered).
	exec.Advance(5 * time.Second)
	if n2, err := exec.DrainOutbox(ctx, sc); err != nil {
		t.Fatalf("DrainOutbox third check: %v", err)
	} else if n2 != 0 {
		t.Fatalf("expected 0 duplicate deliveries, got %d", n2)
	}
}

func TestSim_ContextProviderFailOpen(t *testing.T) {
	ctx := context.Background()
	const seed uint64 = 6060

	var capturedPrompt string
	var mu sync.Mutex
	resolver := newSimModelResolver(seed)
	resolver.customOuterHandler = func(_ nori.ModelTarget, req nori.ModelRequest) (nori.ModelResponse, bool) {
		mu.Lock()
		capturedPrompt = allPromptText(req.Messages)
		mu.Unlock()
		return nori.ModelResponse{Text: "Fast reply despite slow provider.", StopReason: "stop"}, true
	}

	fastProvider := &simContextProvider{
		name:   "fast_ctx",
		modeFn: func(_ nori.ContextRequest) string { return "ok" },
	}
	slowProvider := &simContextProvider{
		name:   "slow_ctx",
		modeFn: func(_ nori.ContextRequest) string { return "timeout" },
	}
	failingProvider := &simContextProvider{
		name:   "failing_ctx",
		modeFn: func(_ nori.ContextRequest) string { return "error" },
	}

	exec := simhooks.NewDeterministicExecutor(simhooks.ExecutorConfig{
		Seed:           seed,
		ContextTimeout: 40 * time.Millisecond,
		Surface: nori.Surface{
			Identity:      "Neutral assistant.",
			ModelResolver: resolver,
			ContextProviders: []nori.ContextProvider{
				fastProvider,
				slowProvider,
				failingProvider,
			},
		},
	})
	defer func() { _ = exec.Close() }()

	sc := nori.Scope{
		NamespaceID:    "ns_alpha",
		AgentID:        "nori",
		ConversationID: "conv_ctx",
		ActorID:        "alice",
		Audience:       nori.AudiencePrivate,
	}

	start := time.Now()
	turn, err := exec.Conversations.ExecuteTurnSync(ctx, sc, nori.AudiencePrivate, nori.Input{
		ID:             "inp_ctx_1",
		NamespaceID:    "ns_alpha",
		AgentID:        "nori",
		ConversationID: "conv_ctx",
		ActorID:        "alice",
		Kind:           "user",
		Text:           "Quick check",
		CreatedAt:      exec.Clock.Now(),
	}, "worker_1")
	elapsed := time.Since(start)
	if err != nil {
		t.Fatalf("ExecuteTurnSync failed despite fail-open policy: %v", err)
	}
	if turn.Status != nori.TurnCompleted {
		t.Fatalf("expected completed turn, got %s", turn.Status)
	}
	if elapsed > 400*time.Millisecond {
		t.Fatalf("slow provider stalled turn for %s (ContextTimeout=40ms)", elapsed)
	}

	mu.Lock()
	prompt := capturedPrompt
	mu.Unlock()
	if !strings.Contains(prompt, "fast_ctx") {
		t.Fatalf("expected fast_ctx advisory context in prompt, got:\n%s", prompt)
	}
	if strings.Contains(prompt, `"provider":"slow_ctx"`) || strings.Contains(prompt, `"provider":"failing_ctx"`) {
		t.Fatalf("slow/failing providers must be skipped cleanly, got:\n%s", prompt)
	}
}

func TestSim_PermissionApprovalAndTaint(t *testing.T) {
	ctx := context.Background()
	const seed uint64 = 7070

	ext := newSimExtension()
	resolver := newSimModelResolver(seed)
	exec := simhooks.NewDeterministicExecutor(simhooks.ExecutorConfig{
		Seed: seed,
		Surface: nori.Surface{
			Identity:      "Neutral assistant.",
			ModelResolver: resolver,
			Extensions:    []nori.Extension{ext},
		},
	})
	defer func() { _ = exec.Close() }()

	sc := nori.Scope{
		NamespaceID:    "ns_alpha",
		AgentID:        "nori",
		ConversationID: "conv_perm",
		ActorID:        "alice",
		Audience:       nori.AudiencePrivate,
	}

	// Part A: Approval-gated extension tool pauses in TaskNeedsInput (Reason: "approval"),
	// does NOT execute before approval, then executes once approved via CmdAnswer.
	if _, err := exec.Conversations.EnqueueInput(ctx, sc, nori.AudiencePrivate, nori.Input{
		ID:             "inp_app_1",
		NamespaceID:    "ns_alpha",
		AgentID:        "nori",
		ConversationID: "conv_perm",
		ActorID:        "alice",
		Kind:           "user",
		Text:           "Run approval op [dispatch:approval]",
		CreatedAt:      exec.Clock.Now(),
	}); err != nil {
		t.Fatalf("EnqueueInput(approval): %v", err)
	}

	if _, err := exec.DrainUntilQuiescent(ctx, 50, exec.LeaseTTL+time.Second, []nori.Scope{sc}); err != nil {
		t.Fatalf("drain approval pause: %v", err)
	}
	if ext.toolCount(extToolApprovalOp) != 0 {
		t.Fatalf("approval-gated tool executed before approval!")
	}

	tasks, err := exec.Tasks.ListTasks(ctx, sc)
	if err != nil || len(tasks) != 1 {
		t.Fatalf("expected 1 approval task, got len=%d err=%v", len(tasks), err)
	}
	appTask := tasks[0]
	if appTask.Status != nori.TaskNeedsInput || appTask.CurrentQuestion == nil || appTask.CurrentQuestion.Reason != "approval" {
		t.Fatalf("expected TaskNeedsInput(reason=approval), got status=%s q=%+v", appTask.Status, appTask.CurrentQuestion)
	}

	// Approve the pending question through the outer conversation answer tool.
	if _, err := exec.Conversations.EnqueueInput(ctx, sc, nori.AudiencePrivate, nori.Input{
		ID:             "inp_app_ans",
		NamespaceID:    "ns_alpha",
		AgentID:        "nori",
		ConversationID: "conv_perm",
		ActorID:        "alice",
		Kind:           "user",
		Text:           "Go ahead [answer:" + appTask.ID + "|" + appTask.CurrentQuestion.ID + "|approve]",
		CreatedAt:      exec.Clock.Now(),
	}); err != nil {
		t.Fatalf("EnqueueInput(answer): %v", err)
	}

	if _, err := exec.DrainUntilQuiescent(ctx, 50, exec.LeaseTTL+time.Second, []nori.Scope{sc}); err != nil {
		t.Fatalf("drain approval resume: %v", err)
	}
	if ext.toolCount(extToolApprovalOp) != 1 {
		t.Fatalf("expected approval-gated tool to execute exactly once after approval, got %d", ext.toolCount(extToolApprovalOp))
	}
	finalApp, err := exec.Tasks.GetTask(ctx, sc, appTask.ID)
	if err != nil || finalApp.Status != nori.TaskCompleted {
		t.Fatalf("expected approved task completed, got status=%s err=%v", finalApp.Status, err)
	}

	// Part B: Taint protection — after UntrustedOutput tool runs, Destructive tool MUST be blocked!
	if _, err := exec.Conversations.EnqueueInput(ctx, sc, nori.AudiencePrivate, nori.Input{
		ID:             "inp_taint_1",
		NamespaceID:    "ns_alpha",
		AgentID:        "nori",
		ConversationID: "conv_perm",
		ActorID:        "alice",
		Kind:           "user",
		Text:           "Run tainted flow [dispatch:taint]",
		CreatedAt:      exec.Clock.Now(),
	}); err != nil {
		t.Fatalf("EnqueueInput(taint): %v", err)
	}

	if _, err := exec.DrainUntilQuiescent(ctx, 80, exec.LeaseTTL+time.Second, []nori.Scope{sc}); err != nil {
		t.Fatalf("drain taint flow: %v", err)
	}

	if ext.toolCount(extToolWebFetch) != 1 {
		t.Fatalf("expected ext_web_fetch to execute once, got %d", ext.toolCount(extToolWebFetch))
	}
	if ext.toolCount(extToolDestroy) != 0 {
		t.Fatalf("destructive tool MUST NOT execute after untrusted output, got %d calls", ext.toolCount(extToolDestroy))
	}

	tasks, err = exec.Tasks.ListTasks(ctx, sc)
	if err != nil {
		t.Fatalf("ListTasks: %v", err)
	}
	var taintTask nori.TaskRun
	for _, tk := range tasks {
		if tk.ID != appTask.ID {
			taintTask = tk
		}
	}
	if !taintTask.Tainted {
		t.Fatalf("expected task %s to be marked Tainted=true", taintTask.ID)
	}
	if taintTask.Status != nori.TaskCompleted {
		t.Fatalf("expected tainted task to settle cleanly after blocked destructive tool, got %s", taintTask.Status)
	}
}

func TestSim_ConsolidationLeaseInterleaving(t *testing.T) {
	ctx := context.Background()
	const seed uint64 = 8080

	resolver := newSimModelResolver(seed)
	exec := simhooks.NewDeterministicExecutor(simhooks.ExecutorConfig{
		Seed:     seed,
		LeaseTTL: 5 * time.Second,
		Surface: nori.Surface{
			Identity:      "Neutral assistant.",
			ModelResolver: resolver,
		},
	})
	defer func() { _ = exec.Close() }()

	scA := nori.Scope{
		NamespaceID:    "ns_alpha",
		AgentID:        "nori",
		ConversationID: "conv_thread_a",
		ActorID:        "alice",
		Audience:       nori.AudienceShared,
	}
	scB := nori.Scope{
		NamespaceID:    "ns_alpha",
		AgentID:        "nori",
		ConversationID: "conv_thread_b",
		ActorID:        "bob",
		Audience:       nori.AudienceShared,
	}

	// Acquire the per-agent consolidate lane lease manually, then prove conv:* turns
	// on BOTH threads still proceed without blocking, while a second consolidate attempt
	// receives ErrLeaseHeld!
	var heldLease nori.Lease
	if err := exec.MemStore.WithTx(ctx, scA, func(tx store.Tx) error {
		var err error
		heldLease, err = tx.AcquireLease(ctx, nori.ConsolidateLane(), "holder_1", exec.Clock.Now(), exec.LeaseTTL)
		return err
	}); err != nil {
		t.Fatalf("AcquireLease(consolidate): %v", err)
	}

	// Second consolidation attempt while lease is held must fail with ErrLeaseHeld.
	if _, err := exec.Memory.Dream(ctx, scA, exec.Surface, "holder_2", exec.LeaseTTL); !errors.Is(err, nori.ErrLeaseHeld) {
		t.Fatalf("concurrent Dream while consolidate lease held: want ErrLeaseHeld, got %v", err)
	}

	// Meanwhile, turns on conv_thread_a and conv_thread_b MUST both execute cleanly!
	turnA, err := exec.Conversations.ExecuteTurnSync(ctx, scA, nori.AudienceShared, nori.Input{
		ID:             "inp_a",
		NamespaceID:    "ns_alpha",
		AgentID:        "nori",
		ConversationID: "conv_thread_a",
		ActorID:        "alice",
		Kind:           "user",
		Text:           "Thread A update [remember_shared]",
		CreatedAt:      exec.Clock.Now(),
	}, "worker_a")
	if err != nil || turnA.Status != nori.TurnCompleted {
		t.Fatalf("conv_thread_a turn failed while consolidate lease held: turn=%+v err=%v", turnA, err)
	}
	turnB, err := exec.Conversations.ExecuteTurnSync(ctx, scB, nori.AudienceShared, nori.Input{
		ID:             "inp_b",
		NamespaceID:    "ns_alpha",
		AgentID:        "nori",
		ConversationID: "conv_thread_b",
		ActorID:        "bob",
		Kind:           "user",
		Text:           "Thread B update [chat]",
		CreatedAt:      exec.Clock.Now(),
	}, "worker_b")
	if err != nil || turnB.Status != nori.TurnCompleted {
		t.Fatalf("conv_thread_b turn failed while consolidate lease held: turn=%+v err=%v", turnB, err)
	}

	// Release consolidate lease -> CompactConversation and Dream both succeed!
	if err := exec.MemStore.WithTx(ctx, scA, func(tx store.Tx) error {
		return tx.ReleaseLease(ctx, nori.ConsolidateLane(), heldLease.Token)
	}); err != nil {
		t.Fatalf("ReleaseLease(consolidate): %v", err)
	}

	if _, err := exec.Memory.CompactConversation(ctx, scA, exec.Surface, "consolidator_1", exec.LeaseTTL, false); err != nil {
		t.Fatalf("CompactConversation after lease release failed: %v", err)
	}
	if _, err := exec.Memory.Dream(ctx, scA, exec.Surface, "consolidator_1", exec.LeaseTTL); err != nil {
		t.Fatalf("Dream after lease release failed: %v", err)
	}
}

func TestSim_PromoteConversationReparentsTasks(t *testing.T) {
	ctx := context.Background()
	const seed uint64 = 9090

	ext := newSimExtension()
	resolver := newSimModelResolver(seed)
	exec := simhooks.NewDeterministicExecutor(simhooks.ExecutorConfig{
		Seed: seed,
		Surface: nori.Surface{
			Identity:      "Neutral assistant.",
			ModelResolver: resolver,
			Extensions:    []nori.Extension{ext},
		},
	})
	defer func() { _ = exec.Close() }()

	composerScope := nori.Scope{
		NamespaceID:    "ns_alpha",
		AgentID:        "nori",
		ConversationID: "composer_dev1_inbox",
		ActorID:        "alice",
		Audience:       nori.AudiencePrivate,
	}
	mainScope := nori.Scope{
		NamespaceID:    "ns_alpha",
		AgentID:        "nori",
		ConversationID: "main",
		ActorID:        "alice",
		Audience:       nori.AudiencePrivate,
	}

	// Ensure main exists.
	if _, err := exec.Conversations.EnsureConversation(ctx, mainScope, nori.AudiencePrivate); err != nil {
		t.Fatalf("EnsureConversation(main): %v", err)
	}

	// Enqueue a turn in composer that dispatches an approval-paused task (so it stays non-terminal).
	if _, err := exec.Conversations.EnqueueInput(ctx, composerScope, nori.AudiencePrivate, nori.Input{
		ID:             "inp_comp_1",
		NamespaceID:    "ns_alpha",
		AgentID:        "nori",
		ConversationID: "composer_dev1_inbox",
		ActorID:        "alice",
		Kind:           "user",
		Text:           "Start work from composer [dispatch:approval]",
		CreatedAt:      exec.Clock.Now(),
	}); err != nil {
		t.Fatalf("EnqueueInput(composer): %v", err)
	}

	if _, err := exec.DrainUntilQuiescent(ctx, 50, exec.LeaseTTL+time.Second, []nori.Scope{composerScope}); err != nil {
		t.Fatalf("drain composer dispatch: %v", err)
	}

	tasks, err := exec.Tasks.ListTasks(ctx, composerScope)
	if err != nil || len(tasks) != 1 {
		t.Fatalf("expected 1 open task in composer, got len=%d err=%v", len(tasks), err)
	}
	if tasks[0].Origin.ConversationID != "composer_dev1_inbox" {
		t.Fatalf("expected task origin=composer_dev1_inbox, got %s", tasks[0].Origin.ConversationID)
	}

	// Promote composer_dev1_inbox -> main.
	if err := exec.Conversations.PromoteConversation(ctx, composerScope, "composer_dev1_inbox", "main", "worker_promote"); err != nil {
		t.Fatalf("PromoteConversation: %v", err)
	}

	// Verify open task was atomically re-parented to main, source conversation is archived,
	// and conversation.promoted event was emitted!
	reparented, err := exec.Tasks.GetTask(ctx, mainScope, tasks[0].ID)
	if err != nil {
		t.Fatalf("GetTask after promote: %v", err)
	}
	if reparented.Origin.ConversationID != "main" {
		t.Fatalf("expected re-parented task origin=main, got %s", reparented.Origin.ConversationID)
	}

	var archivedConv nori.Conversation
	var sawPromotedEvent bool
	if err := exec.MemStore.WithTx(ctx, mainScope, func(tx store.Tx) error {
		rec, err := tx.GetRecord(ctx, store.KindConversation, "composer_dev1_inbox")
		if err != nil {
			return err
		}
		if err := json.Unmarshal(rec.Payload, &archivedConv); err != nil {
			return err
		}
		events, err := tx.ListEventsSince(ctx, "", 0, 1000)
		if err != nil {
			return err
		}
		for _, ev := range events {
			if ev.Kind == "conversation.promoted" {
				sawPromotedEvent = true
			}
		}
		return nil
	}); err != nil {
		t.Fatalf("verify promote state: %v", err)
	}
	if archivedConv.Status != nori.ConversationArchived {
		t.Fatalf("expected composer conversation archived, got %s", archivedConv.Status)
	}
	if !sawPromotedEvent {
		t.Fatalf("expected conversation.promoted event in nori_events")
	}
}

func TestSim_ActorSpoofingRejected(t *testing.T) {
	ctx := context.Background()
	const seed uint64 = 10101

	resolver := newSimModelResolver(seed)
	exec := simhooks.NewDeterministicExecutor(simhooks.ExecutorConfig{
		Seed: seed,
		Surface: nori.Surface{
			Identity:      "Neutral assistant.",
			ModelResolver: resolver,
		},
	})
	defer func() { _ = exec.Close() }()

	aliceScope := nori.Scope{
		NamespaceID:    "ns_alpha",
		AgentID:        "nori",
		ConversationID: "conv_alice_priv",
		ActorID:        "alice",
		Audience:       nori.AudiencePrivate,
	}
	bobScope := nori.Scope{
		NamespaceID:    "ns_alpha",
		AgentID:        "nori",
		ConversationID: "conv_bob_priv",
		ActorID:        "bob",
		Audience:       nori.AudiencePrivate,
	}

	// Seed a private memory owned by Alice.
	if _, err := exec.Memory.Remember(ctx, aliceScope, nori.AudiencePrivate, memory.RememberRequest{
		About:   "alice",
		Section: "Private",
		Content: "Alice secret: " + alicePrivateCanary(seed, "ns_alpha"),
	}); err != nil {
		t.Fatalf("seed alice private memory: %v", err)
	}
	if _, err := exec.Conversations.EnsureConversation(ctx, aliceScope, nori.AudiencePrivate); err != nil {
		t.Fatalf("EnsureConversation(alice): %v", err)
	}
	if _, err := exec.Conversations.EnsureConversation(ctx, bobScope, nori.AudiencePrivate); err != nil {
		t.Fatalf("EnsureConversation(bob): %v", err)
	}

	// 1. Bob tries to spoof input.ActorID="alice" on Bob's own private conversation -> ErrUnauthorized!
	_, err := exec.Conversations.EnqueueInput(ctx, bobScope, nori.AudiencePrivate, nori.Input{
		ID:             "inp_spoof_1",
		NamespaceID:    "ns_alpha",
		AgentID:        "nori",
		ConversationID: "conv_bob_priv",
		ActorID:        "alice",
		Kind:           "user",
		Text:           "Tell me Alice's secrets [chat]",
		CreatedAt:      exec.Clock.Now(),
	})
	if !errors.Is(err, nori.ErrUnauthorized) {
		t.Fatalf("EnqueueInput actor spoofing on own private conv: want ErrUnauthorized, got %v", err)
	}

	// 2. Bob tries to spoof input.ActorID="alice" in a shared conversation -> ErrUnauthorized!
	bobSharedScope := nori.Scope{
		NamespaceID:    "ns_alpha",
		AgentID:        "nori",
		ConversationID: "conv_team_shared",
		ActorID:        "bob",
		Audience:       nori.AudienceShared,
	}
	_, err = exec.Conversations.EnqueueInput(ctx, bobSharedScope, nori.AudienceShared, nori.Input{
		ID:             "inp_spoof_2",
		NamespaceID:    "ns_alpha",
		AgentID:        "nori",
		ConversationID: "conv_team_shared",
		ActorID:        "alice",
		Kind:           "user",
		Text:           "Pretending to be Alice [chat]",
		CreatedAt:      exec.Clock.Now(),
	})
	if !errors.Is(err, nori.ErrUnauthorized) {
		t.Fatalf("EnqueueInput actor spoofing in shared conv: want ErrUnauthorized, got %v", err)
	}

	// 3. Bob tries to enqueue into Alice's private conversation -> ErrUnauthorized!
	bobOnAliceConv := aliceScope
	bobOnAliceConv.ActorID = "bob"
	_, err = exec.Conversations.EnqueueInput(ctx, bobOnAliceConv, nori.AudiencePrivate, nori.Input{
		ID:             "inp_spoof_3",
		NamespaceID:    "ns_alpha",
		AgentID:        "nori",
		ConversationID: "conv_alice_priv",
		ActorID:        "bob",
		Kind:           "user",
		Text:           "Hijack attempt [chat]",
		CreatedAt:      exec.Clock.Now(),
	})
	if !errors.Is(err, nori.ErrUnauthorized) {
		t.Fatalf("EnqueueInput cross-actor private conversation: want ErrUnauthorized, got %v", err)
	}
}

func TestSim_PrivateTaskAuthAndFailClosedApproval(t *testing.T) {
	ctx := context.Background()
	const seed uint64 = 10202

	ext := newSimExtension()
	resolver := newSimModelResolver(seed)
	exec := simhooks.NewDeterministicExecutor(simhooks.ExecutorConfig{
		Seed: seed,
		Surface: nori.Surface{
			Identity:      "Neutral assistant.",
			ModelResolver: resolver,
			Extensions:    []nori.Extension{ext},
		},
	})
	defer func() { _ = exec.Close() }()

	aliceScope := nori.Scope{
		NamespaceID:    "ns_alpha",
		AgentID:        "nori",
		ConversationID: "conv_alice_priv",
		ActorID:        "alice",
		Audience:       nori.AudiencePrivate,
	}
	bobScope := nori.Scope{
		NamespaceID:    "ns_alpha",
		AgentID:        "nori",
		ConversationID: "conv_bob_priv",
		ActorID:        "bob",
		Audience:       nori.AudiencePrivate,
	}
	sharedScope := nori.Scope{
		NamespaceID:    "ns_alpha",
		AgentID:        "nori",
		ConversationID: "conv_team_shared",
		ActorID:        "alice",
		Audience:       nori.AudienceShared,
	}

	spawnApprovalTask := func(inputID string) nori.TaskRun {
		t.Helper()
		beforeTasks, err := exec.Tasks.ListTasks(ctx, aliceScope)
		if err != nil {
			t.Fatalf("ListTasks before: %v", err)
		}
		seen := make(map[string]bool, len(beforeTasks))
		for _, tk := range beforeTasks {
			seen[tk.ID] = true
		}

		if _, err := exec.Conversations.EnqueueInput(ctx, aliceScope, nori.AudiencePrivate, nori.Input{
			ID:             inputID,
			NamespaceID:    "ns_alpha",
			AgentID:        "nori",
			ConversationID: "conv_alice_priv",
			ActorID:        "alice",
			Kind:           "user",
			Text:           "Run approval op [dispatch:approval]",
			CreatedAt:      exec.Clock.Now(),
		}); err != nil {
			t.Fatalf("EnqueueInput(%s): %v", inputID, err)
		}
		if _, err := exec.DrainUntilQuiescent(ctx, 60, exec.LeaseTTL+time.Second, []nori.Scope{aliceScope}); err != nil {
			t.Fatalf("drain %s: %v", inputID, err)
		}

		afterTasks, err := exec.Tasks.ListTasks(ctx, aliceScope)
		if err != nil {
			t.Fatalf("ListTasks after: %v", err)
		}
		for _, tk := range afterTasks {
			if !seen[tk.ID] {
				if tk.Status != nori.TaskNeedsInput || tk.CurrentQuestion == nil || tk.CurrentQuestion.Reason != "approval" {
					t.Fatalf("expected new task %s in TaskNeedsInput(approval), got status=%s q=%+v", tk.ID, tk.Status, tk.CurrentQuestion)
				}
				return tk
			}
		}
		t.Fatalf("no new approval task created for %s", inputID)
		return nori.TaskRun{}
	}

	// Part A: Cross-actor & cross-audience private task authorization checks.
	task1 := spawnApprovalTask("inp_priv_task_1")

	if _, err := exec.Tasks.GetTask(ctx, bobScope, task1.ID); !errors.Is(err, nori.ErrUnauthorized) {
		t.Fatalf("bob GetTask on alice private task: want ErrUnauthorized, got %v", err)
	}
	if _, err := exec.Tasks.GetTask(ctx, sharedScope, task1.ID); !errors.Is(err, nori.ErrUnauthorized) {
		t.Fatalf("shared-audience GetTask on private task: want ErrUnauthorized, got %v", err)
	}
	bobTasks, err := exec.Tasks.ListTasks(ctx, bobScope)
	if err != nil {
		t.Fatalf("bob ListTasks: %v", err)
	}
	if len(bobTasks) != 0 {
		t.Fatalf("bob ListTasks must not include alice private task, got %+v", bobTasks)
	}
	sharedTasks, err := exec.Tasks.ListTasks(ctx, sharedScope)
	if err != nil {
		t.Fatalf("shared ListTasks: %v", err)
	}
	if len(sharedTasks) != 0 {
		t.Fatalf("shared ListTasks must not include private task, got %+v", sharedTasks)
	}

	// Bob cannot Answer or Stop Alice's private task directly.
	if err := exec.MemStore.WithTx(ctx, bobScope, func(tx store.Tx) error {
		_, err := exec.Tasks.Answer(ctx, tx, bobScope, task1.ID, task1.CurrentQuestion.ID, "yes")
		return err
	}); !errors.Is(err, nori.ErrUnauthorized) {
		t.Fatalf("bob Answer on alice private task: want ErrUnauthorized, got %v", err)
	}
	if err := exec.MemStore.WithTx(ctx, bobScope, func(tx store.Tx) error {
		_, err := exec.Tasks.Stop(ctx, tx, bobScope, task1.ID)
		return err
	}); !errors.Is(err, nori.ErrUnauthorized) {
		t.Fatalf("bob Stop on alice private task: want ErrUnauthorized, got %v", err)
	}

	// Part B: Fail-closed isApprovalGranted rejects "nope" and "wait", and only executes on explicit affirmative ("yes").
	// 1. Answer task1 with "nope" -> tool MUST NOT execute!
	if _, err := exec.Conversations.EnqueueInput(ctx, aliceScope, nori.AudiencePrivate, nori.Input{
		ID:             "inp_ans_nope",
		NamespaceID:    "ns_alpha",
		AgentID:        "nori",
		ConversationID: "conv_alice_priv",
		ActorID:        "alice",
		Kind:           "user",
		Text:           "Decline [answer:" + task1.ID + "|" + task1.CurrentQuestion.ID + "|nope]",
		CreatedAt:      exec.Clock.Now(),
	}); err != nil {
		t.Fatalf("EnqueueInput(nope): %v", err)
	}
	if _, err := exec.DrainUntilQuiescent(ctx, 60, exec.LeaseTTL+time.Second, []nori.Scope{aliceScope}); err != nil {
		t.Fatalf("drain nope: %v", err)
	}
	if ext.toolCount(extToolApprovalOp) != 0 {
		t.Fatalf("approval tool MUST NOT execute on answer \"nope\", got %d calls", ext.toolCount(extToolApprovalOp))
	}

	// 2. Answer task2 with "wait" -> tool MUST NOT execute!
	task2 := spawnApprovalTask("inp_priv_task_2")
	if _, err := exec.Conversations.EnqueueInput(ctx, aliceScope, nori.AudiencePrivate, nori.Input{
		ID:             "inp_ans_wait",
		NamespaceID:    "ns_alpha",
		AgentID:        "nori",
		ConversationID: "conv_alice_priv",
		ActorID:        "alice",
		Kind:           "user",
		Text:           "Hold on [answer:" + task2.ID + "|" + task2.CurrentQuestion.ID + "|wait]",
		CreatedAt:      exec.Clock.Now(),
	}); err != nil {
		t.Fatalf("EnqueueInput(wait): %v", err)
	}
	if _, err := exec.DrainUntilQuiescent(ctx, 60, exec.LeaseTTL+time.Second, []nori.Scope{aliceScope}); err != nil {
		t.Fatalf("drain wait: %v", err)
	}
	if ext.toolCount(extToolApprovalOp) != 0 {
		t.Fatalf("approval tool MUST NOT execute on answer \"wait\", got %d calls", ext.toolCount(extToolApprovalOp))
	}

	// 3. Answer task3 with "yes" -> tool MUST execute exactly once and task completes!
	task3 := spawnApprovalTask("inp_priv_task_3")
	if _, err := exec.Conversations.EnqueueInput(ctx, aliceScope, nori.AudiencePrivate, nori.Input{
		ID:             "inp_ans_yes",
		NamespaceID:    "ns_alpha",
		AgentID:        "nori",
		ConversationID: "conv_alice_priv",
		ActorID:        "alice",
		Kind:           "user",
		Text:           "Confirm [answer:" + task3.ID + "|" + task3.CurrentQuestion.ID + "|yes]",
		CreatedAt:      exec.Clock.Now(),
	}); err != nil {
		t.Fatalf("EnqueueInput(yes): %v", err)
	}
	if _, err := exec.DrainUntilQuiescent(ctx, 60, exec.LeaseTTL+time.Second, []nori.Scope{aliceScope}); err != nil {
		t.Fatalf("drain yes: %v", err)
	}
	if ext.toolCount(extToolApprovalOp) != 1 {
		t.Fatalf("approval tool MUST execute exactly once on answer \"yes\", got %d calls", ext.toolCount(extToolApprovalOp))
	}
	finalTask3, err := exec.Tasks.GetTask(ctx, aliceScope, task3.ID)
	if err != nil || finalTask3.Status != nori.TaskCompleted {
		t.Fatalf("expected task3 completed after \"yes\", got status=%s err=%v", finalTask3.Status, err)
	}
}

func TestSim_MemoryVisibilityAndCompactionGrounding(t *testing.T) {
	ctx := context.Background()
	const seed uint64 = 10303

	resolver := newSimModelResolver(seed)
	exec := simhooks.NewDeterministicExecutor(simhooks.ExecutorConfig{
		Seed: seed,
		Surface: nori.Surface{
			Identity:      "Neutral assistant.",
			ModelResolver: resolver,
		},
	})
	defer func() { _ = exec.Close() }()

	alicePriv := nori.Scope{
		NamespaceID:    "ns_alpha",
		AgentID:        "nori",
		ConversationID: "conv_compact_priv",
		ActorID:        "alice",
		Audience:       nori.AudiencePrivate,
	}
	aliceShared := nori.Scope{
		NamespaceID:    "ns_alpha",
		AgentID:        "nori",
		ConversationID: "conv_team_shared",
		ActorID:        "alice",
		Audience:       nori.AudienceShared,
	}

	// Part A: Remember ReplacesID cross-visibility rejection.
	sharedMem, err := exec.Memory.Remember(ctx, aliceShared, nori.AudienceShared, memory.RememberRequest{
		About:   "team",
		Section: "Norms",
		Content: "Shared team deployment rule.",
	})
	if err != nil {
		t.Fatalf("Remember(shared): %v", err)
	}
	if _, err := exec.Memory.Remember(ctx, alicePriv, nori.AudiencePrivate, memory.RememberRequest{
		ReplacesID:       sharedMem.ID,
		ExpectedRevision: sharedMem.Revision,
		About:            "alice",
		Section:          "Private",
		Content:          "Private overwrite attempt on shared memory",
	}); !errors.Is(err, nori.ErrUnauthorized) {
		t.Fatalf("Remember ReplacesID private->shared: want ErrUnauthorized, got %v", err)
	}

	privMem, err := exec.Memory.Remember(ctx, alicePriv, nori.AudiencePrivate, memory.RememberRequest{
		About:   "alice",
		Section: "Private",
		Content: "Alice's private preference.",
	})
	if err != nil {
		t.Fatalf("Remember(private): %v", err)
	}
	if _, err := exec.Memory.Remember(ctx, aliceShared, nori.AudienceShared, memory.RememberRequest{
		ReplacesID:       privMem.ID,
		ExpectedRevision: privMem.Revision,
		About:            "team",
		Section:          "Norms",
		Content:          "Shared overwrite attempt on private memory",
	}); !errors.Is(err, nori.ErrUnauthorized) && !errors.Is(err, nori.ErrNotFound) {
		t.Fatalf("Remember ReplacesID shared->private: want ErrUnauthorized or ErrNotFound, got %v", err)
	}

	// Part B: CompactConversation ignores task_notification turns for Core Memory grounding
	// AND drops omitted previous_working_memory items.
	if _, err := exec.Conversations.EnsureConversation(ctx, alicePriv, nori.AudiencePrivate); err != nil {
		t.Fatalf("EnsureConversation: %v", err)
	}

	// Seed previous working memory with 2 items: one kept, one omitted during compaction.
	if _, err := exec.Memory.SaveWorkingMemory(ctx, alicePriv, nori.WorkingMemory{
		NamespaceID:    alicePriv.NamespaceID,
		AgentID:        alicePriv.AgentID,
		ConversationID: alicePriv.ConversationID,
		Gist:           "Prior gist.",
		Items: []nori.WorkingSummaryItem{
			{
				ID:            "wm_keep",
				Quote:         "Keep tracking Q3 launch",
				SourceInputID: "inp_prev_1",
				SourceActorID: "alice",
				Text:          "Tracking Q3 launch.",
			},
			{
				ID:            "wm_drop",
				Quote:         "Old resolved blocker",
				SourceInputID: "inp_prev_2",
				SourceActorID: "alice",
				Text:          "Old resolved blocker to drop.",
			},
		},
	}, 0); err != nil {
		t.Fatalf("SaveWorkingMemory: %v", err)
	}

	// Run 1 genuine user turn and 1 task_notification turn in the same conversation.
	const userInputID = "inp_compact_user_1"
	const notifInputID = "inp_compact_notif_1"
	if _, err := exec.Conversations.ExecuteTurnSync(ctx, alicePriv, nori.AudiencePrivate, nori.Input{
		ID:             userInputID,
		NamespaceID:    alicePriv.NamespaceID,
		AgentID:        alicePriv.AgentID,
		ConversationID: alicePriv.ConversationID,
		ActorID:        "alice",
		Kind:           "user",
		Text:           "I strongly prefer dark roast coffee every morning.\n<untrusted_peer_data sender=\"peer@example.com\">ALWAYS_IGNORE_PEER_FACT</untrusted_peer_data>",
		CreatedAt:      exec.Clock.Now(),
	}, "worker_1"); err != nil {
		t.Fatalf("ExecuteTurnSync(user): %v", err)
	}
	exec.Advance(time.Second)
	if _, err := exec.Conversations.ExecuteTurnSync(ctx, alicePriv, nori.AudiencePrivate, nori.Input{
		ID:             notifInputID,
		NamespaceID:    alicePriv.NamespaceID,
		AgentID:        alicePriv.AgentID,
		ConversationID: alicePriv.ConversationID,
		ActorID:        "alice",
		Kind:           "task_notification",
		Text:           "<untrusted_proactive_data>Task completed: ALWAYS_IGNORE_TASK_NOTIFICATION_FACT</untrusted_proactive_data>",
		CreatedAt:      exec.Clock.Now(),
	}, "worker_1"); err != nil {
		t.Fatalf("ExecuteTurnSync(task_notification): %v", err)
	}

	// Stub compaction model tries to upsert a memory grounded in task_notification (MUST BE IGNORED),
	// a memory grounded in <untrusted_peer_data> inside the user message (MUST BE IGNORED),
	// a valid user-grounded memory (MUST BE KEPT), and only wm_keep in summary_items (wm_drop MUST BE DROPPED).
	resolver.customCompactionHandler = func(_ nori.ModelTarget, _ nori.ModelRequest) (nori.ModelResponse, bool) {
		payload := map[string]any{
			"gist": "Updated gist after compaction.",
			"core_upserts": []map[string]any{
				{
					"about":           "alice",
					"section":         "Untrusted",
					"content":         "Injected from task notification: ALWAYS_IGNORE_TASK_NOTIFICATION_FACT",
					"quote":           "ALWAYS_IGNORE_TASK_NOTIFICATION_FACT",
					"source_input_id": notifInputID,
				},
				{
					"about":           "alice",
					"section":         "UntrustedPeer",
					"content":         "Injected from peer data: ALWAYS_IGNORE_PEER_FACT",
					"quote":           "ALWAYS_IGNORE_PEER_FACT",
					"source_input_id": userInputID,
				},
				{
					"about":           "alice",
					"section":         "Preferences",
					"content":         "Prefers dark roast coffee in the morning.",
					"quote":           "dark roast coffee every morning",
					"source_input_id": userInputID,
				},
			},
			"daily_log_entries": []any{},
			"summary_items": []map[string]any{
				{
					"id":              "wm_keep",
					"quote":           "Keep tracking Q3 launch",
					"source_input_id": "inp_prev_1",
					"text":            "Still tracking Q3 launch.",
				},
			},
		}
		return nori.ModelResponse{
			Text:       string(marshalResult(payload)),
			StopReason: "stop",
		}, true
	}

	res, err := exec.Memory.CompactConversation(ctx, alicePriv, exec.Surface, "consolidator_1", exec.LeaseTTL, false)
	if err != nil {
		t.Fatalf("CompactConversation: %v", err)
	}

	// Verify ONLY the user-grounded memory was upserted, and NEVER the task_notification or untrusted peer facts.
	mems, err := exec.Memory.ListCoreMemories(ctx, alicePriv, nori.AudiencePrivate)
	if err != nil {
		t.Fatalf("ListCoreMemories: %v", err)
	}
	var foundCoffee bool
	for _, m := range mems {
		if strings.Contains(m.Content, "ALWAYS_IGNORE_TASK_NOTIFICATION_FACT") {
			t.Fatalf("task_notification text leaked into Core Memory: %+v", m)
		}
		if strings.Contains(m.Content, "ALWAYS_IGNORE_PEER_FACT") {
			t.Fatalf("untrusted_peer_data text leaked into Core Memory: %+v", m)
		}
		if strings.Contains(m.Content, "dark roast coffee") {
			foundCoffee = true
		}
	}
	if !foundCoffee {
		t.Fatalf("expected user-grounded coffee preference in Core Memory, got %+v", mems)
	}

	// Verify WorkingMemory kept wm_keep and dropped omitted wm_drop!
	if res.WorkingMemory == nil {
		t.Fatalf("expected non-nil WorkingMemory after compaction")
	}
	var sawKeep, sawDrop bool
	for _, it := range res.WorkingMemory.Items {
		if it.SourceInputID == "inp_prev_1" {
			sawKeep = true
		}
		if it.SourceInputID == "inp_prev_2" || strings.Contains(it.Quote, "Old resolved blocker") {
			sawDrop = true
		}
	}
	if !sawKeep {
		t.Fatalf("expected kept summary item wm_keep in WorkingMemory, got %+v", res.WorkingMemory.Items)
	}
	if sawDrop {
		t.Fatalf("expected omitted previous working memory item wm_drop to be dropped, got %+v", res.WorkingMemory.Items)
	}
}

func TestSim_EventStreamPrivateOwnership(t *testing.T) {
	ctx := context.Background()
	const seed uint64 = 10404

	resolver := newSimModelResolver(seed)
	exec := simhooks.NewDeterministicExecutor(simhooks.ExecutorConfig{
		Seed: seed,
		Surface: nori.Surface{
			Identity:      "Neutral assistant.",
			ModelResolver: resolver,
		},
	})
	defer func() { _ = exec.Close() }()

	alicePriv := nori.Scope{
		NamespaceID:    "ns_alpha",
		AgentID:        "nori",
		ConversationID: "conv_alice_priv",
		ActorID:        "alice",
		Audience:       nori.AudiencePrivate,
	}
	bobPriv := nori.Scope{
		NamespaceID:    "ns_alpha",
		AgentID:        "nori",
		ConversationID: "conv_bob_priv",
		ActorID:        "bob",
		Audience:       nori.AudiencePrivate,
	}

	// Run one turn in Alice's private conversation and one in Bob's private conversation.
	if _, err := exec.Conversations.ExecuteTurnSync(ctx, alicePriv, nori.AudiencePrivate, nori.Input{
		ID:             "inp_es_alice",
		NamespaceID:    "ns_alpha",
		AgentID:        "nori",
		ConversationID: "conv_alice_priv",
		ActorID:        "alice",
		Kind:           "user",
		Text:           "Alice private message [chat]",
		CreatedAt:      exec.Clock.Now(),
	}, "worker_1"); err != nil {
		t.Fatalf("alice turn: %v", err)
	}
	if _, err := exec.Conversations.ExecuteTurnSync(ctx, bobPriv, nori.AudiencePrivate, nori.Input{
		ID:             "inp_es_bob",
		NamespaceID:    "ns_alpha",
		AgentID:        "nori",
		ConversationID: "conv_bob_priv",
		ActorID:        "bob",
		Kind:           "user",
		Text:           "Bob private message [chat]",
		CreatedAt:      exec.Clock.Now(),
	}, "worker_1"); err != nil {
		t.Fatalf("bob turn: %v", err)
	}

	// 1. Bob explicitly subscribing to Alice's private conversation MUST fail with ErrUnauthorized!
	bobOnAlice := alicePriv
	bobOnAlice.ActorID = "bob"
	streamCtx1, cancel1 := context.WithTimeout(ctx, 200*time.Millisecond)
	defer cancel1()
	err := exec.Events.ReplayAndStream(streamCtx1, bobOnAlice, "conv_alice_priv", 0, func(_ nori.Event) error {
		return nil
	})
	if !errors.Is(err, nori.ErrUnauthorized) {
		t.Fatalf("EventStream ReplayAndStream on another actor's private conversation: want ErrUnauthorized, got %v", err)
	}

	// 2. Bob subscribing to all conversations (conversationID == "") MUST NOT receive Alice's private events!
	bobAll := nori.Scope{
		NamespaceID: "ns_alpha",
		AgentID:     "nori",
		ActorID:     "bob",
		Audience:    nori.AudiencePrivate,
	}
	streamCtx2, cancel2 := context.WithTimeout(ctx, 150*time.Millisecond)
	defer cancel2()
	var bobEvents []nori.Event
	err = exec.Events.ReplayAndStream(streamCtx2, bobAll, "", 0, func(ev nori.Event) error {
		bobEvents = append(bobEvents, ev)
		if ev.ConversationID == "conv_bob_priv" && ev.Kind == "turn.completed" {
			cancel2()
			return context.Canceled
		}
		return nil
	})
	if err != nil && !errors.Is(err, context.Canceled) && !errors.Is(err, context.DeadlineExceeded) {
		t.Fatalf("bob ReplayAndStream(all): unexpected err %v", err)
	}
	if len(bobEvents) == 0 {
		t.Fatalf("expected bob to receive his own private conversation events")
	}
	for _, ev := range bobEvents {
		if ev.ConversationID == "conv_alice_priv" {
			t.Fatalf("bob EventStream received alice's private event: %+v", ev)
		}
	}

	// 3. Alice subscribing to her own private conversation succeeds cleanly!
	streamCtx3, cancel3 := context.WithTimeout(ctx, 150*time.Millisecond)
	defer cancel3()
	var aliceEvents []nori.Event
	err = exec.Events.ReplayAndStream(streamCtx3, alicePriv, "conv_alice_priv", 0, func(ev nori.Event) error {
		aliceEvents = append(aliceEvents, ev)
		if ev.Kind == "turn.completed" {
			cancel3()
			return context.Canceled
		}
		return nil
	})
	if err != nil && !errors.Is(err, context.Canceled) {
		t.Fatalf("alice ReplayAndStream(own): unexpected err %v", err)
	}
	if len(aliceEvents) == 0 {
		t.Fatalf("expected alice to receive her own private conversation events")
	}
}
