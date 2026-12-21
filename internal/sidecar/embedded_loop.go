// Package sidecar hosts embedded native Harnest Loop runtimes over SidecarProtocol v1 reverse unit.invoke RPCs.
package sidecar

import (
	"context"
	"encoding/json"
	"fmt"
	"os"
	"strings"
	"time"

	"harnest.dev/harnest/internal/agentir"
	"harnest.dev/harnest/internal/goruntime"
	"harnest.dev/harnest/internal/goruntime/contract"
	"harnest.dev/harnest/internal/goruntime/hostops"
	"harnest.dev/harnest/internal/goruntime/procunit"
	"harnest.dev/harnest/internal/governance"
)

// handleLoopOp dispatches loop.init, loop.run, loop.resume, loop.cancel, and loop.host_call requests.
func (s *Server) handleLoopOp(ctx context.Context, env Envelope) (any, *RPCError, bool) {
	switch env.Op {
	case "loop.init":
		return wrapRPCResult(s.handleLoopInit(ctx, env.Params))
	case "loop.run":
		return wrapRPCResult(s.handleLoopRun(ctx, env.ID, env.Params))
	case "loop.resume":
		return wrapRPCResult(s.handleLoopResume(ctx, env.ID, env.Params))
	case "loop.cancel":
		return wrapRPCResult(s.handleLoopCancel(env.Params))
	case "loop.host_call":
		return wrapRPCResult(s.handleLoopHostCall(ctx, env.Params))
	default:
		return nil, &RPCError{Code: "unsupported_op", Message: fmt.Sprintf("unsupported sidecar op %q", env.Op)}, false
	}
}

// handleLoopInit builds a live goruntime instance whose tools, tasks, crons, and hooks call back into the host process.
func (s *Server) handleLoopInit(ctx context.Context, raw json.RawMessage) (HelloResult, error) {
	var req LoopInitRequest
	if err := decodeParams(raw, &req); err != nil {
		return HelloResult{}, err
	}
	doc, hostTools, hostHooks, err := buildEmbeddedLoopDoc(req, s)
	if err != nil {
		return HelloResult{}, err
	}
	composed, err := s.loadComposedPacks()
	if err != nil {
		return HelloResult{}, err
	}
	stageDir, err := os.MkdirTemp("", "harnest-sidecar-loop-*")
	if err != nil {
		return HelloResult{}, err
	}
	// Apply composed Packs non-relaxably ahead of all host-supplied agents, tools, and hooks.
	if err := governance.ApplyToDocument(ctx, doc, composed, stageDir); err != nil {
		_ = os.RemoveAll(stageDir)
		return HelloResult{}, err
	}
	if err := doc.ValidateDeep(); err != nil {
		_ = os.RemoveAll(stageDir)
		return HelloResult{}, err
	}
	rt, err := goruntime.BuildFull(ctx, doc, stageDir, goruntime.BuildOptions{
		NativeGoTools: hostTools,
		HookUnits:     hostHooks,
	})
	if err != nil {
		_ = os.RemoveAll(stageDir)
		return HelloResult{}, err
	}
	s.replaceLoopRuntime(rt, stageDir)
	return s.handleHello(ctx)
}

// replaceLoopRuntime swaps the active embedded loop runtime and releases any prior runtime instance.
func (s *Server) replaceLoopRuntime(rt *goruntime.WiredRuntime, stageDir string) {
	s.mu.Lock()
	prevRT, prevDir := s.loopRuntime, s.loopStageDir
	s.loopRuntime, s.loopStageDir = rt, stageDir
	s.mu.Unlock()
	closeRuntimeAndDir(prevRT, prevDir)
}

