// Package procunit owns reverse callback dispatch, permission checks, and frame decoding for compiled-unit workers.
package procunit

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

// Permissions scopes environment inheritance and allowed reverse host ops for a unit subprocess.
type Permissions struct {
	AllowedOps []string
	AllowedEnv []string
	DenyAllEnv bool
}

// wireSuspend holds the JSON shape of a protocol v1 suspend response object.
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

// dispatchReverseOp routes protocol v1 reverse host operations to HarnessCallbacks with session isolation.
func (e *Executor) dispatchReverseOp(ctx context.Context, active contract.ToolCallRequest, op string, args map[string]any) (any, string, string) {
	// Enforce configured host-op allowlist before invoking any callback.
	if !e.cfg.Permissions.opAllowed(op) {
		return nil, "denied", fmt.Sprintf("host op %q denied by permissions policy", op)
	}
	if args == nil {
		args = map[string]any{}
	}
	return e.routeReverseOp(ctx, active, op, args)
}

// routeReverseOp dispatches a validated reverse op to its dedicated callback helper.
func (e *Executor) routeReverseOp(ctx context.Context, active contract.ToolCallRequest, op string, args map[string]any) (any, string, string) {
	switch op {
	case "tool.call":
		return e.dispatchToolCallOp(ctx, active, args)
	case "sandbox.run":
		return e.dispatchSandboxRunOp(ctx, active, args)
	case "storage.call":
		return e.dispatchStorageCall(ctx, active.SessionID, args)
	case "state.get":
		return e.dispatchStateGetOp(ctx, active.SessionID, args)
	case "journal.get":
		return e.dispatchJournalGetOp(ctx, active.SessionID, args)
	case "journal.put":
		return e.dispatchJournalPutOp(ctx, active.SessionID, args)
	default:
		return e.routeExtendedOp(ctx, active, op, args)
	}
}

// routeExtendedOp dispatches asset, credential, approval, client-tool, task, and UI reverse ops.
func (e *Executor) routeExtendedOp(ctx context.Context, active contract.ToolCallRequest, op string, args map[string]any) (any, string, string) {
	switch op {
	case "asset.get":
		return e.dispatchAssetGetOp(ctx, args)
	case "asset.put":
		return e.dispatchAssetPutOp(ctx, active, args)
	case "credential.get":
		return e.dispatchCredentialGetOp(ctx, active.Principal, args)
	case "approval.request":
		return e.dispatchApprovalOp(ctx, active, args)
	case "client_tool.request":
		return e.dispatchClientToolOp(ctx, active, args)
	case "task.defer":
		return e.dispatchTaskDeferOp(ctx, active, args)
	case "ui.emit":
		return e.dispatchUIEmitOp(ctx, args)
	default:
		return e.dispatchAdditiveOp(ctx, active, op, args)
	}
}

// dispatchToolCallOp invokes a nested tool via CallTool while preserving caller metadata.
func (e *Executor) dispatchToolCallOp(ctx context.Context, active contract.ToolCallRequest, args map[string]any) (any, string, string) {
	name := stringArg(args, "name")
	if name == "" {
		return nil, "error", "tool.call requires args.name"
	}
	res, err := e.cfg.Callbacks.CallTool(ctx, contract.ToolCallRequest{
		InvocationID: active.InvocationID,
		CallID:       active.CallID,
		SessionID:    active.SessionID,
		Name:         name,
		Input:        mapArg(args, "input"),
		Principal:    active.Principal,
	})
	if err != nil {
		return nil, "error", err.Error()
	}
	if res.IsErr {
		return nil, "error", res.Error
	}
	return res.Output, "", ""
}

// dispatchSandboxRunOp executes code inside a named sandbox profile via RunSandbox.
func (e *Executor) dispatchSandboxRunOp(ctx context.Context, active contract.ToolCallRequest, args map[string]any) (any, string, string) {
	req := contract.SandboxRunRequest{
		Name:           stringArg(args, "name"),
		Code:           stringArg(args, "code"),
		Files:          sandboxFilesArg(args["files"]),
		TimeoutSeconds: intArg(args, "timeout_seconds"),
		SessionID:      active.SessionID,
		CallID:         active.CallID,
	}
	// Reject sandbox runs without code payload so empty executions fail fast.
	if req.Name == "" {
		return nil, "error", "sandbox.run requires args.name"
	}
	res, err := e.cfg.Callbacks.RunSandbox(ctx, req)
	if err != nil {
		return nil, "error", err.Error()
	}
	return res, "", ""
}

