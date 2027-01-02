// Package httpserver durability routes implement the v0.5.1 response controls:
// POST /responses/{id}/cancel, GET /responses/{id}/events, POST /responses/{id}/signals/{name},
// and GET /responses/{id}/steps.
package httpserver

import (
	"context"
	"errors"
	"net/http"
	"strconv"
	"strings"
	"time"

	"harnest.dev/harnest/internal/goruntime/contract"
	"harnest.dev/harnest/internal/goruntime/durability"
)

const (
	// replayPollInterval bounds how often GET /responses/{id}/events checks for newly buffered frames.
	replayPollInterval = 50 * time.Millisecond
	// defaultReplayTimeout caps event following when no server request timeout is configured.
	defaultReplayTimeout = 300 * time.Second
)

// mountDurabilityRoutes registers the v0.5.1 /responses/{id}/* durability controls.
func (s *Server) mountDurabilityRoutes() {
	s.mux.HandleFunc("POST /responses/{id}/cancel", s.handleCancelResponse)
	s.mux.HandleFunc("GET /responses/{id}/events", s.handleResponseEvents)
	s.mux.HandleFunc("POST /responses/{id}/signals/{name}", s.handleSignalResponse)
	s.mux.HandleFunc("GET /responses/{id}/steps", s.handleResponseSteps)
}

// handleCancelResponse stops a working or waiting response owned by the caller and records the cancelled receipt.
func (s *Server) handleCancelResponse(w http.ResponseWriter, r *http.Request) {
	runID := r.PathValue("id")
	principal, rec, ok := s.loadOwnedRunStatus(w, r, runID)
	// Abort when authentication, query validation, lookup, or session scoping failed.
	if !ok {
		return
	}
	stopped := s.runEvents.cancel(runID)
	// Only working or waiting responses can be cancelled; ended ones conflict like v0.5.1.
	if !stopped && !isCancellableStatus(rec.Status) {
		writeErrorJSON(w, http.StatusConflict, "Response has already ended")
		return
	}
	s.cancelRunWaits(r.Context(), principal.UserID, runID)
	receipt := cancelledReceipt(runID, rec.SessionID)
	s.recordResponse(r.Context(), runID, principal.UserID, rec.SessionID, "cancelled", receipt, "")
	s.traces.finish(runID, "cancelled", "", "")
	writeJSON(w, http.StatusOK, receipt)
}

// isCancellableStatus reports whether a recorded receipt still represents working or waiting work.
func isCancellableStatus(status string) bool {
	return status == "in_progress" || status == "requires_action"
}

// cancelledReceipt builds the v0.5.1 cancelled polling receipt.
func cancelledReceipt(runID, sessionID string) map[string]any {
	return map[string]any{
		"id":         runID,
		"sessionId":  sessionID,
		"status":     "cancelled",
		"outputText": "",
		"output":     []any{},
		"metadata":   map[string]any{},
	}
}

// cancelRunWaits marks any pending WaitRecords belonging to (userID, runID) as cancelled.
func (s *Server) cancelRunWaits(ctx context.Context, userID, runID string) {
	waits, err := s.durability.ListWaits(ctx, userID)
	// Ignore listing errors during best-effort wait revocation.
	if err != nil {
		return
	}
	for _, wait := range waits {
		// Cancel only active waits tied to the cancelled response ID.
		if wait.RunID == runID && wait.Status != "cancelled" {
			wait.Status = "cancelled"
			_ = s.durability.SaveWait(ctx, wait)
		}
	}
}

// handleResponseEvents replays frames after ?after and follows the response until its terminal frame.
func (s *Server) handleResponseEvents(w http.ResponseWriter, r *http.Request) {
	runID := r.PathValue("id")
	after, ok := parseReplayCursor(w, r)
	// parseReplayCursor already wrote the 422 validation error.
	if !ok {
		return
	}
	_, rec, ok := s.loadOwnedRunStatus(w, r, runID)
	// Abort when authentication, query validation, lookup, or session scoping failed.
	if !ok {
		return
	}
	flusher, _ := w.(http.Flusher)
	w.Header().Set("Content-Type", "text/event-stream")
	w.Header().Set("Cache-Control", "no-cache")
	w.WriteHeader(http.StatusOK)
	s.followReplay(r.Context(), w, flusher, runID, rec, after)
}

