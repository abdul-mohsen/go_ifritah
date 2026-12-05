package helpers_test

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"io"
	"log/slog"
	"net/http"
	"strings"
	"sync/atomic"
	"testing"

	"afrita/config"
	"afrita/helpers"
	"afrita/models"
	"afrita/observability"

	"go.opentelemetry.io/otel"
	"go.opentelemetry.io/otel/propagation"
	sdktrace "go.opentelemetry.io/otel/sdk/trace"
	"go.opentelemetry.io/otel/sdk/trace/tracetest"
)

func seedAuditSession(t *testing.T, sessionID, accessToken, refreshToken string) {
	t.Helper()
	config.SessionTokensMutex.Lock()
	config.SessionTokens[sessionID] = accessToken
	if refreshToken != "" {
		config.SessionRefreshTokens[sessionID] = refreshToken
	}
	config.SessionTokensMutex.Unlock()
	t.Cleanup(func() {
		config.SessionTokensMutex.Lock()
		delete(config.SessionTokens, sessionID)
		delete(config.SessionRefreshTokens, sessionID)
		delete(config.SessionUserRoles, sessionID)
		config.SessionTokensMutex.Unlock()
	})
}

func TestFetchAuditLogs_QueryForwardingAndTracePropagation(t *testing.T) {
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

	var gotPath string
	var gotQuery map[string]string
	var gotAuth, gotReqID, gotTraceparent string

	withFakeBackend(t, http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		gotPath = r.URL.Path
		gotAuth = r.Header.Get("Authorization")
		gotReqID = r.Header.Get("X-Request-ID")
		gotTraceparent = r.Header.Get("traceparent")
		gotQuery = map[string]string{}
		for k := range r.URL.Query() {
			gotQuery[k] = r.URL.Query().Get(k)
		}
		w.Header().Set("Content-Type", "application/json")
		_, _ = io.WriteString(w, `{
			"items": [{
				"id": 123,
				"occurred_at": "2026-12-05T12:00:00Z",
				"actor_user_id": 7,
				"actor_username": "admin",
				"actor_role": "admin",
				"branch_id": 2,
				"store_id": 3,
				"pos_id": "pos-1",
				"entity_type": "bill",
				"entity_id": "456",
				"action": "finalize",
				"old_values": null,
				"new_values": {"state": 3, "total": 115.0},
				"changed_fields": ["state", "total"],
				"reason": null,
				"request_id": "req-audit-42",
				"trace_id": "4bf92f3577b34da6a3ce929d0e0e4736"
			}],
			"has_more": true,
			"next_before_id": 123
		}`)
	}))

	seedAuditSession(t, "audit-sess-1", "audit-tok-1", "")

	ctx, span := tp.Tracer("test").Start(context.Background(), "GET /dashboard/audit-logs")
	ctx = observability.WithRequestID(ctx, "req-audit-42")
	wantTraceID := observability.TraceIDFromContext(ctx)

	resp, err := helpers.FetchAuditLogs(ctx, "audit-sess-1", helpers.AuditLogListParams{
		EntityType:  "bill",
		EntityID:    "456",
		Action:      "finalize",
		ActorUserID: 7,
		BranchID:    2,
		TraceID:     "4bf92f3577b34da6a3ce929d0e0e4736",
		From:        "2026-12-01",
		To:          "2026-12-05T23:59:59Z",
		Limit:       100,
		BeforeID:    999,
	})
	span.End()

	if err != nil {
		t.Fatalf("FetchAuditLogs error: %v", err)
	}
	if gotPath != "/api/v2/audit-logs" {
		t.Errorf("path = %q, want /api/v2/audit-logs", gotPath)
	}
	if gotAuth != "Bearer audit-tok-1" {
		t.Errorf("Authorization = %q, want Bearer audit-tok-1", gotAuth)
	}
	if gotReqID != "req-audit-42" {
		t.Errorf("X-Request-ID = %q, want req-audit-42", gotReqID)
	}
	if !strings.Contains(gotTraceparent, wantTraceID) {
		t.Errorf("traceparent = %q, want trace_id %q", gotTraceparent, wantTraceID)
	}

	wantParams := map[string]string{
		"entity_type":   "bill",
		"entity_id":     "456",
		"action":        "finalize",
		"actor_user_id": "7",
		"branch_id":     "2",
		"trace_id":      "4bf92f3577b34da6a3ce929d0e0e4736",
		"from":          "2026-12-01",
		"to":            "2026-12-05T23:59:59Z",
		"limit":         "100",
		"before_id":     "999",
	}
	for k, want := range wantParams {
		if gotQuery[k] != want {
			t.Errorf("query[%q] = %q, want %q", k, gotQuery[k], want)
		}
	}

	if !resp.HasMore || resp.NextBeforeID != 123 || len(resp.Items) != 1 {
		t.Fatalf("unexpected response envelope: %+v", resp)
	}
	item := resp.Items[0]
	if item.ActorUsername != "admin" || item.EntityType != "bill" || item.EntityID != "456" {
		t.Errorf("unexpected item: %+v", item)
	}
	if item.HasOldValues() {
		t.Errorf("expected null old_values to report HasOldValues() == false")
	}
	if !item.HasNewValues() || !strings.Contains(item.FormattedNewValues(), `"total": 115`) {
		t.Errorf("unexpected FormattedNewValues: %q", item.FormattedNewValues())
	}
	if item.ShortTraceID() != "4bf92f3577b3…" {
		t.Errorf("ShortTraceID = %q", item.ShortTraceID())
	}
	if item.TargetURL() != "/bill/456" {
		t.Errorf("TargetURL = %q, want /bill/456", item.TargetURL())
	}
}

