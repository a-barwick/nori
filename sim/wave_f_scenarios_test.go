package sim_test

import (
	"context"
	"encoding/json"
	"errors"
	"slices"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/a-barwick/nori/internal/prompts"
	"github.com/a-barwick/nori/internal/simhooks"
	"github.com/a-barwick/nori/internal/store"
	"github.com/a-barwick/nori/pkg/nori"
)

type waveFModel struct {
	mu      sync.Mutex
	targets []nori.ModelTarget
	reqs    []nori.ModelRequest
	handler func(target nori.ModelTarget, req nori.ModelRequest) (nori.ModelResponse, error)
}

func (m *waveFModel) ResolveModel(_ context.Context, target nori.ModelTarget) (nori.ResolvedModel, error) {
	m.mu.Lock()
	m.targets = append(m.targets, target)
	m.mu.Unlock()
	modelName := "sim-wave-f"
	if target.ModelOverride != "" {
		modelName = target.ModelOverride
	}
	return nori.ResolvedModel{
		Client:        &waveFClient{target: target, parent: m},
		Provider:      "local",
		Model:         modelName,
		BillingSource: nori.BillingLocal,
		EndpointURL:   "http://127.0.0.1:11434/v1",
	}, nil
}

func (m *waveFModel) Targets() []nori.ModelTarget {
	m.mu.Lock()
	defer m.mu.Unlock()
	out := make([]nori.ModelTarget, len(m.targets))
	copy(out, m.targets)
	return out
}

func (m *waveFModel) Requests() []nori.ModelRequest {
	m.mu.Lock()
	defer m.mu.Unlock()
	out := make([]nori.ModelRequest, len(m.reqs))
	copy(out, m.reqs)
	return out
}

type waveFClient struct {
	target nori.ModelTarget
	parent *waveFModel
}

func (c *waveFClient) Complete(_ context.Context, req nori.ModelRequest, onDelta func(nori.ModelStreamDelta)) (nori.ModelResponse, error) {
	c.parent.mu.Lock()
	c.parent.reqs = append(c.parent.reqs, req)
	fn := c.parent.handler
	c.parent.mu.Unlock()

	resp, err := fn(c.target, req)
	if err == nil && onDelta != nil && resp.Text != "" && len(resp.ToolCalls) == 0 {
		onDelta(nori.ModelStreamDelta{TextDelta: resp.Text, Done: true})
	}
	if resp.Usage.InputTokens == 0 {
		resp.Usage = nori.ModelUsage{InputTokens: 24, OutputTokens: 12, CostKnown: true}
	}
	return resp, err
}

type waveFDirectExt struct{}

func (waveFDirectExt) Name() string { return "wave_f_direct" }

func (waveFDirectExt) Tools(_ context.Context, _ nori.Scope) ([]nori.ExtensionTool, error) {
	return []nori.ExtensionTool{{
		Spec: nori.ToolSpec{
			Name:        "emit_parts",
			Description: "Emits opaque result parts for testing.",
			Parameters:  json.RawMessage(`{"type":"object","properties":{}}`),
		},
		EffectClass: nori.EffectIdempotentWrite,
		DirectTurn:  true,
		Handler: func(_ context.Context, call nori.ToolCallContext, _ json.RawMessage) (json.RawMessage, error) {
			call.EmitPart(json.RawMessage(`{"type":"artifact","id":"art_1"}`))
			call.EmitPart(json.RawMessage(`{"type":"image","id":"img_2"}`))
			call.EmitPart(json.RawMessage(`{"type":"result","id":"res_3"}`))
			call.EmitPart(json.RawMessage(`{"type":"card","id":"card_ignored","result_id":"res_4"}`))
			call.EmitPart(json.RawMessage(`{"type":"artifact","id":"art_1"}`))
			call.EmitPart(json.RawMessage(`{"type":"text","id":"text_ignored"}`))
			return json.RawMessage(`{"ok":true}`), nil
		},
	}}, nil
}

