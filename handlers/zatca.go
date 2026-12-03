package handlers

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"io"
	"log/slog"
	"net/http"
	"strconv"
	"strings"

	"afrita/config"
	"afrita/helpers"
	"afrita/observability"

	"github.com/gorilla/mux"
)

// ZatcaBranchStatus holds the ZATCA status for a branch.
// zatca_status: 0=deleted, 1=active, 2=expired, 3=not_active, 4=expiring_soon
// onboard_state (async worker progress): not_started|csr|compliance|invoices|done|failed
type ZatcaBranchStatus struct {
	BranchID     int               `json:"branch_id"`
	BranchName   string            `json:"branch_name"`
	Config       map[string]string `json:"config"`
	ZatcaStatus  int               `json:"zatca_status"`
	HasCSR       bool              `json:"has_csr"`
	HasProd      bool              `json:"has_production"`
	OnboardState string            `json:"onboard_state,omitempty"`
	LastError    string            `json:"last_error,omitempty"`
}

// backendZatcaGetResponse maps the aliased fields returned by
// GET /api/v2/branch/:id/zatca (sqlc snake_case JSON tags from SQL aliases).
type backendZatcaGetResponse struct {
	OrgID             string      `json:"orgid"`
	OrgUnit           string      `json:"orgunit"`
	OrgName           string      `json:"orgname"`
	CsrCountry        string      `json:"csrcountry"`
	CsrLoc            string      `json:"csrloc"`
	BizCat            string      `json:"bizcat"`
	Vat               string      `json:"vat"`
	Crn               string      `json:"crn"`
	Street            string      `json:"street"`
	Building          string      `json:"building"`
	District          string      `json:"district"`
	Postal            string      `json:"postal"`
	CsrLen            int         `json:"csrlen"`
	ProdLen           int         `json:"prodlen"`
	ZatcaRegisteredAt interface{} `json:"zatca_registered_at"`
	ZatcaStatus       int         `json:"zatca_status"`
	ZatcaOnboardedAt  interface{} `json:"zatca_onboarded_at"`
	Name              string      `json:"name"`
	// Async onboarding-worker progress (added in dev schema). Backend may
	// not yet expose these in older builds; in that case they decode as
	// zero-values and are dropped from the response by `omitempty`.
	OnboardState string `json:"onboard_state,omitempty"`
	LastError    string `json:"last_error,omitempty"`
}

// FetchZatcaConfigForBranch loads ZATCA config for a branch from the backend.
func FetchZatcaConfigForBranch(sessionID string, branchID int) (*ZatcaBranchStatus, error) {
	return FetchZatcaConfigForBranchContext(context.Background(), sessionID, branchID)
}

// FetchZatcaConfigForBranchContext loads ZATCA config for a branch while
// propagating traceparent and X-Request-ID from ctx.
func FetchZatcaConfigForBranchContext(ctx context.Context, sessionID string, branchID int) (*ZatcaBranchStatus, error) {
	if ctx == nil {
		ctx = context.Background()
	}
	url := config.BackendDomain + "/api/v2/branch/" + strconv.Itoa(branchID) + "/zatca"
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, url, nil)
	if err != nil {
		return nil, err
	}
	req.Header.Set("Content-Type", "application/json")

	resp, err := helpers.DoAuthedRequestWithRetry(req, sessionID)
	if err != nil {
		return nil, err
	}
	defer resp.Body.Close()

	// 404 = no config row yet → return empty defaults
	if resp.StatusCode == http.StatusNotFound {
		return &ZatcaBranchStatus{
			BranchID:    branchID,
			Config:      map[string]string{},
			ZatcaStatus: 3, // not_active
		}, nil
	}

	if resp.StatusCode != http.StatusOK {
		body, _ := io.ReadAll(io.LimitReader(resp.Body, 1024))
		upstreamErr := fmt.Errorf("backend status %d", resp.StatusCode)
		observability.RecordSpanError(ctx, upstreamErr, resp.StatusCode)
		logZatcaUpstreamError(ctx, "get_config", branchID, resp.StatusCode, observability.RedactString(string(body)))
		return nil, upstreamErr
	}

	var br backendZatcaGetResponse
	if err := json.NewDecoder(resp.Body).Decode(&br); err != nil {
		return nil, fmt.Errorf("decode zatca config: %w", err)
	}

	// Map backend aliases → frontend field names
	cfg := map[string]string{
		"csr_org_identifier":    br.OrgID,
		"csr_org_unit":          br.OrgUnit,
		"csr_org_name":          br.OrgName,
		"csr_country":           br.CsrCountry,
		"csr_location":          br.CsrLoc,
		"csr_business_category": br.BizCat,
		"seller_vat":            br.Vat,
		"seller_crn":            br.Crn,
		"street":                br.Street,
		"building":              br.Building,
		"district":              br.District,
		"postal_code":           br.Postal,
	}

	return &ZatcaBranchStatus{
		BranchID:     branchID,
		BranchName:   br.Name,
		Config:       cfg,
		ZatcaStatus:  br.ZatcaStatus,
		HasCSR:       br.CsrLen > 0,
		HasProd:      br.ProdLen > 0,
		OnboardState: br.OnboardState,
		LastError:    br.LastError,
	}, nil
}

