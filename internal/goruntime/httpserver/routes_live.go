//go:build !harnest_slim || harnest_Live

// Package httpserver live routes implement the v0.5.1 /live bidirectional WebSocket protocol
// (connect, response.create, response.cancel, client_tool.result, approval.decision, session.close).
package httpserver

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"io"
	"net/http"
	"net/url"
	"strings"
	"sync"
	"time"

	"github.com/gorilla/websocket"
	"harnest.dev/harnest/internal/goruntime/contract"
)

// init binds WebSocket serving only in launchers with live routes.
func init() { mountLive = (*Server).mountLiveRoutes }

// mountLiveRoutes registers the opt-in bidirectional WebSocket endpoint at /live.
func (s *Server) mountLiveRoutes() {
	s.mux.HandleFunc("GET /live", s.handleLiveWS)
}

// liveActiveTurn tracks the currently running or suspended v0.5.1 response on one WebSocket connection.
type liveActiveTurn struct {
	modelInput    []contract.ContentPart
	rec           *turnRecorder
	cancel        context.CancelFunc
	executing     bool
	cancelled     bool
	pendingID     string
	pendingReason string
}

// liveConn serializes WebSocket writes and coordinates the active session and turn on one socket.
type liveConn struct {
	ws        *websocket.Conn
	writeMu   sync.Mutex
	mu        sync.Mutex
	sessionID string
	active    *liveActiveTurn
	wg        sync.WaitGroup
}

// newLiveConn wraps an upgraded WebSocket connection for safe concurrent frame delivery.
func newLiveConn(ws *websocket.Conn) *liveConn {
	return &liveConn{ws: ws}
}

// writeJSON emits one JSON frame safely under the connection write mutex.
func (lc *liveConn) writeJSON(payload map[string]any) error {
	lc.writeMu.Lock()
	defer lc.writeMu.Unlock()
	return lc.ws.WriteJSON(payload)
}

// writeClose sends a WebSocket close control frame with code under the connection write mutex.
func (lc *liveConn) writeClose(code int, text string) {
	lc.writeMu.Lock()
	_ = lc.ws.WriteControl(
		websocket.CloseMessage,
		websocket.FormatCloseMessage(code, text),
		time.Now().Add(time.Second),
	)
	lc.writeMu.Unlock()
}

// closeActive cancels any in-flight turn goroutine when the socket closes or disconnects.
func (lc *liveConn) closeActive() *liveActiveTurn {
	lc.mu.Lock()
	cur := lc.active
	var cancel context.CancelFunc
	// Extract and mark the active turn cancelled atomically so unwinding workers suppress frames.
	if cur != nil {
		cur.cancelled = true
		cancel = cur.cancel
		cur.cancel = nil
		lc.active = nil
	}
	lc.mu.Unlock()
	// Trigger context cancellation outside the mutex when a worker goroutine was running.
	if cancel != nil {
		cancel()
	}
	return cur
}

// handleLiveWS authenticates, enforces origin policy, upgrades to WebSocket, and serves v0.5.1 frames.
func (s *Server) handleLiveWS(w http.ResponseWriter, r *http.Request) {
	principal, ok := s.authenticate(w, r)
	// Abort before upgrading when HTTP authentication fails.
	if !ok {
		return
	}
	upgrader := websocket.Upgrader{CheckOrigin: s.checkLiveOrigin}
	ws, err := upgrader.Upgrade(w, r, nil)
	// Stop if the WebSocket handshake failed or was rejected by CheckOrigin.
	if err != nil {
		return
	}
	defer ws.Close()
	ws.SetReadLimit(s.maxBodyBytes)

	lc := newLiveConn(ws)
	defer func() {
		lc.closeActive()
		lc.wg.Wait()
	}()
	s.serveLiveSession(r.Context(), lc, principal)
}

// checkLiveOrigin permits same-origin requests unconditionally and cross-origin only when allowRemote is true.
func (s *Server) checkLiveOrigin(r *http.Request) bool {
	// Allow cross-origin upgrades only when remote access is explicitly enabled.
	if s.allowRemote {
		return true
	}
	origin := strings.TrimSpace(r.Header.Get("Origin"))
	// Non-browser clients omitting Origin are allowed on local endpoints.
	if origin == "" {
		return true
	}
	u, err := url.Parse(origin)
	// Reject malformed Origin header values.
	if err != nil {
		return false
	}
	return strings.EqualFold(u.Host, r.Host)
}

