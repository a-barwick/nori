package conformance_test

import (
	"context"
	"encoding/json"
	"errors"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/a-barwick/nori/pkg/nori"
	"github.com/a-barwick/nori/pkg/runtime"
)

func runWaveEConformance(t *testing.T, newStore func(t *testing.T) *runtime.StoreHandle) {
	ctx := context.Background()

	t.Run("PinUnpinUpdateCascadeForgetDemoteWorkingSearchAndDispatchTask", func(t *testing.T) {
		st := newStore(t)

		var (
			mu            sync.Mutex
			lastOuterReqs []nori.ChatMessage
			taskToolMsgs  = map[string]string{}
		)
		resolver := &confStubResolver{
			handler: func(target nori.ModelTarget, req nori.ModelRequest) (nori.ModelResponse, error) {
				if target.Scope == nori.ScopeOuter {
					mu.Lock()
					lastOuterReqs = append([]nori.ChatMessage(nil), req.Messages...)
					mu.Unlock()
					return nori.ModelResponse{Text: "Noted."}, nil
				}
				if target.Scope == nori.ScopeTask {
					mu.Lock()
					for _, m := range req.Messages {
						if m.Role == nori.RoleTool {
							taskToolMsgs[m.Name] = m.Content
						}
					}
					seenTools := len(taskToolMsgs)
					mu.Unlock()
					if seenTools == 0 {
						return nori.ModelResponse{
							ToolCalls: []nori.ModelToolCall{
								{ID: "tc_mr", Name: "memory_read", Arguments: json.RawMessage(`{}`)},
								{ID: "tc_ms", Name: "memory_search", Arguments: json.RawMessage(`{"query":"Cedar","layer":"all","limit":5}`)},
								{ID: "tc_mg", Name: "memory_get", Arguments: json.RawMessage(`{"target":"core"}`)},
							},
						}, nil
					}
					return nori.ModelResponse{
						ToolCalls: []nori.ModelToolCall{{
							ID:        "tc_done",
							Name:      "complete",
							Arguments: json.RawMessage(`{"answer":"Verified memory tools."}`),
						}},
					}, nil
				}
				return nori.ModelResponse{Text: `{"merges":[],"core_upserts":[],"retire_ids":[]}`}, nil
			},
		}

		rt, err := runtime.New(st, nori.Surface{
			Identity:      "Neutral assistant.",
			ModelResolver: resolver,
		}, runtime.Options{WorkerID: "conf_wave_e_worker"})
		if err != nil {
			t.Fatalf("runtime.New: %v", err)
		}
		defer func() { _ = rt.Close() }()

		aliceScope := nori.Scope{
			NamespaceID:    "ns_conf_wave_e",
			AgentID:        "nori",
			ConversationID: "conv_alice",
			ActorID:        "alice",
			ActorName:      "Alice",
			Audience:       nori.AudiencePrivate,
		}
		bobScope := nori.Scope{
			NamespaceID:    "ns_conf_wave_e",
			AgentID:        "nori",
			ConversationID: "conv_bob",
			ActorID:        "bob",
			ActorName:      "Bob",
			Audience:       nori.AudiencePrivate,
		}
		sharedScope := nori.Scope{
			NamespaceID:    "ns_conf_wave_e",
			AgentID:        "nori",
			ConversationID: "conv_shared",
			ActorID:        "alice",
			Audience:       nori.AudienceShared,
		}

		if _, err := rt.EnsureConversation(ctx, aliceScope, nori.AudiencePrivate); err != nil {
			t.Fatalf("EnsureConversation alice: %v", err)
		}
		if _, err := rt.EnsureConversation(ctx, bobScope, nori.AudiencePrivate); err != nil {
			t.Fatalf("EnsureConversation bob: %v", err)
		}
		if _, err := rt.EnsureConversation(ctx, sharedScope, nori.AudienceShared); err != nil {
			t.Fatalf("EnsureConversation shared: %v", err)
		}

		// 1. Pin / unpin bug fix & UpdateCoreMemory CAS via public Runtime API.
		m1, err := rt.Remember(ctx, aliceScope, nori.AudiencePrivate, runtime.RememberRequest{
			Content: "Prefers Cedar scented candles",
			About:   "the user",
			Section: "Home",
			Pinned:  true,
		})
		if err != nil || !m1.Pinned {
			t.Fatalf("Remember pinned: err=%v mem=%+v", err, m1)
		}
		unpin := false
		m1, err = rt.Remember(ctx, aliceScope, nori.AudiencePrivate, runtime.RememberRequest{
			ReplacesID:       m1.ID,
			Content:          "Prefers Cedar wood notes",
			SetPinned:        &unpin,
			ExpectedRevision: m1.Revision,
		})
		if err != nil || m1.Pinned {
			t.Fatalf("Remember SetPinned=false failed to unpin: err=%v mem=%+v", err, m1)
		}
		m1, err = rt.SetCoreMemoryPinned(ctx, aliceScope, m1.ID, true, m1.Revision)
		if err != nil || !m1.Pinned {
			t.Fatalf("SetCoreMemoryPinned(true): err=%v mem=%+v", err, m1)
		}
		m1, err = rt.SetCoreMemoryPinned(ctx, aliceScope, m1.ID, false, m1.Revision)
		if err != nil || m1.Pinned {
			t.Fatalf("SetCoreMemoryPinned(false): err=%v mem=%+v", err, m1)
		}
		pin := true
		m1, err = rt.UpdateCoreMemory(ctx, aliceScope, nori.AudiencePrivate, m1.ID, runtime.UpdateCoreMemoryRequest{
			Content:          "Loves Cedar trail runs",
			Section:          "Outdoors",
			Pinned:           &pin,
			ExpectedRevision: m1.Revision,
		})
		if err != nil || !m1.Pinned || m1.Content != "Loves Cedar trail runs" || m1.Section != "Outdoors" {
			t.Fatalf("UpdateCoreMemory mismatch: err=%v mem=%+v", err, m1)
		}
		if _, err := rt.UpdateCoreMemory(ctx, aliceScope, nori.AudiencePrivate, m1.ID, runtime.UpdateCoreMemoryRequest{
			Content:          "Stale edit",
			ExpectedRevision: m1.Revision - 1,
		}); !errors.Is(err, nori.ErrConflict) {
			t.Fatalf("stale UpdateCoreMemory: want ErrConflict, got %v", err)
		}

		// 2. Cascade Forget + RedactForgottenSpans in live outer turn.
		if _, err := rt.ExecuteTurnSync(ctx, aliceScope, nori.AudiencePrivate, nori.Input{
			ID:   "in_conf_1",
			Text: "We are testing Zephyr analytics for billing, and I love Cedar trail runs.",
		}); err != nil {
			t.Fatalf("ExecuteTurnSync 1: %v", err)
		}
		zephyrMem, err := rt.Remember(ctx, aliceScope, nori.AudiencePrivate, runtime.RememberRequest{
			Content:       "Testing Zephyr analytics for billing",
			About:         "the user",
			Section:       "Work",
			SourceInputID: "in_conf_1",
		})
		if err != nil {
			t.Fatalf("Remember zephyr: %v", err)
		}
		today := time.Now().UTC().Format("2006-01-02")
		if _, err := rt.AppendDailyLog(ctx, aliceScope, nori.AudiencePrivate, nori.DailyLogEntry{
			Date:          today,
			Section:       "Decisions",
			Content:       "Testing Zephyr analytics for billing",
			SourceInputID: "in_conf_1",
		}); err != nil {
			t.Fatalf("AppendDailyLog zephyr: %v", err)
		}
		if _, err := rt.AppendDailyLog(ctx, aliceScope, nori.AudiencePrivate, nori.DailyLogEntry{
			Date:          today,
			Section:       "Context",
			Content:       "Signed up for Cedar trail race",
			SourceInputID: "in_conf_1",
		}); err != nil {
			t.Fatalf("AppendDailyLog cedar: %v", err)
		}
		wmSaved, err := rt.SaveWorkingMemory(ctx, aliceScope, nori.WorkingMemory{
			ConversationID: "conv_alice",
			Gist:           "Testing Zephyr analytics for billing. Signed up for Cedar trail race.",
			Items: []nori.WorkingSummaryItem{
				{ID: "wm_z", Quote: "testing Zephyr analytics for billing", SourceInputID: "in_conf_1", SourceActorID: "alice", Text: "Zephyr analytics"},
				{ID: "wm_c", Quote: "love Cedar trail runs", SourceInputID: "in_conf_1", SourceActorID: "alice", Text: "Cedar trail runs"},
			},
		}, 0)
		if err != nil {
			t.Fatalf("SaveWorkingMemory: %v", err)
		}
		if wmSaved.MaxBytes != nori.MaxWorkingMemoryBytes {
			t.Fatalf("unexpected MaxBytes: %d", wmSaved.MaxBytes)
		}

		if err := rt.Forget(ctx, aliceScope, zephyrMem.ID); err != nil {
			t.Fatalf("Forget(zephyr): %v", err)
		}

		// Verify tombstone persisted + isolated from Bob/shared + DailyLog & WM scrubbed.
		tombs, err := rt.ListMemoryTombstones(ctx, aliceScope, nori.AudiencePrivate)
		if err != nil || len(tombs) != 1 {
			t.Fatalf("expected 1 alice tombstone, got err=%v tombs=%+v", err, tombs)
		}
		if bobTombs, err := rt.ListMemoryTombstones(ctx, bobScope, nori.AudiencePrivate); err != nil || len(bobTombs) != 0 {
			t.Fatalf("Bob must see 0 tombstones, got err=%v tombs=%+v", err, bobTombs)
		}
		redacted, changed := runtime.RedactForgottenSpans("We are testing Zephyr analytics for billing, and I love Cedar trail runs.", "in_conf_1", tombs)
		if !changed || strings.Contains(strings.ToLower(redacted), "zephyr") || !strings.Contains(redacted, nori.ForgottenRedactionPlaceholder) || !strings.Contains(redacted, "Cedar trail runs") {
			t.Fatalf("RedactForgottenSpans mismatch: changed=%v out=%q", changed, redacted)
		}

		logsToday, err := rt.GetDailyLogsByDate(ctx, aliceScope, nori.AudiencePrivate, today)
		if err != nil || len(logsToday) != 1 || !strings.Contains(logsToday[0].Content, "Cedar") {
			t.Fatalf("expected only Cedar daily log after cascade forget, got err=%v logs=%+v", err, logsToday)
		}
		wmAfter, err := rt.GetWorkingMemory(ctx, aliceScope, "conv_alice")
		if err != nil || wmAfter == nil || strings.Contains(strings.ToLower(wmAfter.Gist), "zephyr") || len(wmAfter.Items) != 1 || wmAfter.Items[0].ID != "wm_c" {
			t.Fatalf("WorkingMemory not scrubbed cleanly: err=%v wm=%+v", err, wmAfter)
		}

		// Next turn prompt redacts Zephyr clause in recent history.
		if _, err := rt.ExecuteTurnSync(ctx, aliceScope, nori.AudiencePrivate, nori.Input{
			ID:   "in_conf_2",
			Text: "Remind me what I'm training for.",
		}); err != nil {
			t.Fatalf("ExecuteTurnSync 2: %v", err)
		}
		mu.Lock()
		msgs := append([]nori.ChatMessage(nil), lastOuterReqs...)
		mu.Unlock()
		sawPlaceholder := false
		for _, msg := range msgs {
			if strings.Contains(strings.ToLower(msg.Content), "zephyr") {
				t.Fatalf("outer prompt leaked forgotten Zephyr fact: %+v", msg)
			}
			if strings.Contains(msg.Content, nori.ForgottenRedactionPlaceholder) {
				sawPlaceholder = true
			}
		}
		if !sawPlaceholder {
			t.Fatalf("expected %q in outer prompt history, got %+v", nori.ForgottenRedactionPlaceholder, msgs)
		}

		// 3. WorkingMemory promote & dismiss + DailyLog promote & forget + Demote without tombstone.
		promotedWM, wmAfterPromote, err := rt.PromoteWorkingMemoryItem(ctx, aliceScope, nori.AudiencePrivate, "conv_alice", "wm_c", runtime.PromoteMemoryRequest{
			Section:          "Fitness",
			ExpectedRevision: wmAfter.Revision,
		})
		if err != nil || promotedWM.Content != "Cedar trail runs" || len(wmAfterPromote.Items) != 0 {
			t.Fatalf("PromoteWorkingMemoryItem mismatch: err=%v core=%+v wm=%+v", err, promotedWM, wmAfterPromote)
		}

		demotedEntry, err := rt.DemoteCoreMemory(ctx, aliceScope, nori.AudiencePrivate, promotedWM.ID)
		if err != nil || demotedEntry.Date != today {
			t.Fatalf("DemoteCoreMemory: err=%v entry=%+v", err, demotedEntry)
		}
		tombsAfterDemote, _ := rt.ListMemoryTombstones(ctx, aliceScope, nori.AudiencePrivate)
		if len(tombsAfterDemote) != 1 {
			t.Fatalf("DemoteCoreMemory must NOT add a tombstone, got %d", len(tombsAfterDemote))
		}

		promotedLog, err := rt.PromoteDailyLogEntry(ctx, aliceScope, nori.AudiencePrivate, today, demotedEntry.ID, runtime.PromoteMemoryRequest{
			Section: "Trails",
		})
		if err != nil || promotedLog.Section != "Trails" {
			t.Fatalf("PromoteDailyLogEntry: err=%v mem=%+v", err, promotedLog)
		}
		if err := rt.ForgetDailyLogEntry(ctx, aliceScope, today, demotedEntry.ID); err != nil {
			t.Fatalf("ForgetDailyLogEntry: %v", err)
		}

		// 4. SearchMemories audience isolation & Dream smoke check.
		hits, err := rt.SearchMemories(ctx, aliceScope, nori.AudiencePrivate, "Cedar", "all", 10)
		if err != nil || len(hits) == 0 {
			t.Fatalf("SearchMemories alice Cedar: err=%v hits=%+v", err, hits)
		}
		sharedHits, err := rt.SearchMemories(ctx, sharedScope, nori.AudienceShared, "Cedar", "all", 10)
		if err != nil || len(sharedHits) != 0 {
			t.Fatalf("SearchMemories shared must NOT leak Alice's private Cedar memories: err=%v hits=%+v", err, sharedHits)
		}
		if _, err := rt.Dream(ctx, aliceScope); err != nil {
			t.Fatalf("Dream: %v", err)
		}

		// 5. DispatchTask creates queued TaskRun and executes inner memory tools cleanly.
		tr, err := rt.DispatchTask(ctx, aliceScope, nori.AudiencePrivate, "Check memory", "Verify memory inner tools", 0.50)
		if err != nil || tr.Status != nori.TaskQueued || tr.Title != "Check memory" {
			t.Fatalf("DispatchTask mismatch: err=%v tr=%+v", err, tr)
		}
		for i := 0; i < 6; i++ {
			worked, stepErr := rt.StepWorkerOnce(ctx)
			if stepErr != nil {
				t.Fatalf("StepWorkerOnce %d: %v", i, stepErr)
			}
			got, gErr := rt.GetTask(ctx, aliceScope, tr.ID)
			if gErr == nil && got.Status == nori.TaskCompleted {
				break
			}
			if !worked {
				break
			}
		}
		doneTask, err := rt.GetTask(ctx, aliceScope, tr.ID)
		if err != nil || doneTask.Status != nori.TaskCompleted {
			t.Fatalf("dispatched task did not complete: err=%v status=%s", err, doneTask.Status)
		}
		mu.Lock()
		gotMR := taskToolMsgs["memory_read"]
		gotMS := taskToolMsgs["memory_search"]
		gotMG := taskToolMsgs["memory_get"]
		mu.Unlock()
		if !strings.Contains(gotMR, "Cedar") || !strings.Contains(gotMS, "Cedar") || !strings.Contains(gotMG, "Cedar") {
			t.Fatalf("inner memory tools missing Cedar: read=%s search=%s get=%s", gotMR, gotMS, gotMG)
		}
	})
}

func TestWaveEConformance_Memstore(t *testing.T) {
	runWaveEConformance(t, func(t *testing.T) *runtime.StoreHandle {
		t.Helper()
		st := runtime.NewMemStore()
		t.Cleanup(func() { _ = st.Close() })
		return st
	})
}

func TestWaveEConformance_Postgres(t *testing.T) {
	runWaveEConformance(t, func(t *testing.T) *runtime.StoreHandle {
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
