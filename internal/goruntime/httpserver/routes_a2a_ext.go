// Package httpserver A2A extensions implement card capability validation, streaming/cancel/subscribe
// RPC methods, input-required continuation resume, and the A2A HTTP+JSON REST binding.
package httpserver

import (
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"net/url"
	"strings"
	"time"

	"harnest.dev/harnest/internal/agentir"
	"harnest.dev/harnest/internal/goruntime/contract"
)

// validateA2ACardCapabilities rejects unsupported A2A capabilities and gRPC interfaces at server startup.
func validateA2ACardCapabilities(card map[string]any) error {
	// Skip validation when no custom agent card fields were declared.
	if len(card) == 0 {
		return nil
	}
	if caps, ok := card["capabilities"].(map[string]any); ok {
		// Reject pushNotifications because webhook push delivery is not supported.
		if enabled, _ := caps["pushNotifications"].(bool); enabled {
			return fmt.Errorf("unsupported A2A capability: pushNotifications")
		}
		// Reject extendedAgentCard because dynamic extended cards are not supported.
		if enabled, _ := caps["extendedAgentCard"].(bool); enabled {
			return fmt.Errorf("unsupported A2A capability: extendedAgentCard")
		}
		// Reject non-empty capability extensions arrays.
		if hasNonEmptySlice(caps["extensions"]) {
			return fmt.Errorf("unsupported A2A capability: extensions")
		}
	}
	return validateA2ACardInterfaces(card["supportedInterfaces"])
}

// hasNonEmptySlice reports whether raw is a non-empty []any or []map[string]any slice.
func hasNonEmptySlice(raw any) bool {
	// Handle both JSON-decoded []any and typed Go map slices.
	switch items := raw.(type) {
	case []any:
		return len(items) > 0
	case []map[string]any:
		return len(items) > 0
	default:
		return false
	}
}

// validateA2ACardInterfaces rejects GRPC protocol bindings in supportedInterfaces.
func validateA2ACardInterfaces(raw any) error {
	for _, iface := range extractCardInterfaceMaps(raw) {
		binding := normalizeA2ABinding(firstString(iface, "protocolBinding"))
		// Reject gRPC bindings because only JSONRPC and HTTP+JSON are served.
		if binding == "GRPC" {
			return fmt.Errorf("unsupported A2A protocolBinding: GRPC")
		}
	}
	return nil
}

// normalizeA2ABinding uppercases and strips hyphens/underscores from an A2A protocolBinding name.
func normalizeA2ABinding(raw string) string {
	return strings.ToUpper(strings.NewReplacer("-", "", "_", "", "+", "").Replace(strings.TrimSpace(raw)))
}

// mountA2AHTTPJSONRoutes registers canonical /a2a HTTP+JSON endpoints plus any card-declared HTTP+JSON base paths.
func (s *Server) mountA2AHTTPJSONRoutes() {
	bases := s.declaredA2AHTTPJSONBases()
	for _, base := range bases {
		s.mux.HandleFunc("POST "+joinA2ABase(base, "/message:send"), s.handleA2AHTTPSend)
		s.mux.HandleFunc("POST "+joinA2ABase(base, "/message:stream"), s.handleA2AHTTPStream)
		s.mux.HandleFunc("GET "+joinA2ABase(base, "/tasks"), s.handleA2AHTTPListTasks)
		// Go ServeMux forbids mid-segment wildcards like {id}:cancel, so dispatch suffixes from {taskAction}.
		s.mux.HandleFunc("GET "+joinA2ABase(base, "/tasks/{taskAction}"), s.handleA2AHTTPTaskGetOrSubscribe)
		s.mux.HandleFunc("POST "+joinA2ABase(base, "/tasks/{taskAction}"), s.handleA2AHTTPTaskAction)
	}
}

// declaredA2AHTTPJSONBases collects deduplicated HTTP+JSON base paths from AgentCard, always including /a2a.
func (s *Server) declaredA2AHTTPJSONBases() []string {
	bases := []string{"/a2a"}
	seen := map[string]bool{"/a2a": true}
	card := s.buildAgentCard()
	for _, iface := range extractCardInterfaceMaps(card["supportedInterfaces"]) {
		base, ok := parseA2AHTTPJSONInterfaceBase(iface)
		if !ok || seen[base] {
			continue
		}
		seen[base] = true
		bases = append(bases, base)
	}
	return bases
}

