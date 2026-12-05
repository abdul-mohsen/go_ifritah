package helpers

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"net/http"
	"net/url"
	"strconv"
	"strings"
	"time"

	"afrita/config"
	"afrita/models"
	"afrita/observability"
)

const (
	auditLogsBasePath = "/api/v2/audit-logs"

	// AuditDefaultLimit is the default page size for GET /api/v2/audit-logs.
	AuditDefaultLimit = 50
	// AuditMaxLimit is the maximum page size accepted by GET /api/v2/audit-logs.
	AuditMaxLimit = 200
)

// ErrAuditUnauthorized signals that the session token is missing, invalid, or expired (HTTP 401).
var ErrAuditUnauthorized = errors.New("audit logs: unauthorized")

// ErrAuditForbidden signals that the authenticated user lacks admin permission (HTTP 403).
var ErrAuditForbidden = errors.New("audit logs: forbidden")

// ErrAuditBadRequest signals a malformed audit-log query parameter.
var ErrAuditBadRequest = errors.New("audit logs: invalid query parameter")

// AuditUpstreamError preserves an unexpected HTTP status code from the audit logs backend.
type AuditUpstreamError struct {
	StatusCode int
	Body       string
}

func (e *AuditUpstreamError) Error() string {
	return fmt.Sprintf("audit logs: backend status %d: %s", e.StatusCode, observability.RedactString(e.Body))
}

// AuditLogListParams configures query filters for GET /api/v2/audit-logs.
type AuditLogListParams struct {
	EntityType  string
	EntityID    string
	Action      string
	ActorUserID int
	BranchID    int
	TraceID     string
	From        string
	To          string
	Limit       int
	BeforeID    int64
}

// ParseAuditLogParams extracts and validates audit log filter parameters from
// HTTP query values. Returns ErrAuditBadRequest if any supplied parameter is malformed.
func ParseAuditLogParams(q url.Values) (AuditLogListParams, error) {
	p := AuditLogListParams{
		EntityType: strings.TrimSpace(q.Get("entity_type")),
		EntityID:   strings.TrimSpace(q.Get("entity_id")),
		Action:     strings.TrimSpace(q.Get("action")),
		TraceID:    strings.TrimSpace(q.Get("trace_id")),
		From:       strings.TrimSpace(q.Get("from")),
		To:         strings.TrimSpace(q.Get("to")),
	}

	if raw := strings.TrimSpace(q.Get("actor_user_id")); raw != "" {
		v, err := strconv.Atoi(raw)
		if err != nil || v <= 0 {
			return p, fmt.Errorf("%w: actor_user_id", ErrAuditBadRequest)
		}
		p.ActorUserID = v
	}

	if raw := strings.TrimSpace(q.Get("branch_id")); raw != "" {
		v, err := strconv.Atoi(raw)
		if err != nil || v <= 0 {
			return p, fmt.Errorf("%w: branch_id", ErrAuditBadRequest)
		}
		p.BranchID = v
	}

	if raw := strings.TrimSpace(q.Get("limit")); raw != "" {
		v, err := strconv.Atoi(raw)
		if err != nil || v <= 0 {
			return p, fmt.Errorf("%w: limit", ErrAuditBadRequest)
		}
		p.Limit = v
	}

	if raw := strings.TrimSpace(q.Get("before_id")); raw != "" {
		v, err := strconv.ParseInt(raw, 10, 64)
		if err != nil || v <= 0 {
			return p, fmt.Errorf("%w: before_id", ErrAuditBadRequest)
		}
		p.BeforeID = v
	}

	if _, err := BuildAuditLogQuery(p); err != nil {
		return p, err
	}
	return p, nil
}