// buildEmbeddedLoopDoc converts a describe.app payload and host UnitDescriptors into an IR Document and reverse-call executors.
func buildEmbeddedLoopDoc(
	req LoopInitRequest,
	srv *Server,
) (*agentir.Document, map[string]contract.ToolExecutor, map[string]contract.HookExecutor, error) {
	var doc agentir.Document
	if len(strings.TrimSpace(string(req.App))) > 0 {
		if err := json.Unmarshal(req.App, &doc); err != nil {
			return nil, nil, nil, fmt.Errorf("decode loop.init app IR: %w", err)
		}
	}
	// Default required top-level IR metadata when host describe.app omits boilerplate fields.
	if strings.TrimSpace(doc.APIVersion) == "" {
		doc.APIVersion = agentir.APIVersion
	}
	if strings.TrimSpace(doc.Metadata.Name) == "" {
		doc.Metadata.Name = "embedded-app"
	}
	if doc.Runtime.Python.Packaging == "" {
		doc.Runtime.Python.Packaging = "none"
	}
	// Strip placeholder unit maps so descriptors bind cleanly to reverse-call executors.
	doc.Tools = nil
	doc.Tasks = nil
	doc.Crons = nil
	doc.Hooks = nil
	hostTools := make(map[string]contract.ToolExecutor)
	hostHooks := make(map[string]contract.HookExecutor)
	registerEmbeddedUnits(&doc, req.Units, srv, hostTools, hostHooks)
	return &doc, hostTools, hostHooks, nil
}

// registerEmbeddedUnits maps each host UnitDescriptor onto doc and binds its reverse unit.invoke executor.
func registerEmbeddedUnits(
	doc *agentir.Document,
	units []procunit.UnitDescriptor,
	srv *Server,
	hostTools map[string]contract.ToolExecutor,
	hostHooks map[string]contract.HookExecutor,
) {
	for _, desc := range units {
		kind := strings.ToLower(strings.TrimSpace(desc.Kind))
		if kind == "" {
			kind = "tool"
		}
		rtSpec := agentir.ToolRuntimeSpec{Kind: "native_go", Symbol: optionalStrPtr(desc.Name)}
		switch kind {
		case "task":
			registerEmbeddedTask(doc, desc, rtSpec)
			hostTools[desc.Name] = &reverseUnitTool{srv: srv, mux: srv.mux, name: desc.Name, kind: "task"}
		case "cron":
			registerEmbeddedCron(doc, desc, rtSpec)
			hostTools[desc.Name] = &reverseUnitTool{srv: srv, mux: srv.mux, name: desc.Name, kind: "cron"}
		case "hook":
			registerEmbeddedHook(doc, desc, rtSpec)
			hostHooks[desc.Name] = &reverseUnitHook{mux: srv.mux, name: desc.Name}
		default:
			registerEmbeddedTool(doc, desc, rtSpec)
			hostTools[desc.Name] = &reverseUnitTool{srv: srv, mux: srv.mux, name: desc.Name, kind: "tool"}
		}
	}
}

// registerEmbeddedTool adds one host-owned tool descriptor to doc.Tools.
func registerEmbeddedTool(doc *agentir.Document, desc procunit.UnitDescriptor, rt agentir.ToolRuntimeSpec) {
	if doc.Tools == nil {
		doc.Tools = make(map[string]agentir.ToolSpec)
	}
	spec := agentir.ToolSpec{
		Name:        desc.Name,
		Description: optionalStrPtr(desc.Description),
		InputSchema: desc.InputSchema,
		Options:     embeddedToolOptions(desc),
		Runtime:     rt,
	}
	doc.Tools[desc.Name] = spec
}

// embeddedToolOptions maps descriptor option keys into IR ToolOptionsSpec fields.
func embeddedToolOptions(desc procunit.UnitDescriptor) *agentir.ToolOptionsSpec {
	approval := desc.OptionString("approval")
	onDeny := desc.OptionString("on_deny")
	permission := desc.OptionString("permission")
	clientTool := desc.OptionBool("client_tool")
	privateInput := desc.OptionBool("private_input")
	durable := desc.OptionBool("durable")
	timeout := desc.OptionInt("timeout_seconds")
	// Omit options completely when the tool declared no policy or runtime modifiers.
	if !hasEmbeddedToolOptions(approval, onDeny, permission, clientTool, privateInput, durable, timeout) {
		return nil
	}
	opts := &agentir.ToolOptionsSpec{Durable: durable, ClientTool: clientTool, PrivateInput: privateInput}
	applyEmbeddedToolStrings(opts, approval, onDeny, permission)
	if timeout > 0 {
		opts.TimeoutSeconds = &timeout
	}
	return opts
}