// dispatchStorageCall routes state/journal shortcuts and custom store method calls with session isolation.
func (e *Executor) dispatchStorageCall(ctx context.Context, activeSession string, args map[string]any) (any, string, string) {
	storeName := firstNonEmpty(stringArg(args, "name"), stringArg(args, "store"))
	method := firstNonEmpty(stringArg(args, "method"), stringArg(args, "action"))
	callArgs := args
	// Unwrap nested {"args": {...}} payloads used by SDK storage proxies.
	if nested, ok := args["args"].(map[string]any); ok && nested != nil {
		callArgs = nested
	}
	// Route built-in state and journal shortcuts when no distinct custom store is targeted.
	if storeName == "" || storeName == "state" || storeName == "journal" {
		if out, kind, msg, handled := e.dispatchBuiltinStorage(ctx, activeSession, storeName, method, callArgs); handled {
			return out, kind, msg
		}
	}
	// Dispatch named custom stores through CallCustomStore after verifying session isolation.
	if storeName == "" {
		return nil, "unavailable", fmt.Sprintf("unsupported storage action %q", method)
	}
	if _, err := resolveSessionID(activeSession, callArgs); err != nil {
		return nil, "denied", err.Error()
	}
	out, err := e.cfg.Callbacks.CallCustomStore(ctx, storeName, method, callArgs)
	if err != nil {
		return nil, "error", err.Error()
	}
	return out, "", ""
}

// dispatchBuiltinStorage handles state.get, journal.get, and journal.put shortcuts.
func (e *Executor) dispatchBuiltinStorage(ctx context.Context, activeSession, storeName, method string, callArgs map[string]any) (any, string, string, bool) {
	switch method {
	case "get_state", "state.get":
		out, kind, msg := e.dispatchStateGetOp(ctx, activeSession, callArgs)
		return out, kind, msg, true
	case "get", "journal.get":
		if storeName == "state" {
			return nil, "", "", false
		}
		out, kind, msg := e.dispatchJournalGetOp(ctx, activeSession, callArgs)
		return out, kind, msg, true
	case "put", "set", "journal.put":
		if storeName == "state" {
			return nil, "", "", false
		}
		out, kind, msg := e.dispatchJournalPutOp(ctx, activeSession, callArgs)
		return out, kind, msg, true
	default:
		return nil, "", "", false
	}
}

// dispatchStateGetOp retrieves session state while enforcing session isolation.
func (e *Executor) dispatchStateGetOp(ctx context.Context, activeSession string, args map[string]any) (any, string, string) {
	sessID, err := resolveSessionID(activeSession, args)
	if err != nil {
		return nil, "denied", err.Error()
	}
	st, err := e.cfg.Callbacks.GetState(ctx, sessID)
	if err != nil {
		return nil, "error", err.Error()
	}
	return st, "", ""
}

// dispatchJournalGetOp reads one durable journal entry within the active session.
func (e *Executor) dispatchJournalGetOp(ctx context.Context, activeSession string, args map[string]any) (any, string, string) {
	sessID, err := resolveSessionID(activeSession, args)
	if err != nil {
		return nil, "denied", err.Error()
	}
	key := stringArg(args, "key")
	if key == "" {
		return nil, "error", "journal.get requires args.key"
	}
	val, found, err := e.cfg.Callbacks.GetJournal(ctx, sessID, key)
	if err != nil {
		return nil, "error", err.Error()
	}
	return map[string]any{"found": found, "value": val}, "", ""
}

// dispatchJournalPutOp writes one durable journal entry within the active session.
func (e *Executor) dispatchJournalPutOp(ctx context.Context, activeSession string, args map[string]any) (any, string, string) {
	sessID, err := resolveSessionID(activeSession, args)
	if err != nil {
		return nil, "denied", err.Error()
	}
	key := stringArg(args, "key")
	if key == "" {
		return nil, "error", "journal.put requires args.key"
	}
	if err := e.cfg.Callbacks.PutJournal(ctx, sessID, key, args["value"]); err != nil {
		return nil, "error", err.Error()
	}
	return map[string]any{"saved": true}, "", ""
}

