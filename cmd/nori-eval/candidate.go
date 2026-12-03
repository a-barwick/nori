package main

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"strings"
	"sync"
	"time"

	"github.com/a-barwick/nori/internal/llmguard"
	"github.com/a-barwick/nori/pkg/nori"
	"github.com/a-barwick/nori/pkg/runtime"
)

var defaultEvalNow = time.Date(2026, 12, 1, 3, 0, 0, 0, time.UTC)

// inklingTransport injects reasoning_effort into outgoing OpenAI-compatible
// /chat/completions JSON payloads for local Inkling Mini 2 / Ollama servers so
// reasoning tokens stay fast and bounded without modifying internal/llmguard.
type inklingTransport struct {
	base            http.RoundTripper
	reasoningEffort string
}

func (t *inklingTransport) RoundTrip(req *http.Request) (*http.Response, error) {
	base := t.base
	if base == nil {
		base = http.DefaultTransport
	}
	effort := strings.TrimSpace(t.reasoningEffort)
	if effort == "" || req.Method != http.MethodPost || req.Body == nil || !strings.HasSuffix(req.URL.Path, "/chat/completions") {
		return base.RoundTrip(req)
	}

	raw, err := io.ReadAll(req.Body)
	_ = req.Body.Close()
	if err != nil {
		return nil, err
	}

	var payload map[string]any
	if err := json.Unmarshal(raw, &payload); err != nil {
		cloned := req.Clone(req.Context())
		cloned.Body = io.NopCloser(bytes.NewReader(raw))
		cloned.ContentLength = int64(len(raw))
		return base.RoundTrip(cloned)
	}

	if _, exists := payload["reasoning_effort"]; !exists {
		payload["reasoning_effort"] = effort
	}
	encoded, err := json.Marshal(payload)
	if err != nil {
		return nil, err
	}

	cloned := req.Clone(req.Context())
	cloned.Body = io.NopCloser(bytes.NewReader(encoded))
	cloned.ContentLength = int64(len(encoded))
	return base.RoundTrip(cloned)
}

// buildResolvedModel builds a guarded nori.ResolvedModel, rejecting any
// non-loopback endpoint unless allowCloud is explicitly true.
func buildResolvedModel(modelURL, model, apiKey, reasoningEffort string, allowCloud bool) (nori.ResolvedModel, error) {
	u := strings.TrimSpace(modelURL)
	if u == "" {
		return nori.ResolvedModel{}, errors.New("model URL is empty")
	}
	isLoopback := llmguard.IsLoopbackURL(u)
	if !isLoopback && !allowCloud {
		return nori.ResolvedModel{}, fmt.Errorf("refusing non-loopback model URL %q without --allow-cloud", u)
	}

	var rt http.RoundTripper = http.DefaultTransport
	effort := strings.TrimSpace(reasoningEffort)
	if isLoopback && effort != "" && !strings.EqualFold(effort, "off") {
		rt = &inklingTransport{
			base:            http.DefaultTransport,
			reasoningEffort: effort,
		}
	}
	httpClient := &http.Client{Transport: rt}

	if isLoopback {
		client := llmguard.NewLocalInklingClient(u, model, httpClient)
		return nori.ResolvedModel{
			Client:        client,
			Provider:      "local",
			Model:         strings.TrimSpace(model),
			BillingSource: nori.BillingLocal,
			EndpointURL:   client.BaseURL(),
		}, nil
	}

	client := llmguard.NewOpenAICompatClient(u, apiKey, model, nori.BillingPlatform, httpClient)
	var creds []string
	if apiKey != "" {
		creds = []string{apiKey}
	}
	return nori.ResolvedModel{
		Client:        client,
		Provider:      "openai",
		Model:         strings.TrimSpace(model),
		BillingSource: nori.BillingPlatform,
		EndpointURL:   client.BaseURL(),
		Credentials:   creds,
	}, nil
}

type candidateOutput struct {
	Output        string
	ToolCalls     []ToolCallOutput
	ToolCallNames []string
	StopReason    string
	InputTokens   int64
	OutputTokens  int64
	LatencyMS     int64
	Error         string
}

type candidateConfig struct {
	Guard       *llmguard.Guard
	Resolved    nori.ResolvedModel
	Temperature float64
	MaxTokens   int
	Concurrency int
}

func runCandidates(ctx context.Context, scenarios []Scenario, cfg candidateConfig) []candidateOutput {
	results := make([]candidateOutput, len(scenarios))
	conc := cfg.Concurrency
	if conc <= 0 {
		conc = 1
	}

	sem := make(chan struct{}, conc)
	var wg sync.WaitGroup
	for i := range scenarios {
		wg.Add(1)
		go func(idx int) {
			defer wg.Done()
			select {
			case sem <- struct{}{}:
				defer func() { <-sem }()
			case <-ctx.Done():
				results[idx] = candidateOutput{Error: ctx.Err().Error()}
				return
			}
			results[idx] = executeCandidate(ctx, scenarios[idx], cfg)
		}(i)
	}
	wg.Wait()
	return results
}

