package helpers

import (
	"afrita/config"
	"afrita/models"
	"afrita/observability"
	"bytes"
	"context"
	"encoding/base64"
	"encoding/json"
	"fmt"
	"io"
	"log"
	"net/http"
	"os"
	"strconv"
	"strings"
	"time"

	"go.opentelemetry.io/contrib/instrumentation/net/http/otelhttp"
)

// apiDebug gates verbose [API ...] tracelogs (request body, response status,
// user-supplied query strings) behind an env flag. Logging the raw user
// `query` and full request bodies on every list call is a PII / log-injection
// risk and very noisy in prod. Opt-in with AFRITA_API_DEBUG=1.
var apiDebug = os.Getenv("AFRITA_API_DEBUG") == "1"

// Log format constants for apiLogf — keep duplicated emoji-prefixed strings
// out of the call sites (SonarCloud S1192 / "no duplicated string literals").
const (
	logFmtAPIRequest = "🔵 [API REQUEST] POST %s%s"
	logFmtAPIBody    = "🔵 [API BODY] %s"
	logFmtAPIRespErr = "🔴 [API RESPONSE] Status: %d"
	logMsgAPIRespOK  = "🟢 [API RESPONSE] Status: 200 OK"
)

// apiLogf is a no-op unless AFRITA_API_DEBUG=1 in the environment.
func apiLogf(format string, args ...interface{}) {
	if !apiDebug {
		return
	}
	// Defensive: scrub CR/LF from any string args so an attacker can't forge
	// extra log lines via injected user input (CWE-117).
	for i, a := range args {
		if s, ok := a.(string); ok {
			args[i] = strings.NewReplacer("\r", " ", "\n", " ").Replace(s)
		}
	}
	log.Printf(format, args...)
}

// NewInstrumentedTransport wraps base with otelhttp.NewTransport using the
// dynamic global OTel propagator so outbound HTTP calls automatically inject
// W3C traceparent, tracestate, and baggage headers from req.Context().
func NewInstrumentedTransport(base http.RoundTripper) http.RoundTripper {
	if base == nil {
		base = http.DefaultTransport
	}
	return otelhttp.NewTransport(base, otelhttp.WithPropagators(observability.GlobalPropagator()))
}

// HttpClient is the shared HTTP client for API calls. Exported for test injection.
// Uses an optimized transport with connection pooling and keep-alive wrapped
// with OpenTelemetry HTTP instrumentation.
var HttpClient = &http.Client{
	Timeout: 20 * time.Second,
	Transport: NewInstrumentedTransport(&http.Transport{
		MaxIdleConns:        50,
		MaxIdleConnsPerHost: 20,
		IdleConnTimeout:     120 * time.Second,
		DisableCompression:  false,
		ForceAttemptHTTP2:   true,
	}),
}

func GetTokenFromRequest(r *http.Request) string {
	cookie, err := r.Cookie("session_id")
	if err != nil {
		return ""
	}
	config.SessionTokensMutex.RLock()
	token, exists := config.SessionTokens[cookie.Value]
	config.SessionTokensMutex.RUnlock()
	if !exists {
		return ""
	}
	return token
}

func GetTokenOrRedirect(w http.ResponseWriter, r *http.Request) (string, bool) {
	cookie, err := r.Cookie("session_id")
	if err != nil {
		http.Redirect(w, r, "/", http.StatusSeeOther)
		return "", false
	}

	sessionID := cookie.Value
	config.SessionTokensMutex.RLock()
	token, exists := config.SessionTokens[sessionID]
	config.SessionTokensMutex.RUnlock()
	if !exists || token == "" {
		http.Redirect(w, r, "/", http.StatusSeeOther)
		return "", false
	}

	if !RefreshTokenIfNeeded(w, r, sessionID) {
		http.Redirect(w, r, "/", http.StatusSeeOther)
		return "", false
	}

	config.SessionTokensMutex.RLock()
	token = config.SessionTokens[sessionID]
	config.SessionTokensMutex.RUnlock()
	if token == "" {
		http.Redirect(w, r, "/", http.StatusSeeOther)
		return "", false
	}
	return token, true
}

func GetSessionIDFromRequest(r *http.Request) string {
	cookie, err := r.Cookie("session_id")
	if err != nil {
		return ""
	}
	return cookie.Value
}

func HandleUnauthorized(w http.ResponseWriter, r *http.Request) {
	// Just write 401 — DO NOT delete session cookie or redirect here.
	// The TokenRefreshMiddleware wraps the response, intercepts the 401,
	// attempts a token refresh using the refresh token, and either:
	//   - on success: clears pending headers and issues a redirect so the
	//     browser retries the request with the new token
	//   - on failure: clears the cookie and redirects to login
	// If we delete the cookie or redirect here, the middleware can't
	// recover the session and the user gets logged out unnecessarily.
	w.WriteHeader(http.StatusUnauthorized)
}

func IsUnauthorizedError(err error) bool {
	if err == nil {
		return false
	}
	errStr := err.Error()
	return StringContains(errStr, "backend status 401") ||
		StringContains(errStr, "unauthorized") ||
		StringContains(errStr, "no session token")
}

func StringContains(s, substr string) bool {
	for i := 0; i <= len(s)-len(substr); i++ {
		if s[i:i+len(substr)] == substr {
			return true
		}
	}
	return false
}

// applyListFilters adds query / state to a backend list payload only when
// set, so empty fields fall through to BE defaults. Used by the bill and
// purchase-bill list fetchers (formerly duplicated inline).
//
// Sort is FE-only (backend ignores sort/dir on list endpoints — see
// search-and-filters mailbox msg #10), so we no longer forward them.
func applyListFilters(payload map[string]interface{}, query, stateFilter string) {
	if query != "" {
		payload["query"] = query
		apiLogf("🔵 [API SEARCH] query=%s", query)
	}
	if stateFilter != "" {
		if v, err := strconv.Atoi(stateFilter); err == nil {
			payload["state"] = v
		}
	}
}

// InjectCorrelationHeaders propagates X-Request-ID from req.Context() onto
// outbound backend requests when the header is not already set.
func InjectCorrelationHeaders(req *http.Request) {
	if req == nil {
		return
	}
	if req.Header.Get(observability.RequestIDHeader) == "" {
		if reqID := observability.RequestIDFromContext(req.Context()); reqID != "" {
			req.Header.Set(observability.RequestIDHeader, reqID)
		}
	}
}

// DoRequest executes an outbound HTTP request through HttpClient with
// X-Request-ID correlation header injection and OTel traceparent propagation.
func DoRequest(req *http.Request) (*http.Response, error) {
	InjectCorrelationHeaders(req)
	return HttpClient.Do(req)
}

func DoAuthedRequest(req *http.Request, token string) (*http.Response, error) {
	req.Header.Set("Authorization", "Bearer "+token)
	return DoRequest(req)
}

// DoAuthedRequestWithRetry performs an authenticated request and retries with refresh token on 401
func DoAuthedRequestWithRetry(req *http.Request, sessionID string) (*http.Response, error) {
	// Get current access token
	config.SessionTokensMutex.RLock()
	accessToken, hasAccess := config.SessionTokens[sessionID]
	refreshToken, hasRefresh := config.SessionRefreshTokens[sessionID]
	config.SessionTokensMutex.RUnlock()

	if !hasAccess {
		return nil, fmt.Errorf("no session token")
	}

	// Clone the request to retry if needed
	var bodyBytes []byte
	if req.Body != nil {
		bodyBytes, _ = io.ReadAll(req.Body)
		req.Body = io.NopCloser(bytes.NewBuffer(bodyBytes))
	}

	// Try with current access token
	req.Header.Set("Authorization", "Bearer "+accessToken)
	InjectCorrelationHeaders(req)
	resp, err := HttpClient.Do(req)
	if err != nil {
		return nil, err
	}

	// If not 401, return the response
	if resp.StatusCode != http.StatusUnauthorized {
		return resp, nil
	}
	resp.Body.Close()

	// Try to refresh the token
	if !hasRefresh || refreshToken == "" {
		return nil, fmt.Errorf("unauthorized - no refresh token")
	}

	// Request new access token using refresh token (preserving request context & correlation ID)
	refreshReq, err := http.NewRequestWithContext(req.Context(), http.MethodPost, config.BackendDomain+"/api/v2/refresh", nil)
	if err != nil {
		return nil, fmt.Errorf("refresh build failed: %w", err)
	}
	refreshReq.Header.Set("Authorization", "Bearer "+refreshToken)
	if reqID := req.Header.Get(observability.RequestIDHeader); reqID != "" {
		refreshReq.Header.Set(observability.RequestIDHeader, reqID)
	}
	InjectCorrelationHeaders(refreshReq)
	refreshResp, err := HttpClient.Do(refreshReq)
	if err != nil {
		return nil, fmt.Errorf("refresh failed: %v", err)
	}
	defer refreshResp.Body.Close()

	if refreshResp.StatusCode != http.StatusOK {
		return nil, fmt.Errorf("unauthorized - refresh failed")
	}

	var authResp models.AuthResponse
	if err := json.NewDecoder(refreshResp.Body).Decode(&authResp); err != nil {
		return nil, fmt.Errorf("refresh decode error: %v", err)
	}

	// Update session with new tokens
	config.SessionTokensMutex.Lock()
	config.SessionTokens[sessionID] = authResp.AccessToken
	if authResp.RefreshToken != "" {
		config.SessionRefreshTokens[sessionID] = authResp.RefreshToken
	}
	if role := DecodeJWTRole(authResp.AccessToken); role != "" {
		config.SessionUserRoles[sessionID] = role
	}
	config.SessionTokensMutex.Unlock()

	// Retry original request with new access token, preserving request context & X-Request-ID
	var retryBody io.Reader
	if bodyBytes != nil {
		retryBody = bytes.NewBuffer(bodyBytes)
	}
	retryReq, err := http.NewRequestWithContext(req.Context(), req.Method, req.URL.String(), retryBody)
	if err != nil {
		return nil, fmt.Errorf("retry build failed: %w", err)
	}
	for key, values := range req.Header {
		switch strings.ToLower(key) {
		case "traceparent", "tracestate", "baggage":
			// Let otelhttp inject fresh child span propagation headers on retry.
			continue
		}
		for _, value := range values {
			retryReq.Header.Add(key, value)
		}
	}
	retryReq.Header.Set("Authorization", "Bearer "+authResp.AccessToken)
	InjectCorrelationHeaders(retryReq)

	return HttpClient.Do(retryReq)
}

func normalizeCtx(ctx context.Context) context.Context {
	if ctx == nil {
		return context.Background()
	}
	return ctx
}

func FetchInvoices(token string) ([]models.Invoice, error) {
	return FetchInvoicesAllContext(context.Background(), token, 1, "", "")
}

// FetchInvoicesAll fetches bills from the backend with search + state filter.
//
// Sort is FE-only (BE returns rows in canonical keyset order). Search and
// state filter are forwarded to BE; empty values fall through to defaults.
func FetchInvoicesAll(token string, page int, query, stateFilter string) ([]models.Invoice, error) {
	return FetchInvoicesAllWithTypedContext(context.Background(), token, page, query, stateFilter, nil)
}

// FetchInvoicesAllContext fetches bills propagating ctx.
func FetchInvoicesAllContext(ctx context.Context, token string, page int, query, stateFilter string) ([]models.Invoice, error) {
	return FetchInvoicesAllWithTypedContext(ctx, token, page, query, stateFilter, nil)
}

// FetchInvoicesAllWithTyped is FetchInvoicesAll with extra typed-field
// filters (phone, sequence_number, vin) that the BE applies as prefix-LIKE
// on indexed columns. Per the contract in mailbox #19/#21.
func FetchInvoicesAllWithTyped(token string, page int, query, stateFilter string, typed map[string]string) ([]models.Invoice, error) {
	return FetchInvoicesAllWithTypedContext(context.Background(), token, page, query, stateFilter, typed)
}

