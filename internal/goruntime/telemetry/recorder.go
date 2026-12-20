// Package telemetry implements W3C trace propagation, async OTLP/HTTP JSON span export, and privacy-safe audit logging.
package telemetry

import (
	"context"
	"crypto/rand"
	"encoding/hex"
	"fmt"
	"io"
	"log/slog"
	"net/http"
	"os"
	"strings"
	"sync"
	"time"

	"harnest.dev/harnest/internal/agentir"
	"harnest.dev/harnest/internal/goruntime/contract"
	features "harnest.dev/harnest/internal/nativefeatures"
)

type traceCtxKey struct{}

// traceState holds the active W3C trace, parent span ID, and sampling decision carried in context.
type traceState struct {
	traceID string
	spanID  string
	sampled bool
}

// Config configures a telemetry Recorder's OTLP trace/log export targets, headers, sampling, logging, batching, and custom exporters.
type Config struct {
	ServiceName   string
	Enabled       bool
	Endpoint      string
	Headers       map[string]string
	LogsEndpoint  string
	LogsHeaders   map[string]string
	HTTPClient    *http.Client
	AuditLogger   *slog.Logger
	ConsoleWriter io.Writer
	Sampler       *TraceSampler
	LogLevel      *slog.Level
	LogConsole    *bool
	QueueSize     int
	BatchSize     int
	FlushInterval time.Duration
	Exporters     []contract.SpanExporter
	LogExporters  []LogExporter
}

// exportedSpan captures immutable span fields serialized to OTLP/HTTP JSON.
type exportedSpan struct {
	traceID    string
	spanID     string
	parentID   string
	name       string
	sampled    bool
	startNanos int64
	endNanos   int64
	attrs      map[string]any
	errMsg     string
}

// Recorder implements contract.TelemetryRecorder with batched async OTLP/HTTP trace & log export, sampling, custom exporters, and safe audit logs.
type Recorder struct {
	serviceName   string
	endpoint      string
	headers       map[string]string
	logsEndpoint  string
	logsHeaders   map[string]string
	httpClient    *http.Client
	auditLogger   *slog.Logger
	consoleLogger *slog.Logger
	sampler       TraceSampler
	minLogLevel   slog.Level
	batchSize     int
	flushInterval time.Duration
	queue         chan exportedSpan
	logQueue      chan LogRecord
	exporters     []contract.SpanExporter
	logExporters  []LogExporter
	wg            sync.WaitGroup
	mu            sync.RWMutex
	closed        bool
}

// NewFromIR builds a Recorder from TelemetryRuntimeSpec layered with standard OTEL_* and HARNEST_OTEL_ENABLED env vars.
func NewFromIR(spec agentir.TelemetryRuntimeSpec, serviceName string) *Recorder {
	env := resolveEnvTelemetry()
	// Disable export completely when OTEL_SDK_DISABLED or HARNEST_OTEL_ENABLED=off is set.
	if env.disabled {
		return NewRecorder(Config{ServiceName: firstNonEmptyEnv(env.serviceName, serviceName), Enabled: false})
	}
	endpoint := ""
	// Only resolve the IR endpoint env var when telemetry export is enabled in IR.
	if spec.Enabled && spec.EndpointEnv != nil && strings.TrimSpace(*spec.EndpointEnv) != "" {
		endpoint = strings.TrimSpace(os.Getenv(strings.TrimSpace(*spec.EndpointEnv)))
	}
	endpoint = firstNonEmptyEnv(endpoint, env.tracesEndpoint)
	enabled := (spec.Enabled || env.enabled) && (endpoint != "" || env.logsEndpoint != "")
	sampler := env.sampler
	logLevel := env.logLevel
	logConsole := env.logConsole
	return NewRecorder(Config{
		ServiceName:  firstNonEmptyEnv(serviceName, env.serviceName),
		Enabled:      enabled,
		Endpoint:     endpoint,
		Headers:      env.tracesHeaders,
		LogsEndpoint: env.logsEndpoint,
		LogsHeaders:  env.logsHeaders,
		Sampler:      &sampler,
		LogLevel:     &logLevel,
		LogConsole:   &logConsole,
	})
}

