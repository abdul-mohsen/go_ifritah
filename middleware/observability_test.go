package middleware

import (
	"bytes"
	"context"
	"encoding/base64"
	"encoding/json"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"regexp"
	"strings"
	"sync"
	"testing"
	"time"

	"afrita/config"
	"afrita/helpers"
	"afrita/models"
	"afrita/observability"

	"github.com/gorilla/mux"
	"go.opentelemetry.io/contrib/instrumentation/github.com/gorilla/mux/otelmux"
	"go.opentelemetry.io/otel"
	"go.opentelemetry.io/otel/codes"
	"go.opentelemetry.io/otel/propagation"
	sdktrace "go.opentelemetry.io/otel/sdk/trace"
	"go.opentelemetry.io/otel/sdk/trace/tracetest"
)

var alloyDurationMsRe = regexp.MustCompile(`"duration_ms":[0-9]{1,9}([,}])`)

func buildActorJWT(t *testing.T, userID int, role string) string {
	t.Helper()
	hdr, _ := json.Marshal(map[string]string{"alg": "HS256", "typ": "JWT"})
	pay, _ := json.Marshal(map[string]any{
		"user_id": userID,
		"role":    role,
		"exp":     time.Now().Add(time.Hour).Unix(),
	})
	return base64.RawURLEncoding.EncodeToString(hdr) + "." +
		base64.RawURLEncoding.EncodeToString(pay) + ".fakesignature"
}