// parseA2AHTTPJSONInterfaceBase extracts the normalized route base path for an HTTP+JSON supportedInterfaces entry.
func parseA2AHTTPJSONInterfaceBase(iface map[string]any) (string, bool) {
	binding := normalizeA2ABinding(firstString(iface, "protocolBinding"))
	if binding != "HTTPJSON" {
		return "", false
	}
	rawURL := firstString(iface, "url")
	if rawURL == "" {
		return "", false
	}
	parsed, err := url.Parse(rawURL)
	if err != nil {
		return "", false
	}
	clean := strings.TrimRight(parsed.Path, "/")
	if clean == "" {
		return "", true
	}
	if !strings.HasPrefix(clean, "/") {
		clean = "/" + clean
	}
	return clean, true
}

// joinA2ABase joins a normalized base path prefix with an A2A HTTP+JSON route suffix without double slashes.
func joinA2ABase(base, suffix string) string {
	return strings.TrimRight(base, "/") + suffix
}

// handleA2AHTTPTaskGetOrSubscribe serves GET /a2a/tasks/{id} and GET /a2a/tasks/{id}:subscribe.
func (s *Server) handleA2AHTTPTaskGetOrSubscribe(w http.ResponseWriter, r *http.Request) {
	segment := r.PathValue("taskAction")
	// Dispatch subscription SSE when the segment ends with :subscribe.
	if taskID, ok := strings.CutSuffix(segment, ":subscribe"); ok && taskID != "" {
		principal, authed := s.authenticate(w, r)
		if !authed {
			return
		}
		s.subscribeA2ATask(w, r, principal, taskID, nil, false)
		return
	}
	s.handleA2AHTTPGetTaskByID(w, r, segment)
}

// handleA2AHTTPTaskAction serves POST /a2a/tasks/{id}:cancel and POST /a2a/tasks/{id}:subscribe.
func (s *Server) handleA2AHTTPTaskAction(w http.ResponseWriter, r *http.Request) {
	segment := r.PathValue("taskAction")
	principal, ok := s.authenticate(w, r)
	// Abort if authentication fails.
	if !ok {
		return
	}
	// Cancel task when segment uses the :cancel action suffix.
	if taskID, isCancel := strings.CutSuffix(segment, ":cancel"); isCancel && taskID != "" {
		task, rpcErr := s.cancelA2ATask(r.Context(), principal, taskID)
		if rpcErr != nil {
			writeA2AHTTPError(w, rpcErr)
			return
		}
		writeJSON(w, http.StatusOK, task)
		return
	}
	// Subscribe to task updates when segment uses the :subscribe action suffix.
	if taskID, isSub := strings.CutSuffix(segment, ":subscribe"); isSub && taskID != "" {
		s.subscribeA2ATask(w, r, principal, taskID, nil, false)
		return
	}
	writeErrorJSON(w, http.StatusNotFound, "Not Found")
}

// handleA2AHTTPSend executes or resumes an A2A task via HTTP+JSON POST /a2a/message:send.
func (s *Server) handleA2AHTTPSend(w http.ResponseWriter, r *http.Request) {
	principal, ok := s.authenticate(w, r)
	// Abort if authentication fails.
	if !ok {
		return
	}
	body, ok := s.readJSONObject(w, r)
	// readJSONObject already wrote 400, 413, or 415.
	if !ok {
		return
	}
	task, rpcErr := s.executeA2ASend(r.Context(), w, r, principal, body, nil)
	// Surface execution errors as HTTP 500 or 503 JSON error payloads.
	if rpcErr != nil {
		writeA2AHTTPError(w, rpcErr)
		return
	}
	writeJSON(w, http.StatusOK, task)
}

// handleA2AHTTPStream executes or resumes an A2A task and streams SSE task frames.
func (s *Server) handleA2AHTTPStream(w http.ResponseWriter, r *http.Request) {
	principal, ok := s.authenticate(w, r)
	// Abort if authentication fails.
	if !ok {
		return
	}
	body, ok := s.readJSONObject(w, r)
	// readJSONObject already wrote 400, 413, or 415.
	if !ok {
		return
	}
	s.streamA2ATask(w, r, principal, body, nil, false)
}