func TestSim_WaveF_ModelOverrideAndUserMessageFields(t *testing.T) {
	ctx := context.Background()
	model := &waveFModel{
		handler: func(target nori.ModelTarget, _ nori.ModelRequest) (nori.ModelResponse, error) {
			return nori.ModelResponse{Text: "Handled with " + target.ModelOverride}, nil
		},
	}
	exec := simhooks.NewDeterministicExecutor(simhooks.ExecutorConfig{
		Seed: 9601,
		Surface: nori.Surface{
			Identity:      "Neutral assistant.",
			ModelResolver: model,
		},
	})
	defer func() { _ = exec.Close() }()

	sc := nori.Scope{
		NamespaceID:    "ns_wavef_override",
		AgentID:        "nori",
		ConversationID: "conv_override",
		ActorID:        "alice",
		ActorName:      "Alice",
		Audience:       nori.AudiencePrivate,
	}

	atts := []nori.AttachmentMeta{{
		ID:          "att_1",
		Name:        "receipt.pdf",
		ContentType: "application/pdf",
		SizeBytes:   4096,
	}}
	parts := []json.RawMessage{json.RawMessage(`{"type":"context","ref":"doc_7"}`)}
	meta := json.RawMessage(`{"topic_slug":"home-finance","context_refs":["doc_7"]}`)

	turn, err := exec.Conversations.EnqueueInput(ctx, sc, nori.AudiencePrivate, nori.Input{
		ID:            "in_override_1",
		Text:          "Check this receipt.",
		Attachments:   atts,
		Parts:         parts,
		Metadata:      meta,
		ModelOverride: "fast-preview-v2",
		CreatedAt:     exec.Clock.Now(),
	})
	if err != nil {
		t.Fatalf("EnqueueInput: %v", err)
	}
	// Mutate caller slices after enqueue to verify deep cloning.
	atts[0].Name = "mutated.pdf"
	parts[0][0] = 'X'
	meta[0] = 'X'

	if turn.ModelOverride != "fast-preview-v2" {
		t.Fatalf("turn.ModelOverride = %q, want %q", turn.ModelOverride, "fast-preview-v2")
	}
	if turn.UserMessageID == "" {
		t.Fatalf("expected non-empty turn.UserMessageID")
	}

	msgs, err := exec.Conversations.ListMessages(ctx, sc, sc.ConversationID, 0)
	if err != nil {
		t.Fatalf("ListMessages: %v", err)
	}
	if len(msgs) != 1 {
		t.Fatalf("expected 1 user message, got %d: %+v", len(msgs), msgs)
	}
	userMsg := msgs[0]
	if userMsg.ID != turn.UserMessageID || userMsg.Role != nori.RoleUser {
		t.Fatalf("userMsg mismatch: %+v vs turn.UserMessageID=%q", userMsg, turn.UserMessageID)
	}
	if len(userMsg.Attachments) != 1 || userMsg.Attachments[0].Name != "receipt.pdf" || userMsg.Attachments[0].SizeBytes != 4096 {
		t.Fatalf("userMsg.Attachments mismatch: %+v", userMsg.Attachments)
	}
	if len(userMsg.Parts) != 1 || string(userMsg.Parts[0]) != `{"type":"context","ref":"doc_7"}` {
		t.Fatalf("userMsg.Parts mismatch: %q", userMsg.Parts)
	}
	if string(userMsg.Metadata) != `{"topic_slug":"home-finance","context_refs":["doc_7"]}` {
		t.Fatalf("userMsg.Metadata mismatch: %s", string(userMsg.Metadata))
	}

	// Verify turn.queued event carries user_message_id, attachments, and metadata.
	var queuedEv *nori.Event
	if err := exec.MemStore.WithTx(ctx, sc, func(tx store.Tx) error {
		evs, err := tx.ListEventsSince(ctx, sc.ConversationID, 0, 50)
		if err != nil {
			return err
		}
		for i := range evs {
			if evs[i].Kind == "turn.queued" && evs[i].TurnID == turn.ID {
				ev := evs[i]
				queuedEv = &ev
				break
			}
		}
		return nil
	}); err != nil {
		t.Fatalf("ListEvents: %v", err)
	}
	if queuedEv == nil {
		t.Fatalf("missing turn.queued event")
	}
	var queuedPayload struct {
		UserMessageID string                `json:"user_message_id"`
		Attachments   []nori.AttachmentMeta `json:"attachments"`
		Metadata      json.RawMessage       `json:"metadata"`
	}
	if err := json.Unmarshal(queuedEv.Payload, &queuedPayload); err != nil {
		t.Fatalf("unmarshal turn.queued payload: %v", err)
	}
	if queuedPayload.UserMessageID != userMsg.ID {
		t.Fatalf("turn.queued user_message_id = %q, want %q", queuedPayload.UserMessageID, userMsg.ID)
	}
	if len(queuedPayload.Attachments) != 1 || queuedPayload.Attachments[0].ID != "att_1" {
		t.Fatalf("turn.queued attachments mismatch: %+v", queuedPayload.Attachments)
	}
	if string(queuedPayload.Metadata) != `{"topic_slug":"home-finance","context_refs":["doc_7"]}` {
		t.Fatalf("turn.queued metadata mismatch: %s", string(queuedPayload.Metadata))
	}

	// Step worker and verify ModelTarget.ModelOverride reached ModelResolver.
	didWork, err := exec.StepOnce(ctx)
	if err != nil || !didWork {
		t.Fatalf("StepOnce: didWork=%v err=%v", didWork, err)
	}
	targets := model.Targets()
	if len(targets) != 1 || targets[0].ModelOverride != "fast-preview-v2" {
		t.Fatalf("expected ModelTarget.ModelOverride=%q, got %+v", "fast-preview-v2", targets)
	}

	// Verify invalid JSON metadata is dropped safely on normal enqueue.
	badMetaTurn, err := exec.Conversations.EnqueueInput(ctx, sc, nori.AudiencePrivate, nori.Input{
		ID:        "in_bad_meta",
		Text:      "Bad metadata should be ignored cleanly",
		Metadata:  json.RawMessage(`{not valid json`),
		CreatedAt: exec.Clock.Advance(time.Second),
	})
	if err != nil {
		t.Fatalf("EnqueueInput with invalid metadata: %v", err)
	}
	msgs, err = exec.Conversations.ListMessages(ctx, sc, sc.ConversationID, 0)
	if err != nil {
		t.Fatalf("ListMessages after bad metadata: %v", err)
	}
	foundBad := false
	for _, m := range msgs {
		if m.ID == badMetaTurn.UserMessageID {
			foundBad = true
			if len(m.Metadata) != 0 {
				t.Fatalf("expected invalid metadata dropped, got %s", string(m.Metadata))
			}
		}
	}
	if !foundBad {
		t.Fatalf("missing user message for badMetaTurn %s", badMetaTurn.ID)
	}

	// Direct EnqueueInput with non-user kinds ("intro", "reaction", "task_notification", "work_request")
	// must never persist visible RoleUser messages or set UserMessageID.
	beforeCount := len(msgs)
	silentIntro, err := exec.Conversations.EnqueueInput(ctx, sc, nori.AudiencePrivate, nori.Input{
		ID:        "in_direct_intro",
		Kind:      "intro",
		Text:      "Introduce yourself.",
		CreatedAt: exec.Clock.Advance(time.Second),
	})
	if err != nil {
		t.Fatalf("EnqueueInput intro: %v", err)
	}
	if silentIntro.UserMessageID != "" {
		t.Fatalf("intro turn must have empty UserMessageID, got %q", silentIntro.UserMessageID)
	}
	silentReact, err := exec.Conversations.EnqueueInput(ctx, sc, nori.AudiencePrivate, nori.Input{
		ID:        "in_direct_reaction",
		Kind:      "reaction",
		Text:      "Reacted 👍",
		CreatedAt: exec.Clock.Advance(time.Second),
	})
	if err != nil {
		t.Fatalf("EnqueueInput reaction: %v", err)
	}
	if silentReact.UserMessageID != "" {
		t.Fatalf("reaction turn must have empty UserMessageID, got %q", silentReact.UserMessageID)
	}
	silentNotif, err := exec.Conversations.EnqueueInput(ctx, sc, nori.AudiencePrivate, nori.Input{
		ID:        "in_direct_task_notif",
		Kind:      "task_notification",
		Text:      "Interaction int_abc resolved (approve)",
		CreatedAt: exec.Clock.Advance(time.Second),
	})
	if err != nil {
		t.Fatalf("EnqueueInput task_notification: %v", err)
	}
	if silentNotif.UserMessageID != "" {
		t.Fatalf("task_notification turn must have empty UserMessageID, got %q", silentNotif.UserMessageID)
	}
	silentWorkReq, err := exec.Conversations.EnqueueInput(ctx, sc, nori.AudiencePrivate, nori.Input{
		ID:        "in_direct_work_req",
		Kind:      "work_request",
		Text:      "[Automation: Morning Check] Summarize inbox",
		CreatedAt: exec.Clock.Advance(time.Second),
	})
	if err != nil {
		t.Fatalf("EnqueueInput work_request: %v", err)
	}
	if silentWorkReq.UserMessageID != "" {
		t.Fatalf("work_request turn must have empty UserMessageID, got %q", silentWorkReq.UserMessageID)
	}
	afterMsgs, err := exec.Conversations.ListMessages(ctx, sc, sc.ConversationID, 0)
	if err != nil {
		t.Fatalf("ListMessages after silent kinds: %v", err)
	}
	if len(afterMsgs) != beforeCount {
		t.Fatalf("non-user EnqueueInput must not persist RoleUser messages: before=%d after=%d", beforeCount, len(afterMsgs))
	}
}