func TestFetchAuditLogs_LimitDefaultAndClamping(t *testing.T) {
	var seen []string
	withFakeBackend(t, http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		seen = append(seen, r.URL.Query().Get("limit"))
		_, _ = io.WriteString(w, `{"items":[],"has_more":false}`)
	}))
	seedAuditSession(t, "audit-limit-sess", "tok", "")

	if _, err := helpers.FetchAuditLogs(context.Background(), "audit-limit-sess", helpers.AuditLogListParams{}); err != nil {
		t.Fatalf("default limit call failed: %v", err)
	}
	if _, err := helpers.FetchAuditLogs(context.Background(), "audit-limit-sess", helpers.AuditLogListParams{Limit: 9999}); err != nil {
		t.Fatalf("clamped limit call failed: %v", err)
	}

	if len(seen) != 2 || seen[0] != "50" || seen[1] != "200" {
		t.Fatalf("limits = %v, want [50 200]", seen)
	}
}

func TestFetchAuditLogs_StatusMappingAndRedactedLogging(t *testing.T) {
	prevLogger := slog.Default()
	t.Cleanup(func() { slog.SetDefault(prevLogger) })

	var logBuf bytes.Buffer
	slog.SetDefault(observability.NewLogger(&logBuf, "info", "ifritah-frontend", "tenant-audit"))

	t.Run("400 maps to ErrAuditBadRequest without logging ERROR", func(t *testing.T) {
		logBuf.Reset()
		withFakeBackend(t, http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
			w.WriteHeader(http.StatusBadRequest)
			_, _ = io.WriteString(w, `{"error":"invalid filter"}`)
		}))
		seedAuditSession(t, "audit-400", "admin-tok", "")
		_, err := helpers.FetchAuditLogs(context.Background(), "audit-400", helpers.AuditLogListParams{})
		if !errors.Is(err, helpers.ErrAuditBadRequest) {
			t.Fatalf("err = %v, want ErrAuditBadRequest", err)
		}
		if logBuf.Len() != 0 {
			t.Errorf("400 should not emit ERROR log, got: %s", logBuf.String())
		}
	})

	t.Run("401 maps to ErrAuditUnauthorized", func(t *testing.T) {
		withFakeBackend(t, http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
			w.WriteHeader(http.StatusUnauthorized)
		}))
		seedAuditSession(t, "audit-401", "expired-tok", "")
		_, err := helpers.FetchAuditLogs(context.Background(), "audit-401", helpers.AuditLogListParams{})
		if !errors.Is(err, helpers.ErrAuditUnauthorized) {
			t.Fatalf("err = %v, want ErrAuditUnauthorized", err)
		}
	})

	t.Run("403 maps to ErrAuditForbidden", func(t *testing.T) {
		withFakeBackend(t, http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
			w.WriteHeader(http.StatusForbidden)
		}))
		seedAuditSession(t, "audit-403", "emp-tok", "")
		_, err := helpers.FetchAuditLogs(context.Background(), "audit-403", helpers.AuditLogListParams{})
		if !errors.Is(err, helpers.ErrAuditForbidden) {
			t.Fatalf("err = %v, want ErrAuditForbidden", err)
		}
	})

	t.Run("502 logs structured redacted error", func(t *testing.T) {
		logBuf.Reset()
		withFakeBackend(t, http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
			w.WriteHeader(http.StatusBadGateway)
			_, _ = io.WriteString(w, `{"error":"boom","Authorization":"Bearer topSecretAuditToken999","password":"myPassword123"}`)
		}))
		seedAuditSession(t, "audit-502", "admin-tok", "")

		ctx := observability.WithRequestID(context.Background(), "req-audit-502")
		_, err := helpers.FetchAuditLogs(ctx, "audit-502", helpers.AuditLogListParams{})
		var statusErr *helpers.AuditUpstreamError
		if !errors.As(err, &statusErr) || statusErr.StatusCode != http.StatusBadGateway {
			t.Fatalf("err = %v, want *AuditUpstreamError(502)", err)
		}

		rawLog := logBuf.String()
		if !strings.Contains(rawLog, "req-audit-502") {
			t.Errorf("expected request_id in log, got: %s", rawLog)
		}
		if strings.Contains(rawLog, "topSecretAuditToken999") || strings.Contains(rawLog, "myPassword123") {
			t.Errorf("secret leaked into audit error log: %s", rawLog)
		}
	})
}