// hasEmbeddedToolOptions reports whether any descriptor modifier should be serialized onto ToolOptionsSpec.
func hasEmbeddedToolOptions(approval, onDeny, permission string, clientTool, privateInput, durable bool, timeout int) bool {
	return approval != "" || onDeny != "" || permission != "" || clientTool || privateInput || durable || timeout > 0
}

// applyEmbeddedToolStrings copies non-empty approval, onDeny, and permission strings onto opts.
func applyEmbeddedToolStrings(opts *agentir.ToolOptionsSpec, approval, onDeny, permission string) {
	if approval != "" {
		opts.Approval = agentir.StringApproval(approval)
	}
	if onDeny != "" {
		opts.OnDeny = &onDeny
	}
	if permission != "" {
		opts.Permission = &permission
	}
}

// registerEmbeddedTask adds one host-owned task descriptor to doc.Tasks.
func registerEmbeddedTask(doc *agentir.Document, desc procunit.UnitDescriptor, rt agentir.ToolRuntimeSpec) {
	if doc.Tasks == nil {
		doc.Tasks = make(map[string]agentir.TaskSpec)
	}
	spec := agentir.TaskSpec{
		Name:        desc.Name,
		Description: optionalStrPtr(desc.Description),
		InputSchema: desc.InputSchema,
		Queue:       desc.OptionString("queue"),
		Durable:     desc.OptionBool("durable"),
		Runtime:     rt,
	}
	if timeout := desc.OptionInt("timeout_seconds"); timeout > 0 {
		spec.TimeoutSeconds = &timeout
	}
	doc.Tasks[desc.Name] = spec
}

// registerEmbeddedCron adds one host-owned cron descriptor to doc.Crons.
func registerEmbeddedCron(doc *agentir.Document, desc procunit.UnitDescriptor, rt agentir.ToolRuntimeSpec) {
	if doc.Crons == nil {
		doc.Crons = make(map[string]agentir.CronSpec)
	}
	spec := agentir.CronSpec{
		Name:        desc.Name,
		Description: optionalStrPtr(desc.Description),
		Schedule:    desc.OptionString("schedule"),
		Queue:       desc.OptionString("queue"),
		Durable:     desc.OptionBool("durable"),
		Runtime:     &rt,
	}
	if timeout := desc.OptionInt("timeout_seconds"); timeout > 0 {
		spec.TimeoutSeconds = &timeout
	}
	doc.Crons[desc.Name] = spec
}

// registerEmbeddedHook adds one host-owned lifecycle hook descriptor to doc.Hooks.
func registerEmbeddedHook(doc *agentir.Document, desc procunit.UnitDescriptor, rt agentir.ToolRuntimeSpec) {
	if doc.Hooks == nil {
		doc.Hooks = make(map[string]agentir.HookUnitSpec)
	}
	spec := agentir.HookUnitSpec{
		Name:        desc.Name,
		Description: optionalStrPtr(desc.Description),
		Runtime:     rt,
	}
	if timeout := desc.OptionInt("timeout_seconds"); timeout > 0 {
		spec.TimeoutSeconds = &timeout
	}
	doc.Hooks[desc.Name] = spec
}

// optionalStrPtr returns a pointer to the trimmed string, or nil when empty.
func optionalStrPtr(raw string) *string {
	trimmed := strings.TrimSpace(raw)
	if trimmed == "" {
		return nil
	}
	return &trimmed
}

