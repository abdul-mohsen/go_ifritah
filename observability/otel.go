package observability

import (
	"context"
	"errors"
	"io"
	"log/slog"
	"net/url"
	"os"
	"strconv"
	"strings"
	"time"

	"go.opentelemetry.io/otel"
	"go.opentelemetry.io/otel/attribute"
	"go.opentelemetry.io/otel/codes"
	"go.opentelemetry.io/otel/exporters/otlp/otlptrace/otlptracehttp"
	"go.opentelemetry.io/otel/propagation"
	"go.opentelemetry.io/otel/sdk/resource"
	sdktrace "go.opentelemetry.io/otel/sdk/trace"
	semconv "go.opentelemetry.io/otel/semconv/v1.26.0"
	"go.opentelemetry.io/otel/trace"
	"go.opentelemetry.io/otel/trace/noop"
)

const (
	// DefaultServiceName is used when OTEL_SERVICE_NAME is unset.
	DefaultServiceName = "ifritah-frontend"

	// RequestIDHeader is the HTTP correlation header propagated to the backend.
	RequestIDHeader = "X-Request-ID"

	defaultOTLPTimeout     = 5 * time.Second
	defaultShutdownTimeout = 5 * time.Second
	defaultBatchTimeout    = 5 * time.Second
)

type (
	ctxKeyRequestID struct{}
	ctxKeyTenantID  struct{}
	ctxKeyUserID    struct{}
	ctxKeyUserRole  struct{}
)

// Init initializes structured JSON logging (to os.Stdout), registers the W3C
// TraceContext + Baggage propagator, and configures an OpenTelemetry
// TracerProvider.
//
// When neither OTEL_EXPORTER_OTLP_TRACES_ENDPOINT nor OTEL_EXPORTER_OTLP_ENDPOINT
// is configured (or when tracing is explicitly disabled), Init installs a clean
// no-op TracerProvider while keeping the W3C propagator active so incoming
// traceparent headers are still extracted and propagated downstream.
//
// Init is fail-open: collector or exporter configuration errors are logged as
// warnings and fall back to a no-op TracerProvider instead of blocking startup.
func Init(ctx context.Context) (func(context.Context) error, error) {
	serviceName := ServiceName()
	tenantID := TenantID()
	level := os.Getenv("LOG_LEVEL")

	logger := NewLogger(os.Stdout, level, serviceName, tenantID)
	slog.SetDefault(logger)

	otel.SetTextMapPropagator(propagatorFromEnv())
	otel.SetErrorHandler(otel.ErrorHandlerFunc(func(err error) {
		if err != nil {
			slog.Warn("otel internal error", "error", RedactString(err.Error()))
		}
	}))

	noopShutdown := func(context.Context) error { return nil }

	if !tracingEnabled() {
		otel.SetTracerProvider(noop.NewTracerProvider())
		slog.Info("observability initialized",
			"otel_tracing_enabled", false,
			"log_level", parseLogLevel(level).String(),
		)
		return noopShutdown, nil
	}

	if ctx == nil {
		ctx = context.Background()
	}

	expOpts := []otlptracehttp.Option{}
	if strings.TrimSpace(os.Getenv("OTEL_EXPORTER_OTLP_TIMEOUT")) == "" &&
		strings.TrimSpace(os.Getenv("OTEL_EXPORTER_OTLP_TRACES_TIMEOUT")) == "" {
		expOpts = append(expOpts, otlptracehttp.WithTimeout(defaultOTLPTimeout))
	}

	exporter, err := otlptracehttp.New(ctx, expOpts...)
	if err != nil {
		slog.Warn("otel exporter initialization failed; falling back to noop tracer",
			"error", RedactString(err.Error()),
		)
		otel.SetTracerProvider(noop.NewTracerProvider())
		return noopShutdown, nil
	}

	res := buildResource(ctx, serviceName, tenantID)
	batchOpts := batcherOptionsFromEnv()
	tp := sdktrace.NewTracerProvider(
		sdktrace.WithResource(res),
		sdktrace.WithSampler(samplerFromEnv()),
		sdktrace.WithBatcher(exporter, batchOpts...),
	)
	otel.SetTracerProvider(tp)

	slog.Info("observability initialized",
		"otel_tracing_enabled", true,
		"log_level", parseLogLevel(level).String(),
	)

	shutdown := func(shutdownCtx context.Context) error {
		if shutdownCtx == nil {
			var cancel context.CancelFunc
			shutdownCtx, cancel = context.WithTimeout(context.Background(), defaultShutdownTimeout)
			defer cancel()
		} else if _, hasDeadline := shutdownCtx.Deadline(); !hasDeadline {
			var cancel context.CancelFunc
			shutdownCtx, cancel = context.WithTimeout(shutdownCtx, defaultShutdownTimeout)
			defer cancel()
		}
		return tp.Shutdown(shutdownCtx)
	}

	return shutdown, nil
}

