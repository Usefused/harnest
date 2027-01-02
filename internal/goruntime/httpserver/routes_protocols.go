// Package httpserver protocol routes mount the v0.5.1 opt-in A2A Agent Card, card-declared
// A2A JSON-RPC bindings, and the canonical POST /agui SSE bridge.
package httpserver

import (
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"net/url"
	"reflect"
	"strconv"
	"strings"
	"sync"

	"harnest.dev/harnest/internal/goruntime/contract"
)

// mountA2ARoutes mounts /.well-known/agent-card.json, card-declared JSON-RPC bindings, and HTTP+JSON routes.
func (s *Server) mountA2ARoutes() {
	s.mux.HandleFunc("GET /.well-known/agent-card.json", s.handleAgentCard)
	paths := s.declaredA2AJSONRPCPaths()
	s.a2aJSONRPCPaths = make(map[string]bool, len(paths))
	for _, rpcPath := range paths {
		s.a2aJSONRPCPaths[rpcPath] = true
		pattern := "POST " + rpcPath
		// Pin root bindings to exact "/" so Go ServeMux does not treat "/" as a subtree catch-all.
		if rpcPath == "/" {
			pattern = "POST /{$}"
		}
		s.mux.HandleFunc(pattern, s.handleA2ARPC)
	}
	s.mountA2AHTTPJSONRoutes()
}

// isA2AJSONRPCRequest reports whether r targets a declared A2A JSON-RPC endpoint.
func (s *Server) isA2AJSONRPCRequest(r *http.Request) bool {
	// Honor requests explicitly tagged by handleA2ARPC even when called directly outside ServeMux.
	if flagged, ok := r.Context().Value(a2aJSONRPCCtxKey).(bool); ok && flagged {
		return true
	}
	// Only POST requests targeting declared JSON-RPC interface paths return JSON-RPC 2.0 error envelopes.
	if r.Method != http.MethodPost || len(s.a2aJSONRPCPaths) == 0 {
		return false
	}
	clean := strings.TrimRight(r.URL.Path, "/")
	if clean == "" {
		clean = "/"
	}
	return s.a2aJSONRPCPaths[clean]
}

// writeAuthErrorJSON writes a JSON-RPC 2.0 error envelope on A2A JSON-RPC routes and standard detail JSON elsewhere.
func (s *Server) writeAuthErrorJSON(w http.ResponseWriter, r *http.Request, status int, detail string) {
	// Preserve JSON-RPC 2.0 framing on A2A RPC auth/principal rejections while keeping the HTTP status code.
	if s.isA2AJSONRPCRequest(r) {
		writeA2ARPCError(w, status, nil, a2aAuthErrorCode(status), detail)
		return
	}
	writeErrorJSON(w, status, detail)
}

// a2aAuthErrorCode maps HTTP auth/principal failure statuses to A2A JSON-RPC error codes.
func a2aAuthErrorCode(status int) int {
	// Use dedicated JSON-RPC server-error codes for authorization, authentication, and server failures.
	switch {
	case status == http.StatusForbidden:
		return -32003
	case status >= http.StatusInternalServerError:
		return -32000
	default:
		return -32001
	}
}

// writeA2ARPCError writes a JSON-RPC 2.0 error envelope with the given HTTP status code.
func writeA2ARPCError(w http.ResponseWriter, httpStatus int, id any, code int, message string) {
	writeJSON(w, httpStatus, map[string]any{
		"jsonrpc": "2.0",
		"id":      id,
		"error":   map[string]any{"code": code, "message": message},
	})
}

// declaredA2AJSONRPCPaths extracts normalized, deduplicated JSON-RPC URL paths from AgentCard.supportedInterfaces.
func (s *Server) declaredA2AJSONRPCPaths() []string {
	card := s.buildAgentCard()
	interfaces := extractCardInterfaceMaps(card["supportedInterfaces"])
	seen := make(map[string]bool, len(interfaces))
	paths := make([]string, 0, len(interfaces))
	for _, iface := range interfaces {
		rpcPath, ok := parseA2AJSONRPCInterfacePath(iface)
		// Skip non-JSONRPC bindings, malformed URLs, and duplicate path declarations.
		if !ok || seen[rpcPath] {
			continue
		}
		seen[rpcPath] = true
		paths = append(paths, rpcPath)
	}
	return paths
}

// extractCardInterfaceMaps normalizes supportedInterfaces whether stored as []any or []map[string]any.
func extractCardInterfaceMaps(raw any) []map[string]any {
	// Handle typed map slices constructed directly in Go configuration or tests.
	if typed, ok := raw.([]map[string]any); ok {
		return typed
	}
	items, ok := raw.([]any)
	// Return nil when supportedInterfaces is absent or not an array.
	if !ok {
		return nil
	}
	out := make([]map[string]any, 0, len(items))
	for _, item := range items {
		// Retain only object entries inside supportedInterfaces.
		if m, isMap := item.(map[string]any); isMap {
			out = append(out, m)
		}
	}
	return out
}

// parseA2AJSONRPCInterfacePath extracts the normalized HTTP path for a JSONRPC supportedInterfaces entry.
func parseA2AJSONRPCInterfacePath(iface map[string]any) (string, bool) {
	binding := strings.ToUpper(strings.NewReplacer("-", "", "_", "").Replace(firstString(iface, "protocolBinding")))
	// Mount only JSON-RPC bindings on the JSON-RPC handler, matching v0.5.1 _binding_name.
	if binding != "JSONRPC" {
		return "", false
	}
	rawURL := firstString(iface, "url")
	// Require a non-empty interface URL string to derive a route path.
	if rawURL == "" {
		return "", false
	}
	parsed, err := url.Parse(rawURL)
	// Ignore unparseable interface URLs rather than mounting corrupt patterns.
	if err != nil {
		return "", false
	}
	clean := strings.TrimRight(parsed.Path, "/")
	// Normalize empty or root paths to "/" matching v0.5.1 _declared_bindings.
	if clean == "" {
		return "/", true
	}
	// Prefix relative paths with "/" so ServeMux receives a valid route path.
	if !strings.HasPrefix(clean, "/") {
		clean = "/" + clean
	}
	return clean, true
}

