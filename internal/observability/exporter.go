package observability

import (
	"context"
	"errors"
	"fmt"
	"net/url"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"go.opentelemetry.io/otel/attribute"
	"go.opentelemetry.io/otel/exporters/otlp/otlptrace/otlptracehttp"
	"go.opentelemetry.io/otel/sdk/resource"
	sdktrace "go.opentelemetry.io/otel/sdk/trace"
	"go.opentelemetry.io/otel/trace"
	"go.opentelemetry.io/otel/trace/noop"
)

// DefaultMonthlySpanCap is the local monthly OTLP span ceiling that keeps
// optional trace debugging safely below the Arize AX free-tier 25,000 cap.
const DefaultMonthlySpanCap int64 = 20000

const (
	defaultArizeOTLPEndpoint = "https://otlp.arize.com/v1/traces"
	maxSpanNameBytes         = 120
	maxAttrStringBytes       = 256
	maxContentAttrBytes      = 2048
)

// Config controls optional OpenInference OTLP trace export.
// Enabled defaults to false so zero spans or network calls occur unless
// explicitly opted in.
type Config struct {
	Enabled          bool
	Endpoint         string
	APIKey           string
	SpaceID          string
	ProjectName      string
	Environment      string
	CaptureContent   bool
	MonthlySpanCap   int64
	Now              func() time.Time
	ExtraCredentials []string
}

var allowlistedExactKeys = map[string]bool{
	"openinference.span.kind":     true,
	"openinference.project.name":  true,
	"session.id":                  true,
	"nori.namespace.id":           true,
	"nori.agent.id":               true,
	"nori.conversation.id":        true,
	"nori.turn.id":                true,
	"nori.task.id":                true,
	"nori.scope":                  true,
	"nori.call.scope":             true,
	"nori.input.id":               true,
	"nori.input.kind":             true,
	"nori.model.stop_reason":      true,
	"nori.model.cache_hit_ratio":  true,
	"nori.usage.billing":          true,
	"nori.usage.provider":         true,
	"nori.usage.model":            true,
	"nori.usage.request_status":   true,
	"nori.cost.usd":               true,
	"nori.cost.status":            true,
	"nori.error.category":         true,
	"nori.error.reason":           true,
	"tool.name":                   true,
	"error.type":                  true,
	"service.name":                true,
	"service.version":             true,
	"deployment.environment.name": true,
	"http.request.method":         true,
	"http.route":                  true,
	"http.response.status_code":   true,
}

func isAllowedAttributeKey(key string, captureContent bool) (allowed bool, isContent bool) {
	if key == "input.value" || key == "output.value" {
		return captureContent, true
	}
	if allowlistedExactKeys[key] {
		return true, false
	}
	if strings.HasPrefix(key, "nori.phase.") && strings.HasSuffix(key, "_ms") {
		return true, false
	}
	if strings.HasPrefix(key, "gen_ai.") {
		if strings.HasPrefix(key, "gen_ai.prompt") || strings.HasPrefix(key, "gen_ai.completion") {
			return captureContent, true
		}
		return true, false
	}
	if strings.HasPrefix(key, "llm.") {
		if strings.HasPrefix(key, "llm.input_messages") || strings.HasPrefix(key, "llm.output_messages") {
			return captureContent, true
		}
		return true, false
	}
	return false, false
}

func filterAttribute(kv attribute.KeyValue, captureContent bool, extraCreds []string) (attribute.KeyValue, bool) {
	key := string(kv.Key)
	allowed, isContent := isAllowedAttributeKey(key, captureContent)
	if !allowed {
		return attribute.KeyValue{}, false
	}
	switch kv.Value.Type() {
	case attribute.STRING:
		limit := maxAttrStringBytes
		if isContent {
			limit = maxContentAttrBytes
		}
		return attribute.String(key, redactTextWithExtra(kv.Value.AsString(), limit, extraCreds)), true
	case attribute.BOOL, attribute.INT64, attribute.FLOAT64:
		if isContent {
			return attribute.KeyValue{}, false
		}
		return kv, true
	default:
		return attribute.KeyValue{}, false
	}
}

