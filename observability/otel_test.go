package observability

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"log/slog"
	"net/http"
	"strings"
	"testing"
	"time"

	"go.opentelemetry.io/otel"
	"go.opentelemetry.io/otel/propagation"
	sdktrace "go.opentelemetry.io/otel/sdk/trace"
	"go.opentelemetry.io/otel/sdk/trace/tracetest"
	"go.opentelemetry.io/otel/trace/noop"
)

func restoreOTelGlobals(t *testing.T) {
	t.Helper()
	prevTP := otel.GetTracerProvider()
	prevProp := otel.GetTextMapPropagator()
	prevLogger := slog.Default()
	t.Cleanup(func() {
		otel.SetTracerProvider(prevTP)
		otel.SetTextMapPropagator(prevProp)
		slog.SetDefault(prevLogger)
	})
}

func TestInit_NoOpWhenEndpointUnset(t *testing.T) {
	restoreOTelGlobals(t)

	t.Setenv("OTEL_EXPORTER_OTLP_TRACES_ENDPOINT", "")
	t.Setenv("OTEL_EXPORTER_OTLP_ENDPOINT", "")
	t.Setenv("OTEL_SERVICE_NAME", "")
	t.Setenv("OTEL_RESOURCE_ATTRIBUTES", "")
	t.Setenv("OTEL_PROPAGATORS", "")
	t.Setenv("TENANT_ID", "tenant-noop")

	shutdown, err := Init(context.Background())
	if err != nil {
		t.Fatalf("Init returned unexpected error: %v", err)
	}
	if shutdown == nil {
		t.Fatal("expected non-nil shutdown function")
	}

	if _, isNoop := otel.GetTracerProvider().(noop.TracerProvider); !isNoop {
		t.Fatalf("expected noop.TracerProvider when no OTLP endpoint is set, got %T", otel.GetTracerProvider())
	}

	if got := ServiceName(); got != DefaultServiceName {
		t.Errorf("ServiceName() = %q, want %q", got, DefaultServiceName)
	}
	if got := TenantID(); got != "tenant-noop" {
		t.Errorf("TenantID() = %q, want %q", got, "tenant-noop")
	}

	// W3C TraceContext + Baggage propagator must still be registered and functional.
	const incomingTraceID = "4bf92f3577b34da6a3ce929d0e0e4736"
	const incomingSpanID = "00f067aa0ba902b7"
	inHeaders := http.Header{}
	inHeaders.Set("traceparent", "00-"+incomingTraceID+"-"+incomingSpanID+"-01")
	inHeaders.Set("baggage", "tenant.id=tenant-noop")

	extracted := otel.GetTextMapPropagator().Extract(context.Background(), propagation.HeaderCarrier(inHeaders))
	if got := TraceIDFromContext(extracted); got != incomingTraceID {
		t.Errorf("TraceIDFromContext() = %q, want %q", got, incomingTraceID)
	}
	if got := SpanIDFromContext(extracted); got != incomingSpanID {
		t.Errorf("SpanIDFromContext() = %q, want %q", got, incomingSpanID)
	}

	outHeaders := http.Header{}
	otel.GetTextMapPropagator().Inject(extracted, propagation.HeaderCarrier(outHeaders))
	if got := outHeaders.Get("traceparent"); !strings.Contains(got, incomingTraceID) {
		t.Errorf("injected traceparent = %q, expected trace ID %q", got, incomingTraceID)
	}
	if got := outHeaders.Get("baggage"); !strings.Contains(got, "tenant.id=tenant-noop") {
		t.Errorf("injected baggage = %q, expected tenant.id=tenant-noop", got)
	}

	if err := shutdown(context.Background()); err != nil {
		t.Errorf("noop shutdown returned error: %v", err)
	}
}