// NewRecorder creates a Recorder; when disabled or lacking endpoints, OTLP export acts as a no-op while custom exporters still run.
func NewRecorder(cfg Config) *Recorder {
	env := resolveEnvTelemetry()
	service := firstNonEmptyEnv(cfg.ServiceName, env.serviceName)
	if service == "" {
		service = "harnest-agent"
	}
	sampler, minLevel, consoleEnabled := resolveRecorderPolicies(cfg, env)
	auditLogger, consoleLogger := buildRecorderLoggers(cfg, minLevel, consoleEnabled)
	client := cfg.HTTPClient
	if client == nil {
		client = &http.Client{Timeout: 5 * time.Second}
	}
	batchSize := cfg.BatchSize
	if batchSize <= 0 {
		batchSize = 32
	}
	flushInterval := cfg.FlushInterval
	if flushInterval <= 0 {
		flushInterval = 250 * time.Millisecond
	}
	r := &Recorder{
		serviceName:   service,
		headers:       mergeHeaderMaps(nil, cfg.Headers),
		logsHeaders:   mergeHeaderMaps(nil, cfg.LogsHeaders),
		httpClient:    client,
		auditLogger:   auditLogger,
		consoleLogger: consoleLogger,
		sampler:       sampler,
		minLogLevel:   minLevel,
		batchSize:     batchSize,
		flushInterval: flushInterval,
	}
	r.AddExporter(cfg.Exporters...)
	r.AddLogExporter(cfg.LogExporters...)
	r.startAsyncLoops(cfg)
	return r
}

// resolveRecorderPolicies merges explicit Config overrides with resolved environment telemetry settings.
func resolveRecorderPolicies(cfg Config, env envTelemetrySettings) (TraceSampler, slog.Level, bool) {
	sampler := env.sampler
	if cfg.Sampler != nil {
		sampler = *cfg.Sampler
	}
	minLevel := env.logLevel
	if cfg.LogLevel != nil {
		minLevel = *cfg.LogLevel
	}
	consoleEnabled := env.logConsole
	if cfg.LogConsole != nil {
		consoleEnabled = *cfg.LogConsole
	}
	return sampler, minLevel, consoleEnabled
}

// buildRecorderLoggers creates the audit logger and optional console logger honoring HARNEST_LOG_LEVEL and HARNEST_LOG_CONSOLE.
func buildRecorderLoggers(cfg Config, minLevel slog.Level, consoleEnabled bool) (*slog.Logger, *slog.Logger) {
	opts := &slog.HandlerOptions{Level: minLevel}
	var consoleLogger *slog.Logger
	// Emit structured console logs only when explicitly opted into via HARNEST_LOG_CONSOLE or Config.LogConsole.
	if consoleEnabled {
		out := cfg.ConsoleWriter
		if out == nil {
			out = os.Stderr
		}
		consoleLogger = slog.New(slog.NewJSONHandler(out, opts))
	}
	if cfg.AuditLogger != nil {
		return cfg.AuditLogger, consoleLogger
	}
	if consoleLogger != nil {
		return consoleLogger, consoleLogger
	}
	return slog.New(slog.NewJSONHandler(io.Discard, opts)), nil
}

// startAsyncLoops launches background batched trace and log export loops when enabled and endpoints are set.
func (r *Recorder) startAsyncLoops(cfg Config) {
	// Skip background OTLP goroutines when disabled or export feature is compiled out.
	if !features.ExportTelemetry || !cfg.Enabled {
		return
	}
	qSize := cfg.QueueSize
	if qSize <= 0 {
		qSize = 256
	}
	if strings.TrimSpace(cfg.Endpoint) != "" {
		r.endpoint = normalizeTracesURL(cfg.Endpoint)
		r.queue = make(chan exportedSpan, qSize)
		r.wg.Add(1)
		go r.exportLoop()
	}
	if strings.TrimSpace(cfg.LogsEndpoint) != "" {
		r.logsEndpoint = normalizeLogsURL(cfg.LogsEndpoint)
		r.logQueue = make(chan LogRecord, qSize)
		r.wg.Add(1)
		go r.exportLogsLoop()
	}
}

// normalizeTracesURL ensures the target OTLP endpoint ends with /v1/traces.
func normalizeTracesURL(raw string) string {
	trimmed := strings.TrimRight(strings.TrimSpace(raw), "/")
	if strings.HasSuffix(trimmed, "/v1/traces") {
		return trimmed
	}
	return trimmed + "/v1/traces"
}

