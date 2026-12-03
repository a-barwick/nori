package conformance_test

import (
	"context"
	"encoding/json"
	"errors"
	"strings"
	"sync"
	"testing"
	"time"
	"unicode/utf8"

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
		disposableLog, err := rt.AppendDailyLog(ctx, aliceScope, nori.AudiencePrivate, nori.DailyLogEntry{
			Date:    today,
			Section: "Context",
			Content: "Pick up dry cleaning on Elm Street",
		})
		if err != nil {
			t.Fatalf("AppendDailyLog disposable: %v", err)
		}
		if err := rt.ForgetDailyLogEntry(ctx, aliceScope, today, disposableLog.ID); err != nil {
			t.Fatalf("ForgetDailyLogEntry: %v", err)
		}
		if remaining, err := rt.GetDailyLogsByDate(ctx, aliceScope, nori.AudiencePrivate, today); err != nil {
			t.Fatalf("GetDailyLogsByDate after forget: %v", err)
		} else {
			for _, e := range remaining {
				if e.ID == disposableLog.ID {
					t.Fatalf("forgotten daily log entry %s still present", disposableLog.ID)
				}
			}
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

	t.Run("CodexRemediationSecurityAndIsolation", func(t *testing.T) {
		st := newStore(t)
		rt, err := runtime.New(st, nori.Surface{
			Identity: "Neutral assistant.",
			ModelResolver: &confStubResolver{
				handler: func(_ nori.ModelTarget, _ nori.ModelRequest) (nori.ModelResponse, error) {
					return nori.ModelResponse{Text: "ok"}, nil
				},
			},
		}, runtime.Options{WorkerID: "conf_remediation"})
		if err != nil {
			t.Fatalf("runtime.New: %v", err)
		}
		defer func() { _ = rt.Close() }()

		alicePriv := nori.Scope{NamespaceID: "ns_rem", AgentID: "nori", ConversationID: "conv_priv_alice", ActorID: "alice", Audience: nori.AudiencePrivate}
		aliceShared := nori.Scope{NamespaceID: "ns_rem", AgentID: "nori", ConversationID: "conv_shared_team", ActorID: "alice", Audience: nori.AudienceShared}
		bobShared := nori.Scope{NamespaceID: "ns_rem", AgentID: "nori", ConversationID: "conv_shared_team", ActorID: "bob", Audience: nori.AudienceShared}
		adminOnShared := nori.Scope{NamespaceID: "ns_rem", AgentID: "nori", ConversationID: "conv_shared_team", ActorID: "alice", Audience: nori.AudiencePrivate, IsAdmin: true}
		emptyActorPriv := nori.Scope{NamespaceID: "ns_rem", AgentID: "nori", ConversationID: "conv_priv_alice", Audience: nori.AudiencePrivate}

		// Create both stored private and shared conversations via real turns.
		if _, err := rt.ExecuteTurnSync(ctx, alicePriv, nori.AudiencePrivate, nori.Input{ID: "in_priv", Text: "Private hello"}); err != nil {
			t.Fatalf("ExecuteTurnSync private: %v", err)
		}
		if _, err := rt.ExecuteTurnSync(ctx, aliceShared, nori.AudienceShared, nori.Input{ID: "in_shared", Text: "Shared hello"}); err != nil {
			t.Fatalf("ExecuteTurnSync shared: %v", err)
		}

		// H1: DispatchTask binds to stored conversation audience for ALL callers (including admins).
		if _, err := rt.DispatchTask(ctx, adminOnShared, nori.AudiencePrivate, "Bad cross-audience", "Leak private into shared", 0.5); !errors.Is(err, nori.ErrUnauthorized) {
			t.Fatalf("H1: admin DispatchTask(AudiencePrivate) targeting shared conv must fail ErrUnauthorized, got %v", err)
		}
		if _, err := rt.DispatchTask(ctx, nori.Scope{NamespaceID: "ns_rem", AgentID: "nori", ConversationID: "conv_priv_alice", ActorID: "bob", Audience: nori.AudienceShared}, nori.AudienceShared, "Bad shared on private", "Access private conv as shared", 0.5); !errors.Is(err, nori.ErrUnauthorized) {
			t.Fatalf("H1: DispatchTask(AudienceShared) targeting private conv must fail ErrUnauthorized, got %v", err)
		}
		if _, err := rt.DispatchTask(ctx, emptyActorPriv, nori.AudiencePrivate, "Empty actor", "No actor", 0.5); !errors.Is(err, nori.ErrUnauthorized) {
			t.Fatalf("H1: non-admin empty ActorID DispatchTask on private conv must fail ErrUnauthorized, got %v", err)
		}

		// H2: Working Memory ownership for empty ActorID and standalone/missing conversations.
		if _, err := rt.SaveWorkingMemory(ctx, alicePriv, nori.WorkingMemory{
			ConversationID: "conv_priv_alice",
			Gist:           "Alice private notes",
			Items:          []nori.WorkingSummaryItem{{ID: "wm_p1", Quote: "private", SourceInputID: "in_priv", SourceActorID: "alice", Text: "Alice private item"}},
		}, 0); err != nil {
			t.Fatalf("SaveWorkingMemory alicePriv: %v", err)
		}
		if _, err := rt.GetWorkingMemory(ctx, emptyActorPriv, "conv_priv_alice"); !errors.Is(err, nori.ErrUnauthorized) {
			t.Fatalf("H2: empty ActorID GetWorkingMemory on private conv must fail ErrUnauthorized, got %v", err)
		}
		if _, err := rt.DismissWorkingMemoryItem(ctx, emptyActorPriv, "conv_priv_alice", "wm_p1", 0); !errors.Is(err, nori.ErrUnauthorized) {
			t.Fatalf("H2: empty ActorID DismissWorkingMemoryItem on private conv must fail ErrUnauthorized, got %v", err)
		}
		// Standalone WM (no stored Conversation record): Bob cannot read Alice's standalone WM,
		// and Alice cannot promote standalone or private WM into AudienceShared!
		standaloneAlice := nori.Scope{NamespaceID: "ns_rem", AgentID: "nori", ConversationID: "conv_orphan", ActorID: "alice", Audience: nori.AudiencePrivate}
		standaloneBob := nori.Scope{NamespaceID: "ns_rem", AgentID: "nori", ConversationID: "conv_orphan", ActorID: "bob", Audience: nori.AudiencePrivate}
		if _, err := rt.SaveWorkingMemory(ctx, standaloneAlice, nori.WorkingMemory{
			ConversationID: "conv_orphan",
			Gist:           "Standalone notes",
			Items:          []nori.WorkingSummaryItem{{ID: "wm_o1", Quote: "secret", SourceInputID: "in_o", SourceActorID: "alice", Text: "Standalone secret"}},
		}, 0); err != nil {
			t.Fatalf("SaveWorkingMemory standalone: %v", err)
		}
		if _, err := rt.GetWorkingMemory(ctx, standaloneBob, "conv_orphan"); !errors.Is(err, nori.ErrUnauthorized) {
			t.Fatalf("H2: Bob reading Alice's standalone WM must fail ErrUnauthorized, got %v", err)
		}
		if _, _, err := rt.PromoteWorkingMemoryItem(ctx, standaloneAlice, nori.AudienceShared, "conv_orphan", "wm_o1", runtime.PromoteMemoryRequest{}); !errors.Is(err, nori.ErrUnauthorized) {
			t.Fatalf("H2: promoting standalone WM into AudienceShared must fail ErrUnauthorized, got %v", err)
		}
		if _, _, err := rt.PromoteWorkingMemoryItem(ctx, alicePriv, nori.AudienceShared, "conv_priv_alice", "wm_p1", runtime.PromoteMemoryRequest{}); !errors.Is(err, nori.ErrUnauthorized) {
			t.Fatalf("H2: promoting private conv WM into AudienceShared must fail ErrUnauthorized, got %v", err)
		}

		// H7: Same-ID daily log on another date must NOT be deleted when forgetting date A.
		if _, err := rt.AppendDailyLog(ctx, alicePriv, nori.AudiencePrivate, nori.DailyLogEntry{
			ID:      "shared_log_id_1",
			Date:    "2026-12-01",
			Section: "Context",
			Content: "Met vendor Cobalt regarding Q4 invoice",
		}); err != nil {
			t.Fatalf("AppendDailyLog 12-01: %v", err)
		}
		if _, err := rt.AppendDailyLog(ctx, alicePriv, nori.AudiencePrivate, nori.DailyLogEntry{
			ID:      "shared_log_id_1",
			Date:    "2026-12-02",
			Section: "Context",
			Content: "Booked hiking permit for Yosemite Valley",
		}); err != nil {
			t.Fatalf("AppendDailyLog 12-02: %v", err)
		}
		if err := rt.ForgetDailyLogEntry(ctx, alicePriv, "2026-12-01", "shared_log_id_1"); err != nil {
			t.Fatalf("ForgetDailyLogEntry 12-01: %v", err)
		}
		day1, err := rt.GetDailyLogsByDate(ctx, alicePriv, nori.AudiencePrivate, "2026-12-01")
		if err != nil || len(day1) != 0 {
			t.Fatalf("H7: 2026-12-01 should be empty after forget, got err=%v logs=%+v", err, day1)
		}
		day2, err := rt.GetDailyLogsByDate(ctx, alicePriv, nori.AudiencePrivate, "2026-12-02")
		if err != nil || len(day2) != 1 || day2[0].ID != "shared_log_id_1" || !strings.Contains(day2[0].Content, "Yosemite") {
			t.Fatalf("H7: 2026-12-02 same-ID entry must survive, got err=%v logs=%+v", err, day2)
		}

		// H10: Short facts and verbatim source quotes match and redact reliably.
		shortMem, err := rt.Remember(ctx, alicePriv, nori.AudiencePrivate, runtime.RememberRequest{
			Content:       "Uses Go",
			Quote:         "I swear by Go daily",
			About:         "the user",
			SourceInputID: "in_short",
		})
		if err != nil {
			t.Fatalf("Remember short fact: %v", err)
		}
		if err := rt.Forget(ctx, alicePriv, shortMem.ID); err != nil {
			t.Fatalf("Forget short fact: %v", err)
		}
		shortTombs, err := rt.ListMemoryTombstones(ctx, alicePriv, nori.AudiencePrivate)
		if err != nil {
			t.Fatalf("ListMemoryTombstones: %v", err)
		}
		redShort, chShort := runtime.RedactForgottenSpans("Uses Go.", "in_other", shortTombs)
		if !chShort || strings.Contains(redShort, "Uses Go") {
			t.Fatalf("H10: short fact not redacted: changed=%v out=%q", chShort, redShort)
		}
		redQuote, chQuote := runtime.RedactForgottenSpans("I swear by Go daily, and I also bike to work.", "in_other", shortTombs)
		if !chQuote || strings.Contains(redQuote, "swear by Go") || !strings.Contains(redQuote, "bike to work") {
			t.Fatalf("H10: verbatim quote not redacted cleanly: changed=%v out=%q", chQuote, redQuote)
		}

		// H11: Bob saving matching shared memory must NOT clear Alice's shared tombstone.
		aliceSharedMem, err := rt.Remember(ctx, aliceShared, nori.AudienceShared, runtime.RememberRequest{
			Content: "Team roadmap targets Q3 Helios launch",
			About:   "the team",
			Section: "Roadmap",
		})
		if err != nil {
			t.Fatalf("Remember shared alice: %v", err)
		}
		if err := rt.Forget(ctx, aliceShared, aliceSharedMem.ID); err != nil {
			t.Fatalf("Forget shared alice: %v", err)
		}
		if _, err := rt.Remember(ctx, bobShared, nori.AudienceShared, runtime.RememberRequest{
			Content: "Team roadmap targets Q3 Helios launch",
			About:   "the team",
			Section: "Roadmap",
		}); err != nil {
			t.Fatalf("Remember shared bob: %v", err)
		}
		sharedTombsAfterBob, err := rt.ListMemoryTombstones(ctx, aliceShared, nori.AudienceShared)
		if err != nil || len(sharedTombsAfterBob) != 1 {
			t.Fatalf("H11: Bob must NOT clear Alice's shared tombstone, got err=%v tombs=%+v", err, sharedTombsAfterBob)
		}
		// Alice re-saving DOES clear Alice's own shared tombstone.
		if _, err := rt.Remember(ctx, aliceShared, nori.AudienceShared, runtime.RememberRequest{
			Content: "Team roadmap targets Q3 Helios launch",
			About:   "the team",
			Section: "Roadmap",
		}); err != nil {
			t.Fatalf("Remember shared alice re-add: %v", err)
		}
		sharedTombsAfterAlice, err := rt.ListMemoryTombstones(ctx, aliceShared, nori.AudienceShared)
		if err != nil || len(sharedTombsAfterAlice) != 0 {
			t.Fatalf("H11: Alice re-saving should clear her own tombstone, got err=%v tombs=%+v", err, sharedTombsAfterAlice)
		}

		// M1: SearchMemories with Unicode dotted capital 'İ' produces valid UTF-8 snippet without panicking.
		if _, err := rt.Remember(ctx, alicePriv, nori.AudiencePrivate, runtime.RememberRequest{
			Content: "İSTANBUL roastery makes great espresso beans for mornings",
			About:   "the user",
			Section: "Coffee",
		}); err != nil {
			t.Fatalf("Remember Turkish Unicode: %v", err)
		}
		uniHits, err := rt.SearchMemories(ctx, alicePriv, nori.AudiencePrivate, "espresso", "core", 5)
		if err != nil || len(uniHits) == 0 || !utf8.ValidString(uniHits[0].Snippet) {
			t.Fatalf("M1: Unicode snippet failed: err=%v hits=%+v", err, uniHits)
		}

		// M2: Promoting a shared daily log with edited Content attributes SourceActorID to editor & clears Quote/SourceInputID.
		aliceSharedLog, err := rt.AppendDailyLog(ctx, aliceShared, nori.AudienceShared, nori.DailyLogEntry{
			Date:          "2026-12-02",
			Section:       "Decisions",
			Content:       "Alice proposed Tuesday standup",
			Quote:         "Let's move standup to Tuesday",
			SourceInputID: "in_shared",
		})
		if err != nil {
			t.Fatalf("AppendDailyLog shared: %v", err)
		}
		reauthored, err := rt.PromoteDailyLogEntry(ctx, bobShared, nori.AudienceShared, "2026-12-02", aliceSharedLog.ID, runtime.PromoteMemoryRequest{
			Content: "Team agreed on Wednesday standup",
			Section: "Process",
		})
		if err != nil {
			t.Fatalf("PromoteDailyLogEntry reauthored by Bob: %v", err)
		}
		if reauthored.SourceActorID != "bob" || reauthored.SourceInputID != "" || reauthored.Quote != "" {
			t.Fatalf("M2: reauthored promoted memory must attribute to bob with empty SourceInputID/Quote, got %+v", reauthored)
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
