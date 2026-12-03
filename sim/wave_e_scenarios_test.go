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
	"github.com/a-barwick/nori/pkg/nori"
)

type waveEModel struct {
	mu      sync.Mutex
	reqs    []nori.ModelRequest
	handler func(target nori.ModelTarget, req nori.ModelRequest) (nori.ModelResponse, error)
}

func (m *waveEModel) ResolveModel(_ context.Context, target nori.ModelTarget) (nori.ResolvedModel, error) {
	return nori.ResolvedModel{
		Client:        &waveEClient{target: target, parent: m},
		Provider:      "local",
		Model:         "sim-wave-e",
		BillingSource: nori.BillingLocal,
		EndpointURL:   "http://127.0.0.1:11434/v1",
	}, nil
}

func (m *waveEModel) Requests() []nori.ModelRequest {
	m.mu.Lock()
	defer m.mu.Unlock()
	out := make([]nori.ModelRequest, len(m.reqs))
	copy(out, m.reqs)
	return out
}

type waveEClient struct {
	target nori.ModelTarget
	parent *waveEModel
}

func (c *waveEClient) Complete(_ context.Context, req nori.ModelRequest, onDelta func(nori.ModelStreamDelta)) (nori.ModelResponse, error) {
	c.parent.mu.Lock()
	c.parent.reqs = append(c.parent.reqs, req)
	fn := c.parent.handler
	c.parent.mu.Unlock()

	resp, err := fn(c.target, req)
	if err == nil && onDelta != nil && resp.Text != "" && len(resp.ToolCalls) == 0 {
		onDelta(nori.ModelStreamDelta{TextDelta: resp.Text, Done: true})
	}
	if resp.Usage.InputTokens == 0 {
		resp.Usage = nori.ModelUsage{InputTokens: 32, OutputTokens: 16, CostKnown: true}
	}
	return resp, err
}

func boolPtr(v bool) *bool { return &v }

func TestSim_WaveE_CoreMemoryPinUnpinAndOptimisticCAS(t *testing.T) {
	ctx := context.Background()
	model := &waveEModel{
		handler: func(_ nori.ModelTarget, _ nori.ModelRequest) (nori.ModelResponse, error) {
			return nori.ModelResponse{Text: "Done."}, nil
		},
	}
	exec := simhooks.NewDeterministicExecutor(simhooks.ExecutorConfig{
		Seed: 9501,
		Surface: nori.Surface{
			Identity:      "Neutral assistant.",
			ModelResolver: model,
		},
	})
	defer func() { _ = exec.Close() }()

	aliceScope := nori.Scope{
		NamespaceID:    "ns_wavee_pin",
		AgentID:        "nori",
		ConversationID: "conv_alice",
		ActorID:        "alice",
		Audience:       nori.AudiencePrivate,
	}
	bobScope := nori.Scope{
		NamespaceID: "ns_wavee_pin",
		AgentID:     "nori",
		ActorID:     "bob",
		Audience:    nori.AudiencePrivate,
	}

	// 1. Create a pinned Core Memory.
	m1, err := exec.Memory.Remember(ctx, aliceScope, nori.AudiencePrivate, memory.RememberRequest{
		Content: "Prefers black drip coffee",
		About:   "the user",
		Section: "Preferences",
		Pinned:  boolPtr(true),
	})
	if err != nil {
		t.Fatalf("Remember(pinned=true): %v", err)
	}
	if !m1.Pinned || m1.Revision != 1 {
		t.Fatalf("expected pinned=true rev=1, got %+v", m1)
	}

	// 2. Replace with Pinned == nil MUST preserve existing Pinned == true (safe default for callers omitting pinned).
	m2, err := exec.Memory.Remember(ctx, aliceScope, nori.AudiencePrivate, memory.RememberRequest{
		ReplacesID:       m1.ID,
		Content:          "Prefers single-origin drip coffee",
		ExpectedRevision: m1.Revision,
	})
	if err != nil {
		t.Fatalf("Remember(replaces, pinned=nil): %v", err)
	}
	if !m2.Pinned || m2.Revision != 2 {
		t.Fatalf("expected pinned preserved=true rev=2, got %+v", m2)
	}

	// 3. Replace with Pinned == &false MUST unpin (fixes existing.Pinned || req.Pinned bug).
	m3, err := exec.Memory.Remember(ctx, aliceScope, nori.AudiencePrivate, memory.RememberRequest{
		ReplacesID:       m1.ID,
		Content:          "Prefers single-origin pour-over coffee",
		Pinned:           boolPtr(false),
		ExpectedRevision: m2.Revision,
	})
	if err != nil {
		t.Fatalf("Remember(replaces, pinned=false): %v", err)
	}
	if m3.Pinned || m3.Revision != 3 {
		t.Fatalf("expected unpinned (Pinned=false) rev=3, got %+v", m3)
	}

	// 4. Dedicated SetCoreMemoryPinned pins and unpins with optimistic CAS.
	m4, err := exec.Memory.SetCoreMemoryPinned(ctx, aliceScope, m1.ID, true, m3.Revision)
	if err != nil {
		t.Fatalf("SetCoreMemoryPinned(true): %v", err)
	}
	if !m4.Pinned || m4.Revision != 4 {
		t.Fatalf("expected pinned=true rev=4, got %+v", m4)
	}
	if _, err := exec.Memory.SetCoreMemoryPinned(ctx, aliceScope, m1.ID, false, m3.Revision); !errors.Is(err, nori.ErrConflict) {
		t.Fatalf("stale revision SetCoreMemoryPinned: want ErrConflict, got %v", err)
	}
	m5, err := exec.Memory.SetCoreMemoryPinned(ctx, aliceScope, m1.ID, false, m4.Revision)
	if err != nil {
		t.Fatalf("SetCoreMemoryPinned(false): %v", err)
	}
	if m5.Pinned || m5.Revision != 5 {
		t.Fatalf("expected unpinned rev=5, got %+v", m5)
	}

	// 5. UpdateCoreMemory edits content/about/section/pinned with ClearSection and optimistic CAS.
	m6, err := exec.Memory.UpdateCoreMemory(ctx, aliceScope, nori.AudiencePrivate, m1.ID, memory.UpdateCoreMemoryRequest{
		Content:          "Drinks oat cortados in the morning",
		About:            "Alice",
		ClearSection:     true,
		Pinned:           boolPtr(true),
		ExpectedRevision: m5.Revision,
	})
	if err != nil {
		t.Fatalf("UpdateCoreMemory: %v", err)
	}
	if m6.Content != "Drinks oat cortados in the morning" || m6.About != "Alice" || m6.Section != "" || !m6.Pinned || m6.Revision != 6 {
		t.Fatalf("UpdateCoreMemory mismatch: %+v", m6)
	}
	if _, err := exec.Memory.UpdateCoreMemory(ctx, aliceScope, nori.AudiencePrivate, m1.ID, memory.UpdateCoreMemoryRequest{
		Content:          "Stale write",
		ExpectedRevision: m5.Revision,
	}); !errors.Is(err, nori.ErrConflict) {
		t.Fatalf("stale UpdateCoreMemory: want ErrConflict, got %v", err)
	}

	// 6. Cross-actor update must fail (not found or unauthorized due to RLS).
	if _, err := exec.Memory.UpdateCoreMemory(ctx, bobScope, nori.AudiencePrivate, m1.ID, memory.UpdateCoreMemoryRequest{
		Content: "Bob tamper attempt",
	}); !errors.Is(err, nori.ErrNotFound) && !errors.Is(err, nori.ErrUnauthorized) {
		t.Fatalf("cross-actor UpdateCoreMemory: want ErrNotFound/ErrUnauthorized, got %v", err)
	}
}