func TestInit_FailOpenWithUnreachableCollector(t *testing.T) {
	restoreOTelGlobals(t)

	t.Setenv("OTEL_EXPORTER_OTLP_TRACES_ENDPOINT", "http://127.0.0.1:1/v1/traces")
	t.Setenv("OTEL_EXPORTER_OTLP_TRACES_PROTOCOL", "http/protobuf")
	t.Setenv("OTEL_SERVICE_NAME", "ifritah-frontend-test")
	t.Setenv("OTEL_RESOURCE_ATTRIBUTES", "tenant.id=acme,deployment.environment=staging")
	t.Setenv("OTEL_TRACES_SAMPLER", "always_on")

	shutdown, err := Init(context.Background())
	if err != nil {
		t.Fatalf("Init should not fail when collector is unreachable: %v", err)
	}
	if got := ServiceName(); got != "ifritah-frontend-test" {
		t.Errorf("ServiceName() = %q, want ifritah-frontend-test", got)
	}
	if got := TenantID(); got != "acme" {
		t.Errorf("TenantID() = %q, want acme", got)
	}

	// Creating and ending a span must not block even when collector is down.
	start := time.Now()
	ctx, span := otel.Tracer("test").Start(context.Background(), "fast-op")
	if TraceIDFromContext(ctx) == "" || SpanIDFromContext(ctx) == "" {
		t.Error("expected active SDK span to generate trace_id and span_id")
	}
	span.End()
	if elapsed := time.Since(start); elapsed > 2*time.Second {
		t.Errorf("span creation/end blocked unexpectedly: %v", elapsed)
	}

	ctxShutdown, cancel := context.WithTimeout(context.Background(), 2*time.Second)
	defer cancel()
	// Shutdown may return a connection-refused export error, which is fine;
	// what matters is that it completes promptly without hanging.
	_ = shutdown(ctxShutdown)
}

func TestTenantIDResolutionPrecedence(t *testing.T) {
	t.Setenv("OTEL_RESOURCE_ATTRIBUTES", "deployment.environment=prod,tenant.id=from-otel")
	t.Setenv("TENANT_ID", "from-tenant-id")
	t.Setenv("TENANT_NAME", "from-tenant-name")
	if got := TenantID(); got != "from-otel" {
		t.Errorf("expected OTEL_RESOURCE_ATTRIBUTES tenant.id to win, got %q", got)
	}

	t.Setenv("OTEL_RESOURCE_ATTRIBUTES", "deployment.environment=prod")
	if got := TenantID(); got != "from-tenant-id" {
		t.Errorf("expected TENANT_ID fallback, got %q", got)
	}

	t.Setenv("TENANT_ID", "")
	if got := TenantID(); got != "from-tenant-name" {
		t.Errorf("expected TENANT_NAME fallback, got %q", got)
	}

	ctx := WithTenantID(context.Background(), "from-ctx")
	if got := TenantIDFromContext(ctx); got != "from-ctx" {
		t.Errorf("expected context tenant override, got %q", got)
	}
}

func TestEnrichSpanAndRecordError(t *testing.T) {
	exp := tracetest.NewInMemoryExporter()
	tp := sdktrace.NewTracerProvider(sdktrace.WithSyncer(exp))
	defer func() { _ = tp.Shutdown(context.Background()) }()

	ctx := WithRequestID(context.Background(), "req-abc-123")
	ctx, span := tp.Tracer("test").Start(ctx, "GET /api/zatca/branch/{id}")

	EnrichSpan(ctx, "tenant-42", "user-9", "admin", "/api/zatca/branch/{id}")
	RecordSpanError(ctx, errors.New("upstream failed: Authorization=Bearer my-top-secret-token otp=654321"), http.StatusBadGateway)
	span.End()

	spans := exp.GetSpans()
	if len(spans) != 1 {
		t.Fatalf("expected 1 recorded span, got %d", len(spans))
	}

	attrMap := make(map[string]any)
	for _, kv := range spans[0].Attributes {
		attrMap[string(kv.Key)] = kv.Value.AsInterface()
	}

	wantStr := map[string]string{
		"tenant.id":  "tenant-42",
		"enduser.id": "user-9",
		"user.role":  "admin",
		"http.route": "/api/zatca/branch/{id}",
		"request.id": "req-abc-123",
	}
	for k, want := range wantStr {
		if got, _ := attrMap[k].(string); got != want {
			t.Errorf("span attr %q = %q, want %q", k, got, want)
		}
	}
	if got, _ := attrMap["upstream.status"].(int64); got != http.StatusBadGateway {
		t.Errorf("span attr upstream.status = %v, want 502", attrMap["upstream.status"])
	}

	for _, ev := range spans[0].Events {
		for _, kv := range ev.Attributes {
			val := kv.Value.Emit()
			if strings.Contains(val, "my-top-secret-token") || strings.Contains(val, "654321") {
				t.Errorf("secret leaked in span event attribute %q: %q", kv.Key, val)
			}
		}
	}
}