// ── HTTP Handlers ───────────────────────────────────────────────────

// HandleGetZatcaConfig returns ZATCA config for a branch (JSON API).
func HandleGetZatcaConfig(w http.ResponseWriter, r *http.Request) {
	sessionID := helpers.GetSessionIDFromRequest(r)
	if sessionID == "" {
		w.Header().Set("Content-Type", "application/json")
		w.WriteHeader(http.StatusUnauthorized)
		json.NewEncoder(w).Encode(map[string]string{"detail": "غير مصرح - يرجى تسجيل الدخول"})
		return
	}

	vars := mux.Vars(r)
	branchID, err := strconv.Atoi(vars["id"])
	if err != nil {
		w.WriteHeader(http.StatusBadRequest)
		json.NewEncoder(w).Encode(map[string]string{"detail": "invalid branch ID"})
		return
	}

	status, err := FetchZatcaConfigForBranchContext(r.Context(), sessionID, branchID)
	if err != nil {
		observability.RecordSpanError(r.Context(), err, 0)
		logZatcaUpstreamError(r.Context(), "get_config", branchID, 0, observability.RedactString(err.Error()))
		w.WriteHeader(http.StatusInternalServerError)
		json.NewEncoder(w).Encode(map[string]string{"detail": "failed to load ZATCA config"})
		return
	}

	w.Header().Set("Content-Type", "application/json")
	json.NewEncoder(w).Encode(map[string]interface{}{
		"detail": status,
	})
}