// mountAGUIRoutes mounts the opt-in AG-UI SSE bridge at the canonical v0.5.1 /agui path.
func (s *Server) mountAGUIRoutes() {
	s.mux.HandleFunc("POST /agui", s.handleAGUI)
}

// handleAgentCard returns the compiled A2A Agent Card JSON for public discovery.
func (s *Server) handleAgentCard(w http.ResponseWriter, _ *http.Request) {
	writeJSON(w, http.StatusOK, s.buildAgentCard())
}

// a2aRPCRequest models an incoming A2A JSON-RPC 2.0 call.
type a2aRPCRequest struct {
	JSONRPC string         `json:"jsonrpc"`
	ID      any            `json:"id"`
	Method  string         `json:"method"`
	Params  map[string]any `json:"params"`
}

// handleA2ARPC dispatches A2A JSON-RPC methods (message/send, tasks/send, tasks/get, tasks/list).
func (s *Server) handleA2ARPC(w http.ResponseWriter, r *http.Request) {
	// Tag context so auth-first rejections emit JSON-RPC 2.0 envelopes even when invoked directly in unit tests.
	r = r.WithContext(context.WithValue(r.Context(), a2aJSONRPCCtxKey, true))
	principal, ok := s.authenticate(w, r)
	// Abort if authentication or agent_principal verification fails (already wrote JSON-RPC error envelope).
	if !ok {
		return
	}
	body, ok := s.readJSONObject(w, r)
	// readJSONObject already wrote 400, 413, or 415.
	if !ok {
		return
	}
	raw, _ := json.Marshal(body)
	var rpc a2aRPCRequest
	_ = json.Unmarshal(raw, &rpc)

	// Dispatch A2A v1.0 and legacy JSON-RPC method names, or report -32601 Method Not Found.
	switch rpc.Method {
	case "SendMessage", "message/send", "tasks/send":
		s.handleA2ASend(w, r, principal, rpc)
	case "SendStreamingMessage", "message/stream":
		s.streamA2ATask(w, r, principal, rpc.Params, rpc.ID, true)
	case "GetTask", "tasks/get":
		s.handleA2AGetTask(w, r.Context(), principal, rpc)
	case "ListTasks", "tasks/list":
		s.handleA2AListTasksRPC(w, r.Context(), principal, rpc)
	case "CancelTask", "tasks/cancel":
		s.handleA2ACancelTaskRPC(w, r.Context(), principal, rpc)
	case "SubscribeToTask", "tasks/resubscribe":
		s.subscribeA2ATask(w, r, principal, extractA2ATaskID(rpc.Params), rpc.ID, true)
	default:
		writeJSON(w, http.StatusOK, map[string]any{
			"jsonrpc": "2.0",
			"id":      rpc.ID,
			"error":   map[string]any{"code": -32601, "message": fmt.Sprintf("method %q not found", rpc.Method)},
		})
	}
}

// handleA2ASend executes or resumes one turn via executeA2ASend and replies with a JSON-RPC 2.0 envelope.
func (s *Server) handleA2ASend(w http.ResponseWriter, r *http.Request, principal contract.Principal, rpc a2aRPCRequest) {
	task, rpcErr := s.executeA2ASend(r.Context(), w, r, principal, rpc.Params, nil)
	// Return JSON-RPC error envelopes for execution failures (session access already wrote HTTP status).
	if rpcErr != nil {
		if rpcErr.http == http.StatusServiceUnavailable {
			writeErrorJSON(w, http.StatusServiceUnavailable, rpcErr.message)
			return
		}
		if rpcErr.http == http.StatusNotFound {
			return
		}
		writeJSON(w, http.StatusOK, map[string]any{
			"jsonrpc": "2.0",
			"id":      rpc.ID,
			"error":   map[string]any{"code": rpcErr.code, "message": rpcErr.message},
		})
		return
	}
	writeJSON(w, http.StatusOK, map[string]any{"jsonrpc": "2.0", "id": rpc.ID, "result": task})
}

// handleA2ACancelTaskRPC cancels a persisted A2A task over JSON-RPC.
func (s *Server) handleA2ACancelTaskRPC(w http.ResponseWriter, ctx context.Context, principal contract.Principal, rpc a2aRPCRequest) {
	task, rpcErr := s.cancelA2ATask(ctx, principal, extractA2ATaskID(rpc.Params))
	// Surface not-found or conflict errors inside the JSON-RPC envelope.
	if rpcErr != nil {
		writeJSON(w, http.StatusOK, map[string]any{
			"jsonrpc": "2.0",
			"id":      rpc.ID,
			"error":   map[string]any{"code": rpcErr.code, "message": rpcErr.message},
		})
		return
	}
	writeJSON(w, http.StatusOK, map[string]any{"jsonrpc": "2.0", "id": rpc.ID, "result": task})
}

// maybeSaveA2AContinuation persists a WaitRecord when an A2A task suspends for input-required resume.
func (s *Server) maybeSaveA2AContinuation(ctx context.Context, taskID, sessID, userID string, res contract.RunResult) {
	// Skip saving continuation metadata when the turn completed without suspending.
	if res.Status != contract.StatusSuspended || res.Suspend == nil {
		return
	}
	s.saveContinuation(ctx, contract.WaitRecord{
		ContinuationID: res.Suspend.ContinuationID,
		RunID:          taskID,
		SessionID:      sessID,
		UserID:         userID,
		Reason:         res.Suspend.Reason,
		Message:        res.Suspend.Message,
		Payload:        res.Suspend.Payload,
		State:          res.Suspend.State,
		Status:         "pending",
	})
}

// extractA2ATaskState reads the status.state string from an A2A task envelope.
func extractA2ATaskState(task map[string]any) string {
	status, _ := task["status"].(map[string]any)
	// Return explicit status.state string when present.
	if st, ok := status["state"].(string); ok && st != "" {
		return st
	}
	return "completed"
}

