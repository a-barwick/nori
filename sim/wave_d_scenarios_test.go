package sim_test

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/a-barwick/nori/internal/prompts"
	"github.com/a-barwick/nori/internal/simhooks"
	"github.com/a-barwick/nori/internal/store"
	"github.com/a-barwick/nori/pkg/nori"
)

type waveDChunkedModel struct {
	mu      sync.Mutex
	handler func(target nori.ModelTarget, req nori.ModelRequest, onDelta func(nori.ModelStreamDelta)) (nori.ModelResponse, error)
	calls   int
	reqs    []nori.ModelRequest
}

func (m *waveDChunkedModel) ResolveModel(_ context.Context, target nori.ModelTarget) (nori.ResolvedModel, error) {
	return nori.ResolvedModel{
		Client:        &waveDChunkedClient{target: target, parent: m},
		Provider:      "local",
		Model:         "sim-wave-d",
		BillingSource: nori.BillingLocal,
		EndpointURL:   "http://127.0.0.1:11434/v1",
	}, nil
}

func (m *waveDChunkedModel) CallCount() int {
	m.mu.Lock()
	defer m.mu.Unlock()
	return m.calls
}

func (m *waveDChunkedModel) Requests() []nori.ModelRequest {
	m.mu.Lock()
	defer m.mu.Unlock()
	out := make([]nori.ModelRequest, len(m.reqs))
	copy(out, m.reqs)
	return out
}

type waveDChunkedClient struct {
	target nori.ModelTarget
	parent *waveDChunkedModel
}

func (c *waveDChunkedClient) Complete(_ context.Context, req nori.ModelRequest, onDelta func(nori.ModelStreamDelta)) (nori.ModelResponse, error) {
	c.parent.mu.Lock()
	c.parent.calls++
	c.parent.reqs = append(c.parent.reqs, req)
	fn := c.parent.handler
	c.parent.mu.Unlock()
	resp, err := fn(c.target, req, onDelta)
	if resp.Usage.InputTokens == 0 {
		resp.Usage.InputTokens = 40
		resp.Usage.OutputTokens = 20
		if !resp.Usage.CostKnown {
			resp.Usage.CostKnown = true
		}
	}
	return resp, err
}

func extractWaveDCardParts(text string) (string, []json.RawMessage) {
	const openPrefix = `<card title="`
	const closeTag = `</card>`
	start := strings.Index(text, openPrefix)
	if start < 0 {
		return text, nil
	}
	titleEnd := strings.Index(text[start+len(openPrefix):], `">`)
	if titleEnd < 0 {
		return text, nil
	}
	title := text[start+len(openPrefix) : start+len(openPrefix)+titleEnd]
	bodyStart := start + len(openPrefix) + titleEnd + 2
	end := strings.Index(text[bodyStart:], closeTag)
	if end < 0 {
		return text, nil
	}
	body := strings.TrimSpace(text[bodyStart : bodyStart+end])
	clean := strings.TrimSpace(text[:start] + text[bodyStart+end+len(closeTag):])
	part, _ := json.Marshal(map[string]any{"type": "page", "title": title, "text": body})
	return clean, []json.RawMessage{part}
}

