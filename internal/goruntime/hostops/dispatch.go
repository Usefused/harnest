// Package hostops unifies reverse host-operation callback dispatch, permission checks, and protocol wire helpers across Fused unit runtimes.
package hostops

import (
	"context"
	"encoding/base64"
	"errors"
	"fmt"

	"harnest.dev/harnest/internal/goruntime/assets"
	"harnest.dev/harnest/internal/goruntime/contract"
	"harnest.dev/harnest/internal/goruntime/sandbox"
)

// Dispatch routes a reverse host operation to contract.HarnessCallbacks with allowlist and session-isolation enforcement.
func Dispatch(
	ctx context.Context,
	cb contract.HarnessCallbacks,
	active contract.ToolCallRequest,
	allowedOps []string,
	op string,
	args map[string]any,
) (any, string, string) {
	// Fail cleanly when the host executor has no configured runtime callbacks.
	if cb == nil {
		return nil, "unavailable", "harness callbacks unavailable"
	}
	// Enforce any configured host-operation allowlist before invoking callbacks.
	if !OpAllowed(allowedOps, op) {
		return nil, "denied", fmt.Sprintf("host op %q denied by permissions policy", op)
	}
	// Normalize nil argument maps so downstream handlers can read keys safely.
	if args == nil {
		args = map[string]any{}
	}
	// Units in another process call back without the context of their run.
	return routeCoreOp(contract.WithRunUser(ctx, active.Principal.UserID), cb, active, op, args)
}

// routeCoreOp dispatches tool, sandbox, storage, public state read, and journal reverse operations.
func routeCoreOp(
	ctx context.Context,
	cb contract.HarnessCallbacks,
	active contract.ToolCallRequest,
	op string,
	args map[string]any,
) (any, string, string) {
	// Route core host operations directly to their typed HarnessCallbacks methods.
	switch op {
	case "task.run":
		// Run a previously bound task without accepting any replacement arguments.
		return dispatchTaskRun(ctx, cb, active, args)
	case "tool.call":
		return dispatchToolCallOp(ctx, cb, active, args)
	case "sandbox.run":
		return dispatchSandboxRunOp(ctx, cb, active, args)
	case "storage.call":
		return dispatchStorageCall(ctx, cb, active.SessionID, args)
	case "state.get":
		return dispatchStateGetOp(ctx, cb, active.SessionID, args)
	case "journal.get":
		return dispatchJournalGetOp(ctx, cb, active.SessionID, args)
	case "journal.put":
		return dispatchJournalPutOp(ctx, cb, active.SessionID, args)
	default:
		return routeExtendedOp(ctx, cb, active, op, args)
	}
}

// routeExtendedOp dispatches asset, credential, approval, client-tool, task, UI, and additive companion operations.
func routeExtendedOp(
	ctx context.Context,
	cb contract.HarnessCallbacks,
	active contract.ToolCallRequest,
	op string,
	args map[string]any,
) (any, string, string) {
	// Route standard non-storage host operations before checking optional companion interfaces.
	switch op {
	case "asset.get":
		// Tool-supplied IDs must be checked against the actual invocation.
		return dispatchAssetGetOp(ctx, cb, active, args)
	case "asset.put":
		return dispatchAssetPutOp(ctx, cb, active, args)
	case "credential.get":
		return dispatchCredentialGetOp(ctx, cb, active.Principal, args)
	case "approval.request":
		return dispatchApprovalOp(ctx, cb, active, args)
	case "client_tool.request":
		return dispatchClientToolOp(ctx, cb, active, args)
	case "task.create":
		// Only application workers can bind task references to their own session.
		return dispatchTaskCreate(ctx, cb, active, args)
	case "cron.create":
		// Only the host may assign the owner and authorize the declared target.
		return dispatchCronCreate(ctx, cb, active, args)
	case "task.defer":
		return dispatchTaskDeferOp(ctx, cb, active, args)
	case "ui.emit":
		return dispatchUIEmitOp(ctx, cb, args)
	default:
		return dispatchAdditiveOp(ctx, cb, active, op, args)
	}
}