// ServiceName returns the configured OpenTelemetry service name, defaulting to
// DefaultServiceName ("ifritah-frontend").
func ServiceName() string {
	return resolveServiceName()
}

// TenantID returns the resolved tenant identifier from OTEL_RESOURCE_ATTRIBUTES
// ("tenant.id"), falling back to TENANT_ID or TENANT_NAME.
func TenantID() string {
	return resolveTenantID()
}

// WithRequestID attaches the correlation request ID to ctx.
func WithRequestID(ctx context.Context, requestID string) context.Context {
	if ctx == nil {
		ctx = context.Background()
	}
	return context.WithValue(ctx, ctxKeyRequestID{}, strings.TrimSpace(requestID))
}

// RequestIDFromContext returns the correlation request ID stored in ctx, or "".
func RequestIDFromContext(ctx context.Context) string {
	if ctx == nil {
		return ""
	}
	v, _ := ctx.Value(ctxKeyRequestID{}).(string)
	return v
}

// WithTenantID overrides the tenant ID on ctx.
func WithTenantID(ctx context.Context, tenantID string) context.Context {
	if ctx == nil {
		ctx = context.Background()
	}
	return context.WithValue(ctx, ctxKeyTenantID{}, strings.TrimSpace(tenantID))
}

// TenantIDFromContext returns the tenant ID from ctx, falling back to TenantID().
func TenantIDFromContext(ctx context.Context) string {
	if ctx != nil {
		if v, ok := ctx.Value(ctxKeyTenantID{}).(string); ok && v != "" {
			return v
		}
	}
	return TenantID()
}

// WithActor attaches non-secret authenticated actor metadata to ctx.
func WithActor(ctx context.Context, userID, userRole string) context.Context {
	if ctx == nil {
		ctx = context.Background()
	}
	ctx = context.WithValue(ctx, ctxKeyUserID{}, strings.TrimSpace(userID))
	ctx = context.WithValue(ctx, ctxKeyUserRole{}, strings.TrimSpace(userRole))
	return ctx
}

// UserIDFromContext returns the authenticated user identifier from ctx, or "".
func UserIDFromContext(ctx context.Context) string {
	if ctx == nil {
		return ""
	}
	v, _ := ctx.Value(ctxKeyUserID{}).(string)
	return v
}

// UserRoleFromContext returns the authenticated user role from ctx, or "".
func UserRoleFromContext(ctx context.Context) string {
	if ctx == nil {
		return ""
	}
	v, _ := ctx.Value(ctxKeyUserRole{}).(string)
	return v
}

// TraceIDFromContext extracts the 32-char hex W3C trace ID from ctx, or "".
func TraceIDFromContext(ctx context.Context) string {
	if ctx == nil {
		return ""
	}
	sc := trace.SpanContextFromContext(ctx)
	if !sc.HasTraceID() {
		return ""
	}
	return sc.TraceID().String()
}

// SpanIDFromContext extracts the 16-char hex W3C span ID from ctx, or "".
func SpanIDFromContext(ctx context.Context) string {
	if ctx == nil {
		return ""
	}
	sc := trace.SpanContextFromContext(ctx)
	if !sc.HasSpanID() {
		return ""
	}
	return sc.SpanID().String()
}

