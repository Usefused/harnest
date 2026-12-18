// Package httpserver exposes the native Go HTTP, SSE, A2A, and AG-UI runtime endpoints.
package httpserver

import (
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"strings"
	"sync"
	"time"

	"harnest.dev/harnest/internal/goruntime/contract"
)

// mountA2ARoutes mounts opt-in A2A discovery and JSON-RPC endpoints.
func (s *Server) mountA2ARoutes() {
	s.mux.HandleFunc("GET /.well-known/agent-card.json", s.handleAgentCard)
	s.mux.HandleFunc("POST /a2a", s.handleA2ARPC)
}

// mountAGUIRoutes mounts opt-in AG-UI SSE endpoint at /ag-ui.
func (s *Server) mountAGUIRoutes() {
	s.mux.HandleFunc("POST /ag-ui", s.handleAGUI)
}

// handleAgentCard returns the compiled A2A Agent Card JSON.
func (s *Server) handleAgentCard(w http.ResponseWriter, r *http.Request) {
	if _, ok := s.authenticate(w, r); !ok {
		return
	}
	writeJSON(w, http.StatusOK, s.buildAgentCard())
}

// a2aRPCRequest models an incoming A2A JSON-RPC 2.0 call.
type a2aRPCRequest struct {
	JSONRPC string         `json:"jsonrpc"`
	ID      any            `json:"id"`
	Method  string         `json:"method"`
	Params  map[string]any `json:"params"`
}

// handleA2ARPC dispatches A2A JSON-RPC methods (message/send, tasks/send, tasks/get).
func (s *Server) handleA2ARPC(w http.ResponseWriter, r *http.Request) {
	principal, ok := s.authenticate(w, r)
	if !ok {
		return
	}
	body, ok := s.readJSONObject(w, r)
	if !ok {
		return
	}
	raw, _ := json.Marshal(body)
	var rpc a2aRPCRequest
	_ = json.Unmarshal(raw, &rpc)

	switch rpc.Method {
	case "message/send", "tasks/send":
		s.handleA2ASend(w, r, principal, rpc)
	case "tasks/get":
		s.handleA2AGetTask(w, principal, rpc)
	default:
		writeJSON(w, http.StatusOK, map[string]any{
			"jsonrpc": "2.0",
			"id":      rpc.ID,
			"error":   map[string]any{"code": -32601, "message": fmt.Sprintf("method %q not found", rpc.Method)},
		})
	}
}

// handleA2ASend executes one turn via Runnable.Run and returns an A2A Task result envelope.
func (s *Server) handleA2ASend(w http.ResponseWriter, r *http.Request, principal contract.Principal, rpc a2aRPCRequest) {
	release, acquired := s.acquireSlot(r.Context())
	if !acquired {
		writeErrorJSON(w, http.StatusServiceUnavailable, "server busy or request cancelled")
		return
	}
	defer release()

	taskID := firstString(rpc.Params, "id", "taskId")
	if taskID == "" {
		taskID = newRandomID("task_")
	}
	sessID := extractA2ASessionID(rpc.Params, taskID)
	priorCount, ok := s.checkSessionAccess(w, r, sessID, principal)
	if !ok {
		return
	}
	inputText := extractA2AText(rpc.Params)

	runCtx, cancel := s.withRequestTimeout(r.Context())
	defer cancel()
	res, err := s.runnable.Run(runCtx, contract.RunRequest{
		RunID:     taskID,
		SessionID: sessID,
		Input:     inputText,
		Principal: principal,
	}, nil)
	if err != nil {
		writeJSON(w, http.StatusOK, map[string]any{
			"jsonrpc": "2.0",
			"id":      rpc.ID,
			"error":   map[string]any{"code": -32000, "message": err.Error()},
		})
		return
	}
	s.persistTurnMessages(runCtx, principal, sessID, inputText, res, priorCount)
	// Register continuation metadata when an A2A task pauses for input-required resume.
	if res.Status == contract.StatusSuspended && res.Suspend != nil {
		s.saveContinuation(res.Suspend.ContinuationID, pendingContinuation{
			RunID:     taskID,
			SessionID: sessID,
			UserID:    principal.UserID,
			Reason:    res.Suspend.Reason,
			State:     res.Suspend.State,
		})
	}
	task := buildA2ATask(taskID, sessID, res)
	now := time.Now()
	s.mu.Lock()
	evictCachedEntries(s.a2aTasks, now)
	s.a2aTasks[taskID] = cachedEntry{
		UserID:    principal.UserID,
		SessionID: sessID,
		Payload:   task,
		UpdatedAt: now,
	}
	s.mu.Unlock()
	writeJSON(w, http.StatusOK, map[string]any{
		"jsonrpc": "2.0",
		"id":      rpc.ID,
		"result":  task,
	})
}