// parseReplayCursor validates the optional integer ?after cursor (default -1, minimum -1).
func parseReplayCursor(w http.ResponseWriter, r *http.Request) (int, bool) {
	raw := r.URL.Query().Get("after")
	// Omitted cursors replay from the beginning.
	if !r.URL.Query().Has("after") {
		return -1, true
	}
	value, err := strconv.Atoi(strings.TrimSpace(raw))
	// FastAPI reports non-integer and out-of-range query values as 422.
	if err != nil {
		writeValidationError(w, []any{"query", "after"}, "int_parsing", "Input should be a valid integer, unable to parse string as an integer", raw)
		return 0, false
	}
	// The cursor may not precede the -1 "from the beginning" sentinel.
	if value < -1 {
		writeValidationError(w, []any{"query", "after"}, "greater_than_equal", "Input should be greater than or equal to -1", raw)
		return 0, false
	}
	return value, true
}

// followReplay writes buffered frames after the cursor and keeps polling until a terminal frame, timeout, or disconnect.
func (s *Server) followReplay(ctx context.Context, w http.ResponseWriter, flusher http.Flusher, runID string, rec *contract.RunStatusRecord, after int) {
	timeout := s.requestTimeout
	// Fall back to a bounded follow window when no request timeout is configured.
	if timeout <= 0 {
		timeout = defaultReplayTimeout
	}
	deadline := time.Now().Add(timeout)
	cursor := after
	frames := s.resolveReplayFrames(runID, rec, after)
	for {
		for _, fr := range frames {
			writeSSEFrame(w, flusher, fr.Event, fr.Data)
			cursor = fr.Sequence
			// Stop following once the stream reached its terminal frame.
			if isTerminalFrame(fr.Event) {
				return
			}
		}
		// Stop when the client disconnected or the follow window elapsed.
		if ctx.Err() != nil || time.Now().After(deadline) {
			return
		}
		time.Sleep(replayPollInterval)
		frames = s.runEvents.framesAfter(runID, cursor)
	}
}

// isTerminalFrame reports whether a frame ends a response stream.
func isTerminalFrame(event string) bool {
	return event == "response.completed" || event == "error"
}

// resolveReplayFrames returns buffered frames after the cursor, synthesizing a terminal frame after a restart.
func (s *Server) resolveReplayFrames(runID string, rec *contract.RunStatusRecord, after int) []recordedSSEFrame {
	frames := s.runEvents.framesAfter(runID, after)
	// Synthesize a terminal frame from the persisted receipt when the in-memory buffer was lost.
	if len(frames) == 0 && after < 0 && rec.Response != nil && !isCancellableStatus(rec.Status) {
		synthetic := shallowCopyMap(rec.Response)
		delete(synthetic, "id")
		synthetic["type"] = "response.completed"
		synthetic["responseId"] = runID
		synthetic["sequence"] = 0
		return []recordedSSEFrame{{Event: "response.completed", Sequence: 0, Data: synthetic}}
	}
	return frames
}

