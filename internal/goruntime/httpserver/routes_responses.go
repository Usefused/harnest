// Package httpserver response routes serve the v0.5.1 POST /responses JSON and SSE contract,
// GET /responses/{responseId} polling, and the shared turn execution, framing, and receipt helpers.
package httpserver

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"strings"
	"sync"
	"time"

	"harnest.dev/harnest/internal/goruntime/assets"
	"harnest.dev/harnest/internal/goruntime/contract"
	"harnest.dev/harnest/internal/goruntime/evals"
)

var (
	errContinuationNotFound  = errors.New("continuation not found")
	errReasonMismatch        = errors.New("continuation reason mismatch")
	errContinuationCancelled = errors.New("continuation cancelled")
)

// noCustomerFacingOutput is the v0.5.1 NoCustomerFacingOutputError message for empty completions.
const noCustomerFacingOutput = "Agent completed without customer-facing output"

// mountResponseRoutes registers /responses, polling, and interactive continuation resume routes.
func (s *Server) mountResponseRoutes() {
	s.mux.HandleFunc("POST /responses", s.handleResponses)
	s.mux.HandleFunc("GET /responses/{id}", s.handleGetResponse)
	s.mux.HandleFunc("POST /approvals/{id}", s.handleApprovalResume)
	s.mux.HandleFunc("POST /client-tools/{id}", s.handleClientToolResume)
}

// parsedResponseReq carries one validated turn request across HTTP, SSE, Live, AG-UI, and resume paths.
type parsedResponseReq struct {
	RunID          string
	SessionID      string
	RequestID      *string
	Input          any
	modelInput     []contract.ContentPart
	Stream         bool
	State          map[string]any
	Metadata       map[string]any
	ContinuationID string
	Reason         string
	Payload        map[string]any
}

// handleResponses validates the strict v0.5.1 envelope and replies with one JSON receipt or an SSE stream.
func (s *Server) handleResponses(w http.ResponseWriter, r *http.Request) {
	principal, ok := s.authenticate(w, r)
	// Abort if authentication fails.
	if !ok {
		return
	}
	raw, ok := s.readJSONObject(w, r)
	// readJSONObject already wrote 400, 413, or 415.
	if !ok {
		return
	}
	req, valid := s.parseResponseRequest(r.Context(), raw)
	// Any envelope violation maps to the single v0.5.1 validation error.
	if !valid {
		writeErrorJSON(w, http.StatusBadRequest, "Invalid response request")
		return
	}
	prior, ok := s.checkSessionAccess(w, r, req.SessionID, principal)
	// Abort if the session belongs to another principal.
	if !ok {
		return
	}
	// Resolve attachments before auto-creation, tracing, or committing streaming headers.
	if !s.prepareHTTPContent(w, r, principal, &req) {
		return
	}
	// Run session policy hooks on auto-created sessions before starting turn execution.
	if !s.ensureAutoSessionForTurn(w, r, req.SessionID, req.Metadata, principal) {
		return
	}
	release, acquired := s.acquireSlot(r.Context())
	// Stop when the caller disconnected while waiting for server capacity.
	if !acquired {
		writeErrorJSON(w, http.StatusServiceUnavailable, "server busy or request cancelled")
		return
	}
	defer release()
	// Route streaming requests through the incremental SSE encoder.
	if req.Stream {
		s.serveResponseSSE(w, r, principal, req, prior)
		return
	}
	s.serveResponseJSON(w, r, principal, req, prior)
}

// parseResponseRequest validates the strict ResponseRequest envelope {input, sessionId, stream, metadata}.
func (s *Server) parseResponseRequest(ctx context.Context, raw map[string]any) (parsedResponseReq, bool) {
	// The envelope forbids unknown keys (pydantic extra="forbid").
	if !hasOnlyKeys(raw, "input", "sessionId", "stream", "metadata") {
		return parsedResponseReq{}, false
	}
	input, ok := s.validResponseInput(raw)
	// Input is required and must satisfy the entrypoint's input contract.
	if !ok {
		return parsedResponseReq{}, false
	}
	sessionID, ok := optionalNonEmptyString(raw, "sessionId")
	// An explicit sessionId must be a non-blank string; null means "create a new session".
	if !ok {
		return parsedResponseReq{}, false
	}
	stream, ok := optionalBool(raw, "stream")
	// Strict mode rejects non-boolean stream flags.
	if !ok {
		return parsedResponseReq{}, false
	}
	meta, ok := optionalObject(raw, "metadata")
	// Metadata, when present, must be a JSON object.
	if !ok {
		return parsedResponseReq{}, false
	}
	return parsedResponseReq{
		RunID:     newResponseID(),
		SessionID: firstNonEmptyStr(sessionID, newUUIDHex()),
		Input:     input,
		Stream:    stream,
		Metadata:  normalizeMetaWithTrace(ctx, meta),
	}, true
}

// validResponseInput accepts chat text or ordered parts and preserves authored input schemas.
func (s *Server) validResponseInput(raw map[string]any) (any, bool) {
	input, present := raw["input"]
	// The input field is required by every v0.5.1 response request model.
	if !present || input == nil {
		return nil, false
	}
	// Entrypoints with an authored input schema accept structured input under "input".
	if !s.chatEntrypoint() {
		return input, true
	}
	// Defer part validation until the authenticated session is known.
	if items, ok := input.([]any); ok {
		return input, len(items) > 0
	}
	text, isString := input.(string)
	return text, isString && strings.TrimSpace(text) != ""
}

// chatEntrypoint reports whether an agent uses the built-in chat content contract.
func (s *Server) chatEntrypoint() bool {
	// Graphs and units define their own input.
	if s.doc.Entrypoint.Kind != "agent" {
		return false
	}
	spec, ok := s.doc.Agents[s.doc.Entrypoint.ID]
	return !ok || len(spec.InputSchema) == 0
}

