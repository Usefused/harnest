// Package httpserver continuation routes resume suspended turns through the v0.5.1
// POST /approvals/{approvalId} and POST /client-tools/{requestId} endpoints.
package httpserver

import (
	"context"
	"math"
	"net/http"
	"sort"
	"time"

	"harnest.dev/harnest/internal/goruntime/contract"
)

const (
	// suspendReasonApproval marks waits created by human approval boundaries.
	suspendReasonApproval = "approval"
	// suspendReasonClientTool marks waits created by client-hosted tool boundaries.
	suspendReasonClientTool = "client_tool"
)

// continuationKind describes the public wording and resume payload rules for one continuation route.
type continuationKind struct {
	reason      string
	notFound    string
	expired     string
	idKey       string
	buildResume func(body map[string]any) map[string]any
}

// approvalContinuation mirrors v0.5.1 /approvals semantics and error messages.
var approvalContinuation = continuationKind{
	reason:   suspendReasonApproval,
	notFound: "Approval not found",
	expired:  "approval is already expired",
	idKey:    "approvalId",
	buildResume: func(body map[string]any) map[string]any {
		decision, _ := body["decision"].(string)
		return map[string]any{"decision": decision, "approved": decision == "approve"}
	},
}

// clientToolContinuation mirrors v0.5.1 /client-tools semantics and error messages.
var clientToolContinuation = continuationKind{
	reason:   suspendReasonClientTool,
	notFound: "Client tool request not found",
	expired:  "client tool request is expired",
	idKey:    "clientToolId",
	buildResume: func(body map[string]any) map[string]any {
		return map[string]any{"output": body["output"]}
	},
}

// handleApprovalResume handles POST /approvals/{approvalId} with the strict {"decision"} body.
func (s *Server) handleApprovalResume(w http.ResponseWriter, r *http.Request) {
	principal, body, ok := s.readContinuationBody(w, r)
	// Authentication or body decoding already wrote the error response.
	if !ok {
		return
	}
	// v0.5.1 parse_approval_decision accepts exactly one "decision" key.
	if !hasExactlyKeys(body, "decision") {
		writeErrorJSON(w, http.StatusBadRequest, "Expected approval decision")
		return
	}
	decision, _ := body["decision"].(string)
	// Only the two documented decisions are accepted.
	if decision != "approve" && decision != "deny" {
		writeErrorJSON(w, http.StatusBadRequest, "decision must be approve or deny")
		return
	}
	s.resumeContinuation(w, r, principal, r.PathValue("id"), body, approvalContinuation)
}

// handleClientToolResume handles POST /client-tools/{requestId} with the strict {"output"} body.
func (s *Server) handleClientToolResume(w http.ResponseWriter, r *http.Request) {
	principal, body, ok := s.readContinuationBody(w, r)
	// Authentication or body decoding already wrote the error response.
	if !ok {
		return
	}
	// v0.5.1 accepts exactly one "output" key for client tool results.
	if !hasExactlyKeys(body, "output") {
		writeErrorJSON(w, http.StatusBadRequest, "Expected client tool output")
		return
	}
	s.resumeContinuation(w, r, principal, r.PathValue("id"), body, clientToolContinuation)
}

// readContinuationBody authenticates the caller and decodes the strict JSON object body.
func (s *Server) readContinuationBody(w http.ResponseWriter, r *http.Request) (contract.Principal, map[string]any, bool) {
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
	return principal, body, true
}