// handleA2AGetTask retrieves a persisted A2A Task owned by principal.
func (s *Server) handleA2AGetTask(w http.ResponseWriter, ctx context.Context, principal contract.Principal, rpc a2aRPCRequest) {
	taskID := firstString(rpc.Params, "id", "taskId")
	rec, err := s.durability.GetA2ATask(ctx, taskID)
	// Hide missing and cross-user A2A tasks identically.
	if err != nil || rec == nil || rec.UserID != principal.UserID {
		writeJSON(w, http.StatusOK, map[string]any{
			"jsonrpc": "2.0",
			"id":      rpc.ID,
			"error":   map[string]any{"code": -32001, "message": "task not found"},
		})
		return
	}
	writeJSON(w, http.StatusOK, map[string]any{"jsonrpc": "2.0", "id": rpc.ID, "result": rec.Payload})
}

// handleA2AListTasksRPC returns paginated A2A tasks for principal over JSON-RPC.
func (s *Server) handleA2AListTasksRPC(w http.ResponseWriter, ctx context.Context, principal contract.Principal, rpc a2aRPCRequest) {
	limit := parseIntParam(rpc.Params["limit"], 50)
	offset := parseIntParam(rpc.Params["offset"], 0)
	// Override numeric offset when an opaque cursor string was supplied.
	if cur := firstString(rpc.Params, "cursor"); cur != "" {
		offset = parseCursorOffset(cur, offset)
	}
	page, err := s.listA2ATaskPage(ctx, principal.UserID, limit, offset)
	// Report storage query errors as JSON-RPC server errors.
	if err != nil {
		writeJSON(w, http.StatusOK, map[string]any{
			"jsonrpc": "2.0",
			"id":      rpc.ID,
			"error":   map[string]any{"code": -32000, "message": err.Error()},
		})
		return
	}
	writeJSON(w, http.StatusOK, map[string]any{"jsonrpc": "2.0", "id": rpc.ID, "result": page})
}

// listA2ATaskPage fetches limit+1 rows to compute nextCursor accurately without extra queries.
func (s *Server) listA2ATaskPage(ctx context.Context, userID string, limit, offset int) (map[string]any, error) {
	// Default non-positive limits to 50.
	if limit <= 0 {
		limit = 50
	}
	// Cap page size at 200 to prevent unbounded single-call reads.
	if limit > 200 {
		limit = 200
	}
	// Clamp negative offsets to zero.
	if offset < 0 {
		offset = 0
	}
	recs, err := s.durability.ListA2ATasks(ctx, userID, limit+1, offset)
	// Propagate backing store errors directly to the RPC handler.
	if err != nil {
		return nil, err
	}
	var nextCursor any
	// Emit nextCursor only when at least one additional record exists beyond this page.
	if len(recs) > limit {
		recs = recs[:limit]
		nextCursor = strconv.Itoa(offset + limit)
	}
	tasks := make([]map[string]any, 0, len(recs))
	for _, rec := range recs {
		tasks = append(tasks, rec.Payload)
	}
	return map[string]any{"tasks": tasks, "nextCursor": nextCursor}, nil
}

// parseIntParam extracts a non-negative integer from JSON-decoded RPC params.
func parseIntParam(raw any, fallback int) int {
	// Convert supported numeric and string parameter representations.
	switch v := raw.(type) {
	case float64:
		return int(v)
	case int:
		return v
	case string:
		return parseQueryInt(v, fallback)
	default:
		return fallback
	}
}

// parseQueryInt parses a base-10 integer string with fallback.
func parseQueryInt(raw string, fallback int) int {
	// Return fallback when query parameter is empty.
	if strings.TrimSpace(raw) == "" {
		return fallback
	}
	n, err := strconv.Atoi(strings.TrimSpace(raw))
	// Return fallback when query parameter is not a valid base-10 integer.
	if err != nil {
		return fallback
	}
	return n
}

// parseCursorOffset decodes an integer offset cursor string when valid.
func parseCursorOffset(cursor string, fallback int) int {
	// Preserve fallback offset when cursor is blank.
	if strings.TrimSpace(cursor) == "" {
		return fallback
	}
	return parseQueryInt(cursor, fallback)
}

// extractA2ASessionID extracts camelCase contextId/sessionId or defaults to taskID.
func extractA2ASessionID(params map[string]any, fallback string) string {
	// Prefer top-level contextId or sessionId on the RPC params envelope.
	if cid := firstString(params, "contextId", "sessionId"); cid != "" {
		return cid
	}
	// Check nested message.contextId or message.sessionId per A2A message schemas.
	if msg, ok := params["message"].(map[string]any); ok {
		if cid := firstString(msg, "contextId", "sessionId"); cid != "" {
			return cid
		}
	}
	return fallback
}

// buildA2ATask formats a RunResult into an A2A Task JSON structure including suspend metadata on input-required.
func buildA2ATask(taskID, contextID string, res contract.RunResult) map[string]any {
	state, statusText := resolveA2AStatus(res)
	task := map[string]any{
		"id":        taskID,
		"contextId": contextID,
	}
	// Attach continuation metadata when the turn paused for interactive input.
	if res.Status == contract.StatusSuspended && res.Suspend != nil {
		task["metadata"] = map[string]any{
			"continuationId": res.Suspend.ContinuationID,
			"reason":         res.Suspend.Reason,
			"message":        res.Suspend.Message,
			"payload":        res.Suspend.Payload,
		}
	}
	task["status"] = map[string]any{
		"state": state,
		"message": map[string]any{
			"role":  "ROLE_AGENT",
			"parts": []map[string]any{{"text": statusText, "mediaType": "text/plain"}},
		},
	}
	task["artifacts"] = []map[string]any{{
		"artifactId": "art_" + taskID,
		"parts":      []map[string]any{{"text": res.Text, "mediaType": "text/plain"}},
	}}
	return task
}