func TestSim_WaveF_EnsureIntroductionIdempotentAndPromptFormat(t *testing.T) {
	ctx := context.Background()
	model := &waveFModel{
		handler: func(_ nori.ModelTarget, _ nori.ModelRequest) (nori.ModelResponse, error) {
			return nori.ModelResponse{Text: "Hi Alice — I'm Nori. What can I help with today?"}, nil
		},
	}
	exec := simhooks.NewDeterministicExecutor(simhooks.ExecutorConfig{
		Seed: 9602,
		Surface: nori.Surface{
			Identity:      "Neutral assistant.",
			ModelResolver: model,
		},
	})
	defer func() { _ = exec.Close() }()

	aliceScope := nori.Scope{
		NamespaceID:    "ns_wavef_intro",
		AgentID:        "nori",
		ConversationID: "conv_empty",
		ActorID:        "alice",
		ActorName:      "Alice",
		Audience:       nori.AudiencePrivate,
	}
	bobScope := nori.Scope{
		NamespaceID:    "ns_wavef_intro",
		AgentID:        "nori",
		ConversationID: "conv_empty",
		ActorID:        "bob",
		ActorName:      "Bob",
		Audience:       nori.AudiencePrivate,
	}

	// First call on empty conversation enqueues intro.
	created, err := exec.Conversations.EnsureIntroduction(ctx, aliceScope, nori.AudiencePrivate, "Greet Alice warmly on her first visit.")
	if err != nil || !created {
		t.Fatalf("EnsureIntroduction #1 = (%v, %v), want (true, nil)", created, err)
	}

	// Second call while intro turn is pending is an idempotent no-op.
	created, err = exec.Conversations.EnsureIntroduction(ctx, aliceScope, nori.AudiencePrivate, "Second prompt ignored.")
	if err != nil || created {
		t.Fatalf("EnsureIntroduction #2 (pending) = (%v, %v), want (false, nil)", created, err)
	}

	// Unauthorized private actor is rejected.
	if _, err := exec.Conversations.EnsureIntroduction(ctx, bobScope, nori.AudiencePrivate, "Unauthorized."); !errors.Is(err, nori.ErrUnauthorized) {
		t.Fatalf("Bob EnsureIntroduction on Alice private conv: want ErrUnauthorized, got %v", err)
	}

	// Zero visible RoleUser messages exist before worker executes.
	msgs, err := exec.Conversations.ListMessages(ctx, aliceScope, aliceScope.ConversationID, 0)
	if err != nil {
		t.Fatalf("ListMessages before step: %v", err)
	}
	if len(msgs) != 0 {
		t.Fatalf("expected 0 messages before intro executes, got %+v", msgs)
	}

	// Execute intro turn.
	didWork, err := exec.StepOnce(ctx)
	if err != nil || !didWork {
		t.Fatalf("StepOnce intro: didWork=%v err=%v", didWork, err)
	}

	reqs := model.Requests()
	if len(reqs) != 1 {
		t.Fatalf("expected 1 model request, got %d", len(reqs))
	}
	if len(reqs[0].Tools) != 0 {
		t.Fatalf("intro turn must disable all tools, got %d tools", len(reqs[0].Tools))
	}
	lastMsg := reqs[0].Messages[len(reqs[0].Messages)-1]
	if lastMsg.Role != nori.RoleUser {
		t.Fatalf("intro input must render with RoleUser (preventing system-role injection), got %q (%q)", lastMsg.Role, lastMsg.Content)
	}
	if !strings.Contains(lastMsg.Content, "first-visit introduction") || !strings.Contains(lastMsg.Content, "Greet Alice warmly on her first visit.") {
		t.Fatalf("intro prompt content mismatch: %q", lastMsg.Content)
	}
	if lastMsg.Name != "" {
		t.Fatalf("intro prompt must not carry user Name, got %q", lastMsg.Name)
	}

	// Only the assistant intro message should be persisted (zero RoleUser messages).
	msgs, err = exec.Conversations.ListMessages(ctx, aliceScope, aliceScope.ConversationID, 0)
	if err != nil {
		t.Fatalf("ListMessages after step: %v", err)
	}
	if len(msgs) != 1 || msgs[0].Role != nori.RoleAssistant || !strings.Contains(msgs[0].Text, "Hi Alice") {
		t.Fatalf("expected 1 assistant intro message, got %+v", msgs)
	}

	// Third call after completion is an idempotent no-op.
	created, err = exec.Conversations.EnsureIntroduction(ctx, aliceScope, nori.AudiencePrivate, "Third prompt.")
	if err != nil || created {
		t.Fatalf("EnsureIntroduction #3 (completed) = (%v, %v), want (false, nil)", created, err)
	}

	// Non-empty conversation (has only a posted assistant message, zero inputs/turns) is a no-op.
	nonEmptyScope := aliceScope
	nonEmptyScope.ConversationID = "conv_non_empty"
	if _, err := exec.Conversations.PostAssistantMessage(ctx, nonEmptyScope, nori.AudiencePrivate, "Existing note.", nil); err != nil {
		t.Fatalf("PostAssistantMessage: %v", err)
	}
	created, err = exec.Conversations.EnsureIntroduction(ctx, nonEmptyScope, nori.AudiencePrivate, "Should not fire.")
	if err != nil || created {
		t.Fatalf("EnsureIntroduction on non-empty conv = (%v, %v), want (false, nil)", created, err)
	}

	// Archived empty conversation is a no-op.
	archivedFrom := aliceScope
	archivedFrom.ConversationID = "conv_archived_empty"
	if _, err := exec.Conversations.EnsureConversation(ctx, archivedFrom, nori.AudiencePrivate); err != nil {
		t.Fatalf("EnsureConversation archivedFrom: %v", err)
	}
	if err := exec.Conversations.PromoteConversation(ctx, archivedFrom, "conv_archived_empty", "conv_promoted_dest", "sim_worker_1"); err != nil {
		t.Fatalf("PromoteConversation: %v", err)
	}
	created, err = exec.Conversations.EnsureIntroduction(ctx, archivedFrom, nori.AudiencePrivate, "Archived.")
	if err != nil || created {
		t.Fatalf("EnsureIntroduction on archived conv = (%v, %v), want (false, nil)", created, err)
	}
}