// resumeContinuation validates the wait, resumes the turn, and writes the v0.5.1 JSON outcome.
func (s *Server) resumeContinuation(w http.ResponseWriter, r *http.Request, principal contract.Principal, contID string, body map[string]any, kind continuationKind) {
	pending, status, detail := s.loadResumableWait(r.Context(), contID, principal.UserID, kind)
	// Missing, foreign, consumed, or expired waits never reach the runnable.
	if pending == nil {
		writeErrorJSON(w, status, detail)
		return
	}
	// Verify session ownership before acquiring an execution slot.
	if _, ok := s.checkSessionAccess(w, r, pending.SessionID, principal); !ok {
		return
	}
	// Validate client-tool resume output against declared inputSchema without echoing secret values.
	if kind.reason == suspendReasonClientTool {
		if msg := s.validateClientToolOutput(pending.Payload, body["output"]); msg != "" {
			writeErrorJSON(w, http.StatusBadRequest, msg)
			return
		}
	}
	release, acquired := s.acquireSlot(r.Context())
	// Stop when the caller disconnected while waiting for server capacity.
	if !acquired {
		writeErrorJSON(w, http.StatusServiceUnavailable, "server busy or request cancelled")
		return
	}
	defer release()
	runCtx, cancel := s.withRequestTimeout(r.Context())
	defer cancel()
	req := parsedResponseReq{
		RunID:          pending.RunID,
		SessionID:      pending.SessionID,
		ContinuationID: contID,
		Reason:         kind.reason,
		Payload:        kind.buildResume(body),
		Metadata:       s.originalResponseMetadata(runCtx, pending.RunID),
	}
	rec := newTurnRecorder(s, req)
	res, err := s.resumeTurn(runCtx, principal, req, rec.observe)
	s.writeContinuationOutcome(w, runCtx, principal, req, pending, kind, res, rec, err)
}

// writeContinuationOutcome maps a resumed RunResult onto the v0.5.1 approval or client-tool JSON shapes.
func (s *Server) writeContinuationOutcome(w http.ResponseWriter, ctx context.Context, principal contract.Principal, req parsedResponseReq, pending *contract.WaitRecord, kind continuationKind, res contract.RunResult, rec *turnRecorder, err error) {
	denied := kind.reason == suspendReasonApproval && (s.isEndRunApprovalDenial(pending, req.Payload) || (err == nil && isDeniedRunResult(res)))
	// An onDeny="end_run" denial ends the run and answers with the compact denial receipt.
	if denied {
		s.deleteContinuation(ctx, req.ContinuationID)
		receipt := buildDeniedApprovalJSON(req.RunID, req.SessionID, req.ContinuationID)
		// Emit a terminal replay frame so GET /responses/{id}/events finishes immediately after denial.
		rec.appendTerminal(contract.RunResult{}, receipt)
		s.recordResponse(ctx, req.RunID, principal.UserID, req.SessionID, "denied", receipt, "")
		s.traces.finish(req.RunID, "denied", "", "")
		writeJSON(w, http.StatusOK, map[string]any{"id": req.ContinuationID, "status": "denied"})
		return
	}
	// Failures, timeouts, and empty completions follow the shared v0.5.1 transport failure policy.
	if failure := classifyTurnFailure(res, err); failure != nil {
		s.recordTurnFailure(ctx, principal.UserID, req, failure)
		failure.write(w)
		return
	}
	// Native resumes already committed their result and cleared the checkpoint.
	if !res.SessionHandled {
		s.persistResumeStateDelta(ctx, principal.UserID, req.SessionID, res.StateDelta)
	}
	s.maybeRunOnlineEval(ctx, principal, req.RunID, req.SessionID, nil, res)
	wire := s.buildResponseJSONWithOutput(ctx, req.RunID, req.SessionID, principal.UserID, req.Metadata, res, rec.output)
	s.attachContinuationID(wire, res, req.ContinuationID, kind)
	status := statusFromWire(wire)
	// Record the terminal SSE replay frame so GET /responses/{id}/events closes cleanly after continuation resume.
	rec.appendTerminal(res, wire)
	s.recordResponse(ctx, req.RunID, principal.UserID, req.SessionID, status, wire, "")
	s.traces.finish(req.RunID, status, res.Text, "")
	writeJSON(w, http.StatusOK, wire)
}

// attachContinuationID adds approvalId/clientToolId exactly where v0.5.1 resumed payloads include them.
func (s *Server) attachContinuationID(wire map[string]any, res contract.RunResult, contID string, kind continuationKind) {
	// A new approval boundary always reports its own approval ID.
	if res.Status == contract.StatusSuspended && res.Suspend != nil && res.Suspend.Reason != suspendReasonClientTool {
		wire["approvalId"] = res.Suspend.ContinuationID
		return
	}
	// A completed resume carries the ID of the continuation that was answered.
	if res.Status == contract.StatusDone {
		wire[kind.idKey] = contID
	}
}

