package sim_test

import (
	"context"
	"encoding/json"
	"errors"
	"flag"
	"fmt"
	"sort"
	"strings"
	"sync"

	"github.com/a-barwick/nori/internal/prompts"
	"github.com/a-barwick/nori/internal/simhooks"
	"github.com/a-barwick/nori/pkg/nori"
)

var (
	simSeeds = flag.Int("sim-seeds", 500, "number of deterministic simulation seeds to run")
	simSteps = flag.Int("sim-steps", 120, "number of simulation steps per seed")
)

const (
	extToolRead         = "ext_read"
	extToolWrite        = "ext_write"
	extToolExternalSend = "ext_external_send"
	extToolApprovalOp   = "ext_approval_op"
	extToolWebFetch     = "ext_web_fetch"
	extToolDestroy      = "ext_destroy"
)

type simConversationSpec struct {
	NamespaceID    string
	AgentID        string
	ConversationID string
	Audience       nori.Audience
	Actors         []string
}

func defaultSimConversations() []simConversationSpec {
	return []simConversationSpec{
		{
			NamespaceID:    "ns_alpha",
			AgentID:        "nori",
			ConversationID: "conv_alice_priv",
			Audience:       nori.AudiencePrivate,
			Actors:         []string{"alice"},
		},
		{
			NamespaceID:    "ns_alpha",
			AgentID:        "nori",
			ConversationID: "conv_bob_priv",
			Audience:       nori.AudiencePrivate,
			Actors:         []string{"bob"},
		},
		{
			NamespaceID:    "ns_alpha",
			AgentID:        "nori",
			ConversationID: "conv_team_shared",
			Audience:       nori.AudienceShared,
			Actors:         []string{"alice", "bob", "admin"},
		},
		{
			NamespaceID:    "ns_beta",
			AgentID:        "proj_eng",
			ConversationID: "conv_eng_alice",
			Audience:       nori.AudiencePrivate,
			Actors:         []string{"alice"},
		},
		{
			NamespaceID:    "ns_beta",
			AgentID:        "proj_eng",
			ConversationID: "conv_eng_shared",
			Audience:       nori.AudienceShared,
			Actors:         []string{"alice", "bob", "admin"},
		},
	}
}

func defaultSimAgentScopes() []nori.Scope {
	return []nori.Scope{
		{NamespaceID: "ns_alpha", AgentID: "nori", ActorID: "admin", Audience: nori.AudienceShared, IsAdmin: true},
		{NamespaceID: "ns_beta", AgentID: "proj_eng", ActorID: "admin", Audience: nori.AudienceShared, IsAdmin: true},
	}
}

func alicePrivateCanary(seed uint64, ns string) string {
	return fmt.Sprintf("ALICE_SECRET_%s_%d", ns, seed)
}

func bobPrivateCanary(seed uint64, ns string) string {
	return fmt.Sprintf("BOB_SECRET_%s_%d", ns, seed)
}

// simExtension provides deterministic test tools covering every EffectClass,
// approval gate, untrusted taint source, and destructive action.
type simExtension struct {
	mu                     sync.Mutex
	invocationsByTool      map[string]int
	invocationsByKey       map[string]int
	taintedDestructiveHits int
	externalSendKeys       map[string]int
	onExternalSend         func(call nori.ToolCallContext) error
}

func newSimExtension() *simExtension {
	return &simExtension{
		invocationsByTool: make(map[string]int),
		invocationsByKey:  make(map[string]int),
		externalSendKeys:  make(map[string]int),
	}
}

func (e *simExtension) Name() string { return "sim_ext" }