// FetchInvoicesAllWithTypedContext is FetchInvoicesAllWithTyped propagating ctx.
func FetchInvoicesAllWithTypedContext(ctx context.Context, token string, page int, query, stateFilter string, typed map[string]string) ([]models.Invoice, error) {
	if page < 1 {
		page = 1
	}

	// Always fetch all bills from backend (page_number 0) and paginate client-side.
	payload := map[string]interface{}{"page_number": 0, "page_size": 10000}
	apiLogf(logFmtAPIRequest, config.BackendDomain, "/api/v2/bill/all")
	applyListFilters(payload, query, stateFilter)
	for k, v := range typed {
		if k != "" && v != "" {
			payload[k] = v
		}
	}
	body, _ := json.Marshal(payload)
	apiLogf(logFmtAPIBody, string(body))

	req, _ := http.NewRequestWithContext(normalizeCtx(ctx), http.MethodPost, config.BackendDomain+"/api/v2/bill/all", bytes.NewBuffer(body))
	req.Header.Set("Content-Type", "application/json")
	resp, err := DoAuthedRequest(req, token)
	if err != nil {
		return nil, err
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		apiLogf(logFmtAPIRespErr, resp.StatusCode)
		return nil, fmt.Errorf("backend status %d", resp.StatusCode)
	}

	apiLogf(logMsgAPIRespOK)

	bodyBytes, err := io.ReadAll(resp.Body)
	if err != nil {
		return nil, err
	}

	return decodeInvoiceList(bodyBytes)
}

// FetchAllInvoicesUnpaginated fetches ALL invoices without pagination (returns all items)
// Uses page_size=10000 to get maximum data for dashboard analytics
func FetchAllInvoicesUnpaginated(token string) ([]models.Invoice, error) {
	return FetchAllInvoicesUnpaginatedContext(context.Background(), token)
}

// FetchAllInvoicesUnpaginatedContext fetches all invoices propagating ctx.
func FetchAllInvoicesUnpaginatedContext(ctx context.Context, token string) ([]models.Invoice, error) {
	if cached, ok := APICache.Get("invoices_all"); ok {
		if v, ok := cached.([]models.Invoice); ok {
			return v, nil
		}
	}
	payload := map[string]interface{}{
		"page_number": 0,
		"page_size":   10000,
	}
	body, err := json.Marshal(payload)
	if err != nil {
		return nil, fmt.Errorf("marshal payload: %w", err)
	}

	apiLogf(logFmtAPIRequest, config.BackendDomain, "/api/v2/bill/all (page_size=10000 for dashboard)")
	apiLogf(logFmtAPIBody, string(body))

	req, _ := http.NewRequestWithContext(normalizeCtx(ctx), http.MethodPost, config.BackendDomain+"/api/v2/bill/all", bytes.NewBuffer(body))
	req.Header.Set("Content-Type", "application/json")
	resp, err := DoAuthedRequest(req, token)
	if err != nil {
		return nil, err
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		apiLogf(logFmtAPIRespErr, resp.StatusCode)
		return nil, fmt.Errorf("backend status %d", resp.StatusCode)
	}

	apiLogf(logMsgAPIRespOK)

	bodyBytes, err := io.ReadAll(resp.Body)
	if err != nil {
		return nil, err
	}

	invoices, decErr := decodeInvoiceList(bodyBytes)
	if decErr == nil {
		APICache.Set("invoices_all", invoices, CacheTTLInvoices)
	}
	return invoices, decErr
}

// FetchPurchaseBillsAll fetches purchase bills with search + state filter.
//
// Sort is FE-only (BE returns rows in canonical keyset order). Search and
// state filter are forwarded to BE; empty values fall through to defaults.
func FetchPurchaseBillsAll(token string, page int, query, stateFilter string) ([]models.Invoice, error) {
	return FetchPurchaseBillsAllContext(context.Background(), token, page, query, stateFilter)
}

// FetchPurchaseBillsAllContext fetches purchase bills propagating ctx.
func FetchPurchaseBillsAllContext(ctx context.Context, token string, page int, query, stateFilter string) ([]models.Invoice, error) {
	if page < 1 {
		page = 1
	}

	// Cache only the default dashboard call (page 1, no params)
	if page == 1 && query == "" && stateFilter == "" {
		if cached, found := APICache.Get("purchase_bills"); found {
			log.Printf("⚡ [CACHE HIT] purchase_bills")
			if v, ok := cached.([]models.Invoice); ok {
				return v, nil
			}
		}
	}

	// Always fetch all purchase bills from backend (page_number 0) and paginate client-side.
	payload := map[string]interface{}{"page_number": 0, "page_size": 10000}
	apiLogf(logFmtAPIRequest, config.BackendDomain, "/api/v2/purchase_bill/all")
	applyListFilters(payload, query, stateFilter)
	body, err := json.Marshal(payload)
	if err != nil {
		return nil, fmt.Errorf("marshal payload: %w", err)
	}
	apiLogf(logFmtAPIBody, string(body))

	req, err := http.NewRequestWithContext(normalizeCtx(ctx), http.MethodPost, config.BackendDomain+"/api/v2/purchase_bill/all", bytes.NewBuffer(body))
	if err != nil {
		return nil, fmt.Errorf("new request: %w", err)
	}
	req.Header.Set("Content-Type", "application/json")
	resp, err := DoAuthedRequest(req, token)
	if err != nil {
		return nil, err
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		apiLogf(logFmtAPIRespErr, resp.StatusCode)
		return nil, fmt.Errorf("backend status %d", resp.StatusCode)
	}

	apiLogf(logMsgAPIRespOK)

	bodyBytes, err := io.ReadAll(resp.Body)
	if err != nil {
		return nil, err
	}

	// Purchase bill list returns numeric fields as strings ("total": "287.5").
	// Decode into raw maps first, then manually coerce into []Invoice.
	result, err := decodePurchaseBillList(bodyBytes)
	if err == nil && page == 1 && query == "" && stateFilter == "" {
		APICache.Set("purchase_bills", result, CacheTTLPurchBill)
		log.Printf("💾 [CACHE SET] purchase_bills (TTL %v)", CacheTTLPurchBill)
	}
	return result, err
}

// FetchInvoicesPaginated fetches invoices with server-side pagination
// page: 1-based page number (default 1)
// perPage: items per page (default 10)
func FetchInvoicesPaginated(token string, page int, perPage int) ([]models.Invoice, error) {
	return FetchInvoicesPaginatedContext(context.Background(), token, page, perPage)
}

// FetchInvoicesPaginatedContext fetches paginated invoices propagating ctx.
func FetchInvoicesPaginatedContext(ctx context.Context, token string, page int, perPage int) ([]models.Invoice, error) {
	if page < 1 {
		page = 1
	}
	if perPage < 1 {
		perPage = 10
	}

	// Build pagination request payload
	payload := map[string]interface{}{}
	body, _ := json.Marshal(payload)

	// Debug logging
	apiLogf(logFmtAPIRequest, config.BackendDomain, "/api/v2/bill/all")
	apiLogf(logFmtAPIBody, string(body))

	req, _ := http.NewRequestWithContext(normalizeCtx(ctx), http.MethodPost, config.BackendDomain+"/api/v2/bill/all", bytes.NewBuffer(body))
	req.Header.Set("Content-Type", "application/json")
	resp, err := DoAuthedRequest(req, token)
	if err != nil {
		return nil, err
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		apiLogf(logFmtAPIRespErr, resp.StatusCode)
		return nil, fmt.Errorf("backend status %d", resp.StatusCode)
	}

	apiLogf(logMsgAPIRespOK)

	bodyBytes, err := io.ReadAll(resp.Body)
	if err != nil {
		return nil, err
	}

	trimmed := strings.TrimSpace(string(bodyBytes))
	if trimmed == "" || trimmed == "null" {
		return FetchInvoicesFallbackContext(ctx, token, page, perPage)
	}

	invoices, err := decodeInvoiceList(bodyBytes)
	if err != nil {
		return nil, err
	}
	return invoices, nil
}

func FetchInvoicesFallback(token string, page int, perPage int) ([]models.Invoice, error) {
	return FetchInvoicesFallbackContext(context.Background(), token, page, perPage)
}

// FetchInvoicesFallbackContext fetches invoices fallback propagating ctx.
func FetchInvoicesFallbackContext(ctx context.Context, token string, page int, perPage int) ([]models.Invoice, error) {
	req, _ := http.NewRequestWithContext(normalizeCtx(ctx), http.MethodPost, config.BackendDomain+"/api/v2/bill/all", bytes.NewBufferString("{}"))
	req.Header.Set("Content-Type", "application/json")
	resp, err := DoAuthedRequest(req, token)
	if err != nil {
		return nil, err
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		return nil, fmt.Errorf("backend status %d", resp.StatusCode)
	}

	bodyBytes, err := io.ReadAll(resp.Body)
	if err != nil {
		return nil, err
	}

	invoices, err := decodeInvoiceList(bodyBytes)
	if err != nil {
		return nil, err
	}

	if page > 0 && perPage > 0 {
		paged, _ := PaginateSlice(invoices, page, perPage)
		return paged, nil
	}
	return invoices, nil
}

// FetchBillRaw fetches a single bill by ID and returns ALL raw data from the backend.
func FetchBillRaw(token string, id string) (map[string]interface{}, error) {
	return FetchBillRawContext(context.Background(), token, id)
}

// FetchBillRawContext fetches a single bill by ID propagating ctx.
func FetchBillRawContext(ctx context.Context, token string, id string) (map[string]interface{}, error) {
	req, _ := http.NewRequestWithContext(normalizeCtx(ctx), http.MethodGet, config.BackendDomain+"/api/v2/bill/"+id, nil)
	resp, err := DoAuthedRequest(req, token)
	if err != nil {
		return nil, err
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		return nil, fmt.Errorf("backend status %d", resp.StatusCode)
	}

	var raw map[string]interface{}
	if err := json.NewDecoder(resp.Body).Decode(&raw); err != nil {
		return nil, err
	}
	return raw, nil
}

// FetchPurchaseBillRaw fetches a single purchase bill by ID and returns ALL raw data.
func FetchPurchaseBillRaw(token string, id string) (map[string]interface{}, error) {
	return FetchPurchaseBillRawContext(context.Background(), token, id)
}

// FetchPurchaseBillRawContext fetches a single purchase bill by ID propagating ctx.
func FetchPurchaseBillRawContext(ctx context.Context, token string, id string) (map[string]interface{}, error) {
	req, _ := http.NewRequestWithContext(normalizeCtx(ctx), http.MethodGet, config.BackendDomain+"/api/v2/purchase_bill/"+id, nil)
	resp, err := DoAuthedRequest(req, token)
	if err != nil {
		return nil, err
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		return nil, fmt.Errorf("backend status %d", resp.StatusCode)
	}

	var raw map[string]interface{}
	if err := json.NewDecoder(resp.Body).Decode(&raw); err != nil {
		return nil, err
	}
	return raw, nil
}

// FetchPurchaseBillDetail fetches a purchase bill by ID and returns structured data.
func FetchPurchaseBillDetail(token string, id string) (models.Invoice, []models.BillItem, []models.BillItem, map[string]interface{}, error) {
	return FetchPurchaseBillDetailContext(context.Background(), token, id)
}

// FetchPurchaseBillDetailContext fetches a purchase bill by ID propagating ctx.
func FetchPurchaseBillDetailContext(ctx context.Context, token string, id string) (models.Invoice, []models.BillItem, []models.BillItem, map[string]interface{}, error) {
	raw, err := FetchPurchaseBillRawContext(ctx, token, id)
	if err != nil {
		return models.Invoice{}, nil, nil, nil, err
	}

	inv, products, manualProducts, extra, err := ParseBillRaw(raw, id)
	return inv, products, manualProducts, extra, err
}

// SupplierReportResult holds all data computed for the supplier account statement.
type SupplierReportResult struct {
	Bills          []models.SupplierReportBill
	TopItems       []models.SupplierTopItem
	Summary        models.SupplierBillSummary
	Ledger         []models.LedgerEntry
	Aging          []models.AgingBucket
	PaymentMethods []models.PaymentMethodBreakdown
	Monthly        []models.MonthlySpend
}

// FetchSupplierReport calls the backend supplier report endpoint (كشف حساب).
// GET /api/v2/supplier/:id/report?from=&to=
// Falls back to the old N+1 approach if the new endpoint isn't available (404).
func FetchSupplierReport(token string, supplierID int, dateFrom, dateTo string) (SupplierReportResult, error) {
	return FetchSupplierReportContext(context.Background(), token, supplierID, dateFrom, dateTo)
}

