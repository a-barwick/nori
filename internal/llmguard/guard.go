package llmguard

import (
	"cmp"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"net/url"
	"slices"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/a-barwick/nori/internal/observability"
	"github.com/a-barwick/nori/internal/usage"
	"github.com/a-barwick/nori/pkg/nori"
	"github.com/google/uuid"
)

// Config controls llmguard rate limits, concurrency caps, duplicate storm
// detection, circuit breakers, timeouts, and test live-call blocking.
type Config struct {
	Now                           func() time.Time
	MaxTimeout                    time.Duration
	LocalMaxTimeout               time.Duration
	GlobalMaxPerMinute            int
	GlobalMaxInFlight             int
	LocalMaxInFlight              int
	DuplicateWindow               time.Duration
	DuplicateMax                  int
	AbortBreakerThreshold         int
	ProviderErrorBreakerThreshold int
	BreakerCooldown               time.Duration
	AllowLiveInTest               bool
}

func normalizeConfig(cfg Config) Config {
	if cfg.Now == nil {
		cfg.Now = func() time.Time { return time.Now().UTC() }
	}
	if cfg.MaxTimeout <= 0 {
		cfg.MaxTimeout = 3 * time.Minute
	}
	if cfg.LocalMaxTimeout <= 0 {
		cfg.LocalMaxTimeout = max(cfg.MaxTimeout, 3*time.Minute+30*time.Second)
	}
	if cfg.GlobalMaxPerMinute <= 0 {
		cfg.GlobalMaxPerMinute = 240
	}
	if cfg.GlobalMaxInFlight <= 0 {
		cfg.GlobalMaxInFlight = 64
	}
	if cfg.DuplicateWindow <= 0 {
		cfg.DuplicateWindow = 5 * time.Minute
	}
	if cfg.DuplicateMax <= 0 {
		cfg.DuplicateMax = 4
	}
	if cfg.AbortBreakerThreshold <= 0 {
		cfg.AbortBreakerThreshold = 3
	}
	if cfg.ProviderErrorBreakerThreshold <= 0 {
		cfg.ProviderErrorBreakerThreshold = 5
	}
	if cfg.BreakerCooldown <= 0 {
		cfg.BreakerCooldown = 30 * time.Second
	}
	return cfg
}

type breakerState struct {
	consecutiveAborts int
	consecutiveErrors int
	openUntil         time.Time
	halfOpen          bool
}

// Guard enforces safety limits around every outbound model invocation.
type Guard struct {
	cfg Config

	mu             sync.Mutex
	globalMinute   []time.Time
	targetMinute   map[string][]time.Time
	targetHour     map[string][]time.Time
	dupHistory     map[string][]time.Time
	breakers       map[string]*breakerState
	globalInFlight int
	localInFlight  int
	targetInFlight map[string]int
}

// New constructs a Guard with normalized defaults.
func New(cfg Config) *Guard {
	return &Guard{
		cfg:            normalizeConfig(cfg),
		targetMinute:   make(map[string][]time.Time),
		targetHour:     make(map[string][]time.Time),
		dupHistory:     make(map[string][]time.Time),
		breakers:       make(map[string]*breakerState),
		targetInFlight: make(map[string]int),
	}
}

func (g *Guard) now() time.Time {
	return g.cfg.Now().UTC()
}

// IsLoopbackURL reports whether rawURL is a well-formed http or https URL
// whose host is strictly 127.0.0.1, localhost, or ::1.
func IsLoopbackURL(rawURL string) bool {
	trimmed := strings.TrimSpace(rawURL)
	if trimmed == "" {
		return false
	}
	u, err := url.Parse(trimmed)
	if err != nil || u.Opaque != "" || u.Host == "" {
		return false
	}
	scheme := strings.ToLower(u.Scheme)
	if scheme != "http" && scheme != "https" {
		return false
	}
	host := strings.ToLower(u.Hostname())
	return host == "127.0.0.1" || host == "localhost" || host == "::1"
}

