// Package telemetry OTLP helpers parse standard OTEL_* environment variables, encode typed OTLP
// attributes, and export batched OTLP/HTTP JSON log records to /v1/logs.
package telemetry

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"io"
	"log/slog"
	"net/http"
	"net/url"
	"os"
	"strings"
	"time"
)

// LogRecord captures a single structured trace-correlated log event exported to OTLP /v1/logs or custom sinks.
type LogRecord struct {
	Timestamp  time.Time      `json:"timestamp"`
	Severity   string         `json:"severity"`
	Body       string         `json:"body"`
	TraceID    string         `json:"trace_id,omitempty"`
	SpanID     string         `json:"span_id,omitempty"`
	Attributes map[string]any `json:"attributes,omitempty"`
}

// LogExporter receives structured LogRecords from a Recorder.
type LogExporter interface {
	ExportLogs(ctx context.Context, logs []LogRecord) error
	Shutdown(ctx context.Context) error
}

// envTelemetrySettings captures resolved standard OTEL_* and HARNEST_OTEL_ENABLED settings.
type envTelemetrySettings struct {
	disabled       bool
	enabled        bool
	serviceName    string
	tracesEndpoint string
	tracesHeaders  map[string]string
	logsEndpoint   string
	logsHeaders    map[string]string
	sampler        TraceSampler
	logLevel       slog.Level
	logConsole     bool
}

// resolveEnvTelemetry reads standard OTEL_*, HARNEST_OTEL_ENABLED, HARNEST_LOG_LEVEL, and HARNEST_LOG_CONSOLE environment variables.
func resolveEnvTelemetry() envTelemetrySettings {
	out := envTelemetrySettings{
		serviceName: strings.TrimSpace(os.Getenv("OTEL_SERVICE_NAME")),
		sampler:     parseTraceSampler(os.Getenv("OTEL_TRACES_SAMPLER"), os.Getenv("OTEL_TRACES_SAMPLER_ARG")),
		logLevel:    parseLogLevel(os.Getenv("HARNEST_LOG_LEVEL")),
		logConsole:  isEnvTrue("HARNEST_LOG_CONSOLE"),
	}
	// Honor OTEL_SDK_DISABLED=true/1 or HARNEST_OTEL_ENABLED=false/0/off unconditionally.
	if isEnvTrue("OTEL_SDK_DISABLED") || isEnvFalse("HARNEST_OTEL_ENABLED") {
		out.disabled = true
		return out
	}
	out.enabled = isEnvTrue("HARNEST_OTEL_ENABLED")
	baseEndpoint := strings.TrimSpace(os.Getenv("OTEL_EXPORTER_OTLP_ENDPOINT"))
	baseHeaders := parseOTLPHeaders(os.Getenv("OTEL_EXPORTER_OTLP_HEADERS"))
	out.tracesEndpoint = firstNonEmptyEnv(os.Getenv("OTEL_EXPORTER_OTLP_TRACES_ENDPOINT"), baseEndpoint)
	out.tracesHeaders = mergeHeaderMaps(baseHeaders, parseOTLPHeaders(os.Getenv("OTEL_EXPORTER_OTLP_TRACES_HEADERS")))
	out.logsEndpoint = firstNonEmptyEnv(os.Getenv("OTEL_EXPORTER_OTLP_LOGS_ENDPOINT"), baseEndpoint)
	out.logsHeaders = mergeHeaderMaps(baseHeaders, parseOTLPHeaders(os.Getenv("OTEL_EXPORTER_OTLP_LOGS_HEADERS")))
	// Treat presence of an explicit OTLP endpoint as opt-in enablement when not disabled.
	if out.tracesEndpoint != "" || out.logsEndpoint != "" {
		out.enabled = true
	}
	return out
}

// isEnvTrue reports whether the named env var is set to a truthy boolean token.
func isEnvTrue(name string) bool {
	switch strings.ToLower(strings.TrimSpace(os.Getenv(name))) {
	case "1", "true", "yes", "on":
		return true
	default:
		return false
	}
}

// isEnvFalse reports whether the named env var is set to a falsy boolean token.
func isEnvFalse(name string) bool {
	switch strings.ToLower(strings.TrimSpace(os.Getenv(name))) {
	case "0", "false", "no", "off":
		return true
	default:
		return false
	}
}

// firstNonEmptyEnv returns primary when non-blank, otherwise fallback.
func firstNonEmptyEnv(primary, fallback string) string {
	trimmed := strings.TrimSpace(primary)
	// Prefer signal-specific endpoint variables over the shared base endpoint.
	if trimmed != "" {
		return trimmed
	}
	return strings.TrimSpace(fallback)
}