// prepareContent gives all transports the same safe input for traces, evaluation and persistence.
func (s *Server) prepareContent(ctx context.Context, principal contract.Principal, req *parsedResponseReq) error {
	// Leave application-specific JSON inputs under the control of the declared schema.
	if !s.chatEntrypoint() {
		return nil
	}
	// AG-UI supports direct input as well as messages. Never stringify an unvalidated object there.
	if _, ok := req.Input.(string); ok || req.Input == nil {
		return nil
	}
	items, ok := req.Input.([]any)
	// Only a structured message array may carry chat attachments.
	if !ok {
		return errors.New("invalid message content")
	}
	parts, err := assets.ResolveParts(ctx, items, s.assets, req.SessionID, principal.UserID)
	// Never fall back to stringifying an invalid attachment.
	if err != nil {
		return err
	}
	req.Input = assets.HistoryParts(parts)
	// A resume uses its checkpoint and must not retain a second copy of user media.
	if req.ContinuationID == "" {
		req.modelInput = parts
	}
	return nil
}

// prepareHTTPContent rejects invalid or inaccessible parts before starting JSON or SSE output.
func (s *Server) prepareHTTPContent(w http.ResponseWriter, r *http.Request, principal contract.Principal, req *parsedResponseReq) bool {
	err := s.prepareContent(r.Context(), principal, req)
	// Preserve the same ownership-hiding failure as the download route.
	if errors.Is(err, assets.ErrNotFound) {
		writeErrorJSON(w, http.StatusNotFound, err.Error())
		return false
	}
	// Avoid including untrusted values in validation errors or traces.
	if err != nil {
		writeErrorJSON(w, http.StatusBadRequest, "Invalid message content")
		return false
	}
	return true
}

// optionalNonEmptyString reads an optional string field that must be non-blank when present and non-null.
func optionalNonEmptyString(raw map[string]any, key string) (string, bool) {
	value, present := raw[key]
	// Absent and null values both mean "not supplied".
	if !present || value == nil {
		return "", true
	}
	text, isString := value.(string)
	return text, isString && strings.TrimSpace(text) != ""
}

// optionalBool reads an optional strict boolean field.
func optionalBool(raw map[string]any, key string) (bool, bool) {
	value, present := raw[key]
	// Absent booleans default to false.
	if !present {
		return false, true
	}
	flag, isBool := value.(bool)
	return flag, isBool
}

// optionalObject reads an optional JSON object field, defaulting to an empty map.
func optionalObject(raw map[string]any, key string) (map[string]any, bool) {
	value, present := raw[key]
	// Absent objects default to {}.
	if !present {
		return map[string]any{}, true
	}
	obj, isObject := value.(map[string]any)
	return obj, isObject
}

// normalizeMetaWithTrace copies metadata and injects the active traceparent when telemetry is enabled.
func normalizeMetaWithTrace(ctx context.Context, src map[string]any) map[string]any {
	meta := nonNilMapCopy(src)
	// Attach W3C traceparent when telemetry middleware populated it on ctx.
	if tp := traceparentFromContext(ctx); tp != "" {
		meta["traceparent"] = tp
	}
	return meta
}

// serveResponseJSON executes a synchronous turn and writes the v0.5.1 JSON receipt or transport failure.
func (s *Server) serveResponseJSON(w http.ResponseWriter, r *http.Request, principal contract.Principal, req parsedResponseReq, prior *contract.SessionRecord) {
	runCtx, cancelRun := context.WithCancel(r.Context())
	runCtx, cancelTimeout := s.withRequestTimeout(runCtx)
	defer cancelTimeout()
	defer cancelRun()
	s.runEvents.registerCancel(req.RunID, cancelRun)
	defer s.runEvents.clearCancel(req.RunID)

	s.traces.start(req.RunID, req.SessionID, principal.UserID, "response", req.Input)
	s.beginResponse(runCtx, principal.UserID, req)
	rec := newTurnRecorder(s, req)
	rec.appendCreated()
	res, err := s.executeTurn(runCtx, principal, req, rec.observe)
	// An explicit cancel or client disconnect ends the turn with the cancelled receipt.
	if errors.Is(runCtx.Err(), context.Canceled) {
		writeJSON(w, http.StatusOK, s.commitCancelledTurn(runCtx, principal.UserID, req))
		return
	}
	// Failures, timeouts, and empty completions follow the shared v0.5.1 transport failure policy.
	if failure := classifyTurnFailure(res, err); failure != nil {
		s.recordTurnFailure(runCtx, principal.UserID, req, failure)
		s.maybeRunOnlineEvalWithObservations(runCtx, principal, req.RunID, req.SessionID, req.Input, contract.RunResult{Status: contract.StatusFailed, ErrorMessage: failure.message}, rec.observations)
		failure.write(w)
		return
	}
	s.finalizeResponseTurnWithObservations(runCtx, principal, req, res, prior, rec.observations)
	wire := s.buildResponseJSONWithOutput(runCtx, req.RunID, req.SessionID, principal.UserID, req.Metadata, res, rec.output)
	status := statusFromWire(wire)
	rec.appendTerminal(res, wire)
	s.recordResponse(runCtx, req.RunID, principal.UserID, req.SessionID, status, wire, "")
	s.traces.finish(req.RunID, status, res.Text, "")
	writeJSON(w, http.StatusOK, wire)
}