// readLiveJSONObject reads one WebSocket text frame and decodes a strict top-level JSON object.
func readLiveJSONObject(ws *websocket.Conn) (map[string]any, bool, error) {
	_, data, err := ws.ReadMessage()
	// Propagate socket EOF or close errors so the session loop exits cleanly.
	if err != nil {
		return nil, false, err
	}
	var value any
	dec := json.NewDecoder(bytes.NewReader(data))
	dec.UseNumber()
	// Reject malformed JSON or trailing tokens as invalid protocol frames without dropping the socket.
	if err := dec.Decode(&value); err != nil || dec.Decode(new(any)) != io.EOF {
		return nil, false, nil
	}
	obj, isObj := normalizeJSONNumbers(value).(map[string]any)
	return obj, isObj, nil
}

// serveLiveSession authorizes the mandatory initial connect frame and then processes v0.5.1 live frames.
func (s *Server) serveLiveSession(ctx context.Context, lc *liveConn, principal contract.Principal) {
	first, isObj, err := readLiveJSONObject(lc.ws)
	// Stop immediately if the peer disconnected before sending the connect handshake.
	if err != nil {
		return
	}
	// Require a valid connect request as the very first frame on /live.
	if !isObj || !s.establishLiveSession(ctx, lc, principal, first) {
		return
	}
	for {
		raw, ok, readErr := readLiveJSONObject(lc.ws)
		// Exit loop cleanly when the peer disconnects or closes the WebSocket.
		if readErr != nil {
			s.recordLiveDisconnect(ctx, lc, principal.UserID)
			return
		}
		// Report non-object JSON payloads as invalid input frames while keeping the session open.
		if !ok {
			_ = lc.writeJSON(map[string]any{"type": "error", "error": "Invalid live input frame"})
			continue
		}
		// Stop reading once session.close completes the graceful shutdown handshake.
		if !s.dispatchLiveFrame(ctx, lc, principal, raw) {
			return
		}
	}
}

// establishLiveSession validates the initial connect frame, resolves the session, and sends session.connected.
func (s *Server) establishLiveSession(ctx context.Context, lc *liveConn, principal contract.Principal, raw map[string]any) bool {
	// Reject any initial frame whose type is not "connect" or that carries unknown fields.
	if !hasOnlyKeys(raw, "type", "sessionId") || raw["type"] != "connect" {
		_ = lc.writeJSON(map[string]any{"type": "error", "error": "First frame must be a connect request"})
		lc.writeClose(websocket.ClosePolicyViolation, "")
		return false
	}
	requestedID, validID := optionalNonEmptyString(raw, "sessionId")
	// Reject blank or non-string explicit sessionId values with 1008 Policy Violation.
	if !validID {
		_ = lc.writeJSON(map[string]any{"type": "error", "error": "sessionId must be non-empty"})
		lc.writeClose(websocket.ClosePolicyViolation, "")
		return false
	}
	sessID := firstNonEmptyStr(requestedID, newUUIDHex())
	// Verify session ownership or persist the new session before confirming connection.
	if !s.loadOrCreateLiveSession(ctx, lc, principal, sessID) {
		lc.writeClose(websocket.ClosePolicyViolation, "")
		return false
	}
	lc.mu.Lock()
	lc.sessionID = sessID
	lc.mu.Unlock()
	_ = lc.writeJSON(map[string]any{"type": "session.connected", "sessionId": sessID})
	return true
}