func TestSim_WaveF_ReactionWakeCoalescingQuietAndVisibleReply(t *testing.T) {
	ctx := context.Background()
	model := &waveFModel{
		handler: func(_ nori.ModelTarget, req nori.ModelRequest) (nori.ModelResponse, error) {
			last := req.Messages[len(req.Messages)-1].Content
			if strings.Contains(last, "🔥") {
				// Quiet settlement: empty whitespace reply, zero tool calls.
				return nori.ModelResponse{Text: "   \n  "}, nil
			}
			if strings.Contains(last, "😕") {
				return nori.ModelResponse{Text: "Want me to adjust the timing?"}, nil
			}
			return nori.ModelResponse{Text: "Unexpected reaction: " + last}, nil
		},
	}
	exec := simhooks.NewDeterministicExecutor(simhooks.ExecutorConfig{
		Seed: 9603,
		Surface: nori.Surface{
			Identity:      "Neutral assistant.",
			ModelResolver: model,
		},
	})
	defer func() { _ = exec.Close() }()

	sc := nori.Scope{
		NamespaceID:    "ns_wavef_react",
		AgentID:        "nori",
		ConversationID: "conv_react",
		ActorID:        "alice",
		ActorName:      "Alice",
		Audience:       nori.AudiencePrivate,
	}

	asstMsg, err := exec.Conversations.PostAssistantMessage(ctx, sc, nori.AudiencePrivate, "Here is the itinerary for Friday.", nil)
	if err != nil {
		t.Fatalf("PostAssistantMessage: %v", err)
	}

	// Rapid emoji switches while turn is pending must coalesce into ONE turn/input.
	t1, err := exec.Conversations.EnqueueReactionWake(ctx, sc, nori.AudiencePrivate, asstMsg.ID, "👍", asstMsg.Text)
	if err != nil {
		t.Fatalf("EnqueueReactionWake #1: %v", err)
	}
	exec.Advance(250 * time.Millisecond)
	t2, err := exec.Conversations.EnqueueReactionWake(ctx, sc, nori.AudiencePrivate, asstMsg.ID, "🔥", asstMsg.Text)
	if err != nil {
		t.Fatalf("EnqueueReactionWake #2: %v", err)
	}
	if t2.ID != t1.ID || t2.InputID != t1.InputID {
		t.Fatalf("expected coalesced turn: t1=%+v t2=%+v", t1, t2)
	}

	// Verify only 1 reaction input exists and holds the latest emoji + updated_at.
	var storedInput nori.Input
	var inputCount int
	if err := exec.MemStore.WithTx(ctx, sc, func(tx store.Tx) error {
		recs, err := tx.ListRecords(ctx, store.ListRecordsOpts{Kind: store.KindInput, KeyPrefix: sc.ConversationID + "/"})
		if err != nil {
			return err
		}
		inputCount = len(recs)
		return json.Unmarshal(recs[0].Payload, &storedInput)
	}); err != nil {
		t.Fatalf("inspect reaction input: %v", err)
	}
	if inputCount != 1 {
		t.Fatalf("expected 1 coalesced reaction input, got %d", inputCount)
	}
	var meta map[string]string
	if err := json.Unmarshal(storedInput.Metadata, &meta); err != nil {
		t.Fatalf("unmarshal reaction metadata: %v", err)
	}
	if meta["reaction_message_id"] != asstMsg.ID || meta["emoji"] != "🔥" || meta["excerpt"] != asstMsg.Text || meta["updated_at"] == "" {
		t.Fatalf("coalesced metadata mismatch: %+v", meta)
	}

	// No RoleUser message should have been written.
	msgs, err := exec.Conversations.ListMessages(ctx, sc, sc.ConversationID, 0)
	if err != nil || len(msgs) != 1 {
		t.Fatalf("expected only initial assistant message before step, got err=%v msgs=%+v", err, msgs)
	}

	// Step worker: quiet settlement when model returns empty trimmed text.
	didWork, err := exec.StepOnce(ctx)
	if err != nil || !didWork {
		t.Fatalf("StepOnce quiet reaction: didWork=%v err=%v", didWork, err)
	}

	// Check prompt rendering for reaction turn.
	reqs := model.Requests()
	if len(reqs) != 1 {
		t.Fatalf("expected 1 model request, got %d", len(reqs))
	}
	lastMsg := reqs[0].Messages[len(reqs[0].Messages)-1]
	wantPrompt := `[User reacted "🔥" to your message ` + asstMsg.ID + `: "Here is the itinerary for Friday."] — reply briefly only if helpful, otherwise reply with empty text and no tool calls.`
	if lastMsg.Role != nori.RoleUser || lastMsg.Content != wantPrompt {
		t.Fatalf("reaction prompt mismatch:\n got role=%q content=%q\nwant role=%q content=%q", lastMsg.Role, lastMsg.Content, nori.RoleUser, wantPrompt)
	}
	if len(reqs[0].Tools) != 0 {
		t.Fatalf("reaction wake must receive zero tools (untrustedTurn), got %d tools", len(reqs[0].Tools))
	}

	// Turn settled cleanly with empty AssistantMessageID and NO new persisted message.
	var settledT1 nori.Turn
	var quietCompletedEv *nori.Event
	if err := exec.MemStore.WithTx(ctx, sc, func(tx store.Tx) error {
		rec, err := tx.GetRecord(ctx, store.KindTurn, sc.ConversationID+"/"+t1.ID)
		if err != nil {
			return err
		}
		if err := json.Unmarshal(rec.Payload, &settledT1); err != nil {
			return err
		}
		evs, err := tx.ListEventsSince(ctx, sc.ConversationID, 0, 50)
		if err != nil {
			return err
		}
		for i := range evs {
			if evs[i].Kind == "turn.completed" && evs[i].TurnID == t1.ID {
				ev := evs[i]
				quietCompletedEv = &ev
				break
			}
		}
		return nil
	}); err != nil {
		t.Fatalf("load settled quiet turn: %v", err)
	}
	if settledT1.Status != nori.TurnCompleted || settledT1.AssistantMessageID != "" {
		t.Fatalf("expected quiet TurnCompleted with empty AssistantMessageID, got %+v", settledT1)
	}
	if quietCompletedEv == nil {
		t.Fatalf("missing turn.completed event for quiet reaction")
	}
	var quietEvPayload map[string]any
	if err := json.Unmarshal(quietCompletedEv.Payload, &quietEvPayload); err != nil {
		t.Fatalf("unmarshal quiet turn.completed payload: %v", err)
	}
	if gotID, ok := quietEvPayload["assistant_message_id"].(string); !ok || gotID != "" {
		t.Fatalf("quiet turn.completed assistant_message_id = %#v, want empty string", quietEvPayload["assistant_message_id"])
	}

	msgs, err = exec.Conversations.ListMessages(ctx, sc, sc.ConversationID, 0)
	if err != nil || len(msgs) != 1 {
		t.Fatalf("quiet reaction must not write empty assistant message: err=%v msgs=%+v", err, msgs)
	}

	// Next reaction after settlement creates a new turn and writes a visible reply when model responds.
	exec.Advance(time.Second)
	t3, err := exec.Conversations.EnqueueReactionWake(ctx, sc, nori.AudiencePrivate, asstMsg.ID, "😕", asstMsg.Text)
	if err != nil {
		t.Fatalf("EnqueueReactionWake #3: %v", err)
	}
	if t3.ID == t1.ID {
		t.Fatalf("reaction after settled turn must create a new turn, got same ID %s", t3.ID)
	}
	didWork, err = exec.StepOnce(ctx)
	if err != nil || !didWork {
		t.Fatalf("StepOnce visible reaction: didWork=%v err=%v", didWork, err)
	}
	msgs, err = exec.Conversations.ListMessages(ctx, sc, sc.ConversationID, 0)
	if err != nil {
		t.Fatalf("ListMessages after visible reaction: %v", err)
	}
	if len(msgs) != 2 || msgs[1].Role != nori.RoleAssistant || msgs[1].Text != "Want me to adjust the timing?" {
		t.Fatalf("expected visible reaction reply, got %+v", msgs)
	}

	// Reactions to distinct messages do not coalesce into each other.
	tA, err := exec.Conversations.EnqueueReactionWake(ctx, sc, nori.AudiencePrivate, asstMsg.ID, "❤️", asstMsg.Text)
	if err != nil {
		t.Fatalf("EnqueueReactionWake msgA: %v", err)
	}
	tB, err := exec.Conversations.EnqueueReactionWake(ctx, sc, nori.AudiencePrivate, msgs[1].ID, "🎉", msgs[1].Text)
	if err != nil {
		t.Fatalf("EnqueueReactionWake msgB: %v", err)
	}
	if tA.ID == tB.ID {
		t.Fatalf("reactions to distinct messages must not coalesce: %s", tA.ID)
	}
}