// FetchSupplierReportContext calls the supplier report endpoint propagating ctx.
func FetchSupplierReportContext(ctx context.Context, token string, supplierID int, dateFrom, dateTo string) (SupplierReportResult, error) {
	ctx = normalizeCtx(ctx)
	var result SupplierReportResult
	cacheKey := fmt.Sprintf("supplier_report_%d_%s_%s", supplierID, dateFrom, dateTo)
	if cached, ok := APICache.Get(cacheKey); ok {
		if v, ok := cached.(SupplierReportResult); ok {
			log.Printf("⚡ [CACHE HIT] %s", cacheKey)
			return v, nil
		}
	}

	// Build URL with query params
	u := fmt.Sprintf("%s/api/v2/supplier/%d/report", config.BackendDomain, supplierID)
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, u, nil)
	if err != nil {
		return result, fmt.Errorf("build request: %w", err)
	}
	q := req.URL.Query()
	if dateFrom != "" {
		q.Set("from", dateFrom)
	}
	if dateTo != "" {
		q.Set("to", dateTo)
	}
	req.URL.RawQuery = q.Encode()

	resp, err := DoAuthedRequest(req, token)
	if err != nil {
		return result, fmt.Errorf("supplier report request: %w", err)
	}
	defer resp.Body.Close()

	// If the aggregate endpoint is missing or failing, keep the report usable via
	// the legacy path. Successful fallback results are cached below so repeated
	// exports for the same filter do not repeat the N+1 request pattern.
	if resp.StatusCode == http.StatusNotFound || resp.StatusCode == http.StatusMethodNotAllowed || resp.StatusCode >= http.StatusInternalServerError {
		log.Printf("⚠️ [SUPPLIER REPORT] Backend endpoint returned %d, using legacy N+1 fetch", resp.StatusCode)
		legacy, err := fetchSupplierReportLegacy(ctx, token, supplierID, dateFrom, dateTo)
		if err == nil {
			APICache.Set(cacheKey, legacy, CacheTTLReports)
		}
		return legacy, err
	}

	if resp.StatusCode != http.StatusOK {
		return result, fmt.Errorf("backend status %d", resp.StatusCode)
	}

	var raw map[string]interface{}
	if err := json.NewDecoder(resp.Body).Decode(&raw); err != nil {
		return result, fmt.Errorf("decode response: %w", err)
	}

	result = parseSupplierReportJSON(raw)
	APICache.Set(cacheKey, result, CacheTTLReports)
	return result, nil
}

// FetchMultiSupplierReport fetches reports for several suppliers in a
// single backend request (GET /api/v2/supplier/report/multi), instead of
// looping FetchSupplierReport once per supplier - the latter would mean one
// HTTP round trip per selected supplier on every combined-statement page
// load, which does not scale with the number of suppliers selected.
//
// Returns a map keyed by supplier ID. Suppliers the backend could not
// resolve (not found / wrong tenant) are simply absent from the map rather
// than causing the whole call to fail.
func FetchMultiSupplierReport(token string, supplierIDs []int, dateFrom, dateTo string) (map[int]SupplierReportResult, error) {
	return FetchMultiSupplierReportContext(context.Background(), token, supplierIDs, dateFrom, dateTo)
}

// FetchMultiSupplierReportContext fetches multi-supplier reports propagating ctx.
func FetchMultiSupplierReportContext(ctx context.Context, token string, supplierIDs []int, dateFrom, dateTo string) (map[int]SupplierReportResult, error) {
	ctx = normalizeCtx(ctx)
	results := make(map[int]SupplierReportResult, len(supplierIDs))
	if len(supplierIDs) == 0 {
		return results, nil
	}

	idStrs := make([]string, 0, len(supplierIDs))
	for _, id := range supplierIDs {
		idStrs = append(idStrs, strconv.Itoa(id))
	}

	u := fmt.Sprintf("%s/api/v2/supplier/report/multi", config.BackendDomain)
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, u, nil)
	if err != nil {
		return nil, fmt.Errorf("build request: %w", err)
	}
	q := req.URL.Query()
	q.Set("ids", strings.Join(idStrs, ","))
	if dateFrom != "" {
		q.Set("from", dateFrom)
	}
	if dateTo != "" {
		q.Set("to", dateTo)
	}
	req.URL.RawQuery = q.Encode()

	resp, err := DoAuthedRequest(req, token)
	if err != nil {
		return nil, fmt.Errorf("multi-supplier report request: %w", err)
	}
	defer resp.Body.Close()

	// If the combined endpoint isn't available yet on this backend, fall
	// back to the per-supplier fetch so the multi-supplier statement page
	// keeps working (just without the round-trip savings) until the
	// backend catches up.
	if resp.StatusCode == http.StatusNotFound || resp.StatusCode == http.StatusMethodNotAllowed || resp.StatusCode >= http.StatusInternalServerError {
		log.Printf("⚠️ [SUPPLIER REPORT] Multi-supplier endpoint returned %d, falling back to per-supplier fetch", resp.StatusCode)
		for _, id := range supplierIDs {
			report, err := FetchSupplierReportContext(ctx, token, id, dateFrom, dateTo)
			if err != nil {
				continue
			}
			results[id] = report
		}
		return results, nil
	}

	if resp.StatusCode != http.StatusOK {
		return nil, fmt.Errorf("backend status %d", resp.StatusCode)
	}

	var raw struct {
		Suppliers []map[string]interface{} `json:"suppliers"`
	}
	if err := json.NewDecoder(resp.Body).Decode(&raw); err != nil {
		return nil, fmt.Errorf("decode response: %w", err)
	}

	for _, entry := range raw.Suppliers {
		supplierMap, ok := entry["supplier"].(map[string]interface{})
		if !ok {
			continue
		}
		id, ok := CoerceFloat(supplierMap["id"])
		if !ok {
			continue
		}
		results[int(id)] = parseSupplierReportJSON(entry)
	}
	return results, nil
}

// parseSupplierReportJSON converts one supplier-report JSON object (the
// shape returned both by GET /api/v2/supplier/:id/report and by each entry
// of GET /api/v2/supplier/report/multi's "suppliers" array) into a
// SupplierReportResult. Shared by FetchSupplierReport and
// FetchMultiSupplierReport so a single-supplier fetch and a combined fetch
// of the same supplier can never parse the same backend response
// differently.
func parseSupplierReportJSON(raw map[string]interface{}) SupplierReportResult {
	var result SupplierReportResult
	now := time.Now()

	// ── Parse summary ────────────────────────────────────────────────
	if sm, ok := raw["summary"].(map[string]interface{}); ok {
		if v, ok := CoerceFloat(sm["bill_count"]); ok {
			result.Summary.BillCount = int(v)
		}
		if v, ok := CoerceFloat(sm["total_spent"]); ok {
			result.Summary.TotalSpent = v
		}
		if v, ok := CoerceFloat(sm["total_before_vat"]); ok {
			result.Summary.TotalBeforeVAT = v
		}
		if v, ok := CoerceFloat(sm["total_vat"]); ok {
			result.Summary.TotalVAT = v
		}
		if v, ok := CoerceFloat(sm["unpaid_total"]); ok {
			result.Summary.UnpaidTotal = v
		}
		if v, ok := CoerceFloat(sm["paid_total"]); ok {
			result.Summary.PaidTotal = v
		}
		if v, ok := CoerceFloat(sm["received_count"]); ok {
			result.Summary.ReceivedCount = int(v)
		}
		if v, ok := CoerceFloat(sm["avg_bill"]); ok {
			result.Summary.AvgBill = v
		}
		if v, ok := CoerceFloat(sm["total_discount"]); ok {
			result.Summary.TotalDiscount = v
		}
		if v, ok := CoerceFloat(sm["total_payments"]); ok {
			result.Summary.TotalPayments = v
		}
		if v, ok := CoerceFloat(sm["payment_count"]); ok {
			result.Summary.PaymentCount = int(v)
		}
		if v, ok := CoerceFloat(sm["closing_balance"]); ok {
			result.Summary.ClosingBalance = v
		}
	}

	// ── Parse bills ──────────────────────────────────────────────────
	if billsRaw, ok := raw["bills"].([]interface{}); ok {
		for _, bRaw := range billsRaw {
			b, ok := bRaw.(map[string]interface{})
			if !ok {
				continue
			}
			rb := models.SupplierReportBill{}
			if v, ok := CoerceFloat(b["id"]); ok {
				rb.ID = int(v)
			}
			if v, ok := CoerceFloat(b["sequence_number"]); ok {
				rb.SequenceNumber = int(v)
			}
			if v, ok := CoerceFloat(b["supplier_sequence_number"]); ok {
				rb.SSN = fmt.Sprintf("%d", int(v))
			} else if v, ok := b["supplier_sequence_number"].(string); ok {
				rb.SSN = v
			}
			if v, ok := CoerceFloat(b["total"]); ok {
				rb.Total = v
			}
			if v, ok := CoerceFloat(b["total_before_vat"]); ok {
				rb.TotalBeforeVAT = v
			}
			if v, ok := CoerceFloat(b["total_vat"]); ok {
				rb.TotalVAT = v
			}
			if v, ok := CoerceFloat(b["discount"]); ok {
				rb.Discount = v
			}
			if v, ok := CoerceFloat(b["state"]); ok {
				rb.State = int(v)
			}
			rb.EffectiveDate = safeStringDate(b["effective_date"])
			rb.PaymentDueDate = safeStringDate(b["payment_due_date"])
			rb.ReceivedAt = safeStringDate(b["received_at"])
			if v, ok := CoerceFloat(b["received_by"]); ok && v > 0 {
				rb.ReceivedBy = fmt.Sprintf("%d", int(v))
			}

			// Compute overdue on the frontend side
			if rb.State == 0 && rb.PaymentDueDate != "" && len(rb.PaymentDueDate) >= 10 {
				if dueDate, err := time.Parse("2006-01-02", rb.PaymentDueDate[:10]); err == nil {
					if now.After(dueDate) {
						rb.IsOverdue = true
						rb.DaysOverdue = int(now.Sub(dueDate).Hours() / 24)
					}
				}
			}

			result.Bills = append(result.Bills, rb)
		}
	}

	// Compute overdue summary from parsed bills
	for _, b := range result.Bills {
		if b.IsOverdue {
			result.Summary.OverdueAmount += b.Total
			result.Summary.OverdueCount++
		}
	}

	// ── Parse payments → build PaymentMethods breakdown ──────────────
	var supplierPayments []models.CashVoucher
	payMethodAgg := map[string]*models.PaymentMethodBreakdown{}
	if paymentsRaw, ok := raw["payments"].([]interface{}); ok {
		for _, pRaw := range paymentsRaw {
			p, ok := pRaw.(map[string]interface{})
			if !ok {
				continue
			}
			cv := models.CashVoucher{}
			if v, ok := CoerceFloat(p["id"]); ok {
				cv.ID = int(v)
			}
			if v, ok := CoerceFloat(p["voucher_number"]); ok {
				cv.VoucherNumber = int(v)
			}
			if v, ok := p["voucher_type"].(string); ok {
				cv.VoucherType = v
			}
			cv.EffectiveDate = safeStringDate(p["effective_date"])
			if v, ok := CoerceFloat(p["amount"]); ok {
				cv.Amount = v
			}
			if v, ok := p["payment_method"].(string); ok {
				cv.PaymentMethod = v
			}
			if v, ok := p["description"].(string); ok {
				cv.Description = v
			}
			supplierPayments = append(supplierPayments, cv)

			// Aggregate by payment method label
			label := cv.PaymentMethod
			if label == "" {
				label = "غير محدد"
			} else if label == "cash" {
				label = "نقدي"
			} else if label == "bank_transfer" {
				label = "تحويل بنكي"
			}
			if _, ok := payMethodAgg[label]; !ok {
				payMethodAgg[label] = &models.PaymentMethodBreakdown{Method: label}
			}
			payMethodAgg[label].Amount += cv.Amount
			payMethodAgg[label].Count++
		}
	}
	// Also add payment_breakdown from backend for cases with no individual payments listed
	if breakdown, ok := raw["payment_breakdown"].(map[string]interface{}); ok {
		if len(payMethodAgg) == 0 {
			if v, ok := CoerceFloat(breakdown["cash_total"]); ok && v > 0 {
				payMethodAgg["نقدي"] = &models.PaymentMethodBreakdown{Method: "نقدي", Amount: v}
			}
			if v, ok := CoerceFloat(breakdown["bank_transfer_total"]); ok && v > 0 {
				payMethodAgg["تحويل بنكي"] = &models.PaymentMethodBreakdown{Method: "تحويل بنكي", Amount: v}
			}
		}
	}
	for _, pm := range payMethodAgg {
		result.PaymentMethods = append(result.PaymentMethods, *pm)
	}

	// ── Parse top items ──────────────────────────────────────────────
	if topRaw, ok := raw["top_items"].([]interface{}); ok {
		for _, tRaw := range topRaw {
			t, ok := tRaw.(map[string]interface{})
			if !ok {
				continue
			}
			item := models.SupplierTopItem{}
			if v, ok := t["item_name"].(string); ok {
				item.Name = v
			}
			if v, ok := CoerceFloat(t["total_qty"]); ok {
				item.TotalQty = int(v)
			}
			if v, ok := CoerceFloat(t["total_value"]); ok {
				item.TotalVal = v
			}
			if v, ok := CoerceFloat(t["avg_price"]); ok {
				item.AvgPrice = v
			}
			if v, ok := CoerceFloat(t["bill_count"]); ok {
				item.BillCount = int(v)
			}
			result.TopItems = append(result.TopItems, item)
		}
	}

	// ── Parse aging ──────────────────────────────────────────────────
	agingLabels := map[string]string{
		"current": "جاري (غير مستحق)",
		"1-30":    "1-30 يوم",
		"31-60":   "31-60 يوم",
		"61-90":   "61-90 يوم",
		"90+":     "أكثر من 90 يوم",
	}
	// Start with all 5 buckets to match template expectations
	agingBuckets := []models.AgingBucket{
		{Label: "جاري (غير مستحق)"},
		{Label: "1-30 يوم"},
		{Label: "31-60 يوم"},
		{Label: "61-90 يوم"},
		{Label: "أكثر من 90 يوم"},
	}
	agingIdx := map[string]int{"current": 0, "1-30": 1, "31-60": 2, "61-90": 3, "90+": 4}
	if agingRaw, ok := raw["aging"].([]interface{}); ok {
		for _, aRaw := range agingRaw {
			a, ok := aRaw.(map[string]interface{})
			if !ok {
				continue
			}
			bucket, _ := a["bucket"].(string)
			if idx, ok := agingIdx[bucket]; ok {
				if v, ok := CoerceFloat(a["bill_count"]); ok {
					agingBuckets[idx].Count = int(v)
				}
				if v, ok := CoerceFloat(a["bucket_total"]); ok {
					agingBuckets[idx].Amount = v
				}
				if label, ok := agingLabels[bucket]; ok {
					agingBuckets[idx].Label = label
				}
			}
		}
	}
	result.Aging = agingBuckets

	// ── Parse monthly spending ───────────────────────────────────────
	monthMap := map[string]*models.MonthlySpend{}
	if monthlyRaw, ok := raw["monthly_spending"].([]interface{}); ok {
		for _, mRaw := range monthlyRaw {
			m, ok := mRaw.(map[string]interface{})
			if !ok {
				continue
			}
			ms := &models.MonthlySpend{}
			if v, ok := m["month"].(string); ok {
				ms.Month = v
			}
			if v, ok := CoerceFloat(m["total_spent"]); ok {
				ms.Amount = v
			}
			monthMap[ms.Month] = ms
		}
	}
	// Add payment amounts per month from parsed vouchers
	for _, cv := range supplierPayments {
		if cv.EffectiveDate != "" && len(cv.EffectiveDate) >= 7 {
			monthKey := cv.EffectiveDate[:7]
			if _, ok := monthMap[monthKey]; !ok {
				monthMap[monthKey] = &models.MonthlySpend{Month: monthKey}
			}
			monthMap[monthKey].Payments += cv.Amount
		}
	}
	for _, m := range monthMap {
		result.Monthly = append(result.Monthly, *m)
	}
	// Sort monthly by month ascending
	for i := 0; i < len(result.Monthly); i++ {
		for j := i + 1; j < len(result.Monthly); j++ {
			if result.Monthly[j].Month < result.Monthly[i].Month {
				result.Monthly[i], result.Monthly[j] = result.Monthly[j], result.Monthly[i]
			}
		}
	}

	// ── Build ledger (still client-side — merges bills + payments chronologically) ──
	result.Ledger = buildSupplierLedger(result.Bills, supplierPayments)

	return result
}

