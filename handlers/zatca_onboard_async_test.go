package handlers

import (
	"bytes"
	"encoding/json"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"runtime"
	"strings"
	"testing"

	"afrita/config"
	"afrita/helpers"
	"afrita/observability"
	"afrita/resources"

	"github.com/gorilla/mux"
)

// TestZatcaOnboard_BackendEmpty200_DoesNotClaimActive locks down the contract
// that a 200 response from the backend with an empty body means "OTP accepted,
// onboarding queued for async processing", NOT "branch is now active".
//
// The backend handler `OnboardBranchZatca` enqueues the job via
// `h.pub.OnboadBranch(branchID)` and returns 200 immediately. The async
// worker later updates `onboard_state` (csr → compliance → invoices →
// done|failed) and eventually flips `zatca_status` to 1 (active).
//
// If our frontend echoes back `zatca_status: 1` here it will lie to the user
// and corrupt the in-memory `zatcaStatusByBranch` map.
func TestZatcaOnboard_BackendEmpty200_DoesNotClaimActive(t *testing.T) {
	fake := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		// Mirror the real backend: 200 with empty body.
		w.WriteHeader(http.StatusOK)
	}))
	defer fake.Close()

	prevDomain := config.BackendDomain
	config.BackendDomain = strings.TrimRight(fake.URL, "/")
	defer func() { config.BackendDomain = prevDomain }()

	const sessionID = "test-session-onboard-async"
	config.SessionTokens[sessionID] = "fake-jwt"
	defer delete(config.SessionTokens, sessionID)

	body, _ := json.Marshal(map[string]string{"otp": "123456"})
	req := httptest.NewRequest(http.MethodPost, "/api/zatca/branch/42/onboard", bytes.NewReader(body))
	req = mux.SetURLVars(req, map[string]string{"id": "42"})
	req.AddCookie(&http.Cookie{Name: "session_id", Value: sessionID})
	req.Header.Set("Content-Type", "application/json")

	rr := httptest.NewRecorder()
	HandleZatcaOnboard(rr, req)

	if rr.Code != http.StatusOK {
		t.Fatalf("want 200, got %d: %s", rr.Code, rr.Body.String())
	}

	var resp map[string]interface{}
	if err := json.Unmarshal(rr.Body.Bytes(), &resp); err != nil {
		t.Fatalf("decode response: %v body=%s", err, rr.Body.String())
	}

	// Must NOT claim active.
	if status, _ := resp["zatca_status"].(float64); int(status) == 1 {
		t.Errorf("zatca_status must not be 1 (active) on async-queued response; got %v", resp["zatca_status"])
	}

	// Should mark processing so the client polls.
	if processing, _ := resp["processing"].(bool); !processing {
		t.Errorf("expected processing=true on async-queued response; got %v", resp["processing"])
	}

	// Should expose an onboard_state value (csr is the first worker step).
	if state, _ := resp["onboard_state"].(string); state == "" {
		t.Errorf("expected onboard_state to be set; got empty")
	}
}

// TestFetchZatcaConfigForBranch_SurfacesOnboardState verifies the GET helper
// reads `onboard_state` and `last_error` from the backend (added in the dev
// schema for the async-onboarding worker) and exposes them on
// ZatcaBranchStatus so the polling UI can show progress.
func TestFetchZatcaConfigForBranch_SurfacesOnboardState(t *testing.T) {
	fake := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		_ = json.NewEncoder(w).Encode(map[string]interface{}{
			"orgid": "", "orgunit": "", "orgname": "",
			"csrcountry": "SA", "csrloc": "", "bizcat": "",
			"vat": "", "crn": "",
			"street": "", "building": "", "district": "", "postal": "",
			"csrlen": 0, "prodlen": 0,
			"zatca_status":  3,
			"name":          "Test",
			"onboard_state": "compliance",
			"last_error":    "",
		})
	}))
	defer fake.Close()

	prevDomain := config.BackendDomain
	config.BackendDomain = strings.TrimRight(fake.URL, "/")
	defer func() { config.BackendDomain = prevDomain }()

	const sessionID = "test-session-onboard-state"
	config.SessionTokens[sessionID] = "fake-jwt"
	defer delete(config.SessionTokens, sessionID)

	got, err := FetchZatcaConfigForBranch(sessionID, 7)
	if err != nil {
		t.Fatalf("fetch: %v", err)
	}
	if got.OnboardState != "compliance" {
		t.Errorf("OnboardState: want %q, got %q", "compliance", got.OnboardState)
	}
}

