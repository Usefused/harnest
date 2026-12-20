// File wave12c_test.go verifies OTLP header URL-unescaping and Recorder.Logger forwarding to RecordLog.
package telemetry

import (
	"context"
	"log/slog"
	"testing"
)

// capturingLogExporter collects exported LogRecords in memory for assertions.
type capturingLogExporter struct {
	records []LogRecord
}

// ExportLogs appends batch onto records.
func (c *capturingLogExporter) ExportLogs(_ context.Context, batch []LogRecord) error {
	c.records = append(c.records, batch...)
	return nil
}

// Shutdown is a no-op for the capturing exporter.
func (c *capturingLogExporter) Shutdown(context.Context) error { return nil }

// TestOTLPHeaderUnescapeAndSlogForwarding verifies %20 header decoding and Recorder.Logger forwarding.
func TestOTLPHeaderUnescapeAndSlogForwarding(t *testing.T) {
	hdrs := parseOTLPHeaders("Authorization=Bearer%20tok%2F123,X-Custom=a%20b")
	if hdrs["Authorization"] != "Bearer tok/123" || hdrs["X-Custom"] != "a b" {
		t.Fatalf("expected URL-unescaped OTLP headers, got %+v", hdrs)
	}
	capExp := &capturingLogExporter{}
	lvl := slog.LevelInfo
	rec := NewRecorder(Config{LogLevel: &lvl, LogExporters: []LogExporter{capExp}})
	defer func() { _ = rec.Close() }()
	logger := rec.Logger().With(slog.String("component", "test"))
	logger.InfoContext(context.Background(), "hello otlp", slog.Int("n", 7))
	if len(capExp.records) != 1 || capExp.records[0].Body != "hello otlp" || capExp.records[0].Attributes["component"] != "test" {
		t.Fatalf("expected forwarded slog record, got %+v", capExp.records)
	}
}
