// Package sidecar hosts the Fused governance Pack runtime and policy.* / pack.tool_call RPC dispatch.
package sidecar

import (
	"context"
	"encoding/json"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"sort"
	"strings"
	"sync"

	"harnest.dev/harnest/internal/agentir"
	"harnest.dev/harnest/internal/goruntime"
	"harnest.dev/harnest/internal/goruntime/contract"
	"harnest.dev/harnest/internal/governance"
)

// Config configures a standalone SidecarProtocol server instance.
type Config struct {
	CLIVersion string
	PackDirs   []string
	BaseDir    string
}

// Server dispatches SidecarProtocol v1 requests across a shared Pack governance runtime and optional embedded loop runtime.
type Server struct {
	cfg Config
	mux *Mux

	mu           sync.Mutex
	composed     *governance.ComposedPolicy
	loadedPacks  []*governance.LoadedPack
	packRuntime  *goruntime.WiredRuntime
	packStageDir string
	loopRuntime  *goruntime.WiredRuntime
	loopStageDir string
	activeRuns   map[string]context.CancelFunc
	callSequence uint64
	loopChange   sync.Mutex
	draining     *goruntime.WiredRuntime
	activeCalls  map[string]contract.ToolCallRequest
}

// NewServer constructs a sidecar server configured with optional Pack directories and base working directory.
func NewServer(cfg Config) *Server {
	return &Server{
		cfg:         cfg,
		activeRuns:  make(map[string]context.CancelFunc),
		activeCalls: make(map[string]contract.ToolCallRequest),
	}
}

// Serve runs the NDJSON multiplexer until EOF, shutdown, or ctx cancellation, releasing all runtimes on exit.
func (s *Server) Serve(ctx context.Context, in io.Reader, out io.Writer) error {
	s.mux = NewMux(out)
	defer s.Close()
	return s.mux.Serve(ctx, in, s.handleRequest)
}

// Close tears down active embedded loop and Pack runtimes plus temporary staging directories.
func (s *Server) Close() {
	s.mu.Lock()
	for id, cancel := range s.activeRuns {
		cancel()
		delete(s.activeRuns, id)
	}
	loopRT, loopDir := s.loopRuntime, s.loopStageDir
	packRT, packDir := s.packRuntime, s.packStageDir
	s.loopRuntime, s.loopStageDir = nil, ""
	s.packRuntime, s.packStageDir = nil, ""
	s.mu.Unlock()
	closeRuntimeAndDir(loopRT, loopDir)
	closeRuntimeAndDir(packRT, packDir)
}

// closeRuntimeAndDir releases a WiredRuntime and removes its temporary Pack staging folder.
func closeRuntimeAndDir(rt *goruntime.WiredRuntime, dir string) {
	if rt != nil {
		_ = rt.Close()
	}
	if dir != "" {
		_ = os.RemoveAll(dir)
	}
}

// handleRequest routes one decoded SidecarProtocol envelope to control, policy, pack-tool, or embedded-loop handlers.
func (s *Server) handleRequest(ctx context.Context, env Envelope) (any, *RPCError, bool) {
	switch env.Op {
	case "sidecar.hello":
		return wrapRPCResult(s.handleHello(ctx))
	case "sidecar.ping":
		return map[string]any{"ok": true}, nil, false
	case "sidecar.shutdown":
		return map[string]any{"ok": true}, nil, true
	case "policy.before_invoke", "policy.after_invoke":
		return wrapRPCResult(s.handlePolicyInvoke(ctx, env.Op, env.Params))
	case "policy.before_tool":
		return wrapRPCResult(s.handlePolicyBeforeTool(ctx, env.Params))
	case "policy.after_tool":
		return wrapRPCResult(s.handlePolicyAfterTool(ctx, env.Params))
	case "policy.before_model":
		return wrapRPCResult(s.handlePolicyBeforeModel(ctx, env.Params))
	case "policy.after_model":
		return wrapRPCResult(s.handlePolicyAfterModel(ctx, env.Params))
	case "pack.tool_call":
		return wrapRPCResult(s.handlePackToolCall(ctx, env.Params))
	default:
		return s.handleLoopOp(ctx, env)
	}
}

// wrapRPCResult converts a Go (result, error) return pair into a SidecarProtocol response tuple.
func wrapRPCResult(res any, err error) (any, *RPCError, bool) {
	if err != nil {
		return nil, &RPCError{Code: "sidecar_error", Message: err.Error()}, false
	}
	return res, nil, false
}

