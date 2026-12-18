// Package httpserver exposes the native Go HTTP, SSE, A2A, and AG-UI runtime endpoints.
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

	"harnest.dev/harnest/internal/goruntime/contract"
)

var (
	errContinuationNotFound = errors.New("continuation not found")
	errReasonMismatch       = errors.New("continuation reason mismatch")
)

// mountResponseRoutes registers /responses, polling, and interactive continuation resume routes.
func (s *Server) mountResponseRoutes() {
	s.mux.HandleFunc("POST /responses", s.handleResponses)
	s.mux.HandleFunc("GET /responses/{id}", s.handleGetResponse)
	s.mux.HandleFunc("POST /approvals/{id}", s.handleApprovalResume)
	s.mux.HandleFunc("POST /client-tools/{id}", s.handleClientToolResume)
}

// parsedResponseReq normalizes camelCase or snake_case fields from POST /responses payloads.
type parsedResponseReq struct {
	RunID          string
	SessionID      string
	Input          any
	Stream         bool
	State          map[string]any
	Metadata       map[string]any
	ContinuationID string
	Reason         string
	Payload        map[string]any
}

// handleResponses runs or resumes a turn and replies with synchronous JSON or SSE stream.
func (s *Server) handleResponses(w http.ResponseWriter, r *http.Request) {
	principal, ok := s.authenticate(w, r)
	if !ok {
		return
	}
	raw, ok := s.readJSONObject(w, r)
	if !ok {
		return
	}
	req := parseResponseRequest(r.Context(), raw)
	// Resolve continuation metadata before checking ownership or emitting SSE headers.
	if req.ContinuationID != "" {
		if !s.resolveResumeTarget(w, principal, &req) {
			return
		}
	}
	priorCount, ok := s.checkSessionAccess(w, r, req.SessionID, principal)
	if !ok {
		return
	}
	release, acquired := s.acquireSlot(r.Context())
	if !acquired {
		writeErrorJSON(w, http.StatusServiceUnavailable, "server busy or request cancelled")
		return
	}
	defer release()

	if req.Stream {
		s.serveResponseSSE(w, r, principal, req, priorCount)
		return
	}
	runCtx, cancel := s.withRequestTimeout(r.Context())
	defer cancel()
	res, err := s.executeTurn(runCtx, principal, req, nil)
	if err != nil {
		s.writeTurnError(w, err)
		return
	}
	// Persist messages for runnables (such as external loops or unit-only graphs) that do not write transcripts.
	if req.ContinuationID == "" {
		s.persistTurnMessages(runCtx, principal, req.SessionID, req.Input, res, priorCount)
	}
	wire := s.buildResponseJSON(req.RunID, req.SessionID, principal.UserID, req.Metadata, res)
	s.recordResponse(req.RunID, principal.UserID, req.SessionID, wire)
	writeJSON(w, http.StatusOK, wire)
}

// resolveResumeTarget validates continuation ownership and reason while hydrating stored RunID/SessionID.
func (s *Server) resolveResumeTarget(w http.ResponseWriter, principal contract.Principal, req *parsedResponseReq) bool {
	pending, found := s.lookupContinuation(req.ContinuationID)
	if !found {
		return true
	}
	// Hide continuations owned by other principals with 404 to prevent IDOR probing.
	if pending.UserID != principal.UserID {
		writeErrorJSON(w, http.StatusNotFound, "Continuation not found")
		return false
	}
	// Reject callers trying to resume an approval continuation as a client_tool (or vice versa).
	if req.Reason != "" && req.Reason != pending.Reason {
		writeErrorJSON(w, http.StatusBadRequest, fmt.Sprintf("continuation reason mismatch: expected %q", pending.Reason))
		return false
	}
	req.SessionID = pending.SessionID
	req.RunID = pending.RunID
	if req.Reason == "" {
		req.Reason = pending.Reason
	}
	if len(req.State) == 0 {
		req.State = pending.State
	}
	return true
}