// handleLoopRun executes one embedded Harnest Loop turn and streams live events when requested.
func (s *Server) handleLoopRun(ctx context.Context, reqID string, raw json.RawMessage) (contract.RunResult, error) {
	var req LoopRunRequest
	if err := decodeParams(raw, &req); err != nil {
		return contract.RunResult{}, err
	}
	rt, err := s.requireLoopRuntime()
	if err != nil {
		return contract.RunResult{}, err
	}
	runID := strings.TrimSpace(req.RunID)
	if runID == "" {
		runID = fmt.Sprintf("run_%d", time.Now().UnixNano())
	}
	turnCtx, cleanup := s.trackRun(ctx, runID)
	defer cleanup()

	emit := s.buildEmitter(reqID, req.Stream)
	return rt.Entrypoint.Run(turnCtx, contract.RunRequest{
		RunID:     runID,
		SessionID: req.SessionID,
		Input:     req.Input,
		Principal: req.Principal,
	}, emit)
}

// handleLoopResume resumes a suspended embedded Harnest Loop turn.
func (s *Server) handleLoopResume(ctx context.Context, reqID string, raw json.RawMessage) (contract.RunResult, error) {
	var req LoopResumeRequest
	if err := decodeParams(raw, &req); err != nil {
		return contract.RunResult{}, err
	}
	rt, err := s.requireLoopRuntime()
	if err != nil {
		return contract.RunResult{}, err
	}
	runID := strings.TrimSpace(req.RunID)
	if runID == "" {
		runID = fmt.Sprintf("run_%d", time.Now().UnixNano())
	}
	turnCtx, cleanup := s.trackRun(ctx, runID)
	defer cleanup()

	payload := req.Payload
	if payload == nil {
		payload = map[string]any{}
	}
	if req.Approved != nil {
		payload["approved"] = *req.Approved
	}
	emit := s.buildEmitter(reqID, req.Stream)
	return rt.Entrypoint.Resume(turnCtx, contract.ResumeRequest{
		RunID:          runID,
		SessionID:      req.SessionID,
		ContinuationID: req.ContinuationID,
		Reason:         req.Reason,
		State:          req.State,
		Payload:        payload,
		Principal:      req.Principal,
	}, emit)
}

// handleLoopCancel cancels an active embedded turn matching req.RunID.
func (s *Server) handleLoopCancel(raw json.RawMessage) (map[string]any, error) {
	var req LoopCancelRequest
	if err := decodeParams(raw, &req); err != nil {
		return nil, err
	}
	s.mu.Lock()
	cancel, ok := s.activeRuns[req.RunID]
	s.mu.Unlock()
	if ok {
		cancel()
	}
	return map[string]any{"ok": ok}, nil
}

// requireLoopRuntime returns the initialized embedded loop runtime or a clear error.
func (s *Server) requireLoopRuntime() (*goruntime.WiredRuntime, error) {
	s.mu.Lock()
	rt := s.loopRuntime
	s.mu.Unlock()
	if rt == nil {
		return nil, fmt.Errorf("embedded loop not initialized; call loop.init first")
	}
	return rt, nil
}

// trackRun registers a per-run cancellable context for loop.cancel support.
func (s *Server) trackRun(ctx context.Context, runID string) (context.Context, func()) {
	turnCtx, cancel := context.WithCancel(ctx)
	s.mu.Lock()
	s.activeRuns[runID] = cancel
	s.mu.Unlock()
	return turnCtx, func() {
		cancel()
		s.mu.Lock()
		delete(s.activeRuns, runID)
		s.mu.Unlock()
	}
}

// buildEmitter returns an EmitFunc streaming EventFrames when stream is true, or nil otherwise.
func (s *Server) buildEmitter(reqID string, stream bool) contract.EmitFunc {
	if !stream {
		return nil
	}
	return func(ev contract.StreamEvent) {
		_ = s.mux.WriteEvent(reqID, ev)
	}
}