// WithTraceparent parses a W3C traceparent header and attaches its trace/span IDs and sampled flag to ctx.
func WithTraceparent(ctx context.Context, header string) context.Context {
	traceID, spanID, sampled, ok := parseTraceparentWithFlags(header)
	if !ok {
		return ctx
	}
	return context.WithValue(ctx, traceCtxKey{}, traceState{traceID: traceID, spanID: spanID, sampled: sampled})
}

// TraceparentFromContext formats the active trace/span IDs and sampled flag in ctx as a W3C traceparent header.
func TraceparentFromContext(ctx context.Context) string {
	st, ok := ctx.Value(traceCtxKey{}).(traceState)
	if !ok || st.traceID == "" || st.spanID == "" {
		return ""
	}
	flags := "00"
	if st.sampled {
		flags = "01"
	}
	return "00-" + st.traceID + "-" + st.spanID + "-" + flags
}

// parseTraceparent validates and extracts traceID (32 hex) and spanID (16 hex) from W3C traceparent.
func parseTraceparent(header string) (string, string, bool) {
	traceID, spanID, _, ok := parseTraceparentWithFlags(header)
	return traceID, spanID, ok
}

// isHexOfLen checks whether s has exact length n and contains valid hexadecimal bytes.
func isHexOfLen(s string, n int) bool {
	if len(s) != n {
		return false
	}
	_, err := hex.DecodeString(s)
	return err == nil
}

// StartSpan starts a new tracing span linked to any W3C parent trace inside ctx.
func (r *Recorder) StartSpan(ctx context.Context, name string, attrs map[string]any) (context.Context, contract.TelemetrySpan) {
	parent, hasParent := ctx.Value(traceCtxKey{}).(traceState)
	traceID := parent.traceID
	parentID := ""
	if !hasParent || traceID == "" {
		traceID = randomHex(16)
	} else {
		parentID = parent.spanID
	}
	spanID := randomHex(8)
	sampled := r.sampler.shouldSample(traceID, hasParent, parent.sampled)
	nextCtx := context.WithValue(ctx, traceCtxKey{}, traceState{traceID: traceID, spanID: spanID, sampled: sampled})
	return nextCtx, &activeSpan{
		recorder: r,
		data: exportedSpan{
			traceID:    traceID,
			spanID:     spanID,
			parentID:   parentID,
			name:       name,
			sampled:    sampled,
			startNanos: time.Now().UTC().UnixNano(),
			attrs:      cloneSpanAttrs(attrs),
		},
	}
}

// RecordAudit logs privacy-safe audit metadata using only low-cardinality operation fields and IDs.
func (r *Recorder) RecordAudit(event contract.AuditEvent) {
	// Never log prompts, payloads, secrets, or headers in audit events.
	r.auditLogger.Info("audit",
		slog.String("operation", event.Operation),
		slog.String("trigger", event.Trigger),
		slog.String("outcome", event.Outcome),
		slog.String("action", event.Action),
		slog.String("session_id", event.SessionID),
		slog.String("run_id", event.RunID),
	)
}

// AddExporter attaches one or more custom contract.SpanExporter sinks to receive completed spans.
func (r *Recorder) AddExporter(exporters ...contract.SpanExporter) {
	// Guard against nil receivers or empty varargs.
	if r == nil || len(exporters) == 0 {
		return
	}
	r.mu.Lock()
	defer r.mu.Unlock()
	for _, exp := range exporters {
		// Ignore nil exporter interfaces defensively.
		if exp != nil {
			r.exporters = append(r.exporters, exp)
		}
	}
}

// AddLogExporter attaches one or more custom LogExporter sinks to receive emitted LogRecords.
func (r *Recorder) AddLogExporter(exporters ...LogExporter) {
	// Guard against nil receivers or empty varargs.
	if r == nil || len(exporters) == 0 {
		return
	}
	r.mu.Lock()
	defer r.mu.Unlock()
	for _, exp := range exporters {
		// Ignore nil exporter interfaces defensively.
		if exp != nil {
			r.logExporters = append(r.logExporters, exp)
		}
	}
}

