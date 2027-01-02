// Package telemetry tests verify NewFromIR honors OTEL_*, LogsEndpoint, LogsHeaders, and W3C traceparent (D4-068, D4-069).
package telemetry

import (
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"sync"
	"testing"

	"harnest.dev/harnest/internal/agentir"
)

// TestNewFromIRLogsEndpointAndTraceparent verifies NewFromIR wires logs endpoint/headers and correlates W3C traceparent.
func TestNewFromIRLogsEndpointAndTraceparent(t *testing.T) {
	var mu sync.Mutex
	var gotAuth, gotTraceID string
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		mu.Lock()
		defer mu.Unlock()
		if r.URL.Path == "/v1/logs" {
			gotAuth = r.Header.Get("X-Logs-Token")
			var body map[string]any
			_ = json.NewDecoder(r.Body).Decode(&body)
			records := body["resourceLogs"].([]any)[0].(map[string]any)["scopeLogs"].([]any)[0].(map[string]any)["logRecords"].([]any)
			gotTraceID, _ = records[0].(map[string]any)["traceId"].(string)
		}
		w.WriteHeader(http.StatusOK)
	}))
	defer srv.Close()

	t.Setenv("OTEL_EXPORTER_OTLP_LOGS_ENDPOINT", srv.URL)
	t.Setenv("OTEL_EXPORTER_OTLP_LOGS_HEADERS", "X-Logs-Token=log-secret")
	rec := NewFromIR(agentir.TelemetryRuntimeSpec{Enabled: true}, "svc-ir-logs")
	rec.httpClient = srv.Client()

	ctx := WithTraceparent(context.Background(), "00-11112222333344445555666677778888-aaaabbbbccccdddd-01")
	spanCtx, sp := rec.StartSpan(ctx, "ir.span", nil)
	rec.RecordLog(spanCtx, "INFO", "ir log", nil)
	sp.End()
	if err := rec.Close(); err != nil {
		t.Fatalf("Close: %v", err)
	}
	mu.Lock()
	defer mu.Unlock()
	if gotAuth != "log-secret" || gotTraceID != "11112222333344445555666677778888" {
		t.Fatalf("unexpected log export: auth=%q traceID=%q", gotAuth, gotTraceID)
	}
}
