// Package sidecar hosts embedded native Harnest Loop runtimes over SidecarProtocol v1 reverse unit.invoke RPCs.
package sidecar

import (
	"context"
	"crypto/rand"
	"encoding/json"
	"fmt"
	"os"
	"strings"

	"harnest.dev/harnest/cmd/harnest-agent/goappbridge"
	"harnest.dev/harnest/internal/agentir"
	"harnest.dev/harnest/internal/embeddedapp"
	"harnest.dev/harnest/internal/goruntime"
	"harnest.dev/harnest/internal/goruntime/contract"
	"harnest.dev/harnest/internal/goruntime/hostops"
	"harnest.dev/harnest/internal/goruntime/procunit"
)

// handleLoopOp dispatches embedded runtime operations and their reverse calls.
func (s *Server) handleLoopOp(ctx context.Context, env Envelope) (any, *RPCError, bool) {
	// Running another agent here would leave it without the pack.
	if pack := s.cfg.Pack; pack != nil {
		return nil, &RPCError{Code: "unsupported_op", Message: fmt.Sprintf("%s only adds pack %s to ADK and LangGraph apps; make a Harnest agent with `%s init` and open its compiled folder", pack.Command, pack.Name, pack.Command)}, false
	}
	switch env.Op {
	case "loop.init":
		return wrapRPCResult(s.handleLoopInit(ctx, env.Params))
	// Only an explicit serve request opens a network listener.
	case "loop.serve":
		return wrapRPCResult(s.handleLoopServe(env.Params))
	// Offline cases run under an identity supplied by the embedding application.
	case "loop.evaluate":
		return wrapRPCResult(s.handleLoopEvaluate(ctx, env.Params))
	case "loop.run":
		return wrapRPCResult(s.handleLoopRun(ctx, env.ID, env.Params))
	case "loop.resume":
		return wrapRPCResult(s.handleLoopResume(ctx, env.ID, env.Params))
	case "loop.close":
		// Drain background jobs and callbacks before the host closes the reverse channel.
		s.replaceLoopRuntime(nil, "")
		return map[string]any{"ok": true}, nil, false
	case "loop.cancel":
		return wrapRPCResult(s.handleLoopCancel(env.Params))
	case "loop.host_call":
		return wrapRPCResult(s.handleLoopHostCall(ctx, env.Params))
	default:
		return s.handleLoopFeedbackOp(ctx, env)
	}
}

// handleLoopFeedbackOp dispatches direct programmatic feedback RPCs for embedded native runtimes.
func (s *Server) handleLoopFeedbackOp(ctx context.Context, env Envelope) (any, *RPCError, bool) {
	switch env.Op {
	case "loop.feedback_get":
		return wrapRPCResult(s.handleLoopFeedbackGet(ctx, env.Params))
	case "loop.feedback_submit":
		return wrapRPCResult(s.handleLoopFeedbackSubmit(ctx, env.Params))
	case "loop.feedback_delete":
		return wrapRPCResult(s.handleLoopFeedbackDelete(ctx, env.Params))
	default:
		return nil, &RPCError{Code: "unsupported_op", Message: fmt.Sprintf("unsupported sidecar op %q", env.Op)}, false
	}
}

// handleLoopFeedbackGet reads feedback state for one embedded turn without HTTP transport.
func (s *Server) handleLoopFeedbackGet(ctx context.Context, raw json.RawMessage) (contract.FeedbackStateResult, error) {
	var req contract.FeedbackGetRequest
	// Reject malformed parameters before touching feedback stores.
	if err := decodeParams(raw, &req); err != nil {
		return contract.FeedbackStateResult{}, err
	}
	rt, err := s.requireLoopRuntime()
	if err != nil {
		return contract.FeedbackStateResult{}, err
	}
	return rt.GetFeedback(ctx, req)
}

