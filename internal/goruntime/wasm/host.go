// Package wasm owns the pure-Go wazero WebAssembly executor for Fused tools.
package wasm

import (
	"context"
	"encoding/base64"
	"encoding/json"
	"errors"
	"fmt"
	"math"
	"strings"
	"time"

	"github.com/tetratelabs/wazero"
	"github.com/tetratelabs/wazero/api"
	"harnest.dev/harnest/internal/goruntime/contract"
)

const (
	// hostModuleName is the WASM import module name exposing Fused reverse-call host functions.
	hostModuleName = "harnest"
	// hostErrInvalidMemory indicates an invalid memory instance or out-of-bounds pointer/length.
	hostErrInvalidMemory int32 = -1
	// hostErrBufferTooSmall indicates the response JSON exceeded the guest-provided resp_cap.
	hostErrBufferTooSmall int32 = -2
)

type callContextKey struct{}

type callContextValue struct {
	call       contract.ToolCallRequest
	callbacks  contract.HarnessCallbacks
	allowedOps []string
}

type hostCallEnvelope struct {
	Op   string         `json:"op"`
	Args map[string]any `json:"args"`
	Call *struct {
		Op   string         `json:"op"`
		Args map[string]any `json:"args"`
	} `json:"call,omitempty"`
}

type hostCallReply struct {
	OK    any            `json:"ok,omitempty"`
	Error *hostCallError `json:"error,omitempty"`
}

type hostCallError struct {
	Message string `json:"message"`
	Kind    string `json:"kind"`
}

// withCallContext attaches the active tool call metadata, harness callbacks, and op allowlist to ctx.
func withCallContext(ctx context.Context, call contract.ToolCallRequest, callbacks contract.HarnessCallbacks, allowedOps ...string) context.Context {
	return context.WithValue(ctx, callContextKey{}, callContextValue{
		call:       call,
		callbacks:  callbacks,
		allowedOps: allowedOps,
	})
}

// isHostOpAllowed checks whether op is permitted under the optional AllowedOps allowlist.
func isHostOpAllowed(allowedOps []string, op string) bool {
	if len(allowedOps) == 0 {
		return true
	}
	for _, allowed := range allowedOps {
		trimmed := strings.TrimSpace(allowed)
		if trimmed == "*" || trimmed == op {
			return true
		}
	}
	return false
}

// instantiateHostModule registers the "harnest" host module and its host_call export on rt.
func instantiateHostModule(ctx context.Context, rt wazero.Runtime) error {
	_, err := rt.NewHostModuleBuilder(hostModuleName).
		NewFunctionBuilder().
		WithFunc(hostCallFunc).
		Export("host_call").
		Instantiate(ctx)
	return err
}

// hostCallFunc reads a JSON reverse-call request from guest linear memory, dispatches it, and writes the JSON reply.
func hostCallFunc(ctx context.Context, m api.Module, reqPtr, reqLen, respPtr, respCap uint32) int32 {
	mem := m.Memory()
	// Abort immediately when the guest module exports no linear memory.
	if mem == nil {
		return hostErrInvalidMemory
	}
	reqBytes, ok := mem.Read(reqPtr, reqLen)
	// Reject out-of-bounds guest request pointers before parsing.
	if !ok {
		return hostErrInvalidMemory
	}
	reply := handleHostCall(ctx, reqBytes)
	return writeHostReply(mem, respPtr, respCap, reply)
}

// handleHostCall decodes the reverse-call JSON payload and routes it to HarnessCallbacks.
func handleHostCall(ctx context.Context, reqBytes []byte) hostCallReply {
	env, err := parseHostEnvelope(reqBytes)
	// Surface malformed JSON or missing op as a structured error reply inside guest memory.
	if err != nil {
		return hostErrorReply(err.Error(), "error")
	}
	val, hasCtx := ctx.Value(callContextKey{}).(callContextValue)
	// Reject calls when the executor did not bind HarnessCallbacks for this invocation.
	if !hasCtx || val.callbacks == nil {
		return hostErrorReply("harness callbacks unavailable", "unavailable")
	}
	return dispatchHostCall(ctx, val, env.Op, env.Args)
}

