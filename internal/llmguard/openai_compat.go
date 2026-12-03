package llmguard

import (
	"bufio"
	"bytes"
	"cmp"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"os"
	"slices"
	"strings"

	"github.com/a-barwick/nori/internal/observability"
	"github.com/a-barwick/nori/internal/usage"
	"github.com/a-barwick/nori/pkg/nori"
)

const (
	defaultLocalBaseURL = "http://127.0.0.1:11434/v1"
	defaultLocalModel   = "inkling-2-mini:latest"
)

// HTTPError reports a non-2xx HTTP status from an OpenAI-compatible endpoint
// with its response body scrubbed through observability.RedactText.
type HTTPError struct {
	StatusCode int
	Body       string
}

func (e *HTTPError) Error() string {
	if e.Body == "" {
		return fmt.Sprintf("llmguard: model endpoint returned HTTP %d", e.StatusCode)
	}
	return fmt.Sprintf("llmguard: model endpoint returned HTTP %d: %s", e.StatusCode, e.Body)
}

// HTTPStatusCode implements status extraction for error classification.
func (e *HTTPError) HTTPStatusCode() int {
	return e.StatusCode
}

var _ nori.ModelClient = (*OpenAICompatClient)(nil)

// OpenAICompatClient implements nori.ModelClient against any OpenAI-compatible
// /chat/completions endpoint, including local Inkling Mini 2 / Ollama servers.
type OpenAICompatClient struct {
	baseURL      string
	apiKey       string
	defaultModel string
	provider     string
	billing      nori.BillingSource
	httpClient   *http.Client
}

// NewOpenAICompatClient constructs an OpenAI-compatible chat completions client.
func NewOpenAICompatClient(
	baseURL string,
	apiKey string,
	defaultModel string,
	billing nori.BillingSource,
	httpClient *http.Client,
) *OpenAICompatClient {
	if httpClient == nil {
		httpClient = &http.Client{}
	}
	trimmedURL := strings.TrimRight(strings.TrimSpace(baseURL), "/")
	if apiKey != "" {
		observability.RegisterCredentials(apiKey)
	}
	if billing == "" {
		if IsLoopbackURL(trimmedURL) {
			billing = nori.BillingLocal
		} else {
			billing = nori.BillingPlatform
		}
	}
	provider := "openai"
	if billing == nori.BillingLocal || usage.IsLocalModel("", defaultModel) {
		provider = "local"
	}
	return &OpenAICompatClient{
		baseURL:      trimmedURL,
		apiKey:       apiKey,
		defaultModel: strings.TrimSpace(defaultModel),
		provider:     provider,
		billing:      billing,
		httpClient:   httpClient,
	}
}

// NewLocalInklingClient constructs a local Inkling Mini 2 client defaulting to
// NORI_LOCAL_MODEL_URL (or http://127.0.0.1:11434/v1) and inkling-2-mini:latest.
func NewLocalInklingClient(baseURL, model string, httpClient *http.Client) *OpenAICompatClient {
	u := strings.TrimSpace(baseURL)
	if u == "" {
		u = strings.TrimSpace(os.Getenv("NORI_LOCAL_MODEL_URL"))
	}
	if u == "" {
		u = defaultLocalBaseURL
	}
	m := strings.TrimSpace(model)
	if m == "" {
		m = defaultLocalModel
	}
	c := NewOpenAICompatClient(u, "", m, nori.BillingLocal, httpClient)
	c.provider = "local"
	return c
}

// BaseURL returns the configured base URL of this client.
func (c *OpenAICompatClient) BaseURL() string {
	if c == nil {
		return ""
	}
	return c.baseURL
}

type openAIRequest struct {
	Model           string               `json:"model"`
	Messages        []openAIMessage      `json:"messages"`
	Tools           []openAITool         `json:"tools,omitempty"`
	Temperature     *float64             `json:"temperature,omitempty"`
	MaxTokens       int                  `json:"max_tokens,omitempty"`
	ReasoningEffort string               `json:"reasoning_effort,omitempty"`
	Stream          bool                 `json:"stream,omitempty"`
	StreamOptions   *openAIStreamOptions `json:"stream_options,omitempty"`
}

type openAIStreamOptions struct {
	IncludeUsage bool `json:"include_usage"`
}

type openAIMessage struct {
	Role       string           `json:"role"`
	Content    string           `json:"content"`
	Name       string           `json:"name,omitempty"`
	ToolCallID string           `json:"tool_call_id,omitempty"`
	ToolCalls  []openAIToolCall `json:"tool_calls,omitempty"`
}

type openAITool struct {
	Type     string             `json:"type"`
	Function openAIToolFunction `json:"function"`
}