// SortToolSpecs returns a new slice of ToolSpec sorted deterministically by
// Name (with Description as tie-breaker) so prompt cache prefixes remain stable.
func SortToolSpecs(tools []nori.ToolSpec) []nori.ToolSpec {
	if len(tools) == 0 {
		return nil
	}
	sorted := make([]nori.ToolSpec, len(tools))
	copy(sorted, tools)
	slices.SortFunc(sorted, func(a, b nori.ToolSpec) int {
		if order := cmp.Compare(a.Name, b.Name); order != 0 {
			return order
		}
		return cmp.Compare(a.Description, b.Description)
	})
	return sorted
}

// Execute runs a guarded model call, enforcing test live-call blocking,
// circuit breakers, concurrency and rate limits, duplicate storm detection,
// deterministic tool ordering, pre-call QuotaGate reservation, and guaranteed
// quota settlement + usage recording.
func (g *Guard) Execute(
	ctx context.Context,
	scope nori.Scope,
	resolved nori.ResolvedModel,
	req nori.ModelRequest,
	quota nori.QuotaGate,
	onDelta func(nori.ModelStreamDelta),
) (nori.ModelResponse, error) {
	if len(resolved.Credentials) > 0 {
		observability.RegisterCredentials(resolved.Credentials...)
	}

	endpoint := resolved.EndpointURL
	if endpoint == "" {
		if oc, ok := resolved.Client.(*OpenAICompatClient); ok {
			endpoint = oc.BaseURL()
		}
	}
	if testing.Testing() && !g.cfg.AllowLiveInTest && endpoint != "" && !IsLoopbackURL(endpoint) {
		return nori.ModelResponse{}, nori.ErrLiveCallBlocked
	}
	if resolved.Client == nil {
		return nori.ModelResponse{}, errors.New("llmguard: resolved model client is nil")
	}

	req.Tools = SortToolSpecs(req.Tools)
	if req.Model == "" && resolved.Model != "" {
		req.Model = resolved.Model
	}
	req.ReasoningEffort = sanitizeReasoningEffort(req.ReasoningEffort)
	if req.ReasoningEffort == "" {
		req.ReasoningEffort = sanitizeReasoningEffort(resolved.ReasoningEffort)
	}

	provider := resolved.Provider
	model := req.Model
	if model == "" {
		model = resolved.Model
	}
	billing := resolved.BillingSource
	if billing == "" {
		if usage.IsLocalModel(provider, model) {
			billing = nori.BillingLocal
		} else {
			billing = nori.BillingPlatform
		}
	}
	isLocal := billing == nori.BillingLocal || usage.IsLocalModel(provider, model)

	fingerprint, inputBytes := fingerprintRequest(scope, provider, model, req)
	targetKey := scope.NamespaceID + "\x00" + scope.AgentID + "\x00" + req.Scope
	breakerKey := provider + "\x00" + model

	now := g.now()
	if err := g.admit(now, targetKey, breakerKey, fingerprint, resolved.RatePolicy, isLocal); err != nil {
		return nori.ModelResponse{}, err
	}
	defer g.releaseInFlight(targetKey, isLocal)

	var (
		reservation nori.QuotaReservation
		estUSD      float64
	)
	if quota != nil {
		estInputTokens := int64(max((inputBytes+2)/3, 64))
		estOutputTokens := int64(req.MaxOutputTokens)
		if estOutputTokens <= 0 {
			estOutputTokens = 1024
		}
		estTotalTokens := estInputTokens + estOutputTokens
		if billing != nori.BillingLocal {
			estUSD = usage.EstimateRequestUSD(provider, model, inputBytes, req.MaxOutputTokens)
		}

		qReq := nori.QuotaRequest{
			NamespaceID:     scope.NamespaceID,
			AgentID:         scope.AgentID,
			WindowBucket:    usage.WindowBucket(now, resolved.RatePolicy.WindowDuration),
			WindowDuration:  resolved.RatePolicy.WindowDuration,
			ReservationID:   "res_" + uuid.NewString(),
			EstimatedUSD:    estUSD,
			MaxUSD:          resolved.RatePolicy.MaxEstimatedUSD,
			EstimatedTokens: estTotalTokens,
			MaxTokens:       resolved.RatePolicy.MaxTokens,
			EstimatedCalls:  1,
			MaxCalls:        resolved.RatePolicy.MaxCalls,
		}
		var err error
		reservation, err = quota.Reserve(ctx, qReq)
		if err != nil {
			return nori.ModelResponse{}, err
		}
	}

	timeout := g.cfg.MaxTimeout
	if isLocal && g.cfg.LocalMaxTimeout > 0 {
		timeout = g.cfg.LocalMaxTimeout
	}
	callCtx := ctx
	var cancel context.CancelFunc
	if timeout > 0 {
		callCtx, cancel = context.WithTimeout(ctx, timeout)
		defer cancel()
	}

	resp, callErr := resolved.Client.Complete(callCtx, req, onDelta)

	endNow := g.now()
	g.recordBreakerOutcome(breakerKey, callErr, endNow)

	if resp.Usage.Provider == "" {
		resp.Usage.Provider = provider
	}
	if resp.Usage.Model == "" {
		resp.Usage.Model = model
	}
	if resp.Usage.BillingSource == "" {
		resp.Usage.BillingSource = billing
	}
	if !resp.Usage.CostKnown {
		if costUSD, known := usage.EstimateCostUSD(
			resp.Usage.Provider,
			resp.Usage.Model,
			resp.Usage.InputTokens,
			resp.Usage.OutputTokens,
			resp.Usage.CacheReadTokens,
			resp.Usage.CacheWriteTokens,
		); known {
			resp.Usage.CostUSD = costUSD
			resp.Usage.CostKnown = true
		}
	}

	if quota != nil {
		settleCtx, settleCancel := context.WithTimeout(context.WithoutCancel(ctx), 5*time.Second)
		defer settleCancel()

		actualTokens := resp.Usage.InputTokens + resp.Usage.OutputTokens
		actualUSD := resp.Usage.CostUSD
		if callErr != nil && actualTokens == 0 {
			actualUSD = 0
		}

		_ = quota.Settle(settleCtx, nori.QuotaSettlement{
			ReservationID: reservation.ID,
			NamespaceID:   scope.NamespaceID,
			AgentID:       scope.AgentID,
			WindowBucket:  reservation.WindowBucket,
			ActualUSD:     actualUSD,
			ActualTokens:  actualTokens,
			Success:       callErr == nil,
		})

		status := "succeeded"
		switch {
		case callErr == nil:
			status = "succeeded"
		case errors.Is(callErr, context.Canceled):
			status = "cancelled"
		case errors.Is(callErr, context.DeadlineExceeded):
			status = "timeout"
		default:
			status = "failed"
		}

		var turnID, taskID string
		if req.Metadata != nil {
			turnID = req.Metadata["turn_id"]
			taskID = req.Metadata["task_id"]
		}

		_ = quota.RecordUsage(settleCtx, nori.UsageRecord{
			NamespaceID:      scope.NamespaceID,
			AgentID:          scope.AgentID,
			ActorID:          scope.ActorID,
			ConversationID:   scope.ConversationID,
			TurnID:           turnID,
			TaskID:           taskID,
			Scope:            req.Scope,
			Provider:         resp.Usage.Provider,
			Model:            resp.Usage.Model,
			BillingSource:    resp.Usage.BillingSource,
			InputTokens:      resp.Usage.InputTokens,
			OutputTokens:     resp.Usage.OutputTokens,
			CacheReadTokens:  resp.Usage.CacheReadTokens,
			CacheWriteTokens: resp.Usage.CacheWriteTokens,
			EstimatedUSD:     estUSD,
			CostUSD:          actualUSD,
			CostKnown:        resp.Usage.CostKnown,
			RequestStatus:    status,
			CreatedAt:        endNow,
		})
	}

	return resp, callErr
}