// parseHostEnvelope parses either a flat {op, args} request or a wrapped {call: {op, args}} frame.
func parseHostEnvelope(raw []byte) (hostCallEnvelope, error) {
	var env hostCallEnvelope
	// Decode the JSON payload into our envelope structure.
	if err := json.Unmarshal(raw, &env); err != nil {
		return hostCallEnvelope{}, fmt.Errorf("invalid host_call JSON: %w", err)
	}
	// Support protocol-shaped {"call": {"op": ..., "args": ...}} wrappers as well as flat payloads.
	if env.Call != nil && env.Op == "" {
		env.Op = env.Call.Op
		env.Args = env.Call.Args
	}
	// Require a non-empty op name for routing.
	if env.Op == "" {
		return hostCallEnvelope{}, fmt.Errorf("host_call requires non-empty op")
	}
	return env, nil
}

// dispatchHostCall routes supported reverse operations to contract.HarnessCallbacks.
func dispatchHostCall(ctx context.Context, callCtx callContextValue, op string, args map[string]any) hostCallReply {
	// Reject host calls denied by the configured AllowedOps policy.
	if !isHostOpAllowed(callCtx.allowedOps, op) {
		return hostErrorReply(fmt.Sprintf("host op %q denied by permissions policy", op), "denied")
	}
	if args == nil {
		args = map[string]any{}
	}
	return routeHostOp(ctx, callCtx, op, args)
}

// routeHostOp dispatches core tool, storage, state, journal, and sandbox ops.
func routeHostOp(ctx context.Context, callCtx callContextValue, op string, args map[string]any) hostCallReply {
	switch op {
	case "tool.call":
		return dispatchToolCall(ctx, callCtx, args)
	case "sandbox.run":
		return dispatchSandboxRun(ctx, callCtx, args)
	case "storage.call":
		return dispatchStorageCall(ctx, callCtx, args)
	case "state.get":
		return dispatchStateGet(ctx, callCtx, args)
	case "journal.get":
		return dispatchJournalGet(ctx, callCtx, args)
	case "journal.put":
		return dispatchJournalPut(ctx, callCtx, args)
	default:
		return routeExtendedHostOp(ctx, callCtx, op, args)
	}
}

// routeExtendedHostOp dispatches approval, client-tool, asset, credential, task, and UI ops.
func routeExtendedHostOp(ctx context.Context, callCtx callContextValue, op string, args map[string]any) hostCallReply {
	switch op {
	case "approval.request":
		return dispatchApprovalRequest(ctx, callCtx, args)
	case "client_tool.request":
		return dispatchClientToolRequest(ctx, callCtx, args)
	case "asset.get":
		return dispatchAssetGet(ctx, callCtx, args)
	case "asset.put":
		return dispatchAssetPut(ctx, callCtx, args)
	case "credential.get":
		return dispatchCredentialGet(ctx, callCtx, args)
	case "task.defer":
		return dispatchTaskDefer(ctx, callCtx, args)
	case "ui.emit":
		return dispatchUIEmit(ctx, callCtx, args)
	default:
		return dispatchAdditiveHostOp(ctx, callCtx, op, args)
	}
}

// dispatchSandboxRun executes code inside a named sandbox profile via RunSandbox.
func dispatchSandboxRun(ctx context.Context, callCtx callContextValue, args map[string]any) hostCallReply {
	name, _ := args["name"].(string)
	if name == "" {
		return hostErrorReply("sandbox.run requires args.name", "error")
	}
	code, _ := args["code"].(string)
	res, err := callCtx.callbacks.RunSandbox(ctx, contract.SandboxRunRequest{
		Name:           name,
		Code:           code,
		Files:          parseSandboxFiles(args["files"]),
		TimeoutSeconds: intArg(args, "timeout_seconds"),
		SessionID:      callCtx.call.SessionID,
		CallID:         callCtx.call.CallID,
	})
	if err != nil {
		return hostErrorReply(err.Error(), "error")
	}
	return hostCallReply{OK: res}
}

// dispatchStorageCall routes built-in state/journal shortcuts and custom store calls.
func dispatchStorageCall(ctx context.Context, callCtx callContextValue, args map[string]any) hostCallReply {
	storeName := firstString(args, "name", "store")
	method := firstString(args, "method", "action")
	callArgs := args
	if nested, ok := args["args"].(map[string]any); ok && nested != nil {
		callArgs = nested
	}
	if _, err := resolveSessionID(callCtx.call.SessionID, callArgs); err != nil {
		return hostErrorReply(err.Error(), "forbidden")
	}
	if storeName == "" || storeName == "state" || storeName == "journal" {
		if reply, handled := dispatchBuiltinStorage(ctx, callCtx, storeName, method, callArgs); handled {
			return reply
		}
	}
	if storeName == "" {
		return hostErrorReply(fmt.Sprintf("unsupported storage method %q", method), "not_found")
	}
	out, err := callCtx.callbacks.CallCustomStore(ctx, storeName, method, callArgs)
	if err != nil {
		return hostErrorReply(err.Error(), "error")
	}
	return hostCallReply{OK: out}
}