// safeStringDate extracts a date string from a JSON value that may be
// a plain string or a nested {"Time":"...", "Valid":true} object.
func safeStringDate(v interface{}) string {
	if v == nil {
		return ""
	}
	if s, ok := v.(string); ok {
		return s
	}
	if m, ok := v.(map[string]interface{}); ok {
		if t, ok := m["Time"].(string); ok {
			return t
		}
	}
	return ""
}

// fetchSupplierReportLegacy is the old N+1 approach used when the backend
// doesn't have the dedicated supplier report endpoint yet.
func fetchSupplierReportLegacy(ctx context.Context, token string, supplierID int, dateFrom, dateTo string) (SupplierReportResult, error) {
	var result SupplierReportResult

	allBills, err := FetchPurchaseBillsAllContext(ctx, token, 1, "", "")
	if err != nil {
		return result, fmt.Errorf("fetch bills: %w", err)
	}

	// Fetch all cash vouchers (payments to supplier)
	allVouchers, err := FetchCashVouchersContext(ctx, token, 1, 10000, "", "")
	if err != nil {
		log.Printf("⚠️ [SUPPLIER REPORT] Could not fetch vouchers: %v", err)
		allVouchers = nil // non-fatal, continue without payment data
	}

	now := time.Now()
	itemAgg := map[string]*models.SupplierTopItem{}
	payMethodAgg := map[int]*models.PaymentMethodBreakdown{}
	monthAgg := map[string]*models.MonthlySpend{}

	// Collect all supplier bills
	for _, bill := range allBills {
		idStr := strconv.Itoa(bill.ID)
		raw, err := FetchPurchaseBillRaw(token, idStr)
		if err != nil {
			continue
		}

		sid := 0
		if v, ok := CoerceFloat(raw["supplier_id"]); ok {
			sid = int(v)
		}
		if sid != supplierID {
			continue
		}

		// Parse effective_date
		effDate := ""
		if ed, ok := raw["effective_date"].(map[string]interface{}); ok {
			if t, ok := ed["Time"].(string); ok {
				effDate = t
			}
		} else if ed, ok := raw["effective_date"].(string); ok {
			effDate = ed
		}

		// Filter by date range
		if effDate != "" && (dateFrom != "" || dateTo != "") {
			d := effDate[:10]
			if dateFrom != "" && d < dateFrom {
				continue
			}
			if dateTo != "" && d > dateTo {
				continue
			}
		}

		inv, products, manualProducts, extra, _ := ParseBillRaw(raw, idStr)

		rb := models.SupplierReportBill{
			ID:             inv.ID,
			SequenceNumber: inv.SequenceNumber,
			Total:          inv.Total,
			TotalBeforeVAT: inv.TotalBeforeVAT,
			TotalVAT:       inv.TotalVAT,
			Discount:       inv.Discount,
			State:          inv.State,
			EffectiveDate:  effDate,
			ItemCount:      len(products) + len(manualProducts),
		}
		if v, ok := extra["supplier_sequence_number"]; ok {
			rb.SSN = fmt.Sprintf("%v", v)
		}
		if v, ok := extra["payment_due_date"]; ok {
			rb.PaymentDueDate = fmt.Sprintf("%v", v)
		}
		if v, ok := extra["deliver_date"]; ok {
			rb.DeliverDate = fmt.Sprintf("%v", v)
		}
		if v, ok := extra["payment_method"]; ok {
			if f, ok2 := CoerceFloat(v); ok2 {
				rb.PaymentMethod = int(f)
			}
		}

		// Check overdue — any bill with a past-due date is overdue
		if rb.PaymentDueDate != "" && len(rb.PaymentDueDate) >= 10 {
			if dueDate, err := time.Parse("2006-01-02", rb.PaymentDueDate[:10]); err == nil {
				if now.After(dueDate) {
					rb.IsOverdue = true
					rb.DaysOverdue = int(now.Sub(dueDate).Hours() / 24)
				}
			}
		}

		result.Bills = append(result.Bills, rb)

		// Aggregate summary
		result.Summary.BillCount++
		result.Summary.TotalSpent += inv.Total
		result.Summary.TotalBeforeVAT += inv.TotalBeforeVAT
		result.Summary.TotalVAT += inv.TotalVAT
		result.Summary.TotalDiscount += inv.Discount
		// PaidTotal and UnpaidTotal are recomputed after voucher processing
		// based on actual payments, not bill state
		if rb.IsOverdue {
			result.Summary.OverdueAmount += inv.Total
			result.Summary.OverdueCount++
		}

		// Payment method aggregation
		pm := rb.PaymentMethod
		if _, ok := payMethodAgg[pm]; !ok {
			payMethodAgg[pm] = &models.PaymentMethodBreakdown{Method: paymentMethodLabel(pm)}
		}
		payMethodAgg[pm].Amount += inv.Total
		payMethodAgg[pm].Count++

		// Monthly aggregation
		if effDate != "" && len(effDate) >= 7 {
			monthKey := effDate[:7] // YYYY-MM
			if _, ok := monthAgg[monthKey]; !ok {
				monthAgg[monthKey] = &models.MonthlySpend{Month: monthKey}
			}
			monthAgg[monthKey].Amount += inv.Total
		}

		// Aggregate items
		allItems := append(products, manualProducts...)
		for _, item := range allItems {
			name := item.PartName
			if name == "" {
				name = item.PartNumber
			}
			if name == "" {
				name = "غير معروف"
			}
			if existing, ok := itemAgg[name]; ok {
				existing.TotalQty += item.Quantity
				existing.TotalVal += item.TotalBeforeVAT
				existing.BillCount++
			} else {
				itemAgg[name] = &models.SupplierTopItem{
					Name:      name,
					TotalQty:  item.Quantity,
					TotalVal:  item.TotalBeforeVAT,
					AvgPrice:  item.Price,
					BillCount: 1,
				}
			}
		}
	}

	// Filter vouchers for this supplier (payments)
	var supplierPayments []models.CashVoucher
	for _, v := range allVouchers {
		if v.RecipientType != "supplier" || v.RecipientID != supplierID {
			continue
		}
		// Parse voucher date for range filter
		vDate := ""
		if len(v.EffectiveDate) >= 10 {
			vDate = v.EffectiveDate[:10]
		}
		if vDate != "" {
			if dateFrom != "" && vDate < dateFrom {
				continue
			}
			if dateTo != "" && vDate > dateTo {
				continue
			}
		}
		supplierPayments = append(supplierPayments, v)
		result.Summary.TotalPayments += v.Amount
		result.Summary.PaymentCount++

		// Monthly payment aggregation
		if vDate != "" && len(vDate) >= 7 {
			monthKey := vDate[:7]
			if _, ok := monthAgg[monthKey]; !ok {
				monthAgg[monthKey] = &models.MonthlySpend{Month: monthKey}
			}
			monthAgg[monthKey].Payments += v.Amount
		}
	}

	// Closing balance = total bills - total payments
	result.Summary.ClosingBalance = result.Summary.TotalSpent - result.Summary.TotalPayments

	// PaidTotal/UnpaidTotal based on actual payments, not bill state
	result.Summary.PaidTotal = result.Summary.TotalPayments
	result.Summary.UnpaidTotal = result.Summary.ClosingBalance
	if result.Summary.UnpaidTotal < 0 {
		result.Summary.UnpaidTotal = 0
	}

	// Compute averages
	if result.Summary.BillCount > 0 {
		result.Summary.AvgBill = result.Summary.TotalSpent / float64(result.Summary.BillCount)
	}

	// Build ledger (chronological account statement)
	result.Ledger = buildSupplierLedger(result.Bills, supplierPayments)

	// Build aging buckets
	result.Aging = buildAgingBuckets(result.Bills, now)

	// Sort top items by TotalVal descending, take top 20
	topItems := make([]models.SupplierTopItem, 0, len(itemAgg))
	for _, item := range itemAgg {
		if item.TotalQty > 0 {
			item.AvgPrice = item.TotalVal / float64(item.TotalQty)
		}
		topItems = append(topItems, *item)
	}
	for i := 0; i < len(topItems); i++ {
		for j := i + 1; j < len(topItems); j++ {
			if topItems[j].TotalVal > topItems[i].TotalVal {
				topItems[i], topItems[j] = topItems[j], topItems[i]
			}
		}
	}
	if len(topItems) > 20 {
		topItems = topItems[:20]
	}
	result.TopItems = topItems

	// Payment methods
	for _, pm := range payMethodAgg {
		result.PaymentMethods = append(result.PaymentMethods, *pm)
	}

	// Monthly spending (sorted by month)
	for _, m := range monthAgg {
		result.Monthly = append(result.Monthly, *m)
	}
	for i := 0; i < len(result.Monthly); i++ {
		for j := i + 1; j < len(result.Monthly); j++ {
			if result.Monthly[j].Month < result.Monthly[i].Month {
				result.Monthly[i], result.Monthly[j] = result.Monthly[j], result.Monthly[i]
			}
		}
	}

	return result, nil
}