type redactedSpan struct {
	sdktrace.ReadOnlySpan
	captureContent bool
	extraCreds     []string
}

func (s redactedSpan) Name() string {
	return redactTextWithExtra(s.ReadOnlySpan.Name(), maxSpanNameBytes, s.extraCreds)
}

func (s redactedSpan) Attributes() []attribute.KeyValue {
	attrs := s.ReadOnlySpan.Attributes()
	out := make([]attribute.KeyValue, 0, len(attrs))
	for _, attr := range attrs {
		if safe, ok := filterAttribute(attr, s.captureContent, s.extraCreds); ok {
			out = append(out, safe)
		}
	}
	return out
}

func (s redactedSpan) Events() []sdktrace.Event {
	return nil
}

func (s redactedSpan) Links() []sdktrace.Link {
	orig := s.ReadOnlySpan.Links()
	if len(orig) == 0 {
		return nil
	}
	links := make([]sdktrace.Link, len(orig))
	for i, link := range orig {
		links[i] = sdktrace.Link{
			SpanContext: link.SpanContext,
		}
	}
	return links
}

func (s redactedSpan) Status() sdktrace.Status {
	status := s.ReadOnlySpan.Status()
	status.Description = ""
	return status
}

var _ sdktrace.SpanExporter = (*RedactingExporter)(nil)

// RedactingExporter wraps an OTLP SpanExporter to strip non-allowlisted
// attributes, redact secrets/PII, drop raw span events and status messages,
// and enforce an atomic UTC-month span cap.
type RedactingExporter struct {
	inner          sdktrace.SpanExporter
	captureContent bool
	extraCreds     []string
	monthlyCap     int64
	now            func() time.Time

	mu            sync.Mutex
	currentMonth  string
	monthExported int64

	exportedCount   atomic.Int64
	droppedCapCount atomic.Int64
}

// NewRedactingExporter constructs a RedactingExporter wrapping inner with
// cfg's content capture, credential redaction, and monthly span cap settings.
func NewRedactingExporter(inner sdktrace.SpanExporter, cfg Config) *RedactingExporter {
	capLimit := cfg.MonthlySpanCap
	if capLimit <= 0 {
		capLimit = DefaultMonthlySpanCap
	}
	nowFn := cfg.Now
	if nowFn == nil {
		nowFn = func() time.Time { return time.Now().UTC() }
	}
	extra := make([]string, 0, len(cfg.ExtraCredentials)+1)
	extra = append(extra, cfg.ExtraCredentials...)
	if cfg.APIKey != "" {
		extra = append(extra, cfg.APIKey)
	}
	return &RedactingExporter{
		inner:          inner,
		captureContent: cfg.CaptureContent,
		extraCreds:     extra,
		monthlyCap:     capLimit,
		now:            nowFn,
	}
}

// ExportSpans redacts and filters spans, enforcing the UTC-month span cap
// before delegating to the inner exporter.
func (e *RedactingExporter) ExportSpans(ctx context.Context, spans []sdktrace.ReadOnlySpan) error {
	if len(spans) == 0 {
		return nil
	}

	month := e.now().UTC().Format("2006-01")
	e.mu.Lock()
	if e.currentMonth != month {
		e.currentMonth = month
		e.monthExported = 0
	}
	remaining := e.monthlyCap - e.monthExported
	if remaining <= 0 {
		e.mu.Unlock()
		e.droppedCapCount.Add(int64(len(spans)))
		return nil
	}
	batch := spans
	if int64(len(spans)) > remaining {
		dropped := int64(len(spans)) - remaining
		batch = spans[:remaining]
		e.monthExported += remaining
		e.mu.Unlock()
		e.droppedCapCount.Add(dropped)
	} else {
		e.monthExported += int64(len(spans))
		e.mu.Unlock()
	}

	filtered := make([]sdktrace.ReadOnlySpan, len(batch))
	for i, sp := range batch {
		filtered[i] = redactedSpan{
			ReadOnlySpan:   sp,
			captureContent: e.captureContent,
			extraCreds:     e.extraCreds,
		}
	}

	if e.inner == nil {
		e.exportedCount.Add(int64(len(filtered)))
		return nil
	}
	if err := e.inner.ExportSpans(ctx, filtered); err != nil {
		return err
	}
	e.exportedCount.Add(int64(len(filtered)))
	return nil
}