// loadResumableWait returns the caller-owned pending wait or the v0.5.1 status and detail for rejecting it.
func (s *Server) loadResumableWait(ctx context.Context, contID, userID string, kind continuationKind) (*contract.WaitRecord, int, string) {
	pending, found := s.lookupContinuation(ctx, contID)
	// Hide missing, foreign, and cross-endpoint waits behind the same 404.
	if !found || pending.UserID != userID || pending.Reason != kind.reason {
		return nil, http.StatusNotFound, kind.notFound
	}
	// Cancelled waits were revoked by POST /responses/{id}/cancel and cannot be redeemed.
	if pending.Status == "cancelled" {
		return nil, http.StatusConflict, kind.reason + " is already cancelled"
	}
	// Expired waits are rejected exactly like v0.5.1 timed-out approvals and client tools.
	if time.Now().UTC().After(waitExpiry(pending)) {
		return nil, http.StatusConflict, kind.expired
	}
	return pending, 0, ""
}

// waitExpiry derives the advertised expiresAt instant from explicit per-tool expiry/TTL metadata or default TTLs.
func waitExpiry(rec *contract.WaitRecord) time.Time {
	// Honor an explicit RFC3339 expiresAt timestamp when attached to the wait payload.
	if rawExp := firstString(rec.Payload, "expiresAt", "expires_at"); rawExp != "" {
		if parsed, err := time.Parse(time.RFC3339, rawExp); err == nil {
			return parsed.UTC()
		}
	}
	created := rec.CreatedAt
	// Treat unstamped legacy records as created now so they remain answerable for a full TTL.
	if created.IsZero() {
		created = time.Now().UTC()
	}
	// Honor per-tool timeout/TTL overrides before falling back to v0.5.1 defaults.
	if customTTL, ok := waitCustomTTL(rec.Payload); ok {
		return created.Add(customTTL)
	}
	// Client tools default to 300 seconds; every other boundary uses the 900 second approval TTL.
	if rec.Reason == suspendReasonClientTool {
		return created.Add(defaultClientToolTTL)
	}
	return created.Add(defaultApprovalTTL)
}

// waitCustomTTL reads a positive per-tool timeout or TTL in seconds from wait payload metadata.
func waitCustomTTL(payload map[string]any) (time.Duration, bool) {
	// Check canonical snake_case and camelCase timeout/TTL metadata keys in priority order.
	for _, key := range []string{"timeout_seconds", "timeoutSeconds", "ttl_seconds", "ttlSeconds"} {
		secs, ok := positiveFloat(payload[key])
		if ok {
			return time.Duration(secs * float64(time.Second)), true
		}
	}
	return 0, false
}

// positiveFloat converts supported JSON numeric representations into a strictly positive float64.
func positiveFloat(raw any) (float64, bool) {
	// Accept float64, int, and int64 values carried in Go or decoded JSON maps.
	switch n := raw.(type) {
	case float64:
		return n, n > 0
	case int:
		return float64(n), n > 0
	case int64:
		return float64(n), n > 0
	default:
		return 0, false
	}
}

// originalResponseMetadata returns the metadata recorded for the suspended response, defaulting to {}.
func (s *Server) originalResponseMetadata(ctx context.Context, runID string) map[string]any {
	rec, err := s.durability.GetRunStatus(ctx, runID)
	// Fall back to empty metadata when the original receipt is unavailable.
	if err != nil || rec == nil || rec.Response == nil {
		return map[string]any{}
	}
	meta, _ := rec.Response["metadata"].(map[string]any)
	return nonNilMapCopy(meta)
}

// isDeniedRunResult reports whether RunResult carries a terminal approval denial.
func isDeniedRunResult(res contract.RunResult) bool {
	// Match explicit "denied" status or the native loop's denial error codes.
	if res.Status == contract.Status("denied") {
		return true
	}
	return res.Status == contract.StatusFailed && (res.ErrorCode == "approval_denied" || res.ErrorCode == "denied")
}

// isEndRunApprovalDenial reports whether a deny decision targets a wait whose tool policy is onDeny="end_run".
func (s *Server) isEndRunApprovalDenial(pending *contract.WaitRecord, resume map[string]any) bool {
	decision, _ := resume["decision"].(string)
	// Approvals end the run only on an explicit deny decision.
	if decision != "deny" {
		return false
	}
	return s.isEndRunApprovalWait(pending)
}