// BuildAuditLogQuery validates and URL-encodes AuditLogListParams for the
// backend GET /api/v2/audit-logs endpoint.
func BuildAuditLogQuery(params AuditLogListParams) (url.Values, error) {
	q := url.Values{}

	if params.ActorUserID < 0 {
		return nil, fmt.Errorf("%w: actor_user_id", ErrAuditBadRequest)
	}
	if params.BranchID < 0 {
		return nil, fmt.Errorf("%w: branch_id", ErrAuditBadRequest)
	}
	if params.BeforeID < 0 {
		return nil, fmt.Errorf("%w: before_id", ErrAuditBadRequest)
	}

	if entityType := strings.TrimSpace(params.EntityType); entityType != "" {
		if !isValidAuditSlug(entityType, 64) {
			return nil, fmt.Errorf("%w: entity_type", ErrAuditBadRequest)
		}
		q.Set("entity_type", strings.ToLower(entityType))
	}

	if entityID := strings.TrimSpace(params.EntityID); entityID != "" {
		if !isSafeAuditQueryText(entityID, 128) {
			return nil, fmt.Errorf("%w: entity_id", ErrAuditBadRequest)
		}
		q.Set("entity_id", entityID)
	}

	if action := strings.TrimSpace(params.Action); action != "" {
		if !isValidAuditSlug(action, 64) {
			return nil, fmt.Errorf("%w: action", ErrAuditBadRequest)
		}
		q.Set("action", strings.ToLower(action))
	}

	if params.ActorUserID > 0 {
		q.Set("actor_user_id", strconv.Itoa(params.ActorUserID))
	}
	if params.BranchID > 0 {
		q.Set("branch_id", strconv.Itoa(params.BranchID))
	}

	if traceID := strings.TrimSpace(params.TraceID); traceID != "" {
		if !isSafeAuditQueryText(traceID, 128) {
			return nil, fmt.Errorf("%w: trace_id", ErrAuditBadRequest)
		}
		q.Set("trace_id", traceID)
	}

	var fromTime, toTime time.Time
	var hasFrom, hasTo bool

	if from := strings.TrimSpace(params.From); from != "" {
		t, ok := parseAuditTimeParam(from, false)
		if !ok {
			return nil, fmt.Errorf("%w: from", ErrAuditBadRequest)
		}
		fromTime = t
		hasFrom = true
		q.Set("from", from)
	}

	if to := strings.TrimSpace(params.To); to != "" {
		t, ok := parseAuditTimeParam(to, true)
		if !ok {
			return nil, fmt.Errorf("%w: to", ErrAuditBadRequest)
		}
		toTime = t
		hasTo = true
		q.Set("to", to)
	}

	if hasFrom && hasTo && fromTime.After(toTime) {
		return nil, fmt.Errorf("%w: from must be before or equal to to", ErrAuditBadRequest)
	}

	limit := params.Limit
	if limit <= 0 {
		limit = AuditDefaultLimit
	}
	if limit > AuditMaxLimit {
		limit = AuditMaxLimit
	}
	q.Set("limit", strconv.Itoa(limit))

	if params.BeforeID > 0 {
		q.Set("before_id", strconv.FormatInt(params.BeforeID, 10))
	}

	return q, nil
}