// dispatchTaskRun admits only a single opaque task ID on the current invocation.
func dispatchTaskRun(ctx context.Context, cb contract.HarnessCallbacks, active contract.ToolCallRequest, args map[string]any) (any, string, string) {
	runner, ok := cb.(interface {
		RunTask(context.Context, contract.ToolCallRequest, string) (any, error)
	})
	// Do not fall back to task.defer, which has separate execution semantics.
	if !ok {
		return nil, "unavailable", "task.run unavailable"
	}
	id, _ := args["task_id"].(string)
	// New fields cannot override a bound payload or an owner.
	if id == "" || len(args) != 1 {
		return nil, "error", "task.run requires only task_id"
	}
	output, err := runner.RunTask(ctx, active, id)
	// Never return partial handler results on failure.
	if err != nil {
		return nil, "error", err.Error()
	}
	return map[string]any{"output": output}, "", ""
}

// dispatchTaskCreate allows a host to support reusable tasks separately from immediate deferral.
func dispatchTaskCreate(ctx context.Context, cb contract.HarnessCallbacks, active contract.ToolCallRequest, args map[string]any) (any, string, string) {
	creator, ok := cb.(interface {
		CreateTask(context.Context, contract.ToolCallRequest, map[string]any) (any, error)
	})
	// Older hosts cannot safely emulate a definition by immediately enqueueing it.
	if !ok {
		return nil, "unavailable", "task creation unavailable"
	}
	task, err := creator.CreateTask(ctx, active, args)
	// A rejected registration must never return a usable handle.
	if err != nil {
		return nil, "error", err.Error()
	}
	return task, "", ""
}

// dispatchCronCreate keeps cron support optional for third-party callback implementations.
func dispatchCronCreate(ctx context.Context, cb contract.HarnessCallbacks, active contract.ToolCallRequest, args map[string]any) (any, string, string) {
	creator, ok := cb.(interface {
		CreateCron(context.Context, contract.ToolCallRequest, map[string]any) (any, error)
	})
	// A host without a scheduler cannot accept work for later.
	if !ok {
		return nil, "unavailable", "cron creation unavailable"
	}
	out, err := creator.CreateCron(ctx, active, args)
	// Report a rejected or unsaved job as an operation failure.
	if err != nil {
		return nil, "error", err.Error()
	}
	return out, "", ""
}

// dispatchToolCallOp invokes a nested tool via CallTool while propagating caller correlation and principal metadata.
func dispatchToolCallOp(
	ctx context.Context,
	cb contract.HarnessCallbacks,
	active contract.ToolCallRequest,
	args map[string]any,
) (any, string, string) {
	name := StringArg(args, "name")
	// Require a target tool name so CallTool receives a valid identifier.
	if name == "" {
		return nil, "error", "tool.call requires args.name"
	}
	res, err := cb.CallTool(ctx, contract.ToolCallRequest{
		InvocationID: active.InvocationID,
		CallID:       active.CallID,
		SessionID:    active.SessionID,
		Name:         name,
		Input:        MapArg(args, "input"),
		Principal:    active.Principal,
	})
	// Propagate host transport or runtime failures as structured errors.
	if err != nil {
		return nil, "error", err.Error()
	}
	// Surface tool-level IsErr failures so guests can branch on nested tool errors.
	if res.IsErr {
		return nil, "error", res.Error
	}
	return res.Output, "", ""
}

// dispatchSandboxRunOp executes code inside a named sandbox profile via RunSandbox.
func dispatchSandboxRunOp(
	ctx context.Context,
	cb contract.HarnessCallbacks,
	active contract.ToolCallRequest,
	args map[string]any,
) (any, string, string) {
	name := StringArg(args, "name")
	// Require a sandbox profile name before dispatching execution.
	if name == "" {
		return nil, "error", "sandbox.run requires args.name"
	}
	res, err := cb.RunSandbox(ctx, contract.SandboxRunRequest{
		Name:           name,
		Code:           StringArg(args, "code"),
		Files:          SandboxFilesArg(args["files"]),
		TimeoutSeconds: IntArg(args, "timeout_seconds"),
		SessionID:      active.SessionID,
		CallID:         active.CallID,
	})
	// Surface missing per-agent sandbox grants as HostError(kind="denied") instead of generic "error".
	if errors.Is(err, sandbox.ErrSandboxAccessDenied) {
		return nil, "denied", err.Error()
	}
	return okOrErr(res, err)
}

