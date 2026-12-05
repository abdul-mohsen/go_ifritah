package handlers

import (
	"bytes"
	"context"
	"encoding/json"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync/atomic"
	"testing"

	"afrita/config"
	"afrita/models"
	"afrita/observability"
	"afrita/resources"

	"github.com/gorilla/mux"
	"go.opentelemetry.io/otel"
	"go.opentelemetry.io/otel/propagation"
	sdktrace "go.opentelemetry.io/otel/sdk/trace"
	"go.opentelemetry.io/otel/sdk/trace/tracetest"
)

func withAuditTestBackend(t *testing.T, h http.Handler) *httptest.Server {
	t.Helper()
	srv := httptest.NewServer(h)
	t.Cleanup(srv.Close)
	prev := config.BackendDomain
	config.BackendDomain = srv.URL
	t.Cleanup(func() { config.BackendDomain = prev })
	return srv
}

func TestAuditLogs_AdminRBACEnforcement(t *testing.T) {
	var backendCalls int32
	withAuditTestBackend(t, http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		atomic.AddInt32(&backendCalls, 1)
		w.Header().Set("Content-Type", "application/json")
		_, _ = io.WriteString(w, `{"items":[],"has_more":false}`)
	}))

	pageHandler := RequireRole(models.RoleAdmin)(http.HandlerFunc(HandleAuditLogs))
	apiHandler := RequireRole(models.RoleAdmin)(http.HandlerFunc(HandleAuditLogsAPI))

	empSess, cleanEmp := createTestSession(models.RoleEmployee, 10, "audit-emp")
	t.Cleanup(cleanEmp)
	mgrSess, cleanMgr := createTestSession(models.RoleManager, 11, "audit-mgr")
	t.Cleanup(cleanMgr)
	adminSess, cleanAdmin := createTestSession(models.RoleAdmin, 12, "audit-adm")
	t.Cleanup(cleanAdmin)

	t.Run("unauthenticated page redirects and API returns 401", func(t *testing.T) {
		rr := httptest.NewRecorder()
		pageHandler.ServeHTTP(rr, httptest.NewRequest(http.MethodGet, "/dashboard/audit-logs", nil))
		if rr.Code != http.StatusFound {
			t.Errorf("page status = %d, want 302", rr.Code)
		}

		rrAPI := httptest.NewRecorder()
		apiHandler.ServeHTTP(rrAPI, httptest.NewRequest(http.MethodGet, "/api/audit-logs", nil))
		if rrAPI.Code != http.StatusUnauthorized {
			t.Errorf("api status = %d, want 401", rrAPI.Code)
		}
	})

	t.Run("employee rejected with 403 on page and API", func(t *testing.T) {
		for _, tc := range []struct {
			h    http.Handler
			path string
		}{
			{pageHandler, "/dashboard/audit-logs"},
			{apiHandler, "/api/audit-logs"},
		} {
			req := httptest.NewRequest(http.MethodGet, tc.path, nil)
			req.AddCookie(&http.Cookie{Name: "session_id", Value: empSess})
			rr := httptest.NewRecorder()
			tc.h.ServeHTTP(rr, req)
			if rr.Code != http.StatusForbidden {
				t.Errorf("%s for employee: status = %d, want 403", tc.path, rr.Code)
			}
		}
	})

	t.Run("manager rejected with 403 on page and API", func(t *testing.T) {
		for _, tc := range []struct {
			h    http.Handler
			path string
		}{
			{pageHandler, "/dashboard/audit-logs"},
			{apiHandler, "/api/audit-logs"},
		} {
			req := httptest.NewRequest(http.MethodGet, tc.path, nil)
			req.AddCookie(&http.Cookie{Name: "session_id", Value: mgrSess})
			rr := httptest.NewRecorder()
			tc.h.ServeHTTP(rr, req)
			if rr.Code != http.StatusForbidden {
				t.Errorf("%s for manager: status = %d, want 403", tc.path, rr.Code)
			}
		}
	})

	if got := atomic.LoadInt32(&backendCalls); got != 0 {
		t.Fatalf("backend should not have been called for unauthorized/non-admin requests, got %d calls", got)
	}

	t.Run("admin allowed on page and API", func(t *testing.T) {
		reqPage := httptest.NewRequest(http.MethodGet, "/dashboard/audit-logs", nil)
		reqPage.AddCookie(&http.Cookie{Name: "session_id", Value: adminSess})
		rrPage := httptest.NewRecorder()
		pageHandler.ServeHTTP(rrPage, reqPage)
		if rrPage.Code != http.StatusOK {
			t.Fatalf("admin page status = %d, want 200", rrPage.Code)
		}

		reqAPI := httptest.NewRequest(http.MethodGet, "/api/audit-logs", nil)
		reqAPI.AddCookie(&http.Cookie{Name: "session_id", Value: adminSess})
		rrAPI := httptest.NewRecorder()
		apiHandler.ServeHTTP(rrAPI, reqAPI)
		if rrAPI.Code != http.StatusOK {
			t.Fatalf("admin API status = %d, want 200", rrAPI.Code)
		}
	})
}