// loadComposedPacks caches the first successful composition and retries failed loads on later requests.
func (s *Server) loadComposedPacks() (*governance.ComposedPolicy, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	// Only a completed policy or an intentionally empty configuration can skip loading.
	if s.composed != nil || len(s.cfg.PackDirs) == 0 {
		return s.composed, nil
	}
	loaded, err := governance.LoadPacks(s.cfg.PackDirs)
	// A broken manifest must keep blocking every runtime until it is repaired.
	if err != nil {
		return nil, err
	}
	composed, err := governance.Compose(loaded)
	// Conflicting packs must never leave a partial policy in the cache.
	if err != nil {
		return nil, err
	}
	// Publish matching metadata and rules together under the server lock.
	s.loadedPacks, s.composed = loaded, composed
	return composed, nil
}

// ensurePackRuntime builds a lightweight Pack-only goruntime instance once for policy.* and pack.tool_call RPCs.
func (s *Server) ensurePackRuntime(ctx context.Context) (*goruntime.WiredRuntime, error) {
	composed, err := s.loadComposedPacks()
	if err != nil {
		return nil, err
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.packRuntime != nil {
		return s.packRuntime, nil
	}
	doc := syntheticSidecarDoc()
	stageDir, err := os.MkdirTemp("", "harnest-sidecar-pack-*")
	if err != nil {
		return nil, err
	}
	// Apply composed Pack policies and stage Go/WASM/Python Pack hooks onto the stub document.
	if err := governance.ApplyToDocument(ctx, doc, composed, stageDir); err != nil {
		_ = os.RemoveAll(stageDir)
		return nil, err
	}
	rt, err := goruntime.BuildFull(ctx, doc, stageDir, goruntime.BuildOptions{})
	if err != nil {
		_ = os.RemoveAll(stageDir)
		return nil, err
	}
	s.packRuntime = rt
	s.packStageDir = stageDir
	return rt, nil
}

// syntheticSidecarDoc constructs the minimal valid IR document backing Pack-only policy evaluation.
func syntheticSidecarDoc() *agentir.Document {
	instr := "Sidecar governance runtime."
	return &agentir.Document{
		APIVersion: agentir.APIVersion,
		Metadata:   agentir.Metadata{Name: "sidecar"},
		Entrypoint: agentir.Entrypoint{Kind: "agent", ID: "sidecar"},
		Models: map[string]agentir.ModelSpec{
			"default": {Provider: "openai", Model: "gpt-4o", APIStyle: "chat_completions"},
		},
		Agents: map[string]agentir.AgentSpec{
			"sidecar": {
				Name:        "sidecar",
				Model:       "default",
				Instruction: &agentir.InstructionSpec{Inline: &instr},
			},
		},
		Runtime: agentir.RuntimeSpec{
			Python: agentir.PythonRuntimeSpec{Packaging: "none"},
		},
	}
}

// activeGovernanceRuntime prefers the initialized embedded loop runtime and falls back to the standalone Pack runtime.
func (s *Server) activeGovernanceRuntime(ctx context.Context) (*goruntime.WiredRuntime, error) {
	s.mu.Lock()
	loopRT := s.loopRuntime
	s.mu.Unlock()
	if loopRT != nil {
		return loopRT, nil
	}
	return s.ensurePackRuntime(ctx)
}

// handleHello initializes the Pack runtime and advertises protocol version, packs, and pack tools.
func (s *Server) handleHello(ctx context.Context) (HelloResult, error) {
	rt, err := s.activeGovernanceRuntime(ctx)
	if err != nil {
		return HelloResult{}, err
	}
	out := HelloResult{
		Version:     ProtocolVersion,
		CLIVersion:  s.cfg.CLIVersion,
		PackDetails: s.buildPackHelloDetails(),
		PackTools:   collectPackToolSchemas(rt.Document),
	}
	if rt.Document.Runtime.Governance != nil {
		out.HasGovernance = true
		out.Packs = append([]agentir.GovernancePackRef(nil), rt.Document.Runtime.Governance.Packs...)
	}
	return out, nil
}

// buildPackHelloDetails returns per-pack directory, package, and pack.py descriptors for Python/Node hosts.
func (s *Server) buildPackHelloDetails() []PackHelloDetail {
	s.mu.Lock()
	packs := append([]*governance.LoadedPack(nil), s.loadedPacks...)
	s.mu.Unlock()
	if len(packs) == 0 {
		return nil
	}
	details := make([]PackHelloDetail, 0, len(packs))
	for _, p := range packs {
		enforcement := ""
		// Prefer each pack's declared enforcement mode when present.
		if p.Manifest.Governance != nil {
			enforcement = strings.TrimSpace(p.Manifest.Governance.Enforcement)
		}
		details = append(details, PackHelloDetail{
			Name:        p.Manifest.Name,
			Version:     p.Manifest.Version,
			Dir:         p.Dir,
			Digest:      p.Digest,
			Enforcement: enforcement,
			Packages:    append([]string(nil), p.Manifest.Packages...),
			HasPackPy:   p.HasPackPy,
			WheelsDir:   findPackWheelsDir(p.Dir),
		})
	}
	return details
}

// findPackWheelsDir locates bundled wheels in either stamped-binary sibling layout or pack-local layout.
func findPackWheelsDir(packDir string) string {
	// Stamped binaries materialize wheels alongside pack/ at <cache>/wheels.
	sibling := filepath.Join(filepath.Dir(packDir), "wheels")
	if info, err := os.Stat(sibling); err == nil && info.IsDir() {
		return sibling
	}
	// Source packs may store local wheels inside <packDir>/wheels.
	local := filepath.Join(packDir, "wheels")
	if info, err := os.Stat(local); err == nil && info.IsDir() {
		return local
	}
	return ""
}

// collectPackToolSchemas returns deterministic descriptors for all non-internal Pack tools on doc.
func collectPackToolSchemas(doc *agentir.Document) []PackToolSchema {
	if doc == nil || len(doc.Tools) == 0 {
		return nil
	}
	names := make([]string, 0, len(doc.Tools))
	for name := range doc.Tools {
		names = append(names, name)
	}
	sort.Strings(names)
	out := make([]PackToolSchema, 0, len(names))
	for _, name := range names {
		spec := doc.Tools[name]
		// Exclude internal Pack hooks and host-owned embedded closures so pack_tools reports only Pack-contributed tools.
		if strings.HasPrefix(name, "_pack_") || spec.Runtime.Kind == "native_go" {
			continue
		}
		desc := ""
		if spec.Description != nil {
			desc = *spec.Description
		}
		out = append(out, PackToolSchema{Name: spec.Name, Description: desc, InputSchema: spec.InputSchema})
	}
	return out
}

// runPolicyPhase dispatches a HookRequest against the active runtime's hook chain.
func (s *Server) runPolicyPhase(ctx context.Context, req contract.HookRequest) (contract.HookResponse, bool, error, error) {
	rt, err := s.activeGovernanceRuntime(ctx)
	if err != nil {
		return contract.HookResponse{}, false, err, nil
	}
	// Short-circuit allow when no governance policy or hooks are active.
	if rt.Hooks == nil {
		return contract.HookResponse{}, false, nil, nil
	}
	out, hookErr := rt.Hooks.RunPhase(ctx, req)
	return out, true, nil, hookErr
}

// handlePolicyInvoke evaluates policy.before_invoke and policy.after_invoke.
func (s *Server) handlePolicyInvoke(ctx context.Context, op string, raw json.RawMessage) (PolicyInvokeReply, error) {
	var req PolicyInvokeRequest
	if err := decodeParams(raw, &req); err != nil {
		return PolicyInvokeReply{}, err
	}
	phase := contract.PhaseBeforeInvoke
	payload := map[string]any{"input": req.Input}
	// Switch payload and phase for post-invocation audit/rewrite checks.
	if op == "policy.after_invoke" {
		phase = contract.PhaseAfterInvoke
		payload = map[string]any{"text": req.Text, "output": req.Output, "error": req.Error}
	}
	resp, active, rtErr, hookErr := s.runPolicyPhase(ctx, contract.HookRequest{
		Phase:        phase,
		Framework:    req.Framework,
		AgentName:    req.AgentName,
		InvocationID: req.RunID,
		SessionID:    req.SessionID,
		Principal:    req.Principal,
		Payload:      payload,
	})
	if rtErr != nil || !active {
		return PolicyInvokeReply{Decision: governance.DecisionAllow}, rtErr
	}
	if reason := firstPolicyReason(resp, hookErr); reason != "" {
		return PolicyInvokeReply{Decision: governance.DecisionDeny, Reason: reason}, nil
	}
	out := PolicyInvokeReply{
		Decision:        governance.DecisionAllow,
		RewrittenInput:  resp.RewrittenInput,
		RewrittenOutput: resp.RewrittenOutput,
	}
	if resp.ShortCircuitText != nil {
		out.ShortCircuitText = *resp.ShortCircuitText
	}
	return out, nil
}

// handlePolicyBeforeTool evaluates declarative governance and Pack before_tool hooks.
func (s *Server) handlePolicyBeforeTool(ctx context.Context, raw json.RawMessage) (PolicyBeforeToolReply, error) {
	var req PolicyBeforeToolRequest
	if err := decodeParams(raw, &req); err != nil {
		return PolicyBeforeToolReply{}, err
	}
	resp, active, rtErr, hookErr := s.runPolicyPhase(ctx, contract.HookRequest{
		Phase:        contract.PhaseBeforeTool,
		Framework:    req.Framework,
		AgentName:    req.AgentName,
		InvocationID: req.RunID,
		SessionID:    req.SessionID,
		CallID:       req.CallID,
		Principal:    req.Principal,
		Payload:      map[string]any{"tool": req.Tool, "name": req.Tool, "args": req.Args},
	})
	if rtErr != nil {
		return PolicyBeforeToolReply{}, rtErr
	}
	if !active {
		return PolicyBeforeToolReply{Decision: governance.DecisionAllow}, nil
	}
	// Convert hook execution errors into structured tell_model denials.
	if hookErr != nil {
		return PolicyBeforeToolReply{Decision: governance.DecisionDeny, Reason: hookErr.Error(), OnDeny: "tell_model"}, nil
	}
	return hookResponseToBeforeToolReply(resp), nil
}

// hookResponseToBeforeToolReply converts a chained HookResponse into a PolicyBeforeToolReply.
func hookResponseToBeforeToolReply(resp contract.HookResponse) PolicyBeforeToolReply {
	onDeny := "tell_model"
	if v, ok := resp.Payload["on_deny"].(string); ok && v != "" {
		onDeny = v
	}
	// Surface explicit hook errors as immediate denials.
	if resp.Error != "" {
		return PolicyBeforeToolReply{Decision: governance.DecisionDeny, Reason: resp.Error, OnDeny: onDeny}
	}
	if dec, ok := resp.Payload["governance_decision"].(string); ok && dec != "" && dec != governance.DecisionAllow {
		prompt, _ := resp.Payload["approval_prompt"].(string)
		return PolicyBeforeToolReply{Decision: dec, ApprovalPrompt: prompt, OnDeny: onDeny}
	}
	modified, _ := resp.Payload["modified_args"].(map[string]any)
	return PolicyBeforeToolReply{Decision: governance.DecisionAllow, ModifiedArgs: modified}
}

// handlePolicyAfterTool runs Pack after_tool hooks for audit logging and output redaction.
func (s *Server) handlePolicyAfterTool(ctx context.Context, raw json.RawMessage) (PolicyAfterToolReply, error) {
	var req PolicyAfterToolRequest
	if err := decodeParams(raw, &req); err != nil {
		return PolicyAfterToolReply{}, err
	}
	resp, active, rtErr, hookErr := s.runPolicyPhase(ctx, contract.HookRequest{
		Phase:        contract.PhaseAfterTool,
		Framework:    req.Framework,
		AgentName:    req.AgentName,
		InvocationID: req.RunID,
		SessionID:    req.SessionID,
		CallID:       req.CallID,
		Principal:    req.Principal,
		Payload:      map[string]any{"tool": req.Tool, "name": req.Tool, "args": req.Args, "result": req.Result, "error": req.Error},
	})
	if rtErr != nil || !active || hookErr != nil {
		return PolicyAfterToolReply{}, firstErr(rtErr, hookErr)
	}
	out := PolicyAfterToolReply{Drop: resp.DropEvent, RewrittenResult: resp.RewrittenOutput}
	// Support legacy payload-level rewritten_result when RewrittenOutput is absent.
	if out.RewrittenResult == nil {
		out.RewrittenResult = resp.Payload["rewritten_result"]
	}
	return out, nil
}

// handlePolicyBeforeModel evaluates model allowlists, budgets, hidden tools, and before_model hooks.
func (s *Server) handlePolicyBeforeModel(ctx context.Context, raw json.RawMessage) (PolicyBeforeModelReply, error) {
	var req PolicyBeforeModelRequest
	if err := decodeParams(raw, &req); err != nil {
		return PolicyBeforeModelReply{}, err
	}
	resp, active, rtErr, hookErr := s.runPolicyPhase(ctx, contract.HookRequest{
		Phase:        contract.PhaseBeforeModel,
		Framework:    req.Framework,
		AgentName:    req.AgentName,
		InvocationID: req.RunID,
		SessionID:    req.SessionID,
		Principal:    req.Principal,
		Payload:      map[string]any{"provider": req.Provider, "model": req.Model, "tools": req.Tools},
	})
	if rtErr != nil || !active {
		return PolicyBeforeModelReply{Decision: governance.DecisionAllow}, rtErr
	}
	if reason := firstPolicyReason(resp, hookErr); reason != "" {
		return PolicyBeforeModelReply{Decision: governance.DecisionDeny, Reason: reason}, nil
	}
	return PolicyBeforeModelReply{
		Decision:         governance.DecisionAllow,
		ModelOverride:    resp.ModelOverride,
		HideTools:        resp.HideTools,
		SystemDirectives: resp.SystemDirectives,
	}, nil
}

// handlePolicyAfterModel records token usage and runs Pack after_model hooks.
func (s *Server) handlePolicyAfterModel(ctx context.Context, raw json.RawMessage) (PolicyAfterModelReply, error) {
	var req PolicyAfterModelRequest
	if err := decodeParams(raw, &req); err != nil {
		return PolicyAfterModelReply{}, err
	}
	resp, active, rtErr, hookErr := s.runPolicyPhase(ctx, contract.HookRequest{
		Phase:        contract.PhaseAfterModel,
		Framework:    req.Framework,
		AgentName:    req.AgentName,
		InvocationID: req.RunID,
		SessionID:    req.SessionID,
		Principal:    req.Principal,
		Payload: map[string]any{
			"provider":      req.Provider,
			"model":         req.Model,
			"input_tokens":  req.InputTokens,
			"output_tokens": req.OutputTokens,
			"text":          req.Text,
		},
	})
	if rtErr != nil || !active {
		return PolicyAfterModelReply{Decision: governance.DecisionAllow}, rtErr
	}
	if reason := firstPolicyReason(resp, hookErr); reason != "" {
		return PolicyAfterModelReply{Decision: governance.DecisionDeny, Reason: reason}, nil
	}
	rewritten, _ := resp.RewrittenOutput.(string)
	return PolicyAfterModelReply{Decision: governance.DecisionAllow, RewrittenOutput: rewritten}, nil
}

// handlePackToolCall executes one Pack-contributed tool by name on the active runtime.
func (s *Server) handlePackToolCall(ctx context.Context, raw json.RawMessage) (any, error) {
	var req PackToolCallRequest
	if err := decodeParams(raw, &req); err != nil {
		return nil, err
	}
	rt, err := s.activeGovernanceRuntime(ctx)
	if err != nil {
		return nil, err
	}
	exec, ok := rt.Tools[req.Name]
	if !ok || exec == nil {
		return nil, fmt.Errorf("unknown pack tool %q", req.Name)
	}
	res, err := exec.Execute(ctx, contract.ToolCallRequest{
		InvocationID: req.RunID,
		CallID:       req.CallID,
		SessionID:    req.SessionID,
		Name:         req.Name,
		Input:        req.Args,
		Principal:    req.Principal,
	})
	if err != nil {
		return nil, err
	}
	if res.IsErr {
		return nil, fmt.Errorf("pack tool %q failed: %s", req.Name, res.Error)
	}
	return res.Output, nil
}

// decodeParams unmarshals optional JSON request parameters into dst.
func decodeParams(raw json.RawMessage, dst any) error {
	trimmed := strings.TrimSpace(string(raw))
	if trimmed == "" || trimmed == "null" {
		return nil
	}
	return json.Unmarshal(raw, dst)
}

// firstPolicyReason extracts a denial reason from either a hook execution error or HookResponse.Error.
func firstPolicyReason(resp contract.HookResponse, err error) string {
	if err != nil {
		return err.Error()
	}
	return resp.Error
}

// firstErr returns the first non-nil error in errs.
func firstErr(errs ...error) error {
	for _, err := range errs {
		if err != nil {
			return err
		}
	}
	return nil
}