// loadOrCreateLiveSession resolves or initializes a principal-owned SessionRecord for /live connect.
func (s *Server) loadOrCreateLiveSession(ctx context.Context, lc *liveConn, principal contract.Principal, sessID string) bool {
	// Block callers from attaching to or creating reserved internal runtime sessions over WebSocket.
	if strings.HasPrefix(strings.TrimSpace(sessID), "_harnest_") {
		_ = lc.writeJSON(map[string]any{"type": "error", "error": "Session id uses a reserved prefix"})
		return false
	}
	// Track ephemeral session metadata when the server has no SessionStore backend.
	if s.store == nil {
		s.sessionsMeta.ensure(sessID, nil)
		return true
	}
	rec, err := s.store.GetSession(ctx, sessID)
	// Report storage read errors over the WebSocket before closing.
	if err != nil {
		_ = lc.writeJSON(map[string]any{"type": "error", "error": err.Error()})
		return false
	}
	// Reject cross-user session connection attempts without revealing foreign session data.
	if rec != nil && rec.UserID != principal.UserID {
		_ = lc.writeJSON(map[string]any{"type": "error", "error": "Session not found"})
		return false
	}
	// Auto-create the session in SessionStore with session policy hooks when connecting with a new or omitted sessionId.
	if rec == nil {
		rec = &contract.SessionRecord{ID: sessID, UserID: principal.UserID, Messages: []contract.Message{}, State: map[string]any{}}
		if status, detail := s.createSessionWithHooks(ctx, nil, principal, rec); status != 0 {
			_ = lc.writeJSON(map[string]any{"type": "error", "error": detail})
			return false
		}
	}
	s.sessionsMeta.ensure(sessID, nil)
	return true
}

// dispatchLiveFrame routes one post-connect v0.5.1 WebSocket frame and returns false on session.close.
func (s *Server) dispatchLiveFrame(ctx context.Context, lc *liveConn, principal contract.Principal, raw map[string]any) bool {
	frameType, _ := raw["type"].(string)
	// Accept only canonical v0.5.1 live frame types.
	switch frameType {
	case "session.close":
		return s.handleLiveSessionClose(ctx, lc, principal.UserID, raw)
	case "response.create":
		s.handleLiveResponseCreate(ctx, lc, principal, raw)
	case "response.cancel":
		s.handleLiveResponseCancel(ctx, lc, principal.UserID, raw)
	case "client_tool.result":
		s.handleLiveClientToolResult(ctx, lc, principal, raw)
	case "approval.decision":
		s.handleLiveApprovalDecision(ctx, lc, principal, raw)
	default:
		_ = lc.writeJSON(map[string]any{"type": "error", "error": "Invalid live input frame"})
	}
	return true
}

// handleLiveSessionClose cancels any active response and closes the socket with code 1000 when valid.
func (s *Server) handleLiveSessionClose(ctx context.Context, lc *liveConn, userID string, raw map[string]any) bool {
	// Reject session.close frames carrying unexpected extra fields.
	if !hasExactlyKeys(raw, "type") {
		_ = lc.writeJSON(map[string]any{"type": "error", "error": "Invalid live input frame"})
		return true
	}
	s.recordLiveDisconnect(ctx, lc, userID)
	lc.writeClose(websocket.CloseNormalClosure, "")
	return false
}

// recordLiveDisconnect cancels active work and records a cancelled receipt when the socket closes mid-turn.
func (s *Server) recordLiveDisconnect(ctx context.Context, lc *liveConn, userID string) {
	cur := lc.closeActive()
	// Nothing to record when the socket was idle.
	if cur == nil {
		return
	}
	detached := context.WithoutCancel(ctx)
	req := cur.rec.req
	s.cancelRunWaits(detached, userID, req.RunID)
	cancelled := buildLiveCancelledPayload(cur.rec)
	s.recordResponse(detached, req.RunID, userID, req.SessionID, "cancelled", cancelled, "")
	s.traces.finish(req.RunID, "cancelled", "", "")
}

// handleLiveResponseCreate validates a response.create frame and launches its turn execution.
func (s *Server) handleLiveResponseCreate(ctx context.Context, lc *liveConn, principal contract.Principal, raw map[string]any) {
	// Forbid starting a concurrent response while an execution or pending client tool owns the stream.
	if !lc.canCreateNewTurn() {
		_ = lc.writeJSON(map[string]any{"type": "error", "error": "Only response.cancel is accepted while no action is pending"})
		return
	}
	req, errMsg := s.parseLiveCreateRequest(ctx, lc, raw)
	// Report validation failures without closing the caller's live session.
	if errMsg != "" {
		_ = lc.writeJSON(map[string]any{"type": "error", "error": errMsg})
		return
	}
	// Resolve before creating the recorder so raw content never enters a live trace.
	if err := s.prepareContent(ctx, principal, &req); err != nil {
		_ = lc.writeJSON(map[string]any{"type": "error", "error": err.Error()})
		return
	}
	rec := newTurnRecorder(s, req)
	rec.sink = func(_ string, payload map[string]any) { _ = lc.writeJSON(payload) }
	s.launchLiveWorker(ctx, lc, principal, rec, true)
}