func TestHandleAuditLogs_QueryForwardingPaginationAndTracePropagation(t *testing.T) {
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

	var gotQuery, gotTraceparent, gotReqID string
	withAuditTestBackend(t, http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		gotQuery = r.URL.RawQuery
		gotTraceparent = r.Header.Get("traceparent")
		gotReqID = r.Header.Get("X-Request-ID")
		w.Header().Set("Content-Type", "application/json")
		_, _ = io.WriteString(w, `{
			"items": [{
				"id": 123,
				"occurred_at": "2026-12-05T12:00:00Z",
				"actor_user_id": 7,
				"actor_username": "admin_user",
				"actor_role": "admin",
				"entity_type": "bill",
				"entity_id": "456",
				"action": "finalize",
				"old_values": {"state": 0},
				"new_values": {"state": 3, "total": 250.5},
				"changed_fields": ["state", "total"],
				"reason": "customer confirmed",
				"request_id": "req-abc",
				"trace_id": "4bf92f3577b34da6a3ce929d0e0e4736"
			}],
			"has_more": true,
			"next_before_id": 123
		}`)
	}))

	adminSess, cleanup := createTestSession(models.RoleAdmin, 1, "audit-filter-admin")
	t.Cleanup(cleanup)

	ctx, span := tp.Tracer("test").Start(context.Background(), "GET /dashboard/audit-logs")
	ctx = observability.WithRequestID(ctx, "req-audit-page-99")
	wantTraceID := observability.TraceIDFromContext(ctx)

	url := "/dashboard/audit-logs?entity_type=bill&entity_id=456&action=finalize&actor_user_id=7&trace_id=4bf92f3577b34da6a3ce929d0e0e4736&from=2026-12-01&to=2026-12-05"
	req := httptest.NewRequest(http.MethodGet, url, nil).WithContext(ctx)
	req.AddCookie(&http.Cookie{Name: "session_id", Value: adminSess})
	rr := httptest.NewRecorder()
	HandleAuditLogs(rr, req)
	span.End()

	if rr.Code != http.StatusOK {
		t.Fatalf("status = %d, want 200", rr.Code)
	}
	if !strings.Contains(gotTraceparent, wantTraceID) {
		t.Errorf("backend traceparent = %q, want trace_id %s", gotTraceparent, wantTraceID)
	}
	if gotReqID != "req-audit-page-99" {
		t.Errorf("backend X-Request-ID = %q, want req-audit-page-99", gotReqID)
	}
	for _, want := range []string{"entity_type=bill", "entity_id=456", "action=finalize", "actor_user_id=7", "from=2026-12-01", "to=2026-12-05"} {
		if !strings.Contains(gotQuery, want) {
			t.Errorf("backend query %q missing %q", gotQuery, want)
		}
	}

	body := rr.Body.String()
	for _, want := range []string{
		"admin_user",
		"finalize",
		`/bill/456`,
		"state",
		"total",
		"4bf92f3577b3…",
		`data-copy-trace="4bf92f3577b34da6a3ce929d0e0e4736"`,
		"<details",
		"before_id=123",
		"entity_type=bill",
		"entity_id=456",
		`href="/dashboard/audit-logs"`,
	} {
		if !strings.Contains(body, want) {
			t.Errorf("rendered HTML missing %q", want)
		}
	}
}