// handleLoopFeedbackSubmit validates and persists a user vote for one embedded turn without HTTP transport.
func (s *Server) handleLoopFeedbackSubmit(ctx context.Context, raw json.RawMessage) (contract.FeedbackStateResult, error) {
	var req contract.FeedbackSubmitRequest
	// Reject malformed parameters before invoking feedback hooks or persistence.
	if err := decodeParams(raw, &req); err != nil {
		return contract.FeedbackStateResult{}, err
	}
	rt, err := s.requireLoopRuntime()
	if err != nil {
		return contract.FeedbackStateResult{}, err
	}
	return rt.SubmitFeedback(ctx, req)
}

// handleLoopFeedbackDelete withdraws a user vote for one embedded turn without HTTP transport.
func (s *Server) handleLoopFeedbackDelete(ctx context.Context, raw json.RawMessage) (map[string]any, error) {
	var req contract.FeedbackDeleteRequest
	// Reject malformed parameters before modifying stored feedback state.
	if err := decodeParams(raw, &req); err != nil {
		return nil, err
	}
	rt, err := s.requireLoopRuntime()
	if err != nil {
		return nil, err
	}
	rev, err := rt.DeleteFeedback(ctx, req)
	if err != nil {
		return nil, err
	}
	return map[string]any{"revision": rev}, nil
}

// handleLoopEvaluate accepts JSON data only, never a client-supplied filesystem path.
func (s *Server) handleLoopEvaluate(ctx context.Context, raw json.RawMessage) (any, error) {
	var req goruntime.Evaluation
	// Reject malformed requests before touching the agent.
	if err := decodeParams(raw, &req); err != nil {
		return nil, err
	}
	rt, err := s.requireLoopRuntime()
	// No sidecar evaluation can run before initialization.
	if err != nil {
		return nil, err
	}
	return rt.Evaluate(ctx, req)
}

// handleLoopServe starts the common agent server without spawning a second runtime.
func (s *Server) handleLoopServe(raw json.RawMessage) (string, error) {
	var opts goruntime.ListenOptions
	// Reject malformed bind options before acquiring the runtime.
	if err := decodeParams(raw, &opts); err != nil {
		return "", err
	}
	rt, err := s.requireLoopRuntime()
	// The app must have completed validation and initialization.
	if err != nil {
		return "", err
	}
	return rt.Serve(opts, rt.Handler)
}

// handleLoopInit builds a live goruntime instance whose tools, tasks, crons, and hooks call back into the host process.
func (s *Server) handleLoopInit(ctx context.Context, raw json.RawMessage) (HelloResult, error) {
	var req LoopInitRequest
	if err := decodeParams(raw, &req); err != nil {
		return HelloResult{}, err
	}
	var opts goruntime.BuildOptions
	// Only the embedding host can opt in to local development routes.
	if err := req.Workspace.Configure(&opts); err != nil {
		return HelloResult{}, err
	}
	if req.Bundle != "" {
		return s.openLoopBundle(ctx, req, opts)
	}
	return s.openLiveLoop(ctx, req, opts)
}

// openLoopBundle starts an artifact without collecting unrelated live application registrations.
func (s *Server) openLoopBundle(ctx context.Context, req LoopInitRequest, opts goruntime.BuildOptions) (HelloResult, error) {
	// Never substitute a new set of workers.
	if len(req.Units) > 0 || len(req.App) > 0 {
		return HelloResult{}, fmt.Errorf("compile registrations into the bundle")
	}
	// A compiled bundle already includes its pack; reject redundant live Pack attachment.
	if strings.TrimSpace(req.Pack) != "" {
		return HelloResult{}, fmt.Errorf("a compiled bundle already includes its pack")
	}
	rt, err := embeddedapp.OpenBundle(ctx, req.Bundle, opts)
	if err != nil {
		return HelloResult{}, err
	}
	s.replaceLoopRuntime(rt, "")
	return s.handleHello(ctx)
}

// attachLoopPack opens and merges an optional company CLI Pack onto doc and opts for a live embedded sidecar runtime.
func attachLoopPack(ctx context.Context, packRef, baseDir string, doc *agentir.Document, opts *goruntime.BuildOptions) (*embeddedapp.PackAttachment, error) {
	// Skip Pack loading when no company CLI Pack was requested.
	if strings.TrimSpace(packRef) == "" {
		return nil, nil
	}
	packAtt, err := embeddedapp.OpenPack(ctx, packRef, baseDir)
	if err != nil {
		return nil, err
	}
	if err := packAtt.Apply(doc, opts); err != nil {
		_ = packAtt.Close()
		return nil, err
	}
	return packAtt, nil
}

