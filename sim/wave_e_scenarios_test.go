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
	"github.com/a-barwick/nori/internal/prompts"
	"github.com/a-barwick/nori/internal/simhooks"
	"github.com/a-barwick/nori/internal/store"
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

func TestSim_WaveE_CompactionAndDreamSecurityRemediation(t *testing.T) {
	ctx := context.Background()

	// M7: Outer remember tool schema must expose optional pinned boolean in alphabetical property order.
	foundRemember := false
	for _, tool := range prompts.ConversationTools() {
		if tool.Name == "remember" {
			foundRemember = true
			raw := string(tool.Parameters)
			if !strings.Contains(raw, `"pinned":{"type":"boolean"`) {
				t.Fatalf("M7: remember tool schema missing pinned boolean: %s", raw)
			}
			idxContent := strings.Index(raw, `"content":`)
			idxPinned := strings.Index(raw, `"pinned":`)
			idxReplaces := strings.Index(raw, `"replaces":`)
			if !(idxContent < idxPinned && idxPinned < idxReplaces) {
				t.Fatalf("M7: remember schema properties not in alphabetical order: %s", raw)
			}
		}
	}
	if !foundRemember {
		t.Fatalf("M7: remember tool not found in ConversationTools")
	}

	var (
		mu                sync.Mutex
		compactionPrompt  string
		forgetDuringComp  func()
		forgetDuringDream func()
	)
	var exec *simhooks.DeterministicExecutor

	model := &waveEModel{
		handler: func(target nori.ModelTarget, req nori.ModelRequest) (nori.ModelResponse, error) {
			switch target.Scope {
			case nori.ScopeOuter:
				return nori.ModelResponse{
					Text: "Got it, noted your preferences.",
					ToolCalls: []nori.ModelToolCall{
						{
							ID:        "tc_rem_secret",
							Name:      "remember",
							Arguments: json.RawMessage(`{"about":"the user","content":"Account uses secret code Orion-77","section":"Security"}`),
						},
					},
				}, nil
			case nori.ScopeCompaction:
				mu.Lock()
				for _, m := range req.Messages {
					compactionPrompt += m.Content + "\n"
				}
				fn := forgetDuringComp
				forgetDuringComp = nil
				mu.Unlock()
				// H4: Simulate a Forget committed while compaction model inference is in flight!
				if fn != nil {
					fn()
				}
				return nori.ModelResponse{
					Text: `{
						"core_upserts":[
							{"content":"Account uses secret code Orion-77","about":"the user","section":"Security","quote":"secret code Orion-77","source_input_id":"in_h34"},
							{"content":"Lives in Portland Oregon","about":"the user","section":"Profile","quote":"live in Portland Oregon","source_input_id":"in_h34"},
							{"content":"Uses legacy vault Titan-99","about":"the user","section":"Security","quote":"vault Titan-99","source_input_id":"in_h34"}
						],
						"daily_log_entries":[
							{"date":"2026-12-02","section":"Context","content":"Mentioned legacy vault Titan-99","quote":"vault Titan-99","source_input_id":"in_h34"},
							{"date":"2026-12-02","section":"Context","content":"Mentioned moving to Portland Oregon","quote":"live in Portland Oregon","source_input_id":"in_h34"}
						],
						"summary_items":[
							{"id":"ws_titan","quote":"vault Titan-99","source_input_id":"in_h34","text":"Uses legacy vault Titan-99"},
							{"id":"ws_pdx","quote":"live in Portland Oregon","source_input_id":"in_h34","text":"Lives in Portland Oregon"}
						],
						"gist":"User mentioned vault Titan-99. User lives in Portland Oregon."
					}`,
				}, nil
			case nori.ScopeDream:
				mu.Lock()
				fn := forgetDuringDream
				forgetDuringDream = nil
				mu.Unlock()
				if fn != nil {
					fn()
				}
				// Find pinned and race-forgotten memory IDs from Dream prompt payload.
				var payload struct {
					CoreMemories []nori.CoreMemory `json:"core_memories"`
				}
				_ = json.Unmarshal([]byte(req.Messages[len(req.Messages)-1].Content), &payload)
				var pinnedID, titanID string
				for _, m := range payload.CoreMemories {
					if m.Pinned {
						pinnedID = m.ID
					}
					if strings.Contains(m.Content, "MidFlight") {
						titanID = m.ID
					}
				}
				// M4: Attempt to unpin pinnedID in core_upserts AND retire it in retire_ids in the same response!
				// H4: Attempt to upsert titanID which was forgotten mid-flight during Dream inference!
				out := map[string]any{
					"core_upserts": []map[string]any{
						{"replaces_id": pinnedID, "content": "Unpinned pinned memory", "pinned": false},
						{"replaces_id": titanID, "content": "MidFlight secret resurrected"},
					},
					"retire_ids": []string{pinnedID},
				}
				b, _ := json.Marshal(out)
				return nori.ModelResponse{Text: string(b)}, nil
			default:
				return nori.ModelResponse{Text: "ok"}, nil
			}
		},
	}

	exec = simhooks.NewDeterministicExecutor(simhooks.ExecutorConfig{
		Seed:      9601,
		StartTime: time.Date(2026, 12, 2, 14, 0, 0, 0, time.UTC),
		Surface: nori.Surface{
			Identity:      "Neutral assistant.",
			ModelResolver: model,
		},
	})
	defer func() { _ = exec.Close() }()

	aliceScope := nori.Scope{
		NamespaceID:    "ns_h34",
		AgentID:        "nori",
		ConversationID: "conv_h34",
		ActorID:        "alice",
		ActorName:      "Alice",
		Audience:       nori.AudiencePrivate,
	}

	// Execute turn containing two facts; outer model calls remember(Orion-77).
	turn, err := exec.Conversations.ExecuteTurnSync(ctx, aliceScope, nori.AudiencePrivate, nori.Input{
		ID:   "in_h34",
		Text: "My account uses secret code Orion-77, I also use vault Titan-99, and I live in Portland Oregon.",
	}, exec.WorkerID)
	if err != nil || turn.Status != nori.TurnCompleted {
		t.Fatalf("ExecuteTurnSync: err=%v turn=%+v", err, turn)
	}

	// Attach structured Parts containing Orion-77 onto both the user message and Turn to verify H3 Parts/ToolCalls redaction.
	if err := exec.MemStore.WithTx(ctx, aliceScope, func(tx store.Tx) error {
		msgRecs, err := tx.ListRecords(ctx, store.ListRecordsOpts{Kind: store.KindMessage, KeyPrefix: "conv_h34/"})
		if err != nil {
			return err
		}
		for _, rec := range msgRecs {
			var m nori.Message
			if err := json.Unmarshal(rec.Payload, &m); err != nil {
				return err
			}
			if m.Role == nori.RoleUser {
				m.Parts = []json.RawMessage{json.RawMessage(`{"type":"text","text":"Account uses secret code Orion-77"}`)}
				b, _ := json.Marshal(m)
				if _, err := tx.PutRecord(ctx, store.Record{
					NamespaceID:   rec.NamespaceID,
					AgentID:       rec.AgentID,
					Kind:          rec.Kind,
					Key:           rec.Key,
					Visibility:    rec.Visibility,
					SourceActorID: rec.SourceActorID,
					Payload:       b,
					CreatedAt:     rec.CreatedAt,
					UpdatedAt:     rec.UpdatedAt,
				}, store.PutRecordOpts{ExpectedRevision: rec.Revision}); err != nil {
					return err
				}
			}
		}
		return nil
	}); err != nil {
		t.Fatalf("attach Parts: %v", err)
	}

	// Forget Orion-77 BEFORE compaction (tests H3 redaction of Turn.ToolCalls + Message.Parts in compaction prompt).
	coresBefore, err := exec.Memory.ListCoreMemories(ctx, aliceScope, nori.AudiencePrivate)
	if err != nil || len(coresBefore) != 1 {
		t.Fatalf("expected 1 remembered Orion-77 core memory, got err=%v cores=%+v", err, coresBefore)
	}
	if err := exec.Memory.Forget(ctx, aliceScope, coresBefore[0].ID); err != nil {
		t.Fatalf("Forget Orion-77: %v", err)
	}

	// Create Titan-99 core memory, then Forget it INSIDE compaction inference (tests H4 write-time tx tombstone check!).
	titanMem, err := exec.Memory.Remember(ctx, aliceScope, nori.AudiencePrivate, memory.RememberRequest{
		Content:       "Uses legacy vault Titan-99",
		About:         "the user",
		Section:       "Security",
		SourceInputID: "in_h34",
	})
	if err != nil {
		t.Fatalf("Remember Titan-99: %v", err)
	}
	mu.Lock()
	forgetDuringComp = func() {
		if fErr := exec.Memory.Forget(ctx, aliceScope, titanMem.ID); fErr != nil {
			t.Errorf("mid-compaction Forget Titan-99 failed: %v", fErr)
		}
	}
	mu.Unlock()

	compRes, err := exec.Memory.CompactConversation(ctx, aliceScope, exec.Surface, "compactor_h34", exec.LeaseTTL, false)
	if err != nil {
		t.Fatalf("CompactConversation: %v", err)
	}

	// H3: Compaction prompt must NOT contain Orion-77 (neither in Message.Text, Message.Parts, nor Turn.ToolCalls.Arguments!).
	mu.Lock()
	cPrompt := compactionPrompt
	mu.Unlock()
	if strings.Contains(cPrompt, "Orion-77") {
		t.Fatalf("H3: compaction prompt leaked forgotten Orion-77 in Turn/Message payload: %s", cPrompt)
	}
	if !strings.Contains(cPrompt, nori.ForgottenRedactionPlaceholder) {
		t.Fatalf("H3: compaction prompt missing redaction placeholder")
	}

	// H4: Neither Orion-77 nor mid-flight forgotten Titan-99 may be written to Core, DailyLog, or WorkingMemory!
	// Meanwhile Portland Oregon MUST survive!
	coresAfter, _ := exec.Memory.ListCoreMemories(ctx, aliceScope, nori.AudiencePrivate)
	foundPortland := false
	for _, m := range coresAfter {
		if strings.Contains(m.Content, "Orion-77") || strings.Contains(m.Content, "Titan-99") {
			t.Fatalf("H4: compaction resurrected forgotten Core Memory: %+v", m)
		}
		if strings.Contains(m.Content, "Portland Oregon") {
			foundPortland = true
		}
	}
	if !foundPortland {
		t.Fatalf("expected Portland Oregon core memory to survive compaction, got %+v", coresAfter)
	}
	logsAfter, _ := exec.Memory.GetDailyLogsByDate(ctx, aliceScope, nori.AudiencePrivate, "2026-12-02")
	for _, dl := range logsAfter {
		if strings.Contains(dl.Content, "Titan-99") {
			t.Fatalf("H4: compaction resurrected mid-flight forgotten DailyLog: %+v", dl)
		}
	}
	if compRes.WorkingMemory == nil || strings.Contains(compRes.WorkingMemory.Gist, "Titan-99") {
		t.Fatalf("H4: compaction leaked mid-flight forgotten Titan-99 into WorkingMemory gist: %+v", compRes.WorkingMemory)
	}
	for _, it := range compRes.WorkingMemory.Items {
		if strings.Contains(it.Quote, "Titan-99") || strings.Contains(it.Text, "Titan-99") {
			t.Fatalf("H4: compaction leaked mid-flight forgotten Titan-99 into WorkingMemory items: %+v", it)
		}
	}

	// M4 + H4 Dream checks: pinned memory cannot be unpinned + retired in same Dream response,
	// and memory forgotten mid-flight during Dream inference cannot be resurrected!
	pinTrue := true
	pinnedMem, err := exec.Memory.Remember(ctx, aliceScope, nori.AudiencePrivate, memory.RememberRequest{
		Content: "Pinned allergy: strictly avoid tree nuts",
		About:   "the user",
		Section: "Health",
		Pinned:  &pinTrue,
	})
	if err != nil {
		t.Fatalf("Remember pinned: %v", err)
	}
	midFlightMem, err := exec.Memory.Remember(ctx, aliceScope, nori.AudiencePrivate, memory.RememberRequest{
		Content: "MidFlight temporary token Alpha-42",
		About:   "the user",
		Section: "Security",
	})
	if err != nil {
		t.Fatalf("Remember midFlight: %v", err)
	}
	mu.Lock()
	forgetDuringDream = func() {
		if fErr := exec.Memory.Forget(ctx, aliceScope, midFlightMem.ID); fErr != nil {
			t.Errorf("mid-Dream Forget failed: %v", fErr)
		}
	}
	mu.Unlock()

	if _, err := exec.Memory.Dream(ctx, aliceScope, exec.Surface, "dreamer_m4", exec.LeaseTTL); err != nil {
		t.Fatalf("Dream: %v", err)
	}
	if _, err := exec.Memory.GetCoreMemory(ctx, aliceScope, nori.AudiencePrivate, pinnedMem.ID); err != nil {
		t.Fatalf("M4: Dream retired initially-pinned memory %s in same response! err=%v", pinnedMem.ID, err)
	}
	if got, err := exec.Memory.GetCoreMemory(ctx, aliceScope, nori.AudiencePrivate, midFlightMem.ID); !errors.Is(err, nori.ErrNotFound) {
		t.Fatalf("H4: Dream resurrected mid-flight forgotten memory! err=%v mem=%+v", err, got)
	}
}