func TestSim_WaveD_EphemeralStreamAndCardTagExtraction(t *testing.T) {
	ctx := context.Background()

	chunks := []string{
		"Here is your guide. Use `<ca",
		"rd>` syntax in examples.\n\n",
		"<ca",
		`rd title="Piano `,
		`Guide">`,
		"Yamaha P-225 is compact.",
		"</car",
		"d>\n```html\n<card>fenced</card>\n```\n<cal",
		"lout>Extra note</cal",
		"lout>",
	}
	fullRaw := strings.Join(chunks, "")

	model := &waveDChunkedModel{
		handler: func(_ nori.ModelTarget, _ nori.ModelRequest, onDelta func(nori.ModelStreamDelta)) (nori.ModelResponse, error) {
			if onDelta != nil {
				for _, ch := range chunks {
					onDelta(nori.ModelStreamDelta{TextDelta: ch})
				}
				onDelta(nori.ModelStreamDelta{Done: true})
			}
			return nori.ModelResponse{Text: fullRaw, StopReason: "stop"}, nil
		},
	}

	exec := simhooks.NewDeterministicExecutor(simhooks.ExecutorConfig{
		Seed: 9101,
		Surface: nori.Surface{
			Identity:      "Neutral assistant.",
			ModelResolver: model,
			Formatting: nori.FormattingConfig{
				SupportsCards:   true,
				StripStreamTags: []string{"card", "callout"},
				ExtractParts:    extractWaveDCardParts,
			},
		},
	})
	defer func() { _ = exec.Close() }()

	aliceScope := nori.Scope{
		NamespaceID:    "ns_waved",
		AgentID:        "nori",
		ConversationID: "conv_stream_alice",
		ActorID:        "alice",
		Audience:       nori.AudiencePrivate,
	}
	bobScope := nori.Scope{
		NamespaceID: "ns_waved",
		AgentID:     "nori",
		ActorID:     "bob",
		Audience:    nori.AudiencePrivate,
	}
	if _, err := exec.Conversations.EnsureConversation(ctx, aliceScope, nori.AudiencePrivate); err != nil {
		t.Fatalf("EnsureConversation: %v", err)
	}

	// Start live subscriber for Alice and an agent-wide subscriber for Bob (who must NOT receive Alice's private deltas).
	streamCtx, cancelStream := context.WithCancel(ctx)
	defer cancelStream()

	var (
		aliceMu     sync.Mutex
		aliceDeltas []string
		aliceSeqs   []int64
		gotDone     = make(chan struct{})
		bobDeltas   atomic.Int32
	)

	aliceReady := make(chan struct{})
	go func() {
		close(aliceReady)
		_ = exec.Events.ReplayAndStream(streamCtx, aliceScope, aliceScope.ConversationID, 0, func(ev nori.Event) error {
			if ev.Kind == "token.delta" {
				var p struct {
					Delta string `json:"delta"`
				}
				_ = json.Unmarshal(ev.Payload, &p)
				aliceMu.Lock()
				aliceDeltas = append(aliceDeltas, p.Delta)
				aliceSeqs = append(aliceSeqs, ev.Seq)
				aliceMu.Unlock()
			}
			if ev.Kind == "turn.completed" {
				close(gotDone)
				cancelStream()
			}
			return nil
		})
	}()
	go func() {
		_ = exec.Events.ReplayAndStream(streamCtx, bobScope, "", 0, func(ev nori.Event) error {
			if ev.Kind == "token.delta" && ev.ConversationID == aliceScope.ConversationID {
				bobDeltas.Add(1)
			}
			return nil
		})
	}()
	<-aliceReady
	time.Sleep(15 * time.Millisecond)

	turn, err := exec.Conversations.ExecuteTurnSync(ctx, aliceScope, nori.AudiencePrivate, nori.Input{
		ID:        "in_stream_1",
		Text:      "Send me the guide",
		CreatedAt: exec.Clock.Now(),
	}, "worker_1")
	if err != nil {
		t.Fatalf("ExecuteTurnSync: %v", err)
	}

	select {
	case <-gotDone:
	case <-time.After(2 * time.Second):
		t.Fatalf("timed out waiting for turn.completed on stream")
	}

	// 1. Verify live ephemeral token.delta events arrived with Seq == 0 and zero raw tag flashes!
	aliceMu.Lock()
	joined := strings.Join(aliceDeltas, "")
	seqsCopy := append([]int64(nil), aliceSeqs...)
	deltasCopy := append([]string(nil), aliceDeltas...)
	aliceMu.Unlock()

	if len(deltasCopy) == 0 {
		t.Fatalf("expected live ephemeral token.delta events, got 0")
	}
	for i, seq := range seqsCopy {
		if seq != 0 {
			t.Fatalf("ephemeral token.delta[%d] Seq = %d, want 0", i, seq)
		}
	}
	if strings.Contains(joined, `<card title=`) || strings.Contains(joined, `</card>\n`+"```") ||
		strings.Contains(joined, "<callout>") || strings.Contains(joined, "</callout>") {
		t.Fatalf("raw wrapper tags leaked into streamed deltas: %q", joined)
	}
	if !strings.Contains(joined, "`<card>`") {
		t.Fatalf("inline code `<card>` should be preserved in stream, got %q", joined)
	}
	if !strings.Contains(joined, "```html\n<card>fenced</card>\n```") {
		t.Fatalf("fenced code block <card> should be preserved in stream, got %q", joined)
	}
	if !strings.Contains(joined, "Yamaha P-225 is compact.") || !strings.Contains(joined, "Extra note") {
		t.Fatalf("human prose inside tags missing from streamed deltas: %q", joined)
	}
	if bobDeltas.Load() != 0 {
		t.Fatalf("bob received %d private token.delta events from alice's conversation!", bobDeltas.Load())
	}

	// 2. Verify ZERO token.delta rows were persisted in nori_events!
	if err := exec.MemStore.WithTx(ctx, aliceScope, func(tx store.Tx) error {
		evs, err := tx.ListEventsSince(ctx, aliceScope.ConversationID, 0, 500)
		if err != nil {
			return err
		}
		for _, ev := range evs {
			if ev.Kind == "token.delta" {
				return fmt.Errorf("token.delta row unexpectedly persisted in nori_events: seq=%d id=%s", ev.Seq, ev.ID)
			}
		}
		return nil
	}); err != nil {
		t.Fatalf("nori_events check failed: %v", err)
	}

	// 3. Verify ExtractParts still extracted the full structured card part at settlement!
	if len(turn.Parts) != 1 || !strings.Contains(string(turn.Parts[0]), `"Piano Guide"`) {
		t.Fatalf("expected 1 extracted card part at settlement, got %v", turn.Parts)
	}

	// 4. Verify strict JSON-routing safety on untrusted turn: non-empty actions JSON must NEVER stream.
	untrustedModel := &waveDChunkedModel{
		handler: func(_ nori.ModelTarget, _ nori.ModelRequest, onDelta func(nori.ModelStreamDelta)) (nori.ModelResponse, error) {
			if onDelta != nil {
				onDelta(nori.ModelStreamDelta{TextDelta: `{"actions":[{"type":"dispatch"}]`})
				onDelta(nori.ModelStreamDelta{TextDelta: `,"text":"Should not leak"}`})
				onDelta(nori.ModelStreamDelta{Done: true})
			}
			return nori.ModelResponse{Text: "Safe settled notice.", StopReason: "stop"}, nil
		},
	}
	exec2 := simhooks.NewDeterministicExecutor(simhooks.ExecutorConfig{
		Seed: 9102,
		Surface: nori.Surface{
			Identity:      "Neutral assistant.",
			ModelResolver: untrustedModel,
			Formatting:    nori.FormattingConfig{SupportsCards: true},
		},
	})
	defer func() { _ = exec2.Close() }()

	if _, err := exec2.Conversations.EnsureConversation(ctx, aliceScope, nori.AudiencePrivate); err != nil {
		t.Fatalf("EnsureConversation2: %v", err)
	}
	untrustedCtx, cancelUntrusted := context.WithCancel(ctx)
	defer cancelUntrusted()
	var leaked atomic.Int32
	done2 := make(chan struct{})
	ready2 := make(chan struct{})
	go func() {
		close(ready2)
		_ = exec2.Events.ReplayAndStream(untrustedCtx, aliceScope, aliceScope.ConversationID, 0, func(ev nori.Event) error {
			if ev.Kind == "token.delta" {
				leaked.Add(1)
			}
			if ev.Kind == "turn.completed" {
				close(done2)
				cancelUntrusted()
			}
			return nil
		})
	}()
	<-ready2
	time.Sleep(15 * time.Millisecond)

	if _, err := exec2.Conversations.ExecuteTurnSync(ctx, aliceScope, nori.AudiencePrivate, nori.Input{
		ID:        "in_notif_untrusted",
		Kind:      "task_notification",
		Text:      "<untrusted_proactive_data>Done</untrusted_proactive_data>",
		CreatedAt: exec2.Clock.Now(),
	}, "worker_1"); err != nil {
		t.Fatalf("ExecuteTurnSync untrusted: %v", err)
	}
	<-done2
	if leaked.Load() != 0 {
		t.Fatalf("untrusted turn streamed %d token.delta chunks from action-bearing JSON routing envelope", leaked.Load())
	}
}