// HandleSaveZatcaConfig saves ZATCA config for a branch via the backend API.
func HandleSaveZatcaConfig(w http.ResponseWriter, r *http.Request) {
	sessionID := helpers.GetSessionIDFromRequest(r)
	if sessionID == "" {
		w.Header().Set("Content-Type", "application/json")
		w.WriteHeader(http.StatusUnauthorized)
		json.NewEncoder(w).Encode(map[string]string{"detail": "غير مصرح - يرجى تسجيل الدخول"})
		return
	}

	vars := mux.Vars(r)
	branchID, err := strconv.Atoi(vars["id"])
	if err != nil {
		w.Header().Set("Content-Type", "application/json")
		w.WriteHeader(http.StatusBadRequest)
		json.NewEncoder(w).Encode(map[string]string{"detail": "invalid branch ID"})
		return
	}

	var frontendCfg map[string]string
	if err := json.NewDecoder(r.Body).Decode(&frontendCfg); err != nil {
		w.Header().Set("Content-Type", "application/json")
		w.WriteHeader(http.StatusBadRequest)
		json.NewEncoder(w).Encode(map[string]string{"detail": "invalid request body"})
		return
	}

	// Preserve existing zatca_status. The backend UPSERT in branch_zatca_config
	// runs `zatca_status = VALUES(zatca_status)` on duplicate key, so whatever
	// value we send here is persisted. If we always sent 3 (not_active), saving
	// any field on an already-onboarded branch (status=1 active) would silently
	// downgrade it. So fetch the current status first and echo it back.
	preservedStatus := 3 // default for never-onboarded branches
	if existing, ferr := FetchZatcaConfigForBranchContext(r.Context(), sessionID, branchID); ferr == nil && existing != nil && existing.ZatcaStatus != 0 {
		preservedStatus = existing.ZatcaStatus
	}

	// Map frontend field names → backend field names.
	backendBody := map[string]interface{}{
		"branch_id":          branchID,
		"csr_org_identifier": frontendCfg["csr_org_identifier"],
		"csr_org_unit":       frontendCfg["csr_org_unit"],
		"csr_org_name":       frontendCfg["csr_org_name"],
		"csr_country":        frontendCfg["csr_country"],
		"csr_location":       frontendCfg["csr_location"],
		"business_category":  frontendCfg["csr_business_category"], // frontend → backend name
		"seller_vat":         frontendCfg["seller_vat"],
		"seller_crn":         frontendCfg["seller_crn"],
		"street":             frontendCfg["street"],
		"building":           frontendCfg["building"],
		"district":           frontendCfg["district"],
		"postal_code":        frontendCfg["postal_code"],
		"zatca_status":       preservedStatus,
	}

	bodyBytes, _ := json.Marshal(backendBody)
	slog.InfoContext(r.Context(), "zatca save config request",
		"branch_id", branchID,
		"zatca_status", preservedStatus,
	)

	apiURL := config.BackendDomain + "/api/v2/branch/" + strconv.Itoa(branchID) + "/zatca"
	backendReq, err := http.NewRequestWithContext(r.Context(), http.MethodPut, apiURL, bytes.NewBuffer(bodyBytes))
	if err != nil {
		w.Header().Set("Content-Type", "application/json")
		w.WriteHeader(http.StatusInternalServerError)
		json.NewEncoder(w).Encode(map[string]string{"detail": "internal error"})
		return
	}
	backendReq.Header.Set("Content-Type", "application/json")

	resp, err := helpers.DoAuthedRequestWithRetry(backendReq, sessionID)
	if err != nil {
		observability.RecordSpanError(r.Context(), err, http.StatusBadGateway)
		logZatcaUpstreamError(r.Context(), "save_config", branchID, http.StatusBadGateway, observability.RedactString(err.Error()))
		w.Header().Set("Content-Type", "application/json")
		if helpers.IsUnauthorizedError(err) {
			w.WriteHeader(http.StatusUnauthorized)
			json.NewEncoder(w).Encode(map[string]string{"detail": "انتهت الجلسة - يرجى تسجيل الدخول مرة أخرى"})
			return
		}
		w.WriteHeader(http.StatusBadGateway)
		json.NewEncoder(w).Encode(map[string]string{"detail": "فشل الاتصال بالخادم: " + err.Error()})
		return
	}
	defer resp.Body.Close()

	respBody, _ := io.ReadAll(resp.Body)
	if resp.StatusCode >= http.StatusBadRequest {
		observability.RecordSpanError(r.Context(), fmt.Errorf("upstream status %d", resp.StatusCode), resp.StatusCode)
		logZatcaUpstreamError(r.Context(), "save_config", branchID, resp.StatusCode, observability.RedactString(string(respBody)))
	} else {
		slog.InfoContext(r.Context(), "zatca save config response",
			"branch_id", branchID,
			"upstream_status", resp.StatusCode,
		)
	}

	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(resp.StatusCode)
	w.Write(respBody)
}