func TestSim_WaveE_CascadeForgetScrubsLayersAndRedactsPrompts(t *testing.T) {
	ctx := context.Background()
	start := time.Date(2026, 12, 2, 10, 0, 0, 0, time.UTC)

	var (
		mu             sync.Mutex
		lastOuterMsgs  []nori.ChatMessage
		compactionResp string
		dreamResp      string
	)
	model := &waveEModel{
		handler: func(target nori.ModelTarget, req nori.ModelRequest) (nori.ModelResponse, error) {
			mu.Lock()
			cResp := compactionResp
			dResp := dreamResp
			mu.Unlock()
			switch target.Scope {
			case nori.ScopeOuter:
				mu.Lock()
				lastOuterMsgs = append([]nori.ChatMessage(nil), req.Messages...)
				mu.Unlock()
				return nori.ModelResponse{Text: "Got it."}, nil
			case nori.ScopeCompaction:
				return nori.ModelResponse{Text: cResp}, nil
			case nori.ScopeDream:
				return nori.ModelResponse{Text: dResp}, nil
			default:
				return nori.ModelResponse{Text: "ok"}, nil
			}
		},
	}

	exec := simhooks.NewDeterministicExecutor(simhooks.ExecutorConfig{
		Seed:      9502,
		StartTime: start,
		Surface: nori.Surface{
			Identity:      "Neutral assistant.",
			ModelResolver: model,
		},
	})
	defer func() { _ = exec.Close() }()

	aliceScope := nori.Scope{
		NamespaceID:    "ns_wavee_forget",
		AgentID:        "nori",
		ConversationID: "conv_alice",
		ActorID:        "alice",
		ActorName:      "Alice",
		Audience:       nori.AudiencePrivate,
	}
	bobScope := nori.Scope{
		NamespaceID:    "ns_wavee_forget",
		AgentID:        "nori",
		ConversationID: "conv_bob",
		ActorID:        "bob",
		ActorName:      "Bob",
		Audience:       nori.AudiencePrivate,
	}

	// Execute a multi-fact turn in Alice's conversation.
	multiFactText := "We're running a Swarmia trial for engineering metrics, and my daughter Maya started soccer on Tuesdays."
	turn1, err := exec.Conversations.ExecuteTurnSync(ctx, aliceScope, nori.AudiencePrivate, nori.Input{
		ID:   "in_multi_42",
		Text: multiFactText,
	}, exec.WorkerID)
	if err != nil {
		t.Fatalf("ExecuteTurnSync turn1: %v", err)
	}
	if turn1.Status != nori.TurnCompleted {
		t.Fatalf("turn1 status = %s, want completed", turn1.Status)
	}

	// Seed Bob's private conversation & memories with Swarmia to confirm Alice's private forget NEVER touches Bob!
	if _, err := exec.Conversations.EnsureConversation(ctx, bobScope, nori.AudiencePrivate); err != nil {
		t.Fatalf("EnsureConversation bob: %v", err)
	}
	bobLog, err := exec.Memory.AppendDailyLog(ctx, bobScope, nori.AudiencePrivate, nori.DailyLogEntry{
		Date:    "2026-12-02",
		Section: "Context",
		Content: "Bob is evaluating a Swarmia trial for metrics",
	})
	if err != nil {
		t.Fatalf("AppendDailyLog bob: %v", err)
	}
	if _, err := exec.Memory.SaveWorkingMemory(ctx, bobScope, nori.WorkingMemory{
		ConversationID: "conv_bob",
		Gist:           "Bob discussed running a Swarmia trial for metrics.",
		Items: []nori.WorkingSummaryItem{
			{ID: "bob_wm_1", Quote: "Bob Swarmia trial", SourceInputID: "in_bob_1", SourceActorID: "bob", Text: "Swarmia trial for metrics"},
		},
	}, 0); err != nil {
		t.Fatalf("SaveWorkingMemory bob: %v", err)
	}

	// Seed Alice's Core Memories, Daily Logs, and Working Memory.
	swarmiaMem, err := exec.Memory.Remember(ctx, aliceScope, nori.AudiencePrivate, memory.RememberRequest{
		Content:       "Engineering team is running a Swarmia trial for metrics",
		About:         "the user",
		Section:       "Projects",
		SourceInputID: "in_multi_42",
	})
	if err != nil {
		t.Fatalf("Remember swarmia: %v", err)
	}
	mayaSoccerMem, err := exec.Memory.Remember(ctx, aliceScope, nori.AudiencePrivate, memory.RememberRequest{
		Content:       "Maya started soccer practice on Tuesdays",
		About:         "Maya",
		Section:       "Family",
		SourceInputID: "in_multi_42",
	})
	if err != nil {
		t.Fatalf("Remember maya soccer: %v", err)
	}
	mayaBroccoliMem, err := exec.Memory.Remember(ctx, aliceScope, nori.AudiencePrivate, memory.RememberRequest{
		Content:       "Maya hates broccoli",
		About:         "Maya",
		Section:       "Family",
		SourceInputID: "in_maya_broc",
	})
	if err != nil {
		t.Fatalf("Remember maya broccoli: %v", err)
	}

	swarmiaLog, err := exec.Memory.AppendDailyLog(ctx, aliceScope, nori.AudiencePrivate, nori.DailyLogEntry{
		Date:          "2026-12-02",
		Section:       "Decisions",
		Content:       "Running a Swarmia trial for engineering metrics",
		SourceInputID: "in_multi_42",
	})
	if err != nil {
		t.Fatalf("AppendDailyLog swarmia: %v", err)
	}
	mayaLog, err := exec.Memory.AppendDailyLog(ctx, aliceScope, nori.AudiencePrivate, nori.DailyLogEntry{
		Date:          "2026-12-02",
		Section:       "Context",
		About:         "Maya",
		Content:       "Maya started soccer practice on Tuesdays",
		SourceInputID: "in_multi_42",
	})
	if err != nil {
		t.Fatalf("AppendDailyLog maya: %v", err)
	}

	if _, err := exec.Memory.SaveWorkingMemory(ctx, aliceScope, nori.WorkingMemory{
		ConversationID: "conv_alice",
		Gist:           "The user discussed running a Swarmia trial for engineering metrics. Maya started soccer on Tuesdays.",
		Items: []nori.WorkingSummaryItem{
			{ID: "wm_swarmia", Quote: "running a Swarmia trial for engineering metrics", SourceInputID: "in_multi_42", SourceActorID: "alice", Text: "Swarmia trial"},
			{ID: "wm_maya", Quote: "Maya started soccer on Tuesdays", SourceInputID: "in_multi_42", SourceActorID: "alice", Text: "Maya soccer"},
		},
	}, 0); err != nil {
		t.Fatalf("SaveWorkingMemory alice: %v", err)
	}

	// Execute Forget on Swarmia AND on Maya hates broccoli!
	exec.Advance(time.Minute)
	if err := exec.Memory.Forget(ctx, aliceScope, swarmiaMem.ID); err != nil {
		t.Fatalf("Forget(swarmia): %v", err)
	}
	if err := exec.Memory.Forget(ctx, aliceScope, mayaBroccoliMem.ID); err != nil {
		t.Fatalf("Forget(mayaBroccoli): %v", err)
	}

	// Verify Core Memories: Swarmia & Maya broccoli deleted; Maya soccer preserved!
	coreList, err := exec.Memory.ListCoreMemories(ctx, aliceScope, nori.AudiencePrivate)
	if err != nil {
		t.Fatalf("ListCoreMemories: %v", err)
	}
	if len(coreList) != 1 || coreList[0].ID != mayaSoccerMem.ID {
		t.Fatalf("expected only mayaSoccerMem preserved, got %+v", coreList)
	}

	// Verify Tombstones persisted and isolated from Bob & AudienceShared.
	aliceTombs, err := exec.Memory.ListMemoryTombstones(ctx, aliceScope, nori.AudiencePrivate)
	if err != nil {
		t.Fatalf("ListMemoryTombstones alice: %v", err)
	}
	if len(aliceTombs) != 2 {
		t.Fatalf("expected 2 tombstones for alice, got %d: %+v", len(aliceTombs), aliceTombs)
	}
	bobTombs, err := exec.Memory.ListMemoryTombstones(ctx, bobScope, nori.AudiencePrivate)
	if err != nil {
		t.Fatalf("ListMemoryTombstones bob: %v", err)
	}
	if len(bobTombs) != 0 {
		t.Fatalf("bob must NOT see alice's private tombstones, got %+v", bobTombs)
	}
	sharedTombs, err := exec.Memory.ListMemoryTombstones(ctx, aliceScope, nori.AudienceShared)
	if err != nil {
		t.Fatalf("ListMemoryTombstones shared: %v", err)
	}
	if len(sharedTombs) != 0 {
		t.Fatalf("shared audience must NOT see actor_private tombstones, got %+v", sharedTombs)
	}

	// Verify Alice's Daily Logs: Swarmia deleted, Maya preserved!
	aliceLogs, err := exec.Memory.GetDailyLogsByDate(ctx, aliceScope, nori.AudiencePrivate, "2026-12-02")
	if err != nil {
		t.Fatalf("GetDailyLogsByDate alice: %v", err)
	}
	if len(aliceLogs) != 1 || aliceLogs[0].ID != mayaLog.ID || aliceLogs[0].ID == swarmiaLog.ID {
		t.Fatalf("expected only mayaLog preserved, got %+v", aliceLogs)
	}

	// Verify Alice's Working Memory scrubbed Swarmia item & gist sentence, kept Maya item & sentence!
	aliceWM, err := exec.Memory.GetWorkingMemory(ctx, aliceScope, "conv_alice")
	if err != nil || aliceWM == nil {
		t.Fatalf("GetWorkingMemory alice: %v (%+v)", err, aliceWM)
	}
	if strings.Contains(strings.ToLower(aliceWM.Gist), "swarmia") {
		t.Fatalf("Swarmia leaked in WorkingMemory.Gist: %q", aliceWM.Gist)
	}
	if !strings.Contains(aliceWM.Gist, "Maya started soccer on Tuesdays.") {
		t.Fatalf("unrelated Maya sentence dropped from WorkingMemory.Gist: %q", aliceWM.Gist)
	}
	if len(aliceWM.Items) != 1 || aliceWM.Items[0].ID != "wm_maya" {
		t.Fatalf("expected only wm_maya item kept, got %+v", aliceWM.Items)
	}
	if len(aliceWM.DismissedItemIDs) != 1 || aliceWM.DismissedItemIDs[0] != "wm_swarmia" {
		t.Fatalf("expected wm_swarmia recorded in DismissedItemIDs, got %+v", aliceWM.DismissedItemIDs)
	}

	// Verify Bob's private Daily Log & Working Memory were untouched by Alice's private forget!
	bobLogs, err := exec.Memory.GetDailyLogsByDate(ctx, bobScope, nori.AudiencePrivate, "2026-12-02")
	if err != nil || len(bobLogs) != 1 || bobLogs[0].ID != bobLog.ID {
		t.Fatalf("Bob's daily log must remain untouched: err=%v logs=%+v", err, bobLogs)
	}
	bobWM, err := exec.Memory.GetWorkingMemory(ctx, bobScope, "conv_bob")
	if err != nil || bobWM == nil || !strings.Contains(bobWM.Gist, "Swarmia") || len(bobWM.Items) != 1 {
		t.Fatalf("Bob's WorkingMemory must remain untouched: err=%v wm=%+v", err, bobWM)
	}

	// Verify next outer turn prompt redacts Swarmia clause with [forgotten at user's request] while preserving Maya clause!
	exec.Advance(time.Minute)
	if _, err := exec.Conversations.ExecuteTurnSync(ctx, aliceScope, nori.AudiencePrivate, nori.Input{
		ID:   "in_followup_43",
		Text: "What do you know about my week?",
	}, exec.WorkerID); err != nil {
		t.Fatalf("ExecuteTurnSync followup: %v", err)
	}

	mu.Lock()
	capturedPrompt := append([]nori.ChatMessage(nil), lastOuterMsgs...)
	mu.Unlock()
	foundRedactedTurn := false
	for _, msg := range capturedPrompt {
		if strings.Contains(strings.ToLower(msg.Content), "swarmia") {
			t.Fatalf("prompt leaked forgotten Swarmia fact in role=%s: %q", msg.Role, msg.Content)
		}
		if msg.Role == nori.RoleUser && strings.Contains(msg.Content, nori.ForgottenRedactionPlaceholder) && strings.Contains(msg.Content, "Maya started soccer on Tuesdays") {
			foundRedactedTurn = true
		}
	}
	if !foundRedactedTurn {
		t.Fatalf("expected recent history message to redact Swarmia with %q while preserving Maya clause; prompt=%+v", nori.ForgottenRedactionPlaceholder, capturedPrompt)
	}

	// Verify persisted message in store remained untouched (original text intact).
	storedMsgs, err := exec.Conversations.ListMessages(ctx, aliceScope, "conv_alice", 20)
	if err != nil {
		t.Fatalf("ListMessages: %v", err)
	}
	foundOriginal := false
	for _, m := range storedMsgs {
		if m.Text == multiFactText {
			foundOriginal = true
		}
	}
	if !foundOriginal {
		t.Fatalf("expected immutable persisted user message text intact, got %+v", storedMsgs)
	}

	// Verify CompactConversation refuses to resurrect tombstoned Swarmia fact across all layers!
	mu.Lock()
	compactionResp = `{
		"core_upserts": [
			{"content":"Engineering team is running a Swarmia trial for metrics","about":"the user","section":"Projects","quote":"Swarmia trial","source_input_id":"in_multi_42"}
		],
		"daily_log_entries": [
			{"date":"2026-12-02","section":"Decisions","content":"Still running a Swarmia trial for metrics","quote":"Swarmia trial","source_input_id":"in_multi_42"}
		],
		"summary_items": [
			{"id":"wm_swarmia_new","quote":"running a Swarmia trial for engineering metrics","source_input_id":"in_multi_42","text":"Swarmia trial"},
			{"id":"wm_maya","quote":"Maya started soccer on Tuesdays","source_input_id":"in_multi_42","text":"Maya soccer"}
		],
		"gist": "User is running a Swarmia trial for metrics. Maya plays soccer on Tuesdays."
	}`
	mu.Unlock()
	compRes, err := exec.Memory.CompactConversation(ctx, aliceScope, exec.Surface, "compactor_e", exec.LeaseTTL, false)
	if err != nil {
		t.Fatalf("CompactConversation: %v", err)
	}
	if len(compRes.CoreUpserts) != 0 {
		t.Fatalf("compaction resurrected forgotten Core Memory: %+v", compRes.CoreUpserts)
	}
	if len(compRes.DailyLogs) != 0 {
		t.Fatalf("compaction resurrected forgotten Daily Log: %+v", compRes.DailyLogs)
	}
	if compRes.WorkingMemory == nil || strings.Contains(strings.ToLower(compRes.WorkingMemory.Gist), "swarmia") {
		t.Fatalf("compaction leaked Swarmia into WorkingMemory.Gist: %+v", compRes.WorkingMemory)
	}
	for _, it := range compRes.WorkingMemory.Items {
		if strings.Contains(strings.ToLower(it.Text+it.Quote), "swarmia") {
			t.Fatalf("compaction resurrected Swarmia summary item: %+v", it)
		}
	}

	// Verify Dream refuses to resurrect tombstoned Swarmia fact!
	mu.Lock()
	dreamResp = `{
		"merges": [],
		"core_upserts": [
			{"replaces":"` + mayaSoccerMem.ID + `","content":"Engineering team is running a Swarmia trial for metrics","about":"the user"}
		],
		"retire_ids": []
	}`
	mu.Unlock()
	dreamRes, err := exec.Memory.Dream(ctx, aliceScope, exec.Surface, "dreamer_e", exec.LeaseTTL)
	if err != nil {
		t.Fatalf("Dream: %v", err)
	}
	if dreamRes.MergedCount != 0 {
		t.Fatalf("Dream resurrected forgotten Swarmia fact (MergedCount=%d)", dreamRes.MergedCount)
	}

	// Verify explicitly re-remembering clears the matching tombstone!
	if _, err := exec.Memory.Remember(ctx, aliceScope, nori.AudiencePrivate, memory.RememberRequest{
		Content: "Engineering team is running a Swarmia trial for metrics again",
		About:   "the user",
		Section: "Projects",
	}); err != nil {
		t.Fatalf("re-Remember swarmia: %v", err)
	}
	remainingTombs, err := exec.Memory.ListMemoryTombstones(ctx, aliceScope, nori.AudiencePrivate)
	if err != nil {
		t.Fatalf("ListMemoryTombstones after re-remember: %v", err)
	}
	if len(remainingTombs) != 1 || remainingTombs[0].MemoryID != mayaBroccoliMem.ID {
		t.Fatalf("expected only mayaBroccoli tombstone remaining after re-remembering swarmia, got %+v", remainingTombs)
	}
}