// resolveA2AStatus maps a RunResult status to its A2A task state string and summary text.
func resolveA2AStatus(res contract.RunResult) (string, string) {
	// Map failed, suspended, and completed outcomes onto A2A state names.
	switch res.Status {
	case contract.StatusFailed:
		return "failed", firstNonEmptyStr(res.Text, res.ErrorMessage)
	case contract.StatusSuspended:
		// Prefer non-empty text or the suspend prompt message on input-required tasks.
		if res.Suspend != nil {
			return "input-required", firstNonEmptyStr(res.Text, res.Suspend.Message)
		}
		return "input-required", res.Text
	default:
		return "completed", res.Text
	}
}

// handleAGUI executes or resumes one turn and streams AG-UI protocol events over text/event-stream.
func (s *Server) handleAGUI(w http.ResponseWriter, r *http.Request) {
	principal, body, ok := s.readAGUIRequestBody(w, r)
	// Stop when authentication, body decoding, or reserved state key validation failed.
	if !ok {
		return
	}
	req, extraResumes, createOnly := parseAGUIRequestExt(r.Context(), body)
	s.applyAGUIToolResume(r.Context(), principal.UserID, body, &req, extraResumes)
	// Validate continuation target, session ownership, pending wait guards, and auto-created session hooks.
	prior, ok := s.prepareAGUITurn(w, r, principal, &req, createOnly)
	if !ok {
		return
	}
	// Empty messages[] creates the thread session only without invoking the agent runnable.
	if createOnly {
		s.streamAGUIThreadCreated(w, req)
		return
	}
	release, acquired := s.acquireSlot(r.Context())
	// Reject immediately with 503 when server concurrency slots are saturated.
	if !acquired {
		writeErrorJSON(w, http.StatusServiceUnavailable, "server busy or request cancelled")
		return
	}
	defer release()
	s.streamAGUIEventsExt(w, r, principal, req, extraResumes, prior)
}

// readAGUIRequestBody authenticates the caller, parses JSON, and rejects reserved state prefixes.
func (s *Server) readAGUIRequestBody(w http.ResponseWriter, r *http.Request) (contract.Principal, map[string]any, bool) {
	principal, ok := s.authenticate(w, r)
	// Abort if authentication fails.
	if !ok {
		return contract.Principal{}, nil, false
	}
	body, ok := s.readJSONObject(w, r)
	// readJSONObject already wrote 400, 413, or 415.
	if !ok {
		return contract.Principal{}, nil, false
	}
	// Reject reserved state prefixes (_, app:, user:, temp:) before creating or running a thread.
	if badKey := findReservedAGUIStateKey(body["state"]); badKey != "" {
		writeErrorJSON(w, http.StatusBadRequest, fmt.Sprintf("reserved state key %q is not permitted", badKey))
		return contract.Principal{}, nil, false
	}
	// Reject private_input co-sent alongside public input, messages, or state to prevent prompt-channel confusion.
	if s.hasAGUICoSentPrivateInput(r.Context(), body) {
		writeErrorJSON(w, http.StatusBadRequest, "private_input cannot be sent together with input, messages, or state")
		return contract.Principal{}, nil, false
	}
	return principal, body, true
}

// hasAGUICoSentPrivateInput reports whether private_input or a resume[] targeting a private_input wait was co-sent with input, messages, or state.
func (s *Server) hasAGUICoSentPrivateInput(ctx context.Context, body map[string]any) bool {
	if hasAGUICoSentPrivateInputBody(body) {
		return true
	}
	// Inspect resume[] items for private_input continuations co-sent alongside messages or state.
	return s.hasAGUIPrivateInputResumeWithContext(ctx, body)
}

// hasAGUICoSentPrivateInputBody reports whether private_input was supplied together with input or non-empty messages.
func hasAGUICoSentPrivateInputBody(body map[string]any) bool {
	priv, hasPriv := body["private_input"]
	if !hasPriv || priv == nil {
		return false
	}
	if inp, hasInp := body["input"]; hasInp && inp != nil {
		return true
	}
	msgs, ok := body["messages"].([]any)
	return ok && len(msgs) > 0
}

// hasAGUIPrivateInputResumeWithContext rejects resume[] targeting a private_input interrupt when messages or state are co-sent.
func (s *Server) hasAGUIPrivateInputResumeWithContext(ctx context.Context, body map[string]any) bool {
	hasMsgs := hasNonEmptySlice(body["messages"])
	hasState := hasNonEmptyMap(body["state"])
	// Allow isolated private_input resume requests with no accompanying public messages or state.
	if !hasMsgs && !hasState {
		return false
	}
	for _, item := range extractAGUIResumeItems(body["resume"], nil) {
		if s.isPrivateInputContinuation(ctx, item.continuationID) {
			return true
		}
	}
	return false
}

// isPrivateInputContinuation reports whether continuationID refers to a stored private_input wait.
func (s *Server) isPrivateInputContinuation(ctx context.Context, contID string) bool {
	// Ignore blank continuation IDs defensively.
	if contID == "" {
		return false
	}
	rec, found := s.lookupContinuation(ctx, contID)
	if !found || rec == nil {
		return false
	}
	return rec.Reason == "private_input" || isBoolTrue(rec.Payload["privateInput"]) || isBoolTrue(rec.Payload["private_input"])
}

// hasNonEmptyMap reports whether raw is a non-empty map[string]any.
func hasNonEmptyMap(raw any) bool {
	m, ok := raw.(map[string]any)
	return ok && len(m) > 0
}

// applyAGUIToolResume promotes trailing browser role=tool messages into client_tool resume replies when applicable.
func (s *Server) applyAGUIToolResume(ctx context.Context, userID string, body map[string]any, req *parsedResponseReq, extra []aguiResumeItem) {
	// Skip tool-message promotion when an explicit resume payload is already present.
	if req.ContinuationID != "" || len(extra) > 0 {
		return
	}
	if toolCont, toolPayload, found := s.extractAGUIToolResume(ctx, userID, req.SessionID, body["messages"]); found {
		req.ContinuationID = toolCont
		req.Payload = toolPayload
	}
}

