package handlers

import (
	"bytes"
	"crypto/rand"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"log/slog"
	"net/http"
	"time"

	"afrita/config"
	"afrita/helpers"
	"afrita/models"
	"afrita/observability"
)

// HandleLogin renders the login page
func HandleLogin(w http.ResponseWriter, r *http.Request) {
	helpers.RenderStandalone(w, "login", map[string]interface{}{"title": "Login"})
}

// HandleLoginPost processes login form submission
func HandleLoginPost(w http.ResponseWriter, r *http.Request) {
	err := r.ParseForm()
	if err != nil {
		writeLoginError(w, r, http.StatusBadRequest, "بيانات غير صالحة")
		return
	}

	username := r.FormValue("username")
	password := r.FormValue("password")

	if username == "" || password == "" {
		writeLoginError(w, r, http.StatusBadRequest, "يرجى إدخال اسم المستخدم وكلمة المرور")
		return
	}

	// Call the real backend API with JSON payload (propagating traceparent + X-Request-ID)
	loginData := models.AuthRequest{Username: username, Password: password}
	jsonPayload, _ := json.Marshal(loginData)
	slog.InfoContext(r.Context(), "attempting backend login",
		"username", helpers.SanitizeForLog(username),
	)

	loginReq, err := http.NewRequestWithContext(r.Context(), http.MethodPost, config.BackendDomain+"/api/v2/login", bytes.NewBuffer(jsonPayload))
	if err != nil {
		slog.ErrorContext(r.Context(), "failed to build login request", "error", observability.RedactString(err.Error()))
		writeLoginError(w, r, http.StatusInternalServerError, "خطأ في الاتصال بالخادم")
		return
	}
	loginReq.Header.Set("Content-Type", "application/json")

	resp, err := helpers.DoRequest(loginReq)
	if err != nil {
		observability.RecordSpanError(r.Context(), err, http.StatusBadGateway)
		slog.ErrorContext(r.Context(), "backend login connection error",
			"upstream_status", http.StatusBadGateway,
			"upstream_error", observability.RedactString(err.Error()),
		)
		writeLoginError(w, r, http.StatusInternalServerError, "خطأ في الاتصال بالخادم")
		return
	}
	defer resp.Body.Close()

	var backendResp models.AuthResponse
	if err := json.NewDecoder(resp.Body).Decode(&backendResp); err != nil {
		slog.WarnContext(r.Context(), "failed to decode backend login response",
			"upstream_status", resp.StatusCode,
			"error", observability.RedactString(err.Error()),
		)
	}
	if resp.StatusCode != http.StatusOK || backendResp.AccessToken == "" {
		slog.WarnContext(r.Context(), "backend login rejected",
			"upstream_status", resp.StatusCode,
			"username", helpers.SanitizeForLog(username),
		)
		errMsg := backendResp.Error
		if errMsg == "" {
			errMsg = "اسم المستخدم أو كلمة المرور غير صحيحة"
		}
		writeLoginError(w, r, http.StatusUnauthorized, errMsg)
		return
	}

	// Success - store token in session and redirect
	sessionID := generateSecureSessionID()
	issuedAt := time.Now()
	expiryTime := helpers.AccessTokenExpiry(backendResp.AccessToken, issuedAt)

	config.SessionTokensMutex.Lock()
	config.SessionTokens[sessionID] = backendResp.AccessToken
	config.SessionRefreshTokens[sessionID] = backendResp.RefreshToken
	config.SessionTokenExpiry[sessionID] = expiryTime
	config.SessionUserRoles[sessionID] = helpers.DecodeJWTRole(backendResp.AccessToken)
	config.SessionTokensMutex.Unlock()

	// Persist tokens to disk for app restart recovery
	token := &models.Token{
		AccessToken:  backendResp.AccessToken,
		RefreshToken: backendResp.RefreshToken,
		ExpiresAt:    expiryTime,
		CreatedAt:    issuedAt,
	}

	if err := helpers.SaveTokenToFile(sessionID, token); err != nil {
		slog.WarnContext(r.Context(), "failed to persist token", "error", observability.RedactString(err.Error()))
	}

	// Set secure HttpOnly cookie. The app runs behind a proxy that terminates
	// TLS, so Secure=true is always correct regardless of the local domain name.
	http.SetCookie(w, &http.Cookie{
		Name:     "session_id",
		Value:    sessionID,
		Path:     "/",
		HttpOnly: true,
		Secure:   true,
		SameSite: http.SameSiteStrictMode,
		MaxAge:   7 * 24 * 60 * 60, // 7 days — matches refresh token lifetime
	})

	slog.InfoContext(r.Context(), "user login succeeded",
		"username", helpers.SanitizeForLog(username),
	)

	w.Header().Set("HX-Redirect", "/dashboard")
	w.WriteHeader(http.StatusOK)
	_ = json.NewEncoder(w).Encode(backendResp)
}