// parseOTLPHeaders parses comma-separated key=value pairs from OTEL_EXPORTER_OTLP_*_HEADERS.
func parseOTLPHeaders(raw string) map[string]string {
	trimmed := strings.TrimSpace(raw)
	// Return nil when no headers env var was set.
	if trimmed == "" {
		return nil
	}
	out := map[string]string{}
	for _, entry := range strings.Split(trimmed, ",") {
		k, v, ok := strings.Cut(entry, "=")
		// Ignore malformed segments without a key=value separator or blank key.
		if !ok || strings.TrimSpace(k) == "" {
			continue
		}
		// URL-unescape percent-encoded header values (e.g. %20 in Bearer tokens) per OTEL specification.
		val := strings.TrimSpace(v)
		if unescaped, err := url.PathUnescape(val); err == nil {
			val = unescaped
		}
		out[strings.TrimSpace(k)] = val
	}
	return out
}

// mergeHeaderMaps overlays override keys onto base without mutating either input.
func mergeHeaderMaps(base, override map[string]string) map[string]string {
	if len(base) == 0 && len(override) == 0 {
		return nil
	}
	out := make(map[string]string, len(base)+len(override))
	for k, v := range base {
		out[k] = v
	}
	for k, v := range override {
		out[k] = v
	}
	return out
}

// normalizeLogsURL ensures the target OTLP logs endpoint ends with /v1/logs.
func normalizeLogsURL(raw string) string {
	trimmed := strings.TrimRight(strings.TrimSpace(raw), "/")
	if strings.HasSuffix(trimmed, "/v1/logs") {
		return trimmed
	}
	return trimmed + "/v1/logs"
}

// encodeOTLPAttrValue preserves native OTLP JSON types (string, bool, int, double) instead of stringifying.
func encodeOTLPAttrValue(v any) map[string]any {
	// Dispatch common Go scalar types onto their matching OTLP AnyValue representation.
	switch typed := v.(type) {
	case bool:
		return map[string]any{"boolValue": typed}
	case int:
		return map[string]any{"intValue": fmt.Sprintf("%d", typed)}
	case int64:
		return map[string]any{"intValue": fmt.Sprintf("%d", typed)}
	case int32:
		return map[string]any{"intValue": fmt.Sprintf("%d", typed)}
	case float64:
		return map[string]any{"doubleValue": typed}
	case float32:
		return map[string]any{"doubleValue": float64(typed)}
	default:
		return map[string]any{"stringValue": fmt.Sprint(v)}
	}
}

// buildOTLPLogsPayload constructs an OTLP ExportLogsServiceRequest JSON structure for a batch of LogRecords.
func buildOTLPLogsPayload(serviceName string, batch []LogRecord) map[string]any {
	records := make([]map[string]any, 0, len(batch))
	for _, lr := range batch {
		ts := lr.Timestamp
		// Stamp missing timestamps with current UTC time so collectors accept the record.
		if ts.IsZero() {
			ts = time.Now().UTC()
		}
		entry := map[string]any{
			"timeUnixNano": fmt.Sprintf("%d", ts.UTC().UnixNano()),
			"severityText": lr.Severity,
			"body":         map[string]any{"stringValue": lr.Body},
			"attributes":   encodeOTLPAttrs(lr.Attributes),
		}
		// Attach trace correlation identifiers when captured inside an active span context.
		if lr.TraceID != "" {
			entry["traceId"] = lr.TraceID
		}
		if lr.SpanID != "" {
			entry["spanId"] = lr.SpanID
		}
		records = append(records, entry)
	}
	return map[string]any{
		"resourceLogs": []map[string]any{
			{
				"resource": map[string]any{
					"attributes": []map[string]any{
						{"key": "service.name", "value": map[string]any{"stringValue": serviceName}},
					},
				},
				"scopeLogs": []map[string]any{
					{
						"scope":      map[string]any{"name": "harnest.runtime"},
						"logRecords": records,
					},
				},
			},
		},
	}
}

// postOTLPJSON posts an OTLP JSON payload to endpoint with optional extra headers and drains the response body.
func postOTLPJSON(client *http.Client, endpoint string, headers map[string]string, payload map[string]any) {
	body, err := json.Marshal(payload)
	if err != nil {
		return
	}
	req, err := http.NewRequest(http.MethodPost, endpoint, bytes.NewReader(body))
	if err != nil {
		return
	}
	req.Header.Set("Content-Type", "application/json")
	for k, v := range headers {
		// Skip blank header keys defensively.
		if strings.TrimSpace(k) != "" {
			req.Header.Set(k, v)
		}
	}
	resp, err := client.Do(req)
	if err != nil {
		return
	}
	_, _ = io.Copy(io.Discard, resp.Body)
	_ = resp.Body.Close()
}
