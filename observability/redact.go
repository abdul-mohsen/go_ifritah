package observability

import (
	"fmt"
	"log/slog"
	"net/http"
	"regexp"
	"strings"
)

// RedactedValue is the placeholder emitted whenever a sensitive value is scrubbed.
const RedactedValue = "[REDACTED]"

var (
	authSchemePattern = regexp.MustCompile(`(?i)\b(Bearer|Basic)\s+[A-Za-z0-9\-._~+/]+=*`)
	jwtPattern        = regexp.MustCompile(`\beyJ[A-Za-z0-9_-]{8,}\.[A-Za-z0-9_-]{8,}\.[A-Za-z0-9_-]{4,}\b`)
	urlCredPattern    = regexp.MustCompile(`([a-zA-Z][a-zA-Z0-9+.-]*://[^/:\s"'@]*:)[^@/\s"']+(@)`)
	mysqlDSNPattern   = regexp.MustCompile(`(\b[A-Za-z0-9_.-]+:)[^@\s"']+(@(?:tcp|unix)\()`)
	kvSecretRe        = regexp.MustCompile(`(?i)\b(password|passwd|pwd|otp|otp_code|session_id|sessionid|csrf_token|x-csrf-token|refresh_token|access_token|id_token|token|authorization|jwt_secert_key|jwt_secret_key|secret|secret_key|api_key|apikey|x-api-key|private_key|csid_secret)\s*([=:])\s*([^\s;,&"'\]]+)`)
	jsonSecretRe      = regexp.MustCompile(`(?i)"(password|passwd|pwd|new_password|old_password|confirm_password|otp|otp_code|session_id|csrf_token|refresh_token|access_token|id_token|token|authorization|jwt_secert_key|jwt_secret_key|secret|secret_key|api_key|apikey|private_key|csid_secret)"\s*:\s*("[^"]*"|\d+)`)
)

// exactSensitiveKeys matches normalized lowercase keys (with '-' replaced by '_').
var exactSensitiveKeys = map[string]struct{}{
	"password":            {},
	"passwd":              {},
	"pwd":                 {},
	"new_password":        {},
	"old_password":        {},
	"confirm_password":    {},
	"current_password":    {},
	"otp":                 {},
	"otp_code":            {},
	"one_time_password":   {},
	"totp":                {},
	"zatca_otp":           {},
	"session_id":          {},
	"sessionid":           {},
	"cookie":              {},
	"set_cookie":          {},
	"csrf_token":          {},
	"x_csrf_token":        {},
	"csrf":                {},
	"authorization":       {},
	"proxy_authorization": {},
	"refresh_token":       {},
	"access_token":        {},
	"id_token":            {},
	"auth_token":          {},
	"token":               {},
	"jwt":                 {},
	"jwt_secert_key":      {},
	"jwt_secret_key":      {},
	"secret":              {},
	"secret_key":          {},
	"private_key":         {},
	"csid_secret":         {},
	"api_key":             {},
	"apikey":              {},
	"x_api_key":           {},
	"dsn":                 {},
	"db_password":         {},
}

var sensitiveSubstrings = []string{
	"password",
	"passwd",
	"secret",
	"secert",
	"private_key",
	"refresh_token",
	"access_token",
	"csrf_token",
	"session_id",
	"authorization",
}

// IsSensitiveKey reports whether an attribute or header key holds secrets,
// credentials, cookies, tokens, or OTPs that must never be logged or traced.
func IsSensitiveKey(key string) bool {
	norm := strings.ToLower(strings.TrimSpace(key))
	norm = strings.ReplaceAll(norm, "-", "_")
	if norm == "" {
		return false
	}
	if _, ok := exactSensitiveKeys[norm]; ok {
		return true
	}
	for _, sub := range sensitiveSubstrings {
		if strings.Contains(norm, sub) {
			return true
		}
	}
	return false
}

// RedactHeaders returns a copy of headers with sensitive header values replaced
// by RedactedValue. Safe headers are joined with ", " and scrubbed for inline
// secrets and control characters.
func RedactHeaders(h http.Header) map[string]string {
	if len(h) == 0 {
		return map[string]string{}
	}
	out := make(map[string]string, len(h))
	for k, vals := range h {
		if IsSensitiveKey(k) {
			out[k] = RedactedValue
			continue
		}
		out[k] = RedactString(strings.Join(vals, ", "))
	}
	return out
}

