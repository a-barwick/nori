package conformance_test

import (
	"context"
	"encoding/json"
	"errors"
	"net/http"
	"net/http/httptest"
	"sync/atomic"
	"testing"

	"github.com/a-barwick/nori/pkg/nori"
	"github.com/a-barwick/nori/pkg/runtime"
)

func TestRuntimeAdapters_OpenAICompatResolver(t *testing.T) {
	var lastAuth atomic.Value
	var lastModel atomic.Value

	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path != "/v1/chat/completions" {
			http.NotFound(w, r)
			return
		}
		lastAuth.Store(r.Header.Get("Authorization"))
		var req struct {
			Model string `json:"model"`
		}
		_ = json.NewDecoder(r.Body).Decode(&req)
		lastModel.Store(req.Model)

		w.Header().Set("Content-Type", "application/json")
		_, _ = w.Write([]byte(`{
			"model": "test-model",
			"choices": [{
				"finish_reason": "stop",
				"message": {
					"role": "assistant",
					"content": "Mushroom rigatoni or garlic mushroom udon both work tonight."
				}
			}],
			"usage": {"prompt_tokens": 42, "completion_tokens": 11}
		}`))
	}))
	defer srv.Close()

	t.Run("EndToEndSyncTurnOverLoopback", func(t *testing.T) {
		ctx := context.Background()
		st := runtime.NewMemStore()
		defer func() { _ = st.Close() }()

		resolver := runtime.NewOpenAICompatResolver(runtime.OpenAICompatConfig{
			BaseURL:    srv.URL + "/v1",
			APIKey:     "sk-loopback-adapter-key",
			Model:      "test-model",
			HTTPClient: srv.Client(),
		})

		resolved, err := resolver.ResolveModel(ctx, nori.ModelTarget{
			NamespaceID: "org_acme",
			AgentID:     "nori",
			Scope:       nori.ScopeOuter,
		})
		if err != nil {
			t.Fatalf("ResolveModel: %v", err)
		}
		if resolved.BillingSource != nori.BillingLocal {
			t.Fatalf("loopback BillingSource = %q, want %q", resolved.BillingSource, nori.BillingLocal)
		}
		if resolved.Provider != "local" {
			t.Fatalf("loopback Provider = %q, want %q", resolved.Provider, "local")
		}
		if len(resolved.Credentials) != 1 || resolved.Credentials[0] != "sk-loopback-adapter-key" {
			t.Fatalf("Credentials = %v, want API key registered", resolved.Credentials)
		}

		rt, err := runtime.New(st, nori.Surface{
			Identity:      "You are Nori, a concise assistant.",
			ModelResolver: resolver,
		}, runtime.Options{})
		if err != nil {
			t.Fatalf("runtime.New: %v", err)
		}
		defer func() { _ = rt.Close() }()

		scope := nori.Scope{
			NamespaceID:    "org_acme",
			AgentID:        "nori",
			ConversationID: "thread_1",
			ActorID:        "user_1",
			ActorName:      "Sam",
			Audience:       nori.AudiencePrivate,
		}
		turn, err := rt.ExecuteTurnSync(ctx, scope, nori.AudiencePrivate, nori.Input{
			ID:   "in_1",
			Text: "Give me two mushroom pasta ideas.",
		})
		if err != nil {
			t.Fatalf("ExecuteTurnSync: %v", err)
		}
		if turn.Status != nori.TurnCompleted {
			t.Fatalf("turn.Status = %q, want %q", turn.Status, nori.TurnCompleted)
		}
		if turn.ReplyText == "" {
			t.Fatalf("turn.ReplyText is empty")
		}
		if got, _ := lastAuth.Load().(string); got != "Bearer sk-loopback-adapter-key" {
			t.Fatalf("Authorization header = %q, want Bearer sk-loopback-adapter-key", got)
		}
		if got, _ := lastModel.Load().(string); got != "test-model" {
			t.Fatalf("request model = %q, want test-model", got)
		}
	})

	t.Run("RemoteDefaultsAndLiveCallBlockInTests", func(t *testing.T) {
		ctx := context.Background()
		resolver := runtime.NewOpenAICompatResolver(runtime.OpenAICompatConfig{
			BaseURL: "https://api.openai.com/v1",
			APIKey:  "sk-remote-test-key",
			Model:   "gpt-4o-mini",
		})
		resolved, err := resolver.ResolveModel(ctx, nori.ModelTarget{
			NamespaceID: "org_acme",
			AgentID:     "nori",
			Scope:       nori.ScopeOuter,
		})
		if err != nil {
			t.Fatalf("ResolveModel: %v", err)
		}
		if resolved.BillingSource != nori.BillingPlatform {
			t.Fatalf("remote BillingSource = %q, want %q", resolved.BillingSource, nori.BillingPlatform)
		}
		if resolved.Provider != "openai" {
			t.Fatalf("remote Provider = %q, want %q", resolved.Provider, "openai")
		}

		st := runtime.NewMemStore()
		defer func() { _ = st.Close() }()
		rt, err := runtime.New(st, nori.Surface{ModelResolver: resolver}, runtime.Options{})
		if err != nil {
			t.Fatalf("runtime.New: %v", err)
		}
		defer func() { _ = rt.Close() }()

		scope := nori.Scope{
			NamespaceID:    "org_acme",
			AgentID:        "nori",
			ConversationID: "thread_remote",
			ActorID:        "user_1",
			Audience:       nori.AudiencePrivate,
		}
		turn, err := rt.ExecuteTurnSync(ctx, scope, nori.AudiencePrivate, nori.Input{
			ID:   "in_remote",
			Text: "hello",
		})
		if err == nil && turn.Status == nori.TurnCompleted {
			t.Fatalf("expected non-loopback model call to be blocked in tests")
		}
		if err != nil && !errors.Is(err, nori.ErrLiveCallBlocked) {
			t.Fatalf("expected ErrLiveCallBlocked or failed turn, got err=%v", err)
		}
	})

	t.Run("DirectOpenAICompatClient", func(t *testing.T) {
		client := runtime.NewOpenAICompatClient(runtime.OpenAICompatConfig{
			BaseURL:    srv.URL + "/v1",
			Model:      "direct-model",
			HTTPClient: srv.Client(),
		})
		resp, err := client.Complete(context.Background(), nori.ModelRequest{
			Scope: nori.ScopeOuter,
			Messages: []nori.ChatMessage{
				{Role: nori.RoleUser, Content: "hi"},
			},
		}, nil)
		if err != nil {
			t.Fatalf("Complete: %v", err)
		}
		if resp.Text == "" {
			t.Fatalf("expected non-empty completion text")
		}
	})
}