// paymentMethodLabel converts a payment method int to Arabic label.
func paymentMethodLabel(pm int) string {
	switch pm {
	case 10:
		return "نقدي"
	case 30:
		return "بطاقة ائتمان"
	case 42:
		return "تحويل بنكي"
	case 48:
		return "آجل"
	default:
		if pm == 0 {
			return "غير محدد"
		}
		return fmt.Sprintf("طريقة %d", pm)
	}
}

// buildSupplierLedger builds a chronological ledger from bills + payments.
func buildSupplierLedger(bills []models.SupplierReportBill, payments []models.CashVoucher) []models.LedgerEntry {
	var entries []models.LedgerEntry

	// Add bill entries
	for _, b := range bills {
		date := ""
		if len(b.EffectiveDate) >= 10 {
			date = b.EffectiveDate[:10]
		}
		ref := fmt.Sprintf("PB-%d", b.SequenceNumber)
		if b.SSN != "" {
			ref = b.SSN
		}
		entries = append(entries, models.LedgerEntry{
			Date:        date,
			Type:        "bill",
			SystemID:    b.ID,
			SupplierNo:  b.SSN,
			Reference:   ref,
			Description: fmt.Sprintf("فاتورة مشتريات #%d", b.SequenceNumber),
			Debit:       b.Total,
			LinkURL:     fmt.Sprintf("/dashboard/purchase-bills/%d", b.ID),
		})
	}

	// Add payment entries
	for _, p := range payments {
		date := ""
		if len(p.EffectiveDate) >= 10 {
			date = p.EffectiveDate[:10]
		}
		ref := fmt.Sprintf("CV-%d", p.VoucherNumber)
		desc := "سند صرف"
		if p.Description != "" {
			desc = p.Description
		}
		entries = append(entries, models.LedgerEntry{
			Date:        date,
			Type:        "payment",
			SystemID:    p.ID,
			Reference:   ref,
			Description: desc,
			Credit:      p.Amount,
			LinkURL:     fmt.Sprintf("/dashboard/cash-vouchers/%d", p.ID),
		})
	}

	// Sort by date ascending
	for i := 0; i < len(entries); i++ {
		for j := i + 1; j < len(entries); j++ {
			if entries[j].Date < entries[i].Date {
				entries[i], entries[j] = entries[j], entries[i]
			}
		}
	}

	// Calculate running balance
	balance := 0.0
	for i := range entries {
		balance += entries[i].Debit - entries[i].Credit
		entries[i].Balance = balance
	}

	return entries
}

// buildAgingBuckets categorizes unpaid bills into aging periods.
func buildAgingBuckets(bills []models.SupplierReportBill, now time.Time) []models.AgingBucket {
	buckets := []models.AgingBucket{
		{Label: "جاري (غير مستحق)"},
		{Label: "1-30 يوم"},
		{Label: "31-60 يوم"},
		{Label: "61-90 يوم"},
		{Label: "أكثر من 90 يوم"},
	}

	for _, b := range bills {
		// Include all bills with a due date in aging analysis
		if b.PaymentDueDate == "" || len(b.PaymentDueDate) < 10 {
			buckets[0].Amount += b.Total
			buckets[0].Count++
			continue
		}
		dueDate, err := time.Parse("2006-01-02", b.PaymentDueDate[:10])
		if err != nil {
			buckets[0].Amount += b.Total
			buckets[0].Count++
			continue
		}
		days := int(now.Sub(dueDate).Hours() / 24)
		switch {
		case days <= 0:
			buckets[0].Amount += b.Total
			buckets[0].Count++
		case days <= 30:
			buckets[1].Amount += b.Total
			buckets[1].Count++
		case days <= 60:
			buckets[2].Amount += b.Total
			buckets[2].Count++
		case days <= 90:
			buckets[3].Amount += b.Total
			buckets[3].Count++
		default:
			buckets[4].Amount += b.Total
			buckets[4].Count++
		}
	}

	return buckets
}

// FetchBillDetail fetches a single bill by ID and returns an Invoice with product details.
// The backend detail endpoint returns some numeric fields as strings (e.g. total, total_vat),
// so we decode into map[string]interface{} and convert manually using CoerceFloat.
func FetchBillDetail(token string, id string) (models.Invoice, []models.BillItem, []models.BillItem, map[string]interface{}, error) {
	return FetchBillDetailContext(context.Background(), token, id)
}

// FetchBillDetailContext fetches a single bill by ID propagating ctx.
func FetchBillDetailContext(ctx context.Context, token string, id string) (models.Invoice, []models.BillItem, []models.BillItem, map[string]interface{}, error) {
	raw, err := FetchBillRawContext(ctx, token, id)
	if err != nil {
		return models.Invoice{}, nil, nil, nil, err
	}

	return ParseBillRaw(raw, id)
}

// parseBillItems converts a raw interface{} into []BillItem.
// Handles two backend formats:
//   - JSON array ([]interface{}) — regular bills
//   - Base64-encoded JSON string — purchase bills
func parseBillItems(raw interface{}) []models.BillItem {
	var arr []interface{}
	switch v := raw.(type) {
	case []interface{}:
		arr = v
	case string:
		// Purchase bills return products as base64-encoded JSON
		if v == "" {
			return nil
		}
		decoded, err := base64.StdEncoding.DecodeString(v)
		if err != nil {
			log.Printf("[parseBillItems] base64 decode error: %v", err)
			return nil
		}
		if err := json.Unmarshal(decoded, &arr); err != nil {
			log.Printf("[parseBillItems] JSON unmarshal error: %v", err)
			return nil
		}
	default:
		return nil
	}
	if len(arr) == 0 {
		return nil
	}
	items := make([]models.BillItem, 0, len(arr))
	for _, elem := range arr {
		m, ok := elem.(map[string]interface{})
		if !ok {
			continue
		}
		item := models.BillItem{}
		if v, ok := CoerceFloat(m["product_id"]); ok {
			item.ProductID = int(v)
		}
		if v, ok := m["name"].(string); ok {
			item.PartName = v
		}
		if v, ok := m["part_name"].(string); ok {
			item.PartNumber = v
		}
		if v, ok := CoerceFloat(m["price"]); ok {
			item.Price = v
		}
		if v, ok := CoerceFloat(m["quantity"]); ok {
			item.Quantity = int(v)
		}
		if v, ok := CoerceFloat(m["cost_price"]); ok {
			item.CostPrice = v
		}
		if v, ok := m["shelf_number"].(string); ok {
			item.ShelfNumber = v
		}
		if v, ok := CoerceFloat(m["discount"]); ok {
			item.Discount = v
		}
		if v, ok := CoerceFloat(m["total_before_vat"]); ok {
			item.TotalBeforeVAT = v
		}
		items = append(items, item)
	}
	return items
}

// SumBillItemsTotal calculates the total of all bill items (price * quantity) and returns a formatted string.
func SumBillItemsTotal(items []models.BillItem) string {
	total := 0.0
	for _, item := range items {
		if item.TotalBeforeVAT > 0 {
			total += item.TotalBeforeVAT
		} else {
			total += item.Price * float64(item.Quantity)
		}
	}
	return fmt.Sprintf("%.2f", total)
}

// ParseBillItemsPublic is the exported version of parseBillItems for use by handlers.
func ParseBillItemsPublic(raw interface{}) []models.BillItem {
	return parseBillItems(raw)
}

// FetchCreditBillDetail fetches a credit bill by ID using the same robust parsing.
func FetchCreditBillDetail(token string, id string) (models.Invoice, []models.BillItem, []models.BillItem, map[string]interface{}, error) {
	return FetchCreditBillDetailContext(context.Background(), token, id)
}

// FetchCreditBillDetailContext fetches a credit bill by ID propagating ctx.
func FetchCreditBillDetailContext(ctx context.Context, token string, id string) (models.Invoice, []models.BillItem, []models.BillItem, map[string]interface{}, error) {
	req, _ := http.NewRequestWithContext(normalizeCtx(ctx), http.MethodGet, config.BackendDomain+"/api/v2/credit_bill/"+id, nil)
	resp, err := DoAuthedRequest(req, token)
	if err != nil {
		return models.Invoice{}, nil, nil, nil, err
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		return models.Invoice{}, nil, nil, nil, fmt.Errorf("backend status %d", resp.StatusCode)
	}

	var raw map[string]interface{}
	if err := json.NewDecoder(resp.Body).Decode(&raw); err != nil {
		return models.Invoice{}, nil, nil, nil, err
	}

	return ParseBillRaw(raw, id)
}

// ParseBillRaw converts a raw bill map into an Invoice plus products and extras.
func ParseBillRaw(raw map[string]interface{}, id string) (models.Invoice, []models.BillItem, []models.BillItem, map[string]interface{}, error) {
	inv := models.Invoice{}
	if v, ok := CoerceFloat(raw["id"]); ok {
		inv.ID = int(v)
	}
	if inv.ID == 0 {
		inv.ID = ParseIntValue(id)
	}
	if v, ok := CoerceFloat(raw["sequence_number"]); ok {
		inv.SequenceNumber = int(v)
	}
	if v, ok := CoerceFloat(raw["state"]); ok {
		inv.State = int(v)
	}
	if v, ok := CoerceFloat(raw["credit_state"]); ok {
		inv.CreditState = int(v)
	}
	if v, ok := CoerceFloat(raw["credit_note_id"]); ok && v > 0 {
		inv.CreditNoteID = int(v)
	} else if cn, ok := raw["credit_note"].(map[string]interface{}); ok {
		if v, ok := CoerceFloat(cn["id"]); ok && v > 0 {
			inv.CreditNoteID = int(v)
		}
	}
	if v, ok := CoerceFloat(raw["total"]); ok {
		inv.Total = v
	}
	if v, ok := CoerceFloat(raw["subtotal"]); ok {
		inv.Subtotal = v
	}
	if v, ok := CoerceFloat(raw["total_vat"]); ok {
		inv.TotalVAT = v
	}
	if v, ok := CoerceFloat(raw["total_before_vat"]); ok {
		inv.TotalBeforeVAT = v
	}
	if v, ok := CoerceFloat(raw["discount"]); ok {
		inv.Discount = v
	}
	if v, ok := CoerceFloat(raw["vat"]); ok {
		inv.VAT = v
	}
	if v, ok := CoerceFloat(raw["bill_type"]); ok {
		inv.Type = v == 1
	} else if t, ok := raw["bill_type"].(bool); ok {
		inv.Type = t
	} else if t, ok := raw["type"].(bool); ok {
		inv.Type = t
	}
	if ed, ok := raw["effective_date"].(map[string]interface{}); ok {
		if t, ok := ed["Time"].(string); ok {
			inv.EffectiveDate.Time = t
			inv.EffectiveDate.Valid = true
		}
	} else if ed, ok := raw["effective_date"].(string); ok && ed != "" {
		inv.EffectiveDate.Time = ed
		inv.EffectiveDate.Valid = true
	}

	inv.CreatedBy = extractAuditIntPtr(raw["created_by"])
	inv.UpdatedBy = extractAuditIntPtr(raw["updated_by"])
	inv.CreatedByName = extractAuditString(raw["created_by_name"])
	inv.UpdatedByName = extractAuditString(raw["updated_by_name"])
	inv.CreatedAt = extractAuditString(raw["created_at"])
	inv.UpdatedAt = extractAuditString(raw["updated_at"])

	products := parseBillItems(raw["products"])
	manualProducts := parseBillItems(raw["manual_products"])

	extra := map[string]interface{}{}
	for _, key := range []string{
		"store_id", "store_name", "merchant_id", "company_name",
		"address", "vat_registration", "CommercialRegistrationNumber",
		"user_name", "user_phone_number", "note",
		"maintenance_cost", "url", "credit_note", "qr_code",
		"supplier_id", "supplier_sequence_number",
		"payment_method", "branch_id", "branch_name", "deliver_date",
		"client_id", "vin", "pdf_link", "attachments",
	} {
		if v, exists := raw[key]; exists {
			extra[key] = v
		}
	}

	// Also parse payment_due_date (backend may return nested object or plain string)
	if pdd, ok := raw["payment_due_date"].(map[string]interface{}); ok {
		if t, ok := pdd["Time"].(string); ok {
			extra["payment_due_date"] = t
		}
	} else if pdd, ok := raw["payment_due_date"].(string); ok && pdd != "" {
		extra["payment_due_date"] = pdd
	}

	// Parse deliver_date (may be nested or plain string)
	if dd, ok := raw["deliver_date"].(map[string]interface{}); ok {
		if t, ok := dd["Time"].(string); ok {
			extra["deliver_date"] = t
		}
	} else if dd, ok := raw["deliver_date"].(string); ok && dd != "" {
		extra["deliver_date"] = dd
	}

	return inv, products, manualProducts, extra, nil
}