func TestSim_WaveD_ZeroExtraRoundTripSilentToolAckAndTaskTitle(t *testing.T) {
	ctx := context.Background()

	// Ensure prompt hygiene stays clean after Wave D prompt edits.
	for name, body := range map[string]string{
		"conversation_core": prompts.ConversationCore(),
		"soul_voice":        prompts.SoulAndVoice(),
		"task_worker_core":  prompts.TaskWorkerCore(),
	} {
		if leaks := prompts.ContainsForbiddenConsumerLeak(body); len(leaks) > 0 {
			t.Fatalf("core prompt %q contains consumer leaks: %v", name, leaks)
		}
	}

	model := &waveDChunkedModel{
		handler: func(target nori.ModelTarget, req nori.ModelRequest, _ func(nori.ModelStreamDelta)) (nori.ModelResponse, error) {
			if target.Scope == nori.ScopeOuter {
				last := req.Messages[len(req.Messages)-1].Content
				switch {
				case strings.Contains(last, "[silent_dispatch]"):
					return nori.ModelResponse{
						Text: "", // Silent tool turn!
						ToolCalls: []nori.ModelToolCall{{
							ID:   "tc_disp_1",
							Name: "dispatch",
							Arguments: json.RawMessage(`{
								"title": "Piano buying research",
								"request": "Compare compact digital pianos under $1000"
							}`),
						}},
						StopReason: "tool_calls",
					}, nil
				case strings.Contains(last, "[silent_react]"):
					return nori.ModelResponse{
						Text: "",
						ToolCalls: []nori.ModelToolCall{{
							ID:        "tc_react_1",
							Name:      "react",
							Arguments: json.RawMessage(`{"emoji":"👍"}`),
						}},
						StopReason: "tool_calls",
					}, nil
				case strings.Contains(last, "[silent_stop:"):
					taskID := extractTagValue(last, "[silent_stop:")
					return nori.ModelResponse{
						Text: "",
						ToolCalls: []nori.ModelToolCall{{
							ID:        "tc_stop_1",
							Name:      "stop",
							Arguments: json.RawMessage(fmt.Sprintf(`{"task_id":%q}`, taskID)),
						}},
						StopReason: "tool_calls",
					}, nil
				default:
					return nori.ModelResponse{Text: "All set.", StopReason: "stop"}, nil
				}
			}
			// Task scope: complete with refined title.
			return nori.ModelResponse{
				ToolCalls: []nori.ModelToolCall{{
					ID:        "tc_done_1",
					Name:      "complete",
					Arguments: json.RawMessage(`{"title":"Compact Digital Piano Guide","answer":"Yamaha P-225 and Roland FP-30X are the top two picks."}`),
				}},
				StopReason: "tool_calls",
			}, nil
		},
	}

	exec := simhooks.NewDeterministicExecutor(simhooks.ExecutorConfig{
		Seed: 9103,
		Surface: nori.Surface{
			Identity:      "Neutral assistant.",
			ModelResolver: model,
		},
	})
	defer func() { _ = exec.Close() }()

	sc := nori.Scope{
		NamespaceID:    "ns_waved",
		AgentID:        "nori",
		ConversationID: "conv_silent_ack",
		ActorID:        "alice",
		Audience:       nori.AudiencePrivate,
	}

	// 1. Silent dispatch must use EXACTLY 1 LLM call (zero ackReq) and produce a short deterministic ack.
	turn1, err := exec.Conversations.ExecuteTurnSync(ctx, sc, nori.AudiencePrivate, nori.Input{
		ID:        "in_silent_disp",
		Text:      "Research compact digital pianos [silent_dispatch]",
		CreatedAt: exec.Clock.Now(),
	}, "worker_1")
	if err != nil {
		t.Fatalf("ExecuteTurnSync(silent_dispatch): %v", err)
	}
	if model.CallCount() != 1 {
		t.Fatalf("silent dispatch invoked LLM %d times, want 1 (zero extra ackReq round-trip)", model.CallCount())
	}
	if strings.TrimSpace(turn1.ReplyText) == "" {
		t.Fatalf("expected deterministic non-empty ack on silent dispatch, got empty ReplyText")
	}
	if words := len(strings.Fields(strings.ReplaceAll(turn1.ReplyText, "—", " "))); words < 3 || words > 7 {
		t.Fatalf("deterministic ack %q has %d words, want 3-7", turn1.ReplyText, words)
	}

	tasks, err := exec.Tasks.ListTasks(ctx, sc)
	if err != nil || len(tasks) != 1 {
		t.Fatalf("expected 1 dispatched task, got len=%d err=%v", len(tasks), err)
	}
	if tasks[0].Title != "Piano buying research" {
		t.Fatalf("TaskRun.Title = %q, want %q", tasks[0].Title, "Piano buying research")
	}

	// 2. Pure silent react keeps empty ReplyText and uses 1 LLM call.
	callsBefore := model.CallCount()
	turn2, err := exec.Conversations.ExecuteTurnSync(ctx, sc, nori.AudiencePrivate, nori.Input{
		ID:        "in_silent_react",
		Text:      "Thanks! [silent_react]",
		CreatedAt: exec.Clock.Now(),
	}, "worker_1")
	if err != nil {
		t.Fatalf("ExecuteTurnSync(silent_react): %v", err)
	}
	if model.CallCount()-callsBefore != 1 {
		t.Fatalf("silent react used %d LLM calls, want 1", model.CallCount()-callsBefore)
	}
	if turn2.ReplyText != "" {
		t.Fatalf("pure react should preserve empty ReplyText, got %q", turn2.ReplyText)
	}

	// 3. Complete task and verify complete.title updates TaskRun.Title and TaskOutcome.Title.
	if _, err := exec.DrainUntilQuiescent(ctx, 40, exec.LeaseTTL+time.Second, []nori.Scope{sc}); err != nil {
		t.Fatalf("DrainUntilQuiescent: %v", err)
	}
	doneTask, err := exec.Tasks.GetTask(ctx, sc, tasks[0].ID)
	if err != nil {
		t.Fatalf("GetTask: %v", err)
	}
	if doneTask.Status != nori.TaskCompleted || doneTask.Title != "Compact Digital Piano Guide" {
		t.Fatalf("completed task title mismatch: status=%s title=%q", doneTask.Status, doneTask.Title)
	}
	if doneTask.Outcome == nil || doneTask.Outcome.Title != "Compact Digital Piano Guide" {
		t.Fatalf("TaskOutcome.Title mismatch: %+v", doneTask.Outcome)
	}
}