// handleA2AHTTPListTasks lists paginated A2A tasks for principal over HTTP+JSON.
func (s *Server) handleA2AHTTPListTasks(w http.ResponseWriter, r *http.Request) {
	principal, ok := s.authenticate(w, r)
	// Abort if authentication fails.
	if !ok {
		return
	}
	q := r.URL.Query()
	limit := parseQueryInt(q.Get("limit"), 50)
	offset := parseCursorOffset(q.Get("cursor"), parseQueryInt(q.Get("offset"), 0))
	page, err := s.listA2ATaskPage(r.Context(), principal.UserID, limit, offset)
	// Surface storage errors as HTTP 500.
	if err != nil {
		writeErrorJSON(w, http.StatusInternalServerError, err.Error())
		return
	}
	writeJSON(w, http.StatusOK, page)
}

// handleA2AHTTPGetTaskByID retrieves one persisted A2A task over HTTP+JSON.
func (s *Server) handleA2AHTTPGetTaskByID(w http.ResponseWriter, r *http.Request, taskID string) {
	principal, ok := s.authenticate(w, r)
	// Abort if authentication fails.
	if !ok {
		return
	}
	rec, err := s.durability.GetA2ATask(r.Context(), taskID)
	// Hide missing and foreign A2A tasks with HTTP 404.
	if err != nil || rec == nil || rec.UserID != principal.UserID {
		writeErrorJSON(w, http.StatusNotFound, "task not found")
		return
	}
	writeJSON(w, http.StatusOK, rec.Payload)
}

// a2aRPCError models a JSON-RPC 2.0 error paired with a suggested HTTP status for HTTP+JSON binding.
type a2aRPCError struct {
	code    int
	http    int
	message string
}

// writeA2AHTTPError serializes an a2aRPCError for HTTP+JSON endpoints.
func writeA2AHTTPError(w http.ResponseWriter, err *a2aRPCError) {
	status := err.http
	// Default unmapped RPC errors to HTTP 500.
	if status == 0 {
		status = http.StatusInternalServerError
	}
	writeErrorJSON(w, status, err.message)
}

// executeA2ASend runs or resumes an A2A task, persists it, and returns the formatted task map.
func (s *Server) executeA2ASend(ctx context.Context, w http.ResponseWriter, r *http.Request, principal contract.Principal, params map[string]any, emit contract.EmitFunc) (map[string]any, *a2aRPCError) {
	release, acquired := s.acquireSlot(ctx)
	// Fail immediately with 503 when server concurrency slots are saturated.
	if !acquired {
		return nil, &a2aRPCError{code: -32000, http: http.StatusServiceUnavailable, message: "server busy or request cancelled"}
	}
	defer release()

	taskID := extractA2ATaskID(params)
	sessID := extractA2ASessionID(params, taskID)
	priorCount, ok := s.checkSessionAccess(w, r, sessID, principal)
	// checkSessionAccess already wrote the 404/500 HTTP error; skip writing a second body.
	if !ok {
		return nil, &a2aRPCError{code: -32001, http: http.StatusNotFound, message: "session not found"}
	}
	inputText, inputData := extractA2AInput(params)
	// Honor A2A v1.0 returnImmediately by returning a submitted task while finishing execution asynchronously.
	if extractA2AReturnImmediately(params) {
		return s.submitA2ATaskAsync(ctx, principal, taskID, sessID, inputText, inputData, priorCount, emit), nil
	}
	runCtx, cancelRun := context.WithCancel(ctx)
	runCtx, cancelTimeout := s.withRequestTimeout(runCtx)
	defer cancelTimeout()
	defer cancelRun()
	s.runEvents.registerCancel(taskID, cancelRun)
	s.runEvents.bindSession(taskID, sessID)
	defer s.runEvents.clearCancel(taskID)

	res, err := s.runOrResumeA2ATurn(runCtx, principal, taskID, sessID, inputText, inputData, emit)
	// Surface execution errors cleanly.
	if err != nil {
		s.traces.finish(taskID, "failed", nil, err.Error())
		return nil, &a2aRPCError{code: -32000, http: http.StatusInternalServerError, message: err.Error()}
	}
	return s.persistA2ATaskResult(runCtx, principal, taskID, sessID, inputText, res, priorCount), nil
}