func TestObservabilityChain_PropagatesTraceparentAndRequestIDToBackend(t *testing.T) {
	prevTP := otel.GetTracerProvider()
	prevProp := otel.GetTextMapPropagator()
	prevLogger := slog.Default()
	t.Cleanup(func() {
		otel.SetTracerProvider(prevTP)
		otel.SetTextMapPropagator(prevProp)
		slog.SetDefault(prevLogger)
	})

	t.Setenv("OTEL_SERVICE_NAME", "ifritah-frontend")
	t.Setenv("TENANT_ID", "tenant-riyadh")

	exp := tracetest.NewInMemoryExporter()
	tp := sdktrace.NewTracerProvider(sdktrace.WithSyncer(exp))
	t.Cleanup(func() { _ = tp.Shutdown(context.Background()) })
	otel.SetTracerProvider(tp)
	otel.SetTextMapPropagator(propagation.NewCompositeTextMapPropagator(
		propagation.TraceContext{},
		propagation.Baggage{},
	))

	var logBuf bytes.Buffer
	slog.SetDefault(observability.NewLogger(&logBuf, "info", "ifritah-frontend", "tenant-riyadh"))

	type seenCall struct {
		path        string
		traceparent string
		baggage     string
		requestID   string
		auth        string
	}
	var mu sync.Mutex
	var calls []seenCall
	firstCall := true

	freshJWT := buildActorJWT(t, 77, "admin")
	backend := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		mu.Lock()
		calls = append(calls, seenCall{
			path:        r.URL.Path,
			traceparent: r.Header.Get("traceparent"),
			baggage:     r.Header.Get("baggage"),
			requestID:   r.Header.Get("X-Request-ID"),
			auth:        r.Header.Get("Authorization"),
		})
		isFirst := firstCall
		if r.URL.Path == "/api/v2/branch/42/zatca" && isFirst {
			firstCall = false
		}
		mu.Unlock()

		switch r.URL.Path {
		case "/api/v2/branch/42/zatca":
			if isFirst {
				w.WriteHeader(http.StatusUnauthorized)
				return
			}
			w.Header().Set("Content-Type", "application/json")
			w.WriteHeader(http.StatusOK)
			_, _ = w.Write([]byte(`{"detail":"ok"}`))
		case "/api/v2/refresh":
			w.Header().Set("Content-Type", "application/json")
			_ = json.NewEncoder(w).Encode(models.AuthResponse{
				AccessToken:  freshJWT,
				RefreshToken: "refresh-token-secret-2",
			})
		default:
			w.WriteHeader(http.StatusNotFound)
		}
	}))
	t.Cleanup(backend.Close)

	prevDomain := config.BackendDomain
	config.BackendDomain = backend.URL
	t.Cleanup(func() { config.BackendDomain = prevDomain })

	const sessionSecret = "s_super_secret_session_cookie_999"
	const csrfSecret = "csrf_super_secret_token_888" //nolint:gosec // test fixture value, not a real credential
	initialJWT := buildActorJWT(t, 77, "admin")
	setupTestSession(sessionSecret, initialJWT, "refresh-token-secret-1", time.Now().Add(time.Hour))
	t.Cleanup(func() { clearTestSession(sessionSecret) })

	router := mux.NewRouter()
	router.Use(
		otelmux.Middleware("ifritah-frontend"),
		ObservabilityContextMiddleware,
		LoggingMiddleware,
		RecoveryMiddleware,
	)
	router.HandleFunc("/api/zatca/branch/{id}", func(w http.ResponseWriter, r *http.Request) {
		id := mux.Vars(r)["id"]
		beReq, err := http.NewRequestWithContext(r.Context(), http.MethodGet, config.BackendDomain+"/api/v2/branch/"+id+"/zatca", nil)
		if err != nil {
			http.Error(w, "build error", http.StatusInternalServerError)
			return
		}
		resp, err := helpers.DoAuthedRequestWithRetry(beReq, sessionSecret)
		if err != nil {
			http.Error(w, "upstream error", http.StatusBadGateway)
			return
		}
		defer resp.Body.Close()
		w.WriteHeader(resp.StatusCode)
		_, _ = w.Write([]byte(`{"ok":true}`))
	}).Methods(http.MethodGet)

	handler := RecoveryMiddleware(RequestIDMiddleware(router))

	const incomingTraceID = "4bf92f3577b34da6a3ce929d0e0e4736"
	const incomingParentSpanID = "00f067aa0ba902b7"
	const incomingReqID = "req-trace-e2e-42"

	req := httptest.NewRequest(http.MethodGet, "/api/zatca/branch/42", nil)
	req.Header.Set("traceparent", "00-"+incomingTraceID+"-"+incomingParentSpanID+"-01")
	req.Header.Set("baggage", "tenant.id=tenant-riyadh")
	req.Header.Set("X-Request-ID", incomingReqID)
	req.Header.Set("Authorization", "Bearer header_secret_should_not_log")
	req.AddCookie(&http.Cookie{Name: "session_id", Value: sessionSecret})
	req.AddCookie(&http.Cookie{Name: "csrf_token", Value: csrfSecret})

	rr := httptest.NewRecorder()
	handler.ServeHTTP(rr, req)

	if rr.Code != http.StatusOK {
		t.Fatalf("expected 200 after 401 refresh retry, got %d body=%s", rr.Code, rr.Body.String())
	}
	if rr.Header().Get("X-Request-ID") != incomingReqID {
		t.Errorf("response X-Request-ID = %q, want %q", rr.Header().Get("X-Request-ID"), incomingReqID)
	}

	mu.Lock()
	captured := append([]seenCall(nil), calls...)
	mu.Unlock()

	// Expect 3 backend hops: initial 401 -> /api/v2/refresh -> retried 200.
	if len(captured) != 3 {
		t.Fatalf("expected 3 backend calls (initial + refresh + retry), got %d: %+v", len(captured), captured)
	}
	for i, c := range captured {
		if !strings.HasPrefix(c.traceparent, "00-"+incomingTraceID+"-") {
			t.Errorf("backend call %d (%s) traceparent = %q, expected trace ID %s", i, c.path, c.traceparent, incomingTraceID)
		}
		if c.requestID != incomingReqID {
			t.Errorf("backend call %d (%s) X-Request-ID = %q, want %q", i, c.path, c.requestID, incomingReqID)
		}
		if !strings.Contains(c.baggage, "tenant.id=tenant-riyadh") {
			t.Errorf("backend call %d (%s) baggage = %q, expected tenant.id=tenant-riyadh", i, c.path, c.baggage)
		}
	}

	// Verify server span has low-cardinality route template and enriched attributes.
	spans := exp.GetSpans()
	var foundServer bool
	for _, s := range spans {
		attrs := make(map[string]any)
		for _, kv := range s.Attributes {
			attrs[string(kv.Key)] = kv.Value.AsInterface()
		}
		if attrs["http.route"] == "/api/zatca/branch/{id}" {
			foundServer = true
			if attrs["tenant.id"] != "tenant-riyadh" {
				t.Errorf("span tenant.id = %v, want tenant-riyadh", attrs["tenant.id"])
			}
			if attrs["enduser.id"] != "77" {
				t.Errorf("span enduser.id = %v, want 77", attrs["enduser.id"])
			}
			if attrs["user.role"] != "admin" {
				t.Errorf("span user.role = %v, want admin", attrs["user.role"])
			}
			if attrs["request.id"] != incomingReqID {
				t.Errorf("span request.id = %v, want %s", attrs["request.id"], incomingReqID)
			}
		}
		for _, kv := range s.Attributes {
			val := kv.Value.Emit()
			for _, secret := range []string{sessionSecret, csrfSecret, initialJWT, freshJWT, "header_secret_should_not_log"} {
				if strings.Contains(val, secret) {
					t.Errorf("secret %q leaked into span attribute %q", secret, kv.Key)
				}
			}
		}
	}
	if !foundServer {
		t.Fatalf("did not find server span with low-cardinality http.route=/api/zatca/branch/{id}; spans=%d", len(spans))
	}

	// Verify emitted JSON log line.
	rawLogs := strings.TrimSpace(logBuf.String())
	lines := strings.Split(rawLogs, "\n")
	var reqLog map[string]any
	for _, line := range lines {
		var entry map[string]any
		if err := json.Unmarshal([]byte(line), &entry); err != nil {
			t.Fatalf("log line is not valid JSON: %v\nline=%s", err, line)
		}
		if entry["msg"] == "http request" {
			reqLog = entry
		}
	}
	if reqLog == nil {
		t.Fatalf("did not find 'http request' JSON log entry; logs:\n%s", rawLogs)
	}

	if reqLog["trace_id"] != incomingTraceID {
		t.Errorf("log trace_id = %v, want %s", reqLog["trace_id"], incomingTraceID)
	}
	if reqLog["span_id"] == "" || reqLog["span_id"] == nil {
		t.Errorf("log span_id should be non-empty, got %v", reqLog["span_id"])
	}
	if reqLog["request_id"] != incomingReqID {
		t.Errorf("log request_id = %v, want %s", reqLog["request_id"], incomingReqID)
	}
	if reqLog["tenant_id"] != "tenant-riyadh" {
		t.Errorf("log tenant_id = %v, want tenant-riyadh", reqLog["tenant_id"])
	}
	if reqLog["user_id"] != "77" {
		t.Errorf("log user_id = %v, want 77", reqLog["user_id"])
	}
	if reqLog["user_role"] != "admin" {
		t.Errorf("log user_role = %v, want admin", reqLog["user_role"])
	}
	if reqLog["route"] != "/api/zatca/branch/{id}" {
		t.Errorf("log route = %v, want /api/zatca/branch/{id}", reqLog["route"])
	}
	if reqLog["event_type"] != eventHTTPRequestCompleted {
		t.Errorf("log event_type = %v, want %s", reqLog["event_type"], eventHTTPRequestCompleted)
	}
	if reqLog["status"] != float64(http.StatusOK) {
		t.Errorf("log status = %v, want 200", reqLog["status"])
	}
	if _, ok := reqLog["duration_ms"].(float64); !ok {
		t.Errorf("log duration_ms missing or not numeric: %v", reqLog["duration_ms"])
	}
	if !alloyDurationMsRe.MatchString(rawLogs) {
		t.Errorf("duration_ms must be integer milliseconds matching ^[0-9]{1,9}$ for Alloy; logs:\n%s", rawLogs)
	}

	// Ensure NO secrets leaked anywhere in logs.
	for _, secret := range []string{
		sessionSecret,
		csrfSecret,
		initialJWT,
		freshJWT,
		"refresh-token-secret-1",
		"refresh-token-secret-2",
		"header_secret_should_not_log",
	} {
		if strings.Contains(rawLogs, secret) {
			t.Errorf("secret %q leaked into logs:\n%s", secret, rawLogs)
		}
	}
}

