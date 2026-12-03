package postgres_test

import (
	"context"
	"encoding/json"
	"errors"
	"strings"
	"sync"
	"testing"
	"time"
	"unicode/utf8"

	"github.com/a-barwick/nori/internal/store"
	"github.com/a-barwick/nori/pkg/nori"
	"github.com/a-barwick/nori/pkg/runtime"
)

func TestPostgres_WaveEMemoryTombstonesRLSIsolationAndLifecycle(t *testing.T) {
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

	var (
		mu          sync.Mutex
		outerPrompt []nori.ChatMessage
		toolResults = map[string]string{}
	)
	model := &pgWaveDModel{
		handler: func(target nori.ModelTarget, req nori.ModelRequest, onDelta func(nori.ModelStreamDelta)) (nori.ModelResponse, error) {
			if target.Scope == nori.ScopeOuter {
				mu.Lock()
				outerPrompt = append([]nori.ChatMessage(nil), req.Messages...)
				mu.Unlock()
				if onDelta != nil {
					onDelta(nori.ModelStreamDelta{TextDelta: "Acknowledged.", Done: true})
				}
				return nori.ModelResponse{Text: "Acknowledged.", StopReason: "stop"}, nil
			}
			if target.Scope == nori.ScopeTask {
				mu.Lock()
				for _, m := range req.Messages {
					if m.Role == nori.RoleTool {
						toolResults[m.Name+":"+m.ToolCallID] = m.Content
					}
				}
				count := len(toolResults)
				mu.Unlock()
				if count == 0 {
					return nori.ModelResponse{
						ToolCalls: []nori.ModelToolCall{
							{ID: "pg_mr", Name: "memory_read", Arguments: json.RawMessage(`{}`)},
							{ID: "pg_ms", Name: "memory_search", Arguments: json.RawMessage(`{"query":"Boreal","layer":"all","limit":10}`)},
							{ID: "pg_mg_log", Name: "memory_get", Arguments: json.RawMessage(`{"target":"daily_log","date":"` + time.Now().UTC().Format("2006-01-02") + `"}`)},
						},
					}, nil
				}
				return nori.ModelResponse{
					ToolCalls: []nori.ModelToolCall{{
						ID:        "pg_complete",
						Name:      "complete",
						Arguments: json.RawMessage(`{"answer":"Postgres memory tools verified."}`),
					}},
				}, nil
			}
			return nori.ModelResponse{Text: `{"merges":[],"core_upserts":[],"retire_ids":[]}`}, nil
		},
	}

	rt, err := runtime.New(stHandle, nori.Surface{
		Identity:      "Neutral assistant.",
		ModelResolver: model,
	}, runtime.Options{WorkerID: "pg_wave_e_worker"})
	if err != nil {
		t.Fatalf("runtime.New: %v", err)
	}
	defer func() { _ = rt.Close() }()

	aliceScope := nori.Scope{
		NamespaceID:    "ns_pg_wave_e",
		AgentID:        "nori",
		ConversationID: "conv_alice",
		ActorID:        "alice",
		ActorName:      "Alice",
		Audience:       nori.AudiencePrivate,
	}
	bobScope := nori.Scope{
		NamespaceID:    "ns_pg_wave_e",
		AgentID:        "nori",
		ConversationID: "conv_bob",
		ActorID:        "bob",
		ActorName:      "Bob",
		Audience:       nori.AudiencePrivate,
	}
	sharedScope := nori.Scope{
		NamespaceID:    "ns_pg_wave_e",
		AgentID:        "nori",
		ConversationID: "conv_shared",
		ActorID:        "alice",
		Audience:       nori.AudienceShared,
	}
	otherNsScope := nori.Scope{
		NamespaceID:    "ns_pg_wave_e_other",
		AgentID:        "nori",
		ConversationID: "conv_other",
		ActorID:        "alice",
		Audience:       nori.AudiencePrivate,
	}

	for _, pair := range []struct {
		sc  nori.Scope
		aud nori.Audience
	}{
		{aliceScope, nori.AudiencePrivate},
		{bobScope, nori.AudiencePrivate},
		{sharedScope, nori.AudienceShared},
		{otherNsScope, nori.AudiencePrivate},
	} {
		if _, err := rt.EnsureConversation(ctx, pair.sc, pair.aud); err != nil {
			t.Fatalf("EnsureConversation(%s): %v", pair.sc.NamespaceID, err)
		}
	}

	today := time.Now().UTC().Format("2006-01-02")

	// 1. Seed Alice's multi-fact conversation turn, Core Memories, Daily Logs, and Working Memory.
	if _, err := rt.ExecuteTurnSync(ctx, aliceScope, nori.AudiencePrivate, nori.Input{
		ID:   "in_pg_multi",
		Text: "We are testing Cobalt payroll software, and I booked a Boreal cabin for January.",
	}); err != nil {
		t.Fatalf("ExecuteTurnSync alice multi-fact: %v", err)
	}
	cobaltMem, err := rt.Remember(ctx, aliceScope, nori.AudiencePrivate, runtime.RememberRequest{
		Content:       "Testing Cobalt payroll software",
		About:         "the user",
		Section:       "Work",
		SourceInputID: "in_pg_multi",
		Pinned:        true,
	})
	if err != nil || !cobaltMem.Pinned {
		t.Fatalf("Remember cobalt: err=%v mem=%+v", err, cobaltMem)
	}
	borealMem, err := rt.Remember(ctx, aliceScope, nori.AudiencePrivate, runtime.RememberRequest{
		Content:       "Booked a Boreal cabin for January",
		About:         "the user",
		Section:       "Travel",
		SourceInputID: "in_pg_multi",
	})
	if err != nil {
		t.Fatalf("Remember boreal: %v", err)
	}
	if _, err := rt.AppendDailyLog(ctx, aliceScope, nori.AudiencePrivate, nori.DailyLogEntry{
		Date:          today,
		Section:       "Decisions",
		Content:       "Testing Cobalt payroll software",
		SourceInputID: "in_pg_multi",
	}); err != nil {
		t.Fatalf("AppendDailyLog alice cobalt: %v", err)
	}
	if _, err := rt.AppendDailyLog(ctx, aliceScope, nori.AudiencePrivate, nori.DailyLogEntry{
		Date:          today,
		Section:       "Context",
		Content:       "Boreal cabin reservation confirmed",
		SourceInputID: "in_pg_multi",
	}); err != nil {
		t.Fatalf("AppendDailyLog alice boreal: %v", err)
	}
	if _, err := rt.SaveWorkingMemory(ctx, aliceScope, nori.WorkingMemory{
		ConversationID: "conv_alice",
		Gist:           "Testing Cobalt payroll software. Booked a Boreal cabin for January.",
		Items: []nori.WorkingSummaryItem{
			{ID: "pg_wm_cobalt", Quote: "testing Cobalt payroll software", SourceInputID: "in_pg_multi", SourceActorID: "alice", Text: "Cobalt payroll software"},
			{ID: "pg_wm_boreal", Quote: "booked a Boreal cabin for January", SourceInputID: "in_pg_multi", SourceActorID: "alice", Text: "Boreal cabin"},
		},
	}, 0); err != nil {
		t.Fatalf("SaveWorkingMemory alice: %v", err)
	}

	// Seed Bob's private data and Shared data mentioning Cobalt & Boreal.
	if _, err := rt.Remember(ctx, bobScope, nori.AudiencePrivate, runtime.RememberRequest{
		Content: "Bob uses Cobalt payroll software privately",
		About:   "Bob",
		Section: "Work",
	}); err != nil {
		t.Fatalf("Remember bob: %v", err)
	}
	if _, err := rt.AppendDailyLog(ctx, bobScope, nori.AudiencePrivate, nori.DailyLogEntry{
		Date:    today,
		Section: "Context",
		Content: "Bob logged Cobalt payroll software check",
	}); err != nil {
		t.Fatalf("AppendDailyLog bob: %v", err)
	}
	if _, err := rt.SaveWorkingMemory(ctx, bobScope, nori.WorkingMemory{
		ConversationID: "conv_bob",
		Gist:           "Bob discussed Cobalt payroll software.",
		Items: []nori.WorkingSummaryItem{
			{ID: "bob_wm_c", Quote: "Cobalt payroll", SourceInputID: "in_bob", SourceActorID: "bob", Text: "Cobalt payroll software"},
		},
	}, 0); err != nil {
		t.Fatalf("SaveWorkingMemory bob: %v", err)
	}
	if _, err := rt.Remember(ctx, sharedScope, nori.AudienceShared, runtime.RememberRequest{
		Content: "Shared Boreal team retreat in February",
		About:   "Team",
		Section: "Events",
	}); err != nil {
		t.Fatalf("Remember shared: %v", err)
	}

	// 2. Pin/unpin & optimistic CAS under Postgres 18.
	unpinnedCobalt, err := rt.SetCoreMemoryPinned(ctx, aliceScope, cobaltMem.ID, false, cobaltMem.Revision)
	if err != nil || unpinnedCobalt.Pinned {
		t.Fatalf("SetCoreMemoryPinned(false) under Postgres: err=%v mem=%+v", err, unpinnedCobalt)
	}
	if _, err := rt.SetCoreMemoryPinned(ctx, aliceScope, cobaltMem.ID, true, cobaltMem.Revision); !errors.Is(err, nori.ErrConflict) {
		t.Fatalf("stale SetCoreMemoryPinned under Postgres: want ErrConflict, got %v", err)
	}

	// 3. Cascade Forget of Alice's Cobalt memory under Postgres 18 FORCE RLS!
	if err := rt.ForgetCoreMemory(ctx, aliceScope, cobaltMem.ID, unpinnedCobalt.Revision); err != nil {
		t.Fatalf("ForgetCoreMemory: %v", err)
	}

	// Verify durable KindMemoryTombstone persisted in Postgres under RLS!
	aliceTombs, err := rt.ListMemoryTombstones(ctx, aliceScope, nori.AudiencePrivate)
	if err != nil || len(aliceTombs) != 1 || aliceTombs[0].Visibility != nori.VisibilityActorPrivate {
		t.Fatalf("expected 1 actor_private tombstone in Postgres, got err=%v tombs=%+v", err, aliceTombs)
	}

	// Direct store RLS check: Bob, Shared audience, and other namespace CANNOT read Alice's KindMemoryTombstone!
	for _, tc := range []struct {
		name string
		sc   nori.Scope
	}{
		{"bob_private", bobScope},
		{"shared_audience", sharedScope},
		{"other_namespace", otherNsScope},
	} {
		if err := db.Store.WithTx(ctx, tc.sc, func(tx store.Tx) error {
			recs, err := tx.ListRecords(ctx, store.ListRecordsOpts{Kind: store.KindMemoryTombstone})
			if err != nil {
				return err
			}
			if len(recs) != 0 {
				t.Fatalf("RLS leak for %s: saw %d tombstones", tc.name, len(recs))
			}
			return nil
		}); err != nil {
			t.Fatalf("WithTx(%s): %v", tc.name, err)
		}
	}

	// Verify Alice's Daily Log & Working Memory scrubbed Cobalt while preserving Boreal, AND Bob's Cobalt data untouched!
	aliceLogs, err := rt.GetDailyLogsByDate(ctx, aliceScope, nori.AudiencePrivate, today)
	if err != nil || len(aliceLogs) != 1 || !strings.Contains(aliceLogs[0].Content, "Boreal") {
		t.Fatalf("Alice Postgres daily logs mismatch: err=%v logs=%+v", err, aliceLogs)
	}
	aliceWM, err := rt.GetWorkingMemory(ctx, aliceScope, "conv_alice")
	if err != nil || aliceWM == nil || strings.Contains(strings.ToLower(aliceWM.Gist), "cobalt") || len(aliceWM.Items) != 1 || aliceWM.Items[0].ID != "pg_wm_boreal" {
		t.Fatalf("Alice Postgres WorkingMemory mismatch: err=%v wm=%+v", err, aliceWM)
	}
	bobLogs, err := rt.GetDailyLogsByDate(ctx, bobScope, nori.AudiencePrivate, today)
	if err != nil || len(bobLogs) != 1 || !strings.Contains(bobLogs[0].Content, "Cobalt") {
		t.Fatalf("Bob Postgres daily log must be untouched: err=%v logs=%+v", err, bobLogs)
	}
	bobWM, err := rt.GetWorkingMemory(ctx, bobScope, "conv_bob")
	if err != nil || bobWM == nil || !strings.Contains(bobWM.Gist, "Cobalt") || len(bobWM.Items) != 1 {
		t.Fatalf("Bob Postgres WorkingMemory must be untouched: err=%v wm=%+v", err, bobWM)
	}

	// 4. Verify live outer turn prompt redacts Cobalt clause under Postgres while preserving Boreal!
	if _, err := rt.ExecuteTurnSync(ctx, aliceScope, nori.AudiencePrivate, nori.Input{
		ID:   "in_pg_followup",
		Text: "What trips do I have coming up?",
	}); err != nil {
		t.Fatalf("ExecuteTurnSync followup: %v", err)
	}
	mu.Lock()
	captured := append([]nori.ChatMessage(nil), outerPrompt...)
	mu.Unlock()
	redactedFound := false
	for _, msg := range captured {
		if strings.Contains(strings.ToLower(msg.Content), "cobalt") {
			t.Fatalf("Postgres outer prompt leaked forgotten Cobalt fact: %+v", msg)
		}
		if strings.Contains(msg.Content, nori.ForgottenRedactionPlaceholder) && strings.Contains(msg.Content, "Boreal cabin") {
			redactedFound = true
		}
	}
	if !redactedFound {
		t.Fatalf("expected redacted clause with Boreal preserved in Postgres prompt: %+v", captured)
	}

	// 5. DemoteCoreMemory moves Boreal to Daily Log WITHOUT tombstone; PromoteWorkingMemoryItem promotes pg_wm_boreal.
	demoted, err := rt.DemoteCoreMemory(ctx, aliceScope, nori.AudiencePrivate, borealMem.ID)
	if err != nil || demoted.Date != today {
		t.Fatalf("DemoteCoreMemory: err=%v entry=%+v", err, demoted)
	}
	tombsAfterDemote, _ := rt.ListMemoryTombstones(ctx, aliceScope, nori.AudiencePrivate)
	if len(tombsAfterDemote) != 1 {
		t.Fatalf("DemoteCoreMemory must NOT create a tombstone in Postgres, got %d", len(tombsAfterDemote))
	}
	promotedCore, wmAfterPromote, err := rt.PromoteWorkingMemoryItem(ctx, aliceScope, nori.AudiencePrivate, "conv_alice", "pg_wm_boreal", runtime.PromoteMemoryRequest{
		Section:          "Travel",
		ExpectedRevision: aliceWM.Revision,
	})
	if err != nil || promotedCore.Section != "Travel" || len(wmAfterPromote.Items) != 0 {
		t.Fatalf("PromoteWorkingMemoryItem under Postgres: err=%v core=%+v wm=%+v", err, promotedCore, wmAfterPromote)
	}

	// 6. SearchMemories & inner-loop memory tools under Postgres 18!
	sharedSearch, err := rt.SearchMemories(ctx, sharedScope, nori.AudienceShared, "Boreal", "all", 10)
	if err != nil || len(sharedSearch) != 1 || !strings.Contains(sharedSearch[0].Content, "Shared Boreal") {
		t.Fatalf("SearchMemories shared audience RLS mismatch: err=%v hits=%+v", err, sharedSearch)
	}
	tr, err := rt.DispatchTask(ctx, aliceScope, nori.AudiencePrivate, "Inspect Boreal", "Read and search Boreal memories", 1.0)
	if err != nil {
		t.Fatalf("DispatchTask: %v", err)
	}
	for i := 0; i < 6; i++ {
		_, stepErr := rt.StepWorkerOnce(ctx)
		if stepErr != nil {
			t.Fatalf("StepWorkerOnce %d: %v", i, stepErr)
		}
		got, gErr := rt.GetTask(ctx, aliceScope, tr.ID)
		if gErr == nil && got.Status == nori.TaskCompleted {
			break
		}
	}
	finalTask, err := rt.GetTask(ctx, aliceScope, tr.ID)
	if err != nil || finalTask.Status != nori.TaskCompleted {
		t.Fatalf("Postgres task did not complete: err=%v task=%+v", err, finalTask)
	}
	mu.Lock()
	mrOut := toolResults["memory_read:pg_mr"]
	msOut := toolResults["memory_search:pg_ms"]
	mgOut := toolResults["memory_get:pg_mg_log"]
	mu.Unlock()
	if !strings.Contains(mrOut, "Boreal") || strings.Contains(mrOut, "Cobalt") || strings.Contains(mrOut, "Bob") {
		t.Fatalf("Postgres memory_read isolation/redaction mismatch: %s", mrOut)
	}
	if !strings.Contains(msOut, "Boreal") || strings.Contains(msOut, "Cobalt") || strings.Contains(msOut, "Bob") {
		t.Fatalf("Postgres memory_search isolation/redaction mismatch: %s", msOut)
	}
	if !strings.Contains(mgOut, "Boreal") || strings.Contains(mgOut, "Cobalt") || strings.Contains(mgOut, "Bob") {
		t.Fatalf("Postgres memory_get daily_log isolation/redaction mismatch: %s", mgOut)
	}

	// 7. Codex remediation checks under Postgres 18 + FORCE RLS (H1, H7, H11, M1).
	// H1: DispatchTask rejects audience mismatch even for admin.
	adminMismatch := nori.Scope{NamespaceID: aliceScope.NamespaceID, AgentID: aliceScope.AgentID, ConversationID: "conv_shared", ActorID: "alice", Audience: nori.AudiencePrivate, IsAdmin: true}
	if _, err := rt.DispatchTask(ctx, adminMismatch, nori.AudiencePrivate, "Mismatch", "Should fail", 0.5); !errors.Is(err, nori.ErrUnauthorized) {
		t.Fatalf("Postgres H1: DispatchTask(private) on conv_shared must fail ErrUnauthorized, got %v", err)
	}
	if _, err := rt.DispatchTask(ctx, nori.Scope{NamespaceID: aliceScope.NamespaceID, AgentID: aliceScope.AgentID, ConversationID: "conv_alice", ActorID: "bob", Audience: nori.AudienceShared}, nori.AudienceShared, "Mismatch", "Should fail", 0.5); !errors.Is(err, nori.ErrUnauthorized) {
		t.Fatalf("Postgres H1: DispatchTask(shared) on conv_alice must fail ErrUnauthorized, got %v", err)
	}

	// H7: Same-ID daily log on another date survives ForgetDailyLogEntry under Postgres.
	if _, err := rt.AppendDailyLog(ctx, aliceScope, nori.AudiencePrivate, nori.DailyLogEntry{
		ID:      "pg_same_id",
		Date:    "2026-12-01",
		Section: "Context",
		Content: "Temporary vendor call on Dec 1",
	}); err != nil {
		t.Fatalf("Postgres AppendDailyLog 12-01: %v", err)
	}
	if _, err := rt.AppendDailyLog(ctx, aliceScope, nori.AudiencePrivate, nori.DailyLogEntry{
		ID:      "pg_same_id",
		Date:    "2026-12-02",
		Section: "Context",
		Content: "Confirmed Aurora summit itinerary",
	}); err != nil {
		t.Fatalf("Postgres AppendDailyLog 12-02: %v", err)
	}
	if err := rt.ForgetDailyLogEntry(ctx, aliceScope, "2026-12-01", "pg_same_id"); err != nil {
		t.Fatalf("Postgres ForgetDailyLogEntry 12-01: %v", err)
	}
	pgDay2, err := rt.GetDailyLogsByDate(ctx, aliceScope, nori.AudiencePrivate, "2026-12-02")
	if err != nil {
		t.Fatalf("Postgres GetDailyLogsByDate 12-02: %v", err)
	}
	foundSameID := false
	for _, e := range pgDay2 {
		if e.ID == "pg_same_id" && strings.Contains(e.Content, "Aurora summit") {
			foundSameID = true
		}
	}
	if !foundSameID {
		t.Fatalf("Postgres H7: same-ID entry on 2026-12-02 was erroneously deleted: %+v", pgDay2)
	}

	// H11: Bob remembering matching shared memory does NOT clear Alice's shared tombstone.
	aliceSh := nori.Scope{NamespaceID: aliceScope.NamespaceID, AgentID: aliceScope.AgentID, ConversationID: "conv_shared", ActorID: "alice", Audience: nori.AudienceShared}
	bobSh := nori.Scope{NamespaceID: aliceScope.NamespaceID, AgentID: aliceScope.AgentID, ConversationID: "conv_shared", ActorID: "bob", Audience: nori.AudienceShared}
	shMem, err := rt.Remember(ctx, aliceSh, nori.AudienceShared, runtime.RememberRequest{
		Content: "Shared vendor Keystone contract",
		About:   "the team",
	})
	if err != nil {
		t.Fatalf("Postgres Remember shared alice: %v", err)
	}
	if err := rt.Forget(ctx, aliceSh, shMem.ID); err != nil {
		t.Fatalf("Postgres Forget shared alice: %v", err)
	}
	if _, err := rt.Remember(ctx, bobSh, nori.AudienceShared, runtime.RememberRequest{
		Content: "Shared vendor Keystone contract",
		About:   "the team",
	}); err != nil {
		t.Fatalf("Postgres Remember shared bob: %v", err)
	}
	shTombs, err := rt.ListMemoryTombstones(ctx, aliceSh, nori.AudienceShared)
	if err != nil || len(shTombs) == 0 {
		t.Fatalf("Postgres H11: Bob cleared Alice's shared tombstone! err=%v tombs=%+v", err, shTombs)
	}

	// M1: Turkish Unicode 'İ' snippet under Postgres.
	if _, err := rt.Remember(ctx, aliceScope, nori.AudiencePrivate, runtime.RememberRequest{
		Content: "İZMİR olive oil tasting notes for winter cooking",
		About:   "the user",
	}); err != nil {
		t.Fatalf("Postgres Remember Unicode: %v", err)
	}
	pgUniHits, err := rt.SearchMemories(ctx, aliceScope, nori.AudiencePrivate, "tasting", "core", 5)
	if err != nil || len(pgUniHits) == 0 || !utf8.ValidString(pgUniHits[0].Snippet) {
		t.Fatalf("Postgres M1: Unicode snippet invalid: err=%v hits=%+v", err, pgUniHits)
	}
}
