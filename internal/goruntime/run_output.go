// Encodes text, JSON and NDJSON identically for the CLI and in-process or sidecar hosts.
package goruntime

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"sync"

	"harnest.dev/harnest/internal/goruntime/contract"
)

// RunFormatted runs one turn and writes complete lines including their newline terminators.
func (rt *WiredRuntime) RunFormatted(ctx context.Context, req contract.RunRequest, format string, write func(string) error) (contract.RunResult, error) {
	// Reject invalid formats before an agent can call tools.
	if format != "text" && format != "json" && format != "ndjson" {
		return contract.RunResult{}, fmt.Errorf("output must be text, json, or ndjson")
	}
	out := &lineWriter{write: write}
	var emit contract.EmitFunc
	// Only NDJSON includes incremental events before the terminal result.
	if format == "ndjson" {
		emit = out.event
	}
	res, err := rt.Entrypoint.Run(WithTurnEvents(ctx, emit), req, emit)
	// A transport error has no terminal result to render.
	if err != nil {
		return res, err
	}
	return res, out.finish(format, res)
}

type lineWriter struct {
	mu    sync.Mutex
	write func(string) error
	err   error
}

// event serializes concurrent tool events and retains the first write error.
func (out *lineWriter) event(ev contract.StreamEvent) {
	out.mu.Lock()
	defer out.mu.Unlock()
	// Do not append a partial stream after an unsuccessful write.
	if out.err == nil {
		out.err = out.jsonLine(ev)
	}
}

// jsonLine guarantees one wire object per output line even for multiline model text.
func (out *lineWriter) jsonLine(v any) error {
	raw, err := json.Marshal(v)
	// Invalid provider output must not look like a completed stream.
	if err != nil {
		return err
	}
	return out.write(string(raw) + "\n")
}

// finish delivers the terminal response before returning any CLI-compatible failure.
func (out *lineWriter) finish(format string, res contract.RunResult) error {
	out.mu.Lock()
	defer out.mu.Unlock()
	// Preserve an earlier transport or encoding failure.
	if out.err != nil {
		return out.err
	}
	// Text emits only a nonempty answer. JSON includes suspensions and diagnostics.
	if format != "text" {
		out.err = out.jsonLine(res)
	} else if res.Text != "" {
		out.err = out.write(res.Text + "\n")
	}
	// Both an output failure and the agent's terminal status matter to callers.
	if res.Status == contract.StatusFailed {
		return errors.Join(out.err, errors.New(res.ErrorMessage))
	}
	return out.err
}