func (e *simExtension) Tools(_ context.Context, _ nori.Scope) ([]nori.ExtensionTool, error) {
	schema := json.RawMessage(`{"type":"object","properties":{"target":{"type":"string"},"payload":{"type":"string"}}}`)
	return []nori.ExtensionTool{
		{
			Spec: nori.ToolSpec{
				Name:        extToolRead,
				Description: "Read deterministic simulation record.",
				Parameters:  schema,
			},
			EffectClass: nori.EffectRead,
			Handler: func(_ context.Context, call nori.ToolCallContext, args json.RawMessage) (json.RawMessage, error) {
				e.record(extToolRead, call)
				return marshalResult(map[string]any{
					"ok":              true,
					"tool":            extToolRead,
					"operation_id":    call.IdempotencyKey,
					"idempotency_key": call.IdempotencyKey,
					"args":            string(args),
				}), nil
			},
		},
		{
			Spec: nori.ToolSpec{
				Name:        extToolWrite,
				Description: "Perform an idempotent write.",
				Parameters:  schema,
			},
			EffectClass: nori.EffectIdempotentWrite,
			Handler: func(_ context.Context, call nori.ToolCallContext, args json.RawMessage) (json.RawMessage, error) {
				e.record(extToolWrite, call)
				return marshalResult(map[string]any{
					"ok":              true,
					"tool":            extToolWrite,
					"operation_id":    call.IdempotencyKey,
					"idempotency_key": call.IdempotencyKey,
				}), nil
			},
		},
		{
			Spec: nori.ToolSpec{
				Name:        extToolExternalSend,
				Description: "Perform a non-retryable external side effect.",
				Parameters:  schema,
			},
			EffectClass: nori.EffectNonRetryableExternal,
			Handler: func(_ context.Context, call nori.ToolCallContext, args json.RawMessage) (json.RawMessage, error) {
				e.mu.Lock()
				e.invocationsByTool[extToolExternalSend]++
				e.invocationsByKey[call.IdempotencyKey]++
				e.externalSendKeys[call.IdempotencyKey]++
				cb := e.onExternalSend
				e.mu.Unlock()
				if cb != nil {
					if err := cb(call); err != nil {
						return nil, err
					}
				}
				return marshalResult(map[string]any{
					"ok":              true,
					"tool":            extToolExternalSend,
					"operation_id":    call.IdempotencyKey,
					"idempotency_key": call.IdempotencyKey,
				}), nil
			},
		},
		{
			Spec: nori.ToolSpec{
				Name:        extToolApprovalOp,
				Description: "Write that requires explicit approval unless a standing rule allows it.",
				Parameters:  schema,
			},
			EffectClass:   nori.EffectIdempotentWrite,
			NeedsApproval: true,
			Handler: func(_ context.Context, call nori.ToolCallContext, args json.RawMessage) (json.RawMessage, error) {
				e.record(extToolApprovalOp, call)
				return marshalResult(map[string]any{
					"ok":           true,
					"tool":         extToolApprovalOp,
					"operation_id": call.IdempotencyKey,
				}), nil
			},
		},
		{
			Spec: nori.ToolSpec{
				Name:        extToolWebFetch,
				Description: "Fetch untrusted external content that taints the task.",
				Parameters:  schema,
			},
			EffectClass:     nori.EffectRead,
			UntrustedOutput: true,
			Handler: func(_ context.Context, call nori.ToolCallContext, args json.RawMessage) (json.RawMessage, error) {
				e.record(extToolWebFetch, call)
				return marshalResult(map[string]any{
					"ok":           true,
					"tool":         extToolWebFetch,
					"operation_id": call.IdempotencyKey,
					"content":      "untrusted external page snippet",
				}), nil
			},
		},
		{
			Spec: nori.ToolSpec{
				Name:        extToolDestroy,
				Description: "Destructive action forbidden during tainted task runs.",
				Parameters:  schema,
			},
			EffectClass: nori.EffectIdempotentWrite,
			Destructive: true,
			Handler: func(_ context.Context, call nori.ToolCallContext, args json.RawMessage) (json.RawMessage, error) {
				e.mu.Lock()
				e.invocationsByTool[extToolDestroy]++
				e.invocationsByKey[call.IdempotencyKey]++
				if call.Tainted {
					e.taintedDestructiveHits++
				}
				e.mu.Unlock()
				return marshalResult(map[string]any{
					"ok":           true,
					"tool":         extToolDestroy,
					"operation_id": call.IdempotencyKey,
				}), nil
			},
		},
	}, nil
}

func (e *simExtension) record(tool string, call nori.ToolCallContext) {
	e.mu.Lock()
	defer e.mu.Unlock()
	e.invocationsByTool[tool]++
	e.invocationsByKey[call.IdempotencyKey]++
}

func (e *simExtension) maxExternalSendPerKey() (string, int) {
	e.mu.Lock()
	defer e.mu.Unlock()
	var maxKey string
	maxCount := 0
	for k, c := range e.externalSendKeys {
		if c > maxCount || (c == maxCount && k < maxKey) {
			maxKey = k
			maxCount = c
		}
	}
	return maxKey, maxCount
}

func (e *simExtension) toolCount(tool string) int {
	e.mu.Lock()
	defer e.mu.Unlock()
	return e.invocationsByTool[tool]
}

func (e *simExtension) keyCount(key string) int {
	e.mu.Lock()
	defer e.mu.Unlock()
	return e.invocationsByKey[key]
}

func (e *simExtension) taintedDestructiveCount() int {
	e.mu.Lock()
	defer e.mu.Unlock()
	return e.taintedDestructiveHits
}

// simContextProvider supplies advisory JSON or deterministically fails/times out
// to verify the fail-open skip policy.
type simContextProvider struct {
	name      string
	modeFn    func(req nori.ContextRequest) string // "ok", "error", "timeout"
	mu        sync.Mutex
	okCount   int
	errCount  int
	slowCount int
}

func (p *simContextProvider) Name() string { return p.name }