func TestSim_WaveF_AssistantRunIDAndResultIDsExtraction(t *testing.T) {
	ctx := context.Background()
	var round int
	model := &waveFModel{
		handler: func(_ nori.ModelTarget, req nori.ModelRequest) (nori.ModelResponse, error) {
			last := req.Messages[len(req.Messages)-1].Content
			if strings.Contains(last, "meta_run_case") {
				return nori.ModelResponse{Text: "Summary ready."}, nil
			}
			round++
			if round == 1 {
				return nori.ModelResponse{
					ToolCalls: []nori.ModelToolCall{{
						ID:        "tc_parts_1",
						Name:      "emit_parts",
						Arguments: json.RawMessage(`{}`),
					}},
					StopReason: "tool_calls",
				}, nil
			}
			return nori.ModelResponse{
				Text: "Started that research and attached your results.",
				ToolCalls: []nori.ModelToolCall{
					{
						ID:        "tc_disp_1",
						Name:      "dispatch",
						Arguments: json.RawMessage(`{"title":"First run","request":"Check flight prices"}`),
					},
					{
						ID:        "tc_disp_2",
						Name:      "dispatch",
						Arguments: json.RawMessage(`{"title":"Second run","request":"Check hotel prices"}`),
					},
				},
				StopReason: "tool_calls",
			}, nil
		},
	}

	exec := simhooks.NewDeterministicExecutor(simhooks.ExecutorConfig{
		Seed: 9604,
		Surface: nori.Surface{
			Identity:      "Neutral assistant.",
			ModelResolver: model,
			Extensions:    []nori.Extension{waveFDirectExt{}},
		},
	})
	defer func() { _ = exec.Close() }()

	sc := nori.Scope{
		NamespaceID:    "ns_wavef_results",
		AgentID:        "nori",
		ConversationID: "conv_results",
		ActorID:        "alice",
		Audience:       nori.AudiencePrivate,
	}

	// Case 1: Dispatched tasks + collected parts + metadata result_ids.
	turn1, err := exec.Conversations.ExecuteTurnSync(ctx, sc, nori.AudiencePrivate, nori.Input{
		ID:        "in_results_1",
		Text:      "Emit parts and start two tasks.",
		Metadata:  json.RawMessage(`{"run_id":"fallback_ignored_when_dispatched","result_ids":["res_3","res_meta_5","  "]}`),
		CreatedAt: exec.Clock.Now(),
	}, "sim_worker_1")
	if err != nil {
		t.Fatalf("ExecuteTurnSync #1: %v", err)
	}
	if len(turn1.Commands) != 2 || turn1.Commands[0].Kind != nori.CmdDispatch {
		t.Fatalf("expected 2 dispatch commands, got %+v", turn1.Commands)
	}
	wantRunID := turn1.Commands[0].TaskID
	wantResultIDs := []string{"art_1", "img_2", "res_3", "res_4", "res_meta_5"}

	msgs, err := exec.Conversations.ListMessages(ctx, sc, sc.ConversationID, 0)
	if err != nil {
		t.Fatalf("ListMessages #1: %v", err)
	}
	var asst1 nori.Message
	for _, m := range msgs {
		if m.ID == turn1.AssistantMessageID {
			asst1 = m
			break
		}
	}
	if asst1.RunID != wantRunID {
		t.Fatalf("assistantMsg.RunID = %q, want first dispatched task %q", asst1.RunID, wantRunID)
	}
	if !slices.Equal(asst1.ResultIDs, wantResultIDs) {
		t.Fatalf("assistantMsg.ResultIDs = %v, want %v", asst1.ResultIDs, wantResultIDs)
	}

	// Case 2: No dispatched task; RunID and ResultIDs come from input.Metadata.
	turn2, err := exec.Conversations.ExecuteTurnSync(ctx, sc, nori.AudiencePrivate, nori.Input{
		ID:        "in_results_2",
		Text:      "meta_run_case",
		Metadata:  json.RawMessage(`{"run_id":"run_from_meta","result_ids":["res_a","res_b","res_a"]}`),
		CreatedAt: exec.Clock.Advance(time.Second),
	}, "sim_worker_1")
	if err != nil {
		t.Fatalf("ExecuteTurnSync #2: %v", err)
	}
	msgs, err = exec.Conversations.ListMessages(ctx, sc, sc.ConversationID, 0)
	if err != nil {
		t.Fatalf("ListMessages #2: %v", err)
	}
	var asst2 nori.Message
	for _, m := range msgs {
		if m.ID == turn2.AssistantMessageID {
			asst2 = m
			break
		}
	}
	if asst2.RunID != "run_from_meta" {
		t.Fatalf("asst2.RunID = %q, want %q", asst2.RunID, "run_from_meta")
	}
	if !slices.Equal(asst2.ResultIDs, []string{"res_a", "res_b"}) {
		t.Fatalf("asst2.ResultIDs = %v, want [res_a res_b]", asst2.ResultIDs)
	}

	// Verify turn.completed events include run_id and result_ids for both turns.
	completedByTurn := map[string]struct {
		RunID     string   `json:"run_id"`
		ResultIDs []string `json:"result_ids"`
	}{}
	if err := exec.MemStore.WithTx(ctx, sc, func(tx store.Tx) error {
		evs, err := tx.ListEventsSince(ctx, sc.ConversationID, 0, 100)
		if err != nil {
			return err
		}
		for _, ev := range evs {
			if ev.Kind == "turn.completed" {
				var p struct {
					RunID     string   `json:"run_id"`
					ResultIDs []string `json:"result_ids"`
				}
				if err := json.Unmarshal(ev.Payload, &p); err != nil {
					return err
				}
				completedByTurn[ev.TurnID] = p
			}
		}
		return nil
	}); err != nil {
		t.Fatalf("ListEvents: %v", err)
	}

	ev1 := completedByTurn[turn1.ID]
	if ev1.RunID != wantRunID || !slices.Equal(ev1.ResultIDs, wantResultIDs) {
		t.Fatalf("turn1 turn.completed payload mismatch: %+v", ev1)
	}
	ev2 := completedByTurn[turn2.ID]
	if ev2.RunID != "run_from_meta" || !slices.Equal(ev2.ResultIDs, []string{"res_a", "res_b"}) {
		t.Fatalf("turn2 turn.completed payload mismatch: %+v", ev2)
	}
}