// prepareAGUITurn checks continuation validity, session isolation, pending thread waits, and auto-session hooks.
func (s *Server) prepareAGUITurn(w http.ResponseWriter, r *http.Request, principal contract.Principal, req *parsedResponseReq, createOnly bool) (*contract.SessionRecord, bool) {
	// Validate continuation ownership, status, and reason before emitting SSE headers.
	if req.ContinuationID != "" && !s.resolveResumeTarget(w, r.Context(), principal, req) {
		return nil, false
	}
	prior, ok := s.checkSessionAccess(w, r, req.SessionID, principal)
	// Reject access to threads owned by another principal.
	if !ok {
		return nil, false
	}
	// Use the same validated projection for AG-UI messages and direct response requests.
	if !s.prepareHTTPContent(w, r, principal, req) {
		return nil, false
	}
	// Guard against sending new user input while pending interactions remain unresolved on the thread.
	if !createOnly && req.ContinuationID == "" && s.hasPendingThreadWait(r.Context(), principal.UserID, req.SessionID) {
		writeErrorJSON(w, http.StatusConflict, "Resolve every pending interaction before sending new input")
		return nil, false
	}
	// Run session policy hooks when AG-UI auto-creates a brand-new thread session.
	if req.ContinuationID == "" && !s.ensureAutoSessionForTurn(w, r, req.SessionID, req.Metadata, principal) {
		return nil, false
	}
	return prior, true
}

// streamAGUIThreadCreated emits RUN_STARTED and RUN_FINISHED for empty-messages thread creation.
func (s *Server) streamAGUIThreadCreated(w http.ResponseWriter, req parsedResponseReq) {
	flusher, _ := w.(http.Flusher)
	w.Header().Set("Content-Type", "text/event-stream")
	w.Header().Set("Cache-Control", "no-cache")
	w.WriteHeader(http.StatusOK)
	writeAGUIEvent(w, flusher, map[string]any{"type": "RUN_STARTED", "threadId": req.SessionID, "runId": req.RunID})
	// Snapshot initial state when provided on thread creation.
	if len(req.State) > 0 {
		writeAGUIEvent(w, flusher, map[string]any{"type": "STATE_SNAPSHOT", "snapshot": req.State})
	}
	writeAGUIEvent(w, flusher, map[string]any{"type": "RUN_FINISHED", "threadId": req.SessionID, "runId": req.RunID})
}

// findReservedAGUIStateKey returns the first state key using reserved _, app:, user:, or temp: prefixes.
func findReservedAGUIStateKey(raw any) string {
	m, ok := raw.(map[string]any)
	// Ignore absent or non-object state payloads.
	if !ok {
		return ""
	}
	for k := range m {
		if strings.HasPrefix(k, "_") || strings.HasPrefix(k, "app:") ||
			strings.HasPrefix(k, "user:") || strings.HasPrefix(k, "temp:") {
			return k
		}
	}
	return ""
}

// hasPendingThreadWait reports whether threadID currently has an unresolved wait owned by userID.
func (s *Server) hasPendingThreadWait(ctx context.Context, userID, threadID string) bool {
	// Skip wait checks when durability storage or threadID is missing.
	if s.durability == nil || threadID == "" {
		return false
	}
	waits, err := s.durability.ListWaits(ctx, userID)
	if err != nil {
		return false
	}
	for _, w := range waits {
		if w.SessionID == threadID && w.Status == "pending" {
			return true
		}
	}
	return false
}

// aguiResumeItem captures one parsed interrupt reply inside a multi-item AG-UI resume[] array.
type aguiResumeItem struct {
	continuationID string
	payload        map[string]any
}

// parseAGUIRequestExt parses AG-UI input, metadata.agui, multi-item resume[], and empty-messages thread-create mode.
func parseAGUIRequestExt(ctx context.Context, body map[string]any) (parsedResponseReq, []aguiResumeItem, bool) {
	threadID := firstNonEmptyStr(firstString(body, "threadId"), newRandomID("thread_"))
	runID := firstNonEmptyStr(firstString(body, "runId"), newRandomID("run_"))
	state, _ := body["state"].(map[string]any)
	meta := buildAGUIMetadata(ctx, body)
	contID := firstString(body, "continuationId")
	reason := firstString(body, "reason")
	payload, _ := body["payload"].(map[string]any)
	var extra []aguiResumeItem
	// Support canonical single- and multi-item AG-UI resume arrays.
	if contID == "" {
		all := extractAGUIResumeItems(body["resume"], payload)
		if len(all) > 0 {
			contID = all[0].continuationID
			payload = all[0].payload
			extra = all[1:]
		}
	}
	createOnly := isAGUIEmptyThreadCreate(body, contID)
	return parsedResponseReq{
		RunID:          runID,
		SessionID:      threadID,
		Input:          extractAGUIInput(body),
		State:          state,
		Metadata:       meta,
		ContinuationID: contID,
		Reason:         reason,
		Payload:        payload,
	}, extra, createOnly
}

// buildAGUIMetadata preserves caller metadata plus metadata.agui (context, forwardedProps, tools).
func buildAGUIMetadata(ctx context.Context, body map[string]any) map[string]any {
	rawMeta, _ := body["metadata"].(map[string]any)
	meta := normalizeMetaWithTrace(ctx, rawMeta)
	aguiBlock := map[string]any{}
	for _, key := range []string{"context", "forwardedProps", "tools"} {
		// Copy supplied AG-UI context fields under metadata["agui"] for downstream hooks/tools.
		if val, exists := body[key]; exists && val != nil {
			aguiBlock[key] = val
		}
	}
	if len(aguiBlock) > 0 {
		if meta == nil {
			meta = map[string]any{}
		}
		meta["agui"] = aguiBlock
	}
	return meta
}

// isAGUIEmptyThreadCreate reports an explicit empty messages[] request with no input or resume payload.
func isAGUIEmptyThreadCreate(body map[string]any, contID string) bool {
	if contID != "" || body["input"] != nil || body["resume"] != nil {
		return false
	}
	msgs, ok := body["messages"].([]any)
	return ok && len(msgs) == 0
}