func TestSecretRedaction(t *testing.T) {
	headers := http.Header{}
	headers.Set("Authorization", "Bearer eyJhbGciOiJIUzI1NiJ9.eyJ1c2VyX2lkIjo1fQ.signaturevalue")
	headers.Set("Cookie", "session_id=s_supersecret; csrf_token=c_supersecret")
	headers.Set("X-CSRF-Token", "c_supersecret")
	headers.Set("X-Request-ID", "req-safe-1")

	redactedH := RedactHeaders(headers)
	if redactedH["Authorization"] != RedactedValue {
		t.Errorf("Authorization header not redacted: %q", redactedH["Authorization"])
	}
	if redactedH["Cookie"] != RedactedValue {
		t.Errorf("Cookie header not redacted: %q", redactedH["Cookie"])
	}
	if redactedH["X-Csrf-Token"] != RedactedValue {
		t.Errorf("X-CSRF-Token header not redacted: %q", redactedH["X-Csrf-Token"])
	}
	if redactedH["X-Request-Id"] != "req-safe-1" {
		t.Errorf("X-Request-ID should be preserved, got %q", redactedH["X-Request-Id"])
	}

	raw := `{"password":"myPass123","otp":"482910","refresh_token":"rt_xyz","JWT_SECERT_KEY":"k999","session_id":"s_abc","csrf_token":"c_def"}`
	cleaned := RedactString(raw)
	for _, secret := range []string{"myPass123", "482910", "rt_xyz", "k999", "s_abc", "c_def"} {
		if strings.Contains(cleaned, secret) {
			t.Errorf("secret %q leaked in RedactString output: %s", secret, cleaned)
		}
	}

	// Safe observability keys must NOT be flagged sensitive.
	for _, safe := range []string{"request_id", "trace_id", "span_id", "tenant_id", "user_id", "user_role", "status", "duration_ms"} {
		if IsSensitiveKey(safe) {
			t.Errorf("safe key %q incorrectly marked sensitive", safe)
		}
	}
}

func TestNewLogger_ContextFieldsNoDuplicatesAndRedacts(t *testing.T) {
	exp := tracetest.NewInMemoryExporter()
	tp := sdktrace.NewTracerProvider(sdktrace.WithSyncer(exp))
	defer func() { _ = tp.Shutdown(context.Background()) }()

	var buf bytes.Buffer
	logger := NewLogger(&buf, "info", "ifritah-frontend", "tenant-1")

	ctx := WithRequestID(context.Background(), "req-99")
	ctx = WithActor(ctx, "u-55", "manager")
	ctx, span := tp.Tracer("test").Start(ctx, "test-op")
	defer span.End()

	logger.InfoContext(ctx, "test event",
		"service", "ifritah-frontend",
		"tenant_id", "tenant-1",
		"password", "SuperSecretPass!",
		"otp", "123456",
		"session_id", "s_cookie_value",
		"csrf_token", "csrf_secret_value",
		"authorization", "Bearer tok_secret_value",
		"jwt_secert_key", "signing_secret_value",
		"detail", "Bearer eyJhbGciOiJIUzI1NiJ9.eyJzdWIiOiIxIn0.sigpart",
	)

	line := strings.TrimSpace(buf.String())
	if strings.Count(line, `"service":`) != 1 {
		t.Errorf("expected exactly 1 service key, got line: %s", line)
	}
	if strings.Count(line, `"tenant_id":`) != 1 {
		t.Errorf("expected exactly 1 tenant_id key, got line: %s", line)
	}

	var parsed map[string]any
	if err := json.Unmarshal([]byte(line), &parsed); err != nil {
		t.Fatalf("invalid JSON log line: %v\nline=%s", err, line)
	}

	if parsed["request_id"] != "req-99" {
		t.Errorf("request_id = %v, want req-99", parsed["request_id"])
	}
	if parsed["user_id"] != "u-55" || parsed["user_role"] != "manager" {
		t.Errorf("actor = (%v, %v), want (u-55, manager)", parsed["user_id"], parsed["user_role"])
	}
	if parsed["trace_id"] != TraceIDFromContext(ctx) {
		t.Errorf("trace_id = %v, want %s", parsed["trace_id"], TraceIDFromContext(ctx))
	}
	if parsed["span_id"] != SpanIDFromContext(ctx) {
		t.Errorf("span_id = %v, want %s", parsed["span_id"], SpanIDFromContext(ctx))
	}

	for _, secret := range []string{
		"SuperSecretPass!",
		"123456",
		"s_cookie_value",
		"csrf_secret_value",
		"tok_secret_value",
		"signing_secret_value",
		"eyJhbGciOiJIUzI1NiJ9",
	} {
		if strings.Contains(line, secret) {
			t.Errorf("secret %q leaked into JSON log: %s", secret, line)
		}
	}
}