// canCreateNewTurn reports whether the socket is free to start a fresh response.create request.
func (lc *liveConn) canCreateNewTurn() bool {
	lc.mu.Lock()
	defer lc.mu.Unlock()
	// Allow new turns when idle or after an approval requires_action completed and no worker is running.
	if lc.active == nil {
		return true
	}
	return !lc.active.executing && lc.active.pendingReason != suspendReasonClientTool
}

// parseLiveCreateRequest validates the v0.5.1 response.create frame {type, input, requestId, metadata}.
func (s *Server) parseLiveCreateRequest(ctx context.Context, lc *liveConn, raw map[string]any) (parsedResponseReq, string) {
	// Enforce the strict response.create key allowlist from v0.5.1 validated_live_frame.
	if !hasOnlyKeys(raw, "type", "input", "requestId", "metadata") {
		return parsedResponseReq{}, "Invalid live input frame"
	}
	input, ok := s.validResponseInput(raw)
	// Input is required and must satisfy the entrypoint's chat or schema contract.
	if !ok {
		return parsedResponseReq{}, "Invalid live input frame"
	}
	encoded, _ := json.Marshal(input)
	// Enforce maxBodyBytes against the serialized input payload like v0.5.1 validated_live_frame.
	if int64(len(encoded)) > s.maxBodyBytes {
		return parsedResponseReq{}, "Input exceeds " + formatByteSize(s.maxBodyBytes)
	}
	meta, ok := optionalObject(raw, "metadata")
	// Reject non-object metadata fields with the v0.5.1 message.
	if !ok {
		return parsedResponseReq{}, "metadata must be an object"
	}
	reqID, ok := parseOptionalRequestIDPtr(raw)
	// Reject non-string requestId values with the v0.5.1 message.
	if !ok {
		return parsedResponseReq{}, "requestId must be a string"
	}
	lc.mu.Lock()
	sessID := lc.sessionID
	lc.mu.Unlock()
	return parsedResponseReq{
		RunID:     newResponseID(),
		SessionID: sessID,
		RequestID: reqID,
		Input:     input,
		Metadata:  normalizeMetaWithTrace(ctx, meta),
	}, ""
}

// parseOptionalRequestIDPtr extracts an optional *string requestId, rejecting non-string non-null values.
func parseOptionalRequestIDPtr(raw map[string]any) (*string, bool) {
	val, present := raw["requestId"]
	// Absent and null requestId values omit requestId from outbound frames.
	if !present || val == nil {
		return nil, true
	}
	text, isStr := val.(string)
	// Reject numbers, booleans, arrays, and objects for requestId.
	if !isStr {
		return nil, false
	}
	return &text, true
}

// launchLiveWorker runs a fresh or resumed turn in a tracked background goroutine on lc.
func (s *Server) launchLiveWorker(baseCtx context.Context, lc *liveConn, principal contract.Principal, rec *turnRecorder, emitCreated bool) {
	runCtx, cancel := context.WithCancel(baseCtx)
	// Transfer transient bytes to the worker before publishing the shared recorder to the socket.
	turn := &liveActiveTurn{rec: rec, cancel: cancel, executing: true, modelInput: rec.req.modelInput}
	rec.req.modelInput = nil
	rec.drop = func() bool {
		lc.mu.Lock()
		defer lc.mu.Unlock()
		return turn.cancelled
	}
	lc.mu.Lock()
	lc.active = turn
	lc.mu.Unlock()

	lc.wg.Add(1)
	go func() {
		defer lc.wg.Done()
		defer cancel()
		s.runLiveWorker(runCtx, lc, turn, principal, emitCreated)
	}()
}