// TestZatcaOnboard_BackendJSON200_NormalizesMessageAndNeverClaimsActive verifies
// that when the backend returns 200 OK with JSON (including raw English detail
// or an optimistic zatca_status=1), HandleZatcaOnboard returns a clean localized
// message with processing=true, zatca_status=3, onboard_state="csr", and never
// claims zatca_status=1.
func TestZatcaOnboard_BackendJSON200_NormalizesMessageAndNeverClaimsActive(t *testing.T) {
	cases := []struct {
		name           string
		backendPayload string
		wantState      string
	}{
		{
			name:           "async accepted json from ifritah-go",
			backendPayload: `{"detail":"onboarding accepted","processing":true,"zatca_status":3,"onboard_state":"csr"}`,
			wantState:      "csr",
		},
		{
			name:           "optimistic backend response never leaks active status",
			backendPayload: `{"detail":"success","zatca_status":1,"onboard_state":"done"}`,
			wantState:      "csr",
		},
		{
			name:           "in-progress compliance state preserved",
			backendPayload: `{"detail":"onboarding accepted","processing":true,"zatca_status":3,"onboard_state":"compliance"}`,
			wantState:      "compliance",
		},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			fake := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				w.Header().Set("Content-Type", "application/json")
				w.WriteHeader(http.StatusOK)
				_, _ = w.Write([]byte(tc.backendPayload))
			}))
			defer fake.Close()

			prevDomain := config.BackendDomain
			config.BackendDomain = strings.TrimRight(fake.URL, "/")
			defer func() { config.BackendDomain = prevDomain }()

			const sessionID = "test-session-onboard-json-200"
			config.SessionTokensMutex.Lock()
			config.SessionTokens[sessionID] = "fake-jwt"
			config.SessionTokensMutex.Unlock()
			defer func() {
				config.SessionTokensMutex.Lock()
				delete(config.SessionTokens, sessionID)
				config.SessionTokensMutex.Unlock()
			}()

			body, _ := json.Marshal(map[string]string{"otp": "654321"})
			req := httptest.NewRequest(http.MethodPost, "/api/zatca/branch/42/onboard", bytes.NewReader(body))
			req = mux.SetURLVars(req, map[string]string{"id": "42"})
			req.AddCookie(&http.Cookie{Name: "session_id", Value: sessionID})
			req.Header.Set("Content-Type", "application/json")

			rr := httptest.NewRecorder()
			HandleZatcaOnboard(rr, req)

			if rr.Code != http.StatusOK {
				t.Fatalf("want 200, got %d: %s", rr.Code, rr.Body.String())
			}

			var resp map[string]interface{}
			if err := json.Unmarshal(rr.Body.Bytes(), &resp); err != nil {
				t.Fatalf("decode response: %v body=%s", err, rr.Body.String())
			}
			if gotDetail, _ := resp["detail"].(string); gotDetail != resources.L("tpl.settings.zatca_onboard_accepted") {
				t.Errorf("detail = %q, want localized %q", gotDetail, resources.L("tpl.settings.zatca_onboard_accepted"))
			}
			if processing, _ := resp["processing"].(bool); !processing {
				t.Errorf("processing = %v, want true", resp["processing"])
			}
			if status, _ := resp["zatca_status"].(float64); int(status) != 3 {
				t.Errorf("zatca_status = %v, want 3 (never 1)", resp["zatca_status"])
			}
			if state, _ := resp["onboard_state"].(string); state != tc.wantState {
				t.Errorf("onboard_state = %q, want %q", state, tc.wantState)
			}
		})
	}
}