// dispatchStorageCall routes built-in state/journal shortcuts and custom store calls with session isolation.
func dispatchStorageCall(
	ctx context.Context,
	cb contract.HarnessCallbacks,
	activeSession string,
	args map[string]any,
) (any, string, string) {
	storeName := FirstNonEmpty(StringArg(args, "name"), StringArg(args, "store"))
	method := FirstNonEmpty(StringArg(args, "method"), StringArg(args, "action"))
	callArgs := unwrapStorageArgs(args)
	// Reject cross-session overrides before executing built-in or custom storage calls.
	if _, err := ResolveSessionID(activeSession, callArgs); err != nil {
		return nil, "forbidden", err.Error()
	}
	// Check built-in state and journal shortcuts when no distinct custom store is targeted.
	if isBuiltinStoreTarget(storeName) {
		if out, kind, msg, handled := dispatchBuiltinStorage(ctx, cb, activeSession, storeName, method, callArgs); handled {
			return out, kind, msg
		}
	}
	// Fail clearly when no custom store name was supplied and no built-in shortcut matched.
	if storeName == "" {
		return nil, "unavailable", fmt.Sprintf("unsupported storage method %q", method)
	}
	out, err := cb.CallCustomStore(ctx, storeName, method, callArgs)
	return okOrErr(out, err)
}

// isBuiltinStoreTarget reports whether storeName may resolve to built-in state or journal storage shortcuts.
func isBuiltinStoreTarget(storeName string) bool {
	return storeName == "" || storeName == "state" || storeName == "journal"
}

// unwrapStorageArgs extracts nested {"args": {...}} payloads sent by SDK storage proxies while supporting flat shortcut maps.
func unwrapStorageArgs(args map[string]any) map[string]any {
	rawNested, hasNested := args["args"]
	// Preserve flat argument maps when no nested "args" key was provided.
	if !hasNested {
		return args
	}
	// Unwrap non-nil nested object maps directly.
	if nested, ok := rawNested.(map[string]any); ok && nested != nil {
		return nested
	}
	// Normalize explicit null nested "args" to an empty map so outer store/method keys do not leak.
	if rawNested == nil {
		return map[string]any{}
	}
	return args
}

// dispatchBuiltinStorage handles state.get, journal.get, and journal.put shortcuts inside storage.call.
func dispatchBuiltinStorage(
	ctx context.Context,
	cb contract.HarnessCallbacks,
	activeSession, storeName, method string,
	callArgs map[string]any,
) (any, string, string, bool) {
	// Match canonical and shorthand method names emitted across SDKs.
	switch method {
	case "get_state", "state.get":
		out, kind, msg := dispatchStateGetOp(ctx, cb, activeSession, callArgs)
		return out, kind, msg, true
	case "get", "journal.get":
		// Do not route state-targeted "get" calls to the durable journal store.
		if storeName == "state" {
			return nil, "", "", false
		}
		out, kind, msg := dispatchJournalGetOp(ctx, cb, activeSession, callArgs)
		return out, kind, msg, true
	case "put", "set", "journal.put":
		// Do not route state-targeted "put"/"set" calls to the durable journal store.
		if storeName == "state" {
			return nil, "", "", false
		}
		out, kind, msg := dispatchJournalPutOp(ctx, cb, activeSession, callArgs)
		return out, kind, msg, true
	default:
		return nil, "", "", false
	}
}

// dispatchStateGetOp retrieves public session state while enforcing session isolation.
func dispatchStateGetOp(
	ctx context.Context,
	cb contract.HarnessCallbacks,
	activeSession string,
	args map[string]any,
) (any, string, string) {
	sessID, err := ResolveSessionID(activeSession, args)
	// Block guests from reading another session's state.
	if err != nil {
		return nil, "forbidden", err.Error()
	}
	st, err := cb.GetState(ctx, sessID)
	return okOrErr(st, err)
}

// dispatchJournalGetOp reads one durable journal entry by key within the active session.
func dispatchJournalGetOp(
	ctx context.Context,
	cb contract.HarnessCallbacks,
	activeSession string,
	args map[string]any,
) (any, string, string) {
	sessID, err := ResolveSessionID(activeSession, args)
	// Block guests from reading another session's durable journal.
	if err != nil {
		return nil, "forbidden", err.Error()
	}
	key := StringArg(args, "key")
	// Require a non-empty journal key before querying storage.
	if key == "" {
		return nil, "error", "journal.get requires args.key"
	}
	val, found, err := cb.GetJournal(ctx, sessID, key)
	// Surface journal store read errors cleanly.
	if err != nil {
		return nil, "error", err.Error()
	}
	return map[string]any{"found": found, "value": val}, "", ""
}

