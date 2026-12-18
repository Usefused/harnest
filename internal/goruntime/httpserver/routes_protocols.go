// Package httpserver exposes the native Go HTTP, SSE, A2A, and AG-UI runtime endpoints.
package httpserver

import (
	"encoding/json"
	"fmt"
	"net/http"
	"strings"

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
		s.handleA2AGetTask(w, rpc)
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
	inputText := extractA2AText(rpc.Params)

	res, err := s.runnable.Run(r.Context(), contract.RunRequest{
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
	task := buildA2ATask(taskID, sessID, res)
	s.mu.Lock()
	s.a2aTasks[taskID] = task
	s.mu.Unlock()
	writeJSON(w, http.StatusOK, map[string]any{
		"jsonrpc": "2.0",
		"id":      rpc.ID,
		"result":  task,
	})
}

// handleA2AGetTask retrieves a previously executed A2A Task by ID.
func (s *Server) handleA2AGetTask(w http.ResponseWriter, rpc a2aRPCRequest) {
	taskID := firstString(rpc.Params, "id", "taskId")
	s.mu.RLock()
	task, ok := s.a2aTasks[taskID]
	s.mu.RUnlock()
	if !ok {
		writeJSON(w, http.StatusOK, map[string]any{
			"jsonrpc": "2.0",
			"id":      rpc.ID,
			"error":   map[string]any{"code": -32001, "message": "task not found"},
		})
		return
	}
	writeJSON(w, http.StatusOK, map[string]any{"jsonrpc": "2.0", "id": rpc.ID, "result": task})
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

// buildA2ATask formats a RunResult into an A2A Task JSON structure.
func buildA2ATask(taskID, contextID string, res contract.RunResult) map[string]any {
	state := "completed"
	if res.Status == contract.StatusFailed {
		state = "failed"
	} else if res.Status == contract.StatusSuspended {
		state = "input-required"
	}
	return map[string]any{
		"id":        taskID,
		"contextId": contextID,
		"status": map[string]any{
			"state": state,
			"message": map[string]any{
				"role":  "agent",
				"parts": []map[string]any{{"kind": "text", "text": res.Text}},
			},
		},
		"artifacts": []map[string]any{{
			"artifactId": "art_" + taskID,
			"parts":      []map[string]any{{"kind": "text", "text": res.Text}},
		}},
	}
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
	release, acquired := s.acquireSlot(r.Context())
	if !acquired {
		writeErrorJSON(w, http.StatusServiceUnavailable, "server busy or request cancelled")
		return
	}
	defer release()

	threadID := firstString(body, "threadId", "thread_id")
	if threadID == "" {
		threadID = newRandomID("thread_")
	}
	runID := firstString(body, "runId", "run_id")
	if runID == "" {
		runID = newRandomID("run_")
	}
	state, _ := body["state"].(map[string]any)
	prompt := extractAGUIInputText(body)

	s.streamAGUIEvents(w, r, principal, threadID, runID, prompt, state)
}

// streamAGUIEvents runs the entrypoint Runnable and encodes AG-UI SSE frames.
func (s *Server) streamAGUIEvents(w http.ResponseWriter, r *http.Request, principal contract.Principal, threadID, runID, prompt string, state map[string]any) {
	flusher, _ := w.(http.Flusher)
	w.Header().Set("Content-Type", "text/event-stream")
	w.Header().Set("Cache-Control", "no-cache")
	w.WriteHeader(http.StatusOK)

	writeAGUIEvent(w, flusher, map[string]any{"type": "RUN_STARTED", "threadId": threadID, "runId": runID})
	msgID := newRandomID("msg_")
	msgOpen := false
	emit := func(ev contract.StreamEvent) {
		switch ev.Type {
		case "text.delta":
			if !msgOpen {
				writeAGUIEvent(w, flusher, map[string]any{"type": "TEXT_MESSAGE_START", "messageId": msgID, "role": "assistant"})
				msgOpen = true
			}
			writeAGUIEvent(w, flusher, map[string]any{"type": "TEXT_MESSAGE_CONTENT", "messageId": msgID, "delta": ev.Data["text"]})
		case "tool.call":
			writeAGUIEvent(w, flusher, map[string]any{"type": "TOOL_CALL_START", "toolCallId": ev.Data["call_id"], "toolCallName": ev.Data["name"]})
		case "tool.result":
			writeAGUIEvent(w, flusher, map[string]any{"type": "TOOL_CALL_END", "toolCallId": ev.Data["call_id"]})
			writeAGUIEvent(w, flusher, map[string]any{"type": "TOOL_CALL_RESULT", "toolCallId": ev.Data["call_id"], "content": ev.Data["output"]})
		}
	}

	res, err := s.runnable.Run(r.Context(), contract.RunRequest{
		RunID:     runID,
		SessionID: threadID,
		Input:     prompt,
		State:     state,
		Principal: principal,
	}, emit)
	if msgOpen {
		writeAGUIEvent(w, flusher, map[string]any{"type": "TEXT_MESSAGE_END", "messageId": msgID})
	}
	if err != nil || res.Status == contract.StatusFailed {
		errMsg := res.ErrorMessage
		if err != nil {
			errMsg = err.Error()
		}
		writeAGUIEvent(w, flusher, map[string]any{"type": "RUN_ERROR", "message": errMsg})
		return
	}
	writeAGUIEvent(w, flusher, map[string]any{"type": "RUN_FINISHED", "threadId": threadID, "runId": runID})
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