func FetchProducts(token string) ([]models.Product, error) {
	return FetchProductsContext(context.Background(), token)
}

// FetchProductsContext fetches all products propagating ctx.
func FetchProductsContext(ctx context.Context, token string) ([]models.Product, error) {
	if cached, ok := APICache.Get("products"); ok {
		if v, ok := cached.([]models.Product); ok {
			return v, nil
		}
	}
	req, err := http.NewRequestWithContext(normalizeCtx(ctx), http.MethodPost, config.BackendDomain+"/api/v2/product/all", bytes.NewBufferString(`{"page_number":0,"page_size":10000}`))
	if err != nil {
		return nil, fmt.Errorf("new request: %w", err)
	}
	req.Header.Set("Content-Type", "application/json")
	resp, err := DoAuthedRequest(req, token)
	if err != nil {
		return nil, err
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		return nil, fmt.Errorf("backend status %d", resp.StatusCode)
	}

	bodyBytes, err := io.ReadAll(resp.Body)
	if err != nil {
		return nil, err
	}

	products, err := decodeListResponse[models.Product](bodyBytes)
	if err == nil {
		for i, p := range products {
			// Use Name from backend as fallback for PartName
			if products[i].PartName == "" && p.Name != "" {
				products[i].PartName = p.Name
			}
		}
		APICache.Set("products", products, CacheTTLProducts)
		return products, nil
	}

	items, itemErr := decodeListResponse[map[string]interface{}](bodyBytes)
	if itemErr != nil {
		return nil, err
	}

	converted := make([]models.Product, 0, len(items))
	for _, item := range items {
		id := 0
		qty := ""
		price := ""
		if value, ok := CoerceFloat(item["id"]); ok {
			id = int(value)
		}
		if id == 0 {
			if value, ok := CoerceFloat(item["article_id"]); ok {
				id = int(value)
			}
		}
		if value, ok := item["quantity"].(string); ok {
			qty = value
		} else if value, ok := CoerceFloat(item["quantity"]); ok {
			qty = fmt.Sprintf("%g", value)
		}
		if value, ok := item["price"].(string); ok {
			price = value
		} else if value, ok := CoerceFloat(item["price"]); ok {
			price = fmt.Sprintf("%g", value)
		}
		partName := ""
		if value, ok := item["part_name"].(string); ok {
			partName = value
		}
		// Fallback: use "name" field from backend
		if partName == "" {
			if value, ok := item["name"].(string); ok {
				partName = value
			}
		}
		costPrice := ""
		if value, ok := item["cost_price"].(string); ok {
			costPrice = value
		} else if value, ok := CoerceFloat(item["cost_price"]); ok {
			costPrice = fmt.Sprintf("%g", value)
		}

		shelfNumber := ""
		if value, ok := item["shelf_number"].(string); ok {
			shelfNumber = value
		}
		storeID := 0
		if value, ok := CoerceFloat(item["store_id"]); ok {
			storeID = int(value)
		}
		partID := 0
		if value, ok := CoerceFloat(item["article_id"]); ok {
			partID = int(value)
		}
		converted = append(converted, models.Product{
			ID:            id,
			PartID:        partID,
			PartName:      partName,
			Quantity:      qty,
			Price:         price,
			CostPrice:     costPrice,
			ShelfNumber:   shelfNumber,
			StoreID:       storeID,
			CreatedBy:     extractAuditIntPtr(item["created_by"]),
			UpdatedBy:     extractAuditIntPtr(item["updated_by"]),
			CreatedByName: extractAuditString(item["created_by_name"]),
			UpdatedByName: extractAuditString(item["updated_by_name"]),
			CreatedAt:     extractAuditString(item["created_at"]),
			UpdatedAt:     extractAuditString(item["updated_at"]),
		})
	}

	APICache.Set("products", converted, CacheTTLProducts)
	return converted, nil
}

// FetchPartNames fetches all parts from the backend and returns a map of part ID → OEM number (part name).
func FetchPartNames(token string) (map[int]string, error) {
	return FetchPartNamesContext(context.Background(), token)
}

// FetchPartNamesContext fetches all part names propagating ctx.
func FetchPartNamesContext(ctx context.Context, token string) (map[int]string, error) {
	if cached, ok := APICache.Get("part_names"); ok {
		if v, ok := cached.(map[int]string); ok {
			return v, nil
		}
	}

	payload, _ := json.Marshal(map[string]string{"query": ""})
	req, err := http.NewRequestWithContext(normalizeCtx(ctx), http.MethodPost, config.BackendDomain+"/api/v2/part/", bytes.NewBuffer(payload))
	if err != nil {
		return nil, err
	}
	req.Header.Set("Content-Type", "application/json")
	resp, err := DoAuthedRequest(req, token)
	if err != nil {
		return nil, err
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		return nil, fmt.Errorf("parts API status %d", resp.StatusCode)
	}

	var parts []map[string]interface{}
	if err := json.NewDecoder(resp.Body).Decode(&parts); err != nil {
		return nil, err
	}

	nameMap := make(map[int]string, len(parts))
	for _, p := range parts {
		id := 0
		if v, ok := CoerceFloat(p["id"]); ok {
			id = int(v)
		}
		oem := ""
		if v, ok := p["oem_number"].(string); ok {
			oem = v
		}
		if id > 0 && oem != "" {
			nameMap[id] = oem
		}
	}

	APICache.Set("part_names", nameMap, CacheTTLProducts)
	return nameMap, nil
}

// EnrichProductPartNames resolves article_id → oem_number for products that have no PartName set.
func EnrichProductPartNames(products []models.Product, token string) {
	EnrichProductPartNamesContext(context.Background(), products, token)
}

// EnrichProductPartNamesContext resolves article_id → oem_number propagating ctx.
func EnrichProductPartNamesContext(ctx context.Context, products []models.Product, token string) {
	// Check if any product needs a name
	needsLookup := false
	for _, p := range products {
		if p.PartName == "" && p.PartID > 0 {
			needsLookup = true
			break
		}
	}
	if !needsLookup {
		return
	}

	nameMap, err := FetchPartNamesContext(ctx, token)
	if err != nil {
		log.Printf("[ENRICH PARTS] Failed to fetch part names: %v", err)
		return
	}

	for i := range products {
		if products[i].PartName == "" && products[i].PartID > 0 {
			if name, ok := nameMap[products[i].PartID]; ok {
				products[i].PartName = name
			}
		}
	}
}

func FetchSuppliers(token string) ([]models.Supplier, error) {
	return FetchSuppliersContext(context.Background(), token)
}

// FetchSuppliersContext fetches all suppliers propagating ctx.
func FetchSuppliersContext(ctx context.Context, token string) ([]models.Supplier, error) {
	if cached, ok := APICache.Get("suppliers"); ok {
		if v, ok := cached.([]models.Supplier); ok {
			return v, nil
		}
	}
	req, err := http.NewRequestWithContext(normalizeCtx(ctx), http.MethodPost, config.BackendDomain+"/api/v2/supplier/all", bytes.NewBufferString(`{"page_number":0,"page_size":10000}`))
	if err != nil {
		return nil, fmt.Errorf("new request: %w", err)
	}
	req.Header.Set("Content-Type", "application/json")
	resp, err := DoAuthedRequest(req, token)
	if err != nil {
		return nil, err
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		return nil, fmt.Errorf("backend status %d", resp.StatusCode)
	}

	bodyBytes, err := io.ReadAll(resp.Body)
	if err != nil {
		return nil, err
	}

	suppliers, err := decodeSupplierList(bodyBytes)
	if err != nil {
		return nil, err
	}
	APICache.Set("suppliers", suppliers, CacheTTLSuppliers)
	return suppliers, nil
}

func decodeSupplierList(body []byte) ([]models.Supplier, error) {
	var rawList []map[string]interface{}
	if err := json.Unmarshal(body, &rawList); err != nil {
		var wrapper map[string]json.RawMessage
		if wErr := json.Unmarshal(body, &wrapper); wErr != nil {
			return nil, err
		}
		for _, key := range []string{"data", "items", "results", "suppliers"} {
			if raw, ok := wrapper[key]; ok {
				if json.Unmarshal(raw, &rawList) == nil {
					break
				}
			}
		}
		if rawList == nil {
			return nil, fmt.Errorf("unsupported response shape for suppliers")
		}
	}

	suppliers := make([]models.Supplier, 0, len(rawList))
	for _, m := range rawList {
		suppliers = append(suppliers, decodeSupplierMap(m))
	}
	return suppliers, nil
}

func decodeSupplierMap(m map[string]interface{}) models.Supplier {
	s := models.Supplier{}
	if v, ok := CoerceFloat(m["id"]); ok {
		s.ID = int(v)
	}
	if v, ok := m["name"].(string); ok {
		s.Name = v
	}
	if v, ok := m["email"].(string); ok {
		s.Email = v
	}
	if v, ok := m["address"].(string); ok {
		s.Address = v
	}
	if v, ok := m["short_address"].(string); ok {
		s.ShortAddress = v
	}
	if v, ok := m["phone_number"].(string); ok {
		s.PhoneNumber = v
	}
	if v, ok := m["number"].(string); ok {
		s.Number = v
	}
	if v, ok := m["vat_number"].(string); ok {
		s.VATNumber = v
	}
	if v, ok := m["commercial_registration"].(string); ok {
		s.CR = v
	}
	if v, ok := m["bank_account"].(string); ok {
		s.BankAccount = v
	}
	if v, ok := CoerceFloat(m["preferred_payment_method"]); ok {
		s.PreferredPaymentMethod = int(v)
	}
	if v, ok := m["is_post_paid"].(bool); ok {
		s.IsPostPaid = v
	}
	if v, ok := CoerceFloat(m["payment_terms_days"]); ok {
		s.PaymentTermsDays = int(v)
	}
	if v, ok := CoerceFloat(m["credit_limit"]); ok {
		s.CreditLimit = int(v)
	}
	s.CreatedAt = extractAuditString(m["created_at"])
	s.UpdatedAt = extractAuditString(m["updated_at"])
	s.CreatedBy = extractAuditIntPtr(m["created_by"])
	s.UpdatedBy = extractAuditIntPtr(m["updated_by"])
	s.CreatedByName = extractAuditString(m["created_by_name"])
	s.UpdatedByName = extractAuditString(m["updated_by_name"])
	return s
}

// FetchSupplierByIDContext retrieves a single supplier by ID via
// GET /api/v2/supplier/:id (including full audit metadata).
func FetchSupplierByIDContext(ctx context.Context, token string, id int) (models.Supplier, error) {
	req, err := http.NewRequestWithContext(normalizeCtx(ctx), http.MethodGet, fmt.Sprintf("%s/api/v2/supplier/%d", config.BackendDomain, id), nil)
	if err != nil {
		return models.Supplier{}, fmt.Errorf("new request: %w", err)
	}
	resp, err := DoAuthedRequest(req, token)
	if err != nil {
		return models.Supplier{}, err
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		return models.Supplier{}, fmt.Errorf("backend status %d", resp.StatusCode)
	}
	bodyBytes, err := io.ReadAll(resp.Body)
	if err != nil {
		return models.Supplier{}, err
	}
	var raw map[string]interface{}
	if err := json.Unmarshal(bodyBytes, &raw); err != nil {
		return models.Supplier{}, fmt.Errorf("decode supplier: %w", err)
	}
	for _, key := range []string{"detail", "data"} {
		if inner, ok := raw[key].(map[string]interface{}); ok {
			if s := decodeSupplierMap(inner); s.ID > 0 {
				return s, nil
			}
		}
	}
	s := decodeSupplierMap(raw)
	if s.ID == 0 {
		return models.Supplier{}, fmt.Errorf("supplier not found in response")
	}
	return s, nil
}

