package conformance_test

import (
	"context"
	"encoding/json"
	"errors"
	"slices"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/a-barwick/nori/pkg/nori"
	"github.com/a-barwick/nori/pkg/runtime"
)

type confWaveFExt struct{}

func (confWaveFExt) Name() string { return "conf_wave_f_ext" }

func (confWaveFExt) Tools(_ context.Context, _ nori.Scope) ([]nori.ExtensionTool, error) {
	return []nori.ExtensionTool{{
		Spec: nori.ToolSpec{
			Name:        "attach_result",
			Description: "Emits opaque artifact/image/result parts.",
			Parameters:  json.RawMessage(`{"type":"object","properties":{}}`),
		},
		EffectClass: nori.EffectIdempotentWrite,
		DirectTurn:  true,
		Handler: func(_ context.Context, call nori.ToolCallContext, _ json.RawMessage) (json.RawMessage, error) {
			call.EmitPart(json.RawMessage(`{"type":"artifact","id":"art_conf_1"}`))
			call.EmitPart(json.RawMessage(`{"type":"image","id":"img_conf_2"}`))
			call.EmitPart(json.RawMessage(`{"type":"card","id":"card_skip","result_id":"res_conf_3"}`))
			return json.RawMessage(`{"ok":true}`), nil
		},
	}}, nil
}