// serveResponseSSE streams response.created, incremental frames, and the terminal frame as text/event-stream.
func (s *Server) serveResponseSSE(w http.ResponseWriter, r *http.Request, principal contract.Principal, req parsedResponseReq, prior *contract.SessionRecord) {
	flusher, _ := w.(http.Flusher)
	w.Header().Set("Content-Type", "text/event-stream")
	w.Header().Set("Cache-Control", "no-cache")
	w.Header().Set("Connection", "keep-alive")
	w.WriteHeader(http.StatusOK)

	runCtx, cancelRun := context.WithCancel(r.Context())
	runCtx, cancelTimeout := s.withRequestTimeout(runCtx)
	defer cancelTimeout()
	defer cancelRun()
	s.runEvents.registerCancel(req.RunID, cancelRun)
	defer s.runEvents.clearCancel(req.RunID)

	s.traces.start(req.RunID, req.SessionID, principal.UserID, "stream", req.Input)
	s.beginResponse(runCtx, principal.UserID, req)
	rec := newTurnRecorder(s, req)
	rec.sink = func(name string, payload map[string]any) { writeSSEFrame(w, flusher, name, payload) }
	rec.appendCreated()
	res, err := s.executeTurn(runCtx, principal, req, rec.observe)
	rec.mu.Lock()
	defer rec.mu.Unlock()
	// Cancelled streams record the cancelled receipt and close without a terminal frame.
	if errors.Is(runCtx.Err(), context.Canceled) {
		s.commitCancelledTurn(runCtx, principal.UserID, req)
		return
	}
	// Report failures as the v0.5.1 SSE error frame after recording the failed receipt.
	if failure := classifyTurnFailure(res, err); failure != nil {
		s.recordTurnFailure(runCtx, principal.UserID, req, failure)
		s.maybeRunOnlineEvalWithObservations(runCtx, principal, req.RunID, req.SessionID, req.Input, contract.RunResult{Status: contract.StatusFailed, ErrorMessage: failure.message}, rec.observations)
		rec.emitLocked("error", map[string]any{
			"type":       "error",
			"sequence":   rec.seq,
			"responseId": req.RunID,
			"sessionId":  req.SessionID,
			"error":      failure.message,
		})
		return
	}
	s.finalizeResponseTurnWithObservations(runCtx, principal, req, res, prior, rec.observations)
	s.emitTerminalFrames(runCtx, rec, principal.UserID, res)
}

// emitTerminalFrames sends the suspend announcement (when paused) and the terminal response.completed frame.
func (s *Server) emitTerminalFrames(ctx context.Context, rec *turnRecorder, userID string, res contract.RunResult) {
	req := rec.req
	wire := s.buildTurnPayload(ctx, req.RunID, req.SessionID, userID, req.Metadata, res, rec.output)
	// Announce approval.requested or client_tool.requested before the requires_action completion.
	if res.Status == contract.StatusSuspended && res.Suspend != nil {
		evName, frame := buildSuspendTransportFrame(rec.seq, req, res.Suspend, wire["requiredAction"])
		rec.emitLocked(evName, frame)
	}
	completed := withStreamEnvelope(wire, "response.completed", rec.seq, req)
	status := statusFromWire(completed)
	s.runEvents.recordStep(req.RunID, "turn."+status)
	s.recordResponse(ctx, req.RunID, userID, req.SessionID, status, completed, "")
	s.traces.finish(req.RunID, status, res.Text, "")
	rec.emitLocked("response.completed", completed)
}

// withStreamEnvelope prefixes a turn payload with the type/sequence/responseId keys used by SSE and Live frames.
func withStreamEnvelope(payload map[string]any, frameType string, seq int, req parsedResponseReq) map[string]any {
	out := map[string]any{"type": frameType, "sequence": seq, "responseId": req.RunID}
	for key, value := range payload {
		out[key] = value
	}
	attachOptionalRequestID(out, req.RequestID)
	return out
}

// turnRecorder serializes frame numbering, replay buffering, trace recording, tool observations, and public output folding for one turn.
type turnRecorder struct {
	mu           sync.Mutex
	srv          *Server
	req          parsedResponseReq
	seq          int
	output       *turnOutput
	observations []evals.ToolObservation
	sink         func(name string, payload map[string]any)
	drop         func() bool
}

// newTurnRecorder creates a recorder for req whose frames are buffered for GET /responses/{id}/events.
func newTurnRecorder(s *Server, req parsedResponseReq) *turnRecorder {
	return &turnRecorder{srv: s, req: req, output: &turnOutput{}}
}

// appendCreated emits the initial response.created frame.
func (rec *turnRecorder) appendCreated() {
	rec.mu.Lock()
	defer rec.mu.Unlock()
	rec.emitLocked("response.created", buildCreatedFrame(rec.seq, rec.req))
}

// emitLocked buffers one frame for replay, forwards it to the transport sink, and advances the sequence.
func (rec *turnRecorder) emitLocked(name string, payload map[string]any) {
	rec.srv.runEvents.appendFrame(rec.req.RunID, name, rec.seq, payload)
	// Forward frames only to streaming transports; JSON turns just buffer them.
	if rec.sink != nil {
		rec.sink(name, payload)
	}
	rec.seq++
}

// observe records one StreamEvent across traces, step journals, usage, public output, and wire frames.
func (rec *turnRecorder) observe(ev contract.StreamEvent) {
	rec.mu.Lock()
	defer rec.mu.Unlock()
	// Drop late events after the transport committed a cancellation.
	if rec.drop != nil && rec.drop() {
		return
	}
	rec.srv.traces.recordEvent(rec.req.RunID, ev)
	// Record named step entries whenever a tool call or loop step completes.
	if stepName := stepNameFromStreamEvent(ev); stepName != "" {
		rec.srv.runEvents.recordStep(rec.req.RunID, stepName)
	}
	rec.recordToolObservationLocked(ev)
	rec.output.observeUsage(ev)
	name, payload, ok := translateStreamEvent(ev, rec.seq, rec.req.RunID, rec.req.SessionID)
	// Internal events without a v0.5.1 frame are not exposed on the wire.
	if !ok {
		return
	}
	rec.output.observeFrame(name, payload)
	attachOptionalRequestID(payload, rec.req.RequestID)
	rec.emitLocked(name, payload)
}

// recordToolObservationLocked records tool.result outcomes for online evaluation ToolCallPolicies.
func (rec *turnRecorder) recordToolObservationLocked(ev contract.StreamEvent) {
	if ev.Type != "tool.result" && ev.Type != "tool_result" {
		return
	}
	isErr, _ := ev.Data["is_error"].(bool)
	rec.observations = append(rec.observations, evals.ToolObservation{
		ToolName: firstString(ev.Data, "name", "tool_name", "tool"),
		CallID:   firstString(ev.Data, "call_id", "callId"),
		Success:  !isErr,
	})
}