func TestObservabilityChain_NoOpTracerStillPropagatesIncomingTraceparent(t *testing.T) {
	prevTP := otel.GetTracerProvider()
	prevProp := otel.GetTextMapPropagator()
	prevLogger := slog.Default()
	t.Cleanup(func() {
		otel.SetTracerProvider(prevTP)
		otel.SetTextMapPropagator(prevProp)
		slog.SetDefault(prevLogger)
	})

	t.Setenv("OTEL_EXPORTER_OTLP_TRACES_ENDPOINT", "")
	t.Setenv("OTEL_EXPORTER_OTLP_ENDPOINT", "")
	t.Setenv("TENANT_ID", "tenant-noop-e2e")

	shutdown, err := observability.Init(context.Background())
	if err != nil {
		t.Fatalf("Init: %v", err)
	}
	t.Cleanup(func() { _ = shutdown(context.Background()) })

	var logBuf bytes.Buffer
	slog.SetDefault(observability.NewLogger(&logBuf, "info", "ifritah-frontend", "tenant-noop-e2e"))

	var gotTraceparent, gotReqID string
	backend := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		gotTraceparent = r.Header.Get("traceparent")
		gotReqID = r.Header.Get("X-Request-ID")
		w.WriteHeader(http.StatusOK)
	}))
	t.Cleanup(backend.Close)

	prevDomain := config.BackendDomain
	config.BackendDomain = backend.URL
	t.Cleanup(func() { config.BackendDomain = prevDomain })

	router := mux.NewRouter()
	router.Use(
		otelmux.Middleware("ifritah-frontend"),
		ObservabilityContextMiddleware,
		LoggingMiddleware,
	)
	router.HandleFunc("/api/ping/{id}", func(w http.ResponseWriter, r *http.Request) {
		beReq, _ := http.NewRequestWithContext(r.Context(), http.MethodGet, config.BackendDomain+"/api/v2/ping", nil)
		resp, err := helpers.DoAuthedRequest(beReq, "tok")
		if err != nil {
			http.Error(w, "err", http.StatusBadGateway)
			return
		}
		defer resp.Body.Close()
		w.WriteHeader(resp.StatusCode)
	}).Methods(http.MethodGet)

	handler := RequestIDMiddleware(router)

	const incomingTraceID = "1234567890abcdef1234567890abcdef"
	const incomingTP = "00-" + incomingTraceID + "-abcdef1234567890-01"
	req := httptest.NewRequest(http.MethodGet, "/api/ping/9", nil)
	req.Header.Set("traceparent", incomingTP)
	req.Header.Set("X-Request-ID", "req-noop-1")
	rr := httptest.NewRecorder()
	handler.ServeHTTP(rr, req)

	if rr.Code != http.StatusOK {
		t.Fatalf("status = %d", rr.Code)
	}
	if !strings.Contains(gotTraceparent, incomingTraceID) {
		t.Errorf("noop tracer did not propagate incoming traceparent: got %q", gotTraceparent)
	}
	if gotReqID != "req-noop-1" {
		t.Errorf("X-Request-ID = %q, want req-noop-1", gotReqID)
	}
	if !strings.Contains(logBuf.String(), incomingTraceID) {
		t.Errorf("expected incoming trace_id in JSON log even with noop tracer; got: %s", logBuf.String())
	}
}