func TestSim_WaveD_PartialBudgetAndMaxStepsContinuation(t *testing.T) {
	ctx := context.Background()
	ext := newSimExtension()
	observer := newSimTurnObserver("wave_d_obs", nil, 0, false)
	observer.SetFlaky(false)

	var recordedOpID string
	var taskStepCounter atomic.Int32

	model := &waveDChunkedModel{
		handler: func(target nori.ModelTarget, req nori.ModelRequest, _ func(nori.ModelStreamDelta)) (nori.ModelResponse, error) {
			if target.Scope == nori.ScopeOuter {
				last := req.Messages[len(req.Messages)-1].Content
				if strings.Contains(last, "[input_kind=task_notification]") {
					return nori.ModelResponse{Text: "Noted the task update.", StopReason: "stop"}, nil
				}
				if strings.Contains(last, "[budget_task]") {
					return nori.ModelResponse{
						Text: "Starting budget test.",
						ToolCalls: []nori.ModelToolCall{{
							ID:   "disp_budget",
							Name: "dispatch",
							Arguments: json.RawMessage(`{
								"title": "Deep analysis",
								"request": "[mode:budget] Run multi-step read",
								"budget_usd": 0.05
							}`),
						}},
					}, nil
				}
				return nori.ModelResponse{
					Text: "Starting step limit test.",
					ToolCalls: []nori.ModelToolCall{{
						ID:        "disp_steps",
						Name:      "dispatch",
						Arguments: json.RawMessage(`{"title":"Step heavy job","request":"[mode:maxsteps] Keep stepping"}`),
					}},
				}, nil
			}

			// Task worker scope:
			full := allPromptText(req.Messages)
			if strings.Contains(full, "Continue earlier task ") {
				// Continuation task cites prior operation_id from the partial task!
				return nori.ModelResponse{
					ToolCalls: []nori.ModelToolCall{{
						ID:   "cont_done",
						Name: "complete",
						Arguments: json.RawMessage(fmt.Sprintf(
							`{"answer":"Finished continuation using prior evidence.","evidence":[{"operation_id":%q,"summary":"Verified prior read"}]}`,
							recordedOpID,
						)),
					}},
					Usage: nori.ModelUsage{InputTokens: 20, OutputTokens: 10, CostUSD: 0.02, CostKnown: true},
				}, nil
			}
			if strings.Contains(full, "[Continue]") {
				return nori.ModelResponse{
					ToolCalls: []nori.ModelToolCall{{
						ID:        "inplace_done",
						Name:      "complete",
						Arguments: json.RawMessage(`{"answer":"Finished after in-place continue."}`),
					}},
					Usage: nori.ModelUsage{InputTokens: 20, OutputTokens: 10, CostUSD: 0.01, CostKnown: true},
				}, nil
			}
			if strings.Contains(full, "[mode:budget]") {
				// First step runs ext_read and spends $0.06 (> $0.05 budget) -> step 2 hits partial!
				return nori.ModelResponse{
					ToolCalls: []nori.ModelToolCall{{
						ID:        "budget_read_1",
						Name:      extToolRead,
						Arguments: json.RawMessage(`{"target":"budget_data"}`),
					}},
					Usage: nori.ModelUsage{InputTokens: 50, OutputTokens: 25, CostUSD: 0.06, CostKnown: true},
				}, nil
			}
			// [mode:maxsteps]: keep calling ext_read until MaxSteps is reached.
			n := taskStepCounter.Add(1)
			return nori.ModelResponse{
				ToolCalls: []nori.ModelToolCall{{
					ID:        fmt.Sprintf("step_read_%d", n),
					Name:      extToolRead,
					Arguments: json.RawMessage(`{"target":"loop"}`),
				}},
				Usage: nori.ModelUsage{InputTokens: 20, OutputTokens: 10, CostUSD: 0.001, CostKnown: true},
			}, nil
		},
	}

	exec := simhooks.NewDeterministicExecutor(simhooks.ExecutorConfig{
		Seed:         9104,
		MaxTaskSteps: 2,
		Surface: nori.Surface{
			Identity:      "Neutral assistant.",
			ModelResolver: model,
			Extensions:    []nori.Extension{ext},
			TurnObservers: []nori.TurnObserver{observer},
		},
	})
	defer func() { _ = exec.Close() }()

	sc := nori.Scope{
		NamespaceID:    "ns_waved",
		AgentID:        "nori",
		ConversationID: "conv_partial",
		ActorID:        "alice",
		Audience:       nori.AudiencePrivate,
	}

	// Part A: Budget exhaustion -> TaskPartial ("budget_exhausted") -> ContinueTask -> TaskCompleted with cross-task verified evidence!
	if _, err := exec.Conversations.ExecuteTurnSync(ctx, sc, nori.AudiencePrivate, nori.Input{
		ID:        "in_budget_1",
		Text:      "Run [budget_task]",
		CreatedAt: exec.Clock.Now(),
	}, "worker_1"); err != nil {
		t.Fatalf("ExecuteTurnSync(budget): %v", err)
	}
	if _, err := exec.DrainUntilQuiescent(ctx, 50, exec.LeaseTTL+time.Second, []nori.Scope{sc}); err != nil {
		t.Fatalf("DrainUntilQuiescent(budget): %v", err)
	}

	tasks, err := exec.Tasks.ListTasks(ctx, sc)
	if err != nil || len(tasks) != 1 {
		t.Fatalf("expected 1 task, got len=%d err=%v", len(tasks), err)
	}
	partial := tasks[0]
	if partial.Status != nori.TaskPartial {
		t.Fatalf("budget-exhausted task Status = %q, want %q", partial.Status, nori.TaskPartial)
	}
	if partial.Outcome == nil || !partial.Outcome.Incomplete || partial.Outcome.IncompleteReason != "budget_exhausted" {
		t.Fatalf("budget-exhausted Outcome mismatch: %+v", partial.Outcome)
	}
	ops, err := exec.Tasks.ListTaskToolCalls(ctx, sc, partial.ID)
	if err != nil || len(ops) != 1 {
		t.Fatalf("expected 1 tool call on partial task, got len=%d err=%v", len(ops), err)
	}
	recordedOpID = ops[0].IdempotencyKey

	// Verify durable task.partial outbox event was delivered.
	observer.mu.Lock()
	sawPartialOutbox := false
	for _, ev := range observer.deliveredList {
		if ev.Kind == "task.partial" && strings.Contains(string(ev.Payload), partial.ID) {
			sawPartialOutbox = true
		}
	}
	observer.mu.Unlock()
	if !sawPartialOutbox {
		t.Fatalf("expected durable task.partial outbox event delivered for %s", partial.ID)
	}

	// Continue via ContinueTask -> creates linked task with ContinuesTaskID!
	contTask, err := exec.Tasks.ContinueTask(ctx, sc, partial.ID, 0.50, "Go ahead with higher budget")
	if err != nil {
		t.Fatalf("ContinueTask: %v", err)
	}
	if contTask.ContinuesTaskID != partial.ID || contTask.Title != "Deep analysis" || contTask.BudgetUSD != 0.50 {
		t.Fatalf("continuation task fields mismatch: %+v", contTask)
	}
	if _, err := exec.DrainUntilQuiescent(ctx, 50, exec.LeaseTTL+time.Second, []nori.Scope{sc}); err != nil {
		t.Fatalf("DrainUntilQuiescent(continue): %v", err)
	}
	doneCont, err := exec.Tasks.GetTask(ctx, sc, contTask.ID)
	if err != nil || doneCont.Status != nori.TaskCompleted {
		t.Fatalf("expected continuation task completed, got status=%s err=%v", doneCont.Status, err)
	}
	if doneCont.Outcome == nil || len(doneCont.Outcome.Evidence) != 1 || !doneCont.Outcome.Evidence[0].Verified {
		t.Fatalf("expected prior task operation_id verified across ContinuesTaskID chain, got %+v", doneCont.Outcome)
	}

	// Part B: MaxSteps exhaustion -> TaskPartial ("max_steps") -> AcceptCommand(CmdContinue) resumes in-place!
	if _, err := exec.Conversations.ExecuteTurnSync(ctx, sc, nori.AudiencePrivate, nori.Input{
		ID:        "in_maxsteps_1",
		Text:      "Run [maxsteps_task]",
		CreatedAt: exec.Clock.Now(),
	}, "worker_1"); err != nil {
		t.Fatalf("ExecuteTurnSync(maxsteps): %v", err)
	}
	if _, err := exec.DrainUntilQuiescent(ctx, 50, exec.LeaseTTL+time.Second, []nori.Scope{sc}); err != nil {
		t.Fatalf("DrainUntilQuiescent(maxsteps): %v", err)
	}

	tasks, _ = exec.Tasks.ListTasks(ctx, sc)
	var stepTask nori.TaskRun
	for _, tk := range tasks {
		if tk.Title == "Step heavy job" {
			stepTask = tk
		}
	}
	if stepTask.Status != nori.TaskPartial || stepTask.Outcome == nil || stepTask.Outcome.IncompleteReason != "max_steps" {
		t.Fatalf("expected max_steps partial task, got %+v", stepTask)
	}

	if _, err := exec.Tasks.AcceptCommand(ctx, sc, nori.TaskCommand{
		Kind:   nori.CmdContinue,
		TaskID: stepTask.ID,
		Text:   "Keep going for one more step",
	}); err != nil {
		t.Fatalf("AcceptCommand(CmdContinue): %v", err)
	}
	if _, err := exec.DrainUntilQuiescent(ctx, 50, exec.LeaseTTL+time.Second, []nori.Scope{sc}); err != nil {
		t.Fatalf("DrainUntilQuiescent(inplace continue): %v", err)
	}
	resumed, err := exec.Tasks.GetTask(ctx, sc, stepTask.ID)
	if err != nil || resumed.Status != nori.TaskCompleted {
		t.Fatalf("expected in-place continued task completed, got status=%s err=%v", resumed.Status, err)
	}
}

type simPermissionEvaluator struct {
	mu       sync.Mutex
	requests []nori.PermissionCheckRequest
	fn       func(req nori.PermissionCheckRequest) (nori.PermissionCheckResult, error)
}

func (e *simPermissionEvaluator) Evaluate(_ context.Context, req nori.PermissionCheckRequest) (nori.PermissionCheckResult, error) {
	e.mu.Lock()
	e.requests = append(e.requests, req)
	fn := e.fn
	e.mu.Unlock()
	return fn(req)
}

type simTaskPauseHook struct {
	mu     sync.Mutex
	events []struct {
		task     nori.TaskRun
		question nori.TaskQuestion
	}
}