// extractAGUIResumeItems decodes every interrupt reply item from a resume object or array.
func extractAGUIResumeItems(raw any, fallbackPayload map[string]any) []aguiResumeItem {
	// Accept a single direct resume object.
	if m, ok := raw.(map[string]any); ok {
		id, p := decodeOneAGUIResumeMap(m, fallbackPayload)
		return []aguiResumeItem{{continuationID: id, payload: p}}
	}
	arr, ok := raw.([]any)
	if !ok || len(arr) == 0 {
		return nil
	}
	out := make([]aguiResumeItem, 0, len(arr))
	for _, entry := range arr {
		m, isMap := entry.(map[string]any)
		if !isMap {
			continue
		}
		id, p := decodeOneAGUIResumeMap(m, fallbackPayload)
		out = append(out, aguiResumeItem{continuationID: id, payload: p})
	}
	return out
}

// decodeOneAGUIResumeMap extracts continuationID and normalized payload from one resume item map.
func decodeOneAGUIResumeMap(item map[string]any, fallbackPayload map[string]any) (string, map[string]any) {
	contID := firstString(item, "interruptId")
	// Map cancelled AG-UI interrupt replies onto a deny decision.
	if firstString(item, "status") == "cancelled" {
		return contID, map[string]any{"decision": "deny", "approved": false}
	}
	// Normalize object payloads (including boolean {"approved": true|false} approval replies).
	if p, ok := item["payload"].(map[string]any); ok {
		return contID, normalizeAGUIApprovalPayload(p)
	}
	// Wrap scalar or array client-tool outputs under "output".
	if rawPayload, exists := item["payload"]; exists && rawPayload != nil {
		return contID, map[string]any{"output": rawPayload}
	}
	return contID, fallbackPayload
}

// extractAGUIToolResume converts a trailing browser role=tool message matching a pending client_tool wait into a resume reply.
func (s *Server) extractAGUIToolResume(ctx context.Context, userID, threadID string, rawMsgs any) (string, map[string]any, bool) {
	toolCallID, content, ok := trailingToolMessage(rawMsgs)
	// Skip lookup when there is no trailing role=tool message or durability store.
	if !ok || s.durability == nil {
		return "", nil, false
	}
	waits, err := s.durability.ListWaits(ctx, userID)
	if err != nil {
		return "", nil, false
	}
	for _, w := range waits {
		if matchesPendingClientToolWait(w, threadID, toolCallID) {
			return w.ContinuationID, map[string]any{"output": content}, true
		}
	}
	return "", nil, false
}

// trailingToolMessage extracts toolCallId and content when the final message has role="tool".
func trailingToolMessage(rawMsgs any) (string, any, bool) {
	msgs, ok := rawMsgs.([]any)
	// Ignore empty or non-slice messages fields.
	if !ok || len(msgs) == 0 {
		return "", nil, false
	}
	last, ok := msgs[len(msgs)-1].(map[string]any)
	if !ok || firstString(last, "role") != "tool" {
		return "", nil, false
	}
	callID := firstString(last, "toolCallId", "tool_call_id")
	return callID, last["content"], callID != ""
}

// matchesPendingClientToolWait reports whether w is a pending client_tool wait matching threadID and toolCallID.
func matchesPendingClientToolWait(w contract.WaitRecord, threadID, toolCallID string) bool {
	if w.SessionID != threadID || w.Status != "pending" || w.Reason != suspendReasonClientTool {
		return false
	}
	return w.ContinuationID == toolCallID || firstString(w.Payload, "call_id", "callId") == toolCallID
}

// normalizeAGUIApprovalPayload adds canonical decision="approve"|"deny" when an AG-UI reply provides {"approved": bool}.
func normalizeAGUIApprovalPayload(p map[string]any) map[string]any {
	out := shallowCopyMap(p)
	// Enrich boolean approval payloads so approval resume handlers see both decision and approved keys.
	if approved, isBool := out["approved"].(bool); isBool && out["decision"] == nil {
		if approved {
			out["decision"] = "approve"
		} else {
			out["decision"] = "deny"
		}
	}
	return out
}

// streamAGUIEventsExt executes a turn plus any remaining items in a multi-item resume[] batch over one SSE stream.
func (s *Server) streamAGUIEventsExt(w http.ResponseWriter, r *http.Request, principal contract.Principal, req parsedResponseReq, extra []aguiResumeItem, prior *contract.SessionRecord) {
	flusher, _ := w.(http.Flusher)
	w.Header().Set("Content-Type", "text/event-stream")
	w.Header().Set("Cache-Control", "no-cache")
	w.WriteHeader(http.StatusOK)

	// Snapshot prior public session state before executeTurn mutates in-memory store records in place.
	priorState := clonePublicStateMap(prior)
	s.beginResponse(r.Context(), principal.UserID, req)
	s.traces.start(req.RunID, req.SessionID, principal.UserID, "agui", req.Input)
	emitter := newAGUIEmitter(w, flusher)
	emitter.send(map[string]any{"type": "RUN_STARTED", "threadId": req.SessionID, "runId": req.RunID})
	// Emit initial STATE_SNAPSHOT only for caller-supplied thread state on fresh runs (never internal resume checkpoints).
	if req.ContinuationID == "" && len(req.State) > 0 {
		emitter.send(map[string]any{"type": "STATE_SNAPSHOT", "snapshot": req.State})
	}

	res, err := s.executeTurn(r.Context(), principal, req, func(ev contract.StreamEvent) {
		s.traces.recordEvent(req.RunID, ev)
		emitter.handleEvent(ev)
	})
	// Sequentially process remaining resume[] items when the prior resume completed without re-suspending.
	for _, next := range extra {
		if err != nil || res.Status != contract.StatusDone {
			break
		}
		nextReq := req
		nextReq.ContinuationID = next.continuationID
		nextReq.Payload = next.payload
		if _, found := s.lookupContinuation(r.Context(), next.continuationID); !found {
			break
		}
		res, err = s.executeTurn(r.Context(), principal, nextReq, func(ev contract.StreamEvent) {
			s.traces.recordEvent(req.RunID, ev)
			emitter.handleEvent(ev)
		})
	}
	s.finishAGUIStream(r.Context(), emitter, principal, req, res, err, prior, priorState)
}