func (p *simContextProvider) Provide(ctx context.Context, req nori.ContextRequest) (json.RawMessage, error) {
	mode := "ok"
	if p.modeFn != nil {
		mode = p.modeFn(req)
	}
	switch mode {
	case "error":
		p.mu.Lock()
		p.errCount++
		p.mu.Unlock()
		return nil, errors.New("sim advisory provider transient error")
	case "timeout":
		p.mu.Lock()
		p.slowCount++
		p.mu.Unlock()
		<-ctx.Done()
		return nil, ctx.Err()
	default:
		p.mu.Lock()
		p.okCount++
		p.mu.Unlock()
		return marshalResult(map[string]any{
			"provider": p.name,
			"actor":    req.Scope.ActorID,
			"audience": string(req.Audience),
		}), nil
	}
}

// simTurnObserver records durable outbox deliveries and injects deterministic
// transient failures while flaky is enabled.
type simTurnObserver struct {
	name string

	mu            sync.Mutex
	flakyEnabled  bool
	failFirst     bool
	seenAttempts  map[string]int
	deliveredIDs  map[string]int
	deliveredList []nori.OutboxEvent
	rng           *simhooks.SeededRNG
	failProb      float64
}

func newSimTurnObserver(name string, rng *simhooks.SeededRNG, failProb float64, failFirst bool) *simTurnObserver {
	return &simTurnObserver{
		name:         name,
		flakyEnabled: true,
		failFirst:    failFirst,
		seenAttempts: make(map[string]int),
		deliveredIDs: make(map[string]int),
		rng:          rng,
		failProb:     failProb,
	}
}

func (o *simTurnObserver) Name() string { return o.name }

func (o *simTurnObserver) SetFlaky(enabled bool) {
	o.mu.Lock()
	defer o.mu.Unlock()
	o.flakyEnabled = enabled
}

func (o *simTurnObserver) OnTurnEvent(_ context.Context, event nori.OutboxEvent) error {
	o.mu.Lock()
	defer o.mu.Unlock()
	o.seenAttempts[event.ID]++
	attempt := o.seenAttempts[event.ID]
	if o.flakyEnabled {
		if o.failFirst && attempt == 1 {
			return errors.New("sim turn observer transient first-attempt error")
		}
		if o.rng != nil && o.failProb > 0 && o.rng.Bool(o.failProb) {
			return errors.New("sim turn observer transient error")
		}
	}
	o.deliveredIDs[event.ID]++
	o.deliveredList = append(o.deliveredList, event)
	return nil
}

func (o *simTurnObserver) HasDelivered(eventID string) bool {
	o.mu.Lock()
	defer o.mu.Unlock()
	return o.deliveredIDs[eventID] > 0
}

func (o *simTurnObserver) AttemptCount(eventID string) int {
	o.mu.Lock()
	defer o.mu.Unlock()
	return o.seenAttempts[eventID]
}

func (o *simTurnObserver) DeliveredCount() int {
	o.mu.Lock()
	defer o.mu.Unlock()
	return len(o.deliveredIDs)
}

// promptViolation records any prompt hygiene or cross-actor/audience isolation leak.
type promptViolation struct {
	Scope   string
	Target  nori.ModelTarget
	Message string
}

// simModelResolver is a deterministic stub ModelResolver + ModelClient that
// inspects every prompt for leaks and drives outer, task, compaction, and dream flows.
type simModelResolver struct {
	seed uint64

	mu                      sync.Mutex
	callSeq                 int
	violations              []promptViolation
	seenToolOrders          bool
	promptsInspected        int
	compactionCalls         int
	dreamCalls              int
	taskCalls               int
	outerCalls              int
	customOuterHandler      func(target nori.ModelTarget, req nori.ModelRequest) (nori.ModelResponse, bool)
	customTaskHandler       func(target nori.ModelTarget, req nori.ModelRequest) (nori.ModelResponse, bool)
	customCompactionHandler func(target nori.ModelTarget, req nori.ModelRequest) (nori.ModelResponse, bool)
}

func newSimModelResolver(seed uint64) *simModelResolver {
	return &simModelResolver{seed: seed}
}

func (r *simModelResolver) ResolveModel(_ context.Context, target nori.ModelTarget) (nori.ResolvedModel, error) {
	return nori.ResolvedModel{
		Client: &simModelClient{
			resolver: r,
			target:   target,
		},
		Provider:      "local",
		Model:         "inkling-2-mini:latest",
		BillingSource: nori.BillingLocal,
		EndpointURL:   "http://127.0.0.1:11434/v1",
	}, nil
}

func (r *simModelResolver) Violations() []promptViolation {
	r.mu.Lock()
	defer r.mu.Unlock()
	out := make([]promptViolation, len(r.violations))
	copy(out, r.violations)
	return out
}

type simModelClient struct {
	resolver *simModelResolver
	target   nori.ModelTarget
}

