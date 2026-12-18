// Package httpserver exposes the native Go HTTP, SSE, A2A, and AG-UI runtime endpoints.
package httpserver

import (
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"strings"

	"harnest.dev/harnest/internal/goruntime/contract"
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
	release, acquired := s.acquireSlot(r.Context())
	if !acquired {
		writeErrorJSON(w, http.StatusServiceUnavailable, "server busy or request cancelled")
		return
	}
	defer release()

	if req.Stream {
		s.serveResponseSSE(w, r, principal, req)
		return
	}
	res, err := s.executeTurn(r.Context(), principal, req, nil)
	if err != nil {
		writeErrorJSON(w, http.StatusInternalServerError, err.Error())
		return
	}
	wire := s.buildResponseJSON(req.RunID, req.SessionID, principal.UserID, req.Metadata, res)
	s.recordResponse(req.RunID, wire)
	writeJSON(w, http.StatusOK, wire)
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
	pending, found := s.lookupContinuation(req.ContinuationID)
	sessID := req.SessionID
	runID := req.RunID
	reason := req.Reason
	state := req.State
	// Rehydrate stored session, run, and checkpoint state when caller passed only continuationId.
	if found {
		if pending.UserID != "" && pending.UserID != principal.UserID {
			return contract.RunResult{}, fmt.Errorf("continuation %q not found", req.ContinuationID)
		}
		sessID = pending.SessionID
		runID = pending.RunID
		if reason == "" {
			reason = pending.Reason
		}
		if len(state) == 0 {
			state = pending.State
		}
	}
	res, err := s.runnable.Resume(ctx, contract.ResumeRequest{
		RunID:          runID,
		SessionID:      sessID,
		ContinuationID: req.ContinuationID,
		Reason:         reason,
		State:          state,
		Payload:        req.Payload,
		Principal:      principal,
	}, emit)
	if err == nil && res.Status != contract.StatusSuspended {
		s.deleteContinuation(req.ContinuationID)
	}
	return res, err
}

// serveResponseSSE streams response.created, incremental deltas, and terminal response.completed frames.
func (s *Server) serveResponseSSE(w http.ResponseWriter, r *http.Request, principal contract.Principal, req parsedResponseReq) {
	flusher, _ := w.(http.Flusher)
	w.Header().Set("Content-Type", "text/event-stream")
	w.Header().Set("Cache-Control", "no-cache")
	w.Header().Set("Connection", "keep-alive")
	w.WriteHeader(http.StatusOK)

	seq := 0
	writeSSEFrame(w, flusher, "response.created", map[string]any{
		"type":       "response.created",
		"sequence":   seq,
		"responseId": req.RunID,
		"sessionId":  req.SessionID,
		"metadata":   req.Metadata,
	})
	seq++

	var collected []contract.StreamEvent
	emit := func(ev contract.StreamEvent) {
		collected = append(collected, ev)
		if name, payload, ok := translateStreamEvent(ev, seq, req.RunID, req.SessionID); ok {
			writeSSEFrame(w, flusher, name, payload)
			seq++
		}
	}

	res, err := s.executeTurn(r.Context(), principal, req, emit)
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
	s.recordResponse(req.RunID, wire)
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

// handleGetResponse returns a previously recorded response status payload.
func (s *Server) handleGetResponse(w http.ResponseWriter, r *http.Request) {
	if _, ok := s.authenticate(w, r); !ok {
		return
	}
	id := r.PathValue("id")
	s.mu.RLock()
	rec, ok := s.responses[id]
	s.mu.RUnlock()
	if !ok {
		writeErrorJSON(w, http.StatusNotFound, "Response not found")
		return
	}
	writeJSON(w, http.StatusOK, rec)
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
	release, acquired := s.acquireSlot(r.Context())
	if !acquired {
		writeErrorJSON(w, http.StatusServiceUnavailable, "server busy or request cancelled")
		return
	}
	defer release()

	res, err := s.resumeTurn(r.Context(), principal, req, nil)
	if err != nil {
		writeErrorJSON(w, http.StatusInternalServerError, err.Error())
		return
	}
	wire := s.buildResponseJSON(req.RunID, req.SessionID, principal.UserID, req.Metadata, res)
	s.recordResponse(req.RunID, wire)
	writeJSON(w, http.StatusOK, wire)
}

// buildContinuationReq validates ownership and fills stored RunID/SessionID onto a continuation resume request.
func (s *Server) buildContinuationReq(w http.ResponseWriter, principal contract.Principal, body map[string]any, contID, reason string) (parsedResponseReq, bool) {
	pending, found := s.lookupContinuation(contID)
	sessID := firstString(body, "sessionId", "session_id")
	if !found && sessID == "" {
		writeErrorJSON(w, http.StatusNotFound, "Continuation not found")
		return parsedResponseReq{}, false
	}
	if found && pending.UserID != "" && pending.UserID != principal.UserID {
		writeErrorJSON(w, http.StatusNotFound, "Continuation not found")
		return parsedResponseReq{}, false
	}
	runID := firstString(body, "runId", "run_id")
	if found {
		runID = firstNonEmptyStr(runID, pending.RunID)
		sessID = firstNonEmptyStr(sessID, pending.SessionID)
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

// saveContinuation stores pending continuation metadata safely under Server mutex.
func (s *Server) saveContinuation(id string, p pendingContinuation) {
	if id == "" {
		return
	}
	s.mu.Lock()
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

// recordResponse stores the latest response payload for GET /responses/{id} polling.
func (s *Server) recordResponse(id string, payload map[string]any) {
	s.mu.Lock()
	s.responses[id] = payload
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