// extractA2AReturnImmediately reads returnImmediately from top-level params or params.configuration.
func extractA2AReturnImmediately(params map[string]any) bool {
	if isBoolTrue(params["returnImmediately"]) {
		return true
	}
	cfg, ok := params["configuration"].(map[string]any)
	return ok && isBoolTrue(cfg["returnImmediately"])
}

// submitA2ATaskAsync persists a submitted task immediately and executes the turn in a detached goroutine.
func (s *Server) submitA2ATaskAsync(ctx context.Context, principal contract.Principal, taskID, sessID, inputText string, inputData map[string]any, priorCount int, emit contract.EmitFunc) map[string]any {
	submitted := buildA2ASubmittedTask(taskID, sessID)
	_ = s.durability.SaveA2ATask(ctx, contract.A2ATaskRecord{
		ID:        taskID,
		ContextID: sessID,
		UserID:    principal.UserID,
		State:     "submitted",
		Payload:   submitted,
		UpdatedAt: time.Now().UTC(),
	})
	bgCtx := context.WithoutCancel(ctx)
	go s.runA2ATaskBackground(bgCtx, principal, taskID, sessID, inputText, inputData, priorCount, emit)
	return submitted
}

// runA2ATaskBackground finishes an asynchronous returnImmediately turn and updates the stored A2A task record.
func (s *Server) runA2ATaskBackground(bgCtx context.Context, principal contract.Principal, taskID, sessID, inputText string, inputData map[string]any, priorCount int, emit contract.EmitFunc) {
	runCtx, cancelRun := context.WithCancel(bgCtx)
	runCtx, cancelTimeout := s.withRequestTimeout(runCtx)
	defer cancelTimeout()
	defer cancelRun()
	s.runEvents.registerCancel(taskID, cancelRun)
	s.runEvents.bindSession(taskID, sessID)
	defer s.runEvents.clearCancel(taskID)

	res, err := s.runOrResumeA2ATurn(runCtx, principal, taskID, sessID, inputText, inputData, emit)
	// Persist a failed terminal task envelope when background execution errors out.
	if err != nil {
		s.traces.finish(taskID, "failed", nil, err.Error())
		failRes := contract.RunResult{Status: contract.StatusFailed, ErrorMessage: err.Error()}
		_ = s.persistA2ATaskResult(runCtx, principal, taskID, sessID, inputText, failRes, priorCount)
		return
	}
	_ = s.persistA2ATaskResult(runCtx, principal, taskID, sessID, inputText, res, priorCount)
}

// buildA2ASubmittedTask formats an initial A2A v1.0 submitted task envelope for returnImmediately responses.
func buildA2ASubmittedTask(taskID, contextID string) map[string]any {
	return map[string]any{
		"id":        taskID,
		"contextId": contextID,
		"status": map[string]any{
			"state": "submitted",
			"message": map[string]any{
				"role":  "ROLE_AGENT",
				"parts": []map[string]any{{"text": "Task submitted", "mediaType": "text/plain"}},
			},
		},
	}
}

// persistA2ATaskResult persists turn messages, optional continuations, traces, and the formatted A2A task record.
func (s *Server) persistA2ATaskResult(ctx context.Context, principal contract.Principal, taskID, sessID, inputText string, res contract.RunResult, priorCount int) map[string]any {
	s.persistTurnMessages(ctx, principal, sessID, inputText, res, priorCount)
	s.maybeSaveA2AContinuation(ctx, taskID, sessID, principal.UserID, res)
	task := buildA2ATask(taskID, sessID, res)
	state := extractA2ATaskState(task)
	s.traces.finish(taskID, state, res.Text, res.ErrorMessage)
	_ = s.durability.SaveA2ATask(ctx, contract.A2ATaskRecord{
		ID:        taskID,
		ContextID: sessID,
		UserID:    principal.UserID,
		State:     state,
		Payload:   task,
		UpdatedAt: time.Now().UTC(),
	})
	return task
}

