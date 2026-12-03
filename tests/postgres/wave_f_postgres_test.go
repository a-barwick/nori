package postgres_test

import (
	"context"
	"encoding/json"
	"errors"
	"slices"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/a-barwick/nori/pkg/nori"
	"github.com/a-barwick/nori/pkg/runtime"
)

type pgWaveFExt struct{}

func (pgWaveFExt) Name() string { return "pg_wave_f_ext" }

func (pgWaveFExt) Tools(_ context.Context, _ nori.Scope) ([]nori.ExtensionTool, error) {
	return []nori.ExtensionTool{{
		Spec: nori.ToolSpec{
			Name:        "pg_emit_artifact",
			Description: "Emits opaque artifact and result parts.",
			Parameters:  json.RawMessage(`{"type":"object","properties":{}}`),
		},
		EffectClass: nori.EffectIdempotentWrite,
		DirectTurn:  true,
		Handler: func(_ context.Context, call nori.ToolCallContext, _ json.RawMessage) (json.RawMessage, error) {
			call.EmitPart(json.RawMessage(`{"type":"artifact","id":"pg_art_1"}`))
			call.EmitPart(json.RawMessage(`{"type":"result","id":"pg_res_2"}`))
			call.EmitPart(json.RawMessage(`{"type":"card","id":"pg_card_skip","result_id":"pg_res_3"}`))
			return json.RawMessage(`{"ok":true}`), nil
		},
	}}, nil
}