// FetchAuditLogs calls GET /api/v2/audit-logs on the backend using the caller's
// context and sessionID (with automatic token refresh on 401 and propagation of
// traceparent + X-Request-ID).
func FetchAuditLogs(ctx context.Context, sessionID string, params AuditLogListParams) (*models.AuditLogListResponse, error) {
	ctx = normalizeCtx(ctx)

	q, err := BuildAuditLogQuery(params)
	if err != nil {
		return nil, err
	}

	u := config.BackendDomain + auditLogsBasePath + "?" + q.Encode()
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, u, nil)
	if err != nil {
		logAuditFailure(ctx, "audit logs request build failed", 0, err)
		return nil, fmt.Errorf("audit logs: build request: %w", err)
	}

	resp, err := DoAuthedRequestWithRetry(req, sessionID)
	if err != nil {
		if IsUnauthorizedError(err) {
			logAuditFailure(ctx, "audit logs unauthorized", http.StatusUnauthorized, err)
			return nil, ErrAuditUnauthorized
		}
		observability.RecordSpanError(ctx, err, http.StatusBadGateway)
		logAuditFailure(ctx, "audit logs upstream request failed", http.StatusBadGateway, err)
		return nil, fmt.Errorf("audit logs: request failed: %w", err)
	}
	defer resp.Body.Close()

	switch resp.StatusCode {
	case http.StatusOK:
		// decode below
	case http.StatusBadRequest:
		return nil, fmt.Errorf("%w: backend rejected filters", ErrAuditBadRequest)
	case http.StatusUnauthorized:
		logAuditFailure(ctx, "audit logs upstream unauthorized", http.StatusUnauthorized, ErrAuditUnauthorized)
		return nil, ErrAuditUnauthorized
	case http.StatusForbidden:
		logAuditFailure(ctx, "audit logs upstream forbidden", http.StatusForbidden, ErrAuditForbidden)
		return nil, ErrAuditForbidden
	default:
		body, _ := io.ReadAll(io.LimitReader(resp.Body, 1024))
		statusErr := &AuditUpstreamError{
			StatusCode: resp.StatusCode,
			Body:       string(body),
		}
		observability.RecordSpanError(ctx, statusErr, resp.StatusCode)
		logAuditFailure(ctx, "audit logs upstream status error", resp.StatusCode, statusErr)
		return nil, statusErr
	}

	var out models.AuditLogListResponse
	if err := json.NewDecoder(resp.Body).Decode(&out); err != nil {
		observability.RecordSpanError(ctx, err, http.StatusBadGateway)
		logAuditFailure(ctx, "audit logs decode failed", http.StatusBadGateway, err)
		return nil, fmt.Errorf("audit logs: decode response: %w", err)
	}
	if out.Items == nil {
		out.Items = []models.AuditLogEntry{}
	}
	return &out, nil
}

func logAuditFailure(ctx context.Context, msg string, upstreamStatus int, err error) {
	errMsg := ""
	if err != nil {
		errMsg = observability.RedactString(err.Error())
	}
	slog.ErrorContext(ctx, msg,
		"service", observability.ServiceName(),
		"tenant_id", observability.TenantIDFromContext(ctx),
		"request_id", observability.RequestIDFromContext(ctx),
		"trace_id", observability.TraceIDFromContext(ctx),
		"span_id", observability.SpanIDFromContext(ctx),
		"user_id", observability.UserIDFromContext(ctx),
		"user_role", observability.UserRoleFromContext(ctx),
		"upstream_status", upstreamStatus,
		"error", errMsg,
	)
}

func isValidAuditSlug(s string, maxLen int) bool {
	if s == "" || len(s) > maxLen {
		return false
	}
	for _, r := range s {
		isLower := r >= 'a' && r <= 'z'
		isUpper := r >= 'A' && r <= 'Z'
		isDigit := r >= '0' && r <= '9'
		if !isLower && !isUpper && !isDigit && r != '_' && r != '-' && r != '.' {
			return false
		}
	}
	return true
}

func isSafeAuditQueryText(s string, maxLen int) bool {
	if s == "" || len(s) > maxLen {
		return false
	}
	for _, r := range s {
		if r < 0x20 || r == 0x7f {
			return false
		}
	}
	return true
}

// parseAuditTimeParam validates timestamps against the exact 3 formats accepted
// by ifritah-go (RFC3339Nano, RFC3339, and YYYY-MM-DD). When isEnd is true,
// date-only values expand to end-of-day UTC matching ifritah-go's to-filter.
func parseAuditTimeParam(s string, isEnd bool) (time.Time, bool) {
	if len(s) == 0 || len(s) > 64 {
		return time.Time{}, false
	}
	for _, layout := range []string{time.RFC3339Nano, time.RFC3339} {
		if t, err := time.Parse(layout, s); err == nil {
			return t.UTC(), true
		}
	}
	if t, err := time.Parse("2006-01-02", s); err == nil {
		t = t.UTC()
		if isEnd {
			t = t.Add(24*time.Hour - time.Nanosecond)
		}
		return t, true
	}
	return time.Time{}, false
}