// finishAGUIFailureLocked records a failed or denied AG-UI run and emits RUN_ERROR while holding emitter.mu.
func (s *Server) finishAGUIFailureLocked(ctx context.Context, emitter *aguiEmitter, principal contract.Principal, req parsedResponseReq, res contract.RunResult, err error) bool {
	// Emit RUN_ERROR when an on_deny=end_run approval denial terminates the run.
	if err == nil && isDeniedRunResult(res) {
		s.recordResponse(ctx, req.RunID, principal.UserID, req.SessionID, "failed", map[string]any{"id": req.RunID, "sessionId": req.SessionID, "status": "failed"}, "approval was denied")
		s.traces.finish(req.RunID, "denied", "", "approval was denied")
		writeAGUIEvent(emitter.w, emitter.flusher, map[string]any{"type": "RUN_ERROR", "message": "approval was denied"})
		return true
	}
	// Emit RUN_ERROR and mark trace failed when execution fails.
	if err != nil || res.Status == contract.StatusFailed {
		errMsg := res.ErrorMessage
		// Prefer Go error message when returned directly by Runnable.
		if err != nil {
			errMsg = err.Error()
		}
		s.recordResponse(ctx, req.RunID, principal.UserID, req.SessionID, "failed", map[string]any{"id": req.RunID, "sessionId": req.SessionID, "status": "failed"}, errMsg)
		s.traces.finish(req.RunID, "failed", nil, errMsg)
		writeAGUIEvent(emitter.w, emitter.flusher, map[string]any{"type": "RUN_ERROR", "message": errMsg})
		return true
	}
	return false
}

// finishAGUISuspendedLocked emits suspend frames and records an interrupted AG-UI run while holding emitter.mu.
func (s *Server) finishAGUISuspendedLocked(ctx context.Context, emitter *aguiEmitter, principal contract.Principal, req parsedResponseReq, res contract.RunResult, finished map[string]any) {
	interrupt := s.emitAGUISuspendLocked(ctx, emitter, req.RunID, req.SessionID, principal.UserID, res.Suspend)
	statusVal := "requires_action"
	// Report explicit in_progress result for external_wait pauses per AG-UI parity contract.
	if res.Suspend.Reason == "external_wait" {
		finished["result"] = map[string]any{"status": "in_progress"}
		statusVal = "in_progress"
	}
	s.recordResponse(ctx, req.RunID, principal.UserID, req.SessionID, statusVal, map[string]any{
		"id":             req.RunID,
		"sessionId":      req.SessionID,
		"status":         statusVal,
		"outputText":     res.Text,
		"requiredAction": interrupt["metadata"],
	}, "")
	finished["outcome"] = map[string]any{"type": "interrupt", "interrupts": []map[string]any{interrupt}}
	s.traces.finish(req.RunID, "requires_action", res.Text, "")
	writeAGUIEvent(emitter.w, emitter.flusher, finished)
}

// finishAGUIStream closes open assistant messages, handles failures/suspensions, and emits RUN_FINISHED.
func (s *Server) finishAGUIStream(ctx context.Context, emitter *aguiEmitter, principal contract.Principal, req parsedResponseReq, res contract.RunResult, err error, prior *contract.SessionRecord, priorState map[string]any) {
	emitter.mu.Lock()
	defer emitter.mu.Unlock()
	emitter.closeMsgLocked()
	if s.finishAGUIFailureLocked(ctx, emitter, principal, req, res, err) {
		return
	}
	s.finalizeResponseTurn(ctx, principal, req, res, prior)
	// Emit STATE_DELTA for public session state written via ctx.Session().Set/Update or res.StateDelta.
	if delta := s.computeAGUIStateDelta(ctx, req.SessionID, priorState, res.StateDelta); len(delta) > 0 {
		emitAGUIStateDelta(emitter.w, emitter.flusher, delta)
	}
	finished := map[string]any{"type": "RUN_FINISHED", "threadId": req.SessionID, "runId": req.RunID}
	// Register continuation and emit suspend metadata before concluding an interrupted AG-UI run.
	if res.Status == contract.StatusSuspended && res.Suspend != nil {
		s.finishAGUISuspendedLocked(ctx, emitter, principal, req, res, finished)
		return
	}
	// Attach structured result output onto RUN_FINISHED when produced by a graph or structured agent.
	if res.Output != nil {
		finished["result"] = res.Output
	}
	s.recordResponse(ctx, req.RunID, principal.UserID, req.SessionID, "completed", map[string]any{
		"id":         req.RunID,
		"sessionId":  req.SessionID,
		"status":     "completed",
		"outputText": res.Text,
		"output":     res.Output,
	}, "")
	s.traces.finish(req.RunID, "completed", res.Text, "")
	writeAGUIEvent(emitter.w, emitter.flusher, finished)
}

// clonePublicStateMap snapshots non-reserved public session state entries prior to turn execution.
func clonePublicStateMap(rec *contract.SessionRecord) map[string]any {
	if rec == nil || len(rec.State) == 0 {
		return nil
	}
	cp := make(map[string]any, len(rec.State))
	for k, v := range rec.State {
		if !strings.HasPrefix(k, "_harnest") {
			cp[k] = v
		}
	}
	return cp
}

// mergePublicStateDiff appends non-reserved keys from currentState that were added or modified compared to priorState.
func mergePublicStateDiff(delta, priorState, currentState map[string]any) {
	for k, v := range currentState {
		// Never expose reserved internal runtime keys over AG-UI STATE_DELTA.
		if strings.HasPrefix(k, "_harnest") {
			continue
		}
		oldVal, existed := priorState[k]
		if !existed || !reflect.DeepEqual(oldVal, v) {
			delta[k] = v
		}
	}
}