// isEndRunApprovalWait checks whether pending or its declared IR tool configures onDeny="end_run".
func (s *Server) isEndRunApprovalWait(pending *contract.WaitRecord) bool {
	// Cannot inspect policy when no stored WaitRecord exists.
	if pending == nil {
		return false
	}
	// Honor an explicit onDeny policy embedded by the suspending unit when present.
	if policy := firstString(pending.Payload, "onDeny"); policy != "" {
		return policy == "end_run"
	}
	spec, exists := s.doc.Tools[suspendToolName(pending.Payload, "")]
	// Fall back to the compiled IR ToolSpec.Options.OnDeny for declared tools.
	if exists && spec.Options != nil && spec.Options.OnDeny != nil {
		return *spec.Options.OnDeny == "end_run"
	}
	return false
}

// suspendToolName reads the tool name that internal suspending units record in SuspendInfo.Payload.
func suspendToolName(payload map[string]any, fallback string) string {
	return firstNonEmptyStr(firstString(payload, "tool_name", "toolName", "name", "action", "tool"), fallback)
}

// validateClientToolOutput checks body output against an explicit response schema, private-input InputSchema, or client-tool OutputSchema.
func (s *Server) validateClientToolOutput(payload map[string]any, output any) string {
	var fallback map[string]any
	// Private-input tools declare their prompt schema in InputSchema; regular client tools declare result contracts in OutputSchema.
	if s.isPrivateInputWait(payload) {
		fallback = s.toolInputSchema(payload)
	} else {
		fallback = s.toolOutputSchema(payload)
	}
	schema := resolvePrivateInputSchema(payload, fallback)
	// Skip validation when neither an explicit payload schema nor an IR tool schema applies.
	if len(schema) == 0 {
		return ""
	}
	return validateValueAgainstSchema("output", output, schema)
}

// isPrivateInputWait reports whether the pending wait represents a privateInput prompt via payload flag or IR metadata.
func (s *Server) isPrivateInputWait(payload map[string]any) bool {
	if isBoolTrue(payload["private_input"]) || isBoolTrue(payload["privateInput"]) {
		return true
	}
	toolName := suspendToolName(payload, "")
	if toolName == "" {
		return false
	}
	spec, exists := s.doc.Tools[toolName]
	return exists && spec.Options != nil && spec.Options.PrivateInput
}

// toolInputSchema looks up the compiled IR InputSchema for the tool named in a wait payload.
func (s *Server) toolInputSchema(payload map[string]any) map[string]any {
	toolName := suspendToolName(payload, "")
	// Skip IR lookup when the wait payload omits a tool identifier.
	if toolName == "" {
		return nil
	}
	spec, exists := s.doc.Tools[toolName]
	// Return nil when the tool is undeclared or defines no inputSchema.
	if !exists || len(spec.InputSchema) == 0 {
		return nil
	}
	return spec.InputSchema
}

// toolOutputSchema looks up the compiled IR OutputSchema for the client tool named in a wait payload.
func (s *Server) toolOutputSchema(payload map[string]any) map[string]any {
	toolName := suspendToolName(payload, "")
	// Skip IR lookup when the wait payload omits a tool identifier.
	if toolName == "" {
		return nil
	}
	spec, exists := s.doc.Tools[toolName]
	// Return nil when the tool is undeclared or defines no outputSchema.
	if !exists || len(spec.OutputSchema) == 0 {
		return nil
	}
	return spec.OutputSchema
}

// validateValueAgainstSchema validates value against a JSON Schema subset and returns a path-only error message.
func validateValueAgainstSchema(path string, value any, schema map[string]any) string {
	wantType, _ := schema["type"].(string)
	// Enforce declared JSON Schema primitive/container types without ever echoing the rejected value.
	if wantType != "" && !matchesJSONSchemaType(value, wantType) {
		return path + ": expected " + wantType
	}
	// Recursively check object constraints (required, properties, additionalProperties).
	if obj, isObj := value.(map[string]any); isObj {
		return validateObjectSchema(path, obj, schema)
	}
	return ""
}