// writeTurnError maps continuation sentinel errors to 400/404 and unexpected failures to 500.
func (s *Server) writeTurnError(w http.ResponseWriter, err error) {
	if errors.Is(err, errContinuationNotFound) {
		writeErrorJSON(w, http.StatusNotFound, err.Error())
		return
	}
	if errors.Is(err, errReasonMismatch) {
		writeErrorJSON(w, http.StatusBadRequest, err.Error())
		return
	}
	writeErrorJSON(w, http.StatusInternalServerError, err.Error())
}

// parseResponseRequest extracts canonical turn parameters from a POST /responses JSON map.
func parseResponseRequest(ctx context.Context, raw map[string]any) parsedResponseReq {
	runID := firstString(raw, "runId", "run_id")
	if runID == "" {
		runID = newRandomID("resp_")
	}
	sessID := firstString(raw, "sessionId", "session_id")
	if sessID == "" {
		sessID = newRandomID("sess_")
	}
	stream, _ := raw["stream"].(bool)
	state, _ := raw["state"].(map[string]any)
	meta, _ := raw["metadata"].(map[string]any)
	if meta == nil {
		meta = map[string]any{}
	}
	// Propagate active traceparent into RunRequest metadata when telemetry is enabled.
	if tp := traceparentFromContext(ctx); tp != "" {
		meta["traceparent"] = tp
	}
	payload, _ := raw["payload"].(map[string]any)
	return parsedResponseReq{
		RunID:          runID,
		SessionID:      sessID,
		Input:          raw["input"],
		Stream:         stream,
		State:          state,
		Metadata:       meta,
		ContinuationID: firstString(raw, "continuationId", "continuation_id"),
		Reason:         firstString(raw, "reason", "reason"),
		Payload:        payload,
	}
}

// executeTurn runs either Resume (when ContinuationID is supplied) or a fresh Run.
func (s *Server) executeTurn(ctx context.Context, principal contract.Principal, req parsedResponseReq, emit contract.EmitFunc) (contract.RunResult, error) {
	if req.ContinuationID != "" {
		return s.resumeTurn(ctx, principal, req, emit)
	}
	return s.runnable.Run(ctx, contract.RunRequest{
		RunID:     req.RunID,
		SessionID: req.SessionID,
		Input:     req.Input,
		State:     req.State,
		Metadata:  req.Metadata,
		Principal: principal,
	}, emit)
}

// resumeTurn resolves stored continuation metadata and invokes Runnable.Resume.
func (s *Server) resumeTurn(ctx context.Context, principal contract.Principal, req parsedResponseReq, emit contract.EmitFunc) (contract.RunResult, error) {
	resumeReq, err := s.prepareResumeRequest(principal, req)
	if err != nil {
		return contract.RunResult{}, err
	}
	res, err := s.runnable.Resume(ctx, resumeReq, emit)
	newContID := ""
	if res.Status == contract.StatusSuspended && res.Suspend != nil {
		newContID = res.Suspend.ContinuationID
	}
	// Delete the consumed continuation whenever the turn finishes or advances to a new continuation ID.
	if err == nil && newContID != req.ContinuationID {
		s.deleteContinuation(req.ContinuationID)
	}
	return res, err
}

// prepareResumeRequest validates stored continuation ownership/reason and hydrates ResumeRequest fields.
func (s *Server) prepareResumeRequest(principal contract.Principal, req parsedResponseReq) (contract.ResumeRequest, error) {
	resumeReq := contract.ResumeRequest{
		RunID:          req.RunID,
		SessionID:      req.SessionID,
		ContinuationID: req.ContinuationID,
		Reason:         req.Reason,
		State:          req.State,
		Payload:        req.Payload,
		Principal:      principal,
	}
	pending, found := s.lookupContinuation(req.ContinuationID)
	if !found {
		return resumeReq, nil
	}
	if pending.UserID != principal.UserID {
		return contract.ResumeRequest{}, errContinuationNotFound
	}
	if resumeReq.Reason != "" && resumeReq.Reason != pending.Reason {
		return contract.ResumeRequest{}, errReasonMismatch
	}
	resumeReq.SessionID = pending.SessionID
	resumeReq.RunID = pending.RunID
	resumeReq.Reason = firstNonEmptyStr(resumeReq.Reason, pending.Reason)
	if len(resumeReq.State) == 0 {
		resumeReq.State = pending.State
	}
	return resumeReq, nil
}

