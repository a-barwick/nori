package runtime

import (
	"context"
	"encoding/json"
	"net/http"
	"strings"

	"github.com/a-barwick/nori/internal/llmguard"
	"github.com/a-barwick/nori/internal/mcp"
	"github.com/a-barwick/nori/pkg/nori"
)

// OpenAICompatConfig configures an OpenAI-compatible /chat/completions client
// or ModelResolver for cloud providers or local loopback servers (such as
// Ollama, vLLM, or llama.cpp).
type OpenAICompatConfig struct {
	BaseURL       string
	APIKey        string
	Provider      string
	Model         string
	BillingSource nori.BillingSource
	RatePolicy    nori.RatePolicy
	HTTPClient    *http.Client
}

// NewOpenAICompatClient constructs a nori.ModelClient targeting any
// OpenAI-compatible /chat/completions endpoint with streaming SSE support,
// deterministic tool-spec ordering, and error-body redaction.
func NewOpenAICompatClient(cfg OpenAICompatConfig) nori.ModelClient {
	return llmguard.NewOpenAICompatClient(
		cfg.BaseURL,
		cfg.APIKey,
		cfg.Model,
		cfg.BillingSource,
		cfg.HTTPClient,
	)
}

type openAICompatResolver struct {
	client        *llmguard.OpenAICompatClient
	provider      string
	model         string
	billingSource nori.BillingSource
	ratePolicy    nori.RatePolicy
	credentials   []string
}

func (r *openAICompatResolver) ResolveModel(_ context.Context, _ nori.ModelTarget) (nori.ResolvedModel, error) {
	return nori.ResolvedModel{
		Client:        r.client,
		Provider:      r.provider,
		Model:         r.model,
		BillingSource: r.billingSource,
		RatePolicy:    r.ratePolicy,
		EndpointURL:   r.client.BaseURL(),
		Credentials:   r.credentials,
	}, nil
}

// NewOpenAICompatResolver returns a nori.ModelResolver backed by an
// OpenAI-compatible /chat/completions endpoint. Loopback URLs default to
// BillingLocal and provider "local"; remote URLs default to BillingPlatform
// and provider "openai". Any configured APIKey is registered for redaction.
func NewOpenAICompatResolver(cfg OpenAICompatConfig) nori.ModelResolver {
	client := llmguard.NewOpenAICompatClient(
		cfg.BaseURL,
		cfg.APIKey,
		cfg.Model,
		cfg.BillingSource,
		cfg.HTTPClient,
	)
	billing := cfg.BillingSource
	if billing == "" {
		if llmguard.IsLoopbackURL(client.BaseURL()) {
			billing = nori.BillingLocal
		} else {
			billing = nori.BillingPlatform
		}
	}
	provider := strings.TrimSpace(cfg.Provider)
	if provider == "" {
		if billing == nori.BillingLocal {
			provider = "local"
		} else {
			provider = "openai"
		}
	}
	var creds []string
	if apiKey := strings.TrimSpace(cfg.APIKey); apiKey != "" {
		creds = []string{apiKey}
	}
	return &openAICompatResolver{
		client:        client,
		provider:      provider,
		model:         strings.TrimSpace(cfg.Model),
		billingSource: billing,
		ratePolicy:    cfg.RatePolicy,
		credentials:   creds,
	}
}

// MCPToolDef describes a single tool exposed by an MCP server.
type MCPToolDef struct {
	Name        string          `json:"name"`
	Description string          `json:"description"`
	InputSchema json.RawMessage `json:"input_schema"`
}

// MCPClient abstracts an MCP server connection used to discover and invoke tools.
type MCPClient interface {
	ListTools(ctx context.Context) ([]MCPToolDef, error)
	CallTool(ctx context.Context, name string, args json.RawMessage) (json.RawMessage, error)
}

type mcpClientAdapter struct {
	inner MCPClient
}

func (a *mcpClientAdapter) ListTools(ctx context.Context) ([]mcp.MCPToolDef, error) {
	defs, err := a.inner.ListTools(ctx)
	if err != nil {
		return nil, err
	}
	out := make([]mcp.MCPToolDef, len(defs))
	for i, d := range defs {
		out[i] = mcp.MCPToolDef{
			Name:        d.Name,
			Description: d.Description,
			InputSchema: d.InputSchema,
		}
	}
	return out, nil
}

func (a *mcpClientAdapter) CallTool(ctx context.Context, name string, args json.RawMessage) (json.RawMessage, error) {
	return a.inner.CallTool(ctx, name, args)
}

// NewMCPExtension wraps an MCPClient as a nori.Extension with deterministic
// sorted tool ordering, UntrustedOutput tainting, and explicit EffectClass
// metadata for crash recovery.
func NewMCPExtension(name string, client MCPClient, defaultEffect nori.EffectClass, needsApproval bool) nori.Extension {
	var adapted mcp.Client
	if client != nil {
		adapted = &mcpClientAdapter{inner: client}
	}
	return mcp.NewExtension(name, adapted, defaultEffect, needsApproval)
}