// dispatchBuiltinStorage handles state.get, journal.get, and journal.put shortcuts.
func dispatchBuiltinStorage(ctx context.Context, callCtx callContextValue, storeName, method string, callArgs map[string]any) (hostCallReply, bool) {
	switch method {
	case "get_state", "state.get":
		return dispatchStateGet(ctx, callCtx, callArgs), true
	case "get", "journal.get":
		if storeName == "state" {
			return hostCallReply{}, false
		}
		return dispatchJournalGet(ctx, callCtx, callArgs), true
	case "put", "set", "journal.put":
		if storeName == "state" {
			return hostCallReply{}, false
		}
		return dispatchJournalPut(ctx, callCtx, callArgs), true
	default:
		return hostCallReply{}, false
	}
}

// dispatchApprovalRequest forwards mid-call approval requests and surfaces pending suspensions.
func dispatchApprovalRequest(ctx context.Context, callCtx callContextValue, args map[string]any) hostCallReply {
	toolName := firstString(args, "tool_name")
	if toolName == "" {
		toolName = callCtx.call.Name
	}
	input := callCtx.call.Input
	if supplied, ok := args["input"].(map[string]any); ok {
		input = supplied
	}
	msg, _ := args["message"].(string)
	decision, err := callCtx.callbacks.RequestApproval(ctx, contract.ApprovalRequest{
		SessionID: callCtx.call.SessionID,
		RunID:     callCtx.call.InvocationID,
		ToolName:  toolName,
		CallID:    callCtx.call.CallID,
		Message:   msg,
		Input:     input,
	})
	if errors.Is(err, contract.ErrSuspendPending) {
		return hostErrorReply(err.Error(), "suspend")
	}
	if err != nil {
		return hostErrorReply(err.Error(), "error")
	}
	return hostCallReply{OK: map[string]any{"approved": decision.Approved, "reason": decision.Reason}}
}

// dispatchClientToolRequest dispatches client-hosted tool calls and surfaces pending suspensions.
func dispatchClientToolRequest(ctx context.Context, callCtx callContextValue, args map[string]any) hostCallReply {
	name, _ := args["name"].(string)
	if name == "" {
		return hostErrorReply("client_tool.request requires args.name", "error")
	}
	input, _ := args["input"].(map[string]any)
	if input == nil {
		input = map[string]any{}
	}
	res, err := invokeClientToolHostCallback(ctx, callCtx.callbacks, contract.ClientToolRequest{
		SessionID: callCtx.call.SessionID,
		RunID:     callCtx.call.InvocationID,
		CallID:    callCtx.call.CallID,
		Name:      name,
		Input:     input,
	})
	if errors.Is(err, contract.ErrSuspendPending) {
		return hostErrorReply(err.Error(), "suspend")
	}
	if err != nil {
		return hostErrorReply(err.Error(), "error")
	}
	if res.IsErr {
		return hostErrorReply(res.Error, "error")
	}
	return hostCallReply{OK: res.Output}
}