// RecordLog emits a trace-correlated LogRecord to OTLP /v1/logs, custom LogExporters, and optional console output when >= minLogLevel.
func (r *Recorder) RecordLog(ctx context.Context, severity, body string, attrs map[string]any) {
	if r == nil {
		return
	}
	lvl := severityToSlogLevel(severity)
	// Drop log records below the configured HARNEST_LOG_LEVEL threshold.
	if lvl < r.minLogLevel {
		return
	}
	lr := LogRecord{
		Timestamp:  time.Now().UTC(),
		Severity:   severity,
		Body:       body,
		Attributes: cloneSpanAttrs(attrs),
	}
	// Correlate emitted log record with the active span context when present.
	if st, ok := ctx.Value(traceCtxKey{}).(traceState); ok {
		lr.TraceID = st.traceID
		lr.SpanID = st.spanID
	}
	if r.consoleLogger != nil {
		r.consoleLogger.Log(ctx, lvl, body, slog.String("severity", severity), slog.String("trace_id", lr.TraceID), slog.String("span_id", lr.SpanID))
	}
	r.enqueueLog(lr)
	r.exportToCustomLogExporters(lr)
}

// Logger returns an *slog.Logger that forwards structured log entries into r.RecordLog for OTLP correlation.
func (r *Recorder) Logger() *slog.Logger {
	return slog.New(&recorderSlogHandler{rec: r, minLevel: r.minLogLevel})
}

// recorderSlogHandler adapts log/slog records into trace-correlated Recorder.RecordLog calls.
type recorderSlogHandler struct {
	rec      *Recorder
	minLevel slog.Level
	attrs    []slog.Attr
	group    string
}

// Enabled reports whether level meets the recorder's configured minimum log threshold.
func (h *recorderSlogHandler) Enabled(_ context.Context, level slog.Level) bool {
	return h.rec != nil && level >= h.minLevel
}

// Handle converts an slog.Record and forwards it into Recorder.RecordLog.
func (h *recorderSlogHandler) Handle(ctx context.Context, rec slog.Record) error {
	attrs := make(map[string]any, len(h.attrs)+rec.NumAttrs())
	for _, a := range h.attrs {
		addSlogAttr(attrs, h.group, a)
	}
	rec.Attrs(func(a slog.Attr) bool {
		addSlogAttr(attrs, h.group, a)
		return true
	})
	h.rec.RecordLog(ctx, rec.Level.String(), rec.Message, attrs)
	return nil
}

// WithAttrs returns a derived handler carrying additional persistent slog attributes.
func (h *recorderSlogHandler) WithAttrs(attrs []slog.Attr) slog.Handler {
	merged := append(append([]slog.Attr(nil), h.attrs...), attrs...)
	return &recorderSlogHandler{rec: h.rec, minLevel: h.minLevel, attrs: merged, group: h.group}
}

// WithGroup returns a derived handler prefixing subsequent attribute keys with name.
func (h *recorderSlogHandler) WithGroup(name string) slog.Handler {
	grp := name
	if h.group != "" && name != "" {
		grp = h.group + "." + name
	}
	return &recorderSlogHandler{rec: h.rec, minLevel: h.minLevel, attrs: h.attrs, group: grp}
}

// addSlogAttr inserts one slog.Attr into dst under an optional dot-separated group prefix.
func addSlogAttr(dst map[string]any, group string, a slog.Attr) {
	key := a.Key
	if group != "" {
		key = group + "." + key
	}
	dst[key] = a.Value.Any()
}

// enqueueLog pushes a LogRecord onto the async logs queue without blocking callers.
func (r *Recorder) enqueueLog(lr LogRecord) {
	r.mu.RLock()
	closed := r.closed
	q := r.logQueue
	r.mu.RUnlock()
	if closed || q == nil {
		return
	}
	// Drop rather than block request execution when the log buffer is full.
	select {
	case q <- lr:
	default:
	}
}

// exportToCustomLogExporters fans out one LogRecord to all registered LogExporters.
func (r *Recorder) exportToCustomLogExporters(lr LogRecord) {
	r.mu.RLock()
	closed := r.closed
	exporters := append([]LogExporter(nil), r.logExporters...)
	r.mu.RUnlock()
	if closed || len(exporters) == 0 {
		return
	}
	batch := []LogRecord{lr}
	for _, exp := range exporters {
		_ = exp.ExportLogs(context.Background(), batch)
	}
}