// EnrichSpan attaches low-cardinality request and actor metadata to the active
// span in ctx. Sensitive values are never attached.
func EnrichSpan(ctx context.Context, tenantID, userID, userRole, route string) {
	if ctx == nil {
		return
	}
	span := trace.SpanFromContext(ctx)
	if span == nil || !span.IsRecording() {
		return
	}
	attrs := make([]attribute.KeyValue, 0, 5)
	if t := strings.TrimSpace(tenantID); t != "" {
		attrs = append(attrs, attribute.String("tenant.id", RedactString(t)))
	}
	if u := strings.TrimSpace(userID); u != "" {
		attrs = append(attrs, attribute.String("enduser.id", RedactString(u)))
	}
	if r := strings.TrimSpace(userRole); r != "" {
		attrs = append(attrs, attribute.String("user.role", RedactString(r)))
	}
	if rt := strings.TrimSpace(route); rt != "" {
		attrs = append(attrs, attribute.String("http.route", RedactString(rt)))
	}
	if reqID := RequestIDFromContext(ctx); reqID != "" {
		attrs = append(attrs, attribute.String("request.id", RedactString(reqID)))
	}
	if len(attrs) > 0 {
		span.SetAttributes(attrs...)
	}
}

// RecordSpanError records a redacted error and optional upstream HTTP status on
// the active span in ctx.
func RecordSpanError(ctx context.Context, err error, upstreamStatus int) {
	if ctx == nil {
		return
	}
	span := trace.SpanFromContext(ctx)
	if span == nil || !span.IsRecording() {
		return
	}
	if upstreamStatus > 0 {
		span.SetAttributes(attribute.Int("upstream.status", upstreamStatus))
	}
	if err != nil {
		safeMsg := RedactString(err.Error())
		span.RecordError(errors.New(safeMsg))
		span.SetStatus(codes.Error, safeMsg)
	} else if upstreamStatus >= 500 {
		span.SetStatus(codes.Error, "upstream status "+strconv.Itoa(upstreamStatus))
	}
}

// GlobalPropagator returns a TextMapPropagator that dynamically delegates to
// otel.GetTextMapPropagator() on every call. Pass this to otelhttp.NewTransport
// when constructing package-level HTTP clients so they automatically pick up
// propagators registered later by Init(ctx) or tests.
func GlobalPropagator() propagation.TextMapPropagator {
	return dynamicGlobalPropagator{}
}

type dynamicGlobalPropagator struct{}

func (dynamicGlobalPropagator) Inject(ctx context.Context, carrier propagation.TextMapCarrier) {
	otel.GetTextMapPropagator().Inject(ctx, carrier)
}

func (dynamicGlobalPropagator) Extract(ctx context.Context, carrier propagation.TextMapCarrier) context.Context {
	return otel.GetTextMapPropagator().Extract(ctx, carrier)
}

func (dynamicGlobalPropagator) Fields() []string {
	return otel.GetTextMapPropagator().Fields()
}

// NewLogger creates a structured JSON slog.Logger writing to w with automatic
// secret redaction and context correlation fields (service, tenant_id,
// request_id, trace_id, span_id, user_id, user_role) without duplicating keys.
func NewLogger(w io.Writer, levelStr, service, defaultTenantID string) *slog.Logger {
	if w == nil {
		w = os.Stdout
	}
	if strings.TrimSpace(service) == "" {
		service = DefaultServiceName
	}
	base := slog.NewJSONHandler(w, &slog.HandlerOptions{
		Level:       parseLogLevel(levelStr),
		ReplaceAttr: RedactAttr,
	})
	return slog.New(&contextJSONHandler{
		next:     base,
		service:  service,
		tenantID: strings.TrimSpace(defaultTenantID),
	})
}

// contextJSONHandler injects standard correlation attributes from ctx without
// emitting duplicate JSON keys if the caller already passed them explicitly.
type contextJSONHandler struct {
	next     slog.Handler
	service  string
	tenantID string
	preKeys  map[string]struct{}
}

func (h *contextJSONHandler) Enabled(ctx context.Context, level slog.Level) bool {
	return h.next.Enabled(ctx, level)
}

