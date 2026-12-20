// Package pyunit owns reverse callback dispatch, permission checks, and frame decoding for Python unit workers.
package pyunit

import (
	"context"
	"encoding/base64"
	"encoding/json"
	"errors"
	"fmt"
	"strings"
	"time"

	"harnest.dev/harnest/internal/goruntime/contract"
)

// Permissions scopes environment inheritance and allowed reverse host ops for a Python unit worker.
type Permissions struct {
	AllowedOps []string
	AllowedEnv []string
	DenyAllEnv bool
}

// wireSuspend captures the protocol v1 suspend payload emitted by Python units.
type wireSuspend struct {
	Reason         string         `json:"reason"`
	ContinuationID string         `json:"continuation_id,omitempty"`
	Message        string         `json:"message"`
	Payload        map[string]any `json:"payload,omitempty"`
	State          any            `json:"state"`
}

// opAllowed checks whether op is permitted by the configured Permissions allowlist.
func (p *Permissions) opAllowed(op string) bool {
	// Allow all ops when no permissions policy or op allowlist is configured.
	if p == nil || len(p.AllowedOps) == 0 {
		return true
	}
	for _, allowed := range p.AllowedOps {
		trimmed := strings.TrimSpace(allowed)
		if trimmed == "*" || trimmed == op {
			return true
		}
	}
	return false
}

// buildEnvAllowSet constructs a lookup set when Permissions restricts inherited host env variables.
func buildEnvAllowSet(perms *Permissions) map[string]bool {
	if perms == nil || len(perms.AllowedEnv) == 0 {
		return nil
	}
	set := make(map[string]bool, len(perms.AllowedEnv))
	for _, key := range perms.AllowedEnv {
		if trimmed := strings.TrimSpace(key); trimmed != "" {
			set[trimmed] = true
		}
	}
	return set
}

// dispatchReverseCall routes protocol v1 reverse ops to HarnessCallbacks with permissions checks.
func (e *Executor) dispatchReverseCall(entry pendingCall, frame protocolFrame) map[string]any {
	seq := frame.Call.Seq
	if e.cfg.Callbacks == nil {
		return reverseError(seq, "harness callbacks unavailable", "unavailable")
	}
	op := frame.Call.Op
	// Reject reverse ops disallowed by the configured permissions policy.
	if !e.cfg.Permissions.opAllowed(op) {
		return reverseError(seq, fmt.Sprintf("host op %q denied by permissions policy", op), "denied")
	}
	args := frame.Call.Args
	if args == nil {
		args = map[string]any{}
	}
	return e.routeReverseOp(entry, seq, op, args)
}

// routeReverseOp dispatches core tool, sandbox, and storage reverse ops.
func (e *Executor) routeReverseOp(entry pendingCall, seq int64, op string, args map[string]any) map[string]any {
	switch op {
	case "tool.call":
		return e.handleToolCall(entry, seq, args)
	case "sandbox.run":
		return e.handleSandboxRun(entry, seq, args)
	case "storage.call":
		return e.handleStorageCall(entry, seq, args)
	case "state.get":
		return e.handleStateGet(entry.ctx, seq, entry.call.SessionID, args)
	case "journal.get":
		return e.handleJournalGet(entry.ctx, seq, entry.call.SessionID, args)
	case "journal.put":
		return e.handleJournalPut(entry.ctx, seq, entry.call.SessionID, args)
	default:
		return e.routeExtendedOp(entry, seq, op, args)
	}
}