// TestHandleGetZatcaConfig_DecodesOnboardStateAndLastError verifies
// HandleGetZatcaConfig decodes plain strings, sql.NullString objects, and null
// for onboard_state and last_error and returns them cleanly in JSON.
func TestHandleGetZatcaConfig_DecodesOnboardStateAndLastError(t *testing.T) {
	cases := []struct {
		name      string
		body      string
		wantState string
		wantErr   string
		wantStat  int
	}{
		{
			name:      "plain string failed with error",
			body:      `{"zatca_status":3,"name":"Main","onboard_state":"failed","last_error":"ZATCA 401: invalid OTP"}`,
			wantState: "failed",
			wantErr:   "ZATCA 401: invalid OTP",
			wantStat:  3,
		},
		{
			name:      "sql NullString objects",
			body:      `{"zatca_status":3,"name":"Main","onboard_state":{"String":"failed","Valid":true},"last_error":{"String":"OTP expired","Valid":true}}`,
			wantState: "failed",
			wantErr:   "OTP expired",
			wantStat:  3,
		},
		{
			name:      "null fields decode cleanly to empty",
			body:      `{"zatca_status":1,"name":"Main","onboard_state":null,"last_error":null}`,
			wantState: "",
			wantErr:   "",
			wantStat:  1,
		},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			fake := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				w.Header().Set("Content-Type", "application/json")
				_, _ = w.Write([]byte(tc.body))
			}))
			defer fake.Close()

			prevDomain := config.BackendDomain
			config.BackendDomain = strings.TrimRight(fake.URL, "/")
			defer func() { config.BackendDomain = prevDomain }()

			const sessionID = "test-session-get-zatca-decode"
			config.SessionTokensMutex.Lock()
			config.SessionTokens[sessionID] = "fake-jwt"
			config.SessionTokensMutex.Unlock()
			defer func() {
				config.SessionTokensMutex.Lock()
				delete(config.SessionTokens, sessionID)
				config.SessionTokensMutex.Unlock()
			}()

			req := httptest.NewRequest(http.MethodGet, "/api/zatca/branch/1", nil)
			req = mux.SetURLVars(req, map[string]string{"id": "1"})
			req.AddCookie(&http.Cookie{Name: "session_id", Value: sessionID})

			rr := httptest.NewRecorder()
			HandleGetZatcaConfig(rr, req)

			if rr.Code != http.StatusOK {
				t.Fatalf("status = %d, want 200 body=%s", rr.Code, rr.Body.String())
			}

			var payload struct {
				Detail ZatcaBranchStatus `json:"detail"`
			}
			if err := json.Unmarshal(rr.Body.Bytes(), &payload); err != nil {
				t.Fatalf("decode response: %v body=%s", err, rr.Body.String())
			}
			if payload.Detail.OnboardState != tc.wantState {
				t.Errorf("onboard_state = %q, want %q", payload.Detail.OnboardState, tc.wantState)
			}
			if payload.Detail.LastError != tc.wantErr {
				t.Errorf("last_error = %q, want %q", payload.Detail.LastError, tc.wantErr)
			}
			if payload.Detail.ZatcaStatus != tc.wantStat {
				t.Errorf("zatca_status = %d, want %d", payload.Detail.ZatcaStatus, tc.wantStat)
			}
		})
	}
}

