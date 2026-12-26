// Package telemetry tests cover OTEL_* env parsing, typed OTLP attributes, batched traces, and /v1/logs export.
package telemetry

import (
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"sync"
	"testing"
	"time"

	"harnest.dev/harnest/internal/agentir"
)

// TestOTLPTypedAttrsBatchingAndLogsExport verifies batched /v1/traces, typed AnyValue encoding, headers, and /v1/logs.
func TestOTLPTypedAttrsBatchingAndLogsExport(t *testing.T) {
	var mu sync.Mutex
	var traceRequests, logRequests int
	var gotHeader string
	var tracePayload map[string]any
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		mu.Lock()
		defer mu.Unlock()
		gotHeader = r.Header.Get("X-Otel-Key")
		var body map[string]any
		_ = json.NewDecoder(r.Body).Decode(&body)
		switch r.URL.Path {
		case "/v1/traces":
			traceRequests++
			tracePayload = body
		case "/v1/logs":
			logRequests++
		}
		w.WriteHeader(http.StatusOK)
	}))
	defer srv.Close()

	rec := NewRecorder(Config{
		ServiceName:   "svc-batch",
		Enabled:       true,
		Endpoint:      srv.URL,
		Headers:       map[string]string{"X-Otel-Key": "k1"},
		LogsEndpoint:  srv.URL,
		LogsHeaders:   map[string]string{"X-Otel-Key": "k1"},
		BatchSize:     10,
		FlushInterval: time.Hour,
		HTTPClient:    srv.Client(),
	})
	ctx, sp1 := rec.StartSpan(context.Background(), "s1", map[string]any{"flag": true, "count": 7, "ratio": 0.5, "label": "ok"})
	sp1.End()
	_, sp2 := rec.StartSpan(ctx, "s2", nil)
	rec.RecordLog(ctx, "INFO", "hello", map[string]any{"ok": true})
	sp2.End()
	if err := rec.Close(); err != nil {
		t.Fatalf("Close: %v", err)
	}

	mu.Lock()
	defer mu.Unlock()
	if traceRequests != 1 || logRequests != 1 || gotHeader != "k1" {
		t.Fatalf("expected 1 batched trace POST and 1 log POST with header, got traces=%d logs=%d hdr=%q", traceRequests, logRequests, gotHeader)
	}
	verifyBatchedSpanPayloadAndTypes(t, tracePayload)
}

// verifyBatchedSpanPayloadAndTypes checks that 2 spans shared one batch and typed AnyValue encodings match OTLP.
func verifyBatchedSpanPayloadAndTypes(t *testing.T, tracePayload map[string]any) {
	t.Helper()
	spans := tracePayload["resourceSpans"].([]any)[0].(map[string]any)["scopeSpans"].([]any)[0].(map[string]any)["spans"].([]any)
	if len(spans) != 2 {
		t.Fatalf("expected 2 spans in single batch, got %d", len(spans))
	}
	if got := encodeOTLPAttrValue(true); got["boolValue"] != true {
		t.Fatalf("expected boolValue, got %+v", got)
	}
	if got := encodeOTLPAttrValue(7); got["intValue"] != "7" {
		t.Fatalf("expected intValue, got %+v", got)
	}
	if got := encodeOTLPAttrValue(0.5); got["doubleValue"] != 0.5 {
		t.Fatalf("expected doubleValue, got %+v", got)
	}
}

// TestEnvTelemetryOverrides verifies OTEL_SDK_DISABLED, HARNEST_OTEL_ENABLED, and OTEL_EXPORTER_OTLP_* env vars.
func TestEnvTelemetryOverrides(t *testing.T) {
	t.Setenv("OTEL_SERVICE_NAME", "env-svc")
	t.Setenv("OTEL_EXPORTER_OTLP_ENDPOINT", "http://127.0.0.1:4318")
	t.Setenv("OTEL_EXPORTER_OTLP_HEADERS", "Authorization=Bearer abc,X-Env=dev")
	env := resolveEnvTelemetry()
	if env.disabled || !env.enabled || env.serviceName != "env-svc" || env.tracesHeaders["X-Env"] != "dev" {
		t.Fatalf("unexpected resolved env telemetry: %+v", env)
	}

	t.Setenv("OTEL_SDK_DISABLED", "true")
	rec := NewFromIR(agentir.TelemetryRuntimeSpec{Enabled: true}, "fallback")
	defer func() { _ = rec.Close() }()
	if rec.queue != nil || rec.logQueue != nil {
		t.Fatalf("expected OTEL_SDK_DISABLED to disable async export queues")
	}
}