func TestHandleAuditLogs_EscapesUntrustedXSSPayloads(t *testing.T) {
	withAuditTestBackend(t, http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		_ = json.NewEncoder(w).Encode(map[string]any{
			"items": []map[string]any{{
				"id":             501,
				"occurred_at":    "2026-12-05T12:00:00Z",
				"actor_username": `<script>alert('xss-actor')</script>`,
				"actor_role":     `admin"><script>alert(1)</script>`,
				"entity_type":    "bill",
				"entity_id":      `javascript:alert(1)`,
				"action":         "update",
				"old_values":     map[string]string{"note": `<script>alert('xss-old')</script>`},
				"new_values":     map[string]string{"note": `<img src=x onerror=alert('xss-new')>`},
				"changed_fields": []string{`<script>alert('xss-field')</script>`},
				"reason":         `<script>alert('xss-reason')</script>`,
				"trace_id":       `"><script>alert('xss-trace')</script>`,
			}},
			"has_more": false,
		})
	}))

	adminSess, cleanup := createTestSession(models.RoleAdmin, 1, "audit-xss-admin")
	t.Cleanup(cleanup)

	req := httptest.NewRequest(http.MethodGet, "/dashboard/audit-logs", nil)
	req.AddCookie(&http.Cookie{Name: "session_id", Value: adminSess})
	rr := httptest.NewRecorder()
	HandleAuditLogs(rr, req)

	if rr.Code != http.StatusOK {
		t.Fatalf("status = %d, want 200", rr.Code)
	}

	body := rr.Body.String()
	for _, forbidden := range []string{
		`<script>alert('xss-actor')</script>`,
		`<script>alert('xss-old')</script>`,
		`<img src=x onerror=alert('xss-new')>`,
		`<script>alert('xss-field')</script>`,
		`<script>alert('xss-reason')</script>`,
		`<script>alert('xss-trace')</script>`,
		`href="javascript:`,
	} {
		if strings.Contains(body, forbidden) {
			t.Errorf("unescaped XSS payload found in rendered HTML: %s", forbidden)
		}
	}

	// Confirm the content was rendered in HTML-escaped form rather than silently dropped.
	if !strings.Contains(body, `&lt;script&gt;alert(&#39;xss-actor&#39;)&lt;/script&gt;`) {
		t.Errorf("expected HTML-escaped actor_username in rendered output")
	}
}

func TestHandleAuditLogs_SoftFailOnBackendErrorWithoutLeakingInternals(t *testing.T) {
	const internalLeak = "dial tcp 10.244.0.99:3306 mysql-internal.svc.cluster.local access denied"
	srv := withAuditTestBackend(t, http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		w.WriteHeader(http.StatusBadGateway)
		_, _ = io.WriteString(w, internalLeak)
	}))

	adminSess, cleanup := createTestSession(models.RoleAdmin, 1, "audit-err-admin")
	t.Cleanup(cleanup)

	t.Run("HTML page soft-fails with 200 and safe banner", func(t *testing.T) {
		req := httptest.NewRequest(http.MethodGet, "/dashboard/audit-logs?entity_type=bill", nil)
		req.AddCookie(&http.Cookie{Name: "session_id", Value: adminSess})
		rr := httptest.NewRecorder()
		HandleAuditLogs(rr, req)

		if rr.Code != http.StatusOK {
			t.Fatalf("soft-fail status = %d, want 200", rr.Code)
		}
		body := rr.Body.String()
		if !strings.Contains(body, `role="alert"`) {
			t.Errorf("expected error alert banner on soft-fail render")
		}
		for _, secret := range []string{internalLeak, "10.244.0.99", "mysql-internal.svc.cluster.local", srv.URL} {
			if strings.Contains(body, secret) {
				t.Errorf("internal error detail %q leaked into HTML page", secret)
			}
		}
	})

	t.Run("JSON API returns 502 without leaking internals", func(t *testing.T) {
		req := httptest.NewRequest(http.MethodGet, "/api/audit-logs", nil)
		req.AddCookie(&http.Cookie{Name: "session_id", Value: adminSess})
		rr := httptest.NewRecorder()
		HandleAuditLogsAPI(rr, req)

		if rr.Code != http.StatusBadGateway {
			t.Fatalf("API status = %d, want 502", rr.Code)
		}
		body := rr.Body.String()
		for _, secret := range []string{internalLeak, "10.244.0.99", srv.URL} {
			if strings.Contains(body, secret) {
				t.Errorf("internal error detail %q leaked into JSON API", secret)
			}
		}
	})
}

