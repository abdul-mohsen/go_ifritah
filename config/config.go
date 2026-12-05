package config

import (
	"afrita/resources"
	"encoding/json"
	"fmt"
	"html/template"
	"log"
	"math"
	"os"
	"path/filepath"
	"reflect"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/joho/godotenv"
)

const (
	defaultAppVersion = "dev"
	defaultAppChannel = "dev"
)

// templateFuncs provides custom functions available in all templates.
var templateFuncs = template.FuncMap{
	"L":   resources.L,
	"LEN": resources.LEN,
	"add": func(a, b int) int { return a + b },
	"sub": func(a, b int) int { return a - b },
	"mul": func(a, b interface{}) float64 {
		return toFloat64(a) * toFloat64(b)
	},
	"safeURL": func(s string) template.URL {
		return template.URL(s)
	},
	"derefInt": func(p *int) int {
		if p == nil {
			return 0
		}
		return *p
	},
	"derefStr": func(p *string) string {
		if p == nil {
			return ""
		}
		return *p
	},
	"formatAddress": func(addr string) string {
		return strings.TrimSpace(addr)
	},
	// dict creates a map from key-value pairs for passing data to sub-templates.
	// Usage: {{ template "my-component" dict "Title" "Hello" "Count" 5 }}
	"dict": func(pairs ...interface{}) map[string]interface{} {
		m := make(map[string]interface{}, len(pairs)/2)
		for i := 0; i+1 < len(pairs); i += 2 {
			key, _ := pairs[i].(string)
			m[key] = pairs[i+1]
		}
		return m
	},
	"json": func(v interface{}) template.JS {
		b, _ := json.Marshal(v)
		return template.JS(b)
	},
	// hasError checks if a field has a validation error.
	// Usage: {{ if hasError .errors "phone" }}...{{ end }}
	"hasError": func(errors interface{}, field string) bool {
		if errors == nil {
			return false
		}
		if m, ok := errors.(map[string]string); ok {
			_, exists := m[field]
			return exists
		}
		return false
	},
	// fieldError returns the error message for a specific field.
	// Usage: {{ fieldError .errors "phone" }}
	"fieldError": func(errors interface{}, field string) string {
		if errors == nil {
			return ""
		}
		if m, ok := errors.(map[string]string); ok {
			return m[field]
		}
		return ""
	},
	// old returns the previously submitted value for re-populating fields.
	// Usage: value="{{ old .old "name" }}"
	"old": func(oldValues interface{}, field string) string {
		if oldValues == nil {
			return ""
		}
		if m, ok := oldValues.(map[string]string); ok {
			return m[field]
		}
		return ""
	},
	// formatSAR formats a number as SAR currency (e.g., "١٬٢٣٤٫٥٦ ر.س")
	"formatSAR": func(amount interface{}) string {
		v := toFloat64(amount)
		return formatSAR(v)
	},
	// formatMoney formats a float with 2 decimal places and comma separators
	"formatMoney": func(amount interface{}) string {
		v := toFloat64(amount)
		neg := ""
		if v < 0 {
			neg = "-"
			v = -v
		}
		whole := int64(v)
		frac := int64((v - float64(whole) + 0.005) * 100)
		// Insert comma separators
		s := fmt.Sprintf("%d", whole)
		n := len(s)
		if n > 3 {
			var parts []string
			for n > 3 {
				parts = append([]string{s[n-3:]}, parts...)
				n -= 3
			}
			parts = append([]string{s[:n]}, parts...)
			s = strings.Join(parts, ",")
		}
		return fmt.Sprintf("%s%s.%02d", neg, s, frac)
	},
	// divFloat divides two numbers (for template math)
	"divFloat": func(a, b interface{}) float64 {
		bv := toFloat64(b)
		if bv == 0 {
			return 0
		}
		return toFloat64(a) / bv
	},
	// mulFloat multiplies two numbers (for template math)
	"mulFloat": func(a, b interface{}) float64 {
		return toFloat64(a) * toFloat64(b)
	},
	// subFloat subtracts b from a (for template math)
	"subFloat": func(a, b interface{}) float64 {
		return toFloat64(a) - toFloat64(b)
	},
	// auditMeta extracts optional CreatedBy/UpdatedBy/UpdatedAt metadata from
	// any entity struct or map for reusable detail-page rendering.
	"auditMeta": extractAuditMeta,
}