// runLiveWorker acquires capacity, executes or resumes the turn, and publishes frames or suspension state.
func (s *Server) runLiveWorker(ctx context.Context, lc *liveConn, turn *liveActiveTurn, principal contract.Principal, emitCreated bool) {
	prior, ok := s.checkLiveSessionAccess(ctx, lc, turn, principal)
	// Abort when session ownership lookup failed.
	if !ok {
		lc.clearFinishedTurn(turn)
		return
	}
	release, acquired := s.acquireSlot(ctx)
	// Exit silently if cancelled while queued; otherwise report capacity failure.
	if !acquired {
		if !lc.isTurnCancelled(turn) {
			s.emitLiveFailure(ctx, lc, turn, principal.UserID, "server busy or cancelled")
		}
		lc.clearFinishedTurn(turn)
		return
	}
	defer release()

	s.executeLiveTurnLocked(ctx, lc, turn, principal, prior, emitCreated)
}

// checkLiveSessionAccess verifies the bound live session still belongs to principal.
func (s *Server) checkLiveSessionAccess(ctx context.Context, lc *liveConn, turn *liveActiveTurn, principal contract.Principal) (*contract.SessionRecord, bool) {
	req := turn.rec.req
	// Skip lookup when no SessionStore is configured.
	if s.store == nil || req.SessionID == "" {
		return nil, true
	}
	sess, err := s.store.GetSession(ctx, req.SessionID)
	// Surface unexpected SessionStore read errors as live error frames.
	if err != nil {
		s.emitLiveFailure(ctx, lc, turn, principal.UserID, err.Error())
		return nil, false
	}
	// Reject cross-user access attempts cleanly.
	if sess != nil && sess.UserID != principal.UserID {
		s.emitLiveFailure(ctx, lc, turn, principal.UserID, "Session not found")
		return nil, false
	}
	// Keep the creation identity for detecting deletion during the live turn.
	return sess, true
}

// executeLiveTurnLocked runs s.executeTurn with turnRecorder and handles completion, suspension, or error.
func (s *Server) executeLiveTurnLocked(ctx context.Context, lc *liveConn, turn *liveActiveTurn, principal contract.Principal, prior *contract.SessionRecord, emitCreated bool) {
	rec := turn.rec
	req := rec.req
	// Only this execution owns the media. A later resume sees the safe projection.
	req.modelInput, turn.modelInput = turn.modelInput, nil
	timedCtx, cancelTimeout := s.withRequestTimeout(ctx)
	defer cancelTimeout()
	s.runEvents.registerCancel(req.RunID, turn.cancel)
	defer s.runEvents.clearCancel(req.RunID)

	// Announce response.created only on the initial response.create turn, never on in-stream resumes.
	if emitCreated {
		s.traces.start(req.RunID, req.SessionID, principal.UserID, "live", req.Input)
		s.beginResponse(timedCtx, principal.UserID, req)
		rec.appendCreated()
	}
	res, err := s.executeTurn(timedCtx, principal, req, rec.observe)
	// Stop silently when response.cancel or session.close already handled this turn.
	if lc.isTurnCancelled(turn) || errors.Is(ctx.Err(), context.Canceled) {
		lc.clearFinishedTurn(turn)
		return
	}
	// Report runtime failures, timeouts, or empty completions as live error frames.
	if failure := classifyTurnFailure(res, err); failure != nil {
		s.emitLiveFailure(timedCtx, lc, turn, principal.UserID, failure.message)
		lc.clearFinishedTurn(turn)
		return
	}
	s.finalizeResponseTurn(timedCtx, principal, req, res, prior)
	s.finishLiveTurnStep(timedCtx, lc, turn, principal.UserID, res)
}