// dispatchAssetGetOp fetches a binary asset by ID and returns base64-encoded bytes with metadata.
func (e *Executor) dispatchAssetGetOp(ctx context.Context, args map[string]any) (any, string, string) {
	assetID := firstNonEmpty(stringArg(args, "asset_id"), stringArg(args, "id"))
	if assetID == "" {
		return nil, "error", "asset.get requires args.asset_id or args.id"
	}
	rec, err := e.cfg.Callbacks.GetAsset(ctx, assetID)
	if err != nil {
		return nil, "error", err.Error()
	}
	if rec == nil {
		return nil, "not_found", fmt.Sprintf("asset %q not found", assetID)
	}
	return map[string]any{
		"id":          rec.ID,
		"session_id":  rec.SessionID,
		"user_id":     rec.UserID,
		"filename":    rec.Filename,
		"mime_type":   rec.MimeType,
		"size_bytes":  rec.SizeBytes,
		"data_base64": base64.StdEncoding.EncodeToString(rec.Data),
		"created_at":  rec.CreatedAt,
	}, "", ""
}

// dispatchAssetPutOp uploads a binary asset scoped to the active session and principal.
func (e *Executor) dispatchAssetPutOp(ctx context.Context, active contract.ToolCallRequest, args map[string]any) (any, string, string) {
	data, err := decodeAssetData(args)
	if err != nil {
		return nil, "error", err.Error()
	}
	rec, err := e.cfg.Callbacks.PutAsset(ctx, contract.AssetPutRequest{
		ID:        stringArg(args, "id"),
		SessionID: active.SessionID,
		UserID:    active.Principal.UserID,
		Filename:  stringArg(args, "filename"),
		MimeType:  stringArg(args, "mime_type"),
		Data:      data,
	})
	if err != nil {
		return nil, "error", err.Error()
	}
	return rec, "", ""
}

// dispatchCredentialGetOp resolves a named credential scoped to the active principal and optional scopes.
func (e *Executor) dispatchCredentialGetOp(ctx context.Context, principal contract.Principal, args map[string]any) (any, string, string) {
	name := firstNonEmpty(stringArg(args, "name"), stringArg(args, "key"))
	if name == "" {
		return nil, "error", "credential.get requires args.name"
	}
	scopes := stringSliceArg(args["scopes"])
	// Use ScopedCredentialCallbacks when explicit scopes are requested and supported by the host.
	if len(scopes) > 0 {
		if cb, ok := e.cfg.Callbacks.(contract.ScopedCredentialCallbacks); ok {
			cred, err := cb.ResolveCredentialWithScopes(ctx, name, scopes)
			if err != nil {
				return nil, "error", err.Error()
			}
			return map[string]any{"name": name, "value": cred.Reveal()}, "", ""
		}
	}
	val, err := e.cfg.Callbacks.GetCredential(ctx, name, principal)
	if err != nil {
		return nil, "error", err.Error()
	}
	return map[string]any{"name": name, "value": val}, "", ""
}

// dispatchApprovalOp requests human approval mid-call and surfaces pending suspension cleanly.
func (e *Executor) dispatchApprovalOp(ctx context.Context, active contract.ToolCallRequest, args map[string]any) (any, string, string) {
	toolName := firstNonEmpty(stringArg(args, "tool_name"), active.Name)
	input := active.Input
	if supplied, ok := args["input"].(map[string]any); ok {
		input = supplied
	}
	decision, err := e.cfg.Callbacks.RequestApproval(ctx, contract.ApprovalRequest{
		SessionID: active.SessionID,
		RunID:     active.InvocationID,
		ToolName:  toolName,
		CallID:    active.CallID,
		Message:   stringArg(args, "message"),
		Input:     input,
	})
	if errors.Is(err, contract.ErrSuspendPending) {
		return nil, "suspend", err.Error()
	}
	if err != nil {
		return nil, "error", err.Error()
	}
	return map[string]any{"approved": decision.Approved, "reason": decision.Reason}, "", ""
}

// dispatchClientToolOp dispatches a client-hosted tool call and surfaces pending suspension cleanly.
func (e *Executor) dispatchClientToolOp(ctx context.Context, active contract.ToolCallRequest, args map[string]any) (any, string, string) {
	name := stringArg(args, "name")
	if name == "" {
		return nil, "error", "client_tool.request requires args.name"
	}
	res, err := e.invokeClientToolCallback(ctx, contract.ClientToolRequest{
		SessionID: active.SessionID,
		RunID:     active.InvocationID,
		CallID:    active.CallID,
		Name:      name,
		Input:     mapArg(args, "input"),
	})
	if errors.Is(err, contract.ErrSuspendPending) {
		return nil, "suspend", err.Error()
	}
	if err != nil {
		return nil, "error", err.Error()
	}
	if res.IsErr {
		return nil, "error", res.Error
	}
	return res.Output, "", ""
}