// routeExtendedOp dispatches asset, credential, approval, client-tool, task, and UI reverse ops.
func (e *Executor) routeExtendedOp(entry pendingCall, seq int64, op string, args map[string]any) map[string]any {
	switch op {
	case "asset.get":
		return e.handleAssetGet(entry.ctx, seq, args)
	case "asset.put":
		return e.handleAssetPut(entry, seq, args)
	case "credential.get":
		return e.handleCredentialGet(entry, seq, args)
	case "approval.request":
		return e.handleApprovalRequest(entry, seq, args)
	case "client_tool.request":
		return e.handleClientToolRequest(entry, seq, args)
	case "task.defer":
		return e.handleTaskDefer(entry, seq, args)
	case "ui.emit":
		return e.handleUIEmit(entry.ctx, seq, args)
	default:
		return e.dispatchAdditiveOp(entry, seq, op, args)
	}
}

// handleToolCall invokes a nested tool via HarnessCallbacks.CallTool preserving caller metadata.
func (e *Executor) handleToolCall(entry pendingCall, seq int64, args map[string]any) map[string]any {
	name := stringArg(args, "name")
	if name == "" {
		return reverseError(seq, "tool.call requires args.name", "error")
	}
	res, err := e.cfg.Callbacks.CallTool(entry.ctx, contract.ToolCallRequest{
		InvocationID: entry.call.InvocationID,
		CallID:       entry.call.CallID,
		SessionID:    entry.call.SessionID,
		Name:         name,
		Input:        mapArg(args, "input"),
		Principal:    entry.call.Principal,
	})
	if err != nil {
		return reverseError(seq, err.Error(), "error")
	}
	if res.IsErr {
		return reverseError(seq, res.Error, "error")
	}
	return map[string]any{"seq": seq, "ok": res.Output}
}

// handleSandboxRun executes code inside a named sandbox profile via RunSandbox.
func (e *Executor) handleSandboxRun(entry pendingCall, seq int64, args map[string]any) map[string]any {
	name := stringArg(args, "name")
	if name == "" {
		return reverseError(seq, "sandbox.run requires args.name", "error")
	}
	res, err := e.cfg.Callbacks.RunSandbox(entry.ctx, contract.SandboxRunRequest{
		Name:           name,
		Code:           stringArg(args, "code"),
		Files:          sandboxFilesArg(args["files"]),
		TimeoutSeconds: intArg(args, "timeout_seconds"),
		SessionID:      entry.call.SessionID,
		CallID:         entry.call.CallID,
	})
	if err != nil {
		return reverseError(seq, err.Error(), "error")
	}
	return map[string]any{"seq": seq, "ok": res}
}

// handleStorageCall routes state/journal shortcuts and named custom store calls with session isolation.
func (e *Executor) handleStorageCall(entry pendingCall, seq int64, args map[string]any) map[string]any {
	storeName := firstNonEmpty(stringArg(args, "name"), stringArg(args, "store"))
	method := firstNonEmpty(stringArg(args, "method"), stringArg(args, "action"))
	callArgs := args
	if nested, ok := args["args"].(map[string]any); ok && nested != nil {
		callArgs = nested
	}
	sessionID, err := resolveSessionID(entry.call.SessionID, callArgs)
	// Reject cross-session storage overrides when the active call belongs to a session.
	if err != nil {
		return reverseError(seq, err.Error(), "forbidden")
	}
	if storeName == "" || storeName == "state" || storeName == "journal" {
		if reply, handled := e.dispatchBuiltinStorage(entry.ctx, seq, storeName, method, sessionID, callArgs); handled {
			return reply
		}
	}
	if storeName == "" {
		return reverseError(seq, fmt.Sprintf("unsupported storage method %q", method), "not_found")
	}
	out, err := e.cfg.Callbacks.CallCustomStore(entry.ctx, storeName, method, callArgs)
	if err != nil {
		return reverseError(seq, err.Error(), "error")
	}
	return map[string]any{"seq": seq, "ok": out}
}