// serveResponseSSE streams response.created, incremental deltas, and terminal response.completed frames safely under mutex.
func (s *Server) serveResponseSSE(w http.ResponseWriter, r *http.Request, principal contract.Principal, req parsedResponseReq, priorCount int) {
	flusher, _ := w.(http.Flusher)
	w.Header().Set("Content-Type", "text/event-stream")
	w.Header().Set("Cache-Control", "no-cache")
	w.Header().Set("Connection", "keep-alive")
	w.WriteHeader(http.StatusOK)

	var writeMu sync.Mutex
	seq := 0
	writeMu.Lock()
	writeSSEFrame(w, flusher, "response.created", map[string]any{
		"type":       "response.created",
		"sequence":   seq,
		"responseId": req.RunID,
		"sessionId":  req.SessionID,
		"metadata":   req.Metadata,
	})
	seq++
	writeMu.Unlock()

	var collected []contract.StreamEvent
	emit := func(ev contract.StreamEvent) {
		// Serialize concurrent emits from parallel graph nodes or tool batches.
		writeMu.Lock()
		defer writeMu.Unlock()
		collected = append(collected, ev)
		if name, payload, ok := translateStreamEvent(ev, seq, req.RunID, req.SessionID); ok {
			writeSSEFrame(w, flusher, name, payload)
			seq++
		}
	}

	res, err := s.executeTurn(r.Context(), principal, req, emit)
	writeMu.Lock()
	defer writeMu.Unlock()
	if err != nil {
		writeSSEFrame(w, flusher, "error", map[string]any{
			"type":       "error",
			"sequence":   seq,
			"responseId": req.RunID,
			"sessionId":  req.SessionID,
			"error":      err.Error(),
		})
		return
	}
	if req.ContinuationID == "" {
		s.persistTurnMessages(r.Context(), principal, req.SessionID, req.Input, res, priorCount)
	}
	s.emitTerminalSSE(w, flusher, &seq, req, principal.UserID, res, collected)
}

// emitTerminalSSE sends action request frames (on suspend) and the terminal response.completed frame.
func (s *Server) emitTerminalSSE(w http.ResponseWriter, flusher http.Flusher, seq *int, req parsedResponseReq, userID string, res contract.RunResult, events []contract.StreamEvent) {
	wire := s.buildResponseJSON(req.RunID, req.SessionID, userID, req.Metadata, res)
	wire["sequence"] = *seq
	wire["responseId"] = req.RunID
	wire["type"] = "response.completed"
	if len(events) > 0 && res.Status == contract.StatusDone {
		wire["events"] = events
	}
	if res.Status == contract.StatusSuspended && res.Suspend != nil {
		evName := "approval.requested"
		if res.Suspend.Reason == "client_tool" {
			evName = "client_tool.requested"
		}
		writeSSEFrame(w, flusher, evName, map[string]any{
			"type":           evName,
			"sequence":       *seq,
			"responseId":     req.RunID,
			"sessionId":      req.SessionID,
			"continuationId": res.Suspend.ContinuationID,
			"reason":         res.Suspend.Reason,
			"message":        res.Suspend.Message,
			"payload":        res.Suspend.Payload,
		})
		*seq++
		wire["sequence"] = *seq
	}
	s.recordResponse(req.RunID, userID, req.SessionID, wire)
	writeSSEFrame(w, flusher, "response.completed", wire)
}

