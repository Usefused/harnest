// Package sidecar runs embedded Harnest agents, and adds a company's pack to ADK and LangGraph apps, over stdin and stdout.
package sidecar

import (
	"context"
	"encoding/json"
	"io"
	"os"
	"strings"
	"sync"

	"harnest.dev/harnest/internal/goruntime"
)

// Config configures a standalone SidecarProtocol server instance.
type Config struct {
	CLIVersion string
	// Pack is set in a company CLI.
	Pack *Pack
}

// Server answers requests for a pack or for one embedded agent.
type Server struct {
	cfg Config
	mux *Mux

	mu           sync.Mutex
	loopRuntime  *goruntime.WiredRuntime
	loopStageDir string
	activeRuns   map[string]context.CancelFunc
	loopChange   sync.Mutex
	draining     *goruntime.WiredRuntime
	activeCalls  map[string]activeCall

	packOpen sync.Mutex
	opened   *openedPack
}

// NewServer constructs a sidecar server.
func NewServer(cfg Config) *Server {
	return &Server{
		cfg:         cfg,
		activeRuns:  make(map[string]context.CancelFunc),
		activeCalls: make(map[string]activeCall),
	}
}

// Serve runs the NDJSON multiplexer until EOF, shutdown, or ctx cancellation, releasing all runtimes on exit.
func (s *Server) Serve(ctx context.Context, in io.Reader, out io.Writer) error {
	s.mux = NewMux(out)
	defer s.Close()
	return s.mux.Serve(ctx, in, s.handleRequest)
}

// Close stops the embedded agent and the pack.
func (s *Server) Close() {
	s.mu.Lock()
	for id, cancel := range s.activeRuns {
		cancel()
		delete(s.activeRuns, id)
	}
	loopRT, loopDir := s.loopRuntime, s.loopStageDir
	s.loopRuntime, s.loopStageDir = nil, ""
	s.mu.Unlock()
	closeRuntimeAndDir(loopRT, loopDir)
	s.closePack()
}

// closeRuntimeAndDir releases a WiredRuntime and removes its temporary folder.
func closeRuntimeAndDir(rt *goruntime.WiredRuntime, dir string) {
	if rt != nil {
		_ = rt.Close()
	}
	if dir != "" {
		_ = os.RemoveAll(dir)
	}
}

// handleRequest routes one decoded SidecarProtocol envelope to control, pack, or embedded-loop handlers.
func (s *Server) handleRequest(ctx context.Context, env Envelope) (any, *RPCError, bool) {
	switch env.Op {
	case "sidecar.hello":
		return wrapRPCResult(s.handleHello(ctx))
	case "sidecar.ping":
		return map[string]any{"ok": true}, nil, false
	case "sidecar.shutdown":
		return map[string]any{"ok": true}, nil, true
	case "pack.tool_call":
		return wrapRPCResult(s.handlePackToolCall(ctx, env.Params))
	case "pack.end_run":
		return wrapRPCResult(s.handleEndRun(ctx, env.Params))
	}
	if step, ok := policySteps[env.Op]; ok {
		return wrapRPCResult(s.handlePolicy(ctx, step, env.Params))
	}
	return s.handleLoopOp(ctx, env)
}

// wrapRPCResult converts a Go (result, error) return pair into a SidecarProtocol response tuple.
func wrapRPCResult(res any, err error) (any, *RPCError, bool) {
	if err != nil {
		return nil, &RPCError{Code: "sidecar_error", Message: err.Error()}, false
	}
	return res, nil, false
}

// handleHello reports the versions and, in a company CLI, what the pack contains.
func (s *Server) handleHello(ctx context.Context) (HelloResult, error) {
	out := HelloResult{Version: ProtocolVersion, CLIVersion: s.cfg.CLIVersion}
	if s.cfg.Pack == nil {
		return out, nil
	}
	detail, err := s.describePack(ctx)
	out.Pack = detail
	return out, err
}

// decodeParams unmarshals optional JSON request parameters into dst.
func decodeParams(raw json.RawMessage, dst any) error {
	trimmed := strings.TrimSpace(string(raw))
	if trimmed == "" || trimmed == "null" {
		return nil
	}
	return json.Unmarshal(raw, dst)
}