// dispatchBuiltinStorage handles state.get, journal.get, and journal.put shortcuts.
func (e *Executor) dispatchBuiltinStorage(ctx context.Context, seq int64, storeName, method, sessionID string, callArgs map[string]any) (map[string]any, bool) {
	switch method {
	case "get_state", "state.get":
		return e.handleStateGet(ctx, seq, sessionID, callArgs), true
	case "get", "journal.get":
		if storeName == "state" {
			return nil, false
		}
		return e.handleJournalGet(ctx, seq, sessionID, callArgs), true
	case "put", "set", "journal.put":
		if storeName == "state" {
			return nil, false
		}
		return e.handleJournalPut(ctx, seq, sessionID, callArgs), true
	default:
		return nil, false
	}
}

// handleStateGet retrieves session state while enforcing session isolation.
func (e *Executor) handleStateGet(ctx context.Context, seq int64, activeSession string, args map[string]any) map[string]any {
	sessionID, err := resolveSessionID(activeSession, args)
	if err != nil {
		return reverseError(seq, err.Error(), "forbidden")
	}
	state, err := e.cfg.Callbacks.GetState(ctx, sessionID)
	if err != nil {
		return reverseError(seq, err.Error(), "error")
	}
	return map[string]any{"seq": seq, "ok": state}
}

// handleJournalGet fetches one durable journal entry within the active session.
func (e *Executor) handleJournalGet(ctx context.Context, seq int64, activeSession string, args map[string]any) map[string]any {
	sessionID, err := resolveSessionID(activeSession, args)
	if err != nil {
		return reverseError(seq, err.Error(), "forbidden")
	}
	key := stringArg(args, "key")
	val, found, err := e.cfg.Callbacks.GetJournal(ctx, sessionID, key)
	if err != nil {
		return reverseError(seq, err.Error(), "error")
	}
	return map[string]any{"seq": seq, "ok": map[string]any{"found": found, "value": val}}
}

// handleJournalPut persists one durable journal entry within the active session.
func (e *Executor) handleJournalPut(ctx context.Context, seq int64, activeSession string, args map[string]any) map[string]any {
	sessionID, err := resolveSessionID(activeSession, args)
	if err != nil {
		return reverseError(seq, err.Error(), "forbidden")
	}
	key := stringArg(args, "key")
	if err := e.cfg.Callbacks.PutJournal(ctx, sessionID, key, args["value"]); err != nil {
		return reverseError(seq, err.Error(), "error")
	}
	return map[string]any{"seq": seq, "ok": map[string]any{"saved": true}}
}

// handleAssetGet retrieves a binary asset by ID and returns base64-encoded bytes with metadata.
func (e *Executor) handleAssetGet(ctx context.Context, seq int64, args map[string]any) map[string]any {
	assetID := firstNonEmpty(stringArg(args, "asset_id"), stringArg(args, "id"))
	if assetID == "" {
		return reverseError(seq, "asset.get requires args.asset_id or args.id", "error")
	}
	rec, err := e.cfg.Callbacks.GetAsset(ctx, assetID)
	if err != nil {
		return reverseError(seq, err.Error(), "error")
	}
	if rec == nil {
		return reverseError(seq, fmt.Sprintf("asset %q not found", assetID), "not_found")
	}
	return map[string]any{"seq": seq, "ok": map[string]any{
		"id":          rec.ID,
		"session_id":  rec.SessionID,
		"user_id":     rec.UserID,
		"filename":    rec.Filename,
		"mime_type":   rec.MimeType,
		"size_bytes":  rec.SizeBytes,
		"data_base64": base64.StdEncoding.EncodeToString(rec.Data),
		"created_at":  rec.CreatedAt,
	}}
}

// handleAssetPut uploads a binary asset scoped to the active session and principal.
func (e *Executor) handleAssetPut(entry pendingCall, seq int64, args map[string]any) map[string]any {
	data, err := decodeAssetData(args)
	if err != nil {
		return reverseError(seq, err.Error(), "error")
	}
	rec, err := e.cfg.Callbacks.PutAsset(entry.ctx, contract.AssetPutRequest{
		ID:        stringArg(args, "id"),
		SessionID: entry.call.SessionID,
		UserID:    entry.call.Principal.UserID,
		Filename:  stringArg(args, "filename"),
		MimeType:  stringArg(args, "mime_type"),
		Data:      data,
	})
	if err != nil {
		return reverseError(seq, err.Error(), "error")
	}
	return map[string]any{"seq": seq, "ok": rec}
}