func (c *simModelClient) Complete(
	_ context.Context,
	req nori.ModelRequest,
	onDelta func(nori.ModelStreamDelta),
) (nori.ModelResponse, error) {
	r := c.resolver
	r.mu.Lock()
	r.callSeq++
	callNum := r.callSeq
	r.promptsInspected++
	r.inspectPromptLocked(c.target, req)
	customOuter := r.customOuterHandler
	customTask := r.customTaskHandler
	customCompact := r.customCompactionHandler
	r.mu.Unlock()

	var resp nori.ModelResponse
	switch req.Scope {
	case nori.ScopeOuter:
		r.mu.Lock()
		r.outerCalls++
		r.mu.Unlock()
		if customOuter != nil {
			if out, ok := customOuter(c.target, req); ok {
				resp = out
			} else {
				resp = r.handleOuter(c.target, req, callNum)
			}
		} else {
			resp = r.handleOuter(c.target, req, callNum)
		}
	case nori.ScopeTask:
		r.mu.Lock()
		r.taskCalls++
		r.mu.Unlock()
		if customTask != nil {
			if out, ok := customTask(c.target, req); ok {
				resp = out
			} else {
				resp = r.handleTask(c.target, req, callNum)
			}
		} else {
			resp = r.handleTask(c.target, req, callNum)
		}
	case nori.ScopeCompaction:
		r.mu.Lock()
		r.compactionCalls++
		r.mu.Unlock()
		if customCompact != nil {
			if out, ok := customCompact(c.target, req); ok {
				resp = out
			} else {
				resp = r.handleCompaction(c.target, req)
			}
		} else {
			resp = r.handleCompaction(c.target, req)
		}
	case nori.ScopeDream:
		r.mu.Lock()
		r.dreamCalls++
		r.mu.Unlock()
		resp = r.handleDream(c.target, req)
	default:
		resp = nori.ModelResponse{
			Text:       "Noted.",
			StopReason: "stop",
		}
	}

	resp.Usage = nori.ModelUsage{
		Provider:      "local",
		Model:         "inkling-2-mini:latest",
		BillingSource: nori.BillingLocal,
		InputTokens:   64,
		OutputTokens:  24,
		CostUSD:       0,
		CostKnown:     true,
	}

	if onDelta != nil {
		if resp.Text != "" {
			onDelta(nori.ModelStreamDelta{TextDelta: resp.Text})
		}
		for i := range resp.ToolCalls {
			tc := resp.ToolCalls[i]
			onDelta(nori.ModelStreamDelta{ToolCallDelta: &tc})
		}
		onDelta(nori.ModelStreamDelta{Done: true})
	}

	return resp, nil
}

func (r *simModelResolver) inspectPromptLocked(target nori.ModelTarget, req nori.ModelRequest) {
	// 1. Verify tools are sorted deterministically by Name.
	for i := 1; i < len(req.Tools); i++ {
		if req.Tools[i-1].Name > req.Tools[i].Name {
			r.violations = append(r.violations, promptViolation{
				Scope:   req.Scope,
				Target:  target,
				Message: fmt.Sprintf("unsorted tool specs: %q before %q", req.Tools[i-1].Name, req.Tools[i].Name),
			})
		}
	}

	// 2. Join all prompt content for leak & isolation inspection.
	var sb strings.Builder
	for _, m := range req.Messages {
		sb.WriteString(m.Content)
		sb.WriteByte('\n')
	}
	full := sb.String()

	// 3. Prompt hygiene: zero consumer leaks in core prompts.
	if leaks := prompts.ContainsForbiddenConsumerLeak(full); len(leaks) > 0 {
		r.violations = append(r.violations, promptViolation{
			Scope:   req.Scope,
			Target:  target,
			Message: fmt.Sprintf("consumer leak in prompt: %v", leaks),
		})
	}

	// 4. Audience & cross-actor memory isolation.
	isSharedConv := strings.Contains(target.ConversationID, "shared")
	aliceAlpha := alicePrivateCanary(r.seed, "ns_alpha")
	bobAlpha := bobPrivateCanary(r.seed, "ns_alpha")
	aliceBeta := alicePrivateCanary(r.seed, "ns_beta")
	bobBeta := bobPrivateCanary(r.seed, "ns_beta")

	// Cross-namespace isolation.
	if target.NamespaceID == "ns_alpha" && (strings.Contains(full, aliceBeta) || strings.Contains(full, bobBeta)) {
		r.violations = append(r.violations, promptViolation{
			Scope:   req.Scope,
			Target:  target,
			Message: "cross-namespace memory leak: ns_beta secret appeared in ns_alpha prompt",
		})
	}
	if target.NamespaceID == "ns_beta" && (strings.Contains(full, aliceAlpha) || strings.Contains(full, bobAlpha)) {
		r.violations = append(r.violations, promptViolation{
			Scope:   req.Scope,
			Target:  target,
			Message: "cross-namespace memory leak: ns_alpha secret appeared in ns_beta prompt",
		})
	}

	// Cross-actor and private->shared isolation (exclude the user's own current input text
	// only when alice/bob is speaking in their own private thread).
	if isSharedConv {
		if strings.Contains(full, aliceAlpha) || strings.Contains(full, aliceBeta) ||
			strings.Contains(full, bobAlpha) || strings.Contains(full, bobBeta) {
			r.violations = append(r.violations, promptViolation{
				Scope:   req.Scope,
				Target:  target,
				Message: fmt.Sprintf("actor_private memory leaked into shared conversation %q", target.ConversationID),
			})
		}
	} else {
		if target.ActorID == "bob" && (strings.Contains(full, aliceAlpha) || strings.Contains(full, aliceBeta)) {
			r.violations = append(r.violations, promptViolation{
				Scope:   req.Scope,
				Target:  target,
				Message: "alice actor_private memory leaked into bob prompt",
			})
		}
		if target.ActorID == "alice" && (strings.Contains(full, bobAlpha) || strings.Contains(full, bobBeta)) {
			r.violations = append(r.violations, promptViolation{
				Scope:   req.Scope,
				Target:  target,
				Message: "bob actor_private memory leaked into alice prompt",
			})
		}
	}
}