func (h *contextJSONHandler) Handle(ctx context.Context, r slog.Record) error {
	seen := make(map[string]struct{}, len(h.preKeys)+r.NumAttrs()+7)
	for k := range h.preKeys {
		seen[k] = struct{}{}
	}
	r.Attrs(func(a slog.Attr) bool {
		seen[a.Key] = struct{}{}
		return true
	})

	cloned := r.Clone()
	addIfMissing := func(key, val string, emitEmpty bool) {
		if _, exists := seen[key]; exists {
			return
		}
		if val == "" && !emitEmpty {
			return
		}
		cloned.AddAttrs(slog.String(key, val))
		seen[key] = struct{}{}
	}

	addIfMissing("service", h.service, true)

	tenant := TenantIDFromContext(ctx)
	if tenant == "" {
		tenant = h.tenantID
	}
	addIfMissing("tenant_id", tenant, false)
	addIfMissing("request_id", RequestIDFromContext(ctx), false)
	addIfMissing("trace_id", TraceIDFromContext(ctx), false)
	addIfMissing("span_id", SpanIDFromContext(ctx), false)
	addIfMissing("user_id", UserIDFromContext(ctx), false)
	addIfMissing("user_role", UserRoleFromContext(ctx), false)

	return h.next.Handle(ctx, cloned)
}

func (h *contextJSONHandler) WithAttrs(attrs []slog.Attr) slog.Handler {
	pre := make(map[string]struct{}, len(h.preKeys)+len(attrs))
	for k := range h.preKeys {
		pre[k] = struct{}{}
	}
	for _, a := range attrs {
		pre[a.Key] = struct{}{}
	}
	return &contextJSONHandler{
		next:     h.next.WithAttrs(attrs),
		service:  h.service,
		tenantID: h.tenantID,
		preKeys:  pre,
	}
}

func (h *contextJSONHandler) WithGroup(name string) slog.Handler {
	return &contextJSONHandler{
		next:     h.next.WithGroup(name),
		service:  h.service,
		tenantID: h.tenantID,
		preKeys:  h.preKeys,
	}
}

func resolveServiceName() string {
	if s := strings.TrimSpace(os.Getenv("OTEL_SERVICE_NAME")); s != "" {
		return s
	}
	return DefaultServiceName
}

func resolveTenantID() string {
	attrs := parseResourceAttributes(os.Getenv("OTEL_RESOURCE_ATTRIBUTES"))
	if t := strings.TrimSpace(attrs["tenant.id"]); t != "" {
		return t
	}
	if t := strings.TrimSpace(os.Getenv("TENANT_ID")); t != "" {
		return t
	}
	if t := strings.TrimSpace(os.Getenv("TENANT_NAME")); t != "" {
		return t
	}
	return ""
}

func parseResourceAttributes(raw string) map[string]string {
	out := make(map[string]string)
	if strings.TrimSpace(raw) == "" {
		return out
	}
	for _, pair := range strings.Split(raw, ",") {
		pair = strings.TrimSpace(pair)
		if pair == "" {
			continue
		}
		k, v, ok := strings.Cut(pair, "=")
		if !ok {
			continue
		}
		k = strings.TrimSpace(k)
		v = strings.TrimSpace(v)
		if unescaped, err := url.QueryUnescape(v); err == nil {
			v = unescaped
		}
		if k != "" {
			out[k] = v
		}
	}
	return out
}

func parseLogLevel(raw string) slog.Level {
	switch strings.ToLower(strings.TrimSpace(raw)) {
	case "debug":
		return slog.LevelDebug
	case "warn", "warning":
		return slog.LevelWarn
	case "error":
		return slog.LevelError
	default:
		return slog.LevelInfo
	}
}

func tracingEnabled() bool {
	if strings.EqualFold(strings.TrimSpace(os.Getenv("OTEL_SDK_DISABLED")), "true") {
		return false
	}
	if strings.EqualFold(strings.TrimSpace(os.Getenv("OTEL_TRACES_EXPORTER")), "none") {
		return false
	}
	return strings.TrimSpace(os.Getenv("OTEL_EXPORTER_OTLP_TRACES_ENDPOINT")) != "" ||
		strings.TrimSpace(os.Getenv("OTEL_EXPORTER_OTLP_ENDPOINT")) != ""
}