// matchesJSONSchemaType reports whether value conforms to a JSON Schema type name.
func matchesJSONSchemaType(value any, wantType string) bool {
	// Match Go JSON-decoded value types against standard JSON Schema type identifiers.
	switch wantType {
	case "object":
		_, ok := value.(map[string]any)
		return ok
	case "array":
		_, ok := value.([]any)
		return ok
	case "string":
		_, ok := value.(string)
		return ok
	case "boolean":
		_, ok := value.(bool)
		return ok
	case "number":
		return isJSONNumber(value)
	case "integer":
		return isJSONInteger(value)
	case "null":
		return value == nil
	default:
		return true
	}
}

// isJSONNumber reports whether value is a JSON-compatible numeric type.
func isJSONNumber(value any) bool {
	// Accept float64 and Go integer types produced by direct in-memory callers.
	switch value.(type) {
	case float64, int, int64:
		return true
	default:
		return false
	}
}

// isJSONInteger reports whether value is an exact integer without a fractional component.
func isJSONInteger(value any) bool {
	// Treat integer Go types and whole-number float64 values as valid JSON Schema integers.
	switch n := value.(type) {
	case int, int64:
		return true
	case float64:
		return !math.IsNaN(n) && !math.IsInf(n, 0) && math.Trunc(n) == n
	default:
		return false
	}
}

// validateObjectSchema enforces required fields, property schemas, and additionalProperties on an object value.
func validateObjectSchema(path string, obj map[string]any, schema map[string]any) string {
	// Check required field presence first in deterministic order.
	if msg := validateSchemaRequired(path, obj, schema["required"]); msg != "" {
		return msg
	}
	props, _ := schema["properties"].(map[string]any)
	// Reject unknown keys when additionalProperties is explicitly false.
	if allowExtra, isBool := schema["additionalProperties"].(bool); isBool && !allowExtra {
		if msg := validateNoAdditionalProps(path, obj, props); msg != "" {
			return msg
		}
	}
	return validateSchemaProperties(path, obj, props)
}

// validateSchemaRequired verifies every required property name exists in obj.
func validateSchemaRequired(path string, obj map[string]any, rawRequired any) string {
	for _, field := range extractSchemaStringList(rawRequired) {
		// Report only the missing schema path so sibling secrets never leak.
		if _, exists := obj[field]; !exists {
			return path + "." + field + ": missing required field"
		}
	}
	return ""
}

// extractSchemaStringList normalizes JSON-decoded []any and Go []string required-field lists.
func extractSchemaStringList(raw any) []string {
	// Handle typed string slices supplied by Go tests or IR builders.
	if typed, ok := raw.([]string); ok {
		return typed
	}
	items, ok := raw.([]any)
	// Return nil when required is absent or malformed.
	if !ok {
		return nil
	}
	out := make([]string, 0, len(items))
	for _, item := range items {
		if s, isStr := item.(string); isStr {
			out = append(out, s)
		}
	}
	return out
}

// validateNoAdditionalProps rejects object keys not declared in props in sorted order for deterministic errors.
func validateNoAdditionalProps(path string, obj map[string]any, props map[string]any) string {
	keys := make([]string, 0, len(obj))
	for k := range obj {
		keys = append(keys, k)
	}
	sort.Strings(keys)
	for _, k := range keys {
		// Reject undeclared fields without including the submitted field value.
		if _, declared := props[k]; !declared {
			return path + "." + k + ": additional property not allowed"
		}
	}
	return ""
}

// validateSchemaProperties recursively validates declared properties that are present on obj.
func validateSchemaProperties(path string, obj map[string]any, props map[string]any) string {
	keys := make([]string, 0, len(props))
	for k := range props {
		keys = append(keys, k)
	}
	sort.Strings(keys)
	for _, k := range keys {
		val, exists := obj[k]
		// Skip absent optional properties (required check ran separately).
		if !exists {
			continue
		}
		propSchema, ok := props[k].(map[string]any)
		// Ignore non-object property schemas defensively.
		if !ok {
			continue
		}
		if msg := validateValueAgainstSchema(path+"."+k, val, propSchema); msg != "" {
			return msg
		}
	}
	return ""
}

// buildDeniedApprovalJSON builds the v0.5.1 polling receipt recorded for an end_run approval denial.
func buildDeniedApprovalJSON(runID, sessionID, approvalID string) map[string]any {
	return map[string]any{
		"id":         runID,
		"sessionId":  sessionID,
		"status":     "denied",
		"outputText": "",
		"output":     []any{},
		"metadata":   map[string]any{},
		"approvalId": approvalID,
	}
}