// appendTerminal buffers the suspend announcement and completion frames for a JSON turn's replay log.
func (rec *turnRecorder) appendTerminal(res contract.RunResult, wire map[string]any) {
	rec.mu.Lock()
	defer rec.mu.Unlock()
	// Replay shows the same approval/client-tool announcement a streaming client would have seen.
	if res.Status == contract.StatusSuspended && res.Suspend != nil {
		evName, frame := buildSuspendTransportFrame(rec.seq, rec.req, res.Suspend, wire["requiredAction"])
		rec.emitLocked(evName, frame)
	}
	rec.srv.runEvents.recordStep(rec.req.RunID, "turn."+statusFromWire(wire))
	payload := shallowCopyMap(wire)
	delete(payload, "id")
	rec.emitLocked("response.completed", withStreamEnvelope(payload, "response.completed", rec.seq, rec.req))
}

// stepNameFromStreamEvent derives a payload-free step label for GET /responses/{id}/steps.
func stepNameFromStreamEvent(ev contract.StreamEvent) string {
	// Map tool results and loop steps to concise human-readable step identifiers.
	switch ev.Type {
	case "tool.result":
		name, _ := ev.Data["name"].(string)
		return firstNonEmptyStr(name, "tool")
	case "step.started":
		return fmt.Sprintf("step_%v", ev.Data["step"])
	default:
		return ""
	}
}

// beginResponse reserves the in_progress polling receipt before any frame exposes the response ID.
func (s *Server) beginResponse(ctx context.Context, userID string, req parsedResponseReq) {
	receipt := map[string]any{
		"id":         req.RunID,
		"sessionId":  req.SessionID,
		"status":     "in_progress",
		"outputText": "",
		"output":     []any{},
		"metadata":   nonNilMapCopy(req.Metadata),
	}
	attachOptionalRequestID(receipt, req.RequestID)
	_ = s.saveRunStatus(ctx, req.RunID, userID, req.SessionID, "in_progress", receipt, "")
}

// commitCancelledTurn returns the cancelled receipt, recording it unless POST /responses/{id}/cancel already did.
func (s *Server) commitCancelledTurn(ctx context.Context, userID string, req parsedResponseReq) map[string]any {
	detached := context.WithoutCancel(ctx)
	rec, err := s.durability.GetRunStatus(detached, req.RunID)
	// Reuse the receipt committed by the cancel route so the outcome stays single-valued.
	if err == nil && rec != nil && rec.Status == "cancelled" && rec.Response != nil {
		return rec.Response
	}
	receipt := cancelledReceipt(req.RunID, req.SessionID)
	receipt["metadata"] = nonNilMapCopy(req.Metadata)
	s.recordResponse(detached, req.RunID, userID, req.SessionID, "cancelled", receipt, "")
	s.traces.finish(req.RunID, "cancelled", nil, "")
	return receipt
}

// ensureAutoSessionForTurn runs before_create_session and session_created when POST /responses auto-creates a missing session.
func (s *Server) ensureAutoSessionForTurn(w http.ResponseWriter, r *http.Request, sessID string, meta map[string]any, principal contract.Principal) bool {
	// Only auto-create upfront when both a SessionStore and lifecycle hooks are active.
	if s.store == nil || s.hooks == nil || sessID == "" {
		return true
	}
	existing, err := s.store.GetSession(r.Context(), sessID)
	// Surface storage read errors immediately.
	if err != nil {
		writeErrorJSON(w, http.StatusInternalServerError, err.Error())
		return false
	}
	// Keep existing sessions untouched.
	if existing != nil {
		return true
	}
	rec := &contract.SessionRecord{
		ID:       sessID,
		UserID:   principal.UserID,
		Messages: []contract.Message{},
		State:    map[string]any{},
		Metadata: nonNilMapCopy(meta),
	}
	if status, detail := s.createSessionWithHooks(r.Context(), r, principal, rec); status != 0 {
		writeErrorJSON(w, status, detail)
		return false
	}
	return true
}

// finalizeResponseTurn persists transcript messages, client-supplied state, or resume deltas and triggers online evaluation hooks.
func (s *Server) finalizeResponseTurn(ctx context.Context, principal contract.Principal, req parsedResponseReq, res contract.RunResult, prior *contract.SessionRecord) {
	s.finalizeResponseTurnWithObservations(ctx, principal, req, res, prior, nil)
}

// finalizeResponseTurnWithObservations persists turn messages, browser-supplied req.State, and runs online evals with tool observations.
func (s *Server) finalizeResponseTurnWithObservations(ctx context.Context, principal contract.Principal, req parsedResponseReq, res contract.RunResult, prior *contract.SessionRecord, observations []evals.ToolObservation) {
	// Native commits already include browser input state and tool deltas.
	if !res.SessionHandled {
		// Resume state is a private checkpoint, never a browser state delta.
		if req.ContinuationID != "" {
			s.persistResumeStateDelta(ctx, principal.UserID, req.SessionID, res.StateDelta)
		} else {
			// Apply browser state and output deltas in a single fallback commit.
			state := nonNilMapCopy(s.stripClientState(req.State))
			for key, value := range res.StateDelta {
				state[key] = value
			}
			fallback := res
			fallback.StateDelta = state
			s.persistTurnMessages(ctx, principal, req.SessionID, req.Input, fallback, prior)
		}
	}
	s.maybeRunOnlineEvalWithObservations(ctx, principal, req.RunID, req.SessionID, req.Input, res, observations)
}

// persistResumeStateDelta merges result-level stateDelta into the active session after a resumed turn completes.
func (s *Server) persistResumeStateDelta(ctx context.Context, userID, sessID string, delta map[string]any) {
	// Skip store writes when no store, session ID, or state delta is present.
	if s.store == nil || sessID == "" || len(delta) == 0 {
		return
	}
	_, _ = s.mergeSessionDelta(ctx, sessID, userID, nil, delta)
}