func TestLoggingAndRecoveryMiddleware_StructuredJSONAndRedaction(t *testing.T) {
	prevTP := otel.GetTracerProvider()
	prevProp := otel.GetTextMapPropagator()
	prevLogger := slog.Default()
	t.Cleanup(func() {
		otel.SetTracerProvider(prevTP)
		otel.SetTextMapPropagator(prevProp)
		slog.SetDefault(prevLogger)
	})

	t.Setenv("TENANT_ID", "tenant-panic")

	exp := tracetest.NewInMemoryExporter()
	tp := sdktrace.NewTracerProvider(sdktrace.WithSyncer(exp))
	t.Cleanup(func() { _ = tp.Shutdown(context.Background()) })
	otel.SetTracerProvider(tp)
	otel.SetTextMapPropagator(propagation.NewCompositeTextMapPropagator(
		propagation.TraceContext{},
		propagation.Baggage{},
	))

	var logBuf bytes.Buffer
	slog.SetDefault(observability.NewLogger(&logBuf, "info", "ifritah-frontend", "tenant-panic"))

	const sessCookie = "s_panic_session_secret"
	const csrfCookie = "csrf_panic_secret_value"
	actorJWT := buildActorJWT(t, 501, "manager")
	setupTestSession(sessCookie, actorJWT, "rt_panic_secret", time.Now().Add(time.Hour))
	t.Cleanup(func() { clearTestSession(sessCookie) })

	router := mux.NewRouter()
	router.Use(
		otelmux.Middleware("ifritah-frontend"),
		ObservabilityContextMiddleware,
		LoggingMiddleware,
		RecoveryMiddleware,
	)
	router.HandleFunc("/api/crash/{id}", func(w http.ResponseWriter, r *http.Request) {
		panic("boom password=hunter2 otp=987654 Bearer topSecretTokenVal session_id=" + sessCookie + " csrf_token=" + csrfCookie)
	}).Methods(http.MethodGet)

	handler := RequestIDMiddleware(router)

	req := httptest.NewRequest(http.MethodGet, "/api/crash/5", nil)
	req.Header.Set("X-Request-ID", "req-panic-500")
	req.Header.Set("Authorization", "Bearer authHeaderSecretXYZ")
	req.AddCookie(&http.Cookie{Name: "session_id", Value: sessCookie})
	req.AddCookie(&http.Cookie{Name: "csrf_token", Value: csrfCookie})
	rr := httptest.NewRecorder()
	handler.ServeHTTP(rr, req)

	if rr.Code != http.StatusInternalServerError {
		t.Fatalf("expected 500, got %d", rr.Code)
	}

	raw := strings.TrimSpace(logBuf.String())
	lines := strings.Split(raw, "\n")
	if len(lines) < 2 {
		t.Fatalf("expected both panic log and http request log lines, got %d:\n%s", len(lines), raw)
	}

	var panicLog, httpLog map[string]any
	for _, line := range lines {
		var entry map[string]any
		if err := json.Unmarshal([]byte(line), &entry); err != nil {
			t.Fatalf("invalid JSON line: %v\nline=%s", err, line)
		}
		switch entry["msg"] {
		case "panic recovered":
			panicLog = entry
		case "http request":
			httpLog = entry
		}
	}

	if panicLog == nil {
		t.Fatalf("missing 'panic recovered' JSON log:\n%s", raw)
	}
	if httpLog == nil {
		t.Fatalf("missing 'http request' JSON log:\n%s", raw)
	}

	for name, entry := range map[string]map[string]any{"panic": panicLog, "http": httpLog} {
		if entry["request_id"] != "req-panic-500" {
			t.Errorf("%s log request_id = %v, want req-panic-500", name, entry["request_id"])
		}
		if entry["tenant_id"] != "tenant-panic" {
			t.Errorf("%s log tenant_id = %v, want tenant-panic", name, entry["tenant_id"])
		}
		if entry["user_id"] != "501" {
			t.Errorf("%s log user_id = %v, want 501", name, entry["user_id"])
		}
		if entry["trace_id"] == "" || entry["trace_id"] == nil {
			t.Errorf("%s log missing trace_id", name)
		}
		if entry["status"] != float64(http.StatusInternalServerError) {
			t.Errorf("%s log status = %v, want 500", name, entry["status"])
		}
	}
	if stack, _ := panicLog["stack"].(string); !strings.Contains(stack, "goroutine") {
		t.Errorf("panic log missing stack trace: %v", panicLog["stack"])
	}
	if panicLog["event_type"] != eventHTTPPanicRecovered {
		t.Errorf("panic log event_type = %v, want %s", panicLog["event_type"], eventHTTPPanicRecovered)
	}
	if httpLog["event_type"] != eventHTTPRequestCompleted {
		t.Errorf("http log event_type = %v, want %s", httpLog["event_type"], eventHTTPRequestCompleted)
	}
	if _, ok := httpLog["duration_ms"].(float64); !ok {
		t.Errorf("http log missing duration_ms: %v", httpLog["duration_ms"])
	}

	// Ensure zero secret leakage in either log line.
	for _, secret := range []string{
		"hunter2",
		"987654",
		"topSecretTokenVal",
		"authHeaderSecretXYZ",
		sessCookie,
		csrfCookie,
		actorJWT,
		"rt_panic_secret",
	} {
		if strings.Contains(raw, secret) {
			t.Errorf("secret %q leaked into logs:\n%s", secret, raw)
		}
	}
}