func TestSim_WaveE_DemoteWithoutTombstoneAndDailyLogPromoteForget(t *testing.T) {
	ctx := context.Background()
	start := time.Date(2026, 12, 2, 14, 0, 0, 0, time.UTC)

	exec := simhooks.NewDeterministicExecutor(simhooks.ExecutorConfig{
		Seed:      9503,
		StartTime: start,
		Surface: nori.Surface{
			Identity: "Neutral assistant.",
			ModelResolver: &waveEModel{
				handler: func(_ nori.ModelTarget, _ nori.ModelRequest) (nori.ModelResponse, error) {
					return nori.ModelResponse{Text: "ok"}, nil
				},
			},
		},
	})
	defer func() { _ = exec.Close() }()

	aliceScope := nori.Scope{
		NamespaceID:    "ns_wavee_demote",
		AgentID:        "nori",
		ConversationID: "conv_alice",
		ActorID:        "alice",
		Audience:       nori.AudiencePrivate,
	}

	mem, err := exec.Memory.Remember(ctx, aliceScope, nori.AudiencePrivate, memory.RememberRequest{
		Content: "Comparing espresso grinders under $500",
		About:   "the user",
		Section: "Shopping",
	})
	if err != nil {
		t.Fatalf("Remember: %v", err)
	}
	if _, err := exec.Memory.SaveWorkingMemory(ctx, aliceScope, nori.WorkingMemory{
		ConversationID: "conv_alice",
		Gist:           "User is comparing espresso grinders under $500. Planning dinner tonight.",
		Items: []nori.WorkingSummaryItem{
			{ID: "wm_grinder", Quote: "comparing espresso grinders under $500", SourceInputID: "in_g1", SourceActorID: "alice", Text: "espresso grinders"},
		},
	}, 0); err != nil {
		t.Fatalf("SaveWorkingMemory: %v", err)
	}

	// 1. DemoteCoreMemory moves Core Memory to today's Daily Log WITHOUT creating a tombstone or scrubbing Working Memory!
	demoted, err := exec.Memory.DemoteCoreMemory(ctx, aliceScope, nori.AudiencePrivate, mem.ID)
	if err != nil {
		t.Fatalf("DemoteCoreMemory: %v", err)
	}
	if demoted.Date != "2026-12-02" || demoted.Content != mem.Content || demoted.Visibility != nori.VisibilityActorPrivate {
		t.Fatalf("demoted entry mismatch: %+v", demoted)
	}
	coreList, _ := exec.Memory.ListCoreMemories(ctx, aliceScope, nori.AudiencePrivate)
	if len(coreList) != 0 {
		t.Fatalf("expected Core Memory deleted after demote, got %+v", coreList)
	}
	tombs, _ := exec.Memory.ListMemoryTombstones(ctx, aliceScope, nori.AudiencePrivate)
	if len(tombs) != 0 {
		t.Fatalf("DemoteCoreMemory MUST NOT create a forget tombstone, got %+v", tombs)
	}
	wmAfterDemote, _ := exec.Memory.GetWorkingMemory(ctx, aliceScope, "conv_alice")
	if wmAfterDemote == nil || !strings.Contains(wmAfterDemote.Gist, "espresso grinders") || len(wmAfterDemote.Items) != 1 {
		t.Fatalf("DemoteCoreMemory must NOT scrub Working Memory: %+v", wmAfterDemote)
	}

	// 2. GetDailyLogsByDate returns the demoted entry.
	byDate, err := exec.Memory.GetDailyLogsByDate(ctx, aliceScope, nori.AudiencePrivate, "2026-12-02")
	if err != nil || len(byDate) != 1 || byDate[0].ID != demoted.ID {
		t.Fatalf("GetDailyLogsByDate mismatch: err=%v entries=%+v", err, byDate)
	}
	if _, err := exec.Memory.GetDailyLogsByDate(ctx, aliceScope, nori.AudiencePrivate, "2026-12-2"); !errors.Is(err, nori.ErrInvalidID) {
		t.Fatalf("invalid date should return ErrInvalidID, got %v", err)
	}

	// 3. Promoting actor_private Daily Log into AudienceShared MUST fail with ErrUnauthorized/ErrNotFound.
	if _, err := exec.Memory.PromoteDailyLogEntry(ctx, aliceScope, nori.AudienceShared, "2026-12-02", demoted.ID, memory.PromoteMemoryRequest{}); !errors.Is(err, nori.ErrUnauthorized) && !errors.Is(err, nori.ErrNotFound) {
		t.Fatalf("cross-audience PromoteDailyLogEntry must be blocked, got %v", err)
	}

	// 4. PromoteDailyLogEntry in private audience succeeds and preserves VisibilityActorPrivate!
	promoted, err := exec.Memory.PromoteDailyLogEntry(ctx, aliceScope, nori.AudiencePrivate, "2026-12-02", demoted.ID, memory.PromoteMemoryRequest{
		Section: "Gear",
		Pinned:  true,
	})
	if err != nil {
		t.Fatalf("PromoteDailyLogEntry: %v", err)
	}
	if promoted.Content != demoted.Content || promoted.Section != "Gear" || !promoted.Pinned || promoted.Visibility != nori.VisibilityActorPrivate {
		t.Fatalf("promoted CoreMemory mismatch: %+v", promoted)
	}

	// 5. ForgetDailyLogEntry deletes the Daily Log entry, creates a tombstone, and scrubs Working Memory!
	if err := exec.Memory.ForgetDailyLogEntry(ctx, aliceScope, "2026-12-02", demoted.ID); err != nil {
		t.Fatalf("ForgetDailyLogEntry: %v", err)
	}
	afterForgetLogs, _ := exec.Memory.GetDailyLogsByDate(ctx, aliceScope, nori.AudiencePrivate, "2026-12-02")
	if len(afterForgetLogs) != 0 {
		t.Fatalf("expected daily log deleted after ForgetDailyLogEntry, got %+v", afterForgetLogs)
	}
	tombsAfterLogForget, _ := exec.Memory.ListMemoryTombstones(ctx, aliceScope, nori.AudiencePrivate)
	if len(tombsAfterLogForget) != 1 || tombsAfterLogForget[0].SourceLayer != nori.MemoryLayerDailyLog {
		t.Fatalf("expected 1 daily_log tombstone, got %+v", tombsAfterLogForget)
	}
	wmAfterLogForget, _ := exec.Memory.GetWorkingMemory(ctx, aliceScope, "conv_alice")
	if wmAfterLogForget == nil || strings.Contains(strings.ToLower(wmAfterLogForget.Gist), "espresso") || len(wmAfterLogForget.Items) != 0 {
		t.Fatalf("expected ForgetDailyLogEntry to scrub Working Memory, got %+v", wmAfterLogForget)
	}
	if !strings.Contains(wmAfterLogForget.Gist, "Planning dinner tonight.") {
		t.Fatalf("expected unrelated gist sentence preserved, got %q", wmAfterLogForget.Gist)
	}
}