// handleCredentialGet fetches a named credential scoped to the active principal and optional scopes.
func (e *Executor) handleCredentialGet(entry pendingCall, seq int64, args map[string]any) map[string]any {
	name := firstNonEmpty(stringArg(args, "name"), stringArg(args, "key"))
	if name == "" {
		return reverseError(seq, "credential.get requires args.name", "error")
	}
	scopes := stringSliceArg(args["scopes"])
	// Use ScopedCredentialCallbacks when explicit scopes are requested and supported by the host.
	if len(scopes) > 0 {
		if cb, ok := e.cfg.Callbacks.(contract.ScopedCredentialCallbacks); ok {
			cred, err := cb.ResolveCredentialWithScopes(entry.ctx, name, scopes)
			if err != nil {
				return reverseError(seq, err.Error(), "error")
			}
			return map[string]any{"seq": seq, "ok": map[string]any{"name": name, "value": cred.Reveal()}}
		}
	}
	val, err := e.cfg.Callbacks.GetCredential(entry.ctx, name, entry.call.Principal)
	if err != nil {
		return reverseError(seq, err.Error(), "error")
	}
	return map[string]any{"seq": seq, "ok": map[string]any{"name": name, "value": val}}
}

// handleApprovalRequest forwards a mid-call approval request and surfaces pending suspension cleanly.
func (e *Executor) handleApprovalRequest(entry pendingCall, seq int64, args map[string]any) map[string]any {
	toolName := firstNonEmpty(stringArg(args, "tool_name"), entry.call.Name)
	input := entry.call.Input
	if supplied, ok := args["input"].(map[string]any); ok {
		input = supplied
	}
	decision, err := e.cfg.Callbacks.RequestApproval(entry.ctx, contract.ApprovalRequest{
		SessionID: entry.call.SessionID,
		RunID:     entry.call.InvocationID,
		ToolName:  toolName,
		CallID:    entry.call.CallID,
		Message:   stringArg(args, "message"),
		Input:     input,
	})
	if errors.Is(err, contract.ErrSuspendPending) {
		return reverseError(seq, err.Error(), "suspend")
	}
	if err != nil {
		return reverseError(seq, err.Error(), "error")
	}
	return map[string]any{"seq": seq, "ok": map[string]any{"approved": decision.Approved, "reason": decision.Reason}}
}

// handleClientToolRequest invokes a client-hosted tool and surfaces pending suspension cleanly.
func (e *Executor) handleClientToolRequest(entry pendingCall, seq int64, args map[string]any) map[string]any {
	name := stringArg(args, "name")
	if name == "" {
		return reverseError(seq, "client_tool.request requires args.name", "error")
	}
	res, err := e.invokeClientToolCallback(entry.ctx, contract.ClientToolRequest{
		SessionID: entry.call.SessionID,
		RunID:     entry.call.InvocationID,
		CallID:    entry.call.CallID,
		Name:      name,
		Input:     mapArg(args, "input"),
	})
	if errors.Is(err, contract.ErrSuspendPending) {
		return reverseError(seq, err.Error(), "suspend")
	}
	if err != nil {
		return reverseError(seq, err.Error(), "error")
	}
	if res.IsErr {
		return reverseError(seq, res.Error, "error")
	}
	return map[string]any{"seq": seq, "ok": res.Output}
}