func TestWrapRouter_PanicWithGzipReturns500AndLogsSpan(t *testing.T) {
	prevTP := otel.GetTracerProvider()
	prevProp := otel.GetTextMapPropagator()
	prevLogger := slog.Default()
	t.Cleanup(func() {
		otel.SetTracerProvider(prevTP)
		otel.SetTextMapPropagator(prevProp)
		slog.SetDefault(prevLogger)
	})

	t.Setenv("TENANT_ID", "tenant-gzip-panic")

	exp := tracetest.NewInMemoryExporter()
	tp := sdktrace.NewTracerProvider(sdktrace.WithSyncer(exp))
	t.Cleanup(func() { _ = tp.Shutdown(context.Background()) })
	otel.SetTracerProvider(tp)
	otel.SetTextMapPropagator(propagation.NewCompositeTextMapPropagator(
		propagation.TraceContext{},
		propagation.Baggage{},
	))

	var logBuf bytes.Buffer
	slog.SetDefault(observability.NewLogger(&logBuf, "info", "ifritah-frontend", "tenant-gzip-panic"))

	router := mux.NewRouter()
	router.HandleFunc("/api/gzip-crash/{id}", func(w http.ResponseWriter, r *http.Request) {
		panic("boom inside gzip handler")
	}).Methods(http.MethodGet)

	handler := WrapRouter(router, "ifritah-frontend", http.NotFound, nil)

	req := httptest.NewRequest(http.MethodGet, "/api/gzip-crash/99", nil)
	req.RemoteAddr = "10.99.1.1:5000"
	req.Header.Set("Accept-Encoding", "gzip")
	req.Header.Set("X-Request-ID", "req-gzip-panic-500")
	rr := httptest.NewRecorder()
	handler.ServeHTTP(rr, req)

	if rr.Code != http.StatusInternalServerError {
		t.Fatalf("expected HTTP 500 on gzip panic, got %d (Content-Encoding=%q, body=%q)",
			rr.Code, rr.Header().Get("Content-Encoding"), rr.Body.String())
	}
	if enc := rr.Header().Get("Content-Encoding"); enc != "" {
		t.Errorf("expected Content-Encoding stripped on panic 500, got %q", enc)
	}
	if !strings.Contains(rr.Body.String(), "500") {
		t.Errorf("expected 500 error HTML body, got %q", rr.Body.String())
	}

	raw := strings.TrimSpace(logBuf.String())
	var panicLog, reqLog map[string]any
	for _, line := range strings.Split(raw, "\n") {
		var entry map[string]any
		if err := json.Unmarshal([]byte(line), &entry); err != nil {
			t.Fatalf("invalid JSON line: %v\nline=%s", err, line)
		}
		switch entry["event_type"] {
		case eventHTTPPanicRecovered:
			panicLog = entry
		case eventHTTPRequestCompleted:
			reqLog = entry
		}
	}
	if panicLog == nil {
		t.Fatalf("missing event_type=http.panic_recovered log:\n%s", raw)
	}
	if reqLog == nil {
		t.Fatalf("missing event_type=http.request.completed log:\n%s", raw)
	}
	if panicLog["status"] != float64(http.StatusInternalServerError) {
		t.Errorf("panic log status = %v, want 500", panicLog["status"])
	}
	if reqLog["status"] != float64(http.StatusInternalServerError) {
		t.Errorf("request log status = %v, want 500", reqLog["status"])
	}
	if reqLog["route"] != "/api/gzip-crash/{id}" {
		t.Errorf("request log route = %v, want /api/gzip-crash/{id}", reqLog["route"])
	}
	if reqLog["trace_id"] == "" || reqLog["trace_id"] != panicLog["trace_id"] {
		t.Errorf("trace_id mismatch between panic (%v) and request (%v)", panicLog["trace_id"], reqLog["trace_id"])
	}
	if !alloyDurationMsRe.MatchString(raw) {
		t.Errorf("duration_ms must be integer milliseconds; logs:\n%s", raw)
	}

	spans := exp.GetSpans()
	if len(spans) == 0 {
		t.Fatal("expected recorded server span")
	}
	var matchedSpan *tracetest.SpanStub
	for i := range spans {
		for _, kv := range spans[i].Attributes {
			if string(kv.Key) == "http.route" && kv.Value.AsString() == "/api/gzip-crash/{id}" {
				matchedSpan = &spans[i]
				break
			}
		}
	}
	if matchedSpan == nil {
		t.Fatalf("did not find server span for /api/gzip-crash/{id}")
	}
	if matchedSpan.Status.Code != codes.Error {
		t.Errorf("span status code = %v, want codes.Error", matchedSpan.Status.Code)
	}
	var spanHTTPStatus int64
	for _, kv := range matchedSpan.Attributes {
		if string(kv.Key) == "http.status_code" {
			spanHTTPStatus = kv.Value.AsInt64()
		}
	}
	if spanHTTPStatus != http.StatusInternalServerError {
		t.Errorf("span http.status_code = %d, want 500", spanHTTPStatus)
	}
}