func TestSim_WaveF_UntimedCapturePromptRoutingAndDeterministicDigest(t *testing.T) {
	// Verify untimed capture routing is present in built conversation prompt and zero consumer leaks exist.
	if leaks := prompts.ContainsForbiddenConsumerLeak(prompts.ConversationCore()); len(leaks) > 0 {
		t.Fatalf("ConversationCore contains forbidden consumer leaks: %v", leaks)
	}
	built := prompts.BuildConversationMessages(prompts.ConversationPromptInput{
		Surface: nori.Surface{Identity: "Neutral assistant."},
		Scope: nori.Scope{
			NamespaceID:    "ns_prompt",
			AgentID:        "nori",
			ConversationID: "conv_prompt",
			ActorID:        "alice",
			Audience:       nori.AudiencePrivate,
		},
		Audience:     nori.AudiencePrivate,
		Now:          time.Date(2026, 12, 2, 18, 0, 0, 0, time.UTC),
		CurrentInput: nori.Input{ID: "in_1", Kind: "user", Text: "Don't let me forget to buy oat milk eventually."},
	})
	if len(built) < 2 {
		t.Fatalf("expected system + user prompt messages, got %d", len(built))
	}
	staticSystem := built[0].Content
	for _, needle := range []string{
		"For untimed items to do, buy, or remember",
		"direct list or item tool",
	} {
		if !strings.Contains(staticSystem, needle) {
			t.Fatalf("built conversation prompt missing untimed capture routing substring %q", needle)
		}
	}

	// Verify bit-for-bit deterministic replay across identical seeded runs.
	runDigest := func() string {
		ctx := context.Background()
		model := &waveFModel{
			handler: func(_ nori.ModelTarget, req nori.ModelRequest) (nori.ModelResponse, error) {
				last := req.Messages[len(req.Messages)-1].Content
				if strings.Contains(last, "first-visit introduction") {
					return nori.ModelResponse{Text: "Welcome!"}, nil
				}
				if strings.Contains(last, "🔥") {
					return nori.ModelResponse{Text: ""}, nil
				}
				return nori.ModelResponse{Text: "Got it."}, nil
			},
		}
		exec := simhooks.NewDeterministicExecutor(simhooks.ExecutorConfig{
			Seed: 9699,
			Surface: nori.Surface{
				Identity:      "Neutral assistant.",
				ModelResolver: model,
			},
		})
		defer func() { _ = exec.Close() }()

		sc := nori.Scope{
			NamespaceID:    "ns_wavef_det",
			AgentID:        "nori",
			ConversationID: "conv_det",
			ActorID:        "alice",
			Audience:       nori.AudiencePrivate,
		}
		if _, err := exec.Conversations.EnsureIntroduction(ctx, sc, nori.AudiencePrivate, "Welcome Alice."); err != nil {
			t.Fatalf("EnsureIntroduction: %v", err)
		}
		if _, err := exec.StepOnce(ctx); err != nil {
			t.Fatalf("StepOnce intro: %v", err)
		}
		msgs, err := exec.Conversations.ListMessages(ctx, sc, sc.ConversationID, 0)
		if err != nil || len(msgs) != 1 {
			t.Fatalf("ListMessages: err=%v msgs=%+v", err, msgs)
		}
		exec.Advance(time.Second)
		if _, err := exec.Conversations.EnqueueReactionWake(ctx, sc, nori.AudiencePrivate, msgs[0].ID, "👍", msgs[0].Text); err != nil {
			t.Fatalf("EnqueueReactionWake #1: %v", err)
		}
		exec.Advance(100 * time.Millisecond)
		if _, err := exec.Conversations.EnqueueReactionWake(ctx, sc, nori.AudiencePrivate, msgs[0].ID, "🔥", msgs[0].Text); err != nil {
			t.Fatalf("EnqueueReactionWake #2: %v", err)
		}
		if _, err := exec.StepOnce(ctx); err != nil {
			t.Fatalf("StepOnce reaction: %v", err)
		}
		return exec.Digest()
	}

	d1 := runDigest()
	d2 := runDigest()
	if d1 != d2 {
		t.Fatalf("Wave F simulation digest is non-deterministic: run1=%s run2=%s", d1, d2)
	}
}