type stubMCPClient struct {
	tools      []runtime.MCPToolDef
	lastCalled string
	lastArgs   json.RawMessage
}

func (s *stubMCPClient) ListTools(_ context.Context) ([]runtime.MCPToolDef, error) {
	return s.tools, nil
}

func (s *stubMCPClient) CallTool(_ context.Context, name string, args json.RawMessage) (json.RawMessage, error) {
	s.lastCalled = name
	s.lastArgs = append(json.RawMessage(nil), args...)
	return json.RawMessage(`{"ok":true,"tool":"` + name + `"}`), nil
}

func TestRuntimeAdapters_MCPExtension(t *testing.T) {
	ctx := context.Background()
	scope := nori.Scope{NamespaceID: "org_acme", AgentID: "nori"}

	t.Run("DeterministicOrderingTaintAndDispatch", func(t *testing.T) {
		client := &stubMCPClient{
			tools: []runtime.MCPToolDef{
				{Name: "zeta_lookup", Description: "Lookup Z"},
				{Name: "alpha_search", Description: "Search A", InputSchema: json.RawMessage(`{"type":"object","properties":{"q":{"type":"string"}}}`)},
			},
		}

		ext := runtime.NewMCPExtension("docs-mcp", client, nori.EffectRead, false)
		if ext.Name() != "docs-mcp" {
			t.Fatalf("Name() = %q, want docs-mcp", ext.Name())
		}

		tools, err := ext.Tools(ctx, scope)
		if err != nil {
			t.Fatalf("Tools: %v", err)
		}
		if len(tools) != 2 {
			t.Fatalf("len(tools) = %d, want 2", len(tools))
		}
		if tools[0].Spec.Name != "alpha_search" || tools[1].Spec.Name != "zeta_lookup" {
			t.Fatalf("tools not deterministically sorted: %q, %q", tools[0].Spec.Name, tools[1].Spec.Name)
		}
		for _, tool := range tools {
			if !tool.UntrustedOutput {
				t.Fatalf("MCP tool %q must set UntrustedOutput=true", tool.Spec.Name)
			}
			if tool.EffectClass != nori.EffectRead {
				t.Fatalf("MCP tool %q EffectClass = %q, want %q", tool.Spec.Name, tool.EffectClass, nori.EffectRead)
			}
		}

		out, err := tools[0].Handler(ctx, nori.ToolCallContext{Scope: scope}, json.RawMessage(`{"q":"rls"}`))
		if err != nil {
			t.Fatalf("Handler: %v", err)
		}
		if client.lastCalled != "alpha_search" {
			t.Fatalf("lastCalled = %q, want alpha_search", client.lastCalled)
		}
		if string(out) != `{"ok":true,"tool":"alpha_search"}` {
			t.Fatalf("unexpected MCP output: %s", string(out))
		}
	})

	t.Run("NilClientReturnsError", func(t *testing.T) {
		ext := runtime.NewMCPExtension("empty-mcp", nil, nori.EffectRead, false)
		if _, err := ext.Tools(ctx, scope); err == nil {
			t.Fatalf("expected error from nil MCPClient")
		}
	})
}