func writeLoginError(w http.ResponseWriter, r *http.Request, statusCode int, msg string) {
	helpers.WriteErrorToast(w, msg)
	if r.Header.Get("HX-Request") == "true" {
		w.WriteHeader(http.StatusOK)
		return
	}
	w.Header().Set("Content-Type", "text/plain; charset=utf-8")
	w.WriteHeader(statusCode)
	_, _ = w.Write([]byte(msg))
}

// HandleLogout clears session and removes persisted tokens
func HandleLogout(w http.ResponseWriter, r *http.Request) {
	// Get session ID from cookie
	cookie, err := r.Cookie("session_id")
	if err == nil {
		sessionID := cookie.Value

		// Delete persisted token file
		if err := helpers.DeleteTokenFile(sessionID); err != nil {
			slog.WarnContext(r.Context(), "failed to delete token file during logout", "error", observability.RedactString(err.Error()))
		}

		// Clear from memory
		config.SessionTokensMutex.Lock()
		delete(config.SessionTokens, sessionID)
		delete(config.SessionRefreshTokens, sessionID)
		delete(config.SessionTokenExpiry, sessionID)
		delete(config.SessionUserRoles, sessionID)
		config.SessionTokensMutex.Unlock()

		slog.InfoContext(r.Context(), "session cleared during logout")
	}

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

	http.Redirect(w, r, "/", http.StatusSeeOther)
}

// HandleRefreshToken handles token refresh requests from client
func HandleRefreshToken(w http.ResponseWriter, r *http.Request) {
	w.Header().Set("Content-Type", "application/json")

	// Get session ID from cookie
	cookie, err := r.Cookie("session_id")
	if err != nil {
		w.WriteHeader(http.StatusUnauthorized)
		_ = json.NewEncoder(w).Encode(map[string]string{"error": "No session"})
		return
	}

	sessionID := cookie.Value

	// Attempt token refresh
	if !helpers.RefreshTokenIfNeeded(w, r, sessionID) {
		// Refresh failed, clear session
		config.SessionTokensMutex.Lock()
		delete(config.SessionTokens, sessionID)
		delete(config.SessionRefreshTokens, sessionID)
		delete(config.SessionTokenExpiry, sessionID)
		config.SessionTokensMutex.Unlock()
		_ = helpers.DeleteTokenFile(sessionID)

		w.WriteHeader(http.StatusUnauthorized)
		_ = json.NewEncoder(w).Encode(map[string]string{"error": "Token refresh failed"})
		return
	}

	// Get updated token
	config.SessionTokensMutex.RLock()
	newToken := config.SessionTokens[sessionID]
	config.SessionTokensMutex.RUnlock()

	w.WriteHeader(http.StatusOK)
	_ = json.NewEncoder(w).Encode(map[string]string{"access_token": newToken})
}

// HandleRegister renders the register page
func HandleRegister(w http.ResponseWriter, r *http.Request) {
	helpers.RenderStandalone(w, "register", nil)
}

