package handlers

import (
	"bytes"
	"context"
	"encoding/json"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"testing"

	"afrita/config"
	"afrita/helpers"
	"afrita/observability"

	"github.com/gorilla/mux"
	"go.opentelemetry.io/otel"
	"go.opentelemetry.io/otel/propagation"
	sdktrace "go.opentelemetry.io/otel/sdk/trace"
	"go.opentelemetry.io/otel/sdk/trace/tracetest"
)

func TestHandleNotificationUnreadCount_LogsStructuredUpstreamErrorWithRedaction(t *testing.T) {
	prevTP := otel.GetTracerProvider()
	prevProp := otel.GetTextMapPropagator()
	prevLogger := slog.Default()
	t.Cleanup(func() {
		otel.SetTracerProvider(prevTP)
		otel.SetTextMapPropagator(prevProp)
		slog.SetDefault(prevLogger)
	})

	t.Setenv("TENANT_ID", "tenant-notif")

	exp := tracetest.NewInMemoryExporter()
	tp := sdktrace.NewTracerProvider(sdktrace.WithSyncer(exp))
	t.Cleanup(func() { _ = tp.Shutdown(context.Background()) })
	otel.SetTracerProvider(tp)
	otel.SetTextMapPropagator(propagation.NewCompositeTextMapPropagator(
		propagation.TraceContext{},
		propagation.Baggage{},
	))

	var logBuf bytes.Buffer
	slog.SetDefault(observability.NewLogger(&logBuf, "info", "ifritah-frontend", "tenant-notif"))

	var gotTraceparent, gotReqID string
	b := newNotifTestBackend(t, http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		gotTraceparent = r.Header.Get("traceparent")
		gotReqID = r.Header.Get("X-Request-ID")
		w.WriteHeader(http.StatusServiceUnavailable)
		_, _ = w.Write([]byte(`{"error":"down","Authorization":"Bearer secretNotifTok","otp":"112233"}`))
	}))

	ctx, span := tp.Tracer("test").Start(context.Background(), "GET /api/notifications/unread-count")
	ctx = observability.WithRequestID(ctx, "req-notif-502")
	ctx = observability.WithActor(ctx, "88", "employee")
	wantTraceID := observability.TraceIDFromContext(ctx)

	req := b.authedRequest(http.MethodGet, "/api/notifications/unread-count", "").WithContext(ctx)
	rr := httptest.NewRecorder()
	HandleNotificationUnreadCount(rr, req)
	span.End()

	if rr.Code != http.StatusBadGateway {
		t.Fatalf("status = %d, want 502", rr.Code)
	}
	if !strings.Contains(gotTraceparent, wantTraceID) {
		t.Errorf("backend traceparent = %q, want trace_id %s", gotTraceparent, wantTraceID)
	}
	if gotReqID != "req-notif-502" {
		t.Errorf("backend X-Request-ID = %q, want req-notif-502", gotReqID)
	}

	raw := strings.TrimSpace(logBuf.String())
	var entry map[string]any
	if err := json.Unmarshal([]byte(raw), &entry); err != nil {
		t.Fatalf("invalid JSON log: %v\nraw=%s", err, raw)
	}
	if entry["trace_id"] != wantTraceID {
		t.Errorf("log trace_id = %v, want %s", entry["trace_id"], wantTraceID)
	}
	if entry["request_id"] != "req-notif-502" {
		t.Errorf("log request_id = %v, want req-notif-502", entry["request_id"])
	}
	if entry["tenant_id"] != "tenant-notif" {
		t.Errorf("log tenant_id = %v, want tenant-notif", entry["tenant_id"])
	}
	if entry["upstream_status"] != float64(http.StatusServiceUnavailable) {
		t.Errorf("log upstream_status = %v, want 503", entry["upstream_status"])
	}
	if strings.Contains(raw, "secretNotifTok") || strings.Contains(raw, "112233") {
		t.Errorf("secret leaked into notification error log: %s", raw)
	}
}

