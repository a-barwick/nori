package conformance_test

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/a-barwick/nori/internal/llmguard"
	"github.com/a-barwick/nori/internal/store/memstore"
	"github.com/a-barwick/nori/internal/usage"
	"github.com/a-barwick/nori/pkg/nori"
)

type stubModelClient struct {
	fn func(ctx context.Context, req nori.ModelRequest, onDelta func(nori.ModelStreamDelta)) (nori.ModelResponse, error)
}

func (s *stubModelClient) Complete(ctx context.Context, req nori.ModelRequest, onDelta func(nori.ModelStreamDelta)) (nori.ModelResponse, error) {
	return s.fn(ctx, req, onDelta)
}

func TestLLMGuardConformance(t *testing.T) {
	t.Run("IsLoopbackURL", func(t *testing.T) {
		allow := []string{
			"http://127.0.0.1:11434/v1",
			"http://localhost:8080/v1",
			"https://[::1]:8443/v1",
			"http://127.0.0.1/v1/chat/completions",
		}
		for _, u := range allow {
			if !llmguard.IsLoopbackURL(u) {
				t.Errorf("IsLoopbackURL(%q) = false, want true", u)
			}
		}

		deny := []string{
			"",
			"://bad-url",
			"https://api.openai.com/v1",
			"https://api.anthropic.com/v1",
			"http://10.0.0.5:11434/v1",
			"http://192.168.1.10:11434/v1",
			"ftp://127.0.0.1/v1",
			"http://localhost.evil.com/v1",
		}
		for _, u := range deny {
			if llmguard.IsLoopbackURL(u) {
				t.Errorf("IsLoopbackURL(%q) = true, want false", u)
			}
		}
	})

	t.Run("NonLoopbackBlockedInGoTest", func(t *testing.T) {
		ctx := context.Background()
		now := time.Date(2026, 6, 15, 12, 0, 0, 0, time.UTC)
		guard := llmguard.New(llmguard.Config{
			Now: func() time.Time { return now },
		})

		called := false
		client := &stubModelClient{
			fn: func(ctx context.Context, req nori.ModelRequest, onDelta func(nori.ModelStreamDelta)) (nori.ModelResponse, error) {
				called = true
				return nori.ModelResponse{Text: "should never run"}, nil
			},
		}

		scope := nori.Scope{NamespaceID: "ns_guard", AgentID: "agent_guard"}
		resolved := nori.ResolvedModel{
			Client:        client,
			Provider:      "openai",
			Model:         "gpt-4o",
			BillingSource: nori.BillingPlatform,
			EndpointURL:   "https://api.openai.com/v1",
		}
		req := nori.ModelRequest{
			Scope:    nori.ScopeOuter,
			Model:    "gpt-4o",
			Messages: []nori.ChatMessage{{Role: nori.RoleUser, Content: "hello"}},
		}

		_, err := guard.Execute(ctx, scope, resolved, req, nil, nil)
		if !errors.Is(err, nori.ErrLiveCallBlocked) {
			t.Fatalf("non-loopback Execute: got err=%v, want ErrLiveCallBlocked", err)
		}
		if called {
			t.Fatalf("underlying model client was invoked despite ErrLiveCallBlocked")
		}
	})

	t.Run("LoopbackOpenAICompatNonStreamingAndStreamingSSEWithTools", func(t *testing.T) {
		ctx := context.Background()
		now := time.Date(2026, 6, 15, 12, 0, 0, 0, time.UTC)

		var lastAuthHeader atomic.Value
		var receivedToolOrder atomic.Value

		srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			lastAuthHeader.Store(r.Header.Get("Authorization"))

			var body struct {
				Model    string `json:"model"`
				Stream   bool   `json:"stream"`
				Messages []any  `json:"messages"`
				Tools    []struct {
					Type     string `json:"type"`
					Function struct {
						Name string `json:"name"`
					} `json:"function"`
				} `json:"tools"`
			}
			if err := json.NewDecoder(r.Body).Decode(&body); err != nil {
				http.Error(w, err.Error(), http.StatusBadRequest)
				return
			}
			names := make([]string, 0, len(body.Tools))
			for _, tool := range body.Tools {
				names = append(names, tool.Function.Name)
			}
			receivedToolOrder.Store(strings.Join(names, ","))

			if !body.Stream {
				w.Header().Set("Content-Type", "application/json")
				_, _ = w.Write([]byte(`{
					"id": "chatcmpl-nonstream",
					"object": "chat.completion",
					"choices": [{
						"index": 0,
						"message": {
							"role": "assistant",
							"content": "Checking weather now.",
							"tool_calls": [{
								"id": "call_ns_1",
								"type": "function",
								"function": {
									"name": "get_weather",
									"arguments": "{\"city\":\"Seattle\"}"
								}
							}]
						},
						"finish_reason": "tool_calls"
					}],
					"usage": {
						"prompt_tokens": 25,
						"completion_tokens": 11,
						"prompt_tokens_details": {"cached_tokens": 5}
					}
				}`))
				return
			}

			// Streaming SSE response with incremental text + tool call chunks + usage.
			w.Header().Set("Content-Type", "text/event-stream")
			w.Header().Set("Cache-Control", "no-cache")
			flusher, _ := w.(http.Flusher)

			chunks := []string{
				`{"id":"chatcmpl-stream","object":"chat.completion.chunk","choices":[{"index":0,"delta":{"role":"assistant","content":"Hel"}}]}`,
				`{"id":"chatcmpl-stream","object":"chat.completion.chunk","choices":[{"index":0,"delta":{"content":"lo!"}}]}`,
				`{"id":"chatcmpl-stream","object":"chat.completion.chunk","choices":[{"index":0,"delta":{"tool_calls":[{"index":0,"id":"call_s_1","type":"function","function":{"name":"lookup_note","arguments":"{\"slug\":"}}]}}]}`,
				`{"id":"chatcmpl-stream","object":"chat.completion.chunk","choices":[{"index":0,"delta":{"tool_calls":[{"index":0,"function":{"arguments":"\"groceries\"}"}}]}}]}`,
				`{"id":"chatcmpl-stream","object":"chat.completion.chunk","choices":[{"index":0,"delta":{},"finish_reason":"tool_calls"}],"usage":{"prompt_tokens":30,"completion_tokens":14}}`,
			}
			for _, chunk := range chunks {
				_, _ = fmt.Fprintf(w, "data: %s\n\n", chunk)
				if flusher != nil {
					flusher.Flush()
				}
			}
			_, _ = fmt.Fprintf(w, "data: [DONE]\n\n")
			if flusher != nil {
				flusher.Flush()
			}
		}))
		defer srv.Close()

		guard := llmguard.New(llmguard.Config{
			Now: func() time.Time { return now },
		})

		scope := nori.Scope{NamespaceID: "ns_loopback", AgentID: "agent_loopback"}
		unsortedTools := []nori.ToolSpec{
			{Name: "zeta_tool", Description: "z", Parameters: json.RawMessage(`{"type":"object"}`)},
			{Name: "alpha_tool", Description: "a", Parameters: json.RawMessage(`{"type":"object"}`)},
			{Name: "mid_tool", Description: "m", Parameters: json.RawMessage(`{"type":"object"}`)},
		}

		// 1. Non-streaming via OpenAICompatClient.
		client := llmguard.NewOpenAICompatClient(srv.URL+"/v1", "sk-loopback-test-key", "gpt-4o-mini", nori.BillingBYOK, srv.Client())
		resolved := nori.ResolvedModel{
			Client:        client,
			Provider:      "openai",
			Model:         "gpt-4o-mini",
			BillingSource: nori.BillingBYOK,
			EndpointURL:   srv.URL + "/v1",
			Credentials:   []string{"sk-loopback-test-key"},
		}
		resp, err := guard.Execute(ctx, scope, resolved, nori.ModelRequest{
			Scope:    nori.ScopeOuter,
			Model:    "gpt-4o-mini",
			Messages: []nori.ChatMessage{{Role: nori.RoleUser, Content: "weather?"}},
			Tools:    unsortedTools,
			Stream:   false,
		}, nil, nil)
		if err != nil {
			t.Fatalf("non-streaming Execute failed: %v", err)
		}
		if resp.Text != "Checking weather now." {
			t.Fatalf("non-streaming Text = %q, want %q", resp.Text, "Checking weather now.")
		}
		if len(resp.ToolCalls) != 1 || resp.ToolCalls[0].ID != "call_ns_1" || resp.ToolCalls[0].Name != "get_weather" {
			t.Fatalf("unexpected non-streaming ToolCalls: %+v", resp.ToolCalls)
		}
		if string(resp.ToolCalls[0].Arguments) != `{"city":"Seattle"}` {
			t.Fatalf("unexpected non-streaming tool arguments: %s", string(resp.ToolCalls[0].Arguments))
		}
		if resp.Usage.InputTokens != 25 || resp.Usage.OutputTokens != 11 {
			t.Fatalf("unexpected non-streaming usage: %+v", resp.Usage)
		}
		if gotOrder, _ := receivedToolOrder.Load().(string); gotOrder != "alpha_tool,mid_tool,zeta_tool" {
			t.Fatalf("server received tool order %q, want %q", gotOrder, "alpha_tool,mid_tool,zeta_tool")
		}
		if gotAuth, _ := lastAuthHeader.Load().(string); gotAuth != "Bearer sk-loopback-test-key" {
			t.Fatalf("unexpected Authorization header: %q", gotAuth)
		}

		// 2. Streaming SSE via NewLocalInklingClient.
		inkling := llmguard.NewLocalInklingClient(srv.URL+"/v1", "inkling-2-mini:latest", srv.Client())
		resolvedLocal := nori.ResolvedModel{
			Client:        inkling,
			Provider:      "local",
			Model:         "inkling-2-mini:latest",
			BillingSource: nori.BillingLocal,
			EndpointURL:   srv.URL + "/v1",
		}
		var streamedText strings.Builder
		var sawDone bool
		streamResp, err := guard.Execute(ctx, scope, resolvedLocal, nori.ModelRequest{
			Scope:    nori.ScopeOuter,
			Model:    "inkling-2-mini:latest",
			Messages: []nori.ChatMessage{{Role: nori.RoleUser, Content: "stream please"}},
			Tools:    unsortedTools,
			Stream:   true,
		}, nil, func(delta nori.ModelStreamDelta) {
			streamedText.WriteString(delta.TextDelta)
			if delta.Done {
				sawDone = true
			}
		})
		if err != nil {
			t.Fatalf("streaming Execute failed: %v", err)
		}
		if streamResp.Text != "Hello!" || streamedText.String() != "Hello!" {
			t.Fatalf("streaming text mismatch: resp=%q streamed=%q", streamResp.Text, streamedText.String())
		}
		if !sawDone {
			t.Fatalf("expected onDelta to observe Done=true")
		}
		if len(streamResp.ToolCalls) != 1 || streamResp.ToolCalls[0].ID != "call_s_1" || streamResp.ToolCalls[0].Name != "lookup_note" {
			t.Fatalf("unexpected streaming ToolCalls: %+v", streamResp.ToolCalls)
		}
		if string(streamResp.ToolCalls[0].Arguments) != `{"slug":"groceries"}` {
			t.Fatalf("unexpected streaming tool arguments: %s", string(streamResp.ToolCalls[0].Arguments))
		}
		if streamResp.Usage.InputTokens != 30 || streamResp.Usage.OutputTokens != 14 {
			t.Fatalf("unexpected streaming usage: %+v", streamResp.Usage)
		}
		if streamResp.Usage.BillingSource != nori.BillingLocal {
			t.Fatalf("expected BillingLocal, got %q", streamResp.Usage.BillingSource)
		}
	})

	t.Run("SortToolSpecsDeterministicAndNonMutating", func(t *testing.T) {
		orig := []nori.ToolSpec{
			{Name: "c_tool", Description: "c"},
			{Name: "a_tool", Description: "a"},
			{Name: "b_tool", Description: "b"},
		}
		sorted := llmguard.SortToolSpecs(orig)
		if len(sorted) != 3 || sorted[0].Name != "a_tool" || sorted[1].Name != "b_tool" || sorted[2].Name != "c_tool" {
			t.Fatalf("unexpected sorted order: %+v", sorted)
		}
		// Original slice must not be mutated.
		if orig[0].Name != "c_tool" || orig[1].Name != "a_tool" || orig[2].Name != "b_tool" {
			t.Fatalf("SortToolSpecs mutated caller slice: %+v", orig)
		}
	})

	t.Run("RateLimit", func(t *testing.T) {
		ctx := context.Background()
		var mu sync.Mutex
		now := time.Date(2026, 6, 15, 12, 0, 0, 0, time.UTC)
		clock := func() time.Time {
			mu.Lock()
			defer mu.Unlock()
			return now
		}

		guard := llmguard.New(llmguard.Config{
			Now:          clock,
			DuplicateMax: 100,
		})
		client := &stubModelClient{
			fn: func(ctx context.Context, req nori.ModelRequest, onDelta func(nori.ModelStreamDelta)) (nori.ModelResponse, error) {
				return nori.ModelResponse{Text: "ok"}, nil
			},
		}
		scope := nori.Scope{NamespaceID: "ns_rl", AgentID: "agent_rl"}
		resolved := nori.ResolvedModel{
			Client:        client,
			Provider:      "local",
			Model:         "inkling-2-mini:latest",
			BillingSource: nori.BillingLocal,
			EndpointURL:   "http://127.0.0.1:11434/v1",
			RatePolicy:    nori.RatePolicy{MaxPerMinute: 2},
		}

		for i := 0; i < 2; i++ {
			_, err := guard.Execute(ctx, scope, resolved, nori.ModelRequest{
				Scope:    nori.ScopeOuter,
				Model:    "inkling-2-mini:latest",
				Messages: []nori.ChatMessage{{Role: nori.RoleUser, Content: fmt.Sprintf("msg-%d", i)}},
			}, nil, nil)
			if err != nil {
				t.Fatalf("call %d unexpectedly failed: %v", i, err)
			}
		}

		// 3rd call within the same minute must hit ErrRateLimited.
		_, err := guard.Execute(ctx, scope, resolved, nori.ModelRequest{
			Scope:    nori.ScopeOuter,
			Model:    "inkling-2-mini:latest",
			Messages: []nori.ChatMessage{{Role: nori.RoleUser, Content: "msg-3"}},
		}, nil, nil)
		if !errors.Is(err, nori.ErrRateLimited) {
			t.Fatalf("3rd call within minute: got err=%v, want ErrRateLimited", err)
		}

		// Advance virtual clock past 1 minute -> calls succeed again.
		mu.Lock()
		now = now.Add(61 * time.Second)
		mu.Unlock()

		if _, err := guard.Execute(ctx, scope, resolved, nori.ModelRequest{
			Scope:    nori.ScopeOuter,
			Model:    "inkling-2-mini:latest",
			Messages: []nori.ChatMessage{{Role: nori.RoleUser, Content: "msg-4"}},
		}, nil, nil); err != nil {
			t.Fatalf("call after minute window expired failed: %v", err)
		}
	})

	t.Run("ConcurrencyLimit", func(t *testing.T) {
		ctx := context.Background()
		now := time.Date(2026, 6, 15, 12, 0, 0, 0, time.UTC)
		guard := llmguard.New(llmguard.Config{
			Now:          func() time.Time { return now },
			DuplicateMax: 100,
		})

		entered := make(chan struct{}, 1)
		release := make(chan struct{})

		client := &stubModelClient{
			fn: func(ctx context.Context, req nori.ModelRequest, onDelta func(nori.ModelStreamDelta)) (nori.ModelResponse, error) {
				select {
				case entered <- struct{}{}:
				default:
				}
				<-release
				return nori.ModelResponse{Text: "done"}, nil
			},
		}
		scope := nori.Scope{NamespaceID: "ns_conc", AgentID: "agent_conc"}
		resolved := nori.ResolvedModel{
			Client:        client,
			Provider:      "local",
			Model:         "inkling-2-mini:latest",
			BillingSource: nori.BillingLocal,
			EndpointURL:   "http://127.0.0.1:11434/v1",
			RatePolicy:    nori.RatePolicy{MaxInFlight: 1},
		}

		firstDone := make(chan error, 1)
		go func() {
			_, err := guard.Execute(ctx, scope, resolved, nori.ModelRequest{
				Scope:    nori.ScopeOuter,
				Model:    "inkling-2-mini:latest",
				Messages: []nori.ChatMessage{{Role: nori.RoleUser, Content: "first"}},
			}, nil, nil)
			firstDone <- err
		}()

		select {
		case <-entered:
		case <-time.After(3 * time.Second):
			t.Fatalf("first call did not enter client")
		}

		// Second concurrent call must fail immediately with ErrConcurrencyLimited.
		_, err := guard.Execute(ctx, scope, resolved, nori.ModelRequest{
			Scope:    nori.ScopeOuter,
			Model:    "inkling-2-mini:latest",
			Messages: []nori.ChatMessage{{Role: nori.RoleUser, Content: "second"}},
		}, nil, nil)
		if !errors.Is(err, nori.ErrConcurrencyLimited) {
			t.Fatalf("concurrent call: got err=%v, want ErrConcurrencyLimited", err)
		}

		close(release)
		if err := <-firstDone; err != nil {
			t.Fatalf("first call failed: %v", err)
		}

		// After first completes, next call succeeds.
		if _, err := guard.Execute(ctx, scope, resolved, nori.ModelRequest{
			Scope:    nori.ScopeOuter,
			Model:    "inkling-2-mini:latest",
			Messages: []nori.ChatMessage{{Role: nori.RoleUser, Content: "third"}},
		}, nil, nil); err != nil {
			t.Fatalf("call after release failed: %v", err)
		}
	})

	t.Run("DuplicateStorm", func(t *testing.T) {
		ctx := context.Background()
		var mu sync.Mutex
		now := time.Date(2026, 6, 15, 12, 0, 0, 0, time.UTC)
		clock := func() time.Time {
			mu.Lock()
			defer mu.Unlock()
			return now
		}

		guard := llmguard.New(llmguard.Config{
			Now:             clock,
			DuplicateWindow: 10 * time.Second,
			DuplicateMax:    2,
		})
		client := &stubModelClient{
			fn: func(ctx context.Context, req nori.ModelRequest, onDelta func(nori.ModelStreamDelta)) (nori.ModelResponse, error) {
				return nori.ModelResponse{Text: "ok"}, nil
			},
		}
		scope := nori.Scope{NamespaceID: "ns_dup", AgentID: "agent_dup"}
		resolved := nori.ResolvedModel{
			Client:        client,
			Provider:      "local",
			Model:         "inkling-2-mini:latest",
			BillingSource: nori.BillingLocal,
			EndpointURL:   "http://127.0.0.1:11434/v1",
		}
		dupReq := nori.ModelRequest{
			Scope:    nori.ScopeOuter,
			Model:    "inkling-2-mini:latest",
			Messages: []nori.ChatMessage{{Role: nori.RoleUser, Content: "identical request"}},
		}

		for i := 0; i < 2; i++ {
			if _, err := guard.Execute(ctx, scope, resolved, dupReq, nil, nil); err != nil {
				t.Fatalf("dup call %d failed: %v", i, err)
			}
		}

		// 3rd identical call within DuplicateWindow must return ErrDuplicateStorm.
		if _, err := guard.Execute(ctx, scope, resolved, dupReq, nil, nil); !errors.Is(err, nori.ErrDuplicateStorm) {
			t.Fatalf("3rd identical call: got err=%v, want ErrDuplicateStorm", err)
		}

		// Advance clock past DuplicateWindow -> succeeds again.
		mu.Lock()
		now = now.Add(11 * time.Second)
		mu.Unlock()

		if _, err := guard.Execute(ctx, scope, resolved, dupReq, nil, nil); err != nil {
			t.Fatalf("call after DuplicateWindow failed: %v", err)
		}
	})

	t.Run("CircuitBreakerAndCooldownRecovery", func(t *testing.T) {
		ctx := context.Background()
		var mu sync.Mutex
		now := time.Date(2026, 6, 15, 12, 0, 0, 0, time.UTC)
		clock := func() time.Time {
			mu.Lock()
			defer mu.Unlock()
			return now
		}

		guard := llmguard.New(llmguard.Config{
			Now:                           clock,
			ProviderErrorBreakerThreshold: 2,
			BreakerCooldown:               30 * time.Second,
			DuplicateMax:                  100,
		})

		var shouldFail atomic.Bool
		shouldFail.Store(true)
		var invocations atomic.Int64

		client := &stubModelClient{
			fn: func(ctx context.Context, req nori.ModelRequest, onDelta func(nori.ModelStreamDelta)) (nori.ModelResponse, error) {
				invocations.Add(1)
				if shouldFail.Load() {
					return nori.ModelResponse{}, errors.New("upstream 503")
				}
				return nori.ModelResponse{Text: "recovered"}, nil
			},
		}

		scope := nori.Scope{NamespaceID: "ns_cb", AgentID: "agent_cb"}
		resolved := nori.ResolvedModel{
			Client:        client,
			Provider:      "local",
			Model:         "inkling-2-mini:latest",
			BillingSource: nori.BillingLocal,
			EndpointURL:   "http://127.0.0.1:11434/v1",
		}

		for i := 0; i < 2; i++ {
			_, err := guard.Execute(ctx, scope, resolved, nori.ModelRequest{
				Scope:    nori.ScopeOuter,
				Model:    "inkling-2-mini:latest",
				Messages: []nori.ChatMessage{{Role: nori.RoleUser, Content: fmt.Sprintf("fail-%d", i)}},
			}, nil, nil)
			if err == nil {
				t.Fatalf("expected upstream error on call %d", i)
			}
		}

		beforeBlocked := invocations.Load()
		_, err := guard.Execute(ctx, scope, resolved, nori.ModelRequest{
			Scope:    nori.ScopeOuter,
			Model:    "inkling-2-mini:latest",
			Messages: []nori.ChatMessage{{Role: nori.RoleUser, Content: "while-open"}},
		}, nil, nil)
		if !errors.Is(err, nori.ErrCircuitOpen) {
			t.Fatalf("call while breaker open: got err=%v, want ErrCircuitOpen", err)
		}
		if invocations.Load() != beforeBlocked {
			t.Fatalf("client invoked while circuit breaker was open")
		}

		// Advance clock past cooldown and restore upstream health -> recovers cleanly.
		shouldFail.Store(false)
		mu.Lock()
		now = now.Add(31 * time.Second)
		mu.Unlock()

		resp, err := guard.Execute(ctx, scope, resolved, nori.ModelRequest{
			Scope:    nori.ScopeOuter,
			Model:    "inkling-2-mini:latest",
			Messages: []nori.ChatMessage{{Role: nori.RoleUser, Content: "after-cooldown"}},
		}, nil, nil)
		if err != nil {
			t.Fatalf("call after cooldown failed: %v", err)
		}
		if resp.Text != "recovered" {
			t.Fatalf("unexpected recovery text: %q", resp.Text)
		}
	})

	t.Run("PreCallQuotaEnforcementAndUsageRecording", func(t *testing.T) {
		ctx := context.Background()
		now := time.Date(2026, 6, 15, 12, 0, 0, 0, time.UTC)
		clock := func() time.Time { return now }

		st := memstore.New()
		t.Cleanup(func() { _ = st.Close() })
		qg := usage.NewQuotaGate(st, clock)

		guard := llmguard.New(llmguard.Config{
			Now:          clock,
			DuplicateMax: 100,
		})

		var calls atomic.Int64
		client := &stubModelClient{
			fn: func(ctx context.Context, req nori.ModelRequest, onDelta func(nori.ModelStreamDelta)) (nori.ModelResponse, error) {
				calls.Add(1)
				return nori.ModelResponse{
					Text: "ok",
					Usage: nori.ModelUsage{
						Provider:      "local",
						Model:         "inkling-2-mini:latest",
						BillingSource: nori.BillingLocal,
						InputTokens:   40,
						OutputTokens:  20,
						CostUSD:       0,
						CostKnown:     true,
					},
				}, nil
			},
		}

		scope := nori.Scope{NamespaceID: "ns_qguard", AgentID: "agent_qguard"}
		resolved := nori.ResolvedModel{
			Client:        client,
			Provider:      "local",
			Model:         "inkling-2-mini:latest",
			BillingSource: nori.BillingLocal,
			EndpointURL:   "http://127.0.0.1:11434/v1",
			RatePolicy: nori.RatePolicy{
				MaxCalls:       1,
				WindowDuration: 24 * time.Hour,
			},
		}

		// 1st call succeeds and records usage.
		if _, err := guard.Execute(ctx, scope, resolved, nori.ModelRequest{
			Scope:    nori.ScopeOuter,
			Model:    "inkling-2-mini:latest",
			Messages: []nori.ChatMessage{{Role: nori.RoleUser, Content: "first"}},
		}, qg, nil); err != nil {
			t.Fatalf("1st quota-checked call failed: %v", err)
		}
		if calls.Load() != 1 {
			t.Fatalf("expected 1 model call, got %d", calls.Load())
		}

		// 2nd call MUST be blocked PRE-CALL with ErrQuotaExceeded without calling the model!
		if _, err := guard.Execute(ctx, scope, resolved, nori.ModelRequest{
			Scope:    nori.ScopeOuter,
			Model:    "inkling-2-mini:latest",
			Messages: []nori.ChatMessage{{Role: nori.RoleUser, Content: "second"}},
		}, qg, nil); !errors.Is(err, nori.ErrQuotaExceeded) {
			t.Fatalf("2nd quota-checked call: got err=%v, want ErrQuotaExceeded", err)
		}
		if calls.Load() != 1 {
			t.Fatalf("model client was invoked despite pre-call ErrQuotaExceeded: calls=%d", calls.Load())
		}

		// Usage ledger should have recorded the 1 completed call.
		sum, err := usage.Summarize(ctx, st, scope, now.Add(-time.Hour))
		if err != nil {
			t.Fatalf("usage.Summarize failed: %v", err)
		}
		if sum.TotalCalls != 1 || sum.TotalInputTokens != 40 || sum.TotalOutputTokens != 20 {
			t.Fatalf("unexpected usage summary after guarded call: %+v", sum)
		}
	})
}