// runOrResumeA2ATurn resumes a pending input-required wait when taskID matches one, otherwise runs a new turn.
func (s *Server) runOrResumeA2ATurn(ctx context.Context, principal contract.Principal, taskID, sessID, inputText string, inputData map[string]any, emit contract.EmitFunc) (contract.RunResult, error) {
	s.traces.start(taskID, sessID, principal.UserID, "a2a", inputText)
	wrappedEmit := func(ev contract.StreamEvent) {
		s.traces.recordEvent(taskID, ev)
		if emit != nil {
			emit(ev)
		}
	}
	pending := s.findPendingA2AWait(ctx, principal.UserID, taskID)
	// Resume the suspended continuation when the caller replied with its taskId.
	if pending != nil {
		payload := buildA2AResumePayload(inputText, inputData)
		res, err := s.runnable.Resume(ctx, contract.ResumeRequest{
			RunID:          pending.RunID,
			SessionID:      firstNonEmptyStr(pending.SessionID, sessID),
			ContinuationID: pending.ContinuationID,
			Reason:         pending.Reason,
			State:          pending.State,
			Payload:        payload,
			Principal:      principal,
		}, wrappedEmit)
		// Clear the consumed wait record once resume succeeds without re-suspending.
		if err == nil && res.Status != contract.StatusSuspended {
			s.deleteContinuation(ctx, pending.ContinuationID)
		}
		return res, err
	}
	return s.runnable.Run(ctx, contract.RunRequest{
		RunID:     taskID,
		SessionID: sessID,
		Input:     buildA2ATurnInput(inputText, inputData),
		Principal: principal,
	}, wrappedEmit)
}

// buildA2ATurnInput preserves structured A2A data parts on fresh turns while keeping plain text inputs as strings.
func buildA2ATurnInput(inputText string, inputData map[string]any) any {
	// Return structured data directly when no accompanying text part was supplied.
	if len(inputData) > 0 && inputText == "" {
		return shallowCopyMap(inputData)
	}
	// Preserve both text and structured data when a multipart message carried both.
	if len(inputData) > 0 {
		return map[string]any{"text": inputText, "data": shallowCopyMap(inputData)}
	}
	return inputText
}

// findPendingA2AWait returns a caller-owned pending WaitRecord associated with taskID, or nil.
func (s *Server) findPendingA2AWait(ctx context.Context, userID, taskID string) *contract.WaitRecord {
	// Skip lookup when durability store or taskID is absent.
	if s.durability == nil || taskID == "" {
		return nil
	}
	waits, err := s.durability.ListWaits(ctx, userID)
	if err != nil {
		return nil
	}
	for i := range waits {
		// Match either the task/run ID or an explicit continuation ID owned by the caller.
		if waits[i].Status == "pending" && (waits[i].RunID == taskID || waits[i].ContinuationID == taskID) {
			cp := waits[i]
			return &cp
		}
	}
	return nil
}

// buildA2AResumePayload packs text and/or structured data from an A2A continuation message into ResumeRequest.Payload.
func buildA2AResumePayload(text string, data map[string]any) map[string]any {
	out := shallowCopyMap(data)
	// Initialize map when no structured data part was supplied.
	if out == nil {
		out = map[string]any{}
	}
	// Preserve plain text reply alongside structured fields.
	if text != "" {
		out["text"] = text
		if _, hasOutput := out["output"]; !hasOutput {
			out["output"] = text
		}
	}
	return out
}

// extractA2ATaskID checks top-level id/taskId and nested message.taskId before minting a new ID.
func extractA2ATaskID(params map[string]any) string {
	// Prefer explicit top-level task identifier.
	if tid := firstString(params, "id", "taskId"); tid != "" {
		return tid
	}
	// Check nested message.taskId used by A2A input-required continuations.
	if msg, ok := params["message"].(map[string]any); ok {
		if tid := firstString(msg, "taskId", "id"); tid != "" {
			return tid
		}
	}
	return newRandomID("task_")
}