// handleA2AGetTask retrieves a previously executed A2A Task owned by principal.
func (s *Server) handleA2AGetTask(w http.ResponseWriter, principal contract.Principal, rpc a2aRPCRequest) {
	taskID := firstString(rpc.Params, "id", "taskId")
	s.mu.RLock()
	entry, ok := s.a2aTasks[taskID]
	s.mu.RUnlock()
	// Hide missing and cross-user A2A tasks identically.
	if !ok || entry.UserID != principal.UserID {
		writeJSON(w, http.StatusOK, map[string]any{
			"jsonrpc": "2.0",
			"id":      rpc.ID,
			"error":   map[string]any{"code": -32001, "message": "task not found"},
		})
		return
	}
	writeJSON(w, http.StatusOK, map[string]any{"jsonrpc": "2.0", "id": rpc.ID, "result": entry.Payload})
}

// extractA2ASessionID extracts contextId/sessionId or defaults to taskID.
func extractA2ASessionID(params map[string]any, fallback string) string {
	if cid := firstString(params, "contextId", "sessionId"); cid != "" {
		return cid
	}
	if msg, ok := params["message"].(map[string]any); ok {
		if cid := firstString(msg, "contextId", "sessionId"); cid != "" {
			return cid
		}
	}
	return fallback
}

// extractA2AText collects text parts from an A2A message params object.
func extractA2AText(params map[string]any) string {
	msg, _ := params["message"].(map[string]any)
	parts, _ := msg["parts"].([]any)
	var texts []string
	for _, rawPart := range parts {
		part, ok := rawPart.(map[string]any)
		if !ok {
			continue
		}
		if t, ok := part["text"].(string); ok && t != "" {
			texts = append(texts, t)
		}
	}
	return strings.Join(texts, "\n")
}

// buildA2ATask formats a RunResult into an A2A Task JSON structure including suspend metadata on input-required.
func buildA2ATask(taskID, contextID string, res contract.RunResult) map[string]any {
	state := "completed"
	statusText := res.Text
	task := map[string]any{
		"id":        taskID,
		"contextId": contextID,
	}
	if res.Status == contract.StatusFailed {
		state = "failed"
		if statusText == "" {
			statusText = res.ErrorMessage
		}
	} else if res.Status == contract.StatusSuspended {
		state = "input-required"
		if res.Suspend != nil {
			if statusText == "" {
				statusText = res.Suspend.Message
			}
			task["metadata"] = map[string]any{
				"continuationId": res.Suspend.ContinuationID,
				"reason":         res.Suspend.Reason,
				"message":        res.Suspend.Message,
				"payload":        res.Suspend.Payload,
			}
		}
	}
	task["status"] = map[string]any{
		"state": state,
		"message": map[string]any{
			"role":  "agent",
			"parts": []map[string]any{{"kind": "text", "text": statusText}},
		},
	}
	task["artifacts"] = []map[string]any{{
		"artifactId": "art_" + taskID,
		"parts":      []map[string]any{{"kind": "text", "text": res.Text}},
	}}
	return task
}