func TestHandleAuditLogsAPI_ProxiesJSONAndValidatesParams(t *testing.T) {
	var gotPath, gotQuery string
	withAuditTestBackend(t, http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		gotPath = r.URL.Path
		gotQuery = r.URL.RawQuery
		w.Header().Set("Content-Type", "application/json")
		_, _ = io.WriteString(w, `{"items":[{"id":88,"entity_type":"product","entity_id":"12","action":"update"}],"has_more":true,"next_before_id":88}`)
	}))

	adminSess, cleanup := createTestSession(models.RoleAdmin, 1, "audit-api-admin")
	t.Cleanup(cleanup)

	t.Run("happy path JSON proxy", func(t *testing.T) {
		req := httptest.NewRequest(http.MethodGet, "/api/audit-logs?entity_type=product&limit=25&before_id=500", nil)
		req.AddCookie(&http.Cookie{Name: "session_id", Value: adminSess})
		rr := httptest.NewRecorder()
		HandleAuditLogsAPI(rr, req)

		if rr.Code != http.StatusOK {
			t.Fatalf("status = %d, body = %s", rr.Code, rr.Body.String())
		}
		if gotPath != "/api/v2/audit-logs" {
			t.Errorf("backend path = %q", gotPath)
		}
		if !strings.Contains(gotQuery, "entity_type=product") || !strings.Contains(gotQuery, "limit=25") || !strings.Contains(gotQuery, "before_id=500") {
			t.Errorf("unexpected backend query: %q", gotQuery)
		}
		var out models.AuditLogListResponse
		if err := json.Unmarshal(rr.Body.Bytes(), &out); err != nil {
			t.Fatalf("decode JSON response: %v", err)
		}
		if len(out.Items) != 1 || out.Items[0].ID != 88 || !out.HasMore || out.NextBeforeID != 88 {
			t.Errorf("unexpected response body: %+v", out)
		}
	})

	t.Run("invalid query param returns 400", func(t *testing.T) {
		req := httptest.NewRequest(http.MethodGet, "/api/audit-logs?actor_user_id=notanumber", nil)
		req.AddCookie(&http.Cookie{Name: "session_id", Value: adminSess})
		rr := httptest.NewRecorder()
		HandleAuditLogsAPI(rr, req)

		if rr.Code != http.StatusBadRequest {
			t.Errorf("status = %d, want 400", rr.Code)
		}
	})
}