// extractA2AInput collects both joined text and the latest structured data map from A2A message parts.
func extractA2AInput(params map[string]any) (string, map[string]any) {
	msg, _ := params["message"].(map[string]any)
	parts, _ := msg["parts"].([]any)
	var texts []string
	var data map[string]any
	for _, rawPart := range parts {
		part, ok := rawPart.(map[string]any)
		// Skip non-object parts.
		if !ok {
			continue
		}
		if t, ok := part["text"].(string); ok && t != "" {
			texts = append(texts, t)
		}
		if d, ok := part["data"].(map[string]any); ok && d != nil {
			data = d
		}
	}
	return strings.Join(texts, "\n"), data
}

// cancelA2ATask cancels an in-flight/pending A2A task, revokes waits, and updates DurabilityStore.
func (s *Server) cancelA2ATask(ctx context.Context, principal contract.Principal, taskID string) (map[string]any, *a2aRPCError) {
	rec, err := s.durability.GetA2ATask(ctx, taskID)
	// Hide missing and cross-user tasks identically.
	if err != nil || rec == nil || rec.UserID != principal.UserID {
		return nil, &a2aRPCError{code: -32001, http: http.StatusNotFound, message: "task not found"}
	}
	// Reject cancel on already-terminal tasks.
	if isTerminalA2AState(rec.State) {
		return nil, &a2aRPCError{code: -32002, http: http.StatusConflict, message: "task is already terminal"}
	}
	s.runEvents.cancel(taskID)
	s.cancelRunWaits(ctx, principal.UserID, taskID)
	payload := shallowCopyMap(rec.Payload)
	payload["status"] = map[string]any{
		"state": "canceled",
		"message": map[string]any{
			"role":  "ROLE_AGENT",
			"parts": []map[string]any{{"text": "Task canceled", "mediaType": "text/plain"}},
		},
	}
	rec.State = "canceled"
	rec.Payload = payload
	rec.UpdatedAt = time.Now().UTC()
	_ = s.durability.SaveA2ATask(ctx, *rec)
	return payload, nil
}

// isTerminalA2AState reports whether an A2A task state cannot transition further.
func isTerminalA2AState(state string) bool {
	switch strings.ToLower(strings.TrimSpace(state)) {
	case "completed", "failed", "canceled", "rejected":
		return true
	default:
		return false
	}
}

// streamA2ATask runs or resumes a task while emitting SSE frames (JSON-RPC envelope when jsonRPC=true).
func (s *Server) streamA2ATask(w http.ResponseWriter, r *http.Request, principal contract.Principal, params map[string]any, rpcID any, jsonRPC bool) {
	flusher, _ := w.(http.Flusher)
	w.Header().Set("Content-Type", "text/event-stream")
	w.Header().Set("Cache-Control", "no-cache")
	w.WriteHeader(http.StatusOK)

	taskID := extractA2ATaskID(params)
	sessID := extractA2ASessionID(params, taskID)
	policy := s.entrypointOutputPolicy()
	seq := 0
	emit := func(ev contract.StreamEvent) {
		frame := buildA2AStreamFrameWithPolicy(taskID, sessID, ev, &seq, policy)
		if frame == nil {
			return
		}
		writeA2ASSEFrame(w, flusher, rpcID, jsonRPC, frame)
	}
	task, rpcErr := s.executeA2ASend(r.Context(), w, r, principal, params, emit)
	// Emit terminal error frame on failure.
	if rpcErr != nil {
		if jsonRPC {
			writeA2ASSEPayload(w, flusher, map[string]any{
				"jsonrpc": "2.0", "id": rpcID,
				"error": map[string]any{"code": rpcErr.code, "message": rpcErr.message},
			})
			return
		}
		writeA2ASSEPayload(w, flusher, map[string]any{"error": rpcErr.message})
		return
	}
	writeA2ASSEFrame(w, flusher, rpcID, jsonRPC, task)
}

// entrypointOutputPolicy returns the entrypoint agent's OutputPolicySpec, if declared.
func (s *Server) entrypointOutputPolicy() *agentir.OutputPolicySpec {
	if s.doc == nil || s.doc.Agents == nil {
		return nil
	}
	agent, ok := s.doc.Agents[s.doc.Entrypoint.ID]
	if !ok {
		return nil
	}
	return agent.OutputPolicy
}