// openLiveLoop builds an agent whose code runs in the host process.
func (s *Server) openLiveLoop(ctx context.Context, req LoopInitRequest, opts goruntime.BuildOptions) (HelloResult, error) {
	doc, hostTools, hostHooks, err := buildEmbeddedLoopDoc(req, s)
	if err != nil {
		return HelloResult{}, err
	}
	opts.EmbeddedIdentity = true
	opts.BindProvider = goappbridge.BindProvider
	opts.NativeGoTools = hostTools
	opts.HookUnits = hostHooks
	packAtt, err := attachLoopPack(ctx, req.Pack, req.BaseDir, doc, &opts)
	if err != nil {
		return HelloResult{}, err
	}
	if err := doc.ValidateDeep(); err != nil {
		if packAtt != nil {
			_ = packAtt.Close()
		}
		return HelloResult{}, err
	}
	stageDir, err := os.MkdirTemp("", "harnest-sidecar-loop-*")
	if err != nil {
		if packAtt != nil {
			_ = packAtt.Close()
		}
		return HelloResult{}, err
	}
	rt, err := goruntime.BuildFull(ctx, doc, stageDir, opts)
	if err != nil {
		if packAtt != nil {
			_ = packAtt.Close()
		}
		_ = os.RemoveAll(stageDir)
		return HelloResult{}, err
	}
	s.replaceLoopRuntime(rt, stageDir)
	return s.handleHello(ctx)
}

// replaceLoopRuntime swaps the active embedded loop runtime and releases any prior runtime instance.
func (s *Server) replaceLoopRuntime(rt *goruntime.WiredRuntime, stageDir string) {
	s.loopChange.Lock()
	defer s.loopChange.Unlock()
	s.mu.Lock()
	prevRT, prevDir := s.loopRuntime, s.loopStageDir
	// Stop new invocations but keep host calls available to draining jobs.
	s.loopRuntime, s.loopStageDir, s.draining = nil, "", prevRT
	s.mu.Unlock()
	closeRuntimeAndDir(prevRT, prevDir)
	s.mu.Lock()
	s.loopRuntime, s.loopStageDir, s.draining = rt, stageDir, nil
	s.mu.Unlock()
}

// buildEmbeddedLoopDoc converts a describe.app payload and host UnitDescriptors into an IR Document and reverse-call executors.
func buildEmbeddedLoopDoc(
	req LoopInitRequest,
	srv *Server,
) (*agentir.Document, map[string]contract.ToolExecutor, map[string]contract.HookExecutor, error) {
	var caps goappbridge.Capabilities
	parsed, err := agentir.DecodeApp(req.App, &caps)
	// Refuse fields that the folder compiler would also reject.
	if err != nil {
		return nil, nil, nil, fmt.Errorf("decode loop.init app IR: %w", err)
	}
	doc := *parsed
	// Host declarations enable the associated runtime services before validation.
	caps.EnableServices(&doc)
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
	doc.PrepareForUnits()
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
			// Steps and providers return arbitrary JSON, unlike phase listeners that return HookResponse.
			if doc.IsPrivateCallback(desc.Name) {
				hostTools[desc.Name] = &reverseUnitTool{srv: srv, mux: srv.mux, name: desc.Name, kind: "hook"}
				continue
			}
			hostHooks[desc.Name] = &reverseUnitHook{srv: srv, mux: srv.mux, name: desc.Name}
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
		Name:         desc.Name,
		Description:  optionalStrPtr(desc.Description),
		InputSchema:  desc.InputSchema,
		OutputSchema: desc.OutputSchema,
		Options:      desc.ToolOptions(0),
		Runtime:      rt,
	}
	doc.Tools[desc.Name] = spec
}