// Close flushes pending queued spans and logs, stops background OTLP exporters, and shuts down custom sinks.
func (r *Recorder) Close() error {
	r.mu.Lock()
	if r.closed {
		r.mu.Unlock()
		return nil
	}
	r.closed = true
	q := r.queue
	lq := r.logQueue
	exporters := append([]contract.SpanExporter(nil), r.exporters...)
	logExporters := append([]LogExporter(nil), r.logExporters...)
	r.mu.Unlock()

	if q != nil {
		close(q)
	}
	if lq != nil {
		close(lq)
	}
	if q != nil || lq != nil {
		r.wg.Wait()
	}
	return shutdownAllExporters(exporters, logExporters)
}

// shutdownAllExporters calls Shutdown on every registered span and log exporter, returning the first error.
func shutdownAllExporters(exporters []contract.SpanExporter, logExporters []LogExporter) error {
	var firstErr error
	for _, exp := range exporters {
		if err := exp.Shutdown(context.Background()); err != nil && firstErr == nil {
			firstErr = err
		}
	}
	for _, exp := range logExporters {
		if err := exp.Shutdown(context.Background()); err != nil && firstErr == nil {
			firstErr = err
		}
	}
	return firstErr
}

// finishSpan delivers a sampled completed span to both the async OTLP queue and any registered custom SpanExporters.
func (r *Recorder) finishSpan(sp exportedSpan) {
	// Skip export when the trace sampler dropped this span.
	if !sp.sampled {
		return
	}
	r.enqueueSpan(sp)
	r.exportToCustomExporters(sp)
}

// exportToCustomExporters dispatches one completed span to all attached contract.SpanExporter instances.
func (r *Recorder) exportToCustomExporters(sp exportedSpan) {
	r.mu.RLock()
	closed := r.closed
	exporters := append([]contract.SpanExporter(nil), r.exporters...)
	r.mu.RUnlock()
	// Skip export when the recorder is already closed or no custom exporters are attached.
	if closed || len(exporters) == 0 {
		return
	}
	batch := []contract.ExportedSpan{toContractExportedSpan(sp)}
	for _, exp := range exporters {
		_ = exp.ExportSpans(context.Background(), batch)
	}
}

// toContractExportedSpan converts an internal exportedSpan into a public contract.ExportedSpan value.
func toContractExportedSpan(sp exportedSpan) contract.ExportedSpan {
	return contract.ExportedSpan{
		TraceID:    sp.traceID,
		SpanID:     sp.spanID,
		ParentID:   sp.parentID,
		Name:       sp.name,
		StartTime:  time.Unix(0, sp.startNanos).UTC(),
		EndTime:    time.Unix(0, sp.endNanos).UTC(),
		Attributes: cloneSpanAttrs(sp.attrs),
		Error:      sp.errMsg,
	}
}

// enqueueSpan pushes a completed span onto the async exporter channel without blocking callers.
func (r *Recorder) enqueueSpan(sp exportedSpan) {
	r.mu.RLock()
	closed := r.closed
	q := r.queue
	r.mu.RUnlock()
	if closed || q == nil {
		return
	}
	// Drop rather than block request execution if the export buffer is saturated.
	select {
	case q <- sp:
	default:
	}
}

// exportLoop batches completed spans by BatchSize or FlushInterval and POSTs OTLP/HTTP JSON to r.endpoint.
func (r *Recorder) exportLoop() {
	defer r.wg.Done()
	ticker := time.NewTicker(r.flushInterval)
	defer ticker.Stop()
	batch := make([]exportedSpan, 0, r.batchSize)
	for {
		select {
		case sp, ok := <-r.queue:
			if !ok {
				r.flushSpanBatch(batch)
				return
			}
			batch = append(batch, sp)
			if len(batch) >= r.batchSize {
				r.flushSpanBatch(batch)
				batch = batch[:0]
			}
		case <-ticker.C:
			r.flushSpanBatch(batch)
			batch = batch[:0]
		}
	}
}

// flushSpanBatch posts a non-empty batch of spans to the configured OTLP traces endpoint.
func (r *Recorder) flushSpanBatch(batch []exportedSpan) {
	if len(batch) == 0 {
		return
	}
	postOTLPJSON(r.httpClient, r.endpoint, r.headers, buildOTLPBatchPayload(r.serviceName, batch))
}