// AuditMetaView holds normalized display metadata for the reusable detail-page
// "Created by / Last edited by" strip.
type AuditMetaView struct {
	CreatedBy        int
	UpdatedBy        int
	CreatedByName    string
	UpdatedByName    string
	CreatedByDisplay string
	UpdatedByDisplay string
	CreatedAt        string
	UpdatedAt        string
	HasMeta          bool
}

func extractAuditMeta(entity interface{}) AuditMetaView {
	var out AuditMetaView
	if entity == nil {
		return out
	}

	switch m := entity.(type) {
	case map[string]interface{}:
		out.CreatedBy = anyToPositiveInt(firstPresent(m, "CreatedBy", "created_by"))
		out.UpdatedBy = anyToPositiveInt(firstPresent(m, "UpdatedBy", "updated_by"))
		out.CreatedByName = anyToCleanString(firstPresent(m, "CreatedByName", "created_by_name"))
		out.UpdatedByName = anyToCleanString(firstPresent(m, "UpdatedByName", "updated_by_name"))
		out.CreatedAt = formatAuditTimestamp(anyToCleanString(firstPresent(m, "CreatedAt", "created_at")))
		out.UpdatedAt = formatAuditTimestamp(anyToCleanString(firstPresent(m, "UpdatedAt", "updated_at")))
	default:
		rv := reflect.ValueOf(entity)
		for rv.Kind() == reflect.Ptr {
			if rv.IsNil() {
				return out
			}
			rv = rv.Elem()
		}
		if rv.Kind() == reflect.Struct {
			out.CreatedBy = reflectFieldInt(rv, "CreatedBy")
			out.UpdatedBy = reflectFieldInt(rv, "UpdatedBy")
			out.CreatedByName = reflectFieldString(rv, "CreatedByName")
			out.UpdatedByName = reflectFieldString(rv, "UpdatedByName")
			out.CreatedAt = formatAuditTimestamp(reflectFieldString(rv, "CreatedAt"))
			out.UpdatedAt = formatAuditTimestamp(reflectFieldString(rv, "UpdatedAt"))
		}
	}

	if out.CreatedByName != "" {
		out.CreatedByDisplay = out.CreatedByName
	} else if out.CreatedBy > 0 {
		out.CreatedByDisplay = fmt.Sprintf("#%d", out.CreatedBy)
	}

	if out.UpdatedByName != "" {
		out.UpdatedByDisplay = out.UpdatedByName
	} else if out.UpdatedBy > 0 {
		out.UpdatedByDisplay = fmt.Sprintf("#%d", out.UpdatedBy)
	}

	out.HasMeta = out.CreatedByDisplay != "" || out.UpdatedByDisplay != "" || out.UpdatedAt != ""
	return out
}

func firstPresent(m map[string]interface{}, keys ...string) interface{} {
	for _, k := range keys {
		if v, ok := m[k]; ok && v != nil {
			return v
		}
	}
	return nil
}

func anyToPositiveInt(v interface{}) int {
	if v == nil {
		return 0
	}
	switch n := v.(type) {
	case int:
		if n > 0 {
			return n
		}
	case *int:
		if n != nil && *n > 0 {
			return *n
		}
	case int64:
		if n > 0 {
			return int(n)
		}
	case *int64:
		if n != nil && *n > 0 {
			return int(*n)
		}
	case float64:
		if n > 0 {
			return int(n)
		}
	case string:
		if parsed, err := strconv.Atoi(strings.TrimSpace(n)); err == nil && parsed > 0 {
			return parsed
		}
	case map[string]interface{}:
		if valid, ok := n["Valid"].(bool); ok && valid {
			if iv := anyToPositiveInt(n["Int64"]); iv > 0 {
				return iv
			}
			return anyToPositiveInt(n["Int32"])
		}
	}
	return 0
}

func anyToCleanString(v interface{}) string {
	if v == nil {
		return ""
	}
	switch s := v.(type) {
	case string:
		return strings.TrimSpace(s)
	case *string:
		if s != nil {
			return strings.TrimSpace(*s)
		}
	case time.Time:
		if !s.IsZero() {
			return s.Format(time.RFC3339)
		}
	case *time.Time:
		if s != nil && !s.IsZero() {
			return s.Format(time.RFC3339)
		}
	case map[string]interface{}:
		if valid, ok := s["Valid"].(bool); ok && valid {
			if str, ok := s["String"].(string); ok {
				return strings.TrimSpace(str)
			}
			if str, ok := s["Time"].(string); ok {
				return strings.TrimSpace(str)
			}
		}
	}
	return ""
}