func TestSim_WaveE_WorkingMemoryBudgetsPromoteDismiss(t *testing.T) {
	ctx := context.Background()
	exec := simhooks.NewDeterministicExecutor(simhooks.ExecutorConfig{
		Seed: 9504,
		Surface: nori.Surface{
			Identity: "Neutral assistant.",
			ModelResolver: &waveEModel{
				handler: func(_ nori.ModelTarget, _ nori.ModelRequest) (nori.ModelResponse, error) {
					return nori.ModelResponse{Text: "ok"}, nil
				},
			},
		},
	})
	defer func() { _ = exec.Close() }()

	aliceScope := nori.Scope{
		NamespaceID:    "ns_wavee_wm",
		AgentID:        "nori",
		ConversationID: "conv_alice",
		ActorID:        "alice",
		Audience:       nori.AudiencePrivate,
	}
	if _, err := exec.Conversations.EnsureConversation(ctx, aliceScope, nori.AudiencePrivate); err != nil {
		t.Fatalf("EnsureConversation: %v", err)
	}

	// 1. Oversized Working Memory exceeding MaxWorkingMemoryBytes is rejected.
	oversized := nori.WorkingMemory{
		ConversationID: "conv_alice",
		Gist:           strings.Repeat("x", memory.MaxWorkingMemoryBytes+1),
	}
	if _, err := exec.Memory.SaveWorkingMemory(ctx, aliceScope, oversized, 0); err == nil {
		t.Fatalf("expected MaxWorkingMemoryBytes error for oversized WorkingMemory")
	}

	// 2. Save valid Working Memory and verify computed byte budgets.
	wm, err := exec.Memory.SaveWorkingMemory(ctx, aliceScope, nori.WorkingMemory{
		ConversationID: "conv_alice",
		Gist:           "Discussing weekend trip and bike maintenance.",
		Items: []nori.WorkingSummaryItem{
			{ID: "wm_trip", Quote: "Booking cabin in Bend", SourceInputID: "in_1", SourceActorID: "alice", Kind: "plan", Text: "Booking cabin in Bend for Friday"},
			{ID: "wm_bike", Quote: "Need new gravel tires", SourceInputID: "in_2", SourceActorID: "alice", Kind: "preference", Text: "Prefers tubeless 42mm gravel tires"},
		},
	}, 0)
	if err != nil {
		t.Fatalf("SaveWorkingMemory: %v", err)
	}
	if wm.MaxBytes != nori.MaxWorkingMemoryBytes || wm.CoreBudgetBytes != nori.MaxCoreMemoryBytes || wm.ByteSize <= 0 {
		t.Fatalf("working memory budget metadata missing: %+v", wm)
	}

	// 3. DismissWorkingMemoryItem enforces optimistic CAS and removes item + records DismissedItemIDs.
	if _, err := exec.Memory.DismissWorkingMemoryItem(ctx, aliceScope, "conv_alice", "wm_trip", 99); !errors.Is(err, nori.ErrConflict) {
		t.Fatalf("stale DismissWorkingMemoryItem: want ErrConflict, got %v", err)
	}
	wm2, err := exec.Memory.DismissWorkingMemoryItem(ctx, aliceScope, "conv_alice", "wm_trip", wm.Revision)
	if err != nil {
		t.Fatalf("DismissWorkingMemoryItem: %v", err)
	}
	if len(wm2.Items) != 1 || wm2.Items[0].ID != "wm_bike" || len(wm2.DismissedItemIDs) != 1 || wm2.DismissedItemIDs[0] != "wm_trip" {
		t.Fatalf("DismissWorkingMemoryItem state mismatch: %+v", wm2)
	}
	if wm2.ByteSize >= wm.ByteSize {
		t.Fatalf("expected ByteSize to decrease after dismiss (%d >= %d)", wm2.ByteSize, wm.ByteSize)
	}

	// 4. PromoteWorkingMemoryItem from private conversation into AudienceShared is blocked!
	if _, _, err := exec.Memory.PromoteWorkingMemoryItem(ctx, aliceScope, nori.AudienceShared, "conv_alice", "wm_bike", memory.PromoteMemoryRequest{}); !errors.Is(err, nori.ErrUnauthorized) {
		t.Fatalf("private->shared PromoteWorkingMemoryItem must fail with ErrUnauthorized, got %v", err)
	}

	// 5. PromoteWorkingMemoryItem in private audience creates Core Memory AND updates Working Memory!
	coreMem, wm3, err := exec.Memory.PromoteWorkingMemoryItem(ctx, aliceScope, nori.AudiencePrivate, "conv_alice", "wm_bike", memory.PromoteMemoryRequest{
		Section:          "Cycling",
		Pinned:           true,
		ExpectedRevision: wm2.Revision,
	})
	if err != nil {
		t.Fatalf("PromoteWorkingMemoryItem: %v", err)
	}
	if coreMem.Content != "Prefers tubeless 42mm gravel tires" || coreMem.Section != "Cycling" || !coreMem.Pinned || coreMem.Visibility != nori.VisibilityActorPrivate {
		t.Fatalf("promoted CoreMemory mismatch: %+v", coreMem)
	}
	if len(wm3.Items) != 0 || wm3.Revision != wm2.Revision+1 || wm3.CoreBytes != len(coreMem.Content) {
		t.Fatalf("updated WorkingMemory mismatch after promote: %+v", wm3)
	}
}