// buildA2AStreamFrame translates StreamEvents with fail-closed OutputPolicy gating (no raw tool args/results).
func buildA2AStreamFrame(taskID, sessID string, ev contract.StreamEvent, seq *int) map[string]any {
	return buildA2AStreamFrameWithPolicy(taskID, sessID, ev, seq, nil)
}

// buildA2AStreamFrameWithPolicy translates text deltas and policy-allowed metadata events into A2A v1.0 SSE frames.
func buildA2AStreamFrameWithPolicy(taskID, sessID string, ev contract.StreamEvent, seq *int, policy *agentir.OutputPolicySpec) map[string]any {
	if ev.Type == "text.delta" {
		text, _ := ev.Data["text"].(string)
		*seq++
		return map[string]any{
			"taskId":    taskID,
			"contextId": sessID,
			"artifact": map[string]any{
				"artifactId": fmt.Sprintf("art_%s_%d", taskID, *seq),
				"parts":      []map[string]any{{"text": text, "mediaType": "text/plain"}},
			},
		}
	}
	evType, data, allowed := filterA2AIntermediateEvent(ev, policy)
	// Suppress raw tool calls/results and any intermediate event disallowed by OutputPolicy.
	if !allowed {
		return nil
	}
	*seq++
	return map[string]any{
		"taskId":    taskID,
		"contextId": sessID,
		"status":    map[string]any{"state": "working"},
		"metadata": map[string]any{
			"harnest": map[string]any{
				"type": evType,
				"data": data,
			},
		},
	}
}

// filterA2AIntermediateEvent enforces A2A SSE privacy invariants and OutputPolicy flags.
func filterA2AIntermediateEvent(ev contract.StreamEvent, policy *agentir.OutputPolicySpec) (string, map[string]any, bool) {
	switch ev.Type {
	case "tool.call", "tool_call", "tool.result", "tool_result":
		// Never leak raw tool call arguments or tool execution results over A2A SSE.
		return "", nil, false
	case "reasoning.delta", "thinking":
		// Expose reasoning/thinking only when OutputPolicy.Thinking is explicitly enabled.
		if !boolPolicyEnabled(policy, func(p *agentir.OutputPolicySpec) *bool { return p.Thinking }) {
			return "", nil, false
		}
		return ev.Type, shallowCopyMap(ev.Data), true
	case "decision_result", "decision.result":
		// Expose decision results only when OutputPolicy.DecisionResults is explicitly enabled.
		if !boolPolicyEnabled(policy, func(p *agentir.OutputPolicySpec) *bool { return p.DecisionResults }) {
			return "", nil, false
		}
		return ev.Type, shallowCopyMap(ev.Data), true
	case "agent_activity":
		// Expose normalized agent_activity only when OutputPolicy.ToolActivity allows it.
		if !boolPolicyEnabled(policy, func(p *agentir.OutputPolicySpec) *bool { return p.ToolActivity }) {
			return "", nil, false
		}
		return "agent_activity", normalizeA2AAgentActivity(ev.Data), true
	case "status":
		return ev.Type, shallowCopyMap(ev.Data), true
	default:
		return "", nil, false
	}
}

// boolPolicyEnabled evaluates an optional OutputPolicy boolean flag fail-closed when unset.
func boolPolicyEnabled(policy *agentir.OutputPolicySpec, pick func(*agentir.OutputPolicySpec) *bool) bool {
	if policy == nil {
		return false
	}
	flag := pick(policy)
	return flag != nil && *flag
}

// normalizeA2AAgentActivity retains only safe summary keys so raw args/results never cross A2A SSE.
func normalizeA2AAgentActivity(src map[string]any) map[string]any {
	out := map[string]any{}
	for _, key := range []string{"activity", "kind", "label", "phase", "status", "name", "tool"} {
		if val, ok := src[key]; ok && val != nil {
			out[key] = val
		}
	}
	return out
}

// isA2AIntermediateEvent reports StreamEvent types potentially forwarded as A2A progress frames under OutputPolicy.
func isA2AIntermediateEvent(evType string) bool {
	switch evType {
	case "reasoning.delta", "thinking", "decision_result", "decision.result",
		"agent_activity", "status":
		return true
	default:
		return false
	}
}