func reflectFieldInt(rv reflect.Value, name string) int {
	f := rv.FieldByName(name)
	if !f.IsValid() || !f.CanInterface() {
		return 0
	}
	return anyToPositiveInt(f.Interface())
}

func reflectFieldString(rv reflect.Value, name string) string {
	f := rv.FieldByName(name)
	if !f.IsValid() || !f.CanInterface() {
		return ""
	}
	return anyToCleanString(f.Interface())
}

func formatAuditTimestamp(raw string) string {
	raw = strings.TrimSpace(raw)
	if raw == "" {
		return ""
	}
	for _, layout := range []string{time.RFC3339Nano, time.RFC3339} {
		if t, err := time.Parse(layout, raw); err == nil {
			return t.Format("2006-01-02 15:04")
		}
	}
	return raw
}

// toFloat64 converts any numeric type to float64 for template math operations.
func toFloat64(v interface{}) float64 {
	switch n := v.(type) {
	case float64:
		return n
	case float32:
		return float64(n)
	case int:
		return float64(n)
	case int64:
		return float64(n)
	case int32:
		return float64(n)
	default:
		return 0
	}
}

// formatSAR formats a float as Saudi Riyal currency with Arabic-Indic numerals
// and the SAR symbol. Examples: 1234.5 → "١٬٢٣٤٫٥٠ ر.س", 0 → "٠٫٠٠ ر.س"
func formatSAR(amount float64) string {
	amount = math.Round(amount*100) / 100
	negative := amount < 0
	if negative {
		amount = -amount
	}

	// Split into integer and decimal parts
	intPart := int64(amount)
	decPart := int64(math.Round((amount - float64(intPart)) * 100))

	// Format integer part with grouping (thousands separator)
	intStr := fmt.Sprintf("%d", intPart)
	// Add grouping separators (every 3 digits from right)
	if len(intStr) > 3 {
		var grouped []string
		for len(intStr) > 3 {
			grouped = append([]string{intStr[len(intStr)-3:]}, grouped...)
			intStr = intStr[:len(intStr)-3]
		}
		grouped = append([]string{intStr}, grouped...)
		intStr = strings.Join(grouped, ",")
	}
	result := fmt.Sprintf("%s.%02d", intStr, decPart)

	// Convert to Arabic-Indic numerals
	arabicDigits := []rune{'٠', '١', '٢', '٣', '٤', '٥', '٦', '٧', '٨', '٩'}
	var arabicResult strings.Builder
	for _, ch := range result {
		switch {
		case ch >= '0' && ch <= '9':
			arabicResult.WriteRune(arabicDigits[ch-'0'])
		case ch == ',':
			arabicResult.WriteRune('٬') // Arabic thousands separator
		case ch == '.':
			arabicResult.WriteRune('٫') // Arabic decimal separator
		default:
			arabicResult.WriteRune(ch)
		}
	}

	prefix := ""
	if negative {
		prefix = "-"
	}
	return prefix + arabicResult.String() + " ر.س"
}

// Global configuration variables
var (
	AppDomain      string
	AppPort        string
	BackendDomain  string
	AppVersion     string
	AppChannel     string
	AppCommit      string
	AppCommitShort string
	AppWorkflowRun string
	AppWorkflowURL string
	AppSource      string
	AppBuiltAt     string
	AppImageRef    string
	AppImageTag    string
	AppImageDigest string
	BaseDir        string // Project root directory (defaults to ".")
)

// Templates holds all pre-parsed templates keyed by name.
// Parsed once at startup — never re-read from disk on each request.
var Templates map[string]*template.Template

// Legacy aliases kept so dashboard.go compiles without changes.
var DashboardTemplate *template.Template
var DashboardTestTemplate *template.Template

// Session storage (in production, use Redis or database)
var (
	TokenStoreDir        string                       // Initialized in Initialize()
	SessionTokens        = make(map[string]string)    // sessionID -> accessToken
	SessionRefreshTokens = make(map[string]string)    // sessionID -> refreshToken
	SessionTokenExpiry   = make(map[string]time.Time) // sessionID -> expiryTime
	SessionUserRoles     = make(map[string]string)    // sessionID -> role (admin|manager|employee)
	SessionTokensMutex   sync.RWMutex
)