// exportLogsLoop batches LogRecords by BatchSize or FlushInterval and POSTs OTLP/HTTP JSON to /v1/logs.
func (r *Recorder) exportLogsLoop() {
	defer r.wg.Done()
	ticker := time.NewTicker(r.flushInterval)
	defer ticker.Stop()
	batch := make([]LogRecord, 0, r.batchSize)
	for {
		select {
		case lr, ok := <-r.logQueue:
			if !ok {
				r.flushLogBatch(batch)
				return
			}
			batch = append(batch, lr)
			if len(batch) >= r.batchSize {
				r.flushLogBatch(batch)
				batch = batch[:0]
			}
		case <-ticker.C:
			r.flushLogBatch(batch)
			batch = batch[:0]
		}
	}
}

// flushLogBatch posts a non-empty batch of LogRecords to the configured OTLP logs endpoint.
func (r *Recorder) flushLogBatch(batch []LogRecord) {
	if len(batch) == 0 {
		return
	}
	postOTLPJSON(r.httpClient, r.logsEndpoint, r.logsHeaders, buildOTLPLogsPayload(r.serviceName, batch))
}

// buildOTLPBatchPayload constructs an OTLP ExportTraceServiceRequest JSON structure for a span batch.
func buildOTLPBatchPayload(serviceName string, batch []exportedSpan) map[string]any {
	spans := make([]map[string]any, 0, len(batch))
	for _, sp := range batch {
		spanObj := map[string]any{
			"traceId":           sp.traceID,
			"spanId":            sp.spanID,
			"name":              sp.name,
			"startTimeUnixNano": fmt.Sprintf("%d", sp.startNanos),
			"endTimeUnixNano":   fmt.Sprintf("%d", sp.endNanos),
			"attributes":        encodeOTLPAttrs(sp.attrs),
		}
		// Attach parentSpanId only when linked to an active parent span.
		if sp.parentID != "" {
			spanObj["parentSpanId"] = sp.parentID
		}
		// Attach OTLP ERROR status code when RecordError was invoked.
		if sp.errMsg != "" {
			spanObj["status"] = map[string]any{"code": 2, "message": sp.errMsg}
		}
		spans = append(spans, spanObj)
	}
	return map[string]any{
		"resourceSpans": []map[string]any{
			{
				"resource": map[string]any{
					"attributes": []map[string]any{
						{"key": "service.name", "value": map[string]any{"stringValue": serviceName}},
					},
				},
				"scopeSpans": []map[string]any{
					{
						"scope": map[string]any{"name": "harnest.runtime"},
						"spans": spans,
					},
				},
			},
		},
	}
}

// encodeOTLPAttrs transforms arbitrary span or log attributes into typed OTLP key/value pairs.
func encodeOTLPAttrs(attrs map[string]any) []map[string]any {
	out := make([]map[string]any, 0, len(attrs))
	for k, v := range attrs {
		out = append(out, map[string]any{"key": k, "value": encodeOTLPAttrValue(v)})
	}
	return out
}

// activeSpan implements contract.TelemetrySpan and submits itself once on End.
type activeSpan struct {
	mu       sync.Mutex
	recorder *Recorder
	data     exportedSpan
	ended    bool
}

// SetAttribute sets a key-value attribute on the span before it ends.
func (s *activeSpan) SetAttribute(key string, value any) {
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.ended {
		return
	}
	s.data.attrs[key] = value
}

// RecordError attaches an error description to the span status.
func (s *activeSpan) RecordError(err error) {
	if err == nil {
		return
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.ended {
		return
	}
	s.data.errMsg = err.Error()
}

// End finalizes the span timestamp and exports it to OTLP and custom SpanExporters.
func (s *activeSpan) End() {
	s.mu.Lock()
	if s.ended {
		s.mu.Unlock()
		return
	}
	s.ended = true
	s.data.endNanos = time.Now().UTC().UnixNano()
	cp := s.data
	cp.attrs = cloneSpanAttrs(s.data.attrs)
	s.mu.Unlock()
	s.recorder.finishSpan(cp)
}

// cloneSpanAttrs copies caller-supplied span attributes into a mutable map.
func cloneSpanAttrs(attrs map[string]any) map[string]any {
	out := make(map[string]any, len(attrs))
	for k, v := range attrs {
		out[k] = v
	}
	return out
}

// randomHex returns byteCount cryptographically random bytes formatted as lowercase hex.
func randomHex(byteCount int) string {
	buf := make([]byte, byteCount)
	_, _ = rand.Read(buf)
	return hex.EncodeToString(buf)
}