func extractAuditIntPtr(v interface{}) *int {
	if v == nil {
		return nil
	}
	if n, ok := CoerceFloat(v); ok {
		i := int(n)
		return &i
	}
	if m, ok := v.(map[string]interface{}); ok {
		if valid, ok := m["Valid"].(bool); ok && valid {
			if n, ok := CoerceFloat(m["Int64"]); ok {
				i := int(n)
				return &i
			}
			if n, ok := CoerceFloat(m["Int32"]); ok {
				i := int(n)
				return &i
			}
		}
	}
	return nil
}

func extractAuditString(v interface{}) string {
	if v == nil {
		return ""
	}
	if s, ok := v.(string); ok {
		return strings.TrimSpace(s)
	}
	if m, ok := v.(map[string]interface{}); ok {
		if valid, ok := m["Valid"].(bool); ok && valid {
			if s, ok := m["String"].(string); ok {
				return strings.TrimSpace(s)
			}
			if s, ok := m["Time"].(string); ok {
				return strings.TrimSpace(s)
			}
		}
	}
	return ""
}

func FetchClients(token string) ([]models.Client, error) {
	return FetchClientsContext(context.Background(), token)
}

// FetchClientsContext fetches all clients propagating ctx.
func FetchClientsContext(ctx context.Context, token string) ([]models.Client, error) {
	if cached, ok := APICache.Get("clients"); ok {
		if v, ok := cached.([]models.Client); ok {
			return v, nil
		}
	}
	body := []byte(`{"page_number":0,"page_size":10000}`)
	req, err := http.NewRequestWithContext(normalizeCtx(ctx), http.MethodPost, config.BackendDomain+"/api/v2/client/all", bytes.NewReader(body))
	if err != nil {
		return nil, fmt.Errorf("new request: %w", err)
	}
	req.Header.Set("Content-Type", "application/json")
	resp, err := DoAuthedRequest(req, token)
	if err != nil {
		return nil, err
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		return nil, fmt.Errorf("backend status %d", resp.StatusCode)
	}

	bodyBytes, err := io.ReadAll(resp.Body)
	if err != nil {
		return nil, err
	}

	clients, err := decodeListResponse[models.Client](bodyBytes)
	if err != nil {
		return nil, err
	}
	APICache.Set("clients", clients, CacheTTLClients)
	return clients, nil
}

// FetchClientByID fetches a single client by ID from the backend.
func FetchClientByID(token string, id string) (models.Client, error) {
	return FetchClientByIDContext(context.Background(), token, id)
}

// FetchClientByIDContext fetches a single client by ID propagating ctx.
func FetchClientByIDContext(ctx context.Context, token string, id string) (models.Client, error) {
	req, err := http.NewRequestWithContext(normalizeCtx(ctx), http.MethodGet, config.BackendDomain+"/api/v2/client/"+id, nil)
	if err != nil {
		return models.Client{}, fmt.Errorf("new request: %w", err)
	}
	resp, err := DoAuthedRequest(req, token)
	if err != nil {
		return models.Client{}, err
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		return models.Client{}, fmt.Errorf("backend status %d", resp.StatusCode)
	}
	bodyBytes, err := io.ReadAll(resp.Body)
	if err != nil {
		return models.Client{}, err
	}
	var client models.Client
	if err := json.Unmarshal(bodyBytes, &client); err != nil {
		return models.Client{}, fmt.Errorf("decode client: %w", err)
	}
	// BE may return id as a number; in that case the string-tagged ID is empty.
	// Fall back to parsing as a generic map and coercing.
	if client.ID == "" {
		var raw map[string]interface{}
		if json.Unmarshal(bodyBytes, &raw) == nil {
			if v, ok := CoerceFloat(raw["id"]); ok && v > 0 {
				client.ID = fmt.Sprintf("%d", int(v))
			} else if s, ok := raw["id"].(string); ok {
				client.ID = s
			}
		}
	}
	if client.ID == "" {
		// As last resort, use the requested id so the dropdown can still
		// render a selected option for the bill's client.
		client.ID = id
	}
	return client, nil
}

func FetchOrders(token string) ([]map[string]interface{}, error) {
	return FetchOrdersContext(context.Background(), token)
}

// FetchOrdersContext fetches all orders propagating ctx.
func FetchOrdersContext(ctx context.Context, token string) ([]map[string]interface{}, error) {
	if cached, ok := APICache.Get("orders"); ok {
		if v, ok := cached.([]map[string]interface{}); ok {
			return v, nil
		}
	}
	req, err := http.NewRequestWithContext(normalizeCtx(ctx), http.MethodPost, config.BackendDomain+"/api/v2/order/all", bytes.NewBufferString(`{"page_number":0,"page_size":10000}`))
	if err != nil {
		return nil, fmt.Errorf("new request: %w", err)
	}
	req.Header.Set("Content-Type", "application/json")
	resp, err := DoAuthedRequest(req, token)
	if err != nil {
		return nil, err
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		return nil, fmt.Errorf("backend status %d", resp.StatusCode)
	}

	bodyBytes, err := io.ReadAll(resp.Body)
	if err != nil {
		return nil, err
	}

	orders, err := decodeListResponse[map[string]interface{}](bodyBytes)
	if err != nil {
		return nil, err
	}
	APICache.Set("orders", orders, CacheTTLOrders)
	return orders, nil
}

// FetchOrderDetail retrieves a single order by ID from the backend.
// Endpoint: GET /api/v2/order/:id
func FetchOrderDetail(token string, id string) (map[string]interface{}, error) {
	return FetchOrderDetailContext(context.Background(), token, id)
}

// FetchOrderDetailContext retrieves a single order by ID propagating ctx.
func FetchOrderDetailContext(ctx context.Context, token string, id string) (map[string]interface{}, error) {
	req, err := http.NewRequestWithContext(normalizeCtx(ctx), http.MethodGet, config.BackendDomain+"/api/v2/order/"+id, nil)
	if err != nil {
		return nil, fmt.Errorf("new request: %w", err)
	}
	resp, err := DoAuthedRequest(req, token)
	if err != nil {
		return nil, err
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		return nil, fmt.Errorf("backend status %d", resp.StatusCode)
	}

	bodyBytes, err := io.ReadAll(resp.Body)
	if err != nil {
		return nil, err
	}

	var result map[string]interface{}
	if err := json.Unmarshal(bodyBytes, &result); err != nil {
		return nil, err
	}
	// Backend wraps order detail in a `detail` envelope: {"detail": {...}}.
	// Unwrap it so callers see a flat map matching the bill/product shape.
	if inner, ok := result["detail"].(map[string]interface{}); ok {
		return inner, nil
	}
	return result, nil
}

func FetchStores(token string) ([]models.Store, error) {
	return FetchStoresContext(context.Background(), token)
}

// FetchStoresContext fetches all stores propagating ctx.
func FetchStoresContext(ctx context.Context, token string) ([]models.Store, error) {
	if cached, ok := APICache.Get("stores"); ok {
		if v, ok := cached.([]models.Store); ok {
			return v, nil
		}
	}
	req, err := http.NewRequestWithContext(normalizeCtx(ctx), http.MethodGet, config.BackendDomain+"/api/v2/stores/all", nil)
	if err != nil {
		return nil, fmt.Errorf("new request: %w", err)
	}
	resp, err := DoAuthedRequest(req, token)
	if err != nil {
		return nil, err
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		return nil, fmt.Errorf("backend status %d", resp.StatusCode)
	}

	bodyBytes, err := io.ReadAll(resp.Body)
	if err != nil {
		return nil, err
	}

	stores, err := decodeListResponse[models.Store](bodyBytes)
	if err != nil {
		return nil, err
	}
	APICache.Set("stores", stores, CacheTTLStores)
	return stores, nil
}

// FetchStoreByID retrieves a single store with full address fields.
// Endpoint: GET /api/v2/store/:id  (returns {"detail": {...}})
func FetchStoreByID(token string, id int) (models.Store, error) {
	return FetchStoreByIDContext(context.Background(), token, id)
}

// FetchStoreByIDContext retrieves a single store propagating ctx.
func FetchStoreByIDContext(ctx context.Context, token string, id int) (models.Store, error) {
	req, err := http.NewRequestWithContext(normalizeCtx(ctx), http.MethodGet, fmt.Sprintf("%s/api/v2/store/%d", config.BackendDomain, id), nil)
	if err != nil {
		return models.Store{}, fmt.Errorf("new request: %w", err)
	}
	resp, err := DoAuthedRequest(req, token)
	if err != nil {
		return models.Store{}, err
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		return models.Store{}, fmt.Errorf("backend status %d", resp.StatusCode)
	}
	bodyBytes, err := io.ReadAll(resp.Body)
	if err != nil {
		return models.Store{}, err
	}
	var wrapper struct {
		Detail models.Store `json:"detail"`
	}
	if err := json.Unmarshal(bodyBytes, &wrapper); err == nil && wrapper.Detail.ID != 0 {
		return wrapper.Detail, nil
	}
	var direct models.Store
	if err := json.Unmarshal(bodyBytes, &direct); err != nil {
		return models.Store{}, err
	}
	return direct, nil
}

// FetchBranchLinkedStore returns the first store linked to a branch, with
// full address fields. Returns (Store{}, false) if the branch has no store.
func FetchBranchLinkedStore(token string, branchID int) (models.Store, bool) {
	return FetchBranchLinkedStoreContext(context.Background(), token, branchID)
}

// FetchBranchLinkedStoreContext returns the first linked store propagating ctx.
func FetchBranchLinkedStoreContext(ctx context.Context, token string, branchID int) (models.Store, bool) {
	ctx = normalizeCtx(ctx)
	url := fmt.Sprintf("%s/api/v2/branch/%d", config.BackendDomain, branchID)
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, url, nil)
	if err != nil {
		return models.Store{}, false
	}
	resp, err := DoAuthedRequest(req, token)
	if err != nil {
		return models.Store{}, false
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		return models.Store{}, false
	}
	body, err := io.ReadAll(resp.Body)
	if err != nil {
		return models.Store{}, false
	}
	var wrapper struct {
		Detail struct {
			Stores []struct {
				ID int `json:"id"`
			} `json:"stores"`
		} `json:"detail"`
	}
	if err := json.Unmarshal(body, &wrapper); err != nil {
		return models.Store{}, false
	}
	if len(wrapper.Detail.Stores) == 0 || wrapper.Detail.Stores[0].ID == 0 {
		return models.Store{}, false
	}
	store, err := FetchStoreByIDContext(ctx, token, wrapper.Detail.Stores[0].ID)
	if err != nil {
		return models.Store{}, false
	}
	return store, true
}

// FetchBranchByIDContext retrieves a single branch by ID via
// GET /api/v2/branch/:id (including linked stores and audit metadata).
func FetchBranchByIDContext(ctx context.Context, token string, id int) (models.Branch, error) {
	req, err := http.NewRequestWithContext(normalizeCtx(ctx), http.MethodGet, fmt.Sprintf("%s/api/v2/branch/%d", config.BackendDomain, id), nil)
	if err != nil {
		return models.Branch{}, fmt.Errorf("new request: %w", err)
	}
	resp, err := DoAuthedRequest(req, token)
	if err != nil {
		return models.Branch{}, err
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		return models.Branch{}, fmt.Errorf("backend status %d", resp.StatusCode)
	}
	bodyBytes, err := io.ReadAll(resp.Body)
	if err != nil {
		return models.Branch{}, err
	}
	var wrapper struct {
		Detail models.Branch `json:"detail"`
		Data   models.Branch `json:"data"`
	}
	if err := json.Unmarshal(bodyBytes, &wrapper); err == nil {
		if wrapper.Detail.ID != 0 {
			return wrapper.Detail, nil
		}
		if wrapper.Data.ID != 0 {
			return wrapper.Data, nil
		}
	}
	var direct models.Branch
	if err := json.Unmarshal(bodyBytes, &direct); err != nil {
		return models.Branch{}, fmt.Errorf("decode branch: %w", err)
	}
	if direct.ID == 0 {
		return models.Branch{}, fmt.Errorf("branch not found in response")
	}
	return direct, nil
}

// FetchBranches retrieves the list of branches from the backend.
// Endpoint: POST /api/v2/branch/all
func FetchBranches(token string) ([]models.Branch, error) {
	return FetchBranchesContext(context.Background(), token)
}