// Initialize loads configuration from environment and sets up the application
func Initialize() {
	// .env.local (gitignored, per-developer overrides) wins over .env.
	// godotenv.Load does not overwrite vars already set, so loading .env.local
	// first makes its values authoritative.
	_ = godotenv.Load(".env.local")
	_ = godotenv.Load() // .env file is optional

	BackendDomain = os.Getenv("BACKEND_URL")
	if BackendDomain == "" {
		BackendDomain = "https://dev.ifritah.com"
	}

	AppDomain = os.Getenv("APP_DOMAIN")
	if AppDomain == "" {
		AppDomain = "dev.ifritah.com"
	}

	AppPort = os.Getenv("PORT")
	if AppPort == "" {
		AppPort = "8000"
	}

	AppVersion = loadAppVersion()
	AppChannel = loadAppChannel()
	AppCommit = loadAppCommit()
	AppCommitShort = loadAppCommitShort()
	AppWorkflowRun = loadAppWorkflowRun()
	AppWorkflowURL = loadAppWorkflowURL()
	AppSource = loadAppSource()
	AppBuiltAt = loadAppBuiltAt()
	AppImageRef = loadAppImageRef()
	AppImageTag = loadAppImageTag()
	AppImageDigest = loadAppImageDigest()

	log.Printf("Frontend: %s | Backend: %s | Version: %s", AppDomain, BackendDomain, AppVersion)

	// Initialize token store directory under OS user config dir (not world-readable /tmp)
	TokenStoreDir = os.Getenv("AFRITA_TOKEN_DIR")
	if TokenStoreDir == "" {
		userConfigDir, err := os.UserConfigDir()
		if err != nil {
			userConfigDir = os.TempDir()
		}
		TokenStoreDir = filepath.Join(userConfigDir, "afrita", "tokens")
	}
	if err := os.MkdirAll(TokenStoreDir, 0700); err != nil {
		log.Printf("⚠️  Warning: Failed to create token store directory: %v", err)
	}

	log.Printf("🔐 Token storage initialized at: %s", TokenStoreDir)
}

func loadAppVersion() string {
	if version := firstNonEmptyEnv("APP_VERSION", "APP_BUILD_VERSION"); version != "" {
		if version != defaultAppVersion {
			return version
		}
	}

	versionBytes, err := os.ReadFile("VERSION")
	if err == nil {
		if version := strings.TrimSpace(string(versionBytes)); version != "" {
			return version
		}
	}

	return defaultAppVersion
}

func loadAppChannel() string {
	if channel := firstNonEmptyEnv("APP_IMAGE_CHANNEL", "APP_CHANNEL", "APP_BUILD_CHANNEL"); channel != "" {
		return channel
	}

	return defaultAppChannel
}

func loadAppCommit() string {
	if commit := firstNonEmptyEnv("APP_IMAGE_COMMIT", "APP_COMMIT"); commit != "" {
		return commit
	}

	return "unknown"
}

func loadAppCommitShort() string {
	if commit := firstNonEmptyEnv("APP_IMAGE_COMMIT_SHORT", "APP_COMMIT_SHORT", "APP_BUILD_COMMIT_SHORT"); commit != "" {
		return commit
	}
	return shortCommit(loadAppCommit())
}

func loadAppWorkflowRun() string {
	return workflowRunID(firstNonEmptyEnv(
		"APP_WORKFLOW_RUN_ID",
		"APP_BUILD_WORKFLOW_RUN_ID",
		"APP_WORKFLOW_RUN",
		"APP_BUILD_WORKFLOW_RUN",
	))
}

func loadAppWorkflowURL() string {
	if workflowURL := firstNonEmptyEnv("APP_WORKFLOW_RUN_URL", "APP_BUILD_WORKFLOW_URL", "APP_WORKFLOW_URL"); workflowURL != "" {
		return workflowURL
	}

	for _, name := range []string{"APP_WORKFLOW_RUN", "APP_BUILD_WORKFLOW_RUN"} {
		if workflowURL := strings.TrimSpace(os.Getenv(name)); isWorkflowRunURL(workflowURL) {
			return workflowURL
		}
	}

	return ""
}

func loadAppSource() string {
	return strings.TrimSpace(os.Getenv("APP_SOURCE"))
}

func loadAppBuiltAt() string {
	return firstNonEmptyEnv("APP_BUILT_AT", "APP_CREATED", "APP_BUILD_AT")
}

func loadAppImageRef() string {
	return strings.TrimSpace(os.Getenv("APP_IMAGE_REF"))
}