// RedactMap returns a sanitized deep copy of m with sensitive keys and inline
// secret values redacted.
func RedactMap(m map[string]any) map[string]any {
	if m == nil {
		return nil
	}
	out := make(map[string]any, len(m))
	for k, v := range m {
		if IsSensitiveKey(k) {
			out[k] = RedactedValue
			continue
		}
		switch val := v.(type) {
		case string:
			out[k] = RedactString(val)
		case map[string]any:
			out[k] = RedactMap(val)
		case map[string]string:
			nested := make(map[string]any, len(val))
			for nk, nv := range val {
				if IsSensitiveKey(nk) {
					nested[nk] = RedactedValue
				} else {
					nested[nk] = RedactString(nv)
				}
			}
			out[k] = nested
		default:
			out[k] = v
		}
	}
	return out
}

// RedactText scrubs credentials, Bearer/Basic auth values, JWTs, URL/DSN
// passwords, cookies, CSRF tokens, and OTPs from s while preserving newlines
// (useful for panic stack traces).
func RedactText(s string) string {
	if s == "" {
		return ""
	}
	// Scrub scheme-prefixed auth credentials (Bearer/Basic) and URL/DSN passwords
	// before key=value redaction so multi-token values like "Authorization: Basic <b64>"
	// are completely scrubbed.
	s = authSchemePattern.ReplaceAllString(s, `$1 `+RedactedValue)
	s = urlCredPattern.ReplaceAllString(s, `${1}`+RedactedValue+`${2}`)
	s = mysqlDSNPattern.ReplaceAllString(s, `${1}`+RedactedValue+`${2}`)
	s = jwtPattern.ReplaceAllString(s, RedactedValue)
	s = jsonSecretRe.ReplaceAllString(s, `"$1":"`+RedactedValue+`"`)
	s = kvSecretRe.ReplaceAllString(s, `$1$2`+RedactedValue)
	return s
}

// RedactString strips CR/LF (preventing log injection) and scrubs sensitive
// credentials, tokens, cookies, and OTPs from s.
func RedactString(s string) string {
	if s == "" {
		return ""
	}
	s = strings.NewReplacer("\r", " ", "\n", " ").Replace(s)
	return RedactText(s)
}

// RedactAttr is a slog.HandlerOptions.ReplaceAttr function that enforces
// secret redaction across all structured log attributes, including errors,
// fmt.Stringer values, HTTP headers, and maps.
func RedactAttr(_ []string, a slog.Attr) slog.Attr {
	if IsSensitiveKey(a.Key) {
		return slog.String(a.Key, RedactedValue)
	}
	v := a.Value.Resolve()
	switch v.Kind() {
	case slog.KindString:
		if a.Key == "stack" {
			return slog.String(a.Key, RedactText(v.String()))
		}
		return slog.String(a.Key, RedactString(v.String()))
	case slog.KindGroup:
		attrs := v.Group()
		redacted := make([]slog.Attr, len(attrs))
		for i, ga := range attrs {
			redacted[i] = RedactAttr(nil, ga)
		}
		return slog.Attr{Key: a.Key, Value: slog.GroupValue(redacted...)}
	case slog.KindAny:
		switch val := v.Any().(type) {
		case error:
			return slog.String(a.Key, RedactString(val.Error()))
		case fmt.Stringer:
			return slog.String(a.Key, RedactString(val.String()))
		case http.Header:
			return slog.Any(a.Key, RedactHeaders(val))
		case map[string]any:
			return slog.Any(a.Key, RedactMap(val))
		case map[string]string:
			redacted := make(map[string]string, len(val))
			for k, mv := range val {
				if IsSensitiveKey(k) {
					redacted[k] = RedactedValue
				} else {
					redacted[k] = RedactString(mv)
				}
			}
			return slog.Any(a.Key, redacted)
		default:
			return slog.Attr{Key: a.Key, Value: v}
		}
	default:
		return slog.Attr{Key: a.Key, Value: v}
	}
}