// handleTaskDefer enqueues a deferred background task via DeferTask.
func (e *Executor) handleTaskDefer(entry pendingCall, seq int64, args map[string]any) map[string]any {
	taskName := stringArg(args, "task")
	if taskName == "" {
		return reverseError(seq, "task.defer requires args.task", "error")
	}
	taskID, err := e.cfg.Callbacks.DeferTask(entry.ctx, contract.DeferTaskEffect{
		Task:   taskName,
		Queue:  stringArg(args, "queue"),
		Input:  mapArg(args, "input"),
		Delay:  extractDelay(args),
		RunID:  entry.call.InvocationID,
		CallID: entry.call.CallID,
	})
	if err != nil {
		return reverseError(seq, err.Error(), "error")
	}
	return map[string]any{"seq": seq, "ok": map[string]any{"task_id": taskID}}
}

// handleUIEmit validates the 64 KiB cap and forwards a UI event map to EmitUI.
func (e *Executor) handleUIEmit(ctx context.Context, seq int64, args map[string]any) map[string]any {
	event := args
	if nested, ok := args["event"].(map[string]any); ok && nested != nil {
		event = nested
	}
	return validateAndEmitUI(ctx, seq, e.cfg.Callbacks, event)
}

// parseProtocolEffects converts protocol v1 array or object effects into contract.ToolEffects.
func parseProtocolEffects(raw json.RawMessage) *contract.ToolEffects {
	trimmed := strings.TrimSpace(string(raw))
	if trimmed == "" || trimmed == "null" || trimmed == "[]" || trimmed == "{}" {
		return nil
	}
	if strings.HasPrefix(trimmed, "[") {
		return parseEffectArray(raw)
	}
	return parseEffectObject(raw)
}

// parseEffectArray decodes protocol v1 effect array items (defer_task, ui_event).
func parseEffectArray(raw json.RawMessage) *contract.ToolEffects {
	var items []map[string]any
	if err := json.Unmarshal(raw, &items); err != nil {
		return nil
	}
	out := &contract.ToolEffects{}
	for _, item := range items {
		if dt, ok := item["defer_task"].(map[string]any); ok {
			out.DeferTasks = append(out.DeferTasks, contract.DeferTaskEffect{
				Task:   stringArg(dt, "task"),
				Queue:  stringArg(dt, "queue"),
				Input:  mapArg(dt, "input"),
				Delay:  extractDelay(dt),
				RunID:  stringArg(dt, "run_id"),
				CallID: stringArg(dt, "call_id"),
			})
		}
		if ui, ok := item["ui_event"].(map[string]any); ok {
			out.UIEvents = append(out.UIEvents, ui)
		}
	}
	if len(out.DeferTasks) == 0 && len(out.UIEvents) == 0 {
		return nil
	}
	return out
}

// parseEffectObject decodes canonical object-shaped effects (tasks, ui_events).
func parseEffectObject(raw json.RawMessage) *contract.ToolEffects {
	var obj struct {
		Tasks    []contract.DeferTaskEffect `json:"tasks"`
		UIEvents []map[string]any           `json:"ui_events"`
	}
	if err := json.Unmarshal(raw, &obj); err != nil {
		return nil
	}
	if len(obj.Tasks) == 0 && len(obj.UIEvents) == 0 {
		return nil
	}
	return &contract.ToolEffects{DeferTasks: obj.Tasks, UIEvents: obj.UIEvents}
}

// parseProtocolSuspend converts a wireSuspend into contract.SuspendInfo.
func parseProtocolSuspend(s *wireSuspend, callID string) *contract.SuspendInfo {
	reason := strings.TrimSpace(s.Reason)
	if reason == "" {
		reason = "approval"
	}
	contID := strings.TrimSpace(s.ContinuationID)
	if contID == "" && callID != "" {
		contID = callID
	}
	return &contract.SuspendInfo{
		Reason:         reason,
		ContinuationID: contID,
		Message:        s.Message,
		Payload:        s.Payload,
		State:          toStateMap(s.State),
	}
}