// registerEmbeddedTask adds one host-owned task descriptor to doc.Tasks.
func registerEmbeddedTask(doc *agentir.Document, desc procunit.UnitDescriptor, rt agentir.ToolRuntimeSpec) {
	if doc.Tasks == nil {
		doc.Tasks = make(map[string]agentir.TaskSpec)
	}
	doc.Tasks[desc.Name] = desc.TaskSpec(rt, 0)
}

// registerEmbeddedCron adds one host-owned cron descriptor to doc.Crons.
func registerEmbeddedCron(doc *agentir.Document, desc procunit.UnitDescriptor, rt agentir.ToolRuntimeSpec) {
	if doc.Crons == nil {
		doc.Crons = make(map[string]agentir.CronSpec)
	}
	doc.Crons[desc.Name] = desc.CronSpec(rt, 0)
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

// finalizeLoopTurnResult binds response IDs and registers completed embedded turns for programmatic feedback.
func finalizeLoopTurnResult(ctx context.Context, rt *goruntime.WiredRuntime, runID, userID, sessionID string, res contract.RunResult, err error) (contract.RunResult, error) {
	// Skip feedback registration when the turn failed before producing a result.
	if err != nil {
		return contract.RunResult{}, err
	}
	res.RunID = runID
	res.SessionID = sessionID
	rt.RecordDirectTurn(ctx, runID, userID, sessionID, res.Status)
	return res, nil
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
	// Mint a unique response ID when the caller omitted RunID so feedback can reference the turn.
	if runID == "" {
		runID = "resp_" + rand.Text()
	}
	turnCtx, cleanup := s.trackRun(ctx, runID)
	defer cleanup()

	turn := contract.RunRequest{RunID: runID, SessionID: req.SessionID, Input: req.Input, State: req.State, Metadata: req.Metadata, Principal: req.Principal}
	// Formatted requests carry complete output lines over the ordered event channel.
	if req.Format != "" {
		res, runErr := rt.RunFormatted(turnCtx, turn, req.Format, func(line string) error {
			return s.mux.WriteEvent(reqID, contract.StreamEvent{Type: "output.line", Data: map[string]any{"line": line}})
		})
		return finalizeLoopTurnResult(turnCtx, rt, runID, req.Principal.UserID, req.SessionID, res, runErr)
	}
	emit := s.buildEmitter(reqID, req.Stream)
	res, runErr := rt.Entrypoint.Run(goruntime.WithTurnEvents(turnCtx, emit), turn, emit)
	return finalizeLoopTurnResult(turnCtx, rt, runID, req.Principal.UserID, req.SessionID, res, runErr)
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
	// Mint a unique response ID when the caller omitted RunID so feedback can reference the resumed turn.
	if runID == "" {
		runID = "resp_" + rand.Text()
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
	turnCtx = goruntime.WithTurnEvents(turnCtx, emit)
	res, runErr := rt.Entrypoint.Resume(turnCtx, contract.ResumeRequest{
		RunID:          runID,
		SessionID:      req.SessionID,
		ContinuationID: req.ContinuationID,
		Reason:         req.Reason,
		State:          req.State,
		Payload:        payload,
		Principal:      req.Principal,
	}, emit)
	return finalizeLoopTurnResult(turnCtx, rt, runID, req.Principal.UserID, req.SessionID, res, runErr)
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
	s.mu.Lock()
	rt := s.loopRuntime
	// An in-flight lifecycle callback may still use its host during shutdown.
	if rt == nil {
		rt = s.draining
	}
	s.mu.Unlock()
	if rt == nil {
		return LoopHostCallReply{}, fmt.Errorf("embedded loop not initialized; call loop.init first")
	}
	active := s.resolveActiveCall(req)
	// The private correlation ID carries the original run's policy, identity and sinks.
	if active.ctx != nil {
		ctx = active.ctx
	} else if requiresActiveCall(req) {
		// Never downgrade an expired callback to an unauthenticated synthetic call.
		return LoopHostCallReply{ErrorKind: "invalid_call", ErrorMessage: "expired host callback"}, nil
	}
	active.CronWorker = (&reverseUnitTool{srv: s, mux: s.mux, name: contract.CronCallbackUnit, kind: "task"}).Execute
	out, errKind, errMsg := hostops.Dispatch(ctx, rt.Callbacks, active.ToolCallRequest, nil, req.Op, req.Args)
	// Return structured HostError fields instead of aborting the RPC when a host op fails or is missing.
	if errKind != "" {
		return LoopHostCallReply{OK: false, ErrorKind: errKind, ErrorMessage: errMsg}, nil
	}
	return LoopHostCallReply{OK: true, Value: out}, nil
}

// requiresActiveCall keeps the original standalone state APIs while rejecting forged turn context.
func requiresActiveCall(req LoopHostCallRequest) bool {
	// Private correlation IDs cannot be downgraded to unauthenticated callbacks.
	if strings.HasPrefix(strings.TrimSpace(req.CallID), "host_") {
		return true
	}
	// These operations depend on grants, identity or handles established by a live turn.
	switch req.Op {
	case "session.lease", "subagent.call", "skill.list", "skill.load_resource", "mcp.read_resource", "mcp.get_prompt", "resource.get":
		return true
	default:
		return false
	}
}

type activeCall struct {
	ctx context.Context
	contract.ToolCallRequest
}

// resolveActiveCall returns the in-flight ToolCallRequest matching req.CallID, or synthesizes one from req metadata.
func (s *Server) resolveActiveCall(req LoopHostCallRequest) activeCall {
	// Prefer the tracked in-flight ToolCallRequest so Principal and InvocationID remain authoritative.
	if trimmed := strings.TrimSpace(req.CallID); trimmed != "" {
		s.mu.Lock()
		active, ok := s.activeCalls[trimmed]
		s.mu.Unlock()
		if ok {
			return active
		}
	}
	return activeCall{ToolCallRequest: contract.ToolCallRequest{
		InvocationID: req.RunID,
		CallID:       req.CallID,
		SessionID:    req.SessionID,
		Principal:    req.Principal,
	}}
}

// trackToolCall assigns a private correlation ID without changing the application's tool call ID.
func (s *Server) trackToolCall(ctx context.Context, call contract.ToolCallRequest) (map[string]any, func()) {
	meta := buildReverseToolContext(call)
	hostops.PopulateExtendedWireCtx(ctx, call, meta)
	// Offline reverse-call tests do not install a server.
	if s == nil {
		return meta, func() {}
	}
	s.mu.Lock()
	key := "host_" + rand.Text()
	s.activeCalls[key] = activeCall{ctx, call}
	s.mu.Unlock()
	meta["host_call_id"] = key
	// Never let one concurrent call release another call's identity.
	return meta, func() {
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
	meta, cleanup := t.srv.trackToolCall(ctx, call)
	defer cleanup()
	reply, err := t.mux.Call(ctx, ReverseCall{
		Op:      "unit.invoke",
		Unit:    t.name,
		Kind:    t.kind,
		Input:   call.Input,
		Context: meta,
	})
	if err != nil {
		return contract.ToolCallResult{}, err
	}
	return mapReverseToolReply(reply), nil
}

// Resume sends unit.resume back to the host process with the approval decision and opaque suspension state.
func (t *reverseUnitTool) Resume(ctx context.Context, call contract.ToolCallRequest, approved bool, reason string, state map[string]any) (contract.ToolCallResult, error) {
	meta, cleanup := t.srv.trackToolCall(ctx, call)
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
		Context: meta,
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
		"principal":  call.Principal.UserID,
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
	srv  *Server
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
	meta, cleanup := h.srv.trackToolCall(ctx, contract.ToolCallRequest{InvocationID: req.InvocationID, CallID: req.CallID, SessionID: req.SessionID, Principal: req.Principal})
	defer cleanup()
	meta["phase"] = req.Phase
	reply, err := h.mux.Call(ctx, ReverseCall{
		Op:      "unit.invoke",
		Unit:    h.name,
		Kind:    "hook",
		Input:   input,
		Context: meta,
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