func TestDetailTemplates_AuditMetadataPresentVsAbsent(t *testing.T) {
	createdBy := 4
	updatedBy := 9

	type detailCase struct {
		templateName string
		entityType   string
		entityID     string
		withMeta     map[string]interface{}
		withoutMeta  map[string]interface{}
	}

	cases := []detailCase{
		{
			templateName: "invoice-detail",
			entityType:   "bill",
			entityID:     "42",
			withMeta: map[string]interface{}{
				"title":            "تفاصيل الفاتورة",
				"invoice_id":       "42",
				"maintenance_cost": 0.0,
				"invoice": models.Invoice{
					ID:             42,
					SequenceNumber: 1001,
					CreatedBy:      &createdBy,
					UpdatedBy:      &updatedBy,
					CreatedByName:  "أحمد",
					UpdatedByName:  "سارة",
					UpdatedAt:      "2026-12-05T10:30:00Z",
				},
			},
			withoutMeta: map[string]interface{}{
				"title":            "تفاصيل الفاتورة",
				"invoice_id":       "42",
				"maintenance_cost": 0.0,
				"invoice":          models.Invoice{ID: 42, SequenceNumber: 1001},
			},
		},
		{
			templateName: "credit-invoice-detail",
			entityType:   "credit_note",
			entityID:     "505",
			withMeta: map[string]interface{}{
				"title": "إشعار دائن",
				"invoice": models.Invoice{
					ID:            17,
					CreditNoteID:  505,
					CreatedByName: "أحمد",
					UpdatedByName: "سارة",
					UpdatedAt:     "2026-12-05T10:30:00Z",
				},
			},
			withoutMeta: map[string]interface{}{
				"title":   "إشعار دائن",
				"invoice": models.Invoice{ID: 17},
			},
		},
		{
			templateName: "purchase-bill-detail",
			entityType:   "purchase_bill",
			entityID:     "88",
			withMeta: map[string]interface{}{
				"title":   "فاتورة شراء",
				"bill_id": "88",
				"bill": models.Invoice{
					ID:            88,
					CreatedByName: "أحمد",
					UpdatedByName: "سارة",
					UpdatedAt:     "2026-12-05T10:30:00Z",
				},
			},
			withoutMeta: map[string]interface{}{
				"title":   "فاتورة شراء",
				"bill_id": "88",
				"bill":    models.Invoice{ID: 88},
			},
		},
		{
			templateName: "cash-voucher-detail",
			entityType:   "cash_voucher",
			entityID:     "51",
			withMeta: map[string]interface{}{
				"title": "سند نقدي",
				"id":    "51",
				"voucher": map[string]interface{}{
					"created_by_name": "أحمد",
					"updated_by_name": "سارة",
					"updated_at":      "2026-12-05T10:30:00Z",
				},
			},
			withoutMeta: map[string]interface{}{
				"title":   "سند نقدي",
				"id":      "51",
				"voucher": map[string]interface{}{},
			},
		},
		{
			templateName: "product-detail",
			entityType:   "product",
			entityID:     "19",
			withMeta: map[string]interface{}{
				"title": "تفاصيل المنتج",
				"product": models.Product{
					ID:            19,
					PartName:      "فلتر زيت",
					CreatedByName: "أحمد",
					UpdatedByName: "سارة",
					UpdatedAt:     "2026-12-05T10:30:00Z",
				},
			},
			withoutMeta: map[string]interface{}{
				"title":   "تفاصيل المنتج",
				"product": models.Product{ID: 19, PartName: "فلتر زيت"},
			},
		},
		{
			templateName: "client-detail",
			entityType:   "client",
			entityID:     "23",
			withMeta: map[string]interface{}{
				"title": "تفاصيل العميل",
				"client": models.Client{
					ID:            "23",
					Name:          "عميل",
					CreatedByName: "أحمد",
					UpdatedByName: "سارة",
					UpdatedAt:     "2026-12-05T10:30:00Z",
				},
			},
			withoutMeta: map[string]interface{}{
				"title":  "تفاصيل العميل",
				"client": models.Client{ID: "23", Name: "عميل"},
			},
		},
		{
			templateName: "supplier-detail",
			entityType:   "supplier",
			entityID:     "31",
			withMeta: map[string]interface{}{
				"title": "تفاصيل المورد",
				"supplier": models.Supplier{
					ID:            31,
					Name:          "مورد",
					CreatedByName: "أحمد",
					UpdatedByName: "سارة",
					UpdatedAt:     "2026-12-05T10:30:00Z",
				},
			},
			withoutMeta: map[string]interface{}{
				"title":    "تفاصيل المورد",
				"supplier": models.Supplier{ID: 31, Name: "مورد"},
			},
		},
		{
			templateName: "order-detail",
			entityType:   "order",
			entityID:     "64",
			withMeta: map[string]interface{}{
				"title":     "تفاصيل الطلب",
				"status_ar": "مكتمل",
				"order": map[string]interface{}{
					"ID":             64,
					"SequenceNumber": "ORD-64",
					"CreatedByName":  "أحمد",
					"UpdatedByName":  "سارة",
					"UpdatedAt":      "2026-12-05T10:30:00Z",
				},
			},
			withoutMeta: map[string]interface{}{
				"title":     "تفاصيل الطلب",
				"status_ar": "مكتمل",
				"order": map[string]interface{}{
					"ID":             64,
					"SequenceNumber": "ORD-64",
				},
			},
		},
		{
			templateName: "branch-detail",
			entityType:   "branch",
			entityID:     "5",
			withMeta: map[string]interface{}{
				"title": "تفاصيل الفرع",
				"branch": models.Branch{
					ID:            5,
					Name:          "الفرع الرئيسي",
					CreatedByName: "أحمد",
					UpdatedByName: "سارة",
					UpdatedAt:     "2026-12-05T10:30:00Z",
				},
			},
			withoutMeta: map[string]interface{}{
				"title":  "تفاصيل الفرع",
				"branch": models.Branch{ID: 5, Name: "الفرع الرئيسي"},
			},
		},
		{
			templateName: "store-detail",
			entityType:   "store",
			entityID:     "8",
			withMeta: map[string]interface{}{
				"title":   "تفاصيل المخزن",
				"address": map[string]interface{}{},
				"store": models.Store{
					ID:            8,
					Name:          "المخزن الرئيسي",
					CreatedByName: "أحمد",
					UpdatedByName: "سارة",
					UpdatedAt:     "2026-12-05T10:30:00Z",
				},
			},
			withoutMeta: map[string]interface{}{
				"title":   "تفاصيل المخزن",
				"address": map[string]interface{}{},
				"store":   models.Store{ID: 8, Name: "المخزن الرئيسي"},
			},
		},
	}

	for _, tc := range cases {
		t.Run(tc.templateName, func(t *testing.T) {
			tmpl, ok := config.Templates[tc.templateName]
			if !ok || tmpl == nil {
				t.Fatalf("template %q not loaded", tc.templateName)
			}

			// 1) Present + admin role: shows metadata strip AND audit history link
			tc.withMeta["user_role"] = "admin"
			tc.withMeta["isAdmin"] = true
			var buf bytes.Buffer
			if err := tmpl.ExecuteTemplate(&buf, "base.html", tc.withMeta); err != nil {
				t.Fatalf("render withMeta failed: %v", err)
			}
			htmlWith := buf.String()
			for _, want := range []string{
				`data-audit-metadata-strip="true"`,
				"أحمد",
				"سارة",
				"2026-12-05 10:30",
				"/dashboard/audit-logs?entity_type=" + tc.entityType + "&amp;entity_id=" + tc.entityID,
				`data-role="admin"`,
			} {
				if !strings.Contains(htmlWith, want) {
					t.Errorf("%s (with meta, admin): missing %q", tc.templateName, want)
				}
			}

			// 2) Present + employee role: shows metadata strip, hides admin audit history link
			tc.withMeta["user_role"] = "employee"
			tc.withMeta["isAdmin"] = false
			buf.Reset()
			if err := tmpl.ExecuteTemplate(&buf, "base.html", tc.withMeta); err != nil {
				t.Fatalf("render withMeta (employee) failed: %v", err)
			}
			htmlEmp := buf.String()
			if !strings.Contains(htmlEmp, `data-audit-metadata-strip="true"`) {
				t.Errorf("%s (employee): expected metadata strip", tc.templateName)
			}
			if strings.Contains(htmlEmp, "/dashboard/audit-logs?entity_type="+tc.entityType) {
				t.Errorf("%s (employee): admin audit history link should not be rendered for employee", tc.templateName)
			}

			// 3) Absent metadata: graceful no-op (zero metadata strip rendered)
			tc.withoutMeta["user_role"] = "admin"
			tc.withoutMeta["isAdmin"] = true
			buf.Reset()
			if err := tmpl.ExecuteTemplate(&buf, "base.html", tc.withoutMeta); err != nil {
				t.Fatalf("render withoutMeta failed: %v", err)
			}
			if strings.Contains(buf.String(), `data-audit-metadata-strip="true"`) {
				t.Errorf("%s (without meta): metadata strip should not render when metadata is absent", tc.templateName)
			}
		})
	}
}