// Shutdown shuts down the underlying SpanExporter.
func (e *RedactingExporter) Shutdown(ctx context.Context) error {
	if e.inner == nil {
		return nil
	}
	return e.inner.Shutdown(ctx)
}

// ExportedCount returns the total number of spans exported across all calls.
func (e *RedactingExporter) ExportedCount() int64 {
	return e.exportedCount.Load()
}

// DroppedCapCount returns the total number of spans dropped due to reaching
// the monthly span cap.
func (e *RedactingExporter) DroppedCapCount() int64 {
	return e.droppedCapCount.Load()
}

// InitTracer initializes a TracerProvider according to cfg.
// When cfg.Enabled is false, it returns a no-op TracerProvider and performs
// zero network calls regardless of environment variables.
func InitTracer(ctx context.Context, cfg Config) (trace.TracerProvider, func(context.Context) error, error) {
	if !cfg.Enabled {
		return noop.NewTracerProvider(), func(context.Context) error { return nil }, nil
	}

	endpoint := strings.TrimSpace(cfg.Endpoint)
	if endpoint == "" {
		if strings.TrimSpace(cfg.APIKey) != "" {
			endpoint = defaultArizeOTLPEndpoint
		} else {
			return nil, nil, errors.New("observability: endpoint is required when tracing is enabled")
		}
	}
	parsed, err := url.Parse(endpoint)
	if err != nil || (parsed.Scheme != "http" && parsed.Scheme != "https") || parsed.Host == "" {
		return nil, nil, fmt.Errorf("observability: invalid OTLP endpoint %q", RedactText(endpoint, 128))
	}

	if cfg.APIKey != "" {
		RegisterCredentials(cfg.APIKey)
	}
	if len(cfg.ExtraCredentials) > 0 {
		RegisterCredentials(cfg.ExtraCredentials...)
	}

	opts := []otlptracehttp.Option{
		otlptracehttp.WithEndpointURL(endpoint),
		otlptracehttp.WithTimeout(5 * time.Second),
		otlptracehttp.WithRetry(otlptracehttp.RetryConfig{Enabled: false}),
	}
	headers := map[string]string{}
	if cfg.APIKey != "" {
		headers["arize-api-key"] = cfg.APIKey
	}
	if cfg.SpaceID != "" {
		headers["arize-space-id"] = cfg.SpaceID
	}
	if len(headers) > 0 {
		opts = append(opts, otlptracehttp.WithHeaders(headers))
	}

	otlpExporter, err := otlptracehttp.New(ctx, opts...)
	if err != nil {
		return nil, nil, fmt.Errorf("observability: create OTLP exporter: %w", err)
	}

	redacting := NewRedactingExporter(otlpExporter, cfg)

	env := strings.TrimSpace(cfg.Environment)
	if env == "" {
		env = "development"
	}
	resAttrs := []attribute.KeyValue{
		attribute.String("service.name", "nori"),
		attribute.String("deployment.environment.name", RedactText(env, 64)),
	}
	if project := strings.TrimSpace(cfg.ProjectName); project != "" {
		resAttrs = append(resAttrs, attribute.String("openinference.project.name", RedactText(project, 128)))
	}
	res := resource.NewWithAttributes("", resAttrs...)

	tp := sdktrace.NewTracerProvider(
		sdktrace.WithResource(res),
		sdktrace.WithBatcher(redacting),
	)
	return tp, tp.Shutdown, nil
}