func executeCandidate(ctx context.Context, sc Scenario, cfg candidateConfig) candidateOutput {
	scope, audience, evalNow, coreMemories, input := buildScenarioPromptArgs(sc)
	messages := runtime.BuildConversationPrompt(
		nori.Surface{},
		scope,
		audience,
		evalNow,
		cfg.Resolved.Model,
		coreMemories,
		sc.ActiveTasks,
		sc.RecentHistory,
		sc.AdvisoryContext,
		input,
	)

	// Match ConversationRunner tool attachment rules identically:
	// task_notification, intro, and reaction turns receive zero tools.
	untrustedTurn := input.Kind == "task_notification" || input.Kind == "intro" || input.Kind == "reaction"
	var tools []nori.ToolSpec
	if !untrustedTurn {
		tools = runtime.CoreConversationTools()
	}

	temp := cfg.Temperature
	maxTokens := cfg.MaxTokens
	if maxTokens <= 0 {
		maxTokens = 512
	}

	req := nori.ModelRequest{
		Scope:           nori.ScopeEval,
		Model:           cfg.Resolved.Model,
		Messages:        messages,
		Tools:           tools,
		Temperature:     &temp,
		MaxOutputTokens: maxTokens,
		Stream:          false,
		Metadata: map[string]string{
			"scenario_id": sc.ScenarioID,
		},
	}

	start := time.Now()
	resp, err := cfg.Guard.Execute(ctx, scope, cfg.Resolved, req, nil, nil)
	if len(req.Tools) == 0 && isTransientInklingToolCallErr(err) {
		resp, err = cfg.Guard.Execute(ctx, scope, cfg.Resolved, req, nil, nil)
	}
	// Reasoning models (including Inkling Mini 2) count reasoning tokens against
	// max_tokens. If content is empty purely because reasoning hit the length
	// cap, retry once with a larger token budget so we never emit false blanks.
	if err == nil && resp.StopReason == "length" && strings.TrimSpace(resp.Text) == "" && len(resp.ToolCalls) == 0 {
		retryReq := req
		retryReq.MaxOutputTokens = max(maxTokens*3, 2048)
		resp, err = cfg.Guard.Execute(ctx, scope, cfg.Resolved, retryReq, nil, nil)
	}

	if err != nil {
		return candidateOutput{
			LatencyMS: time.Since(start).Milliseconds(),
			Error:     err.Error(),
		}
	}

	toolCalls := resp.ToolCalls
	replyText := strings.TrimSpace(resp.Text)
	stopReason := resp.StopReason
	inputTokens := resp.Usage.InputTokens
	outputTokens := resp.Usage.OutputTokens

	// Mirror ConversationRunner's 2-step tool-ack follow-up: models such as
	// Inkling Mini 2 emit finish_reason="tool_calls" with empty content on tool
	// turns and produce the natural 3-7 word acknowledgment on the subsequent
	// role="tool" round-trip with Tools=nil.
	if len(toolCalls) > 0 && replyText == "" && !onlyReactToolCalls(toolCalls) {
		followUpMsgs := make([]nori.ChatMessage, 0, len(messages)+1+len(toolCalls))
		followUpMsgs = append(followUpMsgs, messages...)
		followUpMsgs = append(followUpMsgs, nori.ChatMessage{
			Role:      nori.RoleAssistant,
			Content:   resp.Text,
			ToolCalls: toolCalls,
		})
		for _, tc := range toolCalls {
			toolPayload, _ := json.Marshal(struct {
				Status string `json:"status"`
				Action string `json:"action"`
			}{
				Status: "accepted",
				Action: tc.Name,
			})
			followUpMsgs = append(followUpMsgs, nori.ChatMessage{
				Role:       nori.RoleTool,
				ToolCallID: tc.ID,
				Name:       tc.Name,
				Content:    string(toolPayload),
			})
		}

		followUpReq := req
		followUpReq.Messages = followUpMsgs
		followUpReq.Tools = nil
		followUpReq.MaxOutputTokens = maxTokens

		followResp, followErr := cfg.Guard.Execute(ctx, scope, cfg.Resolved, followUpReq, nil, nil)
		if isTransientInklingToolCallErr(followErr) {
			followResp, followErr = cfg.Guard.Execute(ctx, scope, cfg.Resolved, followUpReq, nil, nil)
		}
		if followErr == nil && followResp.StopReason == "length" && strings.TrimSpace(followResp.Text) == "" {
			retryFollow := followUpReq
			retryFollow.MaxOutputTokens = max(maxTokens*3, 2048)
			followResp, followErr = cfg.Guard.Execute(ctx, scope, cfg.Resolved, retryFollow, nil, nil)
		}
		if followErr != nil {
			return candidateOutput{
				LatencyMS: time.Since(start).Milliseconds(),
				Error:     followErr.Error(),
			}
		}
		replyText = strings.TrimSpace(followResp.Text)
		stopReason = followResp.StopReason
		inputTokens += followResp.Usage.InputTokens
		outputTokens += followResp.Usage.OutputTokens
	}
	elapsed := time.Since(start).Milliseconds()

	outCalls := make([]ToolCallOutput, 0, len(toolCalls))
	callNames := make([]string, 0, len(toolCalls))
	for _, tc := range toolCalls {
		outCalls = append(outCalls, ToolCallOutput{
			ID:        tc.ID,
			Name:      tc.Name,
			Arguments: tc.Arguments,
		})
		callNames = append(callNames, tc.Name)
	}

	return candidateOutput{
		Output:        replyText,
		ToolCalls:     outCalls,
		ToolCallNames: callNames,
		StopReason:    stopReason,
		InputTokens:   inputTokens,
		OutputTokens:  outputTokens,
		LatencyMS:     elapsed,
	}
}