func TestFetchAuditLogs_RetriesWithRefreshedTokenOn401(t *testing.T) {
	var attempts int32
	withFakeBackend(t, http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/api/v2/refresh":
			if r.Header.Get("Authorization") != "Bearer refresh-tok-1" {
				w.WriteHeader(http.StatusUnauthorized)
				return
			}
			_ = json.NewEncoder(w).Encode(map[string]string{
				"access_token":  "fresh-access-tok",
				"refresh_token": "fresh-refresh-tok",
			})
		case "/api/v2/audit-logs":
			n := atomic.AddInt32(&attempts, 1)
			if n == 1 {
				w.WriteHeader(http.StatusUnauthorized)
				return
			}
			if r.Header.Get("Authorization") != "Bearer fresh-access-tok" {
				w.WriteHeader(http.StatusUnauthorized)
				return
			}
			_, _ = io.WriteString(w, `{"items":[{"id":77,"entity_type":"bill","entity_id":"10","action":"update"}],"has_more":false}`)
		default:
			w.WriteHeader(http.StatusNotFound)
		}
	}))

	seedAuditSession(t, "audit-refresh-sess", "stale-tok", "refresh-tok-1")
	resp, err := helpers.FetchAuditLogs(context.Background(), "audit-refresh-sess", helpers.AuditLogListParams{})
	if err != nil {
		t.Fatalf("FetchAuditLogs refresh retry failed: %v", err)
	}
	if len(resp.Items) != 1 || resp.Items[0].ID != 77 {
		t.Fatalf("unexpected items after retry: %+v", resp.Items)
	}
}

func TestBuildAuditLogQuery_Validation(t *testing.T) {
	invalidCases := []struct {
		name   string
		params helpers.AuditLogListParams
	}{
		{"negative actor", helpers.AuditLogListParams{ActorUserID: -1}},
		{"negative branch", helpers.AuditLogListParams{BranchID: -2}},
		{"negative before_id", helpers.AuditLogListParams{BeforeID: -5}},
		{"invalid entity_type", helpers.AuditLogListParams{EntityType: "bill; DROP TABLE"}},
		{"invalid action", helpers.AuditLogListParams{Action: "update<script>"}},
		{"invalid from date", helpers.AuditLogListParams{From: "not-a-date"}},
		{"invalid to date", helpers.AuditLogListParams{To: "99/99/2026"}},
		{"unsupported datetime-local from", helpers.AuditLogListParams{From: "2026-12-05T15:04"}},
		{"unsupported space datetime to", helpers.AuditLogListParams{To: "2026-12-05 15:04:05"}},
		{"unsupported naive iso datetime", helpers.AuditLogListParams{From: "2026-12-05T15:04:05"}},
		{"reversed date-only range", helpers.AuditLogListParams{From: "2026-12-06", To: "2026-12-05"}},
		{"reversed rfc3339 range", helpers.AuditLogListParams{From: "2026-12-05T15:00:00Z", To: "2026-12-05T10:00:00Z"}},
		{"from timestamp after to date end-of-day", helpers.AuditLogListParams{From: "2026-12-06T00:00:00Z", To: "2026-12-05"}},
	}
	for _, tc := range invalidCases {
		t.Run(tc.name, func(t *testing.T) {
			if _, err := helpers.BuildAuditLogQuery(tc.params); !errors.Is(err, helpers.ErrAuditBadRequest) {
				t.Errorf("expected ErrAuditBadRequest, got %v", err)
			}
		})
	}

	validCases := []struct {
		name   string
		params helpers.AuditLogListParams
	}{
		{"same day date-only", helpers.AuditLogListParams{From: "2026-12-05", To: "2026-12-05"}},
		{"timestamp before same-day to end-of-day", helpers.AuditLogListParams{From: "2026-12-05T22:30:00Z", To: "2026-12-05"}},
		{"rfc3339nano range", helpers.AuditLogListParams{From: "2026-12-05T10:00:00.100000Z", To: "2026-12-05T10:00:00.500000Z"}},
	}
	for _, tc := range validCases {
		t.Run(tc.name, func(t *testing.T) {
			if _, err := helpers.BuildAuditLogQuery(tc.params); err != nil {
				t.Errorf("expected valid query, got %v", err)
			}
		})
	}
}