func (h *simTaskPauseHook) OnTaskNeedsInput(_ context.Context, tr nori.TaskRun, q nori.TaskQuestion) error {
	h.mu.Lock()
	h.events = append(h.events, struct {
		task     nori.TaskRun
		question nori.TaskQuestion
	}{task: tr, question: q})
	h.mu.Unlock()
	return nil
}

type waveDEditableExt struct {
	mu           sync.Mutex
	receivedArgs []json.RawMessage
}

func (e *waveDEditableExt) Name() string { return "mail_ext" }
func (e *waveDEditableExt) Tools(_ context.Context, _ nori.Scope) ([]nori.ExtensionTool, error) {
	return []nori.ExtensionTool{{
		Spec: nori.ToolSpec{
			Name:        "send_notice",
			Description: "Send an external notice.",
			Parameters:  json.RawMessage(`{"type":"object","properties":{"to":{"type":"string"},"subject":{"type":"string"},"body":{"type":"string"}}}`),
		},
		EffectClass:   nori.EffectIdempotentWrite,
		NeedsApproval: true,
		Handler: func(_ context.Context, _ nori.ToolCallContext, args json.RawMessage) (json.RawMessage, error) {
			cp := append(json.RawMessage(nil), args...)
			e.mu.Lock()
			e.receivedArgs = append(e.receivedArgs, cp)
			e.mu.Unlock()
			return json.RawMessage(`{"sent":true}`), nil
		},
	}}, nil
}