func (g *Guard) admit(
	now time.Time,
	targetKey string,
	breakerKey string,
	fingerprint string,
	policy nori.RatePolicy,
	isLocal bool,
) error {
	g.mu.Lock()
	defer g.mu.Unlock()

	// 1. Circuit breaker check.
	if b, ok := g.breakers[breakerKey]; ok && !b.openUntil.IsZero() {
		if now.Before(b.openUntil) {
			return nori.ErrCircuitOpen
		}
		// Cooldown elapsed: allow a half-open probe call.
		b.openUntil = time.Time{}
		b.consecutiveAborts = 0
		b.consecutiveErrors = 0
		b.halfOpen = true
	}

	// 2. In-flight concurrency limits.
	if g.cfg.GlobalMaxInFlight > 0 && g.globalInFlight >= g.cfg.GlobalMaxInFlight {
		return nori.ErrConcurrencyLimited
	}
	if isLocal && g.cfg.LocalMaxInFlight > 0 && g.localInFlight >= g.cfg.LocalMaxInFlight {
		return nori.ErrConcurrencyLimited
	}
	if policy.MaxInFlight > 0 && g.targetInFlight[targetKey] >= policy.MaxInFlight {
		return nori.ErrConcurrencyLimited
	}

	// 3. Sliding-window rate limits.
	minuteCutoff := now.Add(-time.Minute)
	g.globalMinute = pruneBefore(g.globalMinute, minuteCutoff)
	if g.cfg.GlobalMaxPerMinute > 0 && len(g.globalMinute) >= g.cfg.GlobalMaxPerMinute {
		return nori.ErrRateLimited
	}

	tMin := pruneBefore(g.targetMinute[targetKey], minuteCutoff)
	if len(tMin) == 0 {
		delete(g.targetMinute, targetKey)
	} else {
		g.targetMinute[targetKey] = tMin
	}
	if policy.MaxPerMinute > 0 && len(tMin) >= policy.MaxPerMinute {
		return nori.ErrRateLimited
	}

	hourCutoff := now.Add(-time.Hour)
	tHour := pruneBefore(g.targetHour[targetKey], hourCutoff)
	if len(tHour) == 0 {
		delete(g.targetHour, targetKey)
	} else {
		g.targetHour[targetKey] = tHour
	}
	if policy.MaxPerHour > 0 && len(tHour) >= policy.MaxPerHour {
		return nori.ErrRateLimited
	}

	// 4. Duplicate storm detection.
	dupCutoff := now.Add(-g.cfg.DuplicateWindow)
	dups := pruneBefore(g.dupHistory[fingerprint], dupCutoff)
	if len(dups) == 0 {
		delete(g.dupHistory, fingerprint)
	} else {
		g.dupHistory[fingerprint] = dups
	}
	if g.cfg.DuplicateMax > 0 && len(dups) >= g.cfg.DuplicateMax {
		return nori.ErrDuplicateStorm
	}

	// Commit admission state.
	g.globalInFlight++
	if isLocal {
		g.localInFlight++
	}
	g.targetInFlight[targetKey]++
	g.globalMinute = append(g.globalMinute, now)
	g.targetMinute[targetKey] = append(tMin, now)
	g.targetHour[targetKey] = append(tHour, now)
	g.dupHistory[fingerprint] = append(dups, now)
	return nil
}