// computeAGUIStateDelta diffs current public session state against priorState and merges explicit RunResult.StateDelta.
func (s *Server) computeAGUIStateDelta(ctx context.Context, sessionID string, priorState map[string]any, resDelta map[string]any) map[string]any {
	delta := make(map[string]any)
	// Include explicit StateDelta keys returned directly by the runnable.
	for k, v := range resDelta {
		if !strings.HasPrefix(k, "_harnest") {
			delta[k] = v
		}
	}
	// Diff persisted public session state so tool-side ctx.Session().Set/Update emits AG-UI STATE_DELTA frames.
	if s.store == nil || sessionID == "" {
		return delta
	}
	if cur, err := s.store.GetSession(ctx, sessionID); err == nil && cur != nil {
		mergePublicStateDiff(delta, priorState, cur.State)
	}
	return delta
}

// emitAGUISuspendLocked persists the WaitRecord, writes CUSTOM suspend frames, and returns an AG-UI interrupt descriptor with expiresAt.
func (s *Server) emitAGUISuspendLocked(ctx context.Context, emitter *aguiEmitter, runID, threadID, userID string, sus *contract.SuspendInfo) map[string]any {
	action := s.persistSuspendAction(ctx, runID, threadID, userID, sus)
	value := map[string]any{
		"responseId":     runID,
		"continuationId": sus.ContinuationID,
		"reason":         sus.Reason,
		"message":        sus.Message,
		"payload":        sus.Payload,
		"expiresAt":      action["expiresAt"],
	}
	frameName := "suspend"
	// Identify external waits explicitly with the canonical harnest.external_wait custom frame name.
	if sus.Reason == "external_wait" {
		frameName = "harnest.external_wait"
	}
	interrupt := map[string]any{
		"id":        sus.ContinuationID,
		"reason":    sus.Reason,
		"message":   sus.Message,
		"expiresAt": action["expiresAt"],
		"metadata":  map[string]any{"harnest": action},
	}
	// Promote private_input reason and responseSchema to top-level fields on both CUSTOM frame and interrupt descriptor.
	if isBoolTrue(action["privateInput"]) {
		value["reason"] = "private_input"
		interrupt["reason"] = "private_input"
		if schema, ok := action["inputSchema"]; ok {
			value["responseSchema"] = schema
			interrupt["responseSchema"] = schema
		}
	}
	writeAGUIEvent(emitter.w, emitter.flusher, map[string]any{
		"type":  "CUSTOM",
		"name":  frameName,
		"value": value,
	})
	return interrupt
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
	// Do nothing when no assistant text stream is currently open.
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
	// Map canonical internal events onto AG-UI streaming event types.
	switch ev.Type {
	case "text.delta":
		// Open a new TEXT_MESSAGE_START block before the first chunk of assistant text.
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
	case "state.delta", "state_delta", "EventStateDelta":
		emitAGUIStateDelta(e.w, e.flusher, extractStateDeltaPayload(ev.Data))
	case "agent_activity":
		writeAGUIEvent(e.w, e.flusher, map[string]any{"type": "CUSTOM", "name": "agent_activity", "value": ev.Data})
	case "ui.emit", "ui.event", "ui_event", "EventUI":
		// Honor custom frame names emitted by UI producers instead of hardcoding "ui.emit".
		frameName := firstNonEmptyStr(firstString(ev.Data, "name", "frame", "event"), "ui.emit")
		writeAGUIEvent(e.w, e.flusher, map[string]any{"type": "CUSTOM", "name": frameName, "value": ev.Data})
	}
}

// emitAGUIStateDelta encodes a state delta map as RFC 6902 STATE_DELTA patch operations.
func emitAGUIStateDelta(w http.ResponseWriter, flusher http.Flusher, raw any) {
	delta, ok := raw.(map[string]any)
	// Ignore empty or non-map deltas defensively.
	if !ok || len(delta) == 0 {
		return
	}
	ops := make([]map[string]any, 0, len(delta))
	for k, v := range delta {
		escaped := strings.NewReplacer("~", "~0", "/", "~1").Replace(k)
		ops = append(ops, map[string]any{"op": "replace", "path": "/" + escaped, "value": v})
	}
	writeAGUIEvent(w, flusher, map[string]any{"type": "STATE_DELTA", "delta": ops})
}

// stringifyAGUIValue encodes arbitrary tool output payloads into strings required by AG-UI TOOL_CALL_RESULT.
func stringifyAGUIValue(v any) string {
	// Return string outputs directly without extra JSON quoting.
	if s, ok := v.(string); ok {
		return s
	}
	raw, err := json.Marshal(v)
	// Fall back to fmt.Sprint if JSON encoding fails.
	if err != nil {
		return fmt.Sprint(v)
	}
	return string(raw)
}

// extractAGUIInput reads text or multimodal content parts from the latest user message in AG-UI input.
func extractAGUIInput(body map[string]any) any {
	msgs, _ := body["messages"].([]any)
	for i := len(msgs) - 1; i >= 0; i-- {
		m, ok := msgs[i].(map[string]any)
		// Inspect only user-authored messages when scanning backward for turn input.
		if !ok || m["role"] != "user" {
			continue
		}
		// Return string content directly.
		if s, ok := m["content"].(string); ok {
			return s
		}
		// Return structured content parts array when provided.
		if parts, ok := m["content"].([]any); ok {
			return parts
		}
	}
	// Support direct "input" key used by lightweight AG-UI callers.
	if raw, exists := body["input"]; exists && raw != nil {
		return raw
	}
	return ""
}

// writeAGUIEvent writes one AG-UI JSON SSE frame and flushes.
func writeAGUIEvent(w http.ResponseWriter, flusher http.Flusher, payload map[string]any) {
	raw, _ := json.Marshal(payload)
	_, _ = fmt.Fprintf(w, "data: %s\n\n", raw)
	// Flush immediately when the ResponseWriter supports streaming flushes.
	if flusher != nil {
		flusher.Flush()
	}
}
