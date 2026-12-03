package middleware

import (
	"context"
	"encoding/json"
	"fmt"
	"io"
	"log/slog"
	"net/http"
	"strings"
	"time"

	"afrita/config"
	"afrita/helpers"
	"afrita/models"
	"afrita/observability"
)

// TokenRefreshMiddleware automatically refreshes expired tokens on 401 responses
func TokenRefreshMiddleware(next http.Handler) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		// Skip middleware for login page and static assets
		if r.URL.Path == "/" || r.URL.Path == "/login" || strings.HasPrefix(r.URL.Path, "/static") {
			next.ServeHTTP(w, r)
			return
		}

		// Get session ID from cookie
		cookie, err := r.Cookie("session_id")
		if err != nil {
			slog.DebugContext(r.Context(), "auth middleware: no session cookie",
				"method", r.Method,
				"path", observability.RedactString(r.URL.Path),
			)
			next.ServeHTTP(w, r)
			return
		}

		sessionID := cookie.Value

		// Check if we have tokens for this session
		config.SessionTokensMutex.RLock()
		accessToken, hasAccess := config.SessionTokens[sessionID]
		refreshToken, hasRefresh := config.SessionRefreshTokens[sessionID]
		expiry, hasExpiry := config.SessionTokenExpiry[sessionID]
		config.SessionTokensMutex.RUnlock()

		idleSinceExpiry := "n/a"
		if hasExpiry {
			idleSinceExpiry = time.Since(expiry).Round(time.Second).String()
		}
		slog.DebugContext(r.Context(), "auth middleware: session lookup",
			"method", r.Method,
			"path", observability.RedactString(r.URL.Path),
			"has_access", hasAccess,
			"has_refresh", hasRefresh,
			"has_expiry", hasExpiry,
			"idle_since_expiry", idleSinceExpiry,
		)

		if !hasAccess {
			// No access token — try refresh if we have a refresh token
			config.SessionTokensMutex.RLock()
			refreshToken, hasRefresh := config.SessionRefreshTokens[sessionID]
			config.SessionTokensMutex.RUnlock()

			if hasRefresh && refreshToken != "" {
				slog.InfoContext(r.Context(), "attempting token refresh without access token")
				wrapper := &responseWrapper{
					ResponseWriter: w,
					ctx:            r.Context(),
					sessionID:      sessionID,
					refreshToken:   refreshToken,
					hasRefresh:     true,
					originalPath:   r.URL.RequestURI(),
				}
				if wrapper.attemptTokenRefresh() {
					slog.InfoContext(r.Context(), "token refreshed (no access token path)")
					if r.Header.Get("HX-Request") == "true" {
						w.Header().Set("HX-Redirect", r.URL.RequestURI())
						w.WriteHeader(http.StatusOK)
					} else {
						http.Redirect(w, r, r.URL.RequestURI(), http.StatusSeeOther)
					}
					return
				}
				slog.WarnContext(r.Context(), "token refresh failed (no access token path)")
			}

			// No refresh token or refresh failed — let the handler deal with it
			next.ServeHTTP(w, r)
			return
		}

		// Create a response wrapper to capture 401 errors
		wrapper := &responseWrapper{
			ResponseWriter: w,
			ctx:            r.Context(),
			sessionID:      sessionID,
			accessToken:    accessToken,
			refreshToken:   refreshToken,
			hasRefresh:     hasRefresh,
			originalPath:   r.URL.RequestURI(),
		}

		next.ServeHTTP(wrapper, r)

		// Token was refreshed — redirect so the browser retries with the new token
		if wrapper.refreshedOK {
			if r.Header.Get("HX-Request") == "true" {
				w.Header().Set("HX-Redirect", wrapper.originalPath)
				w.WriteHeader(http.StatusOK)
			} else {
				http.Redirect(w, r, wrapper.originalPath, http.StatusSeeOther)
			}
			return
		}

		// If we detected a 401 and refresh failed, redirect to login
		if wrapper.needsLoginRedirect {
			// Clear session cookie
			http.SetCookie(w, &http.Cookie{
				Name:     "session_id",
				Value:    "",
				Path:     "/",
				MaxAge:   -1,
				HttpOnly: true,
				Secure:   true,
				SameSite: http.SameSiteStrictMode,
			})

			// Check if it's an HTMX request
			if r.Header.Get("HX-Request") == "true" {
				w.Header().Set("HX-Redirect", "/")
				w.WriteHeader(http.StatusUnauthorized)
				return
			}

			// Regular redirect
			http.Redirect(w, r, "/", http.StatusSeeOther)
		}
	})
}