// finishLiveTurnStep publishes either an interactive suspension boundary or the terminal response.completed frame.
func (s *Server) finishLiveTurnStep(ctx context.Context, lc *liveConn, turn *liveActiveTurn, userID string, res contract.RunResult) {
	rec := turn.rec
	req := rec.req
	rec.mu.Lock()
	defer rec.mu.Unlock()
	// Park the turn on lc when execution hits a client_tool or approval boundary.
	if res.Status == contract.StatusSuspended && res.Suspend != nil {
		s.parkLiveTurnLocked(ctx, lc, turn, userID, res.Suspend)
		return
	}
	wire := s.buildTurnPayload(ctx, req.RunID, req.SessionID, userID, req.Metadata, res, rec.output)
	completed := withStreamEnvelope(wire, "response.completed", rec.seq, req)
	status := statusFromWire(completed)
	s.runEvents.recordStep(req.RunID, "turn."+status)
	s.recordResponse(ctx, req.RunID, userID, req.SessionID, status, completed, "")
	s.traces.finish(req.RunID, status, res.Text, "")
	// Clear lc.active before flushing response.completed so an immediate follow-up response.create cannot race canCreateNewTurn.
	lc.clearFinishedTurn(turn)
	rec.emitLocked("response.completed", completed)
}

// parkLiveTurnLocked records a suspended wait and emits client_tool.requested or approval.requested + requires_action.
func (s *Server) parkLiveTurnLocked(ctx context.Context, lc *liveConn, turn *liveActiveTurn, userID string, sus *contract.SuspendInfo) {
	rec := turn.rec
	req := rec.req
	action := s.persistSuspendAction(ctx, req.RunID, req.SessionID, userID, sus)
	lc.mu.Lock()
	turn.executing = false
	turn.cancel = nil
	turn.pendingID = sus.ContinuationID
	turn.pendingReason = sus.Reason
	lc.mu.Unlock()

	evName, announce := buildSuspendTransportFrame(rec.seq, req, sus, action)
	rec.emitLocked(evName, announce)
	requires := withStreamEnvelope(map[string]any{
		"sessionId":      req.SessionID,
		"status":         "requires_action",
		"requiredAction": action,
		"outputText":     "",
		"output":         []any{},
		"metadata":       map[string]any{},
	}, "response.completed", rec.seq, req)
	s.recordResponse(ctx, req.RunID, userID, req.SessionID, "requires_action", requires, "")
	// Client tools remain mid-stream after client_tool.requested; approvals also emit response.completed.
	if sus.Reason != suspendReasonClientTool {
		s.traces.finish(req.RunID, "requires_action", "", "")
		rec.emitLocked("response.completed", requires)
	}
}

// handleLiveClientToolResult validates client_tool.result against the active pending client tool and resumes the stream.
func (s *Server) handleLiveClientToolResult(ctx context.Context, lc *liveConn, principal contract.Principal, raw map[string]any) {
	rec, contID, errMsg := lc.claimPendingClientTool(raw)
	// Report protocol mismatches on the active turn (or socket when idle).
	if errMsg != "" {
		s.writeProtocolError(ctx, lc, rec, principal.UserID, errMsg)
		return
	}
	// Enforce privateInput and declared client-tool outputSchema before resuming the live turn.
	if pending, _ := s.lookupContinuation(ctx, contID); pending != nil {
		if schemaErr := s.validateClientToolOutput(pending.Payload, raw["output"]); schemaErr != "" {
			s.writeProtocolError(ctx, lc, rec, principal.UserID, schemaErr)
			return
		}
	}
	rec.mu.Lock()
	rec.req.ContinuationID = contID
	rec.req.Reason = suspendReasonClientTool
	rec.req.Payload = map[string]any{"output": raw["output"]}
	rec.mu.Unlock()
	s.launchLiveWorker(ctx, lc, principal, rec, false)
}

// claimPendingClientTool validates {type, requestId, output} against lc.active and clears pending state.
func (lc *liveConn) claimPendingClientTool(raw map[string]any) (*turnRecorder, string, string) {
	lc.mu.Lock()
	defer lc.mu.Unlock()
	cur := lc.active
	// Reject client_tool.result when no response is parked on a client_tool boundary.
	if cur == nil || cur.executing || cur.pendingReason != suspendReasonClientTool {
		var rec *turnRecorder
		if cur != nil {
			rec = cur.rec
		}
		return rec, "", "Expected client_tool.result for the pending client tool request"
	}
	reqID, _ := raw["requestId"].(string)
	// Enforce the exact v0.5.1 _live_client_tool_result envelope and pending ID match.
	if !hasExactlyKeys(raw, "type", "requestId", "output") || reqID != cur.pendingID {
		return cur.rec, "", "Expected client_tool.result for the pending client tool request"
	}
	contID := cur.pendingID
	cur.pendingID = ""
	cur.pendingReason = ""
	return cur.rec, contID, ""
}