// mergeSessionDelta applies PATCH and external resume state to the current owned revision.
func (s *Server) mergeSessionDelta(ctx context.Context, sessID, userID string, base *contract.SessionRecord, delta map[string]any) (*contract.SessionRecord, error) {
	var saved *contract.SessionRecord
	// Never recreate a deleted session from a patch or continuation.
	err := contract.UpdateSession(ctx, s.store, sessID, func(rec *contract.SessionRecord) (*contract.SessionRecord, error) {
		// A stale patch cannot change the replacement session even under the same owner.
		if rec == nil || !contract.SameSession(base, rec, userID) {
			saved = nil
			return nil, nil
		}
		rec = normalizeSessionForTurn(rec, sessID, userID)
		for k, v := range delta {
			rec.State[k] = v
		}
		saved = rec
		return rec, nil
	})
	// Update wire metadata only after a successful commit.
	if err == nil && saved != nil {
		s.sessionsMeta.touch(sessID)
	}
	return saved, err
}

// turnFailure describes a v0.5.1 transport failure for a turn that produced no public receipt.
type turnFailure struct {
	status  int
	detail  string
	message string
}

// write sends the HTTP failure response; 500s use Starlette's plain-text body like v0.5.1.
func (f *turnFailure) write(w http.ResponseWriter) {
	// Unhandled invocation exceptions surface as Starlette's plain-text 500 page.
	if f.status == http.StatusInternalServerError {
		w.Header().Set("Content-Type", "text/plain; charset=utf-8")
		w.WriteHeader(f.status)
		_, _ = w.Write([]byte(f.detail))
		return
	}
	writeErrorJSON(w, f.status, f.detail)
}

// classifyTurnFailure maps runnable errors, failed results, timeouts, and empty completions onto v0.5.1 failures.
func classifyTurnFailure(res contract.RunResult, err error) *turnFailure {
	// Runnable errors are invocation exceptions; deadline expiry is the transport timeout.
	if err != nil {
		if errors.Is(err, context.DeadlineExceeded) {
			return &turnFailure{status: http.StatusGatewayTimeout, detail: "Response timed out", message: "Response timed out"}
		}
		return &turnFailure{status: http.StatusInternalServerError, detail: "Internal Server Error", message: err.Error()}
	}
	// Failed results due to agent inputSchema validation are client errors (HTTP 400).
	if res.Status == contract.StatusFailed && res.ErrorCode == "invalid_input" {
		msg := firstNonEmptyStr(res.ErrorMessage, "Invalid input")
		return &turnFailure{status: http.StatusBadRequest, detail: msg, message: msg}
	}
	// Failed results (other than approval denials and input validation) are invocation exceptions in v0.5.1.
	if res.Status == contract.StatusFailed && !isDeniedRunResult(res) {
		return &turnFailure{status: http.StatusInternalServerError, detail: "Internal Server Error", message: firstNonEmptyStr(res.ErrorMessage, "invocation failed")}
	}
	// A completion without text or a structured result is not a customer-facing answer.
	if res.Status == contract.StatusDone && strings.TrimSpace(res.Text) == "" && res.Output == nil {
		return &turnFailure{status: http.StatusBadGateway, detail: noCustomerFacingOutput, message: noCustomerFacingOutput}
	}
	return nil
}

// recordTurnFailure stores the payload-free v0.5.1 failed receipt and closes the diagnostic trace.
func (s *Server) recordTurnFailure(ctx context.Context, userID string, req parsedResponseReq, failure *turnFailure) {
	s.traces.finish(req.RunID, "failed", nil, failure.message)
	s.recordResponse(context.WithoutCancel(ctx), req.RunID, userID, req.SessionID, "failed", failedReceipt(req.RunID, req.SessionID), failure.message)
}

// failedReceipt builds the v0.5.1 _failed_json polling receipt without provider error details.
func failedReceipt(runID, sessionID string) map[string]any {
	return map[string]any{
		"id":         runID,
		"sessionId":  sessionID,
		"status":     "failed",
		"error":      map[string]any{"code": "invocation_failed"},
		"outputText": "",
		"output":     []any{},
		"metadata":   map[string]any{},
	}
}

// resolveResumeTarget validates continuation ownership, status, and reason while hydrating RunID/SessionID.
func (s *Server) resolveResumeTarget(w http.ResponseWriter, ctx context.Context, principal contract.Principal, req *parsedResponseReq) bool {
	pending, found := s.lookupContinuation(ctx, req.ContinuationID)
	// Allow external loop continuations that are managed inside an external checkpointer.
	if !found {
		return true
	}
	// Enforce owner equality, non-cancelled status, and matching continuation reason.
	if err := validateWaitForResume(pending, principal.UserID, req.Reason); err != nil {
		s.writeTurnError(w, err)
		return false
	}
	applyWaitToRequest(req, pending)
	return true
}

// applyWaitToRequest copies authoritative identifiers and saved state from a stored WaitRecord.
func applyWaitToRequest(req *parsedResponseReq, pending *contract.WaitRecord) {
	req.SessionID = pending.SessionID
	req.RunID = pending.RunID
	// Populate reason from the stored wait when omitted by the resume request.
	if req.Reason == "" {
		req.Reason = pending.Reason
	}
	// Hydrate checkpoint state from the stored wait when omitted by the caller.
	if len(req.State) == 0 {
		req.State = pending.State
	}
}

// writeTurnError maps continuation sentinel errors to 400/404/409 and unexpected failures to 500.
func (s *Server) writeTurnError(w http.ResponseWriter, err error) {
	// Dispatch HTTP status codes matching continuation validation invariants.
	switch {
	case errors.Is(err, errContinuationNotFound):
		writeErrorJSON(w, http.StatusNotFound, err.Error())
	case errors.Is(err, errReasonMismatch):
		writeErrorJSON(w, http.StatusBadRequest, err.Error())
	case errors.Is(err, errContinuationCancelled):
		writeErrorJSON(w, http.StatusConflict, err.Error())
	default:
		writeErrorJSON(w, http.StatusInternalServerError, err.Error())
	}
}