// responseWrapper wraps http.ResponseWriter to detect and handle 401 responses
type responseWrapper struct {
	http.ResponseWriter
	ctx                context.Context
	sessionID          string
	accessToken        string
	refreshToken       string
	hasRefresh         bool
	statusCode         int
	needsLoginRedirect bool
	refreshedOK        bool
	headerWritten      bool
	originalPath       string
}

func (rw *responseWrapper) WriteHeader(statusCode int) {
	rw.statusCode = statusCode

	// If we get a 401 Unauthorized, try to refresh the token
	if statusCode == http.StatusUnauthorized && rw.hasRefresh && rw.refreshToken != "" {
		slog.InfoContext(rw.requestContext(), "detected 401 unauthorized; attempting token refresh")

		if rw.attemptTokenRefresh() {
			slog.InfoContext(rw.requestContext(), "token refreshed successfully; marking for redirect")
			// Clear any pending headers set by the failed handler (e.g. cookie
			// deletion from HandleUnauthorized, HX-Redirect to login page).
			// Otherwise the browser would drop the session cookie and follow
			// the redirect anonymously, ending up at the login page.
			h := rw.ResponseWriter.Header()
			for k := range h {
				delete(h, k)
			}
			// Token refreshed: signal outer handler to redirect so the
			// request is retried with the fresh token.
			rw.refreshedOK = true
			return
		}

		slog.WarnContext(rw.requestContext(), "token refresh failed; redirecting to login")
		rw.needsLoginRedirect = true
		return
	}

	rw.ResponseWriter.WriteHeader(statusCode)
	rw.headerWritten = true
}

func (rw *responseWrapper) Write(b []byte) (int, error) {
	if rw.needsLoginRedirect || rw.refreshedOK {
		// Silently discard writes — middleware will handle redirect
		return len(b), nil
	}
	if !rw.headerWritten {
		rw.WriteHeader(http.StatusOK)
	}
	return rw.ResponseWriter.Write(b)
}

func (rw *responseWrapper) requestContext() context.Context {
	if rw.ctx != nil {
		return rw.ctx
	}
	return context.Background()
}

// attemptTokenRefresh tries to refresh the access token using the refresh token
func (rw *responseWrapper) attemptTokenRefresh() bool {
	ctx := rw.requestContext()
	// Request new access token using refresh token (propagating traceparent + X-Request-ID)
	refreshReq, err := http.NewRequestWithContext(ctx, http.MethodPost, config.BackendDomain+"/api/v2/refresh", nil)
	if err != nil {
		slog.ErrorContext(ctx, "failed to create token refresh request", "error", observability.RedactString(err.Error()))
		return false
	}

	refreshReq.Header.Set("Authorization", "Bearer "+rw.refreshToken)

	refreshResp, err := helpers.DoRequest(refreshReq)
	if err != nil {
		slog.ErrorContext(ctx, "token refresh request failed", "upstream_error", observability.RedactString(err.Error()))
		return false
	}
	defer refreshResp.Body.Close()

	if refreshResp.StatusCode != http.StatusOK {
		bodyBytes, _ := io.ReadAll(io.LimitReader(refreshResp.Body, 512))
		slog.WarnContext(ctx, "token refresh returned non-OK status",
			"upstream_status", refreshResp.StatusCode,
			"upstream_error", observability.RedactString(string(bodyBytes)),
		)
		return false
	}

	var authResp models.AuthResponse
	if err := json.NewDecoder(refreshResp.Body).Decode(&authResp); err != nil {
		slog.ErrorContext(ctx, "failed to decode token refresh response", "error", observability.RedactString(err.Error()))
		return false
	}

	if authResp.AccessToken == "" {
		slog.WarnContext(ctx, "token refresh response missing access token")
		return false
	}

	// Update session with new tokens AND expiry
	issuedAt := time.Now()
	newExpiry := helpers.AccessTokenExpiry(authResp.AccessToken, issuedAt)
	config.SessionTokensMutex.Lock()
	config.SessionTokens[rw.sessionID] = authResp.AccessToken
	if authResp.RefreshToken != "" {
		config.SessionRefreshTokens[rw.sessionID] = authResp.RefreshToken
	}
	config.SessionTokenExpiry[rw.sessionID] = newExpiry
	if role := helpers.DecodeJWTRole(authResp.AccessToken); role != "" {
		config.SessionUserRoles[rw.sessionID] = role
	}
	config.SessionTokensMutex.Unlock()

	// Persist to disk so token survives app restart
	refTok := rw.refreshToken
	if authResp.RefreshToken != "" {
		refTok = authResp.RefreshToken
	}
	token := &models.Token{
		AccessToken:  authResp.AccessToken,
		RefreshToken: refTok,
		ExpiresAt:    newExpiry,
		CreatedAt:    issuedAt,
	}
	if err := helpers.SaveTokenToFile(rw.sessionID, token); err != nil {
		slog.WarnContext(ctx, "failed to persist refreshed token", "error", observability.RedactString(err.Error()))
	}

	slog.InfoContext(ctx, "token refreshed and persisted")
	return true
}

