// File host_ext.go dispatches additive ExtendedUnitCallbacks ops and UI event size enforcement for WASM guests.
package wasm

import (
	"context"
	"fmt"
	"strings"

	"harnest.dev/harnest/internal/goruntime/contract"
)

// skillLearningCallbacks avoids a compile-time dependency on optional contract skill-learning interfaces.
type skillLearningCallbacks interface {
	SkillRecordOutcome(ctx context.Context, successful bool) error
	SkillPropose(ctx context.Context, name, reason string) (bool, error)
}

// dispatchAdditiveHostOp routes ExtendedUnitCallbacks operations via interface type assertions.
func dispatchAdditiveHostOp(ctx context.Context, callCtx callContextValue, op string, args map[string]any) hostCallReply {
	switch op {
	case "state.set", "state.update", "state.delete", "state.server_get", "state.server_set", "state.server_delete", "state.server_snapshot":
		return dispatchExtStateOp(ctx, callCtx, op, args)
	case "asset.stat", "asset.delete", "asset.url":
		return dispatchExtAssetOp(ctx, callCtx, op, args)
	case "memory.search", "memory.store":
		return dispatchExtMemoryOp(ctx, callCtx, op, args)
	case "skill.load", "mcp.call", "resource.get":
		return dispatchExtResourceOp(ctx, callCtx, op, args)
	case "skill.record_outcome", "skill.propose":
		return dispatchExtSkillLearningOp(ctx, callCtx, op, args)
	default:
		return hostErrorReply(fmt.Sprintf("unsupported host op %q", op), "not_found")
	}
}

// dispatchExtStateOp executes writable public and server-private session state ops on SessionStateCallbacks.
func dispatchExtStateOp(ctx context.Context, callCtx callContextValue, op string, args map[string]any) hostCallReply {
	cb, ok := callCtx.callbacks.(contract.SessionStateCallbacks)
	// Fail clearly when host callbacks do not implement writable session state.
	if !ok {
		return hostErrorReply(fmt.Sprintf("session state callbacks unavailable for %q", op), "unavailable")
	}
	sessID, err := resolveSessionID(callCtx.call.SessionID, args)
	// Reject cross-session access so WASM guests stay isolated to their active session.
	if err != nil {
		return hostErrorReply(err.Error(), "forbidden")
	}
	return callSessionStateHostOp(ctx, cb, sessID, op, args)
}

// callSessionStateHostOp dispatches one validated session state operation to cb.
func callSessionStateHostOp(ctx context.Context, cb contract.SessionStateCallbacks, sessID, op string, args map[string]any) hostCallReply {
	key, _ := args["key"].(string)
	switch op {
	case "state.set":
		return hostOKOrErr(map[string]any{"saved": true}, cb.StateSet(ctx, sessID, key, args["value"]))
	case "state.update":
		updates, _ := args["updates"].(map[string]any)
		return hostOKOrErr(map[string]any{"saved": true}, cb.StateUpdate(ctx, sessID, updates))
	case "state.delete":
		return hostOKOrErr(map[string]any{"deleted": true}, cb.StateDelete(ctx, sessID, key))
	case "state.server_get":
		val, found, err := cb.ServerStateGet(ctx, sessID, key)
		return hostOKOrErr(map[string]any{"found": found, "value": val}, err)
	case "state.server_set":
		return hostOKOrErr(map[string]any{"saved": true}, cb.ServerStateSet(ctx, sessID, key, args["value"]))
	case "state.server_delete":
		return hostOKOrErr(map[string]any{"deleted": true}, cb.ServerStateDelete(ctx, sessID, key))
	case "state.server_snapshot":
		snap, err := cb.ServerStateSnapshot(ctx, sessID)
		return hostOKOrErr(snap, err)
	default:
		return hostErrorReply(fmt.Sprintf("unsupported host op %q", op), "not_found")
	}
}

// dispatchExtAssetOp executes asset.stat, asset.delete, and asset.url on AssetCallbacks.
func dispatchExtAssetOp(ctx context.Context, callCtx callContextValue, op string, args map[string]any) hostCallReply {
	cb, ok := callCtx.callbacks.(contract.AssetCallbacks)
	// Return unavailable when host callbacks only implement basic Get/Put.
	if !ok {
		return hostErrorReply(fmt.Sprintf("extended asset callbacks unavailable for %q", op), "unavailable")
	}
	assetID := firstString(args, "asset_id", "id")
	// Reject blank asset IDs before calling store implementations.
	if assetID == "" {
		return hostErrorReply(op+" requires args.asset_id or args.id", "error")
	}
	switch op {
	case "asset.stat":
		rec, err := cb.AssetStat(ctx, assetID)
		// Surface missing assets with not_found kind.
		if err == nil && rec == nil {
			return hostErrorReply(fmt.Sprintf("asset %q not found", assetID), "not_found")
		}
		return hostOKOrErr(rec, err)
	case "asset.delete":
		return hostOKOrErr(map[string]any{"deleted": true}, cb.AssetDelete(ctx, assetID))
	case "asset.url":
		urlStr, err := cb.AssetURL(ctx, assetID, intArg(args, "ttl_seconds"))
		return hostOKOrErr(map[string]any{"url": urlStr}, err)
	default:
		return hostErrorReply(fmt.Sprintf("unsupported host op %q", op), "not_found")
	}
}