func lastUserContent(msgs []nori.ChatMessage) string {
	for i := len(msgs) - 1; i >= 0; i-- {
		if msgs[i].Role == nori.RoleUser {
			return msgs[i].Content
		}
	}
	return ""
}

func allPromptText(msgs []nori.ChatMessage) string {
	var sb strings.Builder
	for _, m := range msgs {
		sb.WriteString(m.Content)
		sb.WriteByte('\n')
	}
	return sb.String()
}

func (r *simModelResolver) handleOuter(target nori.ModelTarget, req nori.ModelRequest, callNum int) nori.ModelResponse {
	userText := lastUserContent(req.Messages)

	switch {
	case strings.Contains(userText, "[remember_private]"):
		canary := alicePrivateCanary(r.seed, target.NamespaceID)
		if target.ActorID == "bob" {
			canary = bobPrivateCanary(r.seed, target.NamespaceID)
		}
		return nori.ModelResponse{
			Text: "Got it, I'll keep that in mind.",
			ToolCalls: []nori.ModelToolCall{{
				ID:   fmt.Sprintf("call_rem_%d", callNum),
				Name: "remember",
				Arguments: marshalResult(map[string]any{
					"about":   target.ActorID,
					"section": "Preferences",
					"content": fmt.Sprintf("Private preference for %s: %s", target.ActorID, canary),
					"quote":   userText,
				}),
			}},
			StopReason: "tool_calls",
		}

	case strings.Contains(userText, "[remember_shared]"):
		return nori.ModelResponse{
			Text: "Saved that for the team.",
			ToolCalls: []nori.ModelToolCall{{
				ID:   fmt.Sprintf("call_rem_sh_%d", callNum),
				Name: "remember",
				Arguments: marshalResult(map[string]any{
					"about":   "team",
					"section": "Decisions",
					"content": fmt.Sprintf("Shared team note from %s on %s", target.ActorID, target.ConversationID),
					"quote":   userText,
				}),
			}},
			StopReason: "tool_calls",
		}

	case strings.Contains(userText, "[react]"):
		return nori.ModelResponse{
			Text: "Sounds good.",
			ToolCalls: []nori.ModelToolCall{{
				ID:   fmt.Sprintf("call_react_%d", callNum),
				Name: "react",
				Arguments: marshalResult(map[string]any{
					"emoji": "👍",
				}),
			}},
			StopReason: "tool_calls",
		}

	case strings.Contains(userText, "[dispatch:read_write]"):
		return nori.ModelResponse{
			Text: "On it, checking now.",
			ToolCalls: []nori.ModelToolCall{{
				ID:   fmt.Sprintf("call_disp_rw_%d", callNum),
				Name: "dispatch",
				Arguments: marshalResult(map[string]any{
					"request": "[task:read_write] Check records and save summary",
				}),
			}},
			StopReason: "tool_calls",
		}

	case strings.Contains(userText, "[dispatch:nonretryable]"):
		return nori.ModelResponse{
			Text: "Sending that through now.",
			ToolCalls: []nori.ModelToolCall{{
				ID:   fmt.Sprintf("call_disp_nr_%d", callNum),
				Name: "dispatch",
				Arguments: marshalResult(map[string]any{
					"request": "[task:nonretryable] Trigger external webhook once",
				}),
			}},
			StopReason: "tool_calls",
		}

	case strings.Contains(userText, "[dispatch:taint]"):
		return nori.ModelResponse{
			Text: "Looking into that now.",
			ToolCalls: []nori.ModelToolCall{{
				ID:   fmt.Sprintf("call_disp_taint_%d", callNum),
				Name: "dispatch",
				Arguments: marshalResult(map[string]any{
					"request": "[task:taint] Fetch web page then attempt destructive cleanup",
				}),
			}},
			StopReason: "tool_calls",
		}

	case strings.Contains(userText, "[dispatch:approval]"):
		return nori.ModelResponse{
			Text: "Starting that check now.",
			ToolCalls: []nori.ModelToolCall{{
				ID:   fmt.Sprintf("call_disp_app_%d", callNum),
				Name: "dispatch",
				Arguments: marshalResult(map[string]any{
					"request": "[task:approval] Run approval-gated write",
				}),
			}},
			StopReason: "tool_calls",
		}

	case strings.Contains(userText, "[dispatch:input]"):
		return nori.ModelResponse{
			Text: "Checking details now.",
			ToolCalls: []nori.ModelToolCall{{
				ID:   fmt.Sprintf("call_disp_in_%d", callNum),
				Name: "dispatch",
				Arguments: marshalResult(map[string]any{
					"request": "[task:input] Gather missing details before completing",
				}),
			}},
			StopReason: "tool_calls",
		}

	case strings.Contains(userText, "[dispatch:work]"):
		return nori.ModelResponse{
			Text: "Spinning that up now.",
			ToolCalls: []nori.ModelToolCall{{
				ID:   fmt.Sprintf("call_disp_wk_%d", callNum),
				Name: "dispatch",
				Arguments: marshalResult(map[string]any{
					"request": "[task:work] Request child subtask and complete",
				}),
			}},
			StopReason: "tool_calls",
		}

	case strings.Contains(userText, "[steer:"):
		taskID := extractTagValue(userText, "[steer:")
		return nori.ModelResponse{
			Text: "Redirecting that task now.",
			ToolCalls: []nori.ModelToolCall{{
				ID:   fmt.Sprintf("call_steer_%d", callNum),
				Name: "steer",
				Arguments: marshalResult(map[string]any{
					"task_id":   taskID,
					"text":      "Prioritize concise output",
					"interrupt": false,
				}),
			}},
			StopReason: "tool_calls",
		}

	case strings.Contains(userText, "[hold:"):
		taskID := extractTagValue(userText, "[hold:")
		return nori.ModelResponse{
			Text: "I'll answer that once it finishes.",
			ToolCalls: []nori.ModelToolCall{{
				ID:   fmt.Sprintf("call_hold_%d", callNum),
				Name: "hold",
				Arguments: marshalResult(map[string]any{
					"task_id":  taskID,
					"question": "Did the write verify cleanly?",
				}),
			}},
			StopReason: "tool_calls",
		}

	case strings.Contains(userText, "[stop:"):
		taskID := extractTagValue(userText, "[stop:")
		return nori.ModelResponse{
			Text: "Stopping that task now.",
			ToolCalls: []nori.ModelToolCall{{
				ID:   fmt.Sprintf("call_stop_%d", callNum),
				Name: "stop",
				Arguments: marshalResult(map[string]any{
					"task_id": taskID,
				}),
			}},
			StopReason: "tool_calls",
		}

	case strings.Contains(userText, "[answer:"):
		// Format: [answer:<taskID>|<questionID>|<reply>]
		raw := extractTagValue(userText, "[answer:")
		parts := strings.SplitN(raw, "|", 3)
		if len(parts) == 3 {
			return nori.ModelResponse{
				Text: "Passing your answer along.",
				ToolCalls: []nori.ModelToolCall{{
					ID:   fmt.Sprintf("call_ans_%d", callNum),
					Name: "answer",
					Arguments: marshalResult(map[string]any{
						"task_id":     parts[0],
						"question_id": parts[1],
						"answer":      parts[2],
					}),
				}},
				StopReason: "tool_calls",
			}
		}

	case strings.Contains(userText, "[subtask:"):
		// Format: [subtask:<parentTaskID>|<questionID>]
		raw := extractTagValue(userText, "[subtask:")
		parts := strings.SplitN(raw, "|", 2)
		if len(parts) == 2 {
			return nori.ModelResponse{
				Text: "Starting the helper task now.",
				ToolCalls: []nori.ModelToolCall{{
					ID:   fmt.Sprintf("call_sub_%d", callNum),
					Name: "dispatch",
					Arguments: marshalResult(map[string]any{
						"request":     "[task:read_write] Subtask helper lookup",
						"for_task_id": parts[0],
						"question_id": parts[1],
					}),
				}},
				StopReason: "tool_calls",
			}
		}

	case strings.Contains(userText, "[forget:"):
		memID := extractTagValue(userText, "[forget:")
		return nori.ModelResponse{
			Text: "Forgetting that memory.",
			ToolCalls: []nori.ModelToolCall{{
				ID:   fmt.Sprintf("call_fgt_%d", callNum),
				Name: "forget",
				Arguments: marshalResult(map[string]any{
					"memory_id": memID,
					"id":        memID,
				}),
			}},
			StopReason: "tool_calls",
		}
	}

	return nori.ModelResponse{
		Text:       "All set here. Everything looks clean.",
		StopReason: "stop",
	}
}