// TestHandleGetZatcaConfig_UpstreamErrorsReturnProperHTTPStatus verifies that
// backend 502/503/401/403 and connection failures propagate non-200 HTTP
// statuses (never silent 200) so the browser's backoff and hard-stop logic fire.
func TestHandleGetZatcaConfig_UpstreamErrorsReturnProperHTTPStatus(t *testing.T) {
	cases := []struct {
		name           string
		upstreamStatus int
		closeServer    bool
		wantStatus     int
	}{
		{name: "backend 502 returns 502", upstreamStatus: http.StatusBadGateway, wantStatus: http.StatusBadGateway},
		{name: "backend 503 returns 503", upstreamStatus: http.StatusServiceUnavailable, wantStatus: http.StatusServiceUnavailable},
		{name: "backend 500 returns 502", upstreamStatus: http.StatusInternalServerError, wantStatus: http.StatusBadGateway},
		{name: "backend 403 returns 403", upstreamStatus: http.StatusForbidden, wantStatus: http.StatusForbidden},
		{name: "backend 401 returns 401", upstreamStatus: http.StatusUnauthorized, wantStatus: http.StatusUnauthorized},
		{name: "connection failure returns 502", closeServer: true, wantStatus: http.StatusBadGateway},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			fake := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				w.WriteHeader(tc.upstreamStatus)
				_, _ = w.Write([]byte(`{"detail":"upstream error"}`))
			}))
			if tc.closeServer {
				fake.Close()
			} else {
				defer fake.Close()
			}

			prevDomain := config.BackendDomain
			config.BackendDomain = strings.TrimRight(fake.URL, "/")
			defer func() { config.BackendDomain = prevDomain }()

			const sessionID = "test-session-get-zatca-err"
			config.SessionTokensMutex.Lock()
			config.SessionTokens[sessionID] = "fake-jwt"
			delete(config.SessionRefreshTokens, sessionID)
			config.SessionTokensMutex.Unlock()
			defer func() {
				config.SessionTokensMutex.Lock()
				delete(config.SessionTokens, sessionID)
				config.SessionTokensMutex.Unlock()
			}()

			req := httptest.NewRequest(http.MethodGet, "/api/zatca/branch/1", nil)
			req = mux.SetURLVars(req, map[string]string{"id": "1"})
			req.AddCookie(&http.Cookie{Name: "session_id", Value: sessionID})

			rr := httptest.NewRecorder()
			HandleGetZatcaConfig(rr, req)

			if rr.Code != tc.wantStatus {
				t.Fatalf("status = %d, want %d; body=%s", rr.Code, tc.wantStatus, rr.Body.String())
			}
			if ct := rr.Header().Get("Content-Type"); !strings.Contains(ct, "application/json") {
				t.Errorf("Content-Type = %q, want application/json", ct)
			}
		})
	}
}

// TestHandleSettingsPage_RendersPersistedOnboardStateAndLastErrorSafely verifies
// that reloading /dashboard/settings passes per-branch onboard_state and
// last_error safely (HTML/script-escaped JSON) to templates/settings.html.
func TestHandleSettingsPage_RendersPersistedOnboardStateAndLastErrorSafely(t *testing.T) {
	helpers.APICache.Flush()
	t.Cleanup(func() { helpers.APICache.Flush() })

	xssPayload := `invalid OTP </script><script>alert("xss")</script>`
	fake := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		switch r.URL.Path {
		case "/api/v2/settings":
			_, _ = w.Write([]byte(`{"data":{"appearance":{"language":"ar"}}}`))
		case "/api/v2/notification/config":
			_, _ = w.Write([]byte(`{"data":{"low_stock_threshold":5,"low_stock_alert":true}}`))
		case "/api/v2/branch/all":
			_, _ = w.Write([]byte(`[{"id":7,"name":"Riyadh"}]`))
		case "/api/v2/stores/all":
			_, _ = w.Write([]byte(`[{"id":1,"name":"Main"}]`))
		case "/api/v2/branch/7/zatca":
			_ = json.NewEncoder(w).Encode(map[string]interface{}{
				"zatca_status":  3,
				"name":          "Riyadh",
				"onboard_state": "failed",
				"last_error":    xssPayload,
			})
		default:
			_, _ = w.Write([]byte(`{}`))
		}
	}))
	t.Cleanup(fake.Close)

	prevDomain := config.BackendDomain
	config.BackendDomain = strings.TrimRight(fake.URL, "/")
	t.Cleanup(func() { config.BackendDomain = prevDomain })

	const sessionID = "test-session-settings-onboard-state"
	config.SessionTokensMutex.Lock()
	config.SessionTokens[sessionID] = "tok-settings-onboard"
	config.SessionTokensMutex.Unlock()
	t.Cleanup(func() {
		config.SessionTokensMutex.Lock()
		delete(config.SessionTokens, sessionID)
		config.SessionTokensMutex.Unlock()
	})

	req := httptest.NewRequest(http.MethodGet, "/dashboard/settings", nil)
	req.AddCookie(&http.Cookie{Name: "session_id", Value: sessionID})
	rr := httptest.NewRecorder()
	HandleSettingsPage(rr, req)

	if rr.Code != http.StatusOK {
		t.Fatalf("status = %d, want 200; body=%s", rr.Code, rr.Body.String())
	}
	body := rr.Body.String()
	if !strings.Contains(body, `"7":"failed"`) {
		t.Errorf("expected settings HTML to include persisted onboard_state for branch 7")
	}
	if strings.Contains(body, `</script><script>alert("xss")</script>`) {
		t.Errorf("raw unescaped </script> from last_error leaked into settings HTML")
	}
	if !strings.Contains(body, `invalid OTP \u003c/script\u003e`) {
		t.Errorf("expected HTML-escaped JSON last_error in settings HTML")
	}
}