type testSecretStringer string

func (s testSecretStringer) String() string { return string(s) }

func TestSecretRedaction_BasicAuthURLDSNKVAndSlogAny(t *testing.T) {
	// Basic auth, URL/DSN credentials, and token/secret/api_key key-values.
	samples := []struct {
		input  string
		secret string
	}{
		{"Authorization: Basic dXNlcjpwYXNzMTIz", "dXNlcjpwYXNzMTIz"},
		{"Authorization=Basic YWRtaW46c2VjcmV0", "YWRtaW46c2VjcmV0"},
		{"postgres://alice:pgSuperPass@db.internal:5432/app", "pgSuperPass"},
		{"redis://:redisSecret99@cache.internal:6379/0", "redisSecret99"},
		{"appuser:mysqlSecret88@tcp(127.0.0.1:3306)/tenant_demo", "mysqlSecret88"},
		{"token=rawTokenVal123 secret=rawSecretVal456 api_key=rawApiKey789", "rawTokenVal123"},
		{"token=rawTokenVal123 secret=rawSecretVal456 api_key=rawApiKey789", "rawSecretVal456"},
		{"token=rawTokenVal123 secret=rawSecretVal456 api_key=rawApiKey789", "rawApiKey789"},
	}
	for _, tc := range samples {
		got := RedactString(tc.input)
		if strings.Contains(got, tc.secret) {
			t.Errorf("RedactString(%q) leaked %q -> %q", tc.input, tc.secret, got)
		}
	}

	// Safe URL with '@' in path must not be corrupted.
	safeURL := "http://localhost:8080/users/alice@example.com"
	if got := RedactString(safeURL); got != safeURL {
		t.Errorf("safe URL was modified: got %q, want %q", got, safeURL)
	}

	// slog.KindAny handling for error, fmt.Stringer, http.Header, and maps.
	var buf bytes.Buffer
	logger := NewLogger(&buf, "info", "ifritah-frontend", "tenant-redact")

	hdr := http.Header{}
	hdr.Set("Authorization", "Basic dXNlcjpzZWNyZXQ=")
	hdr.Set("X-Request-ID", "req-safe-any")

	logger.Error("any redaction check",
		slog.Any("err", errors.New("connect postgres://u:dsnSecretPw@db:5432/x failed with Basic YmFzaWNzZWNyZXQ= token=tokAnySecret")),
		slog.Any("stringer", testSecretStringer("api_key=stringerApiKeyVal")),
		slog.Any("headers", hdr),
		slog.Any("meta", map[string]any{"secret": "mapAnySecretVal", "safe": "ok"}),
		slog.Any("labels", map[string]string{"password": "mapStrPassVal", "env": "prod"}),
	)

	line := buf.String()
	for _, leaked := range []string{
		"dsnSecretPw",
		"YmFzaWNzZWNyZXQ=",
		"tokAnySecret",
		"stringerApiKeyVal",
		"dXNlcjpzZWNyZXQ=",
		"mapAnySecretVal",
		"mapStrPassVal",
	} {
		if strings.Contains(line, leaked) {
			t.Errorf("secret %q leaked through slog.Any: %s", leaked, line)
		}
	}
	if !strings.Contains(line, "req-safe-any") {
		t.Errorf("expected safe header X-Request-ID to remain intact: %s", line)
	}
}

func TestBatcherOptionsFromEnv(t *testing.T) {
	t.Setenv("OTEL_BSP_EXPORT_TIMEOUT", "")
	t.Setenv("OTEL_BSP_SCHEDULE_DELAY", "")
	if got := len(batcherOptionsFromEnv()); got != 2 {
		t.Errorf("expected 2 default batcher options when env vars unset, got %d", got)
	}

	t.Setenv("OTEL_BSP_EXPORT_TIMEOUT", "10000")
	t.Setenv("OTEL_BSP_SCHEDULE_DELAY", "")
	if got := len(batcherOptionsFromEnv()); got != 1 {
		t.Errorf("expected 1 batcher option when OTEL_BSP_EXPORT_TIMEOUT is set, got %d", got)
	}

	t.Setenv("OTEL_BSP_EXPORT_TIMEOUT", "10000")
	t.Setenv("OTEL_BSP_SCHEDULE_DELAY", "2000")
	if got := len(batcherOptionsFromEnv()); got != 0 {
		t.Errorf("expected 0 batcher options when both env vars are set, got %d", got)
	}
}