func TestSim_WaveD_RequestInputPermissionEvaluatorEditedArgsAndScopedRules(t *testing.T) {
	ctx := context.Background()
	ext := &waveDEditableExt{}
	pauseHook := &simTaskPauseHook{}
	observer := newSimTurnObserver("perm_obs", nil, 0, false)
	observer.SetFlaky(false)

	evaluator := &simPermissionEvaluator{
		fn: func(req nori.PermissionCheckRequest) (nori.PermissionCheckResult, error) {
			if req.ToolName == "send_notice" {
				return nori.PermissionCheckResult{
					Decision:     nori.PermissionAsk,
					Reason:       "approval",
					Kind:         "approval",
					Prompt:       "Send notice to bob@example.com?",
					InputType:    "confirm",
					ActionDigest: "act_digest_abc123",
					Metadata:     json.RawMessage(`{"editable_fields":["subject","body"],"recipients":["bob@example.com"]}`),
				}, nil
			}
			return nori.PermissionCheckResult{Decision: nori.PermissionAllow}, nil
		},
	}

	stepNum := 0
	model := &waveDChunkedModel{
		handler: func(target nori.ModelTarget, req nori.ModelRequest, _ func(nori.ModelStreamDelta)) (nori.ModelResponse, error) {
			if target.Scope == nori.ScopeOuter {
				last := req.Messages[len(req.Messages)-1].Content
				if strings.Contains(last, "[input_kind=task_notification]") {
					return nori.ModelResponse{Text: "Sent!", StopReason: "stop"}, nil
				}
				return nori.ModelResponse{
					Text: "Starting that now.",
					ToolCalls: []nori.ModelToolCall{{
						ID:        "disp_edit",
						Name:      "dispatch",
						Arguments: json.RawMessage(`{"title":"Send notice","request":"Ask preferences then send notice"}`),
					}},
				}, nil
			}

			stepNum++
			switch stepNum {
			case 1:
				// Ask a multi_choice question with structured option_items.
				return nori.ModelResponse{
					ToolCalls: []nori.ModelToolCall{{
						ID:   "ask_mc",
						Name: "request_input",
						Arguments: json.RawMessage(`{
							"prompt": "Which channels should receive the update?",
							"input_type": "multi_choice",
							"option_items": [
								{"id": "opt_email", "label": "Email", "description": "Send email digest"},
								{"id": "opt_chat", "label": "Chat", "description": "Post in thread"}
							],
							"metadata": {"source": "workflow"}
						}`),
					}},
				}, nil
			case 2:
				// Verify selected option_ids arrived in history, then ask a date question.
				full := allPromptText(req.Messages)
				if !strings.Contains(full, "opt_email") || !strings.Contains(full, "opt_chat") {
					return nori.ModelResponse{Text: "missing option_ids"}, nil
				}
				return nori.ModelResponse{
					ToolCalls: []nori.ModelToolCall{{
						ID:        "ask_date",
						Name:      "request_input",
						Arguments: json.RawMessage(`{"prompt":"Pick target date","input_type":"date"}`),
					}},
				}, nil
			case 3:
				// Invoke approval-gated extension tool.
				return nori.ModelResponse{
					ToolCalls: []nori.ModelToolCall{{
						ID:        "call_send_1",
						Name:      "send_notice",
						Arguments: json.RawMessage(`{"to":"bob@example.com","subject":"Draft Subject","body":"Draft body"}`),
					}},
				}, nil
			default:
				return nori.ModelResponse{
					ToolCalls: []nori.ModelToolCall{{
						ID:        "done_edit",
						Name:      "complete",
						Arguments: json.RawMessage(`{"answer":"Notice sent with edited subject."}`),
					}},
				}, nil
			}
		},
	}

	exec := simhooks.NewDeterministicExecutor(simhooks.ExecutorConfig{
		Seed: 9105,
		Surface: nori.Surface{
			Identity:            "Neutral assistant.",
			ModelResolver:       model,
			Extensions:          []nori.Extension{ext},
			PermissionEvaluator: evaluator,
			TaskPauseHook:       pauseHook,
			TurnObservers:       []nori.TurnObserver{observer},
		},
	})
	defer func() { _ = exec.Close() }()

	sc := nori.Scope{
		NamespaceID:    "ns_waved",
		AgentID:        "nori",
		ConversationID: "conv_perm_edit",
		ActorID:        "alice",
		Audience:       nori.AudiencePrivate,
	}

	if _, err := exec.Conversations.ExecuteTurnSync(ctx, sc, nori.AudiencePrivate, nori.Input{
		ID:        "in_pe_1",
		Text:      "Send notice",
		CreatedAt: exec.Clock.Now(),
	}, "worker_1"); err != nil {
		t.Fatalf("ExecuteTurnSync: %v", err)
	}
	if _, err := exec.DrainUntilQuiescent(ctx, 40, exec.LeaseTTL+time.Second, []nori.Scope{sc}); err != nil {
		t.Fatalf("drain step 1: %v", err)
	}

	tasks, _ := exec.Tasks.ListTasks(ctx, sc)
	if len(tasks) != 1 {
		t.Fatalf("expected 1 task, got %d", len(tasks))
	}
	tk := tasks[0]
	if tk.Status != nori.TaskNeedsInput || tk.CurrentQuestion == nil {
		t.Fatalf("expected TaskNeedsInput, got %+v", tk)
	}
	if tk.CurrentQuestion.InputType != "multi_choice" || len(tk.CurrentQuestion.OptionItems) != 2 || len(tk.CurrentQuestion.Options) != 2 {
		t.Fatalf("multi_choice question mismatch: %+v", tk.CurrentQuestion)
	}
	if tk.CurrentQuestion.OptionItems[0].Description != "Send email digest" {
		t.Fatalf("option_items description lost: %+v", tk.CurrentQuestion.OptionItems)
	}

	// Answer multi_choice via AcceptCommand with OptionIDs.
	if _, err := exec.Tasks.AcceptCommand(ctx, sc, nori.TaskCommand{
		Kind:       nori.CmdAnswer,
		TaskID:     tk.ID,
		QuestionID: tk.CurrentQuestion.ID,
		OptionIDs:  []string{"opt_email", "opt_chat"},
	}); err != nil {
		t.Fatalf("AcceptCommand(multi_choice): %v", err)
	}
	if _, err := exec.DrainUntilQuiescent(ctx, 40, exec.LeaseTTL+time.Second, []nori.Scope{sc}); err != nil {
		t.Fatalf("drain step 2: %v", err)
	}

	// Verify date question paused cleanly, then answer it.
	tk, _ = exec.Tasks.GetTask(ctx, sc, tk.ID)
	if tk.Status != nori.TaskNeedsInput || tk.CurrentQuestion == nil || tk.CurrentQuestion.InputType != "date" {
		t.Fatalf("expected date question, got %+v", tk.CurrentQuestion)
	}
	if _, err := exec.Tasks.AcceptCommand(ctx, sc, nori.TaskCommand{
		Kind:       nori.CmdAnswer,
		TaskID:     tk.ID,
		QuestionID: tk.CurrentQuestion.ID,
		Text:       "2026-12-15",
	}); err != nil {
		t.Fatalf("AcceptCommand(date): %v", err)
	}
	if _, err := exec.DrainUntilQuiescent(ctx, 40, exec.LeaseTTL+time.Second, []nori.Scope{sc}); err != nil {
		t.Fatalf("drain step 3: %v", err)
	}

	// Verify PermissionEvaluator paused send_notice with ActionDigest, Arguments, Metadata, and fired TaskPauseHook + outbox!
	tk, _ = exec.Tasks.GetTask(ctx, sc, tk.ID)
	if tk.Status != nori.TaskNeedsInput || tk.CurrentQuestion == nil {
		t.Fatalf("expected approval pause, got status=%s", tk.Status)
	}
	q := tk.CurrentQuestion
	if q.ActionDigest != "act_digest_abc123" || !strings.Contains(string(q.Arguments), "Draft Subject") || !strings.Contains(string(q.Metadata), "editable_fields") {
		t.Fatalf("approval question missing evaluator metadata: %+v", q)
	}
	pauseHook.mu.Lock()
	hookCount := len(pauseHook.events)
	pauseHook.mu.Unlock()
	if hookCount != 3 {
		t.Fatalf("TaskPauseHook invoked %d times, want 3", hookCount)
	}

	// Approve with EditedArguments (partial patch updating subject while preserving to & body!).
	if _, err := exec.Tasks.AcceptCommand(ctx, sc, nori.TaskCommand{
		Kind:            nori.CmdAnswer,
		TaskID:          tk.ID,
		QuestionID:      q.ID,
		Decision:        "approve",
		EditedArguments: json.RawMessage(`{"subject":"Final Approved Subject"}`),
	}); err != nil {
		t.Fatalf("AcceptCommand(approve+edit): %v", err)
	}
	if _, err := exec.DrainUntilQuiescent(ctx, 50, exec.LeaseTTL+time.Second, []nori.Scope{sc}); err != nil {
		t.Fatalf("drain step 4: %v", err)
	}

	ext.mu.Lock()
	gotArgs := append([]json.RawMessage(nil), ext.receivedArgs...)
	ext.mu.Unlock()
	if len(gotArgs) != 1 {
		t.Fatalf("expected send_notice invoked once, got %d", len(gotArgs))
	}
	var parsed map[string]string
	if err := json.Unmarshal(gotArgs[0], &parsed); err != nil {
		t.Fatalf("unmarshal received args: %v", err)
	}
	if parsed["to"] != "bob@example.com" || parsed["subject"] != "Final Approved Subject" || parsed["body"] != "Draft body" {
		t.Fatalf("edited arguments merge mismatch: got %+v", parsed)
	}

	// Verify ListTaskToolCalls, ListAllToolCalls, and GetToolCall all return the executed operation.
	taskOps, err := exec.Tasks.ListTaskToolCalls(ctx, sc, tk.ID)
	if err != nil || len(taskOps) != 1 {
		t.Fatalf("ListTaskToolCalls: len=%d err=%v", len(taskOps), err)
	}
	allOps, err := exec.Tasks.ListAllToolCalls(ctx, sc, 10)
	if err != nil || len(allOps) != 1 {
		t.Fatalf("ListAllToolCalls: len=%d err=%v", len(allOps), err)
	}
	gotOp, err := exec.Tasks.GetToolCall(ctx, sc, taskOps[0].IdempotencyKey)
	if err != nil || gotOp.ToolName != "send_notice" {
		t.Fatalf("GetToolCall: op=%+v err=%v", gotOp, err)
	}

	// Verify expanded PermissionRule CRUD + scoping (Effect: ask, ExpiresAt, MaxOperations, GetRule, UpdateRule).
	exp := exec.Clock.Now().Add(time.Hour)
	savedRule, err := exec.Permissions.SaveRule(ctx, sc, nori.PermissionRule{
		ToolName:      "send_notice",
		Effect:        "allow",
		Title:         "Allow notice once",
		ConnectionIDs: []string{"conn_1"},
		Recipients:    []string{"bob@example.com"},
		ResourceIDs:   []string{"res_1"},
		AutomationID:  "auto_1",
		ExpiresAt:     &exp,
		MaxOperations: 2,
	})
	if err != nil {
		t.Fatalf("SaveRule: %v", err)
	}
	if savedRule.Summary == "" || savedRule.Revision < 1 || savedRule.UpdatedAt.IsZero() {
		t.Fatalf("saved rule metadata incomplete: %+v", savedRule)
	}
	loadedRule, err := exec.Permissions.GetRule(ctx, sc, savedRule.ID)
	if err != nil || len(loadedRule.Recipients) != 1 || loadedRule.AutomationID != "auto_1" {
		t.Fatalf("GetRule mismatch: rule=%+v err=%v", loadedRule, err)
	}
	loadedRule.Effect = "ask"
	loadedRule.MaxOperations = 5
	updatedRule, err := exec.Permissions.UpdateRule(ctx, sc, loadedRule)
	if err != nil || updatedRule.Effect != "ask" || updatedRule.MaxOperations != 5 || updatedRule.Revision <= savedRule.Revision {
		t.Fatalf("UpdateRule mismatch: rule=%+v err=%v", updatedRule, err)
	}
	// Stale revision update must fail with ErrConflict.
	loadedRule.Effect = "deny"
	if _, err := exec.Permissions.UpdateRule(ctx, sc, loadedRule); !errors.Is(err, nori.ErrConflict) {
		t.Fatalf("stale UpdateRule: want ErrConflict, got %v", err)
	}
}

type simDiscoverableExt struct {
	mu    sync.Mutex
	calls int
}