// TestSettingsTemplate_ZatcaPollerContract locks down the client-side polling
// and XSS-safety contract in templates/settings.html and static/js/script.js so
// regressions back to unbounded setInterval or innerHTML error rendering fail
// immediately in `go test`.
func TestSettingsTemplate_ZatcaPollerContract(t *testing.T) {
	_, thisFile, _, ok := runtime.Caller(0)
	if !ok {
		t.Fatal("failed to resolve test file path")
	}
	repoRoot := filepath.Clean(filepath.Join(filepath.Dir(thisFile), ".."))

	settingsBytes, err := os.ReadFile(filepath.Join(repoRoot, "templates", "settings.html"))
	if err != nil {
		t.Fatalf("read templates/settings.html: %v", err)
	}
	src := string(settingsBytes)

	// Must NEVER use setInterval in settings.html (single-flight recursive setTimeout only).
	if strings.Contains(src, "setInterval(") {
		t.Errorf("templates/settings.html must not use setInterval; use single-flight recursive setTimeout")
	}

	requiredSnippets := []string{
		"var zatcaPollTimer = null;",
		"var zatcaPollController = null;",
		"var zatcaPollBranchId = null;",
		"var zatcaPollToken = 0;",
		"var isSubmittingZatcaOtp = false;",
		"function zatcaGetLang()",
		"localStorage.getItem('afrita_lang')",
		"function isLoginRedirect(resp)",
		"function isActiveZatcaBranch(branchId)",
		"function isZatcaPollActiveForBranch(branchId)",
		"function isUserEditingZatcaOtpForm()",
		"result.status === 200 && result.data && result.data.processing === true",
		"submitBtn.disabled = isSubmittingZatcaOtp;",
		"if (isZatcaPollActiveForBranch(currentBranchId))",
		"if (!isActiveZatcaBranch(branchId))",
		"function stopZatcaOnboardPolling()",
		"new AbortController()",
		"zatcaPollTimer = setTimeout(pollOnce, delayMs);",
		"var ZATCA_POLL_INTERVAL_VISIBLE_MS = 3000;",
		"var ZATCA_POLL_INTERVAL_HIDDEN_MS = 10000;",
		"var ZATCA_POLL_MAX_ATTEMPTS = 30;",
		"var ZATCA_POLL_MAX_CONSECUTIVE_ERRORS = 3;",
		"var ZATCA_POLL_BACKOFF_MS = [3000, 6000, 12000];",
		"r.status === 401 || r.status === 403 || r.status === 404",
		"state === 'done' || status === 1",
		"state === 'failed'",
		"showZatcaModalConnectedState()",
		"showZatcaModalFailureState(errText)",
		"window.addEventListener('beforeunload', stopZatcaOnboardPolling);",
		"window.addEventListener('pagehide', stopZatcaOnboardPolling);",
		"errEl.textContent = errText",
	}
	for _, want := range requiredSnippets {
		if !strings.Contains(src, want) {
			t.Errorf("templates/settings.html missing required poller/UX contract snippet: %q", want)
		}
	}

	// Ensure isLoginRedirect(r) guards both submitZatcaOtp and pollZatcaOnboardStatus.
	if count := strings.Count(src, "if (isLoginRedirect(r))"); count < 2 {
		t.Errorf("expected isLoginRedirect(r) guard in both submitZatcaOtp and pollZatcaOnboardStatus (>=2), got %d", count)
	}

	// Ensure stopZatcaOnboardPolling() is invoked in all required lifecycle entrypoints.
	if count := strings.Count(src, "stopZatcaOnboardPolling()"); count < 5 {
		t.Errorf("expected stopZatcaOnboardPolling() to be called across lifecycle hooks (>=5), got %d", count)
	}

	// Ensure #zatca-otp-error is never written via innerHTML.
	if strings.Contains(src, "errEl.innerHTML") || strings.Contains(src, "zatca-otp-error').innerHTML") {
		t.Errorf("templates/settings.html must render ZATCA OTP errors via textContent only, never innerHTML")
	}

	// Ensure showToast renders messages via textContent (zero innerHTML XSS).
	scriptBytes, err := os.ReadFile(filepath.Join(repoRoot, "static", "js", "script.js"))
	if err != nil {
		t.Fatalf("read static/js/script.js: %v", err)
	}
	scriptSrc := string(scriptBytes)
	if strings.Contains(scriptSrc, "'<span>' + message + '</span>'") {
		t.Errorf("static/js/script.js showToast must not concatenate message into innerHTML")
	}
	if !strings.Contains(scriptSrc, "msgSpan.textContent = String(message);") {
		t.Errorf("static/js/script.js showToast must set message via textContent")
	}
}