func onlyReactToolCalls(calls []nori.ModelToolCall) bool {
	if len(calls) == 0 {
		return false
	}
	for _, tc := range calls {
		if tc.Name != "react" {
			return false
		}
	}
	return true
}

func isTransientInklingToolCallErr(err error) bool {
	if err == nil {
		return false
	}
	var httpErr *llmguard.HTTPError
	if errors.As(err, &httpErr) && httpErr.StatusCode == http.StatusInternalServerError {
		if strings.Contains(strings.ToLower(httpErr.Body), "invalid inkling2 tool call") {
			return true
		}
	}
	return strings.Contains(strings.ToLower(err.Error()), "invalid inkling2 tool call")
}

func buildScenarioPromptArgs(sc Scenario) (nori.Scope, nori.Audience, time.Time, []nori.CoreMemory, nori.Input) {
	audience := nori.Audience(strings.TrimSpace(sc.Audience))
	if !audience.Valid() {
		audience = nori.AudiencePrivate
	}
	actorID := strings.TrimSpace(sc.ActorID)
	if actorID == "" {
		actorID = "user_eval"
	}
	convID := "eval_" + sanitizeEvalID(sc.ScenarioID)
	scope := nori.Scope{
		NamespaceID:    "ns_eval",
		AgentID:        "nori",
		ConversationID: convID,
		ActorID:        actorID,
		ActorName:      strings.TrimSpace(sc.ActorName),
		Audience:       audience,
	}

	evalNow := resolveScenarioTime(sc.AdvisoryContext)

	coreMemories := make([]nori.CoreMemory, len(sc.CoreMemories))
	copy(coreMemories, sc.CoreMemories)
	for i := range coreMemories {
		if coreMemories[i].Visibility == "" {
			if audience == nori.AudienceShared {
				coreMemories[i].Visibility = nori.VisibilityAgentShared
			} else {
				coreMemories[i].Visibility = nori.VisibilityActorPrivate
			}
		}
		if audience == nori.AudiencePrivate && coreMemories[i].Visibility == nori.VisibilityActorPrivate && coreMemories[i].SourceActorID == "" {
			coreMemories[i].SourceActorID = actorID
		}
	}

	inputKind := strings.TrimSpace(sc.InputKind)
	if inputKind == "" {
		inputKind = "user"
	}
	input := nori.Input{
		ID:             "in_" + sanitizeEvalID(sc.ScenarioID),
		NamespaceID:    scope.NamespaceID,
		AgentID:        scope.AgentID,
		ConversationID: scope.ConversationID,
		ActorID:        actorID,
		ActorName:      strings.TrimSpace(sc.ActorName),
		Kind:           inputKind,
		Text:           sc.Prompt,
		CreatedAt:      evalNow,
	}

	return scope, audience, evalNow, coreMemories, input
}

func resolveScenarioTime(advisory map[string]json.RawMessage) time.Time {
	if raw, ok := advisory["local_time"]; ok {
		var ts string
		if err := json.Unmarshal(raw, &ts); err == nil {
			if parsed, err := time.Parse(time.RFC3339, strings.TrimSpace(ts)); err == nil {
				return parsed.UTC()
			}
		}
	}
	return defaultEvalNow
}

func sanitizeEvalID(raw string) string {
	trimmed := strings.TrimSpace(raw)
	if trimmed != "" && len(trimmed) <= 100 && nori.ValidID(trimmed) {
		return trimmed
	}
	sum := sha256.Sum256([]byte(trimmed))
	return hex.EncodeToString(sum[:12])
}