func TestPostgres_WaveFIntroReactionCoalescingModelOverrideAndResultIDs(t *testing.T) {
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
		seenTargets []nori.ModelTarget
		directRound int
	)
	model := &pgWaveDModel{
		handler: func(target nori.ModelTarget, req nori.ModelRequest, onDelta func(nori.ModelStreamDelta)) (nori.ModelResponse, error) {
			mu.Lock()
			seenTargets = append(seenTargets, target)
			mu.Unlock()

			lastMsg := req.Messages[len(req.Messages)-1]
			last := lastMsg.Content
			switch {
			case lastMsg.Role == nori.RoleTool && lastMsg.Name == "pg_emit_artifact":
				return nori.ModelResponse{
					Text: "Dispatched and saved artifacts.",
					ToolCalls: []nori.ModelToolCall{{
						ID:        "pg_tc_disp",
						Name:      "dispatch",
						Arguments: json.RawMessage(`{"title":"PG Research","request":"Gather public hours"}`),
					}},
					StopReason: "tool_calls",
				}, nil
			case strings.Contains(last, "first-visit introduction"):
				reply := "Hi Alice, I'm Nori."
				if onDelta != nil {
					onDelta(nori.ModelStreamDelta{TextDelta: reply, Done: true})
				}
				return nori.ModelResponse{Text: reply, StopReason: "stop"}, nil
			case strings.Contains(last, "🔥"):
				return nori.ModelResponse{Text: "", StopReason: "stop"}, nil
			case strings.Contains(last, "😕"):
				reply := "Let me tighten that up."
				if onDelta != nil {
					onDelta(nori.ModelStreamDelta{TextDelta: reply, Done: true})
				}
				return nori.ModelResponse{Text: reply, StopReason: "stop"}, nil
			case strings.Contains(last, "pg_dispatch_and_parts"):
				mu.Lock()
				directRound++
				mu.Unlock()
				return nori.ModelResponse{
					ToolCalls: []nori.ModelToolCall{{
						ID:        "pg_tc_art",
						Name:      "pg_emit_artifact",
						Arguments: json.RawMessage(`{}`),
					}},
					StopReason: "tool_calls",
				}, nil
			default:
				reply := "Ack " + target.ModelOverride
				if onDelta != nil {
					onDelta(nori.ModelStreamDelta{TextDelta: reply, Done: true})
				}
				return nori.ModelResponse{Text: reply, StopReason: "stop"}, nil
			}
		},
	}

	rt, err := runtime.New(stHandle, nori.Surface{
		Identity:      "Neutral assistant.",
		ModelResolver: model,
		Extensions:    []nori.Extension{pgWaveFExt{}},
	}, runtime.Options{WorkerID: "pg_wave_f_worker"})
	if err != nil {
		t.Fatalf("runtime.New: %v", err)
	}
	defer func() { _ = rt.Close() }()

	aliceScope := nori.Scope{
		NamespaceID:    "ns_pg_wave_f",
		AgentID:        "nori",
		ConversationID: "conv_pg_intro",
		ActorID:        "alice",
		ActorName:      "Alice",
		Audience:       nori.AudiencePrivate,
	}
	bobScope := nori.Scope{
		NamespaceID:    "ns_pg_wave_f",
		AgentID:        "nori",
		ConversationID: "conv_pg_intro",
		ActorID:        "bob",
		ActorName:      "Bob",
		Audience:       nori.AudiencePrivate,
	}

	// 1. Concurrent EnsureIntroduction race on a brand-new conversation under Postgres FORCE RLS:
	// exactly ONE caller must create the intro and the rest must return (false, nil).
	const racers = 5
	var (
		wg           sync.WaitGroup
		createdCount atomic.Int32
		errCh        = make(chan error, racers)
	)
	for i := 0; i < racers; i++ {
		wg.Add(1)
		go func() {
			defer wg.Done()
			ok, err := rt.EnsureIntroduction(ctx, aliceScope, nori.AudiencePrivate, "Welcome Alice on Postgres.")
			if err != nil {
				errCh <- err
				return
			}
			if ok {
				createdCount.Add(1)
			}
		}()
	}
	wg.Wait()
	close(errCh)
	for err := range errCh {
		t.Fatalf("concurrent EnsureIntroduction error: %v", err)
	}
	if got := createdCount.Load(); got != 1 {
		t.Fatalf("concurrent EnsureIntroduction created count = %d, want exactly 1", got)
	}

	// Private ownership enforcement under Postgres RLS.
	if _, err := rt.EnsureIntroduction(ctx, bobScope, nori.AudiencePrivate, "Bob hijack"); !errors.Is(err, nori.ErrUnauthorized) {
		t.Fatalf("Bob EnsureIntroduction: want ErrUnauthorized, got %v", err)
	}
	if _, err := rt.EnqueueReactionWake(ctx, bobScope, nori.AudiencePrivate, "msg_1", "👍", "hi"); !errors.Is(err, nori.ErrUnauthorized) {
		t.Fatalf("Bob EnqueueReactionWake: want ErrUnauthorized, got %v", err)
	}

	// Execute intro turn and confirm only the assistant message exists.
	didWork, err := rt.StepWorkerOnce(ctx)
	if err != nil || !didWork {
		t.Fatalf("StepWorkerOnce intro: didWork=%v err=%v", didWork, err)
	}
	msgs, err := rt.ListMessages(ctx, aliceScope, aliceScope.ConversationID, 0)
	if err != nil || len(msgs) != 1 || msgs[0].Role != nori.RoleAssistant {
		t.Fatalf("expected 1 assistant intro message in Postgres, got err=%v msgs=%+v", err, msgs)
	}
	introMsg := msgs[0]

	// 2. Reaction wake coalescing + quiet settlement + visible reply in Postgres.
	rt1, err := rt.EnqueueReactionWake(ctx, aliceScope, nori.AudiencePrivate, introMsg.ID, "👍", introMsg.Text)
	if err != nil {
		t.Fatalf("EnqueueReactionWake #1: %v", err)
	}
	rt2, err := rt.EnqueueReactionWake(ctx, aliceScope, nori.AudiencePrivate, introMsg.ID, "🔥", introMsg.Text)
	if err != nil {
		t.Fatalf("EnqueueReactionWake #2: %v", err)
	}
	if rt2.ID != rt1.ID || rt2.InputID != rt1.InputID {
		t.Fatalf("Postgres reaction wake did not coalesce: rt1=%+v rt2=%+v", rt1, rt2)
	}
	didWork, err = rt.StepWorkerOnce(ctx)
	if err != nil || !didWork {
		t.Fatalf("StepWorkerOnce quiet reaction: didWork=%v err=%v", didWork, err)
	}
	msgs, err = rt.ListMessages(ctx, aliceScope, aliceScope.ConversationID, 0)
	if err != nil || len(msgs) != 1 {
		t.Fatalf("quiet reaction in Postgres must not write an assistant message: err=%v msgs=%+v", err, msgs)
	}

	rt3, err := rt.EnqueueReactionWake(ctx, aliceScope, nori.AudiencePrivate, introMsg.ID, "😕", introMsg.Text)
	if err != nil {
		t.Fatalf("EnqueueReactionWake #3: %v", err)
	}
	if rt3.ID == rt1.ID {
		t.Fatalf("expected fresh turn after quiet reaction settlement")
	}
	didWork, err = rt.StepWorkerOnce(ctx)
	if err != nil || !didWork {
		t.Fatalf("StepWorkerOnce visible reaction: didWork=%v err=%v", didWork, err)
	}
	msgs, err = rt.ListMessages(ctx, aliceScope, aliceScope.ConversationID, 0)
	if err != nil || len(msgs) != 2 || msgs[1].Text != "Let me tighten that up." {
		t.Fatalf("expected visible reaction reply in Postgres: err=%v msgs=%+v", err, msgs)
	}

	// Verify quiet turn.completed event in Postgres has empty assistant_message_id.
	quietReplayCtx, cancelQuiet := context.WithTimeout(ctx, 5*time.Second)
	defer cancelQuiet()
	sawQuietCompleted := false
	_ = rt.ReplayAndStreamEvents(quietReplayCtx, aliceScope, aliceScope.ConversationID, 0, func(ev nori.Event) error {
		if ev.Kind == "turn.completed" && ev.TurnID == rt1.ID {
			var p map[string]any
			if json.Unmarshal(ev.Payload, &p) == nil {
				if id, ok := p["assistant_message_id"].(string); ok && id == "" {
					sawQuietCompleted = true
				}
			}
		}
		if ev.Kind == "turn.completed" && ev.TurnID == rt3.ID {
			cancelQuiet()
		}
		return nil
	})
	if !sawQuietCompleted {
		t.Fatalf("Postgres nori_events missing quiet turn.completed with empty assistant_message_id")
	}

	// 3. ModelOverride, Attachments/Parts/Metadata on userMsg, UserMessageID, and assistant RunID/ResultIDs.
	workScope := aliceScope
	workScope.ConversationID = "conv_pg_fields"
	turn1, err := rt.ExecuteTurnSync(ctx, workScope, nori.AudiencePrivate, nori.Input{
		ID:            "in_pg_override",
		Text:          "pg_dispatch_and_parts",
		ModelOverride: "pg-custom-model",
		Attachments: []nori.AttachmentMeta{{
			ID:          "pg_att_1",
			Name:        "notes.txt",
			ContentType: "text/plain",
			SizeBytes:   256,
		}},
		Parts:    []json.RawMessage{json.RawMessage(`{"type":"context","ref":"pg_ctx"}`)},
		Metadata: json.RawMessage(`{"topic_slug":"ops","result_ids":["pg_res_4"]}`),
	})
	if err != nil {
		t.Fatalf("ExecuteTurnSync pg_dispatch_and_parts: %v", err)
	}
	if turn1.UserMessageID == "" || turn1.ModelOverride != "pg-custom-model" {
		t.Fatalf("turn1 mismatch: %+v", turn1)
	}
	if len(turn1.Commands) != 1 || turn1.Commands[0].Kind != nori.CmdDispatch {
		t.Fatalf("expected 1 dispatch command, got %+v", turn1.Commands)
	}
	dispatchedTaskID := turn1.Commands[0].TaskID

	workMsgs, err := rt.ListMessages(ctx, workScope, workScope.ConversationID, 0)
	if err != nil || len(workMsgs) != 2 {
		t.Fatalf("expected 2 messages in conv_pg_fields, got err=%v msgs=%+v", err, workMsgs)
	}
	uMsg, aMsg := workMsgs[0], workMsgs[1]
	if uMsg.ID != turn1.UserMessageID || len(uMsg.Attachments) != 1 || uMsg.Attachments[0].ID != "pg_att_1" {
		t.Fatalf("Postgres userMsg mismatch: %+v", uMsg)
	}
	if len(uMsg.Parts) != 1 {
		t.Fatalf("Postgres userMsg parts count mismatch: %q", uMsg.Parts)
	}
	var pgPartObj map[string]string
	if err := json.Unmarshal(uMsg.Parts[0], &pgPartObj); err != nil || pgPartObj["type"] != "context" || pgPartObj["ref"] != "pg_ctx" {
		t.Fatalf("Postgres userMsg parts mismatch: %q", uMsg.Parts)
	}
	var pgMetaObj struct {
		TopicSlug string   `json:"topic_slug"`
		ResultIDs []string `json:"result_ids"`
	}
	if err := json.Unmarshal(uMsg.Metadata, &pgMetaObj); err != nil || pgMetaObj.TopicSlug != "ops" || !slices.Equal(pgMetaObj.ResultIDs, []string{"pg_res_4"}) {
		t.Fatalf("Postgres userMsg metadata mismatch: %s", string(uMsg.Metadata))
	}
	wantResultIDs := []string{"pg_art_1", "pg_res_2", "pg_res_3", "pg_res_4"}
	if aMsg.RunID != dispatchedTaskID || !slices.Equal(aMsg.ResultIDs, wantResultIDs) {
		t.Fatalf("Postgres assistantMsg RunID/ResultIDs mismatch: run=%q results=%v", aMsg.RunID, aMsg.ResultIDs)
	}

	mu.Lock()
	sawOverride := false
	for _, tgt := range seenTargets {
		if tgt.ModelOverride == "pg-custom-model" {
			sawOverride = true
			break
		}
	}
	mu.Unlock()
	if !sawOverride {
		t.Fatalf("Postgres ModelResolver never received ModelTarget.ModelOverride=%q", "pg-custom-model")
	}

	// Verify Postgres turn.queued and turn.completed event payloads via ReplayAndStreamEvents.
	evCtx, cancelEv := context.WithTimeout(ctx, 5*time.Second)
	defer cancelEv()
	var sawQueued, sawCompleted bool
	_ = rt.ReplayAndStreamEvents(evCtx, workScope, workScope.ConversationID, 0, func(ev nori.Event) error {
		if ev.Kind == "turn.queued" && ev.TurnID == turn1.ID {
			var p struct {
				UserMessageID string                `json:"user_message_id"`
				Attachments   []nori.AttachmentMeta `json:"attachments"`
				Metadata      json.RawMessage       `json:"metadata"`
			}
			if json.Unmarshal(ev.Payload, &p) == nil && p.UserMessageID == uMsg.ID && len(p.Attachments) == 1 && len(p.Metadata) > 0 {
				sawQueued = true
			}
		}
		if ev.Kind == "turn.completed" && ev.TurnID == turn1.ID {
			var p struct {
				RunID     string   `json:"run_id"`
				ResultIDs []string `json:"result_ids"`
			}
			if json.Unmarshal(ev.Payload, &p) == nil && p.RunID == dispatchedTaskID && slices.Equal(p.ResultIDs, wantResultIDs) {
				sawCompleted = true
				cancelEv()
			}
		}
		return nil
	})
	if !sawQueued || !sawCompleted {
		t.Fatalf("Postgres SSE replay missing expected payloads: sawQueued=%v sawCompleted=%v", sawQueued, sawCompleted)
	}

	// Cross-namespace RLS check: a different namespace must see zero messages.
	otherNs := workScope
	otherNs.NamespaceID = "ns_pg_wave_f_other"
	otherMsgs, err := rt.ListMessages(ctx, otherNs, workScope.ConversationID, 0)
	if err != nil || len(otherMsgs) != 0 {
		t.Fatalf("cross-namespace ListMessages must return 0, got err=%v msgs=%+v", err, otherMsgs)
	}
}