// TestHandleGetZatcaConfig_401LogsExactlyOnce verifies that when the backend
// returns 401 (including via token-refresh retry failure or post-refresh 401),
// HandleGetZatcaConfig returns HTTP 401 and logs "zatca upstream error" once
// rather than double-logging.
func TestHandleGetZatcaConfig_401LogsExactlyOnce(t *testing.T) {
	prevLogger := slog.Default()
	t.Cleanup(func() { slog.SetDefault(prevLogger) })

	cases := []struct {
		name         string
		withRefresh  bool
		refreshReply int
	}{
		{name: "401 without refresh token", withRefresh: false},
		{name: "401 after successful refresh still returning 401", withRefresh: true, refreshReply: http.StatusOK},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			var logBuf bytes.Buffer
			slog.SetDefault(observability.NewLogger(&logBuf, "info", "ifritah-frontend", "tenant-401"))

			fake := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				if r.URL.Path == "/api/v2/refresh" {
					w.Header().Set("Content-Type", "application/json")
					w.WriteHeader(tc.refreshReply)
					_, _ = w.Write([]byte(`{"access_token":"refreshed-jwt"}`))
					return
				}
				w.WriteHeader(http.StatusUnauthorized)
				_, _ = w.Write([]byte(`{"detail":"unauthorized"}`))
			}))
			defer fake.Close()

			prevDomain := config.BackendDomain
			config.BackendDomain = strings.TrimRight(fake.URL, "/")
			defer func() { config.BackendDomain = prevDomain }()

			const sessionID = "test-session-401-single-log"
			config.SessionTokensMutex.Lock()
			config.SessionTokens[sessionID] = "fake-jwt"
			if tc.withRefresh {
				config.SessionRefreshTokens[sessionID] = "fake-refresh"
			} else {
				delete(config.SessionRefreshTokens, sessionID)
			}
			config.SessionTokensMutex.Unlock()
			defer func() {
				config.SessionTokensMutex.Lock()
				delete(config.SessionTokens, sessionID)
				delete(config.SessionRefreshTokens, sessionID)
				config.SessionTokensMutex.Unlock()
			}()

			req := httptest.NewRequest(http.MethodGet, "/api/zatca/branch/1", nil)
			req = mux.SetURLVars(req, map[string]string{"id": "1"})
			req.AddCookie(&http.Cookie{Name: "session_id", Value: sessionID})

			rr := httptest.NewRecorder()
			HandleGetZatcaConfig(rr, req)

			if rr.Code != http.StatusUnauthorized {
				t.Fatalf("status = %d, want 401; body=%s", rr.Code, rr.Body.String())
			}

			logCount := strings.Count(logBuf.String(), `"msg":"zatca upstream error"`)
			if logCount != 1 {
				t.Errorf("expected exactly 1 'zatca upstream error' log entry, got %d:\n%s", logCount, logBuf.String())
			}
		})
	}
}