// handleLoopHostCall routes embedded Ctx host helper operations (state, memory, journal, credentials) through hostops.
func (s *Server) handleLoopHostCall(ctx context.Context, raw json.RawMessage) (LoopHostCallReply, error) {
	var req LoopHostCallRequest
	if err := decodeParams(raw, &req); err != nil {
		return LoopHostCallReply{}, err
	}
	rt, err := s.requireLoopRuntime()
	if err != nil {
		return LoopHostCallReply{}, err
	}
	active := s.resolveActiveCall(req)
	out, errKind, errMsg := hostops.Dispatch(ctx, rt.Callbacks, active, nil, req.Op, req.Args)
	// Return structured HostError fields instead of aborting the RPC when a host op fails or is missing.
	if errKind != "" {
		return LoopHostCallReply{OK: false, ErrorKind: errKind, ErrorMessage: errMsg}, nil
	}
	return LoopHostCallReply{OK: true, Value: out}, nil
}

// resolveActiveCall returns the in-flight ToolCallRequest matching req.CallID, or synthesizes one from req metadata.
func (s *Server) resolveActiveCall(req LoopHostCallRequest) contract.ToolCallRequest {
	// Prefer the tracked in-flight ToolCallRequest so Principal and InvocationID remain authoritative.
	if trimmed := strings.TrimSpace(req.CallID); trimmed != "" {
		s.mu.Lock()
		active, ok := s.activeCalls[trimmed]
		s.mu.Unlock()
		if ok {
			return active
		}
	}
	return contract.ToolCallRequest{
		InvocationID: req.RunID,
		CallID:       req.CallID,
		SessionID:    req.SessionID,
		Principal:    req.Principal,
	}
}

// trackToolCall records an active reverse tool call for correlated loop.host_call lookups until the call returns.
func (s *Server) trackToolCall(call contract.ToolCallRequest) func() {
	key := strings.TrimSpace(call.CallID)
	// Skip tracking when the runtime omitted a call identifier.
	if s == nil || key == "" {
		return func() {}
	}
	s.mu.Lock()
	s.activeCalls[key] = call
	s.mu.Unlock()
	return func() {
		s.mu.Lock()
		delete(s.activeCalls, key)
		s.mu.Unlock()
	}
}

// Compile-time check ensuring reverseUnitTool supports mid-call suspension resume via unit.resume.
var _ contract.ResumableToolExecutor = (*reverseUnitTool)(nil)

// reverseUnitTool invokes a host-owned tool, task, or cron closure via SidecarProtocol reverse calls.
type reverseUnitTool struct {
	srv  *Server
	mux  *Mux
	name string
	kind string
}

// Execute sends unit.invoke back to the host process and maps output, effects, errors, or suspension.
func (t *reverseUnitTool) Execute(ctx context.Context, call contract.ToolCallRequest) (contract.ToolCallResult, error) {
	cleanup := t.srv.trackToolCall(call)
	defer cleanup()
	reply, err := t.mux.Call(ctx, ReverseCall{
		Op:      "unit.invoke",
		Unit:    t.name,
		Kind:    t.kind,
		Input:   call.Input,
		Context: buildReverseToolContext(call),
	})
	if err != nil {
		return contract.ToolCallResult{}, err
	}
	return mapReverseToolReply(reply), nil
}

// Resume sends unit.resume back to the host process with the approval decision and opaque suspension state.
func (t *reverseUnitTool) Resume(ctx context.Context, call contract.ToolCallRequest, approved bool, reason string, state map[string]any) (contract.ToolCallResult, error) {
	cleanup := t.srv.trackToolCall(call)
	defer cleanup()
	reply, err := t.mux.Call(ctx, ReverseCall{
		Op:   "unit.resume",
		Unit: t.name,
		Kind: t.kind,
		Input: map[string]any{
			"approved": approved,
			"reason":   reason,
			"state":    state,
		},
		Context: buildReverseToolContext(call),
	})
	if err != nil {
		return contract.ToolCallResult{}, err
	}
	return mapReverseToolReply(reply), nil
}