// dispatchJournalPutOp persists one durable journal entry by key within the active session.
func dispatchJournalPutOp(
	ctx context.Context,
	cb contract.HarnessCallbacks,
	activeSession string,
	args map[string]any,
) (any, string, string) {
	sessID, err := ResolveSessionID(activeSession, args)
	// Block guests from mutating another session's durable journal.
	if err != nil {
		return nil, "forbidden", err.Error()
	}
	key := StringArg(args, "key")
	// Require a non-empty journal key before mutating durable storage.
	if key == "" {
		return nil, "error", "journal.put requires args.key"
	}
	return okOrErr(map[string]any{"saved": true}, cb.PutJournal(ctx, sessID, key, args["value"]))
}

// dispatchAssetGetOp returns bytes and metadata only for the active user's current session.
func dispatchAssetGetOp(ctx context.Context, cb contract.HarnessCallbacks, active contract.ToolCallRequest, args map[string]any) (any, string, string) {
	assetID := FirstNonEmpty(StringArg(args, "asset_id"), StringArg(args, "id"))
	// Require an explicit asset identifier before querying the asset store.
	if assetID == "" {
		return nil, "error", "asset.get requires args.asset_id or args.id"
	}
	rec, err := cb.GetAsset(ctx, assetID)
	// Propagate underlying asset store errors directly.
	if err != nil {
		return nil, "error", err.Error()
	}
	// Hide missing and foreign records behind the same result.
	if !rec.OwnedBy(active.SessionID, active.Principal.UserID) {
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
func dispatchAssetPutOp(
	ctx context.Context,
	cb contract.HarnessCallbacks,
	active contract.ToolCallRequest,
	args map[string]any,
) (any, string, string) {
	data, err := DecodeAssetData(args)
	// Reject malformed base64 payloads before touching asset storage.
	if err != nil {
		return nil, "error", err.Error()
	}
	id := StringArg(args, "id")
	// An explicit ID may update an owned file, never take over another session's upload.
	if id != "" {
		previous, lookupErr := cb.GetAsset(ctx, id)
		// Fail closed if ownership could not be checked.
		if lookupErr != nil || (previous != nil && !previous.OwnedBy(active.SessionID, active.Principal.UserID)) {
			return nil, "not_found", "asset not found"
		}
	}
	rec, err := cb.PutAsset(ctx, contract.AssetPutRequest{
		ID:        id,
		SessionID: active.SessionID,
		UserID:    active.Principal.UserID,
		Filename:  assets.Filename(StringArg(args, "filename")),
		MimeType:  StringArg(args, "mime_type"),
		Data:      data,
	})
	// Only asset.get transfers file bytes. Upload results are safe to return as tool metadata.
	if rec != nil {
		metadata := *rec
		metadata.Data = nil
		return okOrErr(&metadata, err)
	}
	return okOrErr(nil, err)
}

// dispatchCredentialGetOp resolves a named credential scoped to the active principal and optional OAuth scopes.
func dispatchCredentialGetOp(
	ctx context.Context,
	cb contract.HarnessCallbacks,
	principal contract.Principal,
	args map[string]any,
) (any, string, string) {
	name := FirstNonEmpty(StringArg(args, "name"), StringArg(args, "key"))
	// Reject blank credential names before invoking credential providers.
	if name == "" {
		return nil, "error", "credential.get requires args.name"
	}
	scopes := StringSliceArg(args["scopes"])
	// Prefer ScopedCredentialCallbacks when explicit scopes are requested and supported by the host.
	if len(scopes) > 0 {
		if scopedCB, ok := cb.(contract.ScopedCredentialCallbacks); ok {
			// Carry the active caller principal on ctx so ScopedCredentialCallbacks can forward principal metadata.
			cred, err := scopedCB.ResolveCredentialWithScopes(contract.WithPrincipal(ctx, principal), name, scopes)
			// Propagate scoped credential resolution errors cleanly.
			if err != nil {
				return nil, "error", err.Error()
			}
			return map[string]any{"name": name, "value": cred.Reveal()}, "", ""
		}
	}
	val, err := cb.GetCredential(ctx, name, principal)
	// Propagate legacy credential lookup errors cleanly.
	if err != nil {
		return nil, "error", err.Error()
	}
	return map[string]any{"name": name, "value": val}, "", ""
}

// dispatchApprovalOp requests human approval mid-call and surfaces pending suspension cleanly.
func dispatchApprovalOp(
	ctx context.Context,
	cb contract.HarnessCallbacks,
	active contract.ToolCallRequest,
	args map[string]any,
) (any, string, string) {
	toolName := FirstNonEmpty(StringArg(args, "tool_name"), active.Name)
	input := active.Input
	// Allow units to override the displayed approval input snapshot when provided.
	if supplied, ok := args["input"].(map[string]any); ok {
		input = supplied
	}
	decision, err := cb.RequestApproval(ctx, contract.ApprovalRequest{
		SessionID: active.SessionID,
		RunID:     active.InvocationID,
		ToolName:  toolName,
		CallID:    active.CallID,
		Message:   StringArg(args, "message"),
		Input:     input,
	})
	// Map asynchronous approval waits to the suspend kind so unit runtimes pause cleanly.
	if errors.Is(err, contract.ErrSuspendPending) {
		return nil, "suspend", err.Error()
	}
	// Propagate non-suspend approval errors directly.
	if err != nil {
		return nil, "error", err.Error()
	}
	return map[string]any{"approved": decision.Approved, "reason": decision.Reason}, "", ""
}

// dispatchClientToolOp dispatches a client-hosted tool call and surfaces pending suspension cleanly.
func dispatchClientToolOp(
	ctx context.Context,
	cb contract.HarnessCallbacks,
	active contract.ToolCallRequest,
	args map[string]any,
) (any, string, string) {
	name := StringArg(args, "name")
	// Require a client tool identifier before dispatching to the host session.
	if name == "" {
		return nil, "error", "client_tool.request requires args.name"
	}
	res, err := invokeClientToolCallback(ctx, cb, contract.ClientToolRequest{
		SessionID: active.SessionID,
		RunID:     active.InvocationID,
		CallID:    active.CallID,
		Name:      name,
		Input:     MapArg(args, "input"),
	})
	// Map asynchronous client-tool waits to the suspend kind.
	if errors.Is(err, contract.ErrSuspendPending) {
		return nil, "suspend", err.Error()
	}
	// Propagate transport or execution errors from client-tool dispatch.
	if err != nil {
		return nil, "error", err.Error()
	}
	// Surface client-reported tool errors under the standard error kind.
	if res.IsErr {
		return nil, "error", res.Error
	}
	return res.Output, "", ""
}

// invokeClientToolCallback prefers additive ClientToolCallbacks.ClientToolRequest when implemented, falling back to RequestClientTool.
func invokeClientToolCallback(
	ctx context.Context,
	cb contract.HarnessCallbacks,
	req contract.ClientToolRequest,
) (contract.ToolCallResult, error) {
	// Prefer explicit ClientToolCallbacks when implemented by extended runtime hosts.
	if ext, ok := cb.(contract.ClientToolCallbacks); ok {
		return ext.ClientToolRequest(ctx, req)
	}
	return cb.RequestClientTool(ctx, req)
}

// dispatchTaskDeferOp enqueues a deferred background task via DeferTask.
func dispatchTaskDeferOp(
	ctx context.Context,
	cb contract.HarnessCallbacks,
	active contract.ToolCallRequest,
	args map[string]any,
) (any, string, string) {
	taskName := StringArg(args, "task")
	// Require a target task name before enqueueing background work.
	if taskName == "" {
		return nil, "error", "task.defer requires args.task"
	}
	taskID, err := cb.DeferTask(ctx, contract.DeferTaskEffect{
		Task:   taskName,
		Queue:  StringArg(args, "queue"),
		Input:  MapArg(args, "input"),
		Delay:  ExtractDelay(args),
		RunID:  active.InvocationID,
		CallID: active.CallID,
	})
	// Surface task dispatcher errors cleanly.
	if err != nil {
		return nil, "error", err.Error()
	}
	return map[string]any{"task_id": taskID}, "", ""
}

// dispatchUIEmitOp enforces the 64 KiB payload ceiling and delivers a UI event map via EmitUI.
func dispatchUIEmitOp(ctx context.Context, cb contract.HarnessCallbacks, args map[string]any) (any, string, string) {
	event := args
	// Support wrapped {"event": {...}} payloads as well as flat event maps.
	if nested, ok := args["event"].(map[string]any); ok && nested != nil {
		event = nested
	}
	// Reject unserializable or oversized UI event payloads before calling EmitUI.
	if err := contract.ValidateUIEventSize(event); err != nil {
		return nil, "error", err.Error()
	}
	if err := cb.EmitUI(ctx, event); err != nil {
		// Map ErrSuspendPending defensively if an event sink signals suspension.
		if errors.Is(err, contract.ErrSuspendPending) {
			return nil, "suspend", err.Error()
		}
		return nil, "error", err.Error()
	}
	return map[string]any{"emitted": true}, "", ""
}
