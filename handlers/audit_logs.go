package handlers

import (
	"context"
	"encoding/json"
	"errors"
	"net/http"
	"net/url"
	"strconv"
	"strings"
	"time"

	"afrita/helpers"
	"afrita/models"
	"afrita/resources"
)

const auditLogsRequestTimeout = 10 * time.Second

// AuditFilterView preserves the user's active filter inputs for the audit-logs template.
type AuditFilterView struct {
	EntityType  string
	EntityID    string
	Action      string
	ActorUserID string
	BranchID    string
	TraceID     string
	From        string
	FromDate    string
	To          string
	ToDate      string
	Limit       string
	BeforeID    string
}

func auditFiltersFromQuery(q url.Values) AuditFilterView {
	from := strings.TrimSpace(q.Get("from"))
	to := strings.TrimSpace(q.Get("to"))
	return AuditFilterView{
		EntityType:  strings.TrimSpace(q.Get("entity_type")),
		EntityID:    strings.TrimSpace(q.Get("entity_id")),
		Action:      strings.TrimSpace(q.Get("action")),
		ActorUserID: strings.TrimSpace(q.Get("actor_user_id")),
		BranchID:    strings.TrimSpace(q.Get("branch_id")),
		TraceID:     strings.TrimSpace(q.Get("trace_id")),
		From:        from,
		FromDate:    dateInputPrefix(from),
		To:          to,
		ToDate:      dateInputPrefix(to),
		Limit:       strings.TrimSpace(q.Get("limit")),
		BeforeID:    strings.TrimSpace(q.Get("before_id")),
	}
}

func dateInputPrefix(v string) string {
	if len(v) >= 10 && v[4] == '-' && v[7] == '-' {
		return v[:10]
	}
	return v
}

func buildAuditNextPageURL(f AuditFilterView, nextBeforeID int64) string {
	if nextBeforeID <= 0 {
		return ""
	}
	q := url.Values{}
	if f.EntityType != "" {
		q.Set("entity_type", f.EntityType)
	}
	if f.EntityID != "" {
		q.Set("entity_id", f.EntityID)
	}
	if f.Action != "" {
		q.Set("action", f.Action)
	}
	if f.ActorUserID != "" {
		q.Set("actor_user_id", f.ActorUserID)
	}
	if f.BranchID != "" {
		q.Set("branch_id", f.BranchID)
	}
	if f.TraceID != "" {
		q.Set("trace_id", f.TraceID)
	}
	if f.From != "" {
		q.Set("from", f.From)
	}
	if f.To != "" {
		q.Set("to", f.To)
	}
	if f.Limit != "" {
		q.Set("limit", f.Limit)
	}
	q.Set("before_id", strconv.FormatInt(nextBeforeID, 10))
	return "/dashboard/audit-logs?" + q.Encode()
}

// HandleAuditLogs renders the admin-only audit logs viewer page using live data
// from GET /api/v2/audit-logs. Soft-fails with a safe user message if the
// backend is unavailable.
func HandleAuditLogs(w http.ResponseWriter, r *http.Request) {
	if _, ok := helpers.GetTokenOrRedirect(w, r); !ok {
		return
	}

	sessionID := helpers.GetSessionIDFromRequest(r)
	filters := auditFiltersFromQuery(r.URL.Query())

	params, parseErr := helpers.ParseAuditLogParams(r.URL.Query())
	if parseErr != nil {
		renderAuditLogsPage(w, r, []models.AuditLogEntry{}, filters, false, 0, resources.L("audit.invalid_filters"))
		return
	}

	ctx, cancel := context.WithTimeout(r.Context(), auditLogsRequestTimeout)
	defer cancel()

	resp, err := helpers.FetchAuditLogs(ctx, sessionID, params)
	if err != nil {
		switch {
		case errors.Is(err, helpers.ErrAuditUnauthorized):
			helpers.HandleUnauthorized(w, r)
			return
		case errors.Is(err, helpers.ErrAuditForbidden):
			respondWithForbidden(w, r, resources.L("audit.forbidden"))
			return
		case errors.Is(err, helpers.ErrAuditBadRequest):
			renderAuditLogsPage(w, r, []models.AuditLogEntry{}, filters, false, 0, resources.L("audit.invalid_filters"))
			return
		default:
			renderAuditLogsPage(w, r, []models.AuditLogEntry{}, filters, false, 0, resources.L("audit.load_error"))
			return
		}
	}

	renderAuditLogsPage(w, r, resp.Items, filters, resp.HasMore, resp.NextBeforeID, "")
}

func renderAuditLogsPage(
	w http.ResponseWriter,
	r *http.Request,
	entries []models.AuditLogEntry,
	filters AuditFilterView,
	hasMore bool,
	nextBeforeID int64,
	errMsg string,
) {
	if entries == nil {
		entries = []models.AuditLogEntry{}
	}
	nextPageURL := ""
	if hasMore && nextBeforeID > 0 {
		nextPageURL = buildAuditNextPageURL(filters, nextBeforeID)
	}
	helpers.Render(w, r, "audit-logs", map[string]interface{}{
		"title":        resources.L("audit.title"),
		"Entries":      entries,
		"HasMore":      hasMore,
		"NextBeforeID": nextBeforeID,
		"NextPageURL":  nextPageURL,
		"Filters":      filters,
		"error":        errMsg,
	})
}

// HandleAuditLogsAPI proxies GET /api/audit-logs to GET /api/v2/audit-logs as
// JSON for admin AJAX pagination and filtering, propagating r.Context().
func HandleAuditLogsAPI(w http.ResponseWriter, r *http.Request) {
	sessionID := helpers.GetSessionIDFromRequest(r)
	if sessionID == "" || helpers.GetTokenFromRequest(r) == "" {
		writeAuditJSON(w, http.StatusUnauthorized, map[string]any{
			"error": "Unauthorized",
		})
		return
	}

	params, err := helpers.ParseAuditLogParams(r.URL.Query())
	if err != nil {
		writeAuditJSON(w, http.StatusBadRequest, map[string]any{
			"error": "invalid query parameter",
		})
		return
	}

	ctx, cancel := context.WithTimeout(r.Context(), auditLogsRequestTimeout)
	defer cancel()

	resp, err := helpers.FetchAuditLogs(ctx, sessionID, params)
	if err != nil {
		switch {
		case errors.Is(err, helpers.ErrAuditUnauthorized):
			writeAuditJSON(w, http.StatusUnauthorized, map[string]any{
				"error": "Unauthorized",
			})
		case errors.Is(err, helpers.ErrAuditForbidden):
			writeAuditJSON(w, http.StatusForbidden, map[string]any{
				"error": "Forbidden",
			})
		case errors.Is(err, helpers.ErrAuditBadRequest):
			writeAuditJSON(w, http.StatusBadRequest, map[string]any{
				"error": "invalid query parameter",
			})
		default:
			writeAuditJSON(w, http.StatusBadGateway, map[string]any{
				"error": "upstream unavailable",
			})
		}
		return
	}

	writeAuditJSON(w, http.StatusOK, resp)
}

func writeAuditJSON(w http.ResponseWriter, status int, body any) {
	w.Header().Set("Content-Type", "application/json; charset=utf-8")
	w.WriteHeader(status)
	_ = json.NewEncoder(w).Encode(body)
}