func TestHandleGetInvoice_RendersAuditMetadataFromBackend(t *testing.T) {
	withAuditTestBackend(t, http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		switch {
		case strings.HasPrefix(r.URL.Path, "/api/v2/bill/"):
			_ = json.NewEncoder(w).Encode(map[string]any{
				"id":               91,
				"sequence_number":  5001,
				"total":            115.0,
				"subtotal":         100.0,
				"total_before_vat": 100.0,
				"total_vat":        15.0,
				"vat":              15.0,
				"state":            3,
				"effective_date":   "2026-12-05",
				"created_by":       2,
				"updated_by":       5,
				"created_by_name":  "creator_user",
				"updated_by_name":  "editor_user",
				"updated_at":       "2026-12-05T15:00:00Z",
			})
		default:
			_, _ = io.WriteString(w, `{}`)
		}
	}))

	adminSess, cleanup := createTestSession(models.RoleAdmin, 1, "inv-meta-admin")
	t.Cleanup(cleanup)

	req := httptest.NewRequest(http.MethodGet, "/bill/91", nil)
	req = mux.SetURLVars(req, map[string]string{"id": "91"})
	req.AddCookie(&http.Cookie{Name: "session_id", Value: adminSess})
	rr := httptest.NewRecorder()
	HandleGetInvoice(rr, req)

	if rr.Code != http.StatusOK {
		t.Fatalf("status = %d, want 200", rr.Code)
	}
	body := rr.Body.String()
	for _, want := range []string{
		`data-audit-metadata-strip="true"`,
		"creator_user",
		"editor_user",
		"2026-12-05 15:00",
		"/dashboard/audit-logs?entity_type=bill&amp;entity_id=91",
	} {
		if !strings.Contains(body, want) {
			t.Errorf("invoice detail missing %q", want)
		}
	}
}