func TestSim_WaveE_SearchMemoriesAndInnerLoopMemoryTools(t *testing.T) {
	ctx := context.Background()
	start := time.Date(2026, 12, 2, 16, 0, 0, 0, time.UTC)

	var (
		mu          sync.Mutex
		taskToolOut = make(map[string]map[string]string) // taskID -> toolName -> JSON output
	)
	model := &waveEModel{
		handler: func(target nori.ModelTarget, req nori.ModelRequest) (nori.ModelResponse, error) {
			if target.Scope == nori.ScopeOuter {
				return nori.ModelResponse{
					Text: "On it.",
					ToolCalls: []nori.ModelToolCall{{
						ID:        "outer_disp_1",
						Name:      "dispatch",
						Arguments: json.RawMessage(`{"title":"Inspect memory","request":"Check saved memories across layers"}`),
					}},
				}, nil
			}
			taskID := req.Metadata["task_id"]
			// Capture tool responses from history.
			mu.Lock()
			if taskToolOut[taskID] == nil {
				taskToolOut[taskID] = make(map[string]string)
			}
			for _, m := range req.Messages {
				if m.Role == nori.RoleTool {
					taskToolOut[taskID][m.Name+":"+m.ToolCallID] = m.Content
				}
			}
			gotCount := len(taskToolOut[taskID])
			mu.Unlock()

			if gotCount == 0 {
				return nori.ModelResponse{
					ToolCalls: []nori.ModelToolCall{
						{ID: "c_read", Name: "memory_read", Arguments: json.RawMessage(`{}`)},
						{ID: "c_search", Name: "memory_search", Arguments: json.RawMessage(`{"query":"Kestrel","layer":"all","limit":10}`)},
						{ID: "c_get_log", Name: "memory_get", Arguments: json.RawMessage(`{"target":"daily_log","date":"2026-12-02"}`)},
						{ID: "c_get_core", Name: "memory_get", Arguments: json.RawMessage(`{"target":"core"}`)},
						{ID: "c_get_wm", Name: "memory_get", Arguments: json.RawMessage(`{"target":"working"}`)},
					},
				}, nil
			}
			return nori.ModelResponse{
				ToolCalls: []nori.ModelToolCall{{
					ID:        "c_done",
					Name:      "complete",
					Arguments: json.RawMessage(`{"answer":"Checked memory layers."}`),
				}},
			}, nil
		},
	}

	exec := simhooks.NewDeterministicExecutor(simhooks.ExecutorConfig{
		Seed:      9505,
		StartTime: start,
		Surface: nori.Surface{
			Identity:      "Neutral assistant.",
			ModelResolver: model,
		},
	})
	defer func() { _ = exec.Close() }()

	aliceScope := nori.Scope{
		NamespaceID:    "ns_wavee_tools",
		AgentID:        "nori",
		ConversationID: "conv_alice",
		ActorID:        "alice",
		Audience:       nori.AudiencePrivate,
	}
	bobScope := nori.Scope{
		NamespaceID:    "ns_wavee_tools",
		AgentID:        "nori",
		ConversationID: "conv_bob",
		ActorID:        "bob",
		Audience:       nori.AudiencePrivate,
	}
	sharedScope := nori.Scope{
		NamespaceID:    "ns_wavee_tools",
		AgentID:        "nori",
		ConversationID: "conv_shared",
		ActorID:        "alice",
		Audience:       nori.AudienceShared,
	}

	for _, pair := range []struct {
		sc  nori.Scope
		aud nori.Audience
	}{
		{aliceScope, nori.AudiencePrivate},
		{bobScope, nori.AudiencePrivate},
		{sharedScope, nori.AudienceShared},
	} {
		if _, err := exec.Conversations.EnsureConversation(ctx, pair.sc, pair.aud); err != nil {
			t.Fatalf("EnsureConversation: %v", err)
		}
	}

	// Seed memories across all 3 layers & audiences.
	if _, err := exec.Memory.Remember(ctx, aliceScope, nori.AudiencePrivate, memory.RememberRequest{
		Content: "Alice tracks Kestrel private budget",
		About:   "Alice",
		Section: "Finance",
		Pinned:  boolPtr(true),
	}); err != nil {
		t.Fatalf("Remember alice: %v", err)
	}
	if _, err := exec.Memory.AppendDailyLog(ctx, aliceScope, nori.AudiencePrivate, nori.DailyLogEntry{
		Date:    "2026-12-02",
		Section: "Decisions",
		Content: "Alice scheduled Kestrel private dentist appointment",
	}); err != nil {
		t.Fatalf("AppendDailyLog alice: %v", err)
	}
	if _, err := exec.Memory.SaveWorkingMemory(ctx, aliceScope, nori.WorkingMemory{
		ConversationID: "conv_alice",
		Gist:           "Alice reviewing Kestrel private notes.",
		Items: []nori.WorkingSummaryItem{
			{ID: "wm_a1", Quote: "Kestrel private checklist", SourceInputID: "in_a1", SourceActorID: "alice", Text: "Kestrel private checklist"},
		},
	}, 0); err != nil {
		t.Fatalf("SaveWorkingMemory alice: %v", err)
	}

	if _, err := exec.Memory.Remember(ctx, bobScope, nori.AudiencePrivate, memory.RememberRequest{
		Content: "Bob Kestrel secret code BOB-999",
		About:   "Bob",
		Section: "Private",
	}); err != nil {
		t.Fatalf("Remember bob: %v", err)
	}
	if _, err := exec.Memory.AppendDailyLog(ctx, bobScope, nori.AudiencePrivate, nori.DailyLogEntry{
		Date:    "2026-12-02",
		Section: "Context",
		Content: "Bob Kestrel secret log BOB-LOG-999",
	}); err != nil {
		t.Fatalf("AppendDailyLog bob: %v", err)
	}

	if _, err := exec.Memory.Remember(ctx, sharedScope, nori.AudienceShared, memory.RememberRequest{
		Content: "Team Kestrel shared milestone ships Friday",
		About:   "Team",
		Section: "Projects",
	}); err != nil {
		t.Fatalf("Remember shared: %v", err)
	}
	if _, err := exec.Memory.AppendDailyLog(ctx, sharedScope, nori.AudienceShared, nori.DailyLogEntry{
		Date:    "2026-12-02",
		Section: "Completed Work",
		Content: "Kestrel shared staging deploy finished",
	}); err != nil {
		t.Fatalf("AppendDailyLog shared: %v", err)
	}

	// 1. Direct SearchMemories checks across layers & strict audience isolation.
	aliceHits, err := exec.Memory.SearchMemories(ctx, aliceScope, nori.AudiencePrivate, "Kestrel", "all", 20)
	if err != nil {
		t.Fatalf("SearchMemories alice: %v", err)
	}
	layersSeen := map[string]bool{}
	for _, h := range aliceHits {
		layersSeen[h.Layer] = true
		if strings.Contains(h.Content, "BOB-") {
			t.Fatalf("Alice search leaked Bob private memory: %+v", h)
		}
	}
	if !layersSeen[nori.MemoryLayerCore] || !layersSeen[nori.MemoryLayerDailyLog] || !layersSeen[nori.MemoryLayerWorking] {
		t.Fatalf("expected Alice search hits across all 3 layers, saw %+v", layersSeen)
	}

	sharedHits, err := exec.Memory.SearchMemories(ctx, sharedScope, nori.AudienceShared, "Kestrel", "all", 20)
	if err != nil {
		t.Fatalf("SearchMemories shared: %v", err)
	}
	if len(sharedHits) == 0 {
		t.Fatalf("expected shared hits for Kestrel")
	}
	for _, h := range sharedHits {
		if strings.Contains(h.Content, "private") || strings.Contains(h.Content, "BOB-") {
			t.Fatalf("Shared search leaked private memory: %+v", h)
		}
	}

	// 2. Run inner-loop TaskRunner tasks in Alice's private thread and in the shared thread!
	turnAlice, err := exec.Conversations.ExecuteTurnSync(ctx, aliceScope, nori.AudiencePrivate, nori.Input{
		ID:   "in_task_alice",
		Text: "Inspect my memories.",
	}, exec.WorkerID)
	if err != nil || len(turnAlice.Commands) != 1 {
		t.Fatalf("Alice dispatch turn failed: err=%v cmds=%+v", err, turnAlice.Commands)
	}
	aliceTaskID := turnAlice.Commands[0].TaskID

	turnShared, err := exec.Conversations.ExecuteTurnSync(ctx, sharedScope, nori.AudienceShared, nori.Input{
		ID:   "in_task_shared",
		Text: "Inspect team memories.",
	}, exec.WorkerID)
	if err != nil || len(turnShared.Commands) != 1 {
		t.Fatalf("Shared dispatch turn failed: err=%v cmds=%+v", err, turnShared.Commands)
	}
	sharedTaskID := turnShared.Commands[0].TaskID

	if _, err := exec.DrainUntilQuiescent(ctx, 100, time.Second, []nori.Scope{aliceScope, sharedScope}); err != nil {
		t.Fatalf("DrainUntilQuiescent: %v", err)
	}

	mu.Lock()
	aliceOut := taskToolOut[aliceTaskID]
	sharedOut := taskToolOut[sharedTaskID]
	mu.Unlock()

	// Alice's task sees Alice's private + Shared, and ZERO Bob private data!
	for key, body := range aliceOut {
		if strings.Contains(body, "BOB-999") || strings.Contains(body, "BOB-LOG-999") {
			t.Fatalf("Alice task %s leaked Bob private data: %s", key, body)
		}
	}
	if !strings.Contains(aliceOut["memory_read:c_read"], "Kestrel private budget") || !strings.Contains(aliceOut["memory_read:c_read"], "Kestrel private checklist") {
		t.Fatalf("Alice memory_read missing expected core/working memory: %s", aliceOut["memory_read:c_read"])
	}
	if !strings.Contains(aliceOut["memory_search:c_search"], "Kestrel private budget") || !strings.Contains(aliceOut["memory_search:c_search"], "Kestrel shared milestone") {
		t.Fatalf("Alice memory_search missing expected hits: %s", aliceOut["memory_search:c_search"])
	}
	if !strings.Contains(aliceOut["memory_get:c_get_log"], "dentist appointment") {
		t.Fatalf("Alice memory_get daily_log missing entry: %s", aliceOut["memory_get:c_get_log"])
	}
	if !strings.Contains(aliceOut["memory_get:c_get_wm"], "Kestrel private notes") {
		t.Fatalf("Alice memory_get working missing gist: %s", aliceOut["memory_get:c_get_wm"])
	}

	// Shared task sees ONLY Shared data, ZERO Alice or Bob private data!
	for key, body := range sharedOut {
		if strings.Contains(body, "private") || strings.Contains(body, "BOB-999") || strings.Contains(body, "dentist") {
			t.Fatalf("Shared task %s leaked private memory: %s", key, body)
		}
	}
	if !strings.Contains(sharedOut["memory_read:c_read"], "Kestrel shared milestone") {
		t.Fatalf("Shared memory_read missing shared core memory: %s", sharedOut["memory_read:c_read"])
	}
	if !strings.Contains(sharedOut["memory_get:c_get_log"], "staging deploy finished") {
		t.Fatalf("Shared memory_get daily_log missing shared log: %s", sharedOut["memory_get:c_get_log"])
	}
}