// buildReverseToolContext extracts the correlation metadata sent with unit.invoke and unit.resume frames.
func buildReverseToolContext(call contract.ToolCallRequest) map[string]any {
	return map[string]any{
		"run_id":     call.InvocationID,
		"call_id":    call.CallID,
		"session_id": call.SessionID,
	}
}

// mapReverseToolReply converts a host ReverseReply into contract.ToolCallResult including suspensions and effects.
func mapReverseToolReply(reply ReverseReply) contract.ToolCallResult {
	// Map host mid-call suspension directly onto goruntime SuspendInfo.
	if reply.Suspended != nil {
		return contract.ToolCallResult{
			Suspend: &contract.SuspendInfo{
				Reason:  "approval",
				Message: reply.Suspended.Message,
				State:   reply.Suspended.State,
			},
		}
	}
	if !reply.OK {
		msg := "host unit execution failed"
		if reply.Error != nil && reply.Error.Message != "" {
			msg = reply.Error.Message
		}
		return contract.ToolCallResult{IsErr: true, Error: msg}
	}
	return contract.ToolCallResult{Output: reply.Output, Effects: parseReverseEffects(reply.Effects)}
}

// parseReverseEffects converts optional reverse-call effect payloads (object or array) into contract.ToolEffects via hostops.
func parseReverseEffects(effects json.RawMessage) *contract.ToolEffects {
	// Skip decoding when the host unit recorded no deferred effects.
	if len(effects) == 0 {
		return nil
	}
	return hostops.ParseEffects(effects)
}

// reverseUnitHook invokes a host-owned @lifecycle hook closure via SidecarProtocol reverse call.
type reverseUnitHook struct {
	mux  *Mux
	name string
}

// HookCount reports 1 because each reverseUnitHook binds one named lifecycle hook unit.
func (h *reverseUnitHook) HookCount(string) int {
	return 1
}

// RunPhase sends the normalized HookRequest payload back to the host hook and decodes HookResponse mutations.
func (h *reverseUnitHook) RunPhase(ctx context.Context, req contract.HookRequest) (contract.HookResponse, error) {
	input := encodeHookInput(req)
	reply, err := h.mux.Call(ctx, ReverseCall{
		Op:    "unit.invoke",
		Unit:  h.name,
		Kind:  "hook",
		Input: input,
		Context: map[string]any{
			"phase":      req.Phase,
			"run_id":     req.InvocationID,
			"call_id":    req.CallID,
			"session_id": req.SessionID,
		},
	})
	if err != nil {
		return contract.HookResponse{}, err
	}
	if !reply.OK {
		msg := "host lifecycle hook failed"
		if reply.Error != nil && reply.Error.Message != "" {
			msg = reply.Error.Message
		}
		return contract.HookResponse{Error: msg}, nil
	}
	return decodeHookOutput(reply.Output), nil
}

// encodeHookInput normalizes HookRequest fields into a JSON object matching the unit hook contract.
func encodeHookInput(req contract.HookRequest) map[string]any {
	raw, err := json.Marshal(req)
	var out map[string]any
	if err == nil {
		_ = json.Unmarshal(raw, &out)
	}
	if out == nil {
		out = map[string]any{}
	}
	out["phase"] = req.Phase
	out["invocation_id"] = req.InvocationID
	out["session_id"] = req.SessionID
	out["call_id"] = req.CallID
	out["payload"] = req.Payload
	return out
}

// decodeHookOutput parses HookResponse mutation fields from a host hook return object.
func decodeHookOutput(output any) contract.HookResponse {
	m, ok := output.(map[string]any)
	// Ignore empty or non-object lifecycle hook return values.
	if !ok || len(m) == 0 {
		return contract.HookResponse{}
	}
	raw, err := json.Marshal(m)
	if err != nil {
		return contract.HookResponse{}
	}
	var resp contract.HookResponse
	if err := json.Unmarshal(raw, &resp); err != nil {
		return contract.HookResponse{}
	}
	return resp
}