// FetchBranchesContext retrieves the list of branches propagating ctx.
func FetchBranchesContext(ctx context.Context, token string) ([]models.Branch, error) {
	if cached, ok := APICache.Get("branches"); ok {
		if v, ok := cached.([]models.Branch); ok {
			return v, nil
		}
	}
	payload := []byte(`{"page_number":0,"page_size":10000}`)
	req, err := http.NewRequestWithContext(normalizeCtx(ctx), http.MethodPost, config.BackendDomain+"/api/v2/branch/all", bytes.NewBuffer(payload))
	if err != nil {
		return nil, fmt.Errorf("new request: %w", err)
	}
	req.Header.Set("Content-Type", "application/json")
	resp, err := DoAuthedRequest(req, token)
	if err != nil {
		return nil, err
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		return nil, fmt.Errorf("backend status %d", resp.StatusCode)
	}

	bodyBytes, err := io.ReadAll(resp.Body)
	if err != nil {
		return nil, err
	}

	branches, err := decodeListResponse[models.Branch](bodyBytes)
	if err != nil {
		return nil, err
	}
	APICache.Set("branches", branches, CacheTTLBranches)
	return branches, nil
}

// decodeInvoiceList parses the invoice/bill list response where numeric
// fields (total, subtotal, total_before_vat, total_vat, discount, vat) may come as strings.
func decodeInvoiceList(body []byte) ([]models.Invoice, error) {
	rawList, err := unmarshalListWithWrapper(body, []string{"data", "items", "results", "bills", "invoices"})
	if err != nil {
		return nil, err
	}
	invoices := make([]models.Invoice, 0, len(rawList))
	for _, m := range rawList {
		inv := mapToInvoice(m)
		if v, ok := CoerceFloat(m["subtotal"]); ok {
			inv.Subtotal = v
		}
		invoices = append(invoices, inv)
	}
	return invoices, nil
}

// decodePurchaseBillList parses the purchase bill list response where numeric
// fields (total, total_before_vat, total_vat, discount) may come as strings.
func decodePurchaseBillList(body []byte) ([]models.Invoice, error) {
	rawList, err := unmarshalListWithWrapper(body, []string{"data", "items", "results", "bills"})
	if err != nil {
		return nil, err
	}
	invoices := make([]models.Invoice, 0, len(rawList))
	for _, m := range rawList {
		inv := mapToInvoice(m)
		if v, ok := CoerceFloat(m["supplier_sequence_number"]); ok {
			inv.SupplierSequenceNumber = int(v)
		}
		invoices = append(invoices, inv)
	}
	return invoices, nil
}

// unmarshalListWithWrapper decodes a JSON array, falling back to the named
// keys of an object wrapper (e.g. {"data": [...]}, {"bills": [...]}) when the
// top level isn't an array.
func unmarshalListWithWrapper(body []byte, wrapperKeys []string) ([]map[string]interface{}, error) {
	var rawList []map[string]interface{}
	if err := json.Unmarshal(body, &rawList); err == nil {
		return rawList, nil
	}
	var wrapper map[string]json.RawMessage
	if err := json.Unmarshal(body, &wrapper); err != nil {
		return nil, err
	}
	for _, key := range wrapperKeys {
		if raw, ok := wrapper[key]; ok {
			if err := json.Unmarshal(raw, &rawList); err == nil {
				return rawList, nil
			}
		}
	}
	return nil, fmt.Errorf("unsupported response shape")
}

// mapToInvoice extracts the fields shared by both bill and purchase-bill list
// rows from a generic map. Caller-specific fields (e.g. subtotal,
// supplier_sequence_number) should be set by the caller after invoking this.
func mapToInvoice(m map[string]interface{}) models.Invoice {
	inv := models.Invoice{}
	inv.ID = mapInt(m, "id")
	inv.SequenceNumber = mapInt(m, "sequence_number")
	inv.Total = mapFloat(m, "total")
	inv.TotalVAT = mapFloat(m, "total_vat")
	inv.TotalBeforeVAT = mapFloat(m, "total_before_vat")
	inv.Discount = mapFloat(m, "discount")
	inv.VAT = mapFloat(m, "vat")
	inv.State = mapInt(m, "state")
	inv.CreditState = mapInt(m, "credit_state")
	inv.Type = mapBool(m, "bill_type", "type")
	populateInvoiceEffectiveDate(m, &inv)
	inv.PaymentDueDate = m["payment_due_date"]
	return inv
}

// mapInt is a small wrapper around CoerceFloat that returns the rounded int
// for a map key, or 0 if the value is missing/invalid.
func mapInt(m map[string]interface{}, key string) int {
	if v, ok := CoerceFloat(m[key]); ok {
		return int(v)
	}
	return 0
}

// mapFloat returns CoerceFloat(m[key]) with a 0 default.
func mapFloat(m map[string]interface{}, key string) float64 {
	if v, ok := CoerceFloat(m[key]); ok {
		return v
	}
	return 0
}

// mapBool returns the first key from `keys` whose value is a bool, defaulting
// to false. Used because the BE sometimes ships the same flag under several
// historical names (e.g. bill_type vs type).
func mapBool(m map[string]interface{}, keys ...string) bool {
	for _, k := range keys {
		if v, ok := m[k].(bool); ok {
			return v
		}
	}
	return false
}

// populateInvoiceEffectiveDate writes m["effective_date"] into inv.EffectiveDate,
// supporting both the plain ISO-string and {Time, Valid} object encodings.
func populateInvoiceEffectiveDate(m map[string]interface{}, inv *models.Invoice) {
	if ed, ok := m["effective_date"].(string); ok {
		inv.EffectiveDate.Time = ed
		inv.EffectiveDate.Valid = ed != ""
		return
	}
	edMap, ok := m["effective_date"].(map[string]interface{})
	if !ok {
		return
	}
	if t, ok := edMap["Time"].(string); ok {
		inv.EffectiveDate.Time = t
	}
	if v, ok := edMap["Valid"].(bool); ok {
		inv.EffectiveDate.Valid = v
	}
}

func decodeListResponse[T any](body []byte) ([]T, error) {
	var list []T
	if err := json.Unmarshal(body, &list); err == nil {
		return list, nil
	}

	var wrapper map[string]json.RawMessage
	if err := json.Unmarshal(body, &wrapper); err != nil {
		return nil, err
	}

	keys := []string{
		"data",
		"items",
		"results",
		"bills",
		"invoices",
		"products",
		"suppliers",
		"clients",
		"orders",
	}
	for _, key := range keys {
		if raw, ok := wrapper[key]; ok {
			var list []T
			if err := json.Unmarshal(raw, &list); err == nil {
				return list, nil
			}
		}
	}

	return nil, fmt.Errorf("unsupported response shape")
}

// statusClassCreditNote is the CSS class for credit note (إشعار دائن) statuses.
const statusClassCreditNote = "badge-processing" //nolint:gosec // G101 false positive: CSS class, not credentials

func InvoiceStatus(inv models.Invoice) (string, string) {
	if inv.CreditState >= 1 {
		switch inv.CreditState {
		case 1:
			return "إشعار دائن قيد المعالجة", statusClassCreditNote
		case 2:
			return "إشعار دائن تمت المعالجة", statusClassCreditNote
		case 3:
			return "إشعار دائن صادرة", statusClassCreditNote
		default:
			return "ERROR", "badge-danger"
		}
	}

	switch inv.State {
	case 0:
		return "مسودة", "badge-draft"
	case 1:
		return "قيد المعالجة", "badge-pending"
	case 2:
		return "تمت المعالجة", "badge-issued"
	case 3:
		return "صادرة", "badge-issued"
	default:
		return "ERROR", "badge-danger"
	}
}

func TranslateInvoiceStatus(status string) string {
	switch strings.ToLower(strings.TrimSpace(status)) {
	case "draft":
		return "مسودة"
	case "bill is under process":
		return "قيد المعالجة"
	case "bill is processed":
		return "تمت المعالجة"
	case "bill is issued to zatca":
		return "صادرة"
	case "credit is under process":
		return "إشعار دائن قيد المعالجة"
	case "credit is processed":
		return "إشعار دائن تمت المعالجة"
	case "credit is issued to zatca":
		return "إشعار دائن صادرة"
	default:
		return status
	}
}

func InvoiceTypeLabel(inv models.Invoice) string {
	if inv.CreditState >= 1 {
		return "إشعار دائن"
	}
	if inv.Type {
		return "فاتورة ضريبية"
	}
	return "فاتورة مبسطة"
}

// GetUserRole returns the role of the current user from the session.
//
// TODO (backend): The real backend should return role info in the login/refresh
// response. Store the role in config.SessionUserRoles[sessionID] alongside the
// token. Then this function should look up the stored role.
//
// Backend changes needed:
//   - POST /api/v2/login response should include: "role": "admin"|"manager"|"employee"
//     File: helpers/api_helpers.go (login handler) — store role after successful login
//   - POST /api/v2/refresh response should include role as well
//     File: helpers/api_helpers.go (DoAuthedRequestWithRetry) — update stored role on refresh
//   - models/types.go AuthResponse — add Role field
//
// For now, returns "admin" for all authenticated sessions.
func GetUserRole(r *http.Request) string {
	cookie, err := r.Cookie("session_id")
	if err != nil {
		return ""
	}
	config.SessionTokensMutex.RLock()
	role := config.SessionUserRoles[cookie.Value]
	config.SessionTokensMutex.RUnlock()
	if role != "" {
		return role
	}
	// Fallback: try to decode the JWT directly so existing sessions (created
	// before role tracking was added) still work.
	token := GetTokenFromRequest(r)
	if token == "" {
		return ""
	}
	if r := DecodeJWTRole(token); r != "" {
		return r
	}
	return "admin"
}

// DecodeJWTRole extracts the "role" claim from a JWT without verifying its
// signature. We trust the backend that issued the token; this is for routing
// frontend RBAC only — every privileged action is also enforced by the
// backend. Returns "" if the role can't be parsed.
//
// Special case: the "ssda" owner account is treated as admin even if the
// backend JWT issues a lower role — mirrors handlers.parseUserFromJWT.
func DecodeJWTRole(token string) string {
	_, role := DecodeJWTActor(token)
	return role
}

// DecodeJWTActor extracts non-secret actor identity (userID, userRole) from a
// JWT access token without verifying its signature. Never returns raw tokens.
func DecodeJWTActor(token string) (string, string) {
	parts := strings.Split(token, ".")
	if len(parts) < 2 {
		return "", ""
	}
	payload, err := base64.RawURLEncoding.DecodeString(parts[1])
	if err != nil {
		seg := parts[1]
		switch len(seg) % 4 {
		case 2:
			seg += "=="
		case 3:
			seg += "="
		}
		payload, err = base64.URLEncoding.DecodeString(seg)
		if err != nil {
			return "", ""
		}
	}
	var claims map[string]interface{}
	decoder := json.NewDecoder(bytes.NewReader(payload))
	decoder.UseNumber()
	if err := decoder.Decode(&claims); err != nil {
		return "", ""
	}

	userID := extractClaimID(claims, "user_id")
	if userID == "" {
		userID = extractClaimID(claims, "id")
	}
	if userID == "" {
		userID = extractClaimID(claims, "sub")
	}
	username, _ := claims["username"].(string)
	if userID == "" && username != "" {
		userID = username
	}

	role, _ := claims["role"].(string)
	if username == "ssda" {
		role = "admin"
	}
	return strings.TrimSpace(userID), strings.TrimSpace(role)
}

func extractClaimID(claims map[string]interface{}, key string) string {
	raw, ok := claims[key]
	if !ok || raw == nil {
		return ""
	}
	switch v := raw.(type) {
	case string:
		return strings.TrimSpace(v)
	case json.Number:
		return v.String()
	case float64:
		return strconv.FormatInt(int64(v), 10)
	case int:
		return strconv.Itoa(v)
	case int64:
		return strconv.FormatInt(v, 10)
	default:
		return ""
	}
}

// GetActorFromRequest resolves non-secret authenticated actor metadata
// (user_id and user_role) from the session store without exposing session_id
// or JWT credentials.
func GetActorFromRequest(r *http.Request) (string, string) {
	if r == nil {
		return "", ""
	}
	cookie, err := r.Cookie("session_id")
	if err != nil || cookie.Value == "" {
		return "", ""
	}
	sessionID := cookie.Value
	config.SessionTokensMutex.RLock()
	token := config.SessionTokens[sessionID]
	storedRole := config.SessionUserRoles[sessionID]
	config.SessionTokensMutex.RUnlock()

	var userID, role string
	if token != "" {
		userID, role = DecodeJWTActor(token)
	}
	if role == "" {
		role = storedRole
	}
	return userID, role
}