// HandleRegisterPost forwards registration to backend POST /api/v2/register.
func HandleRegisterPost(w http.ResponseWriter, r *http.Request) {
	w.Header().Set("Content-Type", "application/json")

	var req struct {
		FullName string `json:"full_name"`
		Username string `json:"username"`
		Email    string `json:"email"`
		Phone    string `json:"phone"`
		Password string `json:"password"`
	}
	if err := json.NewDecoder(r.Body).Decode(&req); err != nil {
		w.WriteHeader(http.StatusBadRequest)
		_ = json.NewEncoder(w).Encode(map[string]interface{}{"success": false, "error": "طلب غير صالح"})
		return
	}
	if req.Username == "" || req.Email == "" || req.Password == "" {
		w.WriteHeader(http.StatusBadRequest)
		_ = json.NewEncoder(w).Encode(map[string]interface{}{"success": false, "error": "اسم المستخدم والبريد وكلمة المرور مطلوبة"})
		return
	}

	body, _ := json.Marshal(req)
	backendReq, err := http.NewRequestWithContext(r.Context(), http.MethodPost, config.BackendDomain+"/api/v2/register", bytes.NewReader(body))
	if err != nil {
		w.WriteHeader(http.StatusInternalServerError)
		_ = json.NewEncoder(w).Encode(map[string]interface{}{"success": false, "error": "خطأ داخلي"})
		return
	}
	backendReq.Header.Set("Content-Type", "application/json")
	resp, err := helpers.DoRequest(backendReq)
	if err != nil {
		observability.RecordSpanError(r.Context(), err, http.StatusBadGateway)
		slog.ErrorContext(r.Context(), "register upstream error",
			"upstream_status", http.StatusBadGateway,
			"upstream_error", observability.RedactString(err.Error()),
		)
		w.WriteHeader(http.StatusBadGateway)
		_ = json.NewEncoder(w).Encode(map[string]interface{}{"success": false, "error": "تعذر الاتصال بالخادم"})
		return
	}
	defer resp.Body.Close()

	w.WriteHeader(resp.StatusCode)
	var payload map[string]interface{}
	if err := json.NewDecoder(resp.Body).Decode(&payload); err == nil {
		_ = json.NewEncoder(w).Encode(payload)
	}
}

// HandleForgotPassword renders the forgot password page
func HandleForgotPassword(w http.ResponseWriter, r *http.Request) {
	helpers.RenderStandalone(w, "forgot-password", nil)
}

// HandleForgotPasswordPost forwards to backend POST /api/v2/forgot-password.
func HandleForgotPasswordPost(w http.ResponseWriter, r *http.Request) {
	w.Header().Set("Content-Type", "application/json")

	var req struct {
		Email string `json:"email"`
	}
	if err := json.NewDecoder(r.Body).Decode(&req); err != nil {
		w.WriteHeader(http.StatusBadRequest)
		_ = json.NewEncoder(w).Encode(map[string]interface{}{"success": false, "error": "طلب غير صالح"})
		return
	}
	if req.Email == "" {
		w.WriteHeader(http.StatusBadRequest)
		_ = json.NewEncoder(w).Encode(map[string]interface{}{"success": false, "error": "البريد الإلكتروني مطلوب"})
		return
	}

	body, _ := json.Marshal(req)
	backendReq, err := http.NewRequestWithContext(r.Context(), http.MethodPost, config.BackendDomain+"/api/v2/forgot-password", bytes.NewReader(body))
	if err != nil {
		w.WriteHeader(http.StatusInternalServerError)
		_ = json.NewEncoder(w).Encode(map[string]interface{}{"success": false, "error": "خطأ داخلي"})
		return
	}
	backendReq.Header.Set("Content-Type", "application/json")
	resp, err := helpers.DoRequest(backendReq)
	if err != nil {
		observability.RecordSpanError(r.Context(), err, http.StatusBadGateway)
		slog.ErrorContext(r.Context(), "forgot-password upstream error",
			"upstream_status", http.StatusBadGateway,
			"upstream_error", observability.RedactString(err.Error()),
		)
		w.WriteHeader(http.StatusBadGateway)
		_ = json.NewEncoder(w).Encode(map[string]interface{}{"success": false, "error": "تعذر الاتصال بالخادم"})
		return
	}
	defer resp.Body.Close()

	w.WriteHeader(resp.StatusCode)
	var payload map[string]interface{}
	if err := json.NewDecoder(resp.Body).Decode(&payload); err == nil {
		_ = json.NewEncoder(w).Encode(payload)
	}
}

// generateSecureSessionID creates a cryptographically random session identifier.
func generateSecureSessionID() string {
	b := make([]byte, 32)
	if _, err := rand.Read(b); err != nil {
		// Fallback (should never happen)
		return fmt.Sprintf("session_%d", time.Now().UnixNano())
	}
	return "s_" + hex.EncodeToString(b)
}