func loadAppImageTag() string {
	if imageTag := firstNonEmptyEnv("APP_IMAGE_TAG", "APP_DOCKER_TAG"); imageTag != "" {
		return imageTag
	}

	imageRef := loadAppImageRef()
	lastSlash := strings.LastIndex(imageRef, "/")
	lastColon := strings.LastIndex(imageRef, ":")
	if lastColon > lastSlash {
		return imageRef[lastColon+1:]
	}

	return ""
}

func loadAppImageDigest() string {
	return strings.TrimSpace(os.Getenv("APP_IMAGE_DIGEST"))
}

func firstNonEmptyEnv(names ...string) string {
	for _, name := range names {
		if value := strings.TrimSpace(os.Getenv(name)); value != "" {
			return value
		}
	}
	return ""
}

func shortCommit(commit string) string {
	if len(commit) > 7 {
		return commit[:7]
	}
	return commit
}

func workflowRunID(workflowRun string) string {
	workflowRun = strings.TrimSpace(workflowRun)
	const marker = "/actions/runs/"
	markerIndex := strings.Index(workflowRun, marker)
	if markerIndex < 0 {
		return workflowRun
	}

	remainder := workflowRun[markerIndex+len(marker):]
	end := len(remainder)
	for i, r := range remainder {
		if r < '0' || r > '9' {
			end = i
			break
		}
	}
	if end == 0 {
		return workflowRun
	}
	return remainder[:end]
}

func isWorkflowRunURL(workflowRun string) bool {
	return strings.Contains(workflowRun, "://") && strings.Contains(workflowRun, "/actions/runs/")
}