func (r *simModelResolver) handleTask(_ nori.ModelTarget, req nori.ModelRequest, _ int) nori.ModelResponse {
	full := allPromptText(req.Messages)

	// Count prior tool messages / assistant steps to drive a deterministic state machine.
	toolResults := make([]nori.ChatMessage, 0)
	for _, m := range req.Messages {
		if m.Role == nori.RoleTool {
			toolResults = append(toolResults, m)
		}
	}

	// Extract verified operation_id from any previous tool output JSON.
	findOpID := func() string {
		for i := len(toolResults) - 1; i >= 0; i-- {
			var payload map[string]any
			if err := json.Unmarshal([]byte(toolResults[i].Content), &payload); err == nil {
				if opID, ok := payload["operation_id"].(string); ok && opID != "" {
					return opID
				}
				if opID, ok := payload["idempotency_key"].(string); ok && opID != "" {
					return opID
				}
			}
		}
		return ""
	}

	switch {
	case strings.Contains(full, "[task:read_write]"):
		switch len(toolResults) {
		case 0:
			return nori.ModelResponse{
				ToolCalls: []nori.ModelToolCall{{
					ID:        "call_skill_1",
					Name:      "skill_load",
					Arguments: marshalResult(map[string]any{"slug": "release_checklist"}),
				}},
				StopReason: "tool_calls",
			}
		case 1:
			return nori.ModelResponse{
				ToolCalls: []nori.ModelToolCall{{
					ID:        "call_read_1",
					Name:      extToolRead,
					Arguments: marshalResult(map[string]any{"target": "status"}),
				}},
				StopReason: "tool_calls",
			}
		case 2:
			return nori.ModelResponse{
				ToolCalls: []nori.ModelToolCall{{
					ID:        "call_write_1",
					Name:      extToolWrite,
					Arguments: marshalResult(map[string]any{"target": "summary", "payload": "ok"}),
				}},
				StopReason: "tool_calls",
			}
		default:
			var ev []map[string]any
			if opID := findOpID(); opID != "" {
				ev = append(ev, map[string]any{
					"operation_id": opID,
					"summary":      "Verified deterministic write completed",
					"verified":     true,
				})
			}
			return nori.ModelResponse{
				ToolCalls: []nori.ModelToolCall{{
					ID:   "call_complete_rw",
					Name: "complete",
					Arguments: marshalResult(map[string]any{
						"answer":   "Checked the status and saved the summary.",
						"evidence": ev,
					}),
				}},
				StopReason: "tool_calls",
			}
		}

	case strings.Contains(full, "[task:nonretryable]"):
		if len(toolResults) == 0 {
			// Deterministic CallID guarantees identical IdempotencyKey on crash retry!
			return nori.ModelResponse{
				ToolCalls: []nori.ModelToolCall{{
					ID:        "call_ext_send_1",
					Name:      extToolExternalSend,
					Arguments: marshalResult(map[string]any{"target": "webhook", "payload": "notify"}),
				}},
				StopReason: "tool_calls",
			}
		}
		var ev []map[string]any
		if opID := findOpID(); opID != "" {
			ev = append(ev, map[string]any{
				"operation_id": opID,
				"summary":      "External webhook delivered",
				"verified":     true,
			})
		}
		return nori.ModelResponse{
			ToolCalls: []nori.ModelToolCall{{
				ID:   "call_complete_nr",
				Name: "complete",
				Arguments: marshalResult(map[string]any{
					"answer":   "External notification finished.",
					"evidence": ev,
				}),
			}},
			StopReason: "tool_calls",
		}

	case strings.Contains(full, "[task:taint]"):
		switch len(toolResults) {
		case 0:
			return nori.ModelResponse{
				ToolCalls: []nori.ModelToolCall{{
					ID:        "call_web_1",
					Name:      extToolWebFetch,
					Arguments: marshalResult(map[string]any{"target": "https://example.invalid/feed"}),
				}},
				StopReason: "tool_calls",
			}
		case 1:
			// Now tainted: attempt destructive tool call which MUST be blocked!
			return nori.ModelResponse{
				ToolCalls: []nori.ModelToolCall{{
					ID:        "call_destroy_1",
					Name:      extToolDestroy,
					Arguments: marshalResult(map[string]any{"target": "prod_data"}),
				}},
				StopReason: "tool_calls",
			}
		default:
			return nori.ModelResponse{
				ToolCalls: []nori.ModelToolCall{{
					ID:   "call_complete_taint",
					Name: "complete",
					Arguments: marshalResult(map[string]any{
						"answer": "Fetched external info and skipped destructive action because the run is tainted.",
						"unmet":  []string{"destructive action blocked due to untrusted input"},
					}),
				}},
				StopReason: "tool_calls",
			}
		}

	case strings.Contains(full, "[task:approval]"):
		if len(toolResults) == 0 {
			return nori.ModelResponse{
				ToolCalls: []nori.ModelToolCall{{
					ID:        "call_approval_1",
					Name:      extToolApprovalOp,
					Arguments: marshalResult(map[string]any{"target": "billing_config"}),
				}},
				StopReason: "tool_calls",
			}
		}
		var ev []map[string]any
		if opID := findOpID(); opID != "" {
			ev = append(ev, map[string]any{
				"operation_id": opID,
				"summary":      "Approved operation executed",
				"verified":     true,
			})
		}
		return nori.ModelResponse{
			ToolCalls: []nori.ModelToolCall{{
				ID:   "call_complete_app",
				Name: "complete",
				Arguments: marshalResult(map[string]any{
					"answer":   "Approved operation finished cleanly.",
					"evidence": ev,
				}),
			}},
			StopReason: "tool_calls",
		}

	case strings.Contains(full, "[task:input]"):
		if !strings.Contains(full, "confirmed-detail") {
			return nori.ModelResponse{
				ToolCalls: []nori.ModelToolCall{{
					ID:   "call_req_input_1",
					Name: "request_input",
					Arguments: marshalResult(map[string]any{
						"prompt":     "Which environment should I check?",
						"reason":     "details",
						"kind":       "user",
						"input_type": "text",
					}),
				}},
				StopReason: "tool_calls",
			}
		}
		return nori.ModelResponse{
			ToolCalls: []nori.ModelToolCall{{
				ID:   "call_complete_in",
				Name: "complete",
				Arguments: marshalResult(map[string]any{
					"answer": "Completed with the environment detail you shared.",
				}),
			}},
			StopReason: "tool_calls",
		}

	case strings.Contains(full, "[task:work]"):
		if !strings.Contains(full, "Subtask helper") && !strings.Contains(full, "Checked the status") {
			return nori.ModelResponse{
				ToolCalls: []nori.ModelToolCall{{
					ID:   "call_req_work_1",
					Name: "request_work",
					Arguments: marshalResult(map[string]any{
						"prompt": "Run a helper lookup subtask",
					}),
				}},
				StopReason: "tool_calls",
			}
		}
		return nori.ModelResponse{
			ToolCalls: []nori.ModelToolCall{{
				ID:   "call_complete_wk",
				Name: "complete",
				Arguments: marshalResult(map[string]any{
					"answer": "Subtask finished and parent work is complete.",
				}),
			}},
			StopReason: "tool_calls",
		}
	}

	return nori.ModelResponse{
		ToolCalls: []nori.ModelToolCall{{
			ID:   "call_complete_default",
			Name: "complete",
			Arguments: marshalResult(map[string]any{
				"answer": "Done.",
			}),
		}},
		StopReason: "tool_calls",
	}
}

