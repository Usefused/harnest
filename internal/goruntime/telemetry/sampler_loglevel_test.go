// Package telemetry tests verify OTEL_TRACES_SAMPLER, OTEL_TRACES_SAMPLER_ARG, HARNEST_LOG_LEVEL,
// and HARNEST_LOG_CONSOLE environment controls (D4-068).
package telemetry

import (
	"bytes"
	"context"
	"strings"
	"sync"
	"testing"

	"harnest.dev/harnest/internal/goruntime/contract"
)

// countingSpanExporter captures exported spans in memory for sampler assertions.
type countingSpanExporter struct {
	mu    sync.Mutex
	spans []contract.ExportedSpan
}

// ExportSpans records received spans.
func (c *countingSpanExporter) ExportSpans(_ context.Context, spans []contract.ExportedSpan) error {
	c.mu.Lock()
	defer c.mu.Unlock()
	c.spans = append(c.spans, spans...)
	return nil
}

// Shutdown implements contract.SpanExporter.
func (c *countingSpanExporter) Shutdown(context.Context) error { return nil }

// TestTracesSamplerModes verifies always_on, always_off, traceidratio, and parentbased_* samplers.
func TestTracesSamplerModes(t *testing.T) {
	// always_off must drop root spans and emit trace-flags 00.
	t.Setenv("OTEL_TRACES_SAMPLER", "always_off")
	expOff := &countingSpanExporter{}
	recOff := NewRecorder(Config{Exporters: []contract.SpanExporter{expOff}})
	ctxOff, spOff := recOff.StartSpan(context.Background(), "drop.me", nil)
	spOff.End()
	_ = recOff.Close()
	if len(expOff.spans) != 0 || !strings.HasSuffix(TraceparentFromContext(ctxOff), "-00") {
		t.Fatalf("always_off failed: spans=%d tp=%q", len(expOff.spans), TraceparentFromContext(ctxOff))
	}

	// traceidratio with arg 0.0 must drop; arg 1.0 must sample.
	if s := parseTraceSampler("traceidratio", "0.0"); s.shouldSample("0123456789abcdef0123456789abcdef", false, false) {
		t.Fatalf("expected traceidratio=0.0 to drop")
	}
	if s := parseTraceSampler("traceidratio", "1.0"); !s.shouldSample("0123456789abcdef0123456789abcdef", false, false) {
		t.Fatalf("expected traceidratio=1.0 to sample")
	}

	// parentbased_always_on must follow an unsampled (00) parent traceparent.
	t.Setenv("OTEL_TRACES_SAMPLER", "parentbased_always_on")
	expParent := &countingSpanExporter{}
	recParent := NewRecorder(Config{Exporters: []contract.SpanExporter{expParent}})
	unsampledParent := WithTraceparent(context.Background(), "00-11112222333344445555666677778888-aaaabbbbccccdddd-00")
	childCtx, childSpan := recParent.StartSpan(unsampledParent, "child", nil)
	childSpan.End()
	_ = recParent.Close()
	if len(expParent.spans) != 0 || !strings.HasSuffix(TraceparentFromContext(childCtx), "-00") {
		t.Fatalf("expected unsampled parent honored: spans=%d tp=%q", len(expParent.spans), TraceparentFromContext(childCtx))
	}
}

// recordingLogExporter captures emitted LogRecords in memory for log-level assertions.
type recordingLogExporter struct {
	mu   sync.Mutex
	logs []LogRecord
}

// ExportLogs records emitted logs.
func (r *recordingLogExporter) ExportLogs(_ context.Context, logs []LogRecord) error {
	r.mu.Lock()
	defer r.mu.Unlock()
	r.logs = append(r.logs, logs...)
	return nil
}

// Shutdown implements LogExporter.
func (r *recordingLogExporter) Shutdown(context.Context) error { return nil }

// TestLogLevelAndConsoleEnv verifies HARNEST_LOG_LEVEL filtering and HARNEST_LOG_CONSOLE output.
func TestLogLevelAndConsoleEnv(t *testing.T) {
	t.Setenv("HARNEST_LOG_LEVEL", "warn")
	t.Setenv("HARNEST_LOG_CONSOLE", "true")
	var buf bytes.Buffer
	logExp := &recordingLogExporter{}
	rec := NewRecorder(Config{ConsoleWriter: &buf, LogExporters: []LogExporter{logExp}})
	rec.RecordLog(context.Background(), "INFO", "skip-info", nil)
	rec.RecordLog(context.Background(), "WARN", "keep-warn", nil)
	rec.RecordLog(context.Background(), "ERROR", "keep-error", nil)
	_ = rec.Close()

	// Expect INFO filtered out while WARN and ERROR reach both exporter and console writer.
	if len(logExp.logs) != 2 {
		t.Fatalf("expected 2 logs at level warn, got %+v", logExp.logs)
	}
	out := buf.String()
	if strings.Contains(out, "skip-info") || !strings.Contains(out, "keep-warn") || !strings.Contains(out, "keep-error") {
		t.Fatalf("unexpected console log output: %s", out)
	}
}