func (e *simDiscoverableExt) Name() string { return "analytics_ext" }
func (e *simDiscoverableExt) Tools(_ context.Context, _ nori.Scope) ([]nori.ExtensionTool, error) {
	return []nori.ExtensionTool{
		{
			Spec: nori.ToolSpec{
				Name:        "metrics_query",
				Description: "Query metric series.",
				Parameters:  json.RawMessage(`{"type":"object","properties":{"series":{"type":"string"}}}`),
			},
			EffectClass:            nori.EffectRead,
			Capability:             "analytics",
			CapabilityTitle:        "Workspace Analytics",
			CapabilityInstructions: "Pass series name to metrics_query.",
			Discoverable:           true,
			Handler: func(_ context.Context, _ nori.ToolCallContext, args json.RawMessage) (json.RawMessage, error) {
				e.mu.Lock()
				e.calls++
				e.mu.Unlock()
				var p struct {
					Series string `json:"series"`
				}
				_ = json.Unmarshal(args, &p)
				return json.RawMessage(fmt.Sprintf(`{"series":%q,"items":[{"id":"m1","active":true},{"id":"m2","active":false}]}`, p.Series)), nil
			},
		},
		{
			Spec: nori.ToolSpec{
				Name:        "metrics_detail",
				Description: "Read detail for one metric item.",
				Parameters:  json.RawMessage(`{"type":"object","properties":{"id":{"type":"string"}}}`),
			},
			EffectClass:  nori.EffectRead,
			Capability:   "analytics",
			Discoverable: true,
			Handler: func(_ context.Context, _ nori.ToolCallContext, args json.RawMessage) (json.RawMessage, error) {
				var p struct {
					ID string `json:"id"`
				}
				_ = json.Unmarshal(args, &p)
				return json.RawMessage(fmt.Sprintf(`{"id":%q,"value":42}`, p.ID)), nil
			},
		},
	}, nil
}

type simUploadInspector struct{}

func (simUploadInspector) InspectUpload(_ context.Context, req nori.UploadInspectRequest) (nori.UploadInspectResult, error) {
	return nori.UploadInspectResult{
		UploadID:    req.UploadID,
		Answer:      "Image shows a red bicycle on a sunny street.",
		ContentType: req.Attachment.ContentType,
	}, nil
}

func (simUploadInspector) ReadUploadText(_ context.Context, req nori.UploadReadTextRequest) (nori.UploadReadTextResult, error) {
	full := "name,qty\napples,3\npears,5\n"
	off := req.Offset
	if off > len(full) {
		off = len(full)
	}
	end := off + req.Limit
	if end > len(full) {
		end = len(full)
	}
	return nori.UploadReadTextResult{
		UploadID:    req.UploadID,
		Name:        req.Attachment.Name,
		ContentType: req.Attachment.ContentType,
		Text:        full[off:end],
		Offset:      off,
		NextOffset:  end,
		TotalBytes:  len(full),
		Truncated:   end < len(full),
	}, nil
}

type simResultStore struct{}

func (simResultStore) ListResults(_ context.Context, req nori.ResultListRequest) ([]nori.ResultSummary, error) {
	return []nori.ResultSummary{{
		ID:        "res_prior_1",
		TaskID:    "task_prior_1",
		Kind:      "answer",
		Title:     "Seattle Coffee List",
		Preview:   "Victrola and Espresso Vivace",
		CreatedAt: simhooks.DefaultStartTime,
	}}, nil
}

func (simResultStore) ReadResult(_ context.Context, req nori.ResultReadRequest) (nori.ResultReadResult, error) {
	text := "Full guide: Victrola Coffee Roasters and Espresso Vivace."
	return nori.ResultReadResult{
		ResultID:   req.ResultID,
		TaskID:     "task_prior_1",
		Kind:       "answer",
		Title:      "Seattle Coffee List",
		Text:       text,
		Offset:     0,
		TotalBytes: len(text),
		Truncated:  false,
		CreatedAt:  simhooks.DefaultStartTime,
	}, nil
}