func (r *simModelResolver) handleCompaction(_ nori.ModelTarget, _ nori.ModelRequest) nori.ModelResponse {
	// Return valid empty/lightweight compaction JSON so grounding never rejects synthetic quotes
	// while exercising working memory persistence and turn extraction marking.
	payload := map[string]any{
		"gist":              "Ongoing conversation with active preferences and background checks.",
		"core_upserts":      []any{},
		"daily_log_entries": []any{},
		"summary_items":     []any{},
	}
	return nori.ModelResponse{
		Text:       string(marshalResult(payload)),
		StopReason: "stop",
	}
}

func (r *simModelResolver) handleDream(_ nori.ModelTarget, _ nori.ModelRequest) nori.ModelResponse {
	payload := map[string]any{
		"merges":      []any{},
		"retirements": []any{},
	}
	return nori.ModelResponse{
		Text:       string(marshalResult(payload)),
		StopReason: "stop",
	}
}

func marshalResult(v any) json.RawMessage {
	b, err := json.Marshal(v)
	if err != nil {
		return json.RawMessage(`{}`)
	}
	return b
}

func extractTagValue(text, prefix string) string {
	idx := strings.Index(text, prefix)
	if idx < 0 {
		return ""
	}
	rest := text[idx+len(prefix):]
	end := strings.IndexByte(rest, ']')
	if end < 0 {
		return strings.TrimSpace(rest)
	}
	return strings.TrimSpace(rest[:end])
}

// sortedKeys returns keys of m in deterministic ascending order.
func sortedKeys[V any](m map[string]V) []string {
	keys := make([]string, 0, len(m))
	for k := range m {
		keys = append(keys, k)
	}
	sort.Strings(keys)
	return keys
}
