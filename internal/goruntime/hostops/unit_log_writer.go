// File unit_log_writer.go intercepts worker stderr lines formatted as "[call_id] LEVEL unit: message" and forwards them to OTLP log telemetry.
package hostops

import (
	"bytes"
	"context"
	"io"
	"strings"
	"sync"

	"harnest.dev/harnest/internal/goruntime/contract"
)

// ParseUnitLogLine parses the canonical worker stderr line "[call_id] LEVEL unit: message" emitted by Go, Python, and Node SDKs.
func ParseUnitLogLine(rawLine string) (callID, level, unitName, message string, ok bool) {
	line := strings.TrimRight(rawLine, "\r\n")
	// Require a leading bracketed call ID prefix so arbitrary traceback lines are left alone.
	if !strings.HasPrefix(line, "[") {
		return "", "", "", "", false
	}
	closeIdx := strings.IndexByte(line, ']')
	if closeIdx < 1 || closeIdx+2 >= len(line) || line[closeIdx+1] != ' ' {
		return "", "", "", "", false
	}
	callID = strings.TrimSpace(line[1:closeIdx])
	rest := line[closeIdx+2:]
	spaceIdx := strings.IndexByte(rest, ' ')
	if spaceIdx <= 0 || spaceIdx+1 >= len(rest) {
		return "", "", "", "", false
	}
	level = strings.ToLower(strings.TrimSpace(rest[:spaceIdx]))
	// Accept only canonical unit log severity labels to avoid misclassifying diagnostic banners.
	switch level {
	case "debug", "info", "warn", "warning", "error":
	default:
		return "", "", "", "", false
	}
	afterLevel := rest[spaceIdx+1:]
	colonIdx := strings.Index(afterLevel, ": ")
	if colonIdx <= 0 {
		return "", "", "", "", false
	}
	unitName = strings.TrimSpace(afterLevel[:colonIdx])
	message = afterLevel[colonIdx+2:]
	if unitName == "" {
		return "", "", "", "", false
	}
	return callID, level, unitName, message, true
}

// UnitLogWriter tees worker stderr bytes to an underlying buffer while forwarding parsed unit log lines to telemetry.
type UnitLogWriter struct {
	mu          sync.Mutex
	dst         io.Writer
	callbacksFn func() contract.HarnessCallbacks
	lookupCtx   func(callID string) context.Context
	buf         bytes.Buffer
}

// NewUnitLogWriter wraps dst and emits parsed unit log lines to callbacksFn()'s UnitLogCallbacks when wired.
func NewUnitLogWriter(
	dst io.Writer,
	callbacksFn func() contract.HarnessCallbacks,
	lookupCtx func(callID string) context.Context,
) *UnitLogWriter {
	return &UnitLogWriter{
		dst:         dst,
		callbacksFn: callbacksFn,
		lookupCtx:   lookupCtx,
	}
}

// Write copies p to the underlying stderr buffer and dispatches each complete unit log line to telemetry.
func (w *UnitLogWriter) Write(p []byte) (int, error) {
	if len(p) == 0 {
		return 0, nil
	}
	var lines []string
	var writeErr error
	w.mu.Lock()
	// Always preserve raw stderr bytes for existing crash diagnostics.
	if w.dst != nil {
		_, writeErr = w.dst.Write(p)
	}
	_, _ = w.buf.Write(p)
	for {
		data := w.buf.Bytes()
		nl := bytes.IndexByte(data, '\n')
		// Hold incomplete trailing fragments until the terminating newline arrives.
		if nl < 0 {
			break
		}
		lines = append(lines, string(data[:nl]))
		w.buf.Next(nl + 1)
	}
	// Cap buffered partial line length so pathological binary stderr cannot grow unbounded.
	if w.buf.Len() > 64*1024 {
		w.buf.Reset()
	}
	w.mu.Unlock()

	for _, line := range lines {
		w.dispatchLine(line)
	}
	return len(p), writeErr
}

// dispatchLine parses one stderr line and forwards recognized unit logs to UnitLogCallbacks with trace context.
func (w *UnitLogWriter) dispatchLine(line string) {
	callID, level, unitName, message, ok := ParseUnitLogLine(line)
	// Ignore non-unit stderr lines (such as stack traces or runtime startup banners).
	if !ok || w.callbacksFn == nil {
		return
	}
	cb := w.callbacksFn()
	logCB, ok := cb.(contract.UnitLogCallbacks)
	if !ok || logCB == nil {
		return
	}
	ctx := context.Background()
	// Attach the active invocation context when available so OTLP log records carry trace_id and span_id.
	if w.lookupCtx != nil {
		if found := w.lookupCtx(callID); found != nil {
			ctx = found
		}
	}
	attrs := map[string]any{
		"unit": unitName,
	}
	// Include call_id when non-empty for per-tool correlation alongside trace/span IDs.
	if callID != "" {
		attrs["call_id"] = callID
	}
	logCB.RecordUnitLog(ctx, level, message, attrs)
}

// ForwardUnitLogBytes parses complete lines from raw stderr bytes and forwards recognized unit logs using ctx.
func ForwardUnitLogBytes(ctx context.Context, cb contract.HarnessCallbacks, raw []byte) {
	// Skip parsing when no callbacks or stderr bytes are available.
	if len(raw) == 0 || cb == nil {
		return
	}
	logCB, ok := cb.(contract.UnitLogCallbacks)
	if !ok || logCB == nil {
		return
	}
	if ctx == nil {
		ctx = context.Background()
	}
	for _, line := range strings.Split(string(raw), "\n") {
		callID, level, unitName, message, matched := ParseUnitLogLine(line)
		// Forward only structured unit log lines to avoid exporting raw crash dumps as OTLP logs.
		if !matched {
			continue
		}
		attrs := map[string]any{"unit": unitName}
		if callID != "" {
			attrs["call_id"] = callID
		}
		logCB.RecordUnitLog(ctx, level, message, attrs)
	}
}