// HandleZatcaOnboard handles the OTP submission for ZATCA onboarding.
// Frontend sends POST → backend POST /api/v2/branch/:id/zatca/onboard
// Backend performs: validate config → generate CSR → compliance CSID → production CSID → save.
// Returns: {"detail":"success","zatca_status":1} on success,
//
//	{"detail":"error reason"} on failure (400/500/502).
func HandleZatcaOnboard(w http.ResponseWriter, r *http.Request) {
	sessionID := helpers.GetSessionIDFromRequest(r)
	if sessionID == "" {
		w.Header().Set("Content-Type", "application/json")
		w.WriteHeader(http.StatusUnauthorized)
		json.NewEncoder(w).Encode(map[string]string{"detail": "غير مصرح - يرجى تسجيل الدخول"})
		return
	}

	vars := mux.Vars(r)
	branchID, err := strconv.Atoi(vars["id"])
	if err != nil {
		w.Header().Set("Content-Type", "application/json")
		w.WriteHeader(http.StatusBadRequest)
		json.NewEncoder(w).Encode(map[string]string{"detail": "invalid branch ID"})
		return
	}

	var otpReq struct {
		OTP string `json:"otp"`
	}
	if err := json.NewDecoder(r.Body).Decode(&otpReq); err != nil || otpReq.OTP == "" {
		w.Header().Set("Content-Type", "application/json")
		w.WriteHeader(http.StatusBadRequest)
		json.NewEncoder(w).Encode(map[string]string{"detail": "OTP مطلوب"})
		return
	}

	otp := strings.TrimSpace(otpReq.OTP)
	if len(otp) != 6 || !isDigits(otp) {
		w.Header().Set("Content-Type", "application/json")
		w.WriteHeader(http.StatusBadRequest)
		json.NewEncoder(w).Encode(map[string]string{"detail": "OTP يجب أن يكون 6 أرقام"})
		return
	}

	bodyBytes, _ := json.Marshal(map[string]string{"otp": otp})
	apiURL := config.BackendDomain + "/api/v2/branch/" + strconv.Itoa(branchID) + "/zatca/onboard"
	slog.InfoContext(r.Context(), "zatca onboard request", "branch_id", branchID)

	backendReq, err := http.NewRequestWithContext(r.Context(), http.MethodPost, apiURL, bytes.NewBuffer(bodyBytes))
	if err != nil {
		w.Header().Set("Content-Type", "application/json")
		w.WriteHeader(http.StatusInternalServerError)
		json.NewEncoder(w).Encode(map[string]string{"detail": "internal error"})
		return
	}
	backendReq.Header.Set("Content-Type", "application/json")

	resp, err := helpers.DoAuthedRequestWithRetry(backendReq, sessionID)
	if err != nil {
		observability.RecordSpanError(r.Context(), err, http.StatusBadGateway)
		logZatcaUpstreamError(r.Context(), "onboard", branchID, http.StatusBadGateway, observability.RedactString(err.Error()))
		w.Header().Set("Content-Type", "application/json")
		if helpers.IsUnauthorizedError(err) {
			w.WriteHeader(http.StatusUnauthorized)
			json.NewEncoder(w).Encode(map[string]string{"detail": "انتهت الجلسة - يرجى تسجيل الدخول مرة أخرى"})
			return
		}
		w.WriteHeader(http.StatusBadGateway)
		json.NewEncoder(w).Encode(map[string]string{"detail": "فشل الاتصال بالخادم: " + err.Error()})
		return
	}
	defer resp.Body.Close()

	respBody, _ := io.ReadAll(resp.Body)
	if resp.StatusCode >= http.StatusBadRequest {
		observability.RecordSpanError(r.Context(), fmt.Errorf("upstream status %d", resp.StatusCode), resp.StatusCode)
		logZatcaUpstreamError(r.Context(), "onboard", branchID, resp.StatusCode, observability.RedactString(string(respBody)))
	} else {
		slog.InfoContext(r.Context(), "zatca onboard response",
			"branch_id", branchID,
			"upstream_status", resp.StatusCode,
		)
	}

	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(resp.StatusCode)

	// Backend 200 means: OTP accepted, onboarding queued for async processing.
	// The DB row is updated later by the worker — zatca_status stays 3 until
	// onboard_state transitions through csr → compliance → invoices → done.
	// Only when the worker finishes does zatca_status flip to 1 (active).
	// So we MUST NOT claim "active" here. We surface a "processing" flag and
	// the client polls GET /api/zatca/branch/:id for the real status.
	if len(respBody) > 0 {
		w.Write(respBody)
		return
	}
	if resp.StatusCode == http.StatusOK {
		json.NewEncoder(w).Encode(map[string]interface{}{
			"detail":        "تم إرسال الطلب — جاري ربط الفرع بنظام زاتكا، قد يستغرق ذلك دقيقة",
			"processing":    true,
			"zatca_status":  3, // remains not_active until worker confirms
			"onboard_state": "csr",
		})
		return
	}
	json.NewEncoder(w).Encode(map[string]string{
		"detail": fmt.Sprintf("خطأ من الخادم (HTTP %d)", resp.StatusCode),
	})
}

// isDigits returns true if s contains only ASCII digits.
func isDigits(s string) bool {
	for _, c := range s {
		if c < '0' || c > '9' {
			return false
		}
	}
	return len(s) > 0
}

func logZatcaUpstreamError(ctx context.Context, op string, branchID, upstreamStatus int, errMsg string) {
	attrs := []any{
		"service", observability.ServiceName(),
		"tenant_id", observability.TenantIDFromContext(ctx),
		"request_id", observability.RequestIDFromContext(ctx),
		"trace_id", observability.TraceIDFromContext(ctx),
		"span_id", observability.SpanIDFromContext(ctx),
		"user_id", observability.UserIDFromContext(ctx),
		"user_role", observability.UserRoleFromContext(ctx),
		"operation", op,
		"branch_id", branchID,
		"upstream_error", observability.RedactString(errMsg),
	}
	if upstreamStatus > 0 {
		attrs = append(attrs, "upstream_status", upstreamStatus)
	}
	slog.ErrorContext(ctx, "zatca upstream error", attrs...)
}