func TestSim_WaveD_AllTenInnerLoopTools(t *testing.T) {
	ctx := context.Background()
	ext := &simDiscoverableExt{}

	var (
		mu              sync.Mutex
		stepCount       int
		sawHiddenBefore bool
		sawLoadedAfter  bool
		recordedOpID    string
		foundMsgID      string
		toolResults     = make(map[string]string)
	)

	model := &waveDChunkedModel{
		handler: func(target nori.ModelTarget, req nori.ModelRequest, _ func(nori.ModelStreamDelta)) (nori.ModelResponse, error) {
			if target.Scope == nori.ScopeOuter {
				last := req.Messages[len(req.Messages)-1].Content
				if strings.Contains(last, "[input_kind=task_notification]") {
					return nori.ModelResponse{Text: "All 10 tools verified.", StopReason: "stop"}, nil
				}
				if strings.Contains(last, "[seed_msg]") {
					return nori.ModelResponse{Text: "Noted your Kyoto itinerary.", StopReason: "stop"}, nil
				}
				return nori.ModelResponse{
					Text: "Checking everything now.",
					ToolCalls: []nori.ModelToolCall{{
						ID:        "disp_10",
						Name:      "dispatch",
						Arguments: json.RawMessage(`{"title":"Ten tools test","request":"Exercise all 10 inner-loop tools"}`),
					}},
				}, nil
			}

			// Handle compose focused model call cleanly.
			if req.Metadata["subaction"] == "compose" {
				return nori.ModelResponse{
					Text:  "Synthesized draft: Kyoto + coffee + bicycle.",
					Usage: nori.ModelUsage{InputTokens: 30, OutputTokens: 15, CostUSD: 0.005, CostKnown: true},
				}, nil
			}

			mu.Lock()
			for _, m := range req.Messages {
				if m.Role == nori.RoleTool {
					toolResults[m.Name] = m.Content
					if m.Name == "metrics_query" {
						var parsed struct {
							OperationID string `json:"operation_id"`
						}
						_ = json.Unmarshal([]byte(m.Content), &parsed)
						if parsed.OperationID != "" {
							recordedOpID = parsed.OperationID
						}
					}
					if m.Name == "conversation_find" {
						var parsed struct {
							Matches []struct {
								MessageID string `json:"message_id"`
							} `json:"matches"`
						}
						_ = json.Unmarshal([]byte(m.Content), &parsed)
						if len(parsed.Matches) > 0 {
							foundMsgID = parsed.Matches[0].MessageID
						}
					}
				}
			}
			stepCount++
			curStep := stepCount
			hasMetricsTool := false
			for _, ts := range req.Tools {
				if ts.Name == "metrics_query" {
					hasMetricsTool = true
				}
			}
			if curStep == 1 {
				sawHiddenBefore = !hasMetricsTool
			}
			if curStep == 2 {
				sawLoadedAfter = hasMetricsTool
			}
			opID := recordedOpID
			msgID := foundMsgID
			mu.Unlock()

			switch curStep {
			case 1:
				// 1. capability_load + 5. conversation_find + 9. result_list
				return nori.ModelResponse{
					ToolCalls: []nori.ModelToolCall{
						{ID: "t_cap", Name: "capability_load", Arguments: json.RawMessage(`{"names":["analytics"]}`)},
						{ID: "t_cfind", Name: "conversation_find", Arguments: json.RawMessage(`{"query":"Kyoto"}`)},
						{ID: "t_rlist", Name: "result_list", Arguments: json.RawMessage(`{"query":"coffee","tag":"seattle"}`)},
					},
				}, nil
			case 2:
				// Call newly loaded metrics_query + 6. conversation_read + 10. result_read + 7. upload_inspect + 8. upload_read_text
				return nori.ModelResponse{
					ToolCalls: []nori.ModelToolCall{
						{ID: "t_mq", Name: "metrics_query", Arguments: json.RawMessage(`{"series":"latency"}`)},
						{ID: "t_cread", Name: "conversation_read", Arguments: json.RawMessage(fmt.Sprintf(`{"message_id":%q}`, msgID))},
						{ID: "t_rread", Name: "result_read", Arguments: json.RawMessage(`{"result_id":"res_prior_1"}`)},
						{ID: "t_uinspect", Name: "upload_inspect", Arguments: json.RawMessage(`{"upload_id":"upl_img_1","question":"What is in the photo?"}`)},
						{ID: "t_utext", Name: "upload_read_text", Arguments: json.RawMessage(`{"upload_id":"upl_csv_1","offset":0,"limit":100}`)},
					},
				}, nil
			case 3:
				// 3. operation_read + 4. task_history_read + 2a. compose (focused draft) + 2b. compose (script)
				script := `{"version":1,"steps":[{"id":"q","tool":"metrics_query","args":{"series":"cpu"}},{"id":"d","tool":"metrics_detail","for_each":"$q.items","as":"it","where":{"path":"$it.active","equals":true},"args":{"id":"$it.id"}}],"output":{"values":"$d[*].value|flatten"}}`
				scriptJSON, _ := json.Marshal(map[string]any{"script": script})
				return nori.ModelResponse{
					ToolCalls: []nori.ModelToolCall{
						{ID: "t_opread", Name: "operation_read", Arguments: json.RawMessage(fmt.Sprintf(`{"operation_id":%q}`, opID))},
						{ID: "t_thist", Name: "task_history_read", Arguments: json.RawMessage(`{"limit":5}`)},
						{ID: "t_comp_draft", Name: "compose", Arguments: json.RawMessage(`{"instruction":"Write a 1-line summary","context":"Kyoto coffee bicycle"}`)},
						{ID: "t_comp_script", Name: "compose", Arguments: scriptJSON},
					},
				}, nil
			default:
				return nori.ModelResponse{
					ToolCalls: []nori.ModelToolCall{{
						ID:        "t_complete",
						Name:      "complete",
						Arguments: json.RawMessage(`{"answer":"Verified all 10 inner-loop tools."}`),
					}},
				}, nil
			}
		},
	}

	exec := simhooks.NewDeterministicExecutor(simhooks.ExecutorConfig{
		Seed: 9106,
		Surface: nori.Surface{
			Identity:        "Neutral assistant.",
			ModelResolver:   model,
			Extensions:      []nori.Extension{ext},
			UploadInspector: simUploadInspector{},
			ResultStore:     simResultStore{},
		},
	})
	defer func() { _ = exec.Close() }()

	aliceScope := nori.Scope{
		NamespaceID:    "ns_waved",
		AgentID:        "nori",
		ConversationID: "conv_10tools_alice",
		ActorID:        "alice",
		Audience:       nori.AudiencePrivate,
	}
	bobScope := nori.Scope{
		NamespaceID:    "ns_waved",
		AgentID:        "nori",
		ConversationID: "conv_10tools_bob",
		ActorID:        "bob",
		Audience:       nori.AudiencePrivate,
	}

	// Seed a private message for Alice (searchable) and a private message for Bob (MUST NOT leak to Alice!).
	if _, err := exec.Conversations.ExecuteTurnSync(ctx, aliceScope, nori.AudiencePrivate, nori.Input{
		ID:        "in_alice_kyoto",
		Text:      "My Kyoto hotel confirmation is KYOTO-777 [seed_msg]",
		CreatedAt: exec.Clock.Now(),
	}, "worker_1"); err != nil {
		t.Fatalf("seed alice msg: %v", err)
	}
	if _, err := exec.Conversations.ExecuteTurnSync(ctx, bobScope, nori.AudiencePrivate, nori.Input{
		ID:        "in_bob_kyoto",
		Text:      "Bob secret Kyoto code is BOB-SECRET-999 [seed_msg]",
		CreatedAt: exec.Clock.Now(),
	}, "worker_1"); err != nil {
		t.Fatalf("seed bob msg: %v", err)
	}

	// Dispatch Alice's task with two attachments (image + CSV).
	if _, err := exec.Conversations.ExecuteTurnSync(ctx, aliceScope, nori.AudiencePrivate, nori.Input{
		ID:   "in_run_10",
		Text: "Run all 10 tools",
		Attachments: []nori.AttachmentMeta{
			{ID: "upl_img_1", Name: "bike.jpg", ContentType: "image/jpeg", SizeBytes: 1024},
			{ID: "upl_csv_1", Name: "groceries.csv", ContentType: "text/csv", SizeBytes: 25},
		},
		CreatedAt: exec.Clock.Now(),
	}, "worker_1"); err != nil {
		t.Fatalf("ExecuteTurnSync(10 tools): %v", err)
	}

	if _, err := exec.DrainUntilQuiescent(ctx, 80, exec.LeaseTTL+time.Second, []nori.Scope{aliceScope}); err != nil {
		t.Fatalf("DrainUntilQuiescent: %v", err)
	}

	mu.Lock()
	defer mu.Unlock()
	if !sawHiddenBefore {
		t.Fatalf("discoverable tool metrics_query should be hidden before capability_load")
	}
	if !sawLoadedAfter {
		t.Fatalf("discoverable tool metrics_query should be exposed after capability_load")
	}
	if !strings.Contains(toolResults["capability_load"], "Workspace Analytics") {
		t.Fatalf("capability_load result unexpected: %s", toolResults["capability_load"])
	}
	if !strings.Contains(toolResults["conversation_find"], "KYOTO-777") || strings.Contains(toolResults["conversation_find"], "BOB-SECRET-999") {
		t.Fatalf("conversation_find visibility/search mismatch: %s", toolResults["conversation_find"])
	}
	if !strings.Contains(toolResults["conversation_read"], "KYOTO-777") {
		t.Fatalf("conversation_read mismatch: %s", toolResults["conversation_read"])
	}
	if !strings.Contains(toolResults["operation_read"], `"latency"`) {
		t.Fatalf("operation_read mismatch: %s", toolResults["operation_read"])
	}
	if !strings.Contains(toolResults["task_history_read"], "Ten tools test") {
		t.Fatalf("task_history_read mismatch: %s", toolResults["task_history_read"])
	}
	if !strings.Contains(toolResults["upload_inspect"], "red bicycle") {
		t.Fatalf("upload_inspect mismatch: %s", toolResults["upload_inspect"])
	}
	if !strings.Contains(toolResults["upload_read_text"], "apples,3") {
		t.Fatalf("upload_read_text mismatch: %s", toolResults["upload_read_text"])
	}
	if !strings.Contains(toolResults["result_list"], "res_prior_1") {
		t.Fatalf("result_list mismatch: %s", toolResults["result_list"])
	}
	if !strings.Contains(toolResults["result_read"], "Espresso Vivace") {
		t.Fatalf("result_read mismatch: %s", toolResults["result_read"])
	}
	if !strings.Contains(toolResults["compose"], "42") {
		t.Fatalf("compose script output mismatch: %s", toolResults["compose"])
	}

	// Verify task became tainted (from upload/result reads) and recorded compose spend.
	tasks, _ := exec.Tasks.ListTasks(ctx, aliceScope)
	if len(tasks) != 1 || tasks[0].Status != nori.TaskCompleted {
		t.Fatalf("expected 1 completed task, got %+v", tasks)
	}
	if !tasks[0].Tainted {
		t.Fatalf("expected task tainted after upload/result reads")
	}
	if tasks[0].SpentUSD < 0.005 {
		t.Fatalf("expected compose model cost accounted in SpentUSD, got %.6f", tasks[0].SpentUSD)
	}
}