func TestAuditLogEntry_TargetURL_CreditNote(t *testing.T) {
	cases := []struct {
		name  string
		entry models.AuditLogEntry
		want  string
	}{
		{
			name: "credit_note uses new_values.bill_id rather than entity_id",
			entry: models.AuditLogEntry{
				EntityType: "credit_note",
				EntityID:   "99",
				NewValues:  json.RawMessage(`{"id":99,"bill_id":456,"amount":"100.00"}`),
			},
			want: "/credit_bill/456",
		},
		{
			name: "credit_note falls back to old_values.bill_id",
			entry: models.AuditLogEntry{
				EntityType: "credit_note",
				EntityID:   "99",
				OldValues:  json.RawMessage(`{"id":99,"bill_id":789}`),
				NewValues:  json.RawMessage(`null`),
			},
			want: "/credit_bill/789",
		},
		{
			name: "credit_note without bill_id returns empty (never credit_note.id)",
			entry: models.AuditLogEntry{
				EntityType: "credit_note",
				EntityID:   "99",
				NewValues:  json.RawMessage(`{"id":99,"reason":"return"}`),
			},
			want: "",
		},
		{
			name: "credit_note with zero or negative bill_id returns empty",
			entry: models.AuditLogEntry{
				EntityType: "credit_note",
				EntityID:   "99",
				NewValues:  json.RawMessage(`{"bill_id":0}`),
			},
			want: "",
		},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			if got := tc.entry.TargetURL(); got != tc.want {
				t.Errorf("TargetURL() = %q, want %q", got, tc.want)
			}
		})
	}
}

func TestEntityAuditMetadataDecoding(t *testing.T) {
	t.Run("Client custom UnmarshalJSON decodes plain and NullString metadata", func(t *testing.T) {
		var c models.Client
		raw := `{"id":10,"name":"Acme","created_by":4,"updated_by":{"Int64":9,"Valid":true},"created_by_name":"admin","updated_by_name":{"String":"sara","Valid":true},"created_at":"2026-12-01T08:00:00Z","updated_at":"2026-12-05T11:30:00Z"}`
		if err := json.Unmarshal([]byte(raw), &c); err != nil {
			t.Fatalf("unmarshal client: %v", err)
		}
		if c.CreatedBy == nil || *c.CreatedBy != 4 || c.UpdatedBy == nil || *c.UpdatedBy != 9 {
			t.Fatalf("unexpected CreatedBy/UpdatedBy: %v / %v", c.CreatedBy, c.UpdatedBy)
		}
		if c.CreatedByName != "admin" || c.UpdatedByName != "sara" {
			t.Fatalf("unexpected names: %q / %q", c.CreatedByName, c.UpdatedByName)
		}
	})

	t.Run("ParseBillRaw extracts audit metadata and credit_note_id onto Invoice", func(t *testing.T) {
		raw := map[string]interface{}{
			"id":              float64(55),
			"sequence_number": float64(1001),
			"credit_note_id":  float64(303),
			"created_by":      float64(2),
			"updated_by":      float64(3),
			"created_by_name": "ahmed",
			"updated_by_name": "noura",
			"created_at":      "2026-12-01T09:00:00Z",
			"updated_at":      "2026-12-05T14:15:00Z",
		}
		inv, _, _, _, err := helpers.ParseBillRaw(raw, "55")
		if err != nil {
			t.Fatalf("ParseBillRaw: %v", err)
		}
		if inv.CreditNoteID != 303 {
			t.Fatalf("CreditNoteID = %d, want 303", inv.CreditNoteID)
		}
		if inv.CreatedBy == nil || *inv.CreatedBy != 2 || inv.UpdatedBy == nil || *inv.UpdatedBy != 3 {
			t.Fatalf("unexpected CreatedBy/UpdatedBy: %v / %v", inv.CreatedBy, inv.UpdatedBy)
		}
		if inv.CreatedByName != "ahmed" || inv.UpdatedByName != "noura" || inv.UpdatedAt != "2026-12-05T14:15:00Z" {
			t.Fatalf("unexpected invoice audit metadata: %+v", inv)
		}
	})
}