// toStateMap preserves map suspension state and wraps non-map values under "value".
func toStateMap(state any) map[string]any {
	if state == nil {
		return nil
	}
	if m, ok := state.(map[string]any); ok {
		return m
	}
	return map[string]any{"value": state}
}

// mapHookResult translates a ToolCallResult returned by a hook unit into contract.HookResponse.
func mapHookResult(res contract.ToolCallResult, err error) (contract.HookResponse, error) {
	return mapFullHookResult(res, err)
}

// resolveSessionID locks storage calls to the active call's session ID when one is set.
func resolveSessionID(active string, args map[string]any) (string, error) {
	if sid := stringArg(args, "session_id"); sid != "" {
		// Prevent cross-session reads/writes when an active call already carries a session ID.
		if active != "" && sid != active {
			return "", fmt.Errorf("cross-session access denied: requested %q, active session is %q", sid, active)
		}
		return sid, nil
	}
	return active, nil
}

// reverseError constructs a protocol v1 error reply payload for a reverse call.
func reverseError(seq int64, message, kind string) map[string]any {
	return map[string]any{
		"seq":   seq,
		"error": map[string]any{"message": message, "kind": kind},
	}
}

// decodeAssetData decodes base64 asset bytes from data_base64, base64, or raw string data.
func decodeAssetData(args map[string]any) ([]byte, error) {
	b64 := firstNonEmpty(stringArg(args, "data_base64"), stringArg(args, "base64"))
	if b64 != "" {
		return base64.StdEncoding.DecodeString(b64)
	}
	if raw, ok := args["data"].(string); ok {
		return []byte(raw), nil
	}
	return nil, nil
}

// sandboxFilesArg converts an untyped JSON slice into []contract.SandboxFile.
func sandboxFilesArg(raw any) []contract.SandboxFile {
	items, ok := raw.([]any)
	if !ok || len(items) == 0 {
		return nil
	}
	files := make([]contract.SandboxFile, 0, len(items))
	for _, item := range items {
		m, ok := item.(map[string]any)
		if !ok {
			continue
		}
		files = append(files, contract.SandboxFile{
			Name:          stringArg(m, "name"),
			ContentBase64: stringArg(m, "content_base64"),
			MimeType:      stringArg(m, "mime_type"),
		})
	}
	return files
}

// extractDelay reads delay_ms, delay_seconds, or nanosecond delay from args.
func extractDelay(args map[string]any) time.Duration {
	if ms := intArg(args, "delay_ms"); ms > 0 {
		return time.Duration(ms) * time.Millisecond
	}
	if secs := intArg(args, "delay_seconds"); secs > 0 {
		return time.Duration(secs) * time.Second
	}
	if ns := intArg(args, "delay"); ns > 0 {
		return time.Duration(ns)
	}
	return 0
}

// stringArg safely returns a string value for key from args.
func stringArg(args map[string]any, key string) string {
	val, _ := args[key].(string)
	return val
}

// mapArg returns a map value for key or an empty map when absent.
func mapArg(args map[string]any, key string) map[string]any {
	if val, ok := args[key].(map[string]any); ok && val != nil {
		return val
	}
	return map[string]any{}
}

// intArg extracts an integer from JSON float64, int, or int64 map values.
func intArg(args map[string]any, key string) int {
	switch v := args[key].(type) {
	case float64:
		return int(v)
	case int:
		return v
	case int64:
		return int(v)
	default:
		return 0
	}
}

// stringSliceArg extracts a slice of strings from an untyped JSON array.
func stringSliceArg(raw any) []string {
	items, ok := raw.([]any)
	if !ok || len(items) == 0 {
		return nil
	}
	out := make([]string, 0, len(items))
	for _, item := range items {
		if s, ok := item.(string); ok {
			out = append(out, s)
		}
	}
	return out
}

// firstNonEmpty returns the first non-empty string argument.
func firstNonEmpty(values ...string) string {
	for _, v := range values {
		if v != "" {
			return v
		}
	}
	return ""
}