type openAIToolFunction struct {
	Name        string          `json:"name"`
	Description string          `json:"description,omitempty"`
	Parameters  json.RawMessage `json:"parameters,omitempty"`
}

type openAIToolCall struct {
	Index    *int                   `json:"index,omitempty"`
	ID       string                 `json:"id,omitempty"`
	Type     string                 `json:"type,omitempty"`
	Function openAIToolCallFunction `json:"function"`
}

type openAIToolCallFunction struct {
	Name      string          `json:"name,omitempty"`
	Arguments json.RawMessage `json:"arguments,omitempty"`
}

type openAIUsage struct {
	PromptTokens            int64 `json:"prompt_tokens"`
	CompletionTokens        int64 `json:"completion_tokens"`
	CacheReadInputTokens    int64 `json:"cache_read_input_tokens"`
	CacheCreationInputToken int64 `json:"cache_creation_input_tokens"`
	PromptTokensDetails     *struct {
		CachedTokens int64 `json:"cached_tokens"`
	} `json:"prompt_tokens_details,omitempty"`
}

type openAIResponse struct {
	Model   string `json:"model"`
	Choices []struct {
		FinishReason string `json:"finish_reason"`
		Message      struct {
			Role      string           `json:"role"`
			Content   string           `json:"content"`
			ToolCalls []openAIToolCall `json:"tool_calls"`
		} `json:"message"`
	} `json:"choices"`
	Usage *openAIUsage `json:"usage,omitempty"`
}

type openAIStreamChunk struct {
	Model   string `json:"model"`
	Choices []struct {
		FinishReason string `json:"finish_reason"`
		Delta        struct {
			Role      string           `json:"role"`
			Content   string           `json:"content"`
			ToolCalls []openAIToolCall `json:"tool_calls"`
		} `json:"delta"`
	} `json:"choices"`
	Usage *openAIUsage `json:"usage,omitempty"`
}

// Complete invokes /chat/completions supporting both non-streaming JSON and
// streaming text/event-stream (SSE) responses including tool calls and usage.
func (c *OpenAICompatClient) Complete(
	ctx context.Context,
	req nori.ModelRequest,
	onDelta func(nori.ModelStreamDelta),
) (nori.ModelResponse, error) {
	if c == nil || c.baseURL == "" {
		return nori.ModelResponse{}, errors.New("llmguard: OpenAICompatClient base URL is empty")
	}

	model := strings.TrimSpace(req.Model)
	if model == "" {
		model = c.defaultModel
	}

	effort := sanitizeReasoningEffort(req.ReasoningEffort)
	if effort == "off" {
		effort = ""
	}
	temp := req.Temperature
	if effort != "" {
		temp = nil
	}
	wireReq := openAIRequest{
		Model:           model,
		Messages:        encodeMessages(req.Messages),
		Tools:           encodeTools(SortToolSpecs(req.Tools)),
		Temperature:     temp,
		MaxTokens:       req.MaxOutputTokens,
		ReasoningEffort: effort,
		Stream:          req.Stream,
	}
	if req.Stream {
		wireReq.StreamOptions = &openAIStreamOptions{IncludeUsage: true}
	}

	bodyBytes, err := json.Marshal(wireReq)
	if err != nil {
		return nori.ModelResponse{}, fmt.Errorf("llmguard: marshal request: %w", err)
	}

	endpoint := c.baseURL
	if !strings.HasSuffix(endpoint, "/chat/completions") {
		endpoint += "/chat/completions"
	}

	httpReq, err := http.NewRequestWithContext(ctx, http.MethodPost, endpoint, bytes.NewReader(bodyBytes))
	if err != nil {
		return nori.ModelResponse{}, fmt.Errorf("llmguard: build request: %w", err)
	}
	httpReq.Header.Set("Content-Type", "application/json")
	if req.Stream {
		httpReq.Header.Set("Accept", "text/event-stream")
	} else {
		httpReq.Header.Set("Accept", "application/json")
	}
	if c.apiKey != "" {
		httpReq.Header.Set("Authorization", "Bearer "+c.apiKey)
	}

	httpResp, err := c.httpClient.Do(httpReq)
	if err != nil {
		if ctxErr := ctx.Err(); ctxErr != nil {
			return nori.ModelResponse{}, ctxErr
		}
		return nori.ModelResponse{}, fmt.Errorf("llmguard: request failed: %w", err)
	}
	defer httpResp.Body.Close()

	if httpResp.StatusCode < 200 || httpResp.StatusCode >= 300 {
		rawErr, _ := io.ReadAll(io.LimitReader(httpResp.Body, 4096))
		return nori.ModelResponse{}, &HTTPError{
			StatusCode: httpResp.StatusCode,
			Body:       observability.RedactText(strings.TrimSpace(string(rawErr)), 512),
		}
	}

	contentType := strings.ToLower(httpResp.Header.Get("Content-Type"))
	if strings.HasPrefix(contentType, "text/event-stream") {
		return c.parseSSEStream(ctx, httpResp.Body, model, onDelta)
	}
	return c.parseJSONResponse(httpResp.Body, model, onDelta)
}

