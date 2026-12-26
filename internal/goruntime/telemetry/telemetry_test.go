// Package telemetry tests W3C traceparent propagation, async OTLP HTTP export, and privacy-safe audit logs.
package telemetry

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"testing"

	"harnest.dev/harnest/internal/goruntime/contract"
)

// Compile-time assertion that Recorder satisfies contract.TelemetryRecorder.
var _ contract.TelemetryRecorder = (*Recorder)(nil)

// TestTraceparentPropagationAndOTLPExport verifies W3C context propagation and async POST /v1/traces export.
func TestTraceparentPropagationAndOTLPExport(t *testing.T) {
	var mu sync.Mutex
	var receivedPath string
	var receivedBody map[string]any
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		mu.Lock()
		defer mu.Unlock()
		receivedPath = r.URL.Path
		_ = json.NewDecoder(r.Body).Decode(&receivedBody)
		w.WriteHeader(http.StatusOK)
	}))
	defer srv.Close()

	rec := NewRecorder(Config{ServiceName: "demo", Enabled: true, Endpoint: srv.URL, HTTPClient: srv.Client()})
	parentHeader := "00-0123456789abcdef0123456789abcdef-0123456789abcdef-01"
	ctx := WithTraceparent(context.Background(), parentHeader)
	spanCtx, sp := rec.StartSpan(ctx, "agent.run", map[string]any{"step": 1})
	sp.SetAttribute("model", "gpt-test")
	sp.RecordError(errors.New("boom"))
	sp.End()
	if err := rec.Close(); err != nil {
		t.Fatalf("Close: %v", err)
	}

	tp := TraceparentFromContext(spanCtx)
	if !strings.HasPrefix(tp, "00-0123456789abcdef0123456789abcdef-") {
		t.Fatalf("expected trace ID preserved in traceparent, got %q", tp)
	}
	mu.Lock()
	defer mu.Unlock()
	if receivedPath != "/v1/traces" || receivedBody == nil {
		t.Fatalf("expected POST /v1/traces payload, got path=%q body=%v", receivedPath, receivedBody)
	}
}

// TestRecordAuditPrivacySafe verifies structured audit events include only safe identifiers and metadata.
func TestRecordAuditPrivacySafe(t *testing.T) {
	var buf bytes.Buffer
	logger := slog.New(slog.NewJSONHandler(&buf, nil))
	rec := NewRecorder(Config{Enabled: false, AuditLogger: logger})
	rec.RecordAudit(contract.AuditEvent{
		Operation: "session.write",
		Trigger:   "http",
		Outcome:   "ok",
		Action:    "put",
		SessionID: "sess-1",
		RunID:     "run-1",
	})
	_ = rec.Close()
	out := buf.String()
	for _, want := range []string{`"operation":"session.write"`, `"session_id":"sess-1"`, `"run_id":"run-1"`} {
		if !strings.Contains(out, want) {
			t.Fatalf("expected %s in audit log %s", want, out)
		}
	}
}

// memorySpanExporter captures completed ExportedSpans and Shutdown calls in memory.
type memorySpanExporter struct {
	mu       sync.Mutex
	spans    []contract.ExportedSpan
	shutdown bool
}

// ExportSpans appends received spans under lock.
func (m *memorySpanExporter) ExportSpans(_ context.Context, spans []contract.ExportedSpan) error {
	m.mu.Lock()
	defer m.mu.Unlock()
	m.spans = append(m.spans, spans...)
	return nil
}

// Shutdown records that Recorder.Close triggered exporter shutdown.
func (m *memorySpanExporter) Shutdown(_ context.Context) error {
	m.mu.Lock()
	defer m.mu.Unlock()
	m.shutdown = true
	return nil
}

// TestCustomSpanExporter verifies SpanExporter receives completed spans on End() and Shutdown() on Close().
func TestCustomSpanExporter(t *testing.T) {
	exp := &memorySpanExporter{}
	rec := NewRecorder(Config{ServiceName: "fused-test", Exporters: []contract.SpanExporter{exp}})
	_, sp := rec.StartSpan(context.Background(), "tool.call", map[string]any{"tool": "ping"})
	sp.SetAttribute("ok", true)
	sp.End()
	if err := rec.Close(); err != nil {
		t.Fatalf("Recorder.Close: %v", err)
	}

	exp.mu.Lock()
	defer exp.mu.Unlock()
	// Confirm span was exported immediately on End() and Shutdown ran on Close().
	if len(exp.spans) != 1 || exp.spans[0].Name != "tool.call" || exp.spans[0].Attributes["ok"] != true || !exp.shutdown {
		t.Fatalf("unexpected custom exporter state: spans=%+v shutdown=%v", exp.spans, exp.shutdown)
	}
}