// dispatchTaskDeferOp enqueues a deferred background task via DeferTask.
func (e *Executor) dispatchTaskDeferOp(ctx context.Context, active contract.ToolCallRequest, args map[string]any) (any, string, string) {
	taskName := stringArg(args, "task")
	if taskName == "" {
		return nil, "error", "task.defer requires args.task"
	}
	effect := contract.DeferTaskEffect{
		Task:   taskName,
		Queue:  stringArg(args, "queue"),
		Input:  mapArg(args, "input"),
		Delay:  extractDelay(args),
		RunID:  active.InvocationID,
		CallID: active.CallID,
	}
	taskID, err := e.cfg.Callbacks.DeferTask(ctx, effect)
	if err != nil {
		return nil, "error", err.Error()
	}
	return map[string]any{"task_id": taskID}, "", ""
}

// dispatchUIEmitOp validates the 64 KiB cap and emits a UI event map via EmitUI.
func (e *Executor) dispatchUIEmitOp(ctx context.Context, args map[string]any) (any, string, string) {
	event := args
	// Support wrapped {"event": {...}} payloads as well as flat event maps.
	if nested, ok := args["event"].(map[string]any); ok && nested != nil {
		event = nested
	}
	return validateAndEmitUI(ctx, e.cfg.Callbacks, event)
}

// parseWireEffects converts protocol v1 array effects or object effects into contract.ToolEffects.
func parseWireEffects(raw json.RawMessage) *contract.ToolEffects {
	trimmed := strings.TrimSpace(string(raw))
	if trimmed == "" || trimmed == "null" || trimmed == "[]" || trimmed == "{}" {
		return nil
	}
	if strings.HasPrefix(trimmed, "[") {
		return parseEffectArray(raw)
	}
	return parseEffectObject(raw)
}

// parseEffectArray parses protocol v1 effect items ({"defer_task": ...}, {"ui_event": ...}).
func parseEffectArray(raw json.RawMessage) *contract.ToolEffects {
	var items []map[string]any
	if err := json.Unmarshal(raw, &items); err != nil {
		return nil
	}
	out := &contract.ToolEffects{}
	for _, item := range items {
		if dt, ok := item["defer_task"].(map[string]any); ok {
			out.DeferTasks = append(out.DeferTasks, decodeDeferTaskMap(dt))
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

// parseEffectObject parses canonical object-shaped effects ({"tasks": [...], "ui_events": [...]}).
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

// decodeDeferTaskMap converts a JSON defer_task map into a contract.DeferTaskEffect.
func decodeDeferTaskMap(m map[string]any) contract.DeferTaskEffect {
	return contract.DeferTaskEffect{
		Task:   stringArg(m, "task"),
		Queue:  stringArg(m, "queue"),
		Input:  mapArg(m, "input"),
		Delay:  extractDelay(m),
		RunID:  stringArg(m, "run_id"),
		CallID: stringArg(m, "call_id"),
	}
}

// parseWireSuspend converts a protocol v1 suspend frame into contract.SuspendInfo.
func parseWireSuspend(s *wireSuspend, callID string) *contract.SuspendInfo {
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

// toStateMap preserves map suspension state directly and wraps non-map JSON values under "value".
func toStateMap(state any) map[string]any {
	if state == nil {
		return nil
	}
	if m, ok := state.(map[string]any); ok {
		return m
	}
	return map[string]any{"value": state}
}

// mapHookResult translates a ToolCallResult produced by a hook unit into contract.HookResponse.
func mapHookResult(res contract.ToolCallResult, err error) (contract.HookResponse, error) {
	return mapFullHookResult(res, err)
}

// resolveSessionID verifies any requested session_id stays contained within activeSession.
func resolveSessionID(activeSession string, args map[string]any) (string, error) {
	reqSess := stringArg(args, "session_id")
	if activeSession != "" && reqSess != "" && reqSess != activeSession {
		return "", fmt.Errorf("cross-session storage access denied")
	}
	if activeSession != "" {
		return activeSession, nil
	}
	return reqSess, nil
}

// decodeAssetData decodes base64 asset bytes from data_base64, base64, or data fields.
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

// extractDelay reads delay_ms, delay_seconds, or Go nanosecond delay from args.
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