func (c *OpenAICompatClient) parseJSONResponse(
	r io.Reader,
	requestedModel string,
	onDelta func(nori.ModelStreamDelta),
) (nori.ModelResponse, error) {
	raw, err := io.ReadAll(io.LimitReader(r, 16<<20))
	if err != nil {
		return nori.ModelResponse{}, fmt.Errorf("llmguard: read response body: %w", err)
	}
	var decoded openAIResponse
	if err := json.Unmarshal(raw, &decoded); err != nil {
		return nori.ModelResponse{}, fmt.Errorf("llmguard: decode response JSON: %w", err)
	}

	resp := nori.ModelResponse{}
	if len(decoded.Choices) > 0 {
		choice := decoded.Choices[0]
		resp.Text = choice.Message.Content
		resp.StopReason = choice.FinishReason
		if len(choice.Message.ToolCalls) > 0 {
			resp.ToolCalls = make([]nori.ModelToolCall, 0, len(choice.Message.ToolCalls))
			for _, tc := range choice.Message.ToolCalls {
				argsStr := decodeToolArgumentsFragment(tc.Function.Arguments)
				resp.ToolCalls = append(resp.ToolCalls, nori.ModelToolCall{
					ID:        tc.ID,
					Name:      tc.Function.Name,
					Arguments: normalizeJSONArguments(argsStr),
				})
			}
		}
	}

	respModel := decoded.Model
	if respModel == "" {
		respModel = requestedModel
	}
	resp.Usage = c.buildUsage(respModel, decoded.Usage)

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

type streamToolAcc struct {
	index int
	id    string
	name  string
	args  strings.Builder
}

func (c *OpenAICompatClient) parseSSEStream(
	ctx context.Context,
	r io.Reader,
	requestedModel string,
	onDelta func(nori.ModelStreamDelta),
) (nori.ModelResponse, error) {
	reader := bufio.NewReaderSize(r, 64*1024)
	var (
		textBuilder strings.Builder
		stopReason  string
		respModel   = requestedModel
		finalUsage  *openAIUsage
		toolMap     = make(map[int]*streamToolAcc)
		nextAutoIdx int
	)

	for {
		line, err := reader.ReadString('\n')
		if err != nil && !errors.Is(err, io.EOF) {
			if ctxErr := ctx.Err(); ctxErr != nil {
				return nori.ModelResponse{}, ctxErr
			}
			return nori.ModelResponse{}, fmt.Errorf("llmguard: read SSE stream: %w", err)
		}

		trimmed := strings.TrimRight(line, "\r\n")
		if strings.HasPrefix(trimmed, "data:") {
			payload := strings.TrimSpace(strings.TrimPrefix(trimmed, "data:"))
			if payload == "[DONE]" {
				break
			}
			if payload != "" {
				var chunk openAIStreamChunk
				if decErr := json.Unmarshal([]byte(payload), &chunk); decErr != nil {
					return nori.ModelResponse{}, fmt.Errorf("llmguard: decode SSE chunk: %w", decErr)
				}
				if chunk.Model != "" {
					respModel = chunk.Model
				}
				if chunk.Usage != nil {
					finalUsage = chunk.Usage
				}
				if len(chunk.Choices) > 0 {
					choice := chunk.Choices[0]
					if choice.FinishReason != "" {
						stopReason = choice.FinishReason
					}
					if choice.Delta.Content != "" {
						textBuilder.WriteString(choice.Delta.Content)
						if onDelta != nil {
							onDelta(nori.ModelStreamDelta{TextDelta: choice.Delta.Content})
						}
					}
					for _, tc := range choice.Delta.ToolCalls {
						idx := 0
						if tc.Index != nil {
							idx = *tc.Index
						} else if tc.ID != "" {
							idx = nextAutoIdx
							nextAutoIdx++
						} else if nextAutoIdx > 0 {
							idx = nextAutoIdx - 1
						}
						acc, ok := toolMap[idx]
						if !ok {
							acc = &streamToolAcc{index: idx}
							toolMap[idx] = acc
						}
						if tc.ID != "" {
							acc.id = tc.ID
						}
						if tc.Function.Name != "" {
							acc.name += tc.Function.Name
						}
						if len(tc.Function.Arguments) > 0 {
							acc.args.WriteString(decodeToolArgumentsFragment(tc.Function.Arguments))
						}
					}
				}
			}
		}

		if errors.Is(err, io.EOF) {
			break
		}
	}

	var toolCalls []nori.ModelToolCall
	if len(toolMap) > 0 {
		accs := make([]*streamToolAcc, 0, len(toolMap))
		for _, acc := range toolMap {
			accs = append(accs, acc)
		}
		slices.SortFunc(accs, func(a, b *streamToolAcc) int {
			return cmp.Compare(a.index, b.index)
		})
		toolCalls = make([]nori.ModelToolCall, 0, len(accs))
		for _, acc := range accs {
			tc := nori.ModelToolCall{
				ID:        acc.id,
				Name:      acc.name,
				Arguments: normalizeJSONArguments(acc.args.String()),
			}
			toolCalls = append(toolCalls, tc)
			if onDelta != nil {
				tcCopy := tc
				onDelta(nori.ModelStreamDelta{ToolCallDelta: &tcCopy})
			}
		}
	}

	if onDelta != nil {
		onDelta(nori.ModelStreamDelta{Done: true})
	}

	return nori.ModelResponse{
		Text:       textBuilder.String(),
		ToolCalls:  toolCalls,
		StopReason: stopReason,
		Usage:      c.buildUsage(respModel, finalUsage),
	}, nil
}

func (c *OpenAICompatClient) buildUsage(model string, u *openAIUsage) nori.ModelUsage {
	mu := nori.ModelUsage{
		Provider:      c.provider,
		Model:         model,
		BillingSource: c.billing,
	}
	if u != nil {
		mu.InputTokens = u.PromptTokens
		mu.OutputTokens = u.CompletionTokens
		if u.PromptTokensDetails != nil && u.PromptTokensDetails.CachedTokens > 0 {
			mu.CacheReadTokens = u.PromptTokensDetails.CachedTokens
		} else {
			mu.CacheReadTokens = u.CacheReadInputTokens
		}
		mu.CacheWriteTokens = u.CacheCreationInputToken
	}
	if costUSD, known := usage.EstimateCostUSD(
		mu.Provider,
		mu.Model,
		mu.InputTokens,
		mu.OutputTokens,
		mu.CacheReadTokens,
		mu.CacheWriteTokens,
	); known {
		mu.CostUSD = costUSD
		mu.CostKnown = true
	}
	return mu
}

func encodeMessages(msgs []nori.ChatMessage) []openAIMessage {
	out := make([]openAIMessage, 0, len(msgs))
	for _, msg := range msgs {
		wire := openAIMessage{
			Role:       string(msg.Role),
			Content:    msg.Content,
			Name:       msg.Name,
			ToolCallID: msg.ToolCallID,
		}
		if len(msg.ToolCalls) > 0 {
			wire.ToolCalls = make([]openAIToolCall, 0, len(msg.ToolCalls))
			for _, tc := range msg.ToolCalls {
				argsStr := strings.TrimSpace(string(tc.Arguments))
				if argsStr == "" {
					argsStr = "{}"
				}
				encodedArgs, _ := json.Marshal(argsStr)
				wire.ToolCalls = append(wire.ToolCalls, openAIToolCall{
					ID:   tc.ID,
					Type: "function",
					Function: openAIToolCallFunction{
						Name:      tc.Name,
						Arguments: encodedArgs,
					},
				})
			}
		}
		out = append(out, wire)
	}
	return out
}

func encodeTools(tools []nori.ToolSpec) []openAITool {
	if len(tools) == 0 {
		return nil
	}
	out := make([]openAITool, 0, len(tools))
	for _, tool := range tools {
		params := tool.Parameters
		if len(bytes.TrimSpace(params)) == 0 {
			params = json.RawMessage(`{"type":"object","properties":{}}`)
		}
		out = append(out, openAITool{
			Type: "function",
			Function: openAIToolFunction{
				Name:        tool.Name,
				Description: tool.Description,
				Parameters:  params,
			},
		})
	}
	return out
}

func decodeToolArgumentsFragment(raw json.RawMessage) string {
	trimmed := bytes.TrimSpace(raw)
	if len(trimmed) == 0 || bytes.Equal(trimmed, []byte("null")) {
		return ""
	}
	if trimmed[0] == '"' {
		var s string
		if err := json.Unmarshal(trimmed, &s); err == nil {
			return s
		}
	}
	return string(trimmed)
}

func normalizeJSONArguments(s string) json.RawMessage {
	trimmed := strings.TrimSpace(s)
	if trimmed == "" {
		return json.RawMessage("{}")
	}
	if json.Valid([]byte(trimmed)) {
		return json.RawMessage(trimmed)
	}
	encoded, err := json.Marshal(trimmed)
	if err != nil {
		return json.RawMessage("{}")
	}
	return json.RawMessage(encoded)
}