func (g *Guard) releaseInFlight(targetKey string, isLocal bool) {
	g.mu.Lock()
	defer g.mu.Unlock()

	if g.globalInFlight > 0 {
		g.globalInFlight--
	}
	if isLocal && g.localInFlight > 0 {
		g.localInFlight--
	}
	if n := g.targetInFlight[targetKey]; n <= 1 {
		delete(g.targetInFlight, targetKey)
	} else {
		g.targetInFlight[targetKey] = n - 1
	}
}

func (g *Guard) recordBreakerOutcome(breakerKey string, err error, now time.Time) {
	g.mu.Lock()
	defer g.mu.Unlock()

	b := g.breakers[breakerKey]
	if err == nil {
		if b != nil {
			b.consecutiveAborts = 0
			b.consecutiveErrors = 0
			b.openUntil = time.Time{}
			b.halfOpen = false
		}
		return
	}

	if b == nil {
		b = &breakerState{}
		g.breakers[breakerKey] = b
	}

	isAbort := errors.Is(err, context.Canceled) || errors.Is(err, context.DeadlineExceeded)
	if isAbort {
		b.consecutiveAborts++
		if b.halfOpen || (g.cfg.AbortBreakerThreshold > 0 && b.consecutiveAborts >= g.cfg.AbortBreakerThreshold) {
			b.openUntil = now.Add(g.cfg.BreakerCooldown)
			b.halfOpen = false
		}
		return
	}

	b.consecutiveErrors++
	if b.halfOpen || (g.cfg.ProviderErrorBreakerThreshold > 0 && b.consecutiveErrors >= g.cfg.ProviderErrorBreakerThreshold) {
		b.openUntil = now.Add(g.cfg.BreakerCooldown)
		b.halfOpen = false
	}
}