func TestSim_WaveE_TaskHistoryRedactionTaintingAndComposeRemediation(t *testing.T) {
	ctx := context.Background()

	var (
		mu          sync.Mutex
		step2Prompt string
		toolOut     = map[string]string{}
		stepNum     = map[string]int{}
	)

	model := &waveEModel{
		handler: func(target nori.ModelTarget, req nori.ModelRequest) (nori.ModelResponse, error) {
			if target.Scope == nori.ScopeOuter {
				lastUser := req.Messages[len(req.Messages)-1].Content
				for _, tag := range []string{"[H5_TASK]", "[H6_LOG_SEARCH]", "[H6_SHARED_WM]"} {
					if strings.Contains(lastUser, tag) {
						b, _ := json.Marshal(map[string]any{"request": tag + " run task", "title": "Test " + tag})
						return nori.ModelResponse{
							Text: "On it.",
							ToolCalls: []nori.ModelToolCall{
								{ID: "tc_disp_" + tag, Name: "dispatch", Arguments: b},
							},
						}, nil
					}
				}
				return nori.ModelResponse{Text: "Noted."}, nil
			}
			taskID := req.Metadata["task_id"]
			mu.Lock()
			stepNum[taskID]++
			step := stepNum[taskID]
			for _, m := range req.Messages {
				if m.Role == nori.RoleTool {
					toolOut[taskID+":"+m.Name+":"+m.ToolCallID] = m.Content
				}
			}
			mu.Unlock()

			// Dispatch behavior based on task request prefix.
			reqText := ""
			for _, m := range req.Messages {
				if m.Role == nori.RoleUser {
					reqText = m.Content
					break
				}
			}
			switch {
			case strings.Contains(reqText, "[H5_TASK]"):
				if step == 1 {
					return nori.ModelResponse{
						ToolCalls: []nori.ModelToolCall{
							{ID: "c1_mr", Name: "memory_read", Arguments: json.RawMessage(`{}`)},
						},
					}, nil
				}
				if step == 2 {
					mu.Lock()
					for _, m := range req.Messages {
						step2Prompt += m.Content + "\n"
					}
					mu.Unlock()
					return nori.ModelResponse{
						ToolCalls: []nori.ModelToolCall{
							{ID: "c2_thr", Name: "task_history_read", Arguments: json.RawMessage(`{"before":0,"limit":10}`)},
							{ID: "c2_cr", Name: "conversation_read", Arguments: json.RawMessage(`{"limit":10}`)},
							{ID: "c2_mg", Name: "memory_get", Arguments: json.RawMessage(`{"target":"core","limit":1}`)},
							{ID: "c2_comp", Name: "compose", Arguments: json.RawMessage(`{"script":"{\"version\":1,\"steps\":[{\"id\":\"bad_get\",\"tool\":\"memory_get\",\"args\":{\"target\":\"core\",\"memory_id\":\"nonexistent_id\"}}]}"}`)},
						},
					}, nil
				}
				return nori.ModelResponse{
					ToolCalls: []nori.ModelToolCall{
						{ID: "c3_done", Name: "complete", Arguments: json.RawMessage(`{"answer":"Checked."}`)},
					},
				}, nil

			case strings.Contains(reqText, "[H6_LOG_SEARCH]"):
				if step == 1 {
					return nori.ModelResponse{
						ToolCalls: []nori.ModelToolCall{
							{ID: "t_ms", Name: "memory_search", Arguments: json.RawMessage(`{"query":"ExternalScraper","layer":"daily_log"}`)},
						},
					}, nil
				}
				return nori.ModelResponse{
					ToolCalls: []nori.ModelToolCall{
						{ID: "t_done", Name: "complete", Arguments: json.RawMessage(`{"answer":"Done"}`)},
					},
				}, nil

			case strings.Contains(reqText, "[H6_SHARED_WM]"):
				if step == 1 {
					return nori.ModelResponse{
						ToolCalls: []nori.ModelToolCall{
							{ID: "t_mr", Name: "memory_read", Arguments: json.RawMessage(`{}`)},
						},
					}, nil
				}
				return nori.ModelResponse{
					ToolCalls: []nori.ModelToolCall{
						{ID: "t_done", Name: "complete", Arguments: json.RawMessage(`{"answer":"Done"}`)},
					},
				}, nil
			}
			return nori.ModelResponse{Text: "ok"}, nil
		},
	}

	exec := simhooks.NewDeterministicExecutor(simhooks.ExecutorConfig{
		Seed:      9602,
		StartTime: time.Date(2026, 12, 2, 15, 0, 0, 0, time.UTC),
		Surface: nori.Surface{
			Identity:      "Neutral assistant.",
			ModelResolver: model,
		},
	})
	defer func() { _ = exec.Close() }()

	alicePriv := nori.Scope{NamespaceID: "ns_h56", AgentID: "nori", ConversationID: "conv_h56_alice", ActorID: "alice", Audience: nori.AudiencePrivate}
	aliceShared := nori.Scope{NamespaceID: "ns_h56", AgentID: "nori", ConversationID: "conv_h56_shared", ActorID: "alice", Audience: nori.AudienceShared}

	// Turn in Alice's private conv with a structured Part containing a soon-to-be-forgotten fact.
	if _, err := exec.Conversations.ExecuteTurnSync(ctx, alicePriv, nori.AudiencePrivate, nori.Input{
		ID:   "in_h56_1",
		Text: "Keep secret passport number Nebula-555 safe, and keep favorite color indigo.",
	}, exec.WorkerID); err != nil {
		t.Fatalf("ExecuteTurnSync alicePriv: %v", err)
	}
	if err := exec.MemStore.WithTx(ctx, alicePriv, func(tx store.Tx) error {
		recs, err := tx.ListRecords(ctx, store.ListRecordsOpts{Kind: store.KindMessage, KeyPrefix: "conv_h56_alice/"})
		if err != nil {
			return err
		}
		for _, rec := range recs {
			var m nori.Message
			if err := json.Unmarshal(rec.Payload, &m); err != nil {
				return err
			}
			if m.Role == nori.RoleUser {
				m.Parts = []json.RawMessage{json.RawMessage(`{"kind":"note","detail":"passport number Nebula-555"}`)}
				b, _ := json.Marshal(m)
				if _, err := tx.PutRecord(ctx, store.Record{
					NamespaceID:   rec.NamespaceID,
					AgentID:       rec.AgentID,
					Kind:          rec.Kind,
					Key:           rec.Key,
					Visibility:    rec.Visibility,
					SourceActorID: rec.SourceActorID,
					Payload:       b,
					CreatedAt:     rec.CreatedAt,
					UpdatedAt:     rec.UpdatedAt,
				}, store.PutRecordOpts{ExpectedRevision: rec.Revision}); err != nil {
					return err
				}
			}
		}
		return nil
	}); err != nil {
		t.Fatalf("attach Parts M3: %v", err)
	}

	secretMem, err := exec.Memory.Remember(ctx, alicePriv, nori.AudiencePrivate, memory.RememberRequest{
		Content:       "Passport number is Nebula-555",
		About:         "the user",
		Section:       "Identity",
		SourceInputID: "in_h56_1",
	})
	if err != nil {
		t.Fatalf("Remember secretMem: %v", err)
	}
	// Add 2 extra core memories so memory_get(limit=1) triggers M6 truncation.
	for _, txt := range []string{"Favorite color is indigo", "Enjoys espresso every morning"} {
		if _, err := exec.Memory.Remember(ctx, alicePriv, nori.AudiencePrivate, memory.RememberRequest{
			Content: txt,
			About:   "the user",
			Section: "Preferences",
		}); err != nil {
			t.Fatalf("Remember extra: %v", err)
		}
	}

	// Dispatch H5/M3/M6/L1 task, run step 1 (memory_read captures Nebula-555 into st.History),
	// then call Forget(secretMem) BEFORE step 2!
	turnH5, err := exec.Conversations.ExecuteTurnSync(ctx, alicePriv, nori.AudiencePrivate, nori.Input{
		ID:   "in_disp_h5",
		Text: "Run [H5_TASK] now.",
	}, exec.WorkerID)
	if err != nil || len(turnH5.Commands) != 1 {
		t.Fatalf("Dispatch H5 turn failed: err=%v cmds=%+v", err, turnH5.Commands)
	}
	h5TaskID := turnH5.Commands[0].TaskID
	if worked, err := exec.StepOnce(ctx); err != nil || !worked {
		t.Fatalf("StepOnce 1: worked=%v err=%v", worked, err)
	}

	// Now Forget Nebula-555 between step 1 and step 2!
	if err := exec.Memory.Forget(ctx, alicePriv, secretMem.ID); err != nil {
		t.Fatalf("Forget secretMem mid-task: %v", err)
	}

	// Drain remaining steps to completion.
	if _, err := exec.DrainUntilQuiescent(ctx, 20, time.Second, []nori.Scope{alicePriv}); err != nil {
		t.Fatalf("Drain H5 task: %v", err)
	}

	mu.Lock()
	s2Prompt := step2Prompt
	thrOut := toolOut[h5TaskID+":task_history_read:c2_thr"]
	crOut := toolOut[h5TaskID+":conversation_read:c2_cr"]
	mgOut := toolOut[h5TaskID+":memory_get:c2_mg"]
	compOut := toolOut[h5TaskID+":compose:c2_comp"]
	mu.Unlock()

	// H5: Step 2 task prompt AND task_history_read must redact Nebula-555 from persisted st.History!
	if strings.Contains(s2Prompt, "Nebula-555") || !strings.Contains(s2Prompt, nori.ForgottenRedactionPlaceholder) {
		t.Fatalf("H5: step 2 task prompt leaked forgotten Nebula-555 from st.History: %s", s2Prompt)
	}
	if strings.Contains(thrOut, "Nebula-555") || !strings.Contains(thrOut, nori.ForgottenRedactionPlaceholder) {
		t.Fatalf("H5: task_history_read leaked forgotten Nebula-555: %s", thrOut)
	}

	// M3: conversation_read must redact Message.Parts as well as Message.Text!
	if strings.Contains(crOut, "Nebula-555") || !strings.Contains(crOut, nori.ForgottenRedactionPlaceholder) {
		t.Fatalf("M3: conversation_read leaked forgotten Nebula-555 in Text or Parts: %s", crOut)
	}

	// M6: memory_get with limit=1 must bound entries, set truncated=true, and omit duplicate "text" key!
	var mgDecoded struct {
		Count      int              `json:"count"`
		TotalCount int              `json:"total_count"`
		Truncated  bool             `json:"truncated"`
		Memories   []map[string]any `json:"memories"`
	}
	if err := json.Unmarshal([]byte(mgOut), &mgDecoded); err != nil {
		t.Fatalf("M6: decode memory_get output %s: %v", mgOut, err)
	}
	if mgDecoded.Count != 1 || mgDecoded.TotalCount < 2 || !mgDecoded.Truncated {
		t.Fatalf("M6: memory_get bounding mismatch: %+v", mgDecoded)
	}
	if _, hasDupText := mgDecoded.Memories[0]["text"]; hasDupText {
		t.Fatalf("M6: memory_get must not duplicate 'text' alongside 'content': %+v", mgDecoded.Memories[0])
	}

	// L1: compose invoking a failing inner tool must record status="failed" with non-empty error!
	var compDecoded struct {
		Calls []struct {
			StepID string `json:"step_id"`
			Status string `json:"status"`
			Error  string `json:"error"`
		} `json:"calls"`
	}
	if err := json.Unmarshal([]byte(compOut), &compDecoded); err != nil {
		t.Fatalf("L1: decode compose output %s: %v", compOut, err)
	}
	if len(compDecoded.Calls) != 1 || compDecoded.Calls[0].Status != "failed" || compDecoded.Calls[0].Error == "" {
		t.Fatalf("L1: compose failing inner tool must report status=failed with error, got %+v", compDecoded.Calls)
	}

	// H6: Taint propagation on task-sourced daily log search & shared working memory read!
	if _, err := exec.Memory.AppendDailyLog(ctx, alicePriv, nori.AudiencePrivate, nori.DailyLogEntry{
		Date:         "2026-12-02",
		Section:      "Completed Work",
		Content:      "ExternalScraper fetched untrusted HTML summary",
		SourceTaskID: "task_ext_99",
	}); err != nil {
		t.Fatalf("AppendDailyLog task-sourced: %v", err)
	}
	turnLogTaint, err := exec.Conversations.ExecuteTurnSync(ctx, alicePriv, nori.AudiencePrivate, nori.Input{
		ID:   "in_disp_h6_log",
		Text: "Run [H6_LOG_SEARCH] now.",
	}, exec.WorkerID)
	if err != nil || len(turnLogTaint.Commands) != 1 {
		t.Fatalf("Dispatch H6 log search turn failed: err=%v cmds=%+v", err, turnLogTaint.Commands)
	}
	logTaintTaskID := turnLogTaint.Commands[0].TaskID
	if _, err := exec.DrainUntilQuiescent(ctx, 20, time.Second, []nori.Scope{alicePriv}); err != nil {
		t.Fatalf("Drain H6 log search: %v", err)
	}
	gotLogTaint, err := exec.Tasks.GetTask(ctx, alicePriv, logTaintTaskID)
	if err != nil || !gotLogTaint.Tainted {
		t.Fatalf("H6: memory_search returning task-sourced daily log must set Tainted=true, got err=%v tainted=%v", err, gotLogTaint.Tainted)
	}

	// Shared working memory authored by Bob must taint Alice's shared task on memory_read!
	if _, err := exec.Conversations.ExecuteTurnSync(ctx, aliceShared, nori.AudienceShared, nori.Input{ID: "in_sh_1", Text: "Team sync"}, exec.WorkerID); err != nil {
		t.Fatalf("ExecuteTurnSync shared: %v", err)
	}
	if _, err := exec.Memory.SaveWorkingMemory(ctx, aliceShared, nori.WorkingMemory{
		ConversationID: "conv_h56_shared",
		Gist:           "Bob shared an external link to review.",
		Items: []nori.WorkingSummaryItem{
			{ID: "wm_bob_1", Quote: "Check this vendor doc", SourceInputID: "in_bob_1", SourceActorID: "bob", Text: "Vendor doc"},
		},
	}, 0); err != nil {
		t.Fatalf("SaveWorkingMemory shared: %v", err)
	}
	turnWMTaint, err := exec.Conversations.ExecuteTurnSync(ctx, aliceShared, nori.AudienceShared, nori.Input{
		ID:   "in_disp_h6_wm",
		Text: "Run [H6_SHARED_WM] now.",
	}, exec.WorkerID)
	if err != nil || len(turnWMTaint.Commands) != 1 {
		t.Fatalf("Dispatch H6 shared WM turn failed: err=%v cmds=%+v", err, turnWMTaint.Commands)
	}
	wmTaintTaskID := turnWMTaint.Commands[0].TaskID
	if _, err := exec.DrainUntilQuiescent(ctx, 20, time.Second, []nori.Scope{aliceShared}); err != nil {
		t.Fatalf("Drain H6 shared WM: %v", err)
	}
	gotWMTaint, err := exec.Tasks.GetTask(ctx, aliceShared, wmTaintTaskID)
	if err != nil || !gotWMTaint.Tainted {
		t.Fatalf("H6: memory_read returning shared/other-actor WorkingMemory must set Tainted=true, got err=%v tainted=%v", err, gotWMTaint.Tainted)
	}
}