func TestSim_WaveE_DeterministicReplayDigest(t *testing.T) {
	runOnce := func() string {
		ctx := context.Background()
		exec := simhooks.NewDeterministicExecutor(simhooks.ExecutorConfig{
			Seed:      9599,
			StartTime: time.Date(2026, 12, 2, 12, 0, 0, 0, time.UTC),
			Surface: nori.Surface{
				Identity: "Neutral assistant.",
				ModelResolver: &waveEModel{
					handler: func(_ nori.ModelTarget, _ nori.ModelRequest) (nori.ModelResponse, error) {
						return nori.ModelResponse{Text: "ok"}, nil
					},
				},
			},
		})
		defer func() { _ = exec.Close() }()

		sc := nori.Scope{
			NamespaceID:    "ns_det_e",
			AgentID:        "nori",
			ConversationID: "conv_det",
			ActorID:        "alice",
			Audience:       nori.AudiencePrivate,
		}
		_, _ = exec.Conversations.EnsureConversation(ctx, sc, nori.AudiencePrivate)
		m1, err := exec.Memory.Remember(ctx, sc, nori.AudiencePrivate, memory.RememberRequest{
			Content: "Uses Neovim with Go tooling",
			About:   "the user",
			Section: "Tools",
			Pinned:  boolPtr(true),
		})
		if err != nil {
			t.Fatalf("Remember: %v", err)
		}
		m1, err = exec.Memory.SetCoreMemoryPinned(ctx, sc, m1.ID, false, m1.Revision)
		if err != nil {
			t.Fatalf("SetCoreMemoryPinned: %v", err)
		}
		m2, err := exec.Memory.Remember(ctx, sc, nori.AudiencePrivate, memory.RememberRequest{
			Content: "Allergic to peanuts",
			About:   "the user",
			Section: "Health",
		})
		if err != nil {
			t.Fatalf("Remember m2: %v", err)
		}
		_, err = exec.Memory.AppendDailyLog(ctx, sc, nori.AudiencePrivate, nori.DailyLogEntry{
			Date:    "2026-12-02",
			Section: "Context",
			Content: "Confirmed allergic to peanuts",
		})
		if err != nil {
			t.Fatalf("AppendDailyLog: %v", err)
		}
		_, err = exec.Memory.SaveWorkingMemory(ctx, sc, nori.WorkingMemory{
			ConversationID: "conv_det",
			Gist:           "User uses Neovim. User is allergic to peanuts.",
			Items: []nori.WorkingSummaryItem{
				{ID: "item_1", Quote: "allergic to peanuts", SourceInputID: "in_1", SourceActorID: "alice", Text: "allergic to peanuts"},
				{ID: "item_2", Quote: "uses Neovim", SourceInputID: "in_2", SourceActorID: "alice", Text: "uses Neovim"},
			},
		}, 0)
		if err != nil {
			t.Fatalf("SaveWorkingMemory: %v", err)
		}
		if err := exec.Memory.Forget(ctx, sc, m2.ID); err != nil {
			t.Fatalf("Forget: %v", err)
		}
		if _, err := exec.Memory.DemoteCoreMemory(ctx, sc, nori.AudiencePrivate, m1.ID); err != nil {
			t.Fatalf("DemoteCoreMemory: %v", err)
		}
		return exec.Digest()
	}

	d1 := runOnce()
	d2 := runOnce()
	if d1 != d2 {
		t.Fatalf("Wave E deterministic replay digest mismatch:\nrun1=%s\nrun2=%s", d1, d2)
	}
}