func pruneBefore(ts []time.Time, cutoff time.Time) []time.Time {
	if len(ts) == 0 {
		return nil
	}
	i := 0
	for i < len(ts) && ts[i].Before(cutoff) {
		i++
	}
	if i == 0 {
		return ts
	}
	if i == len(ts) {
		return nil
	}
	return append(ts[:0], ts[i:]...)
}

type fingerprintPayload struct {
	NamespaceID     string             `json:"namespace_id"`
	AgentID         string             `json:"agent_id"`
	ConversationID  string             `json:"conversation_id"`
	Scope           string             `json:"scope"`
	Provider        string             `json:"provider"`
	Model           string             `json:"model"`
	ReasoningEffort string             `json:"reasoning_effort,omitempty"`
	Messages        []nori.ChatMessage `json:"messages"`
	Tools           []nori.ToolSpec    `json:"tools"`
	Temperature     *float64           `json:"temperature,omitempty"`
	MaxOutputTokens int                `json:"max_output_tokens,omitempty"`
}

func fingerprintRequest(scope nori.Scope, provider, model string, req nori.ModelRequest) (string, int) {
	payload := fingerprintPayload{
		NamespaceID:     scope.NamespaceID,
		AgentID:         scope.AgentID,
		ConversationID:  scope.ConversationID,
		Scope:           req.Scope,
		Provider:        provider,
		Model:           model,
		ReasoningEffort: req.ReasoningEffort,
		Messages:        req.Messages,
		Tools:           req.Tools,
		Temperature:     req.Temperature,
		MaxOutputTokens: req.MaxOutputTokens,
	}
	raw, err := json.Marshal(payload)
	if err != nil {
		raw = []byte(scope.NamespaceID + "\x00" + scope.AgentID + "\x00" + provider + "\x00" + model + "\x00" + req.ReasoningEffort)
	}
	sum := sha256.Sum256(raw)
	return hex.EncodeToString(sum[:]), len(raw)
}

func sanitizeReasoningEffort(raw string) string {
	switch strings.ToLower(strings.TrimSpace(raw)) {
	case "off", "none":
		return "off"
	case "minimal":
		return "minimal"
	case "low":
		return "low"
	case "medium":
		return "medium"
	case "high":
		return "high"
	case "xhigh", "max":
		return "xhigh"
	default:
		return ""
	}
}