// buildResponseJSON maps a RunResult to the public JSON response format and registers pending continuations.
func (s *Server) buildResponseJSON(runID, sessionID, userID string, meta map[string]any, res contract.RunResult) map[string]any {
	out := map[string]any{
		"id":         runID,
		"sessionId":  sessionID,
		"outputText": res.Text,
		"output":     []any{},
		"metadata":   meta,
	}
	if res.Output != nil {
		out["result"] = res.Output
	}
	if len(res.StateDelta) > 0 {
		out["stateDelta"] = res.StateDelta
	}
	switch res.Status {
	case contract.StatusDone:
		out["status"] = "completed"
		if res.Text != "" {
			out["output"] = []map[string]any{{"type": "message", "role": "assistant", "content": []map[string]any{{"type": "output_text", "text": res.Text}}}}
		}
	case contract.StatusSuspended:
		out["status"] = "requires_action"
		if res.Suspend != nil {
			s.saveContinuation(res.Suspend.ContinuationID, pendingContinuation{
				RunID:     runID,
				SessionID: sessionID,
				UserID:    userID,
				Reason:    res.Suspend.Reason,
				State:     res.Suspend.State,
			})
			actionType := "human_approval"
			if res.Suspend.Reason == "client_tool" {
				actionType = "client_tool"
			}
			out["requiredAction"] = map[string]any{
				"type":           actionType,
				"id":             res.Suspend.ContinuationID,
				"continuationId": res.Suspend.ContinuationID,
				"message":        res.Suspend.Message,
				"payload":        res.Suspend.Payload,
			}
		}
	default:
		out["status"] = "failed"
		out["error"] = map[string]any{"code": res.ErrorCode, "message": res.ErrorMessage}
	}
	return out
}

// handleGetResponse returns a previously recorded response owned by the authenticated principal.
func (s *Server) handleGetResponse(w http.ResponseWriter, r *http.Request) {
	principal, ok := s.authenticate(w, r)
	if !ok {
		return
	}
	id := r.PathValue("id")
	s.mu.RLock()
	entry, ok := s.responses[id]
	s.mu.RUnlock()
	// Hide missing and cross-user response records with HTTP 404.
	if !ok || entry.UserID != principal.UserID {
		writeErrorJSON(w, http.StatusNotFound, "Response not found")
		return
	}
	writeJSON(w, http.StatusOK, entry.Payload)
}

// handleApprovalResume handles POST /approvals/{id} to continue a suspended approval boundary.
func (s *Server) handleApprovalResume(w http.ResponseWriter, r *http.Request) {
	s.handleContinuationEndpoint(w, r, r.PathValue("id"), "approval")
}

// handleClientToolResume handles POST /client-tools/{id} to deliver a client tool result.
func (s *Server) handleClientToolResume(w http.ResponseWriter, r *http.Request) {
	s.handleContinuationEndpoint(w, r, r.PathValue("id"), "client_tool")
}

// handleContinuationEndpoint shares principal checks, concurrency limiting, and resume execution.
func (s *Server) handleContinuationEndpoint(w http.ResponseWriter, r *http.Request, contID, reason string) {
	principal, ok := s.authenticate(w, r)
	if !ok {
		return
	}
	body, ok := s.readJSONObject(w, r)
	if !ok {
		return
	}
	req, ok := s.buildContinuationReq(w, principal, body, contID, reason)
	if !ok {
		return
	}
	if _, ok := s.checkSessionAccess(w, r, req.SessionID, principal); !ok {
		return
	}
	release, acquired := s.acquireSlot(r.Context())
	if !acquired {
		writeErrorJSON(w, http.StatusServiceUnavailable, "server busy or request cancelled")
		return
	}
	defer release()

	runCtx, cancel := s.withRequestTimeout(r.Context())
	defer cancel()
	res, err := s.resumeTurn(runCtx, principal, req, nil)
	if err != nil {
		s.writeTurnError(w, err)
		return
	}
	wire := s.buildResponseJSON(req.RunID, req.SessionID, principal.UserID, req.Metadata, res)
	s.recordResponse(req.RunID, principal.UserID, req.SessionID, wire)
	writeJSON(w, http.StatusOK, wire)
}

// buildContinuationReq validates ownership, reason, and fills stored RunID/SessionID onto a continuation resume request.
func (s *Server) buildContinuationReq(w http.ResponseWriter, principal contract.Principal, body map[string]any, contID, reason string) (parsedResponseReq, bool) {
	pending, found := s.lookupContinuation(contID)
	sessID := firstString(body, "sessionId", "session_id")
	if !found && sessID == "" {
		writeErrorJSON(w, http.StatusNotFound, "Continuation not found")
		return parsedResponseReq{}, false
	}
	if found && pending.UserID != principal.UserID {
		writeErrorJSON(w, http.StatusNotFound, "Continuation not found")
		return parsedResponseReq{}, false
	}
	// Reject wrong continuation endpoint usage (e.g. calling /client-tools/{id} for an approval).
	if found && reason != "" && reason != pending.Reason {
		writeErrorJSON(w, http.StatusBadRequest, fmt.Sprintf("continuation reason mismatch: expected %q", pending.Reason))
		return parsedResponseReq{}, false
	}
	runID := firstString(body, "runId", "run_id")
	if found {
		runID = firstNonEmptyStr(runID, pending.RunID)
		sessID = firstNonEmptyStr(sessID, pending.SessionID)
	}
	// Mint a fallback runId when resuming directly from session store without a cached continuation entry.
	if runID == "" {
		runID = newRandomID("resp_")
	}
	return parsedResponseReq{
		RunID:          runID,
		SessionID:      sessID,
		ContinuationID: contID,
		Reason:         reason,
		Payload:        body,
		Metadata:       map[string]any{},
	}, true
}