// executeTurn runs either Resume (when ContinuationID is supplied) or a fresh Run with stripped client state.
func (s *Server) executeTurn(ctx context.Context, principal contract.Principal, req parsedResponseReq, emit contract.EmitFunc) (contract.RunResult, error) {
	// Attach optional UIEventSink callback so runtime EmitUI calls stream live ui.event frames over SSE/WS.
	if s.attachUIEventSink != nil && emit != nil {
		ctx = s.attachUIEventSink(ctx, func(_ context.Context, payload map[string]any) error {
			emit(contract.StreamEvent{Type: "ui.event", Data: shallowCopyMap(payload)})
			return nil
		})
	}
	// Mount any per-session uploaded plugin skills and remote MCP tools scoped strictly to req.SessionID.
	var pluginErr error
	ctx, pluginErr = s.attachSessionPlugins(ctx, req.SessionID)
	if pluginErr != nil {
		return contract.RunResult{}, pluginErr
	}
	// Route continuation requests through Runnable.Resume.
	if req.ContinuationID != "" {
		return s.resumeTurn(ctx, principal, req, emit)
	}
	return s.runnable.Run(ctx, contract.RunRequest{
		RunID:      req.RunID,
		SessionID:  req.SessionID,
		Input:      req.Input,
		ModelInput: req.modelInput,
		State:      s.stripClientState(req.State),
		Metadata:   req.Metadata,
		Principal:  principal,
	}, emit)
}

// resumeTurn resolves stored continuation metadata, invokes Runnable.Resume, and deletes consumed waits.
func (s *Server) resumeTurn(ctx context.Context, principal contract.Principal, req parsedResponseReq, emit contract.EmitFunc) (contract.RunResult, error) {
	resumeReq, err := s.prepareResumeRequest(ctx, principal, req)
	// Abort before calling Runnable.Resume when wait validation fails.
	if err != nil {
		return contract.RunResult{}, err
	}
	// Re-attach per-session uploaded plugin skills and MCP tools for direct /approvals or /client-tools resumes.
	ctx, err = s.attachSessionPlugins(ctx, resumeReq.SessionID)
	if err != nil {
		return contract.RunResult{}, err
	}
	res, err := s.runnable.Resume(ctx, resumeReq, emit)
	newContID := ""
	// Track whether the resumed execution paused at a brand-new continuation ID.
	if res.Status == contract.StatusSuspended && res.Suspend != nil {
		newContID = res.Suspend.ContinuationID
	}
	// Delete the consumed continuation whenever the turn finishes or advances to a new continuation ID.
	if err == nil && newContID != req.ContinuationID {
		s.deleteContinuation(ctx, req.ContinuationID)
	}
	return res, err
}

// prepareResumeRequest validates stored continuation ownership, status, and reason before hydrating ResumeRequest.
func (s *Server) prepareResumeRequest(ctx context.Context, principal contract.Principal, req parsedResponseReq) (contract.ResumeRequest, error) {
	resumeReq := contract.ResumeRequest{
		RunID:          req.RunID,
		SessionID:      req.SessionID,
		ContinuationID: req.ContinuationID,
		Reason:         req.Reason,
		State:          req.State,
		Payload:        req.Payload,
		Principal:      principal,
	}
	pending, found := s.lookupContinuation(ctx, req.ContinuationID)
	// Pass through directly when continuation state lives inside an external loop runtime.
	if !found {
		return resumeReq, nil
	}
	// Enforce owner equality, non-cancelled status, and matching continuation reason.
	if err := validateWaitForResume(pending, principal.UserID, resumeReq.Reason); err != nil {
		return contract.ResumeRequest{}, err
	}
	resumeReq.SessionID = pending.SessionID
	resumeReq.RunID = pending.RunID
	resumeReq.Reason = firstNonEmptyStr(resumeReq.Reason, pending.Reason)
	// Populate saved checkpoint state when not overridden by the caller.
	if len(resumeReq.State) == 0 {
		resumeReq.State = pending.State
	}
	return resumeReq, nil
}

// validateWaitForResume checks owner equality, non-cancelled status, and reason matching on a WaitRecord.
func validateWaitForResume(pending *contract.WaitRecord, userID, reason string) error {
	// Hide foreign continuations as not found to prevent IDOR enumeration.
	if pending.UserID != userID {
		return errContinuationNotFound
	}
	// Reject resumptions of explicitly cancelled waits.
	if pending.Status == "cancelled" {
		return errContinuationCancelled
	}
	// Prevent cross-endpoint resumption (e.g., resuming an approval via /client-tools).
	if reason != "" && reason != pending.Reason {
		return errReasonMismatch
	}
	return nil
}

// buildCreatedFrame builds the initial response.created payload shared by SSE and Live.
func buildCreatedFrame(seq int, req parsedResponseReq) map[string]any {
	frame := map[string]any{
		"type":       "response.created",
		"sequence":   seq,
		"responseId": req.RunID,
		"sessionId":  req.SessionID,
		"metadata":   req.Metadata,
	}
	attachOptionalRequestID(frame, req.RequestID)
	return frame
}

// attachOptionalRequestID sets requestId only for Live frames whose request supplied one.
func attachOptionalRequestID(payload map[string]any, reqID *string) {
	// HTTP/SSE frames never carry requestId; Live frames carry it when the client sent one.
	if reqID != nil {
		payload["requestId"] = *reqID
	}
}

// buildSuspendTransportFrame builds the v0.5.1 approval.requested or client_tool.requested announcement.
func buildSuspendTransportFrame(seq int, req parsedResponseReq, sus *contract.SuspendInfo, action any) (string, map[string]any) {
	public := shallowCopyMap(asMap(action))
	delete(public, "type")
	name, key := "approval.requested", "approval"
	// Client-hosted tools announce a clientTool descriptor instead of an approval.
	if sus.Reason == suspendReasonClientTool {
		name, key = "client_tool.requested", "clientTool"
	}
	frame := map[string]any{
		"type":       name,
		"sequence":   seq,
		"responseId": req.RunID,
		"sessionId":  req.SessionID,
		key:          public,
	}
	attachOptionalRequestID(frame, req.RequestID)
	return name, frame
}

// asMap returns value as a JSON object or an empty map.
func asMap(value any) map[string]any {
	m, _ := value.(map[string]any)
	return m
}