// subscribeA2ATask emits the persisted state of taskID over SSE and tails updates until terminal or disconnect.
func (s *Server) subscribeA2ATask(w http.ResponseWriter, r *http.Request, principal contract.Principal, taskID string, rpcID any, jsonRPC bool) {
	rec, err := s.durability.GetA2ATask(r.Context(), taskID)
	// Report missing or foreign tasks cleanly before opening SSE headers.
	if err != nil || rec == nil || rec.UserID != principal.UserID {
		if jsonRPC {
			writeJSON(w, http.StatusOK, map[string]any{
				"jsonrpc": "2.0", "id": rpcID,
				"error": map[string]any{"code": -32001, "message": "task not found"},
			})
			return
		}
		writeErrorJSON(w, http.StatusNotFound, "task not found")
		return
	}
	flusher, _ := w.(http.Flusher)
	w.Header().Set("Content-Type", "text/event-stream")
	w.Header().Set("Cache-Control", "no-cache")
	w.WriteHeader(http.StatusOK)
	writeA2ASSEFrame(w, flusher, rpcID, jsonRPC, rec.Payload)
	if isTerminalA2AState(rec.State) {
		return
	}
	s.tailA2ATaskUpdates(r.Context(), w, flusher, principal.UserID, taskID, rpcID, jsonRPC, rec.State, rec.UpdatedAt)
}

// tailA2ATaskUpdates polls persisted task state until terminal, deadline expiry, or client disconnect.
func (s *Server) tailA2ATaskUpdates(ctx context.Context, w http.ResponseWriter, flusher http.Flusher, userID, taskID string, rpcID any, jsonRPC bool, lastState string, lastUpdated time.Time) {
	timeout := s.requestTimeout
	if timeout <= 0 {
		timeout = defaultReplayTimeout
	}
	timer := time.NewTimer(timeout)
	defer timer.Stop()
	ticker := time.NewTicker(replayPollInterval)
	defer ticker.Stop()
	for {
		select {
		case <-ctx.Done():
			return
		case <-timer.C:
			return
		case <-ticker.C:
			nextState, nextUpdated, stop := s.pollA2ATaskUpdate(ctx, w, flusher, userID, taskID, rpcID, jsonRPC, lastState, lastUpdated)
			if stop {
				return
			}
			lastState, lastUpdated = nextState, nextUpdated
		}
	}
}

// pollA2ATaskUpdate fetches the latest A2A task snapshot, writes an SSE frame when changed, and reports whether tailing stops.
func (s *Server) pollA2ATaskUpdate(ctx context.Context, w http.ResponseWriter, flusher http.Flusher, userID, taskID string, rpcID any, jsonRPC bool, lastState string, lastUpdated time.Time) (string, time.Time, bool) {
	next, err := s.durability.GetA2ATask(ctx, taskID)
	if err != nil || next == nil || next.UserID != userID {
		return lastState, lastUpdated, true
	}
	// Emit updates only when state or UpdatedAt advanced to avoid duplicate SSE frames.
	if next.State != lastState || !next.UpdatedAt.Equal(lastUpdated) {
		lastState = next.State
		lastUpdated = next.UpdatedAt
		writeA2ASSEFrame(w, flusher, rpcID, jsonRPC, next.Payload)
	}
	return lastState, lastUpdated, isTerminalA2AState(next.State)
}

// writeA2ASSEFrame writes a task or update frame wrapped in JSON-RPC 2.0 when jsonRPC is true.
func writeA2ASSEFrame(w http.ResponseWriter, flusher http.Flusher, rpcID any, jsonRPC bool, result map[string]any) {
	if jsonRPC {
		writeA2ASSEPayload(w, flusher, map[string]any{"jsonrpc": "2.0", "id": rpcID, "result": result})
		return
	}
	writeA2ASSEPayload(w, flusher, result)
}

// writeA2ASSEPayload encodes payload as a single SSE data frame and flushes immediately.
func writeA2ASSEPayload(w http.ResponseWriter, flusher http.Flusher, payload map[string]any) {
	raw, _ := json.Marshal(payload)
	_, _ = fmt.Fprintf(w, "data: %s\n\n", raw)
	if flusher != nil {
		flusher.Flush()
	}
}