func TestWrapRouter_RateLimits404AndLogsUncleanedPath301(t *testing.T) {
	prevTP := otel.GetTracerProvider()
	prevProp := otel.GetTextMapPropagator()
	prevLogger := slog.Default()
	t.Cleanup(func() {
		otel.SetTracerProvider(prevTP)
		otel.SetTextMapPropagator(prevProp)
		slog.SetDefault(prevLogger)
	})

	t.Setenv("TENANT_ID", "tenant-router-edge")

	exp := tracetest.NewInMemoryExporter()
	tp := sdktrace.NewTracerProvider(sdktrace.WithSyncer(exp))
	t.Cleanup(func() { _ = tp.Shutdown(context.Background()) })
	otel.SetTracerProvider(tp)
	otel.SetTextMapPropagator(propagation.NewCompositeTextMapPropagator(
		propagation.TraceContext{},
		propagation.Baggage{},
	))

	var logBuf bytes.Buffer
	slog.SetDefault(observability.NewLogger(&logBuf, "info", "ifritah-frontend", "tenant-router-edge"))

	router := mux.NewRouter()
	router.HandleFunc("/dashboard", func(w http.ResponseWriter, r *http.Request) {
		w.WriteHeader(http.StatusOK)
	}).Methods(http.MethodGet)

	handler := WrapRouter(router, "ifritah-frontend", http.NotFound, func(w http.ResponseWriter, r *http.Request) {
		w.WriteHeader(http.StatusMethodNotAllowed)
	})

	// 1. 404 /api/* probes MUST be rate-limited after 60 requests and retain security headers.
	const wantNoSniff = "nosniff"
	probeIP := "10.200.99.42:12345"
	for i := 0; i < 60; i++ {
		req := httptest.NewRequest(http.MethodGet, "/api/does-not-exist", nil)
		req.RemoteAddr = probeIP
		rr := httptest.NewRecorder()
		handler.ServeHTTP(rr, req)
		if rr.Code != http.StatusNotFound {
			t.Fatalf("probe %d: expected 404, got %d", i+1, rr.Code)
		}
		if rr.Header().Get("X-Content-Type-Options") != wantNoSniff {
			t.Fatalf("probe %d: missing security header on 404", i+1)
		}
	}

	// 61st 404 probe must hit RateLimitMiddleware (429).
	logBuf.Reset()
	rateReq := httptest.NewRequest(http.MethodGet, "/api/does-not-exist", nil)
	rateReq.RemoteAddr = probeIP
	rateReq.Header.Set("X-Request-ID", "req-rate-429")
	rateRR := httptest.NewRecorder()
	handler.ServeHTTP(rateRR, rateReq)
	if rateRR.Code != http.StatusTooManyRequests {
		t.Fatalf("expected 429 on 61st 404 /api/* probe, got %d", rateRR.Code)
	}
	if rateRR.Header().Get("X-Content-Type-Options") != wantNoSniff {
		t.Error("expected security headers on 429 response")
	}
	if !strings.Contains(logBuf.String(), `"status":429`) || !strings.Contains(logBuf.String(), `"event_type":"`+eventHTTPRequestCompleted+`"`) {
		t.Errorf("expected structured JSON log for 429 response; got: %s", logBuf.String())
	}

	// 2. Uncleaned path triggering Gorilla Mux cleanPath 301 redirect MUST be logged
	//    with security headers, X-Request-ID, and incoming trace_id.
	logBuf.Reset()
	const incomingTraceID = "4bf92f3577b34da6a3ce929d0e0e4736"
	cleanReq := httptest.NewRequest(http.MethodGet, "http://example.com//dashboard", nil)
	cleanReq.RemoteAddr = "10.200.99.43:12345"
	cleanReq.Header.Set("X-Request-ID", "req-clean-301")
	cleanReq.Header.Set("traceparent", "00-"+incomingTraceID+"-00f067aa0ba902b7-01")
	cleanRR := httptest.NewRecorder()
	handler.ServeHTTP(cleanRR, cleanReq)

	if cleanRR.Code != http.StatusMovedPermanently {
		t.Fatalf("expected 301 cleanPath redirect, got %d", cleanRR.Code)
	}
	if cleanRR.Header().Get("X-Content-Type-Options") != wantNoSniff {
		t.Error("expected security headers on 301 cleanPath redirect")
	}
	if cleanRR.Header().Get("X-Request-ID") != "req-clean-301" {
		t.Errorf("expected X-Request-ID on 301 response, got %q", cleanRR.Header().Get("X-Request-ID"))
	}

	line := strings.TrimSpace(logBuf.String())
	var entry map[string]any
	if err := json.Unmarshal([]byte(line), &entry); err != nil {
		t.Fatalf("invalid JSON log on 301 redirect: %v\nraw=%s", err, line)
	}
	if entry["event_type"] != eventHTTPRequestCompleted {
		t.Errorf("301 log event_type = %v, want %s", entry["event_type"], eventHTTPRequestCompleted)
	}
	if entry["status"] != float64(http.StatusMovedPermanently) {
		t.Errorf("301 log status = %v, want 301", entry["status"])
	}
	if entry["request_id"] != "req-clean-301" {
		t.Errorf("301 log request_id = %v, want req-clean-301", entry["request_id"])
	}
	if entry["trace_id"] != incomingTraceID {
		t.Errorf("301 log trace_id = %v, want %s", entry["trace_id"], incomingTraceID)
	}
}

func TestCSRFMiddleware_LogsSafeFieldName(t *testing.T) {
	prevLogger := slog.Default()
	t.Cleanup(func() { slog.SetDefault(prevLogger) })

	var logBuf bytes.Buffer
	slog.SetDefault(observability.NewLogger(&logBuf, "info", "ifritah-frontend", "tenant-csrf"))

	h := CSRFMiddleware(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.WriteHeader(http.StatusOK)
	}))

	req := httptest.NewRequest(http.MethodPost, "/dashboard/products/create", nil)
	rr := httptest.NewRecorder()
	h.ServeHTTP(rr, req)

	if rr.Code != http.StatusForbidden {
		t.Fatalf("expected 403, got %d", rr.Code)
	}
	raw := logBuf.String()
	if !strings.Contains(raw, `"csrf_header_present":false`) {
		t.Errorf("expected csrf_header_present=false in CSRF failure log; got: %s", raw)
	}
	if strings.Contains(raw, `token":`) {
		t.Errorf("CSRF log must not contain keys matching Alloy's token\": secret-drop filter; got: %s", raw)
	}
}