// firstNonEmptyStr returns the primary string when non-empty, otherwise fallback.
func firstNonEmptyStr(a, b string) string {
	if a != "" {
		return a
	}
	return b
}

// translateStreamEvent maps internal StreamEvent types onto /responses SSE frame names and payloads.
func translateStreamEvent(ev contract.StreamEvent, seq int, respID, sessID string) (string, map[string]any, bool) {
	base := map[string]any{"sequence": seq, "responseId": respID, "sessionId": sessID}
	switch ev.Type {
	case "text.delta":
		base["type"] = "response.text.delta"
		base["delta"] = ev.Data["text"]
		return "response.text.delta", base, true
	case "reasoning.delta":
		base["type"] = "response.thinking.delta"
		base["delta"] = ev.Data["text"]
		return "response.thinking.delta", base, true
	case "tool.call":
		base["type"] = "response.tool_call"
		base["id"] = ev.Data["call_id"]
		base["name"] = ev.Data["name"]
		base["arguments"] = ev.Data["input"]
		return "response.tool_call", base, true
	case "tool.result":
		base["type"] = "response.tool_result"
		base["callId"] = ev.Data["call_id"]
		base["name"] = ev.Data["name"]
		base["output"] = ev.Data["output"]
		return "response.tool_result", base, true
	default:
		base["type"] = "response." + ev.Type
		base["data"] = ev.Data
		return "response." + ev.Type, base, true
	}
}

// writeSSEFrame encodes and flushes one SSE event/data frame.
func writeSSEFrame(w http.ResponseWriter, flusher http.Flusher, event string, payload any) {
	raw, _ := json.Marshal(payload)
	_, _ = fmt.Fprintf(w, "event: %s\ndata: %s\n\n", event, raw)
	if flusher != nil {
		flusher.Flush()
	}
}

// saveContinuation stores pending continuation metadata safely under Server mutex with bounded eviction.
func (s *Server) saveContinuation(id string, p pendingContinuation) {
	if id == "" {
		return
	}
	now := time.Now()
	p.CreatedAt = now
	s.mu.Lock()
	evictContinuations(s.continuations, now)
	s.continuations[id] = p
	s.mu.Unlock()
}

// lookupContinuation retrieves pending continuation metadata by ID.
func (s *Server) lookupContinuation(id string) (pendingContinuation, bool) {
	s.mu.RLock()
	p, ok := s.continuations[id]
	s.mu.RUnlock()
	return p, ok
}

// deleteContinuation removes resolved continuation metadata.
func (s *Server) deleteContinuation(id string) {
	s.mu.Lock()
	delete(s.continuations, id)
	s.mu.Unlock()
}

// recordResponse stores the latest owner-scoped response payload for GET /responses/{id} polling.
func (s *Server) recordResponse(id, userID, sessionID string, payload map[string]any) {
	now := time.Now()
	s.mu.Lock()
	evictCachedEntries(s.responses, now)
	s.responses[id] = cachedEntry{
		UserID:    userID,
		SessionID: sessionID,
		Payload:   payload,
		UpdatedAt: now,
	}
	s.mu.Unlock()
}

// firstString returns the first non-empty string value among candidate JSON keys.
func firstString(m map[string]any, keys ...string) string {
	for _, k := range keys {
		if v, ok := m[k].(string); ok && strings.TrimSpace(v) != "" {
			return v
		}
	}
	return ""
}
