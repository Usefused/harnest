// Tests worker stderr unit log parsing and trace-correlated OTLP log forwarding.
package hostops

import (
	"bytes"
	"context"
	"sync"
	"testing"

	"harnest.dev/harnest/internal/goruntime/contract"
)

// recordingLogCallbacks implements contract.HarnessCallbacks and contract.UnitLogCallbacks for unit log writer tests.
type recordingLogCallbacks struct {
	contract.HarnessCallbacks
	mu      sync.Mutex
	records []recordedUnitLog
}

type recordedUnitLog struct {
	ctx      context.Context
	severity string
	body     string
	attrs    map[string]any
}

// RecordUnitLog captures forwarded unit log invocations for assertion.
func (r *recordingLogCallbacks) RecordUnitLog(ctx context.Context, severity, body string, attrs map[string]any) {
	r.mu.Lock()
	r.records = append(r.records, recordedUnitLog{ctx: ctx, severity: severity, body: body, attrs: attrs})
	r.mu.Unlock()
}

// assertRecordedUnitLog verifies severity, body, unit attribute, and call_id attribute on a captured unit log.
func assertRecordedUnitLog(t *testing.T, got recordedUnitLog, wantSeverity, wantBody, wantUnit, wantCallID string) {
	t.Helper()
	// Verify parsed unit log fields match the canonical stderr prefix format.
	if got.severity != wantSeverity || got.body != wantBody || got.attrs["unit"] != wantUnit || got.attrs["call_id"] != wantCallID {
		t.Fatalf("unexpected log record: got %+v, want severity=%q body=%q unit=%q call_id=%q", got, wantSeverity, wantBody, wantUnit, wantCallID)
	}
}

// TestUnitLogWriterForwardsCorrelatedLogs verifies canonical "[call_id] LEVEL unit: msg" lines forward with call context while preserving raw stderr.
func TestUnitLogWriterForwardsCorrelatedLogs(t *testing.T) {
	type traceKey struct{}
	callCtx := context.WithValue(context.Background(), traceKey{}, "trace-abc-123")
	cb := &recordingLogCallbacks{}
	var raw bytes.Buffer
	w := NewUnitLogWriter(
		&raw,
		func() contract.HarnessCallbacks { return cb },
		func(callID string) context.Context {
			// Return the correlated invocation context only for the matching call ID.
			if callID == "call_42" {
				return callCtx
			}
			return nil
		},
	)

	// Write split chunks and a non-unit diagnostic line to exercise partial line buffering and filtering.
	_, _ = w.Write([]byte("[call_42] INFO search_cat"))
	_, _ = w.Write([]byte("alog: found 3 items\nTraceback (most recent call last):\n[call_42] WARNING search_catalog: slow query\n"))

	// Raw stderr buffer must preserve every byte untouched for crash diagnostics.
	if !bytes.Contains(raw.Bytes(), []byte("Traceback")) || !bytes.Contains(raw.Bytes(), []byte("found 3 items")) {
		t.Fatalf("expected raw stderr buffer to retain all written bytes, got %q", raw.String())
	}
	cb.mu.Lock()
	defer cb.mu.Unlock()
	if len(cb.records) != 2 {
		t.Fatalf("expected 2 forwarded unit logs (ignoring traceback), got %d: %+v", len(cb.records), cb.records)
	}
	assertRecordedUnitLog(t, cb.records[0], "info", "found 3 items", "search_catalog", "call_42")
	if cb.records[0].ctx.Value(traceKey{}) != "trace-abc-123" {
		t.Fatalf("expected correlated invocation context on forwarded log record")
	}
	assertRecordedUnitLog(t, cb.records[1], "warning", "slow query", "search_catalog", "call_42")
}