// handleAGUI executes one turn and streams AG-UI protocol events over text/event-stream.
func (s *Server) handleAGUI(w http.ResponseWriter, r *http.Request) {
	principal, ok := s.authenticate(w, r)
	if !ok {
		return
	}
	body, ok := s.readJSONObject(w, r)
	if !ok {
		return
	}
	threadID := firstString(body, "threadId", "thread_id")
	if threadID == "" {
		threadID = newRandomID("thread_")
	}
	priorCount, ok := s.checkSessionAccess(w, r, threadID, principal)
	if !ok {
		return
	}
	release, acquired := s.acquireSlot(r.Context())
	if !acquired {
		writeErrorJSON(w, http.StatusServiceUnavailable, "server busy or request cancelled")
		return
	}
	defer release()

	runID := firstString(body, "runId", "run_id")
	if runID == "" {
		runID = newRandomID("run_")
	}
	state, _ := body["state"].(map[string]any)
	prompt := extractAGUIInputText(body)

	s.streamAGUIEvents(w, r, principal, threadID, runID, prompt, state, priorCount)
}

// streamAGUIEvents runs the entrypoint Runnable and encodes properly ordered, mutex-protected AG-UI SSE frames.
func (s *Server) streamAGUIEvents(w http.ResponseWriter, r *http.Request, principal contract.Principal, threadID, runID, prompt string, state map[string]any, priorCount int) {
	flusher, _ := w.(http.Flusher)
	w.Header().Set("Content-Type", "text/event-stream")
	w.Header().Set("Cache-Control", "no-cache")
	w.WriteHeader(http.StatusOK)

	emitter := newAGUIEmitter(w, flusher)
	emitter.send(map[string]any{"type": "RUN_STARTED", "threadId": threadID, "runId": runID})

	res, err := s.runnable.Run(r.Context(), contract.RunRequest{
		RunID:     runID,
		SessionID: threadID,
		Input:     prompt,
		State:     state,
		Principal: principal,
	}, emitter.handleEvent)
	s.finishAGUIStream(r.Context(), emitter, principal, threadID, runID, prompt, res, err, priorCount)
}

// finishAGUIStream closes open assistant messages, handles failures/suspensions, and emits RUN_FINISHED.
func (s *Server) finishAGUIStream(ctx context.Context, emitter *aguiEmitter, principal contract.Principal, threadID, runID, prompt string, res contract.RunResult, err error, priorCount int) {
	emitter.mu.Lock()
	defer emitter.mu.Unlock()
	emitter.closeMsgLocked()
	if err != nil || res.Status == contract.StatusFailed {
		errMsg := res.ErrorMessage
		if err != nil {
			errMsg = err.Error()
		}
		writeAGUIEvent(emitter.w, emitter.flusher, map[string]any{"type": "RUN_ERROR", "message": errMsg})
		return
	}
	s.persistTurnMessages(ctx, principal, threadID, prompt, res, priorCount)
	// Register continuation and emit a suspend event before concluding an interrupted AG-UI run.
	if res.Status == contract.StatusSuspended && res.Suspend != nil {
		s.saveContinuation(res.Suspend.ContinuationID, pendingContinuation{
			RunID:     runID,
			SessionID: threadID,
			UserID:    principal.UserID,
			Reason:    res.Suspend.Reason,
			State:     res.Suspend.State,
		})
		writeAGUIEvent(emitter.w, emitter.flusher, map[string]any{
			"type": "CUSTOM",
			"name": "suspend",
			"value": map[string]any{
				"continuationId": res.Suspend.ContinuationID,
				"reason":         res.Suspend.Reason,
				"message":        res.Suspend.Message,
				"payload":        res.Suspend.Payload,
			},
		})
	}
	writeAGUIEvent(emitter.w, emitter.flusher, map[string]any{"type": "RUN_FINISHED", "threadId": threadID, "runId": runID})
}