// dispatchExtMemoryOp executes memory.search and memory.store on MemoryCallbacks.
func dispatchExtMemoryOp(ctx context.Context, callCtx callContextValue, op string, args map[string]any) hostCallReply {
	cb, ok := callCtx.callbacks.(contract.MemoryCallbacks)
	// Return unavailable when host callbacks do not expose long-term memory.
	if !ok {
		return hostErrorReply(fmt.Sprintf("memory callbacks unavailable for %q", op), "unavailable")
	}
	scope, _ := args["scope"].(string)
	if op == "memory.search" {
		prefix, _ := args["prefix"].(string)
		out, err := cb.MemorySearch(ctx, scope, prefix, intArg(args, "limit"))
		return hostOKOrErr(out, err)
	}
	key, _ := args["key"].(string)
	return hostOKOrErr(map[string]any{"stored": true}, cb.MemoryStore(ctx, scope, key, args["value"]))
}

// dispatchExtResourceOp executes skill.load, mcp.call, and resource.get on ResourceCallbacks.
func dispatchExtResourceOp(ctx context.Context, callCtx callContextValue, op string, args map[string]any) hostCallReply {
	cb, ok := callCtx.callbacks.(contract.ResourceCallbacks)
	// Return unavailable when host callbacks do not expose skills, MCP, or resources.
	if !ok {
		return hostErrorReply(fmt.Sprintf("resource callbacks unavailable for %q", op), "unavailable")
	}
	switch op {
	case "skill.load":
		id, _ := args["id"].(string)
		version, _ := args["version"].(string)
		doc, err := cb.SkillLoad(ctx, id, version)
		return hostOKOrErr(doc, err)
	case "mcp.call":
		server, _ := args["server"].(string)
		tool, _ := args["tool"].(string)
		callArgs, _ := args["args"].(map[string]any)
		out, err := cb.MCPCall(ctx, server, tool, callArgs)
		return hostOKOrErr(out, err)
	case "resource.get":
		uri := firstString(args, "uri", "name")
		out, err := cb.Resource(ctx, uri)
		return hostOKOrErr(out, err)
	default:
		return hostErrorReply(fmt.Sprintf("unsupported host op %q", op), "not_found")
	}
}

// dispatchExtSkillLearningOp executes skill.record_outcome and skill.propose via a minimal local interface assertion.
func dispatchExtSkillLearningOp(ctx context.Context, callCtx callContextValue, op string, args map[string]any) hostCallReply {
	cb, ok := callCtx.callbacks.(skillLearningCallbacks)
	// Return unavailable when host callbacks do not implement skill learning hooks.
	if !ok {
		return hostErrorReply(fmt.Sprintf("skill learning callbacks unavailable for %q", op), "unavailable")
	}
	// Route outcome recording separately from proposal submission to enforce per-op payload checks.
	if op == "skill.record_outcome" {
		successful, isBool := args["successful"].(bool)
		// Reject missing or non-boolean outcome flags before mutating learning counters.
		if !isBool {
			return hostErrorReply("skill.record_outcome requires boolean args.successful", "error")
		}
		return hostOKOrErr(map[string]any{"recorded": true}, cb.SkillRecordOutcome(ctx, successful))
	}
	name, _ := args["name"].(string)
	name = strings.TrimSpace(name)
	// Reject blank skill proposal names before invoking host policy logic.
	if name == "" {
		return hostErrorReply("skill.propose requires args.name", "error")
	}
	reason, _ := args["reason"].(string)
	proposed, err := cb.SkillPropose(ctx, name, reason)
	return hostOKOrErr(map[string]any{"proposed": proposed}, err)
}

// invokeClientToolHostCallback prefers ClientToolCallbacks when implemented, falling back to HarnessCallbacks.
func invokeClientToolHostCallback(ctx context.Context, cb contract.HarnessCallbacks, req contract.ClientToolRequest) (contract.ToolCallResult, error) {
	// Prefer additive ClientToolCallbacks when the host implements it explicitly.
	if ext, ok := cb.(contract.ClientToolCallbacks); ok {
		return ext.ClientToolRequest(ctx, req)
	}
	return cb.RequestClientTool(ctx, req)
}

// hostOKOrErr converts a callback result and error into a WASM hostCallReply.
func hostOKOrErr(val any, err error) hostCallReply {
	// Propagate callback errors as structured host error replies.
	if err != nil {
		return hostErrorReply(err.Error(), "error")
	}
	return hostCallReply{OK: val}
}