// extractSuspendArguments reads tool arguments from SuspendInfo.Payload ("arguments" or "input"), defaulting to {}.
func extractSuspendArguments(payload map[string]any) map[string]any {
	// Prefer explicit "arguments" map when present.
	if m, ok := payload["arguments"].(map[string]any); ok && m != nil {
		return m
	}
	// Fall back to "input" map populated by the native Go turn loop.
	if m, ok := payload["input"].(map[string]any); ok && m != nil {
		return m
	}
	return map[string]any{}
}

// buildRequiredAction projects a pending wait into PendingApproval.public() or PendingClientTool.public() plus type.
func buildRequiredAction(runID string, rec contract.WaitRecord) map[string]any {
	expiresAt := isoUTC(waitExpiry(&rec))
	// Client tools expose name and arguments; approvals expose action and message.
	if rec.Reason == suspendReasonClientTool {
		action := map[string]any{
			"type":      "client_tool",
			"id":        rec.ContinuationID,
			"callId":    runID,
			"name":      suspendToolName(rec.Payload, "client_tool"),
			"arguments": extractSuspendArguments(rec.Payload),
			"expiresAt": expiresAt,
		}
		applyPrivateInputFields(action, rec.Payload, nil)
		return action
	}
	return map[string]any{
		"type":      "human_approval",
		"id":        rec.ContinuationID,
		"callId":    runID,
		"action":    suspendToolName(rec.Payload, "approval"),
		"message":   rec.Message,
		"expiresAt": expiresAt,
	}
}

// applyPrivateInputFields sets privateInput and inputSchema on client-tool requiredAction payloads when private_input is true.
func applyPrivateInputFields(action map[string]any, payload map[string]any, fallbackSchema map[string]any) {
	isPrivate := isBoolTrue(payload["private_input"]) || isBoolTrue(payload["privateInput"])
	// Mark client UIs to collect secret input out-of-band when private_input is enabled.
	if !isPrivate {
		return
	}
	action["privateInput"] = true
	if schema := resolvePrivateInputSchema(payload, fallbackSchema); len(schema) > 0 {
		action["inputSchema"] = schema
	}
}

// resolvePrivateInputSchema prefers a payload-provided schema and falls back to the IR tool inputSchema.
func resolvePrivateInputSchema(payload map[string]any, fallbackSchema map[string]any) map[string]any {
	// Prefer snake_case schema emitted by the native loop or Python bridge.
	if m, ok := payload["input_schema"].(map[string]any); ok && len(m) > 0 {
		return m
	}
	// Accept camelCase schema keys when supplied by custom runners.
	if m, ok := payload["inputSchema"].(map[string]any); ok && len(m) > 0 {
		return m
	}
	// Fall back to the compiled IR tool inputSchema when present.
	if len(fallbackSchema) > 0 {
		return fallbackSchema
	}
	return nil
}

// isBoolTrue reports whether raw holds a boolean true value.
func isBoolTrue(raw any) bool {
	flag, ok := raw.(bool)
	return ok && flag
}

// buildResponseJSONWithOutput maps a RunResult plus folded stream output to the v0.5.1 JSON receipt with "id".
func (s *Server) buildResponseJSONWithOutput(ctx context.Context, runID, sessionID, userID string, meta map[string]any, res contract.RunResult, out *turnOutput) map[string]any {
	payload := s.buildTurnPayload(ctx, runID, sessionID, userID, meta, res, out)
	wire := map[string]any{"id": runID}
	for key, value := range payload {
		wire[key] = value
	}
	return wire
}

// buildTurnPayload builds the transport-neutral completed, requires_action, or denied payload without "id".
func (s *Server) buildTurnPayload(ctx context.Context, runID, sessionID, userID string, meta map[string]any, res contract.RunResult, out *turnOutput) map[string]any {
	// Suspended turns persist their wait and answer with requiredAction and empty output/metadata.
	if res.Status == contract.StatusSuspended && res.Suspend != nil {
		return map[string]any{
			"sessionId":      sessionID,
			"status":         "requires_action",
			"requiredAction": s.persistSuspendAction(ctx, runID, sessionID, userID, res.Suspend),
			"outputText":     "",
			"output":         []any{},
			"metadata":       map[string]any{},
		}
	}
	// Terminal approval denials report status "denied" with no output.
	if isDeniedRunResult(res) {
		return map[string]any{"sessionId": sessionID, "status": "denied", "outputText": "", "output": []any{}, "metadata": nonNilMapCopy(meta)}
	}
	payload := map[string]any{
		"sessionId":  sessionID,
		"status":     "completed",
		"outputText": res.Text,
		"output":     out.publicItems(res.Text, res.StateDelta),
		"metadata":   nonNilMapCopy(meta),
	}
	// Include aggregated token usage only when at least one model call reported it.
	if usage := out.usageMap(); usage != nil {
		payload["usage"] = usage
	}
	// Include structured output under "result" when produced by graphs or outputSchema agents.
	if res.Output != nil {
		payload["result"] = res.Output
	}
	return payload
}

// persistSuspendAction saves a pending WaitRecord to DurabilityStore and returns its requiredAction map.
func (s *Server) persistSuspendAction(ctx context.Context, runID, sessionID, userID string, sus *contract.SuspendInfo) map[string]any {
	rec := contract.WaitRecord{
		ContinuationID: sus.ContinuationID,
		RunID:          runID,
		SessionID:      sessionID,
		UserID:         userID,
		Reason:         sus.Reason,
		Message:        sus.Message,
		Payload:        sus.Payload,
		State:          sus.State,
		Status:         "pending",
		CreatedAt:      time.Now().UTC(),
	}
	s.saveContinuation(ctx, rec)
	action := buildRequiredAction(runID, rec)
	s.enrichRequiredActionFromIR(action, rec)
	return action
}