func runWaveFConformance(t *testing.T, newStore func(t *testing.T) *runtime.StoreHandle) {
	ctx := context.Background()

	t.Run("ModelOverrideUserMessageFieldsIntroReactionRunAndResultIDs", func(t *testing.T) {
		st := newStore(t)

		var (
			mu          sync.Mutex
			seenTargets []nori.ModelTarget
			seenReqs    []nori.ModelRequest
			directRound int
		)
		resolver := &confStubResolver{
			handler: func(target nori.ModelTarget, req nori.ModelRequest) (nori.ModelResponse, error) {
				mu.Lock()
				seenTargets = append(seenTargets, target)
				seenReqs = append(seenReqs, req)
				mu.Unlock()

				lastMsg := req.Messages[len(req.Messages)-1]
				last := lastMsg.Content
				switch {
				case lastMsg.Role == nori.RoleTool && lastMsg.Name == "attach_result":
					return nori.ModelResponse{
						Text: "Started the run and attached results.",
						ToolCalls: []nori.ModelToolCall{{
							ID:        "tc_conf_disp",
							Name:      "dispatch",
							Arguments: json.RawMessage(`{"title":"Check status","request":"Run conformance check"}`),
						}},
					}, nil
				case strings.Contains(last, "first-visit introduction"):
					return nori.ModelResponse{Text: "Hello Alice, welcome aboard."}, nil
				case strings.Contains(last, "🔥"):
					return nori.ModelResponse{Text: "   "}, nil
				case strings.Contains(last, "😕"):
					return nori.ModelResponse{Text: "Happy to refine that for you."}, nil
				case strings.Contains(last, "run_and_parts"):
					mu.Lock()
					directRound++
					mu.Unlock()
					return nori.ModelResponse{
						ToolCalls: []nori.ModelToolCall{{
							ID:        "tc_conf_part",
							Name:      "attach_result",
							Arguments: json.RawMessage(`{}`),
						}},
					}, nil
				default:
					return nori.ModelResponse{Text: "Reply via " + target.ModelOverride}, nil
				}
			},
		}

		rt, err := runtime.New(st, nori.Surface{
			Identity:      "Neutral assistant.",
			ModelResolver: resolver,
			Extensions:    []nori.Extension{confWaveFExt{}},
		}, runtime.Options{WorkerID: "conf_wave_f_worker"})
		if err != nil {
			t.Fatalf("runtime.New: %v", err)
		}
		defer func() { _ = rt.Close() }()

		aliceScope := nori.Scope{
			NamespaceID:    "ns_conf_wave_f",
			AgentID:        "nori",
			ConversationID: "conv_intro_react",
			ActorID:        "alice",
			ActorName:      "Alice",
			Audience:       nori.AudiencePrivate,
		}
		bobScope := nori.Scope{
			NamespaceID:    "ns_conf_wave_f",
			AgentID:        "nori",
			ConversationID: "conv_intro_react",
			ActorID:        "bob",
			ActorName:      "Bob",
			Audience:       nori.AudiencePrivate,
		}

		// 1. EnsureIntroduction on empty conversation: idempotent, no visible user msg, produces assistant intro.
		created, err := rt.EnsureIntroduction(ctx, aliceScope, nori.AudiencePrivate, "Introduce yourself briefly.")
		if err != nil || !created {
			t.Fatalf("EnsureIntroduction #1 = (%v, %v), want (true, nil)", created, err)
		}
		created, err = rt.EnsureIntroduction(ctx, aliceScope, nori.AudiencePrivate, "Duplicate intro.")
		if err != nil || created {
			t.Fatalf("EnsureIntroduction #2 (pending) = (%v, %v), want (false, nil)", created, err)
		}
		if _, err := rt.EnsureIntroduction(ctx, bobScope, nori.AudiencePrivate, "Unauthorized."); !errors.Is(err, nori.ErrUnauthorized) {
			t.Fatalf("Bob EnsureIntroduction: want ErrUnauthorized, got %v", err)
		}

		msgs, err := rt.ListMessages(ctx, aliceScope, aliceScope.ConversationID, 0)
		if err != nil || len(msgs) != 0 {
			t.Fatalf("expected 0 messages before intro executes, got err=%v msgs=%+v", err, msgs)
		}
		didWork, err := rt.StepWorkerOnce(ctx)
		if err != nil || !didWork {
			t.Fatalf("StepWorkerOnce intro: didWork=%v err=%v", didWork, err)
		}
		msgs, err = rt.ListMessages(ctx, aliceScope, aliceScope.ConversationID, 0)
		if err != nil || len(msgs) != 1 || msgs[0].Role != nori.RoleAssistant {
			t.Fatalf("expected 1 assistant intro message, got err=%v msgs=%+v", err, msgs)
		}
		introMsg := msgs[0]
		created, err = rt.EnsureIntroduction(ctx, aliceScope, nori.AudiencePrivate, "After intro.")
		if err != nil || created {
			t.Fatalf("EnsureIntroduction #3 (non-empty) = (%v, %v), want (false, nil)", created, err)
		}

		// 2. EnqueueReactionWake coalescing + quiet settlement + visible reply.
		rt1, err := rt.EnqueueReactionWake(ctx, aliceScope, nori.AudiencePrivate, introMsg.ID, "👍", introMsg.Text)
		if err != nil {
			t.Fatalf("EnqueueReactionWake #1: %v", err)
		}
		rt2, err := rt.EnqueueReactionWake(ctx, aliceScope, nori.AudiencePrivate, introMsg.ID, "🔥", introMsg.Text)
		if err != nil {
			t.Fatalf("EnqueueReactionWake #2: %v", err)
		}
		if rt2.ID != rt1.ID || rt2.InputID != rt1.InputID {
			t.Fatalf("reaction wake did not coalesce: rt1=%+v rt2=%+v", rt1, rt2)
		}
		didWork, err = rt.StepWorkerOnce(ctx)
		if err != nil || !didWork {
			t.Fatalf("StepWorkerOnce quiet reaction: didWork=%v err=%v", didWork, err)
		}
		msgs, err = rt.ListMessages(ctx, aliceScope, aliceScope.ConversationID, 0)
		if err != nil || len(msgs) != 1 {
			t.Fatalf("quiet reaction must not write an assistant message, got err=%v msgs=%+v", err, msgs)
		}

		rt3, err := rt.EnqueueReactionWake(ctx, aliceScope, nori.AudiencePrivate, introMsg.ID, "😕", introMsg.Text)
		if err != nil {
			t.Fatalf("EnqueueReactionWake #3: %v", err)
		}
		if rt3.ID == rt1.ID {
			t.Fatalf("post-settlement reaction must create a new turn")
		}
		didWork, err = rt.StepWorkerOnce(ctx)
		if err != nil || !didWork {
			t.Fatalf("StepWorkerOnce visible reaction: didWork=%v err=%v", didWork, err)
		}
		msgs, err = rt.ListMessages(ctx, aliceScope, aliceScope.ConversationID, 0)
		if err != nil || len(msgs) != 2 || msgs[1].Text != "Happy to refine that for you." {
			t.Fatalf("visible reaction reply mismatch: err=%v msgs=%+v", err, msgs)
		}

		// 3. Input.ModelOverride, Attachments, Parts, Metadata, Turn.UserMessageID.
		overrideScope := aliceScope
		overrideScope.ConversationID = "conv_fields"
		turnOverride, err := rt.ExecuteTurnSync(ctx, overrideScope, nori.AudiencePrivate, nori.Input{
			ID:            "in_conf_override",
			Text:          "Check my doc.",
			ModelOverride: "custom-pro-model",
			Attachments: []nori.AttachmentMeta{{
				ID:          "att_conf_1",
				Name:        "plan.md",
				ContentType: "text/markdown",
				SizeBytes:   512,
			}},
			Parts:    []json.RawMessage{json.RawMessage(`{"type":"ref","id":"r1"}`)},
			Metadata: json.RawMessage(`{"run_id":"meta_run_1","result_ids":["res_meta_a"]}`),
		})
		if err != nil {
			t.Fatalf("ExecuteTurnSync override: %v", err)
		}
		if turnOverride.UserMessageID == "" || turnOverride.ModelOverride != "custom-pro-model" {
			t.Fatalf("turnOverride fields mismatch: %+v", turnOverride)
		}
		fieldMsgs, err := rt.ListMessages(ctx, overrideScope, overrideScope.ConversationID, 0)
		if err != nil || len(fieldMsgs) != 2 {
			t.Fatalf("expected 2 messages in conv_fields, got err=%v msgs=%+v", err, fieldMsgs)
		}
		uMsg, aMsg := fieldMsgs[0], fieldMsgs[1]
		if uMsg.ID != turnOverride.UserMessageID || len(uMsg.Attachments) != 1 || uMsg.Attachments[0].ID != "att_conf_1" {
			t.Fatalf("userMsg attachments/id mismatch: %+v", uMsg)
		}
		if len(uMsg.Parts) != 1 {
			t.Fatalf("userMsg parts count mismatch: %q", uMsg.Parts)
		}
		var partObj map[string]string
		if err := json.Unmarshal(uMsg.Parts[0], &partObj); err != nil || partObj["type"] != "ref" || partObj["id"] != "r1" {
			t.Fatalf("userMsg parts mismatch: %q", uMsg.Parts)
		}
		var metaObj struct {
			RunID     string   `json:"run_id"`
			ResultIDs []string `json:"result_ids"`
		}
		if err := json.Unmarshal(uMsg.Metadata, &metaObj); err != nil || metaObj.RunID != "meta_run_1" || !slices.Equal(metaObj.ResultIDs, []string{"res_meta_a"}) {
			t.Fatalf("userMsg metadata mismatch: %s", string(uMsg.Metadata))
		}
		if aMsg.RunID != "meta_run_1" || !slices.Equal(aMsg.ResultIDs, []string{"res_meta_a"}) {
			t.Fatalf("assistant metadata run_id/result_ids mismatch: %+v", aMsg)
		}

		mu.Lock()
		sawOverride := false
		for _, tgt := range seenTargets {
			if tgt.ModelOverride == "custom-pro-model" {
				sawOverride = true
				break
			}
		}
		mu.Unlock()
		if !sawOverride {
			t.Fatalf("ModelResolver never observed ModelTarget.ModelOverride=%q", "custom-pro-model")
		}

		// 4. Dispatched task RunID + DirectTurn extracted ResultIDs + turn.completed SSE event.
		turnParts, err := rt.ExecuteTurnSync(ctx, overrideScope, nori.AudiencePrivate, nori.Input{
			ID:       "in_conf_parts",
			Text:     "run_and_parts",
			Metadata: json.RawMessage(`{"result_ids":["res_conf_4"]}`),
		})
		if err != nil {
			t.Fatalf("ExecuteTurnSync run_and_parts: %v", err)
		}
		if len(turnParts.Commands) != 1 || turnParts.Commands[0].Kind != nori.CmdDispatch {
			t.Fatalf("expected 1 dispatch command, got %+v", turnParts.Commands)
		}
		dispatchedTaskID := turnParts.Commands[0].TaskID
		fieldMsgs, err = rt.ListMessages(ctx, overrideScope, overrideScope.ConversationID, 0)
		if err != nil {
			t.Fatalf("ListMessages after run_and_parts: %v", err)
		}
		lastAsst := fieldMsgs[len(fieldMsgs)-1]
		wantResultIDs := []string{"art_conf_1", "img_conf_2", "res_conf_3", "res_conf_4"}
		if lastAsst.RunID != dispatchedTaskID || !slices.Equal(lastAsst.ResultIDs, wantResultIDs) {
			t.Fatalf("lastAsst RunID/ResultIDs mismatch: run=%q (want %q) results=%v (want %v)", lastAsst.RunID, dispatchedTaskID, lastAsst.ResultIDs, wantResultIDs)
		}

		// Verify SSE replay emits turn.queued (with user_message_id/attachments/metadata) and turn.completed (with run_id/result_ids).
		replayCtx, cancel := context.WithCancel(ctx)
		defer cancel()
		var sawQueuedFields, sawCompletedFields bool
		_ = rt.ReplayAndStreamEvents(replayCtx, overrideScope, overrideScope.ConversationID, 0, func(ev nori.Event) error {
			if ev.Kind == "turn.queued" && ev.TurnID == turnOverride.ID {
				var p struct {
					UserMessageID string                `json:"user_message_id"`
					Attachments   []nori.AttachmentMeta `json:"attachments"`
					Metadata      json.RawMessage       `json:"metadata"`
				}
				if json.Unmarshal(ev.Payload, &p) == nil && p.UserMessageID == uMsg.ID && len(p.Attachments) == 1 && len(p.Metadata) > 0 {
					sawQueuedFields = true
				}
			}
			if ev.Kind == "turn.completed" && ev.TurnID == turnParts.ID {
				var p struct {
					RunID     string   `json:"run_id"`
					ResultIDs []string `json:"result_ids"`
				}
				if json.Unmarshal(ev.Payload, &p) == nil && p.RunID == dispatchedTaskID && slices.Equal(p.ResultIDs, wantResultIDs) {
					sawCompletedFields = true
					cancel()
				}
			}
			return nil
		})
		if !sawQueuedFields {
			t.Fatalf("ReplayAndStreamEvents missing turn.queued user_message_id/attachments/metadata")
		}
		if !sawCompletedFields {
			t.Fatalf("ReplayAndStreamEvents missing turn.completed run_id/result_ids")
		}

		// 5. Public BuildConversationPrompt includes untimed capture routing.
		built := runtime.BuildConversationPrompt(
			nori.Surface{Identity: "Neutral assistant."},
			aliceScope,
			nori.AudiencePrivate,
			time.Date(2026, 12, 2, 18, 0, 0, 0, time.UTC),
			"test-model",
			nil,
			nil,
			nil,
			nil,
			nori.Input{ID: "in_prompt", Kind: "user", Text: "Don't let me forget to buy milk."},
		)
		if len(built) < 2 || !strings.Contains(built[0].Content, "For untimed items to do, buy, or remember") {
			t.Fatalf("BuildConversationPrompt missing untimed capture routing guidance")
		}
	})
}

func TestWaveFConformance_Memstore(t *testing.T) {
	runWaveFConformance(t, func(t *testing.T) *runtime.StoreHandle {
		t.Helper()
		st := runtime.NewMemStore()
		t.Cleanup(func() { _ = st.Close() })
		return st
	})
}

func TestWaveFConformance_Postgres(t *testing.T) {
	runWaveFConformance(t, func(t *testing.T) *runtime.StoreHandle {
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