func TestHandleAuditLogs_Backend400ShowsInvalidFilters(t *testing.T) {
	withAuditTestBackend(t, http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		w.WriteHeader(http.StatusBadRequest)
		_, _ = io.WriteString(w, `{"error":"invalid query parameter"}`)
	}))

	adminSess, cleanup := createTestSession(models.RoleAdmin, 1, "audit-400-admin")
	t.Cleanup(cleanup)

	t.Run("HTML page renders invalid_filters instead of load_error", func(t *testing.T) {
		req := httptest.NewRequest(http.MethodGet, "/dashboard/audit-logs?entity_type=bill", nil)
		req.AddCookie(&http.Cookie{Name: "session_id", Value: adminSess})
		rr := httptest.NewRecorder()
		HandleAuditLogs(rr, req)

		if rr.Code != http.StatusOK {
			t.Fatalf("status = %d, want 200", rr.Code)
		}
		body := rr.Body.String()
		if !strings.Contains(body, resources.L("audit.invalid_filters")) {
			t.Errorf("expected invalid_filters message in body")
		}
		if strings.Contains(body, resources.L("audit.load_error")) {
			t.Errorf("did not expect generic load_error message on 400")
		}
	})

	t.Run("JSON API returns 400", func(t *testing.T) {
		req := httptest.NewRequest(http.MethodGet, "/api/audit-logs?entity_type=bill", nil)
		req.AddCookie(&http.Cookie{Name: "session_id", Value: adminSess})
		rr := httptest.NewRecorder()
		HandleAuditLogsAPI(rr, req)

		if rr.Code != http.StatusBadRequest {
			t.Fatalf("status = %d, want 400", rr.Code)
		}
	})
}

func TestCreditInvoiceDetail_FallsBackToBillAuditLinkWhenCreditNoteIDAbsent(t *testing.T) {
	tmpl := config.Templates["credit-invoice-detail"]
	if tmpl == nil {
		t.Fatal("credit-invoice-detail template not loaded")
	}
	var buf bytes.Buffer
	err := tmpl.ExecuteTemplate(&buf, "base.html", map[string]interface{}{
		"title":     "إشعار دائن",
		"user_role": "admin",
		"isAdmin":   true,
		"invoice":   models.Invoice{ID: 17},
	})
	if err != nil {
		t.Fatalf("render failed: %v", err)
	}
	body := buf.String()
	if !strings.Contains(body, "/dashboard/audit-logs?entity_type=bill&amp;entity_id=17") {
		t.Errorf("expected fallback bill audit link when CreditNoteID is 0")
	}
	if strings.Contains(body, "entity_type=credit_note&amp;entity_id=17") {
		t.Errorf("must never wire bill.id as entity_type=credit_note")
	}
}