// LoadTemplates pre-parses every template at startup into the Templates map.
// Each page that uses the base layout is parsed as base.html + page.html.
// Standalone pages (login, register, etc.) are parsed individually.
// Partials are parsed individually for HTMX fragment responses.
func LoadTemplates() {
	Templates = make(map[string]*template.Template)

	if BaseDir == "" {
		BaseDir = "."
	}

	base := filepath.Join(BaseDir, "templates/layouts/base.html")

	// ── Pages with base layout ─────────────────────────────────────
	layoutPages := map[string]string{
		"dashboard":             filepath.Join(BaseDir, "templates/dashboard.html"),
		"invoices":              filepath.Join(BaseDir, "templates/invoices.html"),
		"add-invoice":           filepath.Join(BaseDir, "templates/add-invoice.html"),
		"add-credit-note":       filepath.Join(BaseDir, "templates/add-credit-note.html"),
		"invoice-detail":        filepath.Join(BaseDir, "templates/invoice-detail.html"),
		"edit-invoice":          filepath.Join(BaseDir, "templates/edit-invoice.html"),
		"credit-invoice-detail": filepath.Join(BaseDir, "templates/credit-invoice-detail.html"),
		"products":              filepath.Join(BaseDir, "templates/products.html"),
		"add-product":           filepath.Join(BaseDir, "templates/add-product.html"),
		"product-detail":        filepath.Join(BaseDir, "templates/product-detail.html"),
		"edit-product":          filepath.Join(BaseDir, "templates/edit-product.html"),
		"clients":               filepath.Join(BaseDir, "templates/clients.html"),
		"add-client":            filepath.Join(BaseDir, "templates/add-client.html"),
		"client-detail":         filepath.Join(BaseDir, "templates/client-detail.html"),
		"edit-client":           filepath.Join(BaseDir, "templates/edit-client.html"),
		"orders":                filepath.Join(BaseDir, "templates/orders.html"),
		"add-order":             filepath.Join(BaseDir, "templates/add-order.html"),
		"order-detail":          filepath.Join(BaseDir, "templates/order-detail.html"),
		"edit-order":            filepath.Join(BaseDir, "templates/edit-order.html"),
		"branches":              filepath.Join(BaseDir, "templates/branches.html"),
		"add-branch":            filepath.Join(BaseDir, "templates/add-branch.html"),
		"branch-detail":         filepath.Join(BaseDir, "templates/branch-detail.html"),
		"edit-branch":           filepath.Join(BaseDir, "templates/edit-branch.html"),
		"stores":                filepath.Join(BaseDir, "templates/stores.html"),
		"add-store":             filepath.Join(BaseDir, "templates/add-store.html"),
		"store-detail":          filepath.Join(BaseDir, "templates/store-detail.html"),
		"edit-store":            filepath.Join(BaseDir, "templates/edit-store.html"),
		"suppliers":             filepath.Join(BaseDir, "templates/suppliers.html"),
		"add-supplier":          filepath.Join(BaseDir, "templates/add-supplier.html"),
		"supplier-detail":       filepath.Join(BaseDir, "templates/supplier-detail.html"),
		"edit-supplier":         filepath.Join(BaseDir, "templates/edit-supplier.html"),
		"supplier-report":       filepath.Join(BaseDir, "templates/supplier-report.html"),
		"supplier-statement":    filepath.Join(BaseDir, "templates/supplier-statement.html"),
		"purchase-bills":        filepath.Join(BaseDir, "templates/purchase-bills.html"),
		"bill-import":           filepath.Join(BaseDir, "templates/bill-import.html"),
		"add-purchase-bill":     filepath.Join(BaseDir, "templates/add-purchase-bill.html"),
		"purchase-bill-detail":  filepath.Join(BaseDir, "templates/purchase-bill-detail.html"),
		"edit-purchase-bill":    filepath.Join(BaseDir, "templates/edit-purchase-bill.html"),
		"settings":              filepath.Join(BaseDir, "templates/settings.html"),
		"parts-search":          filepath.Join(BaseDir, "templates/parts-search.html"),
		"cars-search":           filepath.Join(BaseDir, "templates/cars-search.html"),
		"import-bills":          filepath.Join(BaseDir, "templates/import-bills.html"),
		"cash-vouchers":         filepath.Join(BaseDir, "templates/cash-vouchers.html"),
		"add-cash-voucher":      filepath.Join(BaseDir, "templates/add-cash-voucher.html"),
		"cash-voucher-detail":   filepath.Join(BaseDir, "templates/cash-voucher-detail.html"),
		"edit-cash-voucher":     filepath.Join(BaseDir, "templates/edit-cash-voucher.html"),
		"stock-adjustments":     filepath.Join(BaseDir, "templates/stock-adjustments.html"),
		"notifications":         filepath.Join(BaseDir, "templates/notifications.html"),
		"zatca-monitor":         filepath.Join(BaseDir, "templates/zatca-monitor.html"),
		"audit-logs":            filepath.Join(BaseDir, "templates/audit-logs.html"),
	}

	for name, page := range layoutPages {
		// Include base layout + shared component partials + page template
		files := []string{base, page}
		componentGlob := filepath.Join(BaseDir, "templates/components/*.html")
		if components, err := filepath.Glob(componentGlob); err == nil {
			files = append(files, components...)
		}
		t, err := template.New("").Funcs(templateFuncs).ParseFiles(files...)
		if err != nil {
			log.Printf("⚠️  Template parse error (%s): %v", name, err)
			continue
		}
		Templates[name] = t
	}

	// ── Standalone pages (no base layout) ──────────────────────────
	standalonePages := map[string]string{
		"login":           filepath.Join(BaseDir, "templates/login.html"),
		"register":        filepath.Join(BaseDir, "templates/register.html"),
		"forgot-password": filepath.Join(BaseDir, "templates/forgot-password.html"),
		"invoice-preview": filepath.Join(BaseDir, "templates/invoice-preview.html"),
		"invoice-print":   filepath.Join(BaseDir, "templates/invoice-print.html"),
		"error-page":      filepath.Join(BaseDir, "templates/error-page.html"),
	}

	for name, page := range standalonePages {
		files := []string{page}
		componentGlob := filepath.Join(BaseDir, "templates/components/*.html")
		if components, err := filepath.Glob(componentGlob); err == nil {
			files = append(files, components...)
		}
		t, err := template.New("").Funcs(templateFuncs).ParseFiles(files...)
		if err != nil {
			log.Printf("⚠️  Template parse error (%s): %v", name, err)
			continue
		}
		Templates[name] = t
	}

	// ── Partials (HTMX fragments) ─────────────────────────────────
	partials := map[string]string{
		"vin-result":      filepath.Join(BaseDir, "templates/partials/vin-result.html"),
		"parts-results":   filepath.Join(BaseDir, "templates/partials/parts-results.html"),
		"cars-results":    filepath.Join(BaseDir, "templates/partials/cars-results.html"),
		"stock-movements": filepath.Join(BaseDir, "templates/partials/stock-movements.html"),
	}

	for name, page := range partials {
		t, err := template.New("").Funcs(templateFuncs).ParseFiles(page)
		if err != nil {
			log.Printf("⚠️  Template parse error (%s): %v", name, err)
			continue
		}
		Templates[name] = t
	}

	// Legacy aliases for dashboard handler
	DashboardTemplate = Templates["dashboard"]
	DashboardTestTemplate = Templates["dashboard"]

	log.Printf("✅ Loaded %d templates (cached at startup)", len(Templates))
}