// handleLiveApprovalDecision validates approval.decision, emits approval.resolved, and finishes or resumes the turn.
func (s *Server) handleLiveApprovalDecision(ctx context.Context, lc *liveConn, principal contract.Principal, raw map[string]any) {
	rec, contID, decision, errMsg := lc.claimPendingApproval(raw)
	// Report invalid approval.decision frames without leaving the turn detached.
	if errMsg != "" {
		s.writeProtocolError(ctx, lc, rec, principal.UserID, errMsg)
		return
	}
	pending, _ := s.lookupContinuation(ctx, contID)
	rec.mu.Lock()
	req := rec.req
	rec.emitLocked("approval.resolved", map[string]any{
		"type":       "approval.resolved",
		"sequence":   rec.seq,
		"responseId": req.RunID,
		"sessionId":  req.SessionID,
		"approvalId": contID,
		"decision":   decision,
	})
	// End the live response immediately with status="denied" when onDeny=="end_run" and decision=="deny".
	if decision == "deny" && s.isEndRunApprovalWait(pending) {
		s.deleteContinuation(ctx, contID)
		denied := withStreamEnvelope(map[string]any{
			"sessionId":  req.SessionID,
			"status":     "denied",
			"outputText": "",
			"output":     []any{},
			"metadata":   nonNilMapCopy(req.Metadata),
		}, "response.completed", rec.seq, req)
		s.recordResponse(ctx, req.RunID, principal.UserID, req.SessionID, "denied", denied, "")
		s.traces.finish(req.RunID, "denied", "", "")
		rec.emitLocked("response.completed", denied)
		rec.mu.Unlock()
		lc.mu.Lock()
		lc.active = nil
		lc.mu.Unlock()
		return
	}
	s.beginResponse(ctx, principal.UserID, req)
	rec.req.ContinuationID = contID
	rec.req.Reason = suspendReasonApproval
	rec.req.Payload = map[string]any{"decision": decision, "approved": decision == "approve"}
	rec.mu.Unlock()
	s.launchLiveWorker(ctx, lc, principal, rec, false)
}

// claimPendingApproval validates {type, responseId, approvalId, decision} against lc.active.
func (lc *liveConn) claimPendingApproval(raw map[string]any) (*turnRecorder, string, string, string) {
	lc.mu.Lock()
	defer lc.mu.Unlock()
	cur := lc.active
	// Reject approval.decision when no approval prompt is pending on this socket.
	if cur == nil || cur.executing || cur.pendingReason != suspendReasonApproval {
		var rec *turnRecorder
		if cur != nil {
			rec = cur.rec
		}
		return rec, "", "", "Invalid approval.decision frame"
	}
	respID, _ := raw["responseId"].(string)
	aprID, _ := raw["approvalId"].(string)
	decision, _ := raw["decision"].(string)
	validDecision := decision == "approve" || decision == "deny"
	// Enforce the exact v0.5.1 _live_approval_decision envelope and identity correlation.
	if !hasExactlyKeys(raw, "type", "responseId", "approvalId", "decision") || respID != cur.rec.req.RunID || aprID != cur.pendingID || !validDecision {
		return cur.rec, "", "", "Invalid approval.decision frame"
	}
	cur.pendingID = ""
	cur.pendingReason = ""
	return cur.rec, aprID, decision, ""
}

// handleLiveResponseCancel cancels the active live response matching responseId and emits response.completed (cancelled).
func (s *Server) handleLiveResponseCancel(ctx context.Context, lc *liveConn, userID string, raw map[string]any) {
	respID, _ := raw["responseId"].(string)
	// Require the strict v0.5.1 {"type": "response.cancel", "responseId": "..."} frame shape.
	if !hasExactlyKeys(raw, "type", "responseId") || strings.TrimSpace(respID) == "" {
		_ = lc.writeJSON(map[string]any{"type": "error", "error": "Invalid response.cancel frame"})
		return
	}
	rec, ok := lc.cancelMatchingTurn(respID)
	// Reject stale or mismatched responseId cancellations.
	if !ok {
		_ = lc.writeJSON(map[string]any{"type": "error", "error": "Invalid response.cancel frame"})
		return
	}
	_ = s.runEvents.cancel(respID)
	s.cancelRunWaits(ctx, userID, respID)

	rec.mu.Lock()
	cancelled := buildLiveCancelledPayload(rec)
	s.recordResponse(ctx, respID, userID, rec.req.SessionID, "cancelled", cancelled, "")
	s.traces.finish(respID, "cancelled", "", "")
	rec.emitLocked("response.completed", cancelled)
	rec.mu.Unlock()
}