func TestHandleZatcaOnboard_PropagatesTraceAndNeverLogsOTP(t *testing.T) {
	prevTP := otel.GetTracerProvider()
	prevProp := otel.GetTextMapPropagator()
	prevLogger := slog.Default()
	t.Cleanup(func() {
		otel.SetTracerProvider(prevTP)
		otel.SetTextMapPropagator(prevProp)
		slog.SetDefault(prevLogger)
	})

	t.Setenv("TENANT_ID", "tenant-zatca")

	exp := tracetest.NewInMemoryExporter()
	tp := sdktrace.NewTracerProvider(sdktrace.WithSyncer(exp))
	t.Cleanup(func() { _ = tp.Shutdown(context.Background()) })
	otel.SetTracerProvider(tp)
	otel.SetTextMapPropagator(propagation.NewCompositeTextMapPropagator(
		propagation.TraceContext{},
		propagation.Baggage{},
	))

	var logBuf bytes.Buffer
	slog.SetDefault(observability.NewLogger(&logBuf, "info", "ifritah-frontend", "tenant-zatca"))

	var gotTraceparent, gotReqID string
	fake := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		gotTraceparent = r.Header.Get("traceparent")
		gotReqID = r.Header.Get("X-Request-ID")
		w.WriteHeader(http.StatusBadGateway)
		_, _ = w.Write([]byte(`{"detail":"zatca gateway failed","otp":"739184"}`))
	}))
	t.Cleanup(fake.Close)

	prevDomain := config.BackendDomain
	config.BackendDomain = strings.TrimRight(fake.URL, "/")
	t.Cleanup(func() { config.BackendDomain = prevDomain })

	const sessionID = "s_zatca_secret_session"
	const accessTok = "zatca_secret_bearer_token"
	config.SessionTokensMutex.Lock()
	config.SessionTokens[sessionID] = accessTok
	config.SessionTokensMutex.Unlock()
	t.Cleanup(func() {
		config.SessionTokensMutex.Lock()
		delete(config.SessionTokens, sessionID)
		config.SessionTokensMutex.Unlock()
	})

	ctx, span := tp.Tracer("test").Start(context.Background(), "POST /api/zatca/branch/{id}/onboard")
	ctx = observability.WithRequestID(ctx, "req-zatca-77")
	ctx = observability.WithActor(ctx, "12", "admin")
	wantTraceID := observability.TraceIDFromContext(ctx)

	body, _ := json.Marshal(map[string]string{"otp": "739184"})
	req := httptest.NewRequest(http.MethodPost, "/api/zatca/branch/42/onboard", bytes.NewReader(body)).WithContext(ctx)
	req = mux.SetURLVars(req, map[string]string{"id": "42"})
	req.AddCookie(&http.Cookie{Name: "session_id", Value: sessionID})
	req.Header.Set("Content-Type", "application/json")

	rr := httptest.NewRecorder()
	HandleZatcaOnboard(rr, req)
	span.End()

	if rr.Code != http.StatusBadGateway {
		t.Fatalf("status = %d, want 502", rr.Code)
	}
	if !strings.Contains(gotTraceparent, wantTraceID) {
		t.Errorf("backend traceparent = %q, want trace_id %s", gotTraceparent, wantTraceID)
	}
	if gotReqID != "req-zatca-77" {
		t.Errorf("backend X-Request-ID = %q, want req-zatca-77", gotReqID)
	}

	raw := logBuf.String()
	for _, secret := range []string{"739184", sessionID, accessTok} {
		if strings.Contains(raw, secret) {
			t.Errorf("secret %q leaked into ZATCA logs:\n%s", secret, raw)
		}
	}

	foundErrLog := false
	for _, line := range strings.Split(strings.TrimSpace(raw), "\n") {
		var entry map[string]any
		if err := json.Unmarshal([]byte(line), &entry); err != nil {
			t.Fatalf("invalid JSON line: %v\nline=%s", err, line)
		}
		if entry["msg"] == "zatca upstream error" {
			foundErrLog = true
			if entry["trace_id"] != wantTraceID {
				t.Errorf("trace_id = %v, want %s", entry["trace_id"], wantTraceID)
			}
			if entry["request_id"] != "req-zatca-77" {
				t.Errorf("request_id = %v, want req-zatca-77", entry["request_id"])
			}
			if entry["upstream_status"] != float64(http.StatusBadGateway) {
				t.Errorf("upstream_status = %v, want 502", entry["upstream_status"])
			}
		}
	}
	if !foundErrLog {
		t.Errorf("expected 'zatca upstream error' JSON log entry; logs:\n%s", raw)
	}
}