// handleSignalResponse delivers a named signal payload to an active response owned by the caller.
func (s *Server) handleSignalResponse(w http.ResponseWriter, r *http.Request) {
	runID := r.PathValue("id")
	principal, ok := s.authenticate(w, r)
	// Abort if authentication fails.
	if !ok {
		return
	}
	payload, ok := s.readJSONObject(w, r)
	// readJSONObject already wrote 400, 413, or 415.
	if !ok {
		return
	}
	// Signals are accepted only for responses owned by the caller (and session, when given).
	rec, owned := s.findSignalTarget(r, runID, principal.UserID)
	if !owned {
		writeErrorJSON(w, http.StatusNotFound, "Signal not found")
		return
	}
	// Reject signals when no coordinator waiter or active/cancellable run exists.
	if !s.signalTargetAcceptsDelivery(runID, rec) {
		writeErrorJSON(w, http.StatusConflict, "Response is not waiting for signals")
		return
	}
	name := r.PathValue("name")
	value := unwrapSignalPayload(payload)
	// Route directly to RunCoordinator when wired so real WaitForSignal waiters wake immediately.
	if s.runCoordinator != nil && !s.deliverCoordinatorSignal(w, runID, name, value) {
		return
	}
	s.runEvents.recordSignal(runID, name, value)
	writeJSON(w, http.StatusOK, map[string]any{"id": runID, "status": "accepted"})
}

// signalTargetAcceptsDelivery reports whether runID can accept a signal directly or via RunCoordinator.
func (s *Server) signalTargetAcceptsDelivery(runID string, rec *contract.RunStatusRecord) bool {
	return s.runCoordinator != nil || s.runEvents.hasActiveCancel(runID) || isCancellableStatus(rec.Status)
}

// unwrapSignalPayload unwraps a lone {"payload": value} envelope to match v0.5.1 semantics.
func unwrapSignalPayload(payload map[string]any) any {
	if inner, exists := payload["payload"]; exists && len(payload) == 1 {
		return inner
	}
	return payload
}

// deliverCoordinatorSignal delivers value to RunCoordinator and writes 409/400 on unawaited or invalid signals.
func (s *Server) deliverCoordinatorSignal(w http.ResponseWriter, runID, name string, value any) bool {
	err := s.runCoordinator.DeliverSignal(runID, name, normalizeSignalPayloadMap(value))
	// Reject unawaited signals with HTTP 409 Conflict instead of buffering blindly.
	if errors.Is(err, durability.ErrSignalNotAwaited) {
		writeErrorJSON(w, http.StatusConflict, "Response is not waiting for signals")
		return false
	}
	// Surface invalid run ID or signal name errors as HTTP 400.
	if err != nil {
		writeErrorJSON(w, http.StatusBadRequest, err.Error())
		return false
	}
	return true
}

// normalizeSignalPayloadMap wraps non-object signal values so RunCoordinator always receives a map[string]any.
func normalizeSignalPayloadMap(value any) map[string]any {
	if m, ok := value.(map[string]any); ok && m != nil {
		return m
	}
	if value == nil {
		return map[string]any{}
	}
	return map[string]any{"payload": value}
}

// findSignalTarget returns the caller-owned RunStatusRecord, scoping to ?sessionId when supplied.
func (s *Server) findSignalTarget(r *http.Request, runID, userID string) (*contract.RunStatusRecord, bool) {
	rec, err := s.durability.GetRunStatus(r.Context(), runID)
	// Missing or unreadable responses cannot receive signals.
	if err != nil || rec == nil || rec.UserID != userID {
		return nil, false
	}
	sessionID := r.URL.Query().Get("sessionId")
	// Reject signals addressed to a different session ID than the response owns.
	if r.URL.Query().Has("sessionId") && rec.SessionID != sessionID {
		return nil, false
	}
	return rec, true
}

// handleResponseSteps lists recorded payload-free step names and completion timestamps for an owned response.
func (s *Server) handleResponseSteps(w http.ResponseWriter, r *http.Request) {
	runID := r.PathValue("id")
	_, _, ok := s.loadOwnedRunStatus(w, r, runID)
	// Abort when authentication, query validation, lookup, or session scoping failed.
	if !ok {
		return
	}
	// This server issues no step cursors, so any supplied cursor is invalid.
	if r.URL.Query().Get("cursor") != "" {
		writeErrorJSON(w, http.StatusBadRequest, "Invalid step cursor")
		return
	}
	writeJSON(w, http.StatusOK, map[string]any{
		"steps":      s.runEvents.listSteps(runID),
		"nextCursor": nil,
	})
}