func TestStoreBranchSupplierDetail_RenderAuditMetadataFromDetailEndpoints(t *testing.T) {
	withAuditTestBackend(t, http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		switch {
		case r.Method == http.MethodGet && r.URL.Path == "/api/v2/store/14":
			_ = json.NewEncoder(w).Encode(map[string]any{
				"detail": map[string]any{
					"id":              14,
					"name":            "مخزن الشرق",
					"created_by":      1,
					"updated_by":      2,
					"created_by_name": "store_creator",
					"updated_by_name": "store_editor",
					"updated_at":      "2026-12-05T09:15:00Z",
				},
			})
		case r.Method == http.MethodGet && r.URL.Path == "/api/v2/branch/22":
			_ = json.NewEncoder(w).Encode(map[string]any{
				"detail": map[string]any{
					"id":              22,
					"name":            "فرع الشمال",
					"is_active":       true,
					"created_by":      3,
					"updated_by":      4,
					"created_by_name": "branch_creator",
					"updated_by_name": "branch_editor",
					"updated_at":      "2026-12-05T10:20:00Z",
					"stores":          []any{},
				},
			})
		case r.Method == http.MethodGet && r.URL.Path == "/api/v2/supplier/35":
			_ = json.NewEncoder(w).Encode(map[string]any{
				"detail": map[string]any{
					"id":              35,
					"name":            "مورد الخليج",
					"created_by":      5,
					"updated_by":      6,
					"created_by_name": "supplier_creator",
					"updated_by_name": "supplier_editor",
					"updated_at":      "2026-12-05T11:45:00Z",
				},
			})
		default:
			// List endpoints deliberately omit audit metadata (empty list).
			_, _ = io.WriteString(w, `[]`)
		}
	}))

	adminSess, cleanup := createTestSession(models.RoleAdmin, 1, "detail-meta-admin")
	t.Cleanup(cleanup)

	t.Run("HandleStoreDetail uses GET /api/v2/store/:id", func(t *testing.T) {
		req := httptest.NewRequest(http.MethodGet, "/dashboard/stores/14", nil)
		req = mux.SetURLVars(req, map[string]string{"id": "14"})
		req.AddCookie(&http.Cookie{Name: "session_id", Value: adminSess})
		rr := httptest.NewRecorder()
		HandleStoreDetail(rr, req)
		if rr.Code != http.StatusOK {
			t.Fatalf("status = %d", rr.Code)
		}
		body := rr.Body.String()
		for _, want := range []string{"store_creator", "store_editor", "2026-12-05 09:15"} {
			if !strings.Contains(body, want) {
				t.Errorf("store detail missing %q", want)
			}
		}
	})

	t.Run("HandleBranchDetail uses GET /api/v2/branch/:id", func(t *testing.T) {
		req := httptest.NewRequest(http.MethodGet, "/dashboard/branches/22", nil)
		req = mux.SetURLVars(req, map[string]string{"id": "22"})
		req.AddCookie(&http.Cookie{Name: "session_id", Value: adminSess})
		rr := httptest.NewRecorder()
		HandleBranchDetail(rr, req)
		if rr.Code != http.StatusOK {
			t.Fatalf("status = %d", rr.Code)
		}
		body := rr.Body.String()
		for _, want := range []string{"branch_creator", "branch_editor", "2026-12-05 10:20"} {
			if !strings.Contains(body, want) {
				t.Errorf("branch detail missing %q", want)
			}
		}
	})

	t.Run("HandleSupplierDetail uses GET /api/v2/supplier/:id", func(t *testing.T) {
		req := httptest.NewRequest(http.MethodGet, "/dashboard/suppliers/35", nil)
		req = mux.SetURLVars(req, map[string]string{"id": "35"})
		req.AddCookie(&http.Cookie{Name: "session_id", Value: adminSess})
		rr := httptest.NewRecorder()
		HandleSupplierDetail(rr, req)
		if rr.Code != http.StatusOK {
			t.Fatalf("status = %d", rr.Code)
		}
		body := rr.Body.String()
		for _, want := range []string{"supplier_creator", "supplier_editor", "2026-12-05 11:45"} {
			if !strings.Contains(body, want) {
				t.Errorf("supplier detail missing %q", want)
			}
		}
	})
}