func propagatorFromEnv() propagation.TextMapPropagator {
	raw := strings.TrimSpace(os.Getenv("OTEL_PROPAGATORS"))
	if raw == "" {
		return propagation.NewCompositeTextMapPropagator(
			propagation.TraceContext{},
			propagation.Baggage{},
		)
	}

	var props []propagation.TextMapPropagator
	seen := make(map[string]struct{})
	for _, item := range strings.Split(raw, ",") {
		name := strings.ToLower(strings.TrimSpace(item))
		if _, dup := seen[name]; dup {
			continue
		}
		seen[name] = struct{}{}
		switch name {
		case "tracecontext":
			props = append(props, propagation.TraceContext{})
		case "baggage":
			props = append(props, propagation.Baggage{})
		}
	}
	if len(props) == 0 {
		return propagation.NewCompositeTextMapPropagator(
			propagation.TraceContext{},
			propagation.Baggage{},
		)
	}
	return propagation.NewCompositeTextMapPropagator(props...)
}

func samplerFromEnv() sdktrace.Sampler {
	name := strings.ToLower(strings.TrimSpace(os.Getenv("OTEL_TRACES_SAMPLER")))
	arg := strings.TrimSpace(os.Getenv("OTEL_TRACES_SAMPLER_ARG"))

	parseRatio := func() float64 {
		if arg == "" {
			return 1.0
		}
		r, err := strconv.ParseFloat(arg, 64)
		if err != nil || r < 0 || r > 1 {
			return 1.0
		}
		return r
	}

	switch name {
	case "always_on":
		return sdktrace.AlwaysSample()
	case "always_off":
		return sdktrace.NeverSample()
	case "traceidratio":
		return sdktrace.TraceIDRatioBased(parseRatio())
	case "parentbased_always_off":
		return sdktrace.ParentBased(sdktrace.NeverSample())
	case "parentbased_traceidratio":
		return sdktrace.ParentBased(sdktrace.TraceIDRatioBased(parseRatio()))
	default:
		return sdktrace.ParentBased(sdktrace.AlwaysSample())
	}
}

func batcherOptionsFromEnv() []sdktrace.BatchSpanProcessorOption {
	var opts []sdktrace.BatchSpanProcessorOption
	if strings.TrimSpace(os.Getenv("OTEL_BSP_EXPORT_TIMEOUT")) == "" {
		opts = append(opts, sdktrace.WithExportTimeout(defaultOTLPTimeout))
	}
	if strings.TrimSpace(os.Getenv("OTEL_BSP_SCHEDULE_DELAY")) == "" {
		opts = append(opts, sdktrace.WithBatchTimeout(defaultBatchTimeout))
	}
	return opts
}

func buildResource(ctx context.Context, serviceName, tenantID string) *resource.Resource {
	envAttrs := parseResourceAttributes(os.Getenv("OTEL_RESOURCE_ATTRIBUTES"))
	extra := []attribute.KeyValue{
		semconv.ServiceName(serviceName),
	}
	if tenantID != "" && strings.TrimSpace(envAttrs["tenant.id"]) == "" {
		extra = append(extra, attribute.String("tenant.id", tenantID))
	}
	if envName := strings.TrimSpace(envAttrs["deployment.environment"]); envName == "" {
		if ch := strings.TrimSpace(os.Getenv("APP_CHANNEL")); ch != "" {
			extra = append(extra, attribute.String("deployment.environment", ch))
		}
	}

	// Intentionally avoid resource.WithHostID() to stay unaffected by
	// BSD/Darwin PATH-resolution advisories in otel/sdk v1.29.0.
	res, err := resource.New(ctx,
		resource.WithAttributes(extra...),
		resource.WithFromEnv(),
		resource.WithTelemetrySDK(),
	)
	if err != nil {
		return resource.NewWithAttributes(semconv.SchemaURL, extra...)
	}
	return res
}