// aguiEmitter serializes AG-UI SSE writes and tracks open assistant message IDs across concurrent events.
type aguiEmitter struct {
	mu      sync.Mutex
	w       http.ResponseWriter
	flusher http.Flusher
	msgID   string
	msgOpen bool
}

// newAGUIEmitter creates a mutex-protected AG-UI SSE emitter.
func newAGUIEmitter(w http.ResponseWriter, flusher http.Flusher) *aguiEmitter {
	return &aguiEmitter{w: w, flusher: flusher}
}

// send writes one AG-UI event under lock.
func (e *aguiEmitter) send(payload map[string]any) {
	e.mu.Lock()
	writeAGUIEvent(e.w, e.flusher, payload)
	e.mu.Unlock()
}

// closeMsgLocked terminates an open assistant text message if one is active; caller must hold e.mu.
func (e *aguiEmitter) closeMsgLocked() {
	if !e.msgOpen {
		return
	}
	writeAGUIEvent(e.w, e.flusher, map[string]any{"type": "TEXT_MESSAGE_END", "messageId": e.msgID})
	e.msgOpen = false
	e.msgID = ""
}

// handleEvent translates internal StreamEvents into properly ordered AG-UI SSE frames.
func (e *aguiEmitter) handleEvent(ev contract.StreamEvent) {
	e.mu.Lock()
	defer e.mu.Unlock()
	switch ev.Type {
	case "text.delta":
		if !e.msgOpen {
			e.msgID = newRandomID("msg_")
			writeAGUIEvent(e.w, e.flusher, map[string]any{"type": "TEXT_MESSAGE_START", "messageId": e.msgID, "role": "assistant"})
			e.msgOpen = true
		}
		writeAGUIEvent(e.w, e.flusher, map[string]any{"type": "TEXT_MESSAGE_CONTENT", "messageId": e.msgID, "delta": ev.Data["text"]})
	case "tool.call":
		e.closeMsgLocked()
		writeAGUIEvent(e.w, e.flusher, map[string]any{"type": "TOOL_CALL_START", "toolCallId": ev.Data["call_id"], "toolCallName": ev.Data["name"]})
		argsRaw, _ := json.Marshal(ev.Data["input"])
		writeAGUIEvent(e.w, e.flusher, map[string]any{"type": "TOOL_CALL_ARGS", "toolCallId": ev.Data["call_id"], "delta": string(argsRaw)})
		writeAGUIEvent(e.w, e.flusher, map[string]any{"type": "TOOL_CALL_END", "toolCallId": ev.Data["call_id"]})
	case "tool.result":
		writeAGUIEvent(e.w, e.flusher, map[string]any{"type": "TOOL_CALL_RESULT", "toolCallId": ev.Data["call_id"], "content": stringifyAGUIValue(ev.Data["output"])})
	}
}

// stringifyAGUIValue encodes arbitrary tool output payloads into strings required by AG-UI TOOL_CALL_RESULT.
func stringifyAGUIValue(v any) string {
	if s, ok := v.(string); ok {
		return s
	}
	raw, err := json.Marshal(v)
	if err != nil {
		return fmt.Sprint(v)
	}
	return string(raw)
}

// extractAGUIInputText reads the latest user message text from AG-UI RunAgentInput.messages.
func extractAGUIInputText(body map[string]any) string {
	msgs, _ := body["messages"].([]any)
	for i := len(msgs) - 1; i >= 0; i-- {
		m, ok := msgs[i].(map[string]any)
		if !ok || m["role"] != "user" {
			continue
		}
		if s, ok := m["content"].(string); ok {
			return s
		}
	}
	return firstString(body, "input")
}

// writeAGUIEvent writes one AG-UI JSON SSE frame and flushes.
func writeAGUIEvent(w http.ResponseWriter, flusher http.Flusher, payload map[string]any) {
	raw, _ := json.Marshal(payload)
	_, _ = fmt.Fprintf(w, "data: %s\n\n", raw)
	if flusher != nil {
		flusher.Flush()
	}
}