// cancelMatchingTurn cancels lc.active only when its RunID matches respID.
func (lc *liveConn) cancelMatchingTurn(respID string) (*turnRecorder, bool) {
	lc.mu.Lock()
	cur := lc.active
	// Fail when no active turn exists or when respID targets a different response.
	if cur == nil || cur.rec.req.RunID != respID {
		lc.mu.Unlock()
		return nil, false
	}
	cur.cancelled = true
	cancel := cur.cancel
	cur.cancel = nil
	lc.active = nil
	lc.mu.Unlock()
	// Stop the running goroutine outside lc.mu when one is active.
	if cancel != nil {
		cancel()
	}
	return cur.rec, true
}

// buildLiveCancelledPayload formats the v0.5.1 terminal response.completed cancellation frame.
func buildLiveCancelledPayload(rec *turnRecorder) map[string]any {
	req := rec.req
	return withStreamEnvelope(map[string]any{
		"sessionId":  req.SessionID,
		"status":     "cancelled",
		"outputText": "",
		"output":     []any{},
		"metadata":   nonNilMapCopy(req.Metadata),
	}, "response.completed", rec.seq, req)
}

// isTurnCancelled reports whether turn was explicitly cancelled on lc.
func (lc *liveConn) isTurnCancelled(turn *liveActiveTurn) bool {
	lc.mu.Lock()
	defer lc.mu.Unlock()
	return turn.cancelled
}

// clearFinishedTurn removes turn from lc.active when it is still the current turn and not parked.
func (lc *liveConn) clearFinishedTurn(turn *liveActiveTurn) {
	lc.mu.Lock()
	// Clear lc.active only if turn was not replaced or parked for continuation input.
	if lc.active == turn && turn.pendingID == "" {
		lc.active = nil
	}
	lc.mu.Unlock()
}

// emitLiveFailure records a failed receipt, clears lc.active, and sends a v0.5.1 live error frame for turn.
func (s *Server) emitLiveFailure(ctx context.Context, lc *liveConn, turn *liveActiveTurn, userID, msg string) {
	rec := turn.rec
	req := rec.req
	rec.mu.Lock()
	defer rec.mu.Unlock()
	s.traces.finish(req.RunID, "failed", nil, msg)
	s.recordResponse(context.WithoutCancel(ctx), req.RunID, userID, req.SessionID, "failed", failedReceipt(req.RunID, req.SessionID), msg)
	errFrame := map[string]any{
		"type":       "error",
		"sequence":   rec.seq,
		"responseId": req.RunID,
		"sessionId":  req.SessionID,
		"error":      msg,
	}
	attachOptionalRequestID(errFrame, req.RequestID)
	// Clear lc.active before sending the terminal error frame so a follow-up response.create is not rejected as concurrent.
	lc.clearFinishedTurn(turn)
	rec.emitLocked("error", errFrame)
}

// writeProtocolError terminates a misused active turn (if any) and emits a v0.5.1 error frame.
func (s *Server) writeProtocolError(ctx context.Context, lc *liveConn, rec *turnRecorder, userID, msg string) {
	// Emit a bare error frame when no active response owns the socket.
	if rec == nil {
		_ = lc.writeJSON(map[string]any{"type": "error", "error": msg})
		return
	}
	cur := lc.closeActive()
	// Record the failed receipt and emit a correlated error frame when an active turn was aborted.
	if cur != nil {
		s.emitLiveFailure(ctx, lc, cur, userID, msg)
		return
	}
	_ = lc.writeJSON(map[string]any{"type": "error", "error": msg})
}