func TestSettingsAndListHelpers_PropagateTraceContext(t *testing.T) {
	prevTP := otel.GetTracerProvider()
	prevProp := otel.GetTextMapPropagator()
	t.Cleanup(func() {
		otel.SetTracerProvider(prevTP)
		otel.SetTextMapPropagator(prevProp)
	})

	exp := tracetest.NewInMemoryExporter()
	tp := sdktrace.NewTracerProvider(sdktrace.WithSyncer(exp))
	t.Cleanup(func() { _ = tp.Shutdown(context.Background()) })
	otel.SetTracerProvider(tp)
	otel.SetTextMapPropagator(propagation.NewCompositeTextMapPropagator(
		propagation.TraceContext{},
		propagation.Baggage{},
	))

	helpers.APICache.Flush()
	t.Cleanup(func() { helpers.APICache.Flush() })

	var mu sync.Mutex
	seen := make(map[string][2]string) // path -> [traceparent, X-Request-ID]

	const (
		pathSettings     = "/api/v2/settings"
		pathNotifConfig  = "/api/v2/notification/config"
		pathBranchAll    = "/api/v2/branch/all"
		pathStoresAll    = "/api/v2/stores/all"
		pathBranchZatca7 = "/api/v2/branch/7/zatca"
	)

	fake := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		mu.Lock()
		seen[r.Method+" "+r.URL.Path] = [2]string{r.Header.Get("traceparent"), r.Header.Get("X-Request-ID")}
		mu.Unlock()
		w.Header().Set("Content-Type", "application/json")
		switch r.URL.Path {
		case pathSettings:
			_, _ = w.Write([]byte(`{"data":{"appearance":{"language":"ar"}}}`))
		case pathNotifConfig:
			_, _ = w.Write([]byte(`{"data":{"low_stock_threshold":5,"low_stock_alert":true}}`))
		case pathBranchAll:
			_, _ = w.Write([]byte(`[{"id":7,"name":"Riyadh"}]`))
		case pathStoresAll:
			_, _ = w.Write([]byte(`[{"id":1,"name":"Main"}]`))
		case pathBranchZatca7:
			_, _ = w.Write([]byte(`{"zatca_status":1,"name":"Riyadh"}`))
		default:
			w.WriteHeader(http.StatusOK)
			_, _ = w.Write([]byte(`{}`))
		}
	}))
	t.Cleanup(fake.Close)

	prevDomain := config.BackendDomain
	config.BackendDomain = strings.TrimRight(fake.URL, "/")
	t.Cleanup(func() { config.BackendDomain = prevDomain })

	const sessionID = "s_settings_ctx_test"
	config.SessionTokensMutex.Lock()
	config.SessionTokens[sessionID] = "tok-settings-ctx"
	config.SessionTokensMutex.Unlock()
	t.Cleanup(func() {
		config.SessionTokensMutex.Lock()
		delete(config.SessionTokens, sessionID)
		config.SessionTokensMutex.Unlock()
	})

	ctx, span := tp.Tracer("test").Start(context.Background(), "GET /dashboard/settings")
	ctx = observability.WithRequestID(ctx, "req-settings-ctx-1")
	wantTraceID := observability.TraceIDFromContext(ctx)

	req := httptest.NewRequest(http.MethodGet, "/dashboard/settings", nil).WithContext(ctx)
	req.AddCookie(&http.Cookie{Name: "session_id", Value: sessionID})
	rr := httptest.NewRecorder()
	HandleSettingsPage(rr, req)
	span.End()

	if rr.Code != http.StatusOK {
		t.Fatalf("HandleSettingsPage status = %d body=%s", rr.Code, rr.Body.String())
	}

	expectedCalls := []string{
		"GET " + pathSettings,
		"GET " + pathNotifConfig,
		"POST " + pathBranchAll,
		"GET " + pathStoresAll,
		"GET " + pathBranchZatca7,
	}
	mu.Lock()
	defer mu.Unlock()
	for _, key := range expectedCalls {
		got, ok := seen[key]
		if !ok {
			t.Errorf("expected backend call %q to be made; seen=%v", key, seen)
			continue
		}
		if !strings.Contains(got[0], wantTraceID) {
			t.Errorf("call %q traceparent = %q, want trace_id %s", key, got[0], wantTraceID)
		}
		if got[1] != "req-settings-ctx-1" {
			t.Errorf("call %q X-Request-ID = %q, want req-settings-ctx-1", key, got[1])
		}
	}
}