// enrichRequiredActionFromIR attaches privateInput and IR inputSchema metadata when a declared client tool opts into private input.
func (s *Server) enrichRequiredActionFromIR(action map[string]any, rec contract.WaitRecord) {
	// Only client-tool suspensions carry privateInput schema metadata.
	if rec.Reason != suspendReasonClientTool {
		return
	}
	spec, hasSpec := s.doc.Tools[suspendToolName(rec.Payload, "")]
	// Leave non-declared tools using only payload-level privateInput detection.
	if !hasSpec {
		return
	}
	// Honor privateInput declared in IR even when the suspending runner omitted the payload flag.
	if spec.Options != nil && spec.Options.PrivateInput {
		action["privateInput"] = true
	}
	// Attach declared inputSchema whenever the action is marked privateInput.
	if isBoolTrue(action["privateInput"]) && action["inputSchema"] == nil && len(spec.InputSchema) > 0 {
		action["inputSchema"] = spec.InputSchema
	}
}

// handleGetResponse polls one owner- and session-scoped response receipt.
func (s *Server) handleGetResponse(w http.ResponseWriter, r *http.Request) {
	_, rec, ok := s.loadOwnedRunStatus(w, r, r.PathValue("id"))
	// Abort when authentication, query validation, lookup, or session scoping failed.
	if !ok {
		return
	}
	writeJSON(w, http.StatusOK, rec.Response)
}

// loadOwnedRunStatus authenticates the caller, requires ?sessionId, and verifies response ownership.
func (s *Server) loadOwnedRunStatus(w http.ResponseWriter, r *http.Request, runID string) (contract.Principal, *contract.RunStatusRecord, bool) {
	principal, ok := s.authenticate(w, r)
	// Abort if authentication fails.
	if !ok {
		return contract.Principal{}, nil, false
	}
	sessionID, ok := requiredSessionQuery(w, r)
	// requiredSessionQuery already wrote 422 or 400.
	if !ok {
		return contract.Principal{}, nil, false
	}
	rec, found := s.ownedRunStatus(r.Context(), runID, principal.UserID, sessionID)
	// Hide missing, foreign-user, and foreign-session responses behind the same 404.
	if !found {
		writeErrorJSON(w, http.StatusNotFound, "Response not found")
		return contract.Principal{}, nil, false
	}
	return principal, rec, true
}

// ownedRunStatus fetches a run status only when it belongs to (userID, sessionID).
func (s *Server) ownedRunStatus(ctx context.Context, runID, userID, sessionID string) (*contract.RunStatusRecord, bool) {
	rec, err := s.durability.GetRunStatus(ctx, runID)
	// Treat storage errors and missing records as not found.
	if err != nil || rec == nil {
		return nil, false
	}
	return rec, rec.UserID == userID && rec.SessionID == sessionID
}

// firstNonEmptyStr returns the first non-empty string among candidates.
func firstNonEmptyStr(candidates ...string) string {
	for _, c := range candidates {
		// Return the earliest non-empty string candidate.
		if c != "" {
			return c
		}
	}
	return ""
}

// statusFromWire extracts the normalized response status string from a wire JSON map.
func statusFromWire(wire map[string]any) string {
	// Read explicit status string when populated on wire.
	if s, ok := wire["status"].(string); ok && s != "" {
		return s
	}
	return "completed"
}

// writeSSEFrame encodes and flushes one SSE event/data frame.
func writeSSEFrame(w http.ResponseWriter, flusher http.Flusher, event string, payload any) {
	raw, _ := json.Marshal(payload)
	_, _ = fmt.Fprintf(w, "event: %s\ndata: %s\n\n", event, raw)
	// Flush immediately when the ResponseWriter supports streaming flushes.
	if flusher != nil {
		flusher.Flush()
	}
}

// saveContinuation persists a pending WaitRecord into DurabilityStore.
func (s *Server) saveContinuation(ctx context.Context, rec contract.WaitRecord) {
	// Ignore blank continuation IDs.
	if rec.ContinuationID == "" {
		return
	}
	// Default status to pending when unset.
	if rec.Status == "" {
		rec.Status = "pending"
	}
	// Stamp UTC creation time when unset so expiresAt stays stable.
	if rec.CreatedAt.IsZero() {
		rec.CreatedAt = time.Now().UTC()
	}
	_ = s.durability.SaveWait(ctx, rec)
}

// lookupContinuation retrieves a WaitRecord by continuation ID from DurabilityStore.
func (s *Server) lookupContinuation(ctx context.Context, id string) (*contract.WaitRecord, bool) {
	// Skip lookup for empty continuation IDs.
	if id == "" {
		return nil, false
	}
	rec, err := s.durability.GetWait(ctx, id)
	// Treat storage errors or nil records as not found.
	if err != nil || rec == nil {
		return nil, false
	}
	return rec, true
}

// deleteContinuation removes a consumed WaitRecord from DurabilityStore.
func (s *Server) deleteContinuation(ctx context.Context, id string) {
	// Ignore empty continuation IDs.
	if id == "" {
		return
	}
	_ = s.durability.DeleteWait(ctx, id)
}

// saveRunStatus persists a RunStatusRecord and returns any storage error.
func (s *Server) saveRunStatus(ctx context.Context, runID, userID, sessionID, status string, payload map[string]any, errMsg string) error {
	return s.durability.SaveRunStatus(ctx, contract.RunStatusRecord{
		RunID:     runID,
		SessionID: sessionID,
		UserID:    userID,
		Status:    status,
		Response:  payload,
		Error:     errMsg,
		UpdatedAt: time.Now().UTC(),
	})
}

// recordResponse best-effort stores the latest owner-scoped response status and registers feedback eligibility.
func (s *Server) recordResponse(ctx context.Context, id, userID, sessionID, status string, payload map[string]any, errMsg string) {
	s.runEvents.bindSession(id, sessionID)
	_ = s.saveRunStatus(ctx, id, userID, sessionID, status, payload, errMsg)
	// Register completed responses in the feedback tracker so GET/PUT /responses/{id}/feedback can bind ownership.
	if status == "completed" && s.feedbackState != nil {
		s.feedbackState.register(userID, sessionID, id)
	}
}

// firstString returns the first non-empty string value among candidate JSON keys.
func firstString(m map[string]any, keys ...string) string {
	for _, k := range keys {
		// Return the first non-whitespace string value found.
		if v, ok := m[k].(string); ok && strings.TrimSpace(v) != "" {
			return v
		}
	}
	return ""
}