// RefreshTokenIfNeeded checks if token needs refresh and attempts it
// This can be used by handlers that need to ensure fresh tokens before API calls
func RefreshTokenIfNeeded(sessionID string) error {
	config.SessionTokensMutex.RLock()
	refreshToken, hasRefresh := config.SessionRefreshTokens[sessionID]
	config.SessionTokensMutex.RUnlock()

	if !hasRefresh || refreshToken == "" {
		return fmt.Errorf("no refresh token available")
	}

	// Request new access token
	refreshReq, err := http.NewRequestWithContext(context.Background(), http.MethodPost, config.BackendDomain+"/api/v2/refresh", nil)
	if err != nil {
		return fmt.Errorf("failed to create refresh request: %v", err)
	}

	refreshReq.Header.Set("Authorization", "Bearer "+refreshToken)

	refreshResp, err := helpers.DoRequest(refreshReq)
	if err != nil {
		return fmt.Errorf("refresh request failed: %v", err)
	}
	defer refreshResp.Body.Close()

	if refreshResp.StatusCode != http.StatusOK {
		bodyBytes, _ := io.ReadAll(io.LimitReader(refreshResp.Body, 512))
		return fmt.Errorf("refresh failed with status %d: %s", refreshResp.StatusCode, observability.RedactString(string(bodyBytes)))
	}

	var authResp models.AuthResponse
	bodyBytes, _ := io.ReadAll(refreshResp.Body)
	if err := json.Unmarshal(bodyBytes, &authResp); err != nil {
		return fmt.Errorf("failed to decode refresh response: %v", err)
	}

	if authResp.AccessToken == "" {
		return fmt.Errorf("refresh response missing access token")
	}

	// Update session with new tokens AND expiry
	issuedAt := time.Now()
	newExpiry := helpers.AccessTokenExpiry(authResp.AccessToken, issuedAt)
	config.SessionTokensMutex.Lock()
	config.SessionTokens[sessionID] = authResp.AccessToken
	if authResp.RefreshToken != "" {
		config.SessionRefreshTokens[sessionID] = authResp.RefreshToken
	}
	config.SessionTokenExpiry[sessionID] = newExpiry
	if role := helpers.DecodeJWTRole(authResp.AccessToken); role != "" {
		config.SessionUserRoles[sessionID] = role
	}
	config.SessionTokensMutex.Unlock()

	// Persist to disk
	refTok := refreshToken
	if authResp.RefreshToken != "" {
		refTok = authResp.RefreshToken
	}
	token := &models.Token{
		AccessToken:  authResp.AccessToken,
		RefreshToken: refTok,
		ExpiresAt:    newExpiry,
		CreatedAt:    issuedAt,
	}
	if err := helpers.SaveTokenToFile(sessionID, token); err != nil {
		slog.Warn("failed to persist refreshed token", "error", observability.RedactString(err.Error()))
	}

	slog.Info("token proactively refreshed")
	return nil
}