// dispatchAssetGet retrieves a binary asset by ID and returns base64 bytes with metadata.
func dispatchAssetGet(ctx context.Context, callCtx callContextValue, args map[string]any) hostCallReply {
	assetID := firstString(args, "asset_id", "id")
	if assetID == "" {
		return hostErrorReply("asset.get requires args.asset_id or args.id", "error")
	}
	rec, err := callCtx.callbacks.GetAsset(ctx, assetID)
	if err != nil {
		return hostErrorReply(err.Error(), "error")
	}
	if rec == nil {
		return hostErrorReply(fmt.Sprintf("asset %q not found", assetID), "not_found")
	}
	return hostCallReply{OK: map[string]any{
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

// dispatchAssetPut uploads a binary asset scoped to the active session and principal.
func dispatchAssetPut(ctx context.Context, callCtx callContextValue, args map[string]any) hostCallReply {
	data, err := decodeAssetData(args)
	if err != nil {
		return hostErrorReply(err.Error(), "error")
	}
	rec, err := callCtx.callbacks.PutAsset(ctx, contract.AssetPutRequest{
		ID:        firstString(args, "id"),
		SessionID: callCtx.call.SessionID,
		UserID:    callCtx.call.Principal.UserID,
		Filename:  firstString(args, "filename"),
		MimeType:  firstString(args, "mime_type"),
		Data:      data,
	})
	if err != nil {
		return hostErrorReply(err.Error(), "error")
	}
	return hostCallReply{OK: rec}
}

// dispatchCredentialGet fetches a named credential scoped to the active principal.
func dispatchCredentialGet(ctx context.Context, callCtx callContextValue, args map[string]any) hostCallReply {
	name := firstString(args, "name", "key")
	if name == "" {
		return hostErrorReply("credential.get requires args.name", "error")
	}
	val, err := callCtx.callbacks.GetCredential(ctx, name, callCtx.call.Principal)
	if err != nil {
		return hostErrorReply(err.Error(), "error")
	}
	return hostCallReply{OK: map[string]any{"name": name, "value": val}}
}

// dispatchTaskDefer enqueues a deferred background task via DeferTask.
func dispatchTaskDefer(ctx context.Context, callCtx callContextValue, args map[string]any) hostCallReply {
	taskName, _ := args["task"].(string)
	if taskName == "" {
		return hostErrorReply("task.defer requires args.task", "error")
	}
	input, _ := args["input"].(map[string]any)
	if input == nil {
		input = map[string]any{}
	}
	taskID, err := callCtx.callbacks.DeferTask(ctx, contract.DeferTaskEffect{
		Task:   taskName,
		Queue:  firstString(args, "queue"),
		Input:  input,
		Delay:  extractDelay(args),
		RunID:  callCtx.call.InvocationID,
		CallID: callCtx.call.CallID,
	})
	if err != nil {
		return hostErrorReply(err.Error(), "error")
	}
	return hostCallReply{OK: map[string]any{"task_id": taskID}}
}

// dispatchUIEmit validates the 64 KiB cap and delivers a UI event map to EmitUI.
func dispatchUIEmit(ctx context.Context, callCtx callContextValue, args map[string]any) hostCallReply {
	event := args
	if nested, ok := args["event"].(map[string]any); ok && nested != nil {
		event = nested
	}
	// Reject unserializable or oversized UI event payloads before calling EmitUI.
	if err := contract.ValidateUIEventSize(event); err != nil {
		return hostErrorReply(err.Error(), "error")
	}
	if err := callCtx.callbacks.EmitUI(ctx, event); err != nil {
		return hostErrorReply(err.Error(), "error")
	}
	return hostCallReply{OK: map[string]any{"emitted": true}}
}

// decodeAssetData decodes base64 asset bytes from data_base64, base64, or raw string data.
func decodeAssetData(args map[string]any) ([]byte, error) {
	if b64 := firstString(args, "data_base64", "base64"); b64 != "" {
		return base64.StdEncoding.DecodeString(b64)
	}
	if raw, ok := args["data"].(string); ok {
		return []byte(raw), nil
	}
	return nil, nil
}

// parseSandboxFiles converts an untyped JSON slice into []contract.SandboxFile.
func parseSandboxFiles(raw any) []contract.SandboxFile {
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
			Name:          firstString(m, "name"),
			ContentBase64: firstString(m, "content_base64"),
			MimeType:      firstString(m, "mime_type"),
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

// firstString returns the first non-empty string value found under keys in args.
func firstString(args map[string]any, keys ...string) string {
	for _, key := range keys {
		if val, ok := args[key].(string); ok && val != "" {
			return val
		}
	}
	return ""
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

// dispatchToolCall invokes another tool via HarnessCallbacks.CallTool.
func dispatchToolCall(ctx context.Context, callCtx callContextValue, args map[string]any) hostCallReply {
	name, _ := args["name"].(string)
	// Require a target tool name so CallTool receives a valid identifier.
	if name == "" {
		return hostErrorReply("tool.call requires args.name", "error")
	}
	input, _ := args["input"].(map[string]any)
	// Normalize omitted input objects to an empty map.
	if input == nil {
		input = map[string]any{}
	}
	res, err := callCtx.callbacks.CallTool(ctx, contract.ToolCallRequest{
		InvocationID: callCtx.call.InvocationID,
		CallID:       callCtx.call.CallID,
		SessionID:    callCtx.call.SessionID,
		Name:         name,
		Input:        input,
		Principal:    callCtx.call.Principal,
	})
	// Propagate host execution errors cleanly as structured replies.
	if err != nil {
		return hostErrorReply(err.Error(), "error")
	}
	// Convert tool-level IsErr results into host error replies so guests can branch on them.
	if res.IsErr {
		return hostErrorReply(res.Error, "error")
	}
	return hostCallReply{OK: res.Output}
}

// dispatchStateGet fetches session state for the active session ID.
func dispatchStateGet(ctx context.Context, callCtx callContextValue, args map[string]any) hostCallReply {
	sessionID, err := resolveSessionID(callCtx.call.SessionID, args)
	// Reject cross-session overrides so guests cannot read another user's state.
	if err != nil {
		return hostErrorReply(err.Error(), "forbidden")
	}
	state, err := callCtx.callbacks.GetState(ctx, sessionID)
	// Return error reply if state lookup fails.
	if err != nil {
		return hostErrorReply(err.Error(), "error")
	}
	return hostCallReply{OK: state}
}

// dispatchJournalGet fetches one durable journal entry by key within the active session.
func dispatchJournalGet(ctx context.Context, callCtx callContextValue, args map[string]any) hostCallReply {
	sessionID, err := resolveSessionID(callCtx.call.SessionID, args)
	// Reject cross-session overrides so guests cannot read another session's journal.
	if err != nil {
		return hostErrorReply(err.Error(), "forbidden")
	}
	key, _ := args["key"].(string)
	// Require a journal key before querying the store.
	if key == "" {
		return hostErrorReply("journal.get requires args.key", "error")
	}
	val, found, err := callCtx.callbacks.GetJournal(ctx, sessionID, key)
	// Return error reply if journal lookup fails.
	if err != nil {
		return hostErrorReply(err.Error(), "error")
	}
	return hostCallReply{OK: map[string]any{"found": found, "value": val}}
}

// dispatchJournalPut persists one durable journal entry by key within the active session.
func dispatchJournalPut(ctx context.Context, callCtx callContextValue, args map[string]any) hostCallReply {
	sessionID, err := resolveSessionID(callCtx.call.SessionID, args)
	// Reject cross-session overrides so guests cannot mutate another session's journal.
	if err != nil {
		return hostErrorReply(err.Error(), "forbidden")
	}
	key, _ := args["key"].(string)
	// Require a journal key before mutating durable storage.
	if key == "" {
		return hostErrorReply("journal.put requires args.key", "error")
	}
	if err := callCtx.callbacks.PutJournal(ctx, sessionID, key, args["value"]); err != nil {
		return hostErrorReply(err.Error(), "error")
	}
	return hostCallReply{OK: map[string]any{"saved": true}}
}

// resolveSessionID locks storage calls to the active call's session when one is set.
func resolveSessionID(active string, args map[string]any) (string, error) {
	if sid, ok := args["session_id"].(string); ok && sid != "" {
		// Prevent cross-session reads/writes when an active call already carries a session ID.
		if active != "" && sid != active {
			return "", fmt.Errorf("cross-session access denied: requested %q, active session is %q", sid, active)
		}
		return sid, nil
	}
	return active, nil
}

// writeHostReply serializes the reply JSON and copies it into guest linear memory within respCap.
func writeHostReply(mem api.Memory, respPtr, respCap uint32, reply hostCallReply) int32 {
	encoded, err := json.Marshal(reply)
	// Fallback to a static error payload if marshaling a dynamic OK value fails.
	if err != nil {
		encoded = []byte(`{"error":{"message":"marshal host reply failed","kind":"error"}}`)
	}
	// Report required length as a negative value when the reply exceeds respCap so guests can resize.
	if uint32(len(encoded)) > respCap {
		// Guard against int32 overflow; valid JSON replies are >= 2 bytes so -len never collides with -1.
		if len(encoded) > math.MaxInt32 {
			return hostErrBufferTooSmall
		}
		return -int32(len(encoded))
	}
	// Verify the target range is writable inside guest linear memory.
	if !mem.Write(respPtr, encoded) {
		return hostErrInvalidMemory
	}
	return int32(len(encoded))
}

// hostErrorReply builds a JSON error reply envelope.
func hostErrorReply(message, kind string) hostCallReply {
	return hostCallReply{Error: &hostCallError{Message: message, Kind: kind}}
}
