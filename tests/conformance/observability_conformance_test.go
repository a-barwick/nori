package conformance_test

import (
	"context"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"
	"unicode/utf8"

	"go.opentelemetry.io/otel/attribute"
	"go.opentelemetry.io/otel/codes"
	sdktrace "go.opentelemetry.io/otel/sdk/trace"
	"go.opentelemetry.io/otel/trace"

	"github.com/a-barwick/nori/internal/observability"
)

type captureSpanExporter struct {
	mu    sync.Mutex
	spans []sdktrace.ReadOnlySpan
}

func (c *captureSpanExporter) ExportSpans(_ context.Context, spans []sdktrace.ReadOnlySpan) error {
	c.mu.Lock()
	defer c.mu.Unlock()
	c.spans = append(c.spans, spans...)
	return nil
}

func (c *captureSpanExporter) Shutdown(_ context.Context) error { return nil }

func (c *captureSpanExporter) Snapshot() []sdktrace.ReadOnlySpan {
	c.mu.Lock()
	defer c.mu.Unlock()
	out := make([]sdktrace.ReadOnlySpan, len(c.spans))
	copy(out, c.spans)
	return out
}

func TestObservabilityRedactorAndSpanCap(t *testing.T) {
	t.Run("DefaultMonthlySpanCapIs20000", func(t *testing.T) {
		if observability.DefaultMonthlySpanCap != 20000 {
			t.Fatalf("DefaultMonthlySpanCap = %d, want 20000", observability.DefaultMonthlySpanCap)
		}
	})

	t.Run("InitTracerDisabledIsNoOpEvenWithArizeEnv", func(t *testing.T) {
		var hitCount atomic.Int64
		srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			hitCount.Add(1)
			w.WriteHeader(http.StatusOK)
		}))
		defer srv.Close()

		t.Setenv("ARIZE_API_KEY", "arize-secret-should-not-enable-export")

		ctx := context.Background()
		tp, shutdown, err := observability.InitTracer(ctx, observability.Config{
			Enabled:  false,
			Endpoint: srv.URL,
			APIKey:   "arize-secret-should-not-enable-export",
			SpaceID:  "space-1",
		})
		if err != nil {
			t.Fatalf("InitTracer(Enabled=false) failed: %v", err)
		}
		if tp == nil || shutdown == nil {
			t.Fatalf("InitTracer returned nil provider or shutdown")
		}

		tr := tp.Tracer("nori.conformance")
		_, span := tr.Start(ctx, "disabled-span")
		if span.IsRecording() {
			t.Fatalf("expected non-recording no-op span when Enabled=false")
		}
		span.End()

		if err := shutdown(ctx); err != nil {
			t.Fatalf("shutdown failed: %v", err)
		}
		if hitCount.Load() != 0 {
			t.Fatalf("disabled tracer made %d network requests, want 0", hitCount.Load())
		}
	})

	t.Run("RedactTextStripsSecretsTokensKeysJWTsAndEmails", func(t *testing.T) {
		registeredSecret := "nori_registered_secret_9876543210"
		observability.RegisterCredentials(registeredSecret)

		jwt := "eyJhbGciOiJIUzI1NiIsInR5cCI6IkpXVCJ9.eyJzdWIiOiIxMjM0NTY3ODkwIn0.dozjgNryP4J3jVmNHl0w5N_XgL0n3I9PlFUP0THsR8U"
		openAIKey := "sk-proj-1234567890abcdefghijklmnopqrstuvwxyz1234"
		anthropicKey := "sk-ant-api03-1234567890abcdefghijklmnopqrstuvwxyz"
		googleKey := "AIzaSyD1234567890abcdefghijklmnopqrstuvwx"
		githubKey := "ghp_1234567890abcdefghijklmnopqrstuvwxyz"
		bearer := "Bearer my-live-bearer-token-value-12345"
		email := "user.test@example.com"

		raw := strings.Join([]string{
			"reg=" + registeredSecret,
			"auth=" + bearer,
			"openai=" + openAIKey,
			"anthropic=" + anthropicKey,
			"google=" + googleKey,
			"github=" + githubKey,
			"jwt=" + jwt,
			"email=" + email,
		}, " | ")

		redacted := observability.RedactText(raw, 4096)

		leaks := []string{
			registeredSecret,
			"my-live-bearer-token-value-12345",
			openAIKey,
			anthropicKey,
			googleKey,
			githubKey,
			jwt,
			email,
		}
		for _, secret := range leaks {
			if strings.Contains(redacted, secret) {
				t.Errorf("RedactText leaked sensitive value %q in output %q", secret, redacted)
			}
		}

		// Truncation preserves valid UTF-8.
		multibyte := strings.Repeat("こんにちは世界", 10)
		truncated := observability.RedactText(multibyte, 16)
		if !utf8.ValidString(truncated) {
			t.Fatalf("RedactText produced invalid UTF-8: %q", truncated)
		}
		if len(truncated) > 16 {
			t.Fatalf("RedactText exceeded byte limit 16: len=%d (%q)", len(truncated), truncated)
		}
	})

	t.Run("RedactingExporterAllowlistAndCaptureContent", func(t *testing.T) {
		ctx := context.Background()
		now := time.Date(2026, 6, 15, 12, 0, 0, 0, time.UTC)
		extraSecret := "extra_per_exporter_secret_424242"

		runExport := func(captureContent bool) sdktrace.ReadOnlySpan {
			inner := &captureSpanExporter{}
			redactor := observability.NewRedactingExporter(inner, observability.Config{
				CaptureContent:   captureContent,
				MonthlySpanCap:   100,
				Now:              func() time.Time { return now },
				ExtraCredentials: []string{extraSecret},
			})
			tp := sdktrace.NewTracerProvider(sdktrace.WithSyncer(redactor))
			defer func() { _ = tp.Shutdown(ctx) }()

			tr := tp.Tracer("nori.conformance")
			_, span := tr.Start(ctx, "call Bearer secret-in-span-name "+extraSecret)
			span.SetAttributes(
				attribute.String("openinference.span.kind", "LLM"),
				attribute.String("nori.namespace.id", "ns_obs"),
				attribute.String("nori.agent.id", "agent_obs"),
				attribute.String("tool.name", "search sk-1234567890abcdefghijklmnop"),
				attribute.String("input.value", "user email alice@example.com secret "+extraSecret),
				attribute.String("output.value", "reply token ghp_1234567890abcdefghijklmnopqrstuvwxyz"),
				attribute.String("disallowed.secret_attr", "must-be-dropped"),
				attribute.String("http.request.header.authorization", "Bearer super-secret"),
			)
			span.AddEvent("raw.event.with.secret", trace.WithAttributes(attribute.String("payload", extraSecret)))
			span.SetStatus(codes.Error, "failed with Bearer status-secret-token")
			span.End()

			spans := inner.Snapshot()
			if len(spans) != 1 {
				t.Fatalf("expected 1 exported span, got %d", len(spans))
			}
			return spans[0]
		}

		// 1. CaptureContent == false: drops input.value / output.value AND disallowed attrs.
		spNoContent := runExport(false)
		if strings.Contains(spNoContent.Name(), "secret-in-span-name") || strings.Contains(spNoContent.Name(), extraSecret) {
			t.Fatalf("span name leaked secret: %q", spNoContent.Name())
		}
		if len(spNoContent.Events()) != 0 {
			t.Fatalf("expected raw span events to be dropped, got %d", len(spNoContent.Events()))
		}
		if strings.Contains(spNoContent.Status().Description, "status-secret-token") {
			t.Fatalf("span status description leaked secret: %q", spNoContent.Status().Description)
		}

		attrsNoContent := map[string]string{}
		for _, kv := range spNoContent.Attributes() {
			attrsNoContent[string(kv.Key)] = kv.Value.Emit()
		}
		if attrsNoContent["openinference.span.kind"] != "LLM" || attrsNoContent["nori.namespace.id"] != "ns_obs" {
			t.Fatalf("allowlisted attributes missing: %+v", attrsNoContent)
		}
		if strings.Contains(attrsNoContent["tool.name"], "sk-1234567890abcdefghijklmnop") {
			t.Fatalf("allowlisted attribute leaked API key: %q", attrsNoContent["tool.name"])
		}
		for _, forbidden := range []string{"disallowed.secret_attr", "http.request.header.authorization", "input.value", "output.value"} {
			if _, ok := attrsNoContent[forbidden]; ok {
				t.Errorf("attribute %q should have been stripped when CaptureContent=false", forbidden)
			}
		}

		// 2. CaptureContent == true: includes input.value / output.value, strictly redacted.
		spWithContent := runExport(true)
		attrsWithContent := map[string]string{}
		for _, kv := range spWithContent.Attributes() {
			attrsWithContent[string(kv.Key)] = kv.Value.Emit()
		}
		inVal, hasIn := attrsWithContent["input.value"]
		outVal, hasOut := attrsWithContent["output.value"]
		if !hasIn || !hasOut {
			t.Fatalf("expected input.value and output.value when CaptureContent=true, got %+v", attrsWithContent)
		}
		if strings.Contains(inVal, "alice@example.com") || strings.Contains(inVal, extraSecret) {
			t.Fatalf("input.value leaked secret/email: %q", inVal)
		}
		if strings.Contains(outVal, "ghp_1234567890abcdefghijklmnopqrstuvwxyz") {
			t.Fatalf("output.value leaked github token: %q", outVal)
		}
		if _, ok := attrsWithContent["disallowed.secret_attr"]; ok {
			t.Fatalf("disallowed attribute was not stripped when CaptureContent=true")
		}
	})

	t.Run("MonthlySpanCapEnforcedAndResetsOnNewMonth", func(t *testing.T) {
		ctx := context.Background()
		var mu sync.Mutex
		now := time.Date(2026, 3, 28, 23, 0, 0, 0, time.UTC)
		clock := func() time.Time {
			mu.Lock()
			defer mu.Unlock()
			return now
		}

		inner := &captureSpanExporter{}
		redactor := observability.NewRedactingExporter(inner, observability.Config{
			MonthlySpanCap: 5,
			Now:            clock,
		})
		tp := sdktrace.NewTracerProvider(sdktrace.WithSyncer(redactor))
		defer func() { _ = tp.Shutdown(ctx) }()

		tr := tp.Tracer("nori.conformance.cap")

		// Emit 8 spans in March -> strictly 5 exported, 3 dropped.
		for i := 0; i < 8; i++ {
			_, sp := tr.Start(ctx, "march-span")
			sp.End()
		}

		if got := len(inner.Snapshot()); got != 5 {
			t.Fatalf("March inner exported spans = %d, want 5", got)
		}
		if got := redactor.ExportedCount(); got != 5 {
			t.Fatalf("March ExportedCount() = %d, want 5", got)
		}
		if got := redactor.DroppedCapCount(); got != 3 {
			t.Fatalf("March DroppedCapCount() = %d, want 3", got)
		}

		// Roll virtual clock to April -> monthly cap resets cleanly!
		mu.Lock()
		now = time.Date(2026, 4, 1, 0, 0, 1, 0, time.UTC)
		mu.Unlock()

		for i := 0; i < 3; i++ {
			_, sp := tr.Start(ctx, "april-span")
			sp.End()
		}

		if got := len(inner.Snapshot()); got != 8 {
			t.Fatalf("April total inner exported spans = %d, want 8 (5 March + 3 April)", got)
		}
		if got := redactor.DroppedCapCount(); got != 3 {
			t.Fatalf("April DroppedCapCount() = %d, want 3 (no new drops after reset)", got)
		}
	})
}
