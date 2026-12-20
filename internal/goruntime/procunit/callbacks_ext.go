// File callbacks_ext.go maps all canonical HookResponse fields and dispatches additive ExtendedUnitCallbacks ops.
package procunit

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"strings"

	"harnest.dev/harnest/internal/goruntime/contract"
)

// skillLearningCallbacks avoids a compile-time dependency on optional contract skill-learning interfaces.
type skillLearningCallbacks interface {
	SkillRecordOutcome(ctx context.Context, successful bool) error
	SkillPropose(ctx context.Context, name, reason string) (bool, error)
}

// mapFullHookResult populates every canonical contract.HookResponse field from a hook unit output map.
func mapFullHookResult(res contract.ToolCallResult, err error) (contract.HookResponse, error) {
	// Propagate transport or executor errors without fabricating a hook response.
	if err != nil {
		return contract.HookResponse{}, err
	}
	// Surface hook unit execution errors as policy/hook error strings.
	if res.IsErr {
		return contract.HookResponse{Error: res.Error}, nil
	}
	out, ok := res.Output.(map[string]any)
	// Ignore non-object outputs cleanly as a no-op hook response.
	if !ok {
		return contract.HookResponse{}, nil
	}
	resp := contract.HookResponse{
		ModelOverride:    stringArg(out, "model_override"),
		Error:            stringArg(out, "error"),
		AllowedTools:     stringSliceArg(out["allowed_tools"]),
		HideTools:        stringSliceArg(out["hide_tools"]),
		SystemDirectives: stringSliceArg(out["system_directives"]),
		ShortCircuitText: optStringArg(out, "short_circuit_text"),
		FinishResult:     out["finish_result"],
		RewrittenInput:   out["rewritten_input"],
		RewrittenOutput:  out["rewritten_output"],
		StatusCode:       intArg(out, "status_code"),
		Hidden:           optBoolArg(out, "hidden"),
		TTLSeconds:       optFloatArg(out, "ttl_seconds"),
		IncludeHidden:    optBoolArg(out, "include_hidden"),
	}
	applyHookMapFields(&resp, out)
	applyHookPrincipals(&resp, out)
	return resp, nil
}

// applyHookMapFields fills boolean drop flag, headers, state deltas, scores, and payload onto resp.
func applyHookMapFields(resp *contract.HookResponse, out map[string]any) {
	// Apply explicit drop_event boolean flag when provided.
	if drop, ok := out["drop_event"].(bool); ok {
		resp.DropEvent = drop
	}
	resp.Headers = stringMapArg(out["headers"])
	resp.StateDelta = optMapArg(out, "state_delta")
	resp.ServerState = optMapArg(out, "server_state")
	resp.Scores = optMapArg(out, "scores")
	// Prefer explicit nested payload map; otherwise expose the full output object for backward compatibility.
	if payload, ok := out["payload"].(map[string]any); ok {
		resp.Payload = payload
	} else {
		resp.Payload = out
	}
}

// applyHookPrincipals decodes optional caller and agent runtime principal objects onto resp.
func applyHookPrincipals(resp *contract.HookResponse, out map[string]any) {
	// Decode caller auth principal when returned by authenticate hooks.
	if raw, ok := out["principal"]; ok && raw != nil {
		var p contract.HookPrincipal
		if decodeViaJSON(raw, &p) {
			resp.Principal = &p
		}
	}
	// Decode agent runtime principal when returned by http_agent_principal hooks.
	if raw, ok := out["agent_principal"]; ok && raw != nil {
		var ap contract.AgentRuntimePrincipal
		if decodeViaJSON(raw, &ap) {
			resp.AgentPrincipal = &ap
		}
	}
}

// decodeViaJSON round-trips an untyped JSON object into target and reports success.
func decodeViaJSON(raw any, target any) bool {
	encoded, err := json.Marshal(raw)
	// Reject unserializable dynamic values cleanly.
	if err != nil {
		return false
	}
	return json.Unmarshal(encoded, target) == nil
}

// optStringArg returns a pointer to key's string value when present.
func optStringArg(args map[string]any, key string) *string {
	// Preserve explicit empty strings separately from omitted fields.
	if v, ok := args[key].(string); ok {
		return &v
	}
	return nil
}

// optBoolArg returns a pointer to key's bool value when present.
func optBoolArg(args map[string]any, key string) *bool {
	// Preserve explicit false separately from omitted fields.
	if v, ok := args[key].(bool); ok {
		return &v
	}
	return nil
}

// optFloatArg returns a pointer to key's numeric float64 value when present.
func optFloatArg(args map[string]any, key string) *float64 {
	switch v := args[key].(type) {
	case float64:
		return &v
	case int:
		f := float64(v)
		return &f
	case int64:
		f := float64(v)
		return &f
	default:
		return nil
	}
}

// optMapArg returns key's object map when present and non-nil.
func optMapArg(args map[string]any, key string) map[string]any {
	if m, ok := args[key].(map[string]any); ok && m != nil {
		return m
	}
	return nil
}

// stringMapArg converts a JSON map of string values into map[string]string.
func stringMapArg(raw any) map[string]string {
	m, ok := raw.(map[string]any)
	// Return nil when headers are absent or not an object.
	if !ok || len(m) == 0 {
		return nil
	}
	out := make(map[string]string, len(m))
	for k, v := range m {
		// Copy string header entries while skipping non-string values safely.
		if s, isStr := v.(string); isStr {
			out[k] = s
		}
	}
	return out
}

// dispatchAdditiveOp routes ExtendedUnitCallbacks operations via interface type assertions.
func (e *Executor) dispatchAdditiveOp(ctx context.Context, active contract.ToolCallRequest, op string, args map[string]any) (any, string, string) {
	switch op {
	case "state.set", "state.update", "state.delete", "state.server_get", "state.server_set", "state.server_delete", "state.server_snapshot":
		return e.dispatchExtStateOp(ctx, active.SessionID, op, args)
	case "asset.stat", "asset.delete", "asset.url":
		return e.dispatchExtAssetOp(ctx, op, args)
	case "memory.search", "memory.store":
		return e.dispatchExtMemoryOp(ctx, op, args)
	case "skill.load", "mcp.call", "resource.get":
		return e.dispatchExtResourceOp(ctx, op, args)
	case "skill.record_outcome", "skill.propose":
		return e.dispatchExtSkillLearningOp(ctx, op, args)
	default:
		return nil, "unavailable", fmt.Sprintf("unsupported host op %q", op)
	}
}

// dispatchExtStateOp executes writable public and server-private session state ops on SessionStateCallbacks.
func (e *Executor) dispatchExtStateOp(ctx context.Context, activeSession, op string, args map[string]any) (any, string, string) {
	cb, ok := e.cfg.Callbacks.(contract.SessionStateCallbacks)
	// Fail clearly when the host callbacks do not implement writable session state.
	if !ok {
		return nil, "unavailable", fmt.Sprintf("session state callbacks unavailable for %q", op)
	}
	sessID, err := resolveSessionID(activeSession, args)
	// Enforce session isolation on all state reads and mutations.
	if err != nil {
		return nil, "denied", err.Error()
	}
	return callSessionStateOp(ctx, cb, sessID, op, args)
}

// callSessionStateOp dispatches one validated session state operation to cb.
func callSessionStateOp(ctx context.Context, cb contract.SessionStateCallbacks, sessID, op string, args map[string]any) (any, string, string) {
	key := stringArg(args, "key")
	switch op {
	case "state.set":
		return okOrErr(map[string]any{"saved": true}, cb.StateSet(ctx, sessID, key, args["value"]))
	case "state.update":
		return okOrErr(map[string]any{"saved": true}, cb.StateUpdate(ctx, sessID, mapArg(args, "updates")))
	case "state.delete":
		return okOrErr(map[string]any{"deleted": true}, cb.StateDelete(ctx, sessID, key))
	case "state.server_get":
		val, found, err := cb.ServerStateGet(ctx, sessID, key)
		return okOrErr(map[string]any{"found": found, "value": val}, err)
	case "state.server_set":
		return okOrErr(map[string]any{"saved": true}, cb.ServerStateSet(ctx, sessID, key, args["value"]))
	case "state.server_delete":
		return okOrErr(map[string]any{"deleted": true}, cb.ServerStateDelete(ctx, sessID, key))
	case "state.server_snapshot":
		snap, err := cb.ServerStateSnapshot(ctx, sessID)
		return okOrErr(snap, err)
	default:
		return nil, "unavailable", fmt.Sprintf("unsupported host op %q", op)
	}
}

// dispatchExtAssetOp executes asset.stat, asset.delete, and asset.url on AssetCallbacks.
func (e *Executor) dispatchExtAssetOp(ctx context.Context, op string, args map[string]any) (any, string, string) {
	cb, ok := e.cfg.Callbacks.(contract.AssetCallbacks)
	// Return unavailable when host callbacks only implement basic Get/Put.
	if !ok {
		return nil, "unavailable", fmt.Sprintf("extended asset callbacks unavailable for %q", op)
	}
	assetID := firstNonEmpty(stringArg(args, "asset_id"), stringArg(args, "id"))
	// Reject blank asset IDs before calling store implementations.
	if assetID == "" {
		return nil, "error", op + " requires args.asset_id or args.id"
	}
	switch op {
	case "asset.stat":
		rec, err := cb.AssetStat(ctx, assetID)
		// Surface missing assets with not_found kind.
		if err == nil && rec == nil {
			return nil, "not_found", fmt.Sprintf("asset %q not found", assetID)
		}
		return okOrErr(rec, err)
	case "asset.delete":
		return okOrErr(map[string]any{"deleted": true}, cb.AssetDelete(ctx, assetID))
	case "asset.url":
		urlStr, err := cb.AssetURL(ctx, assetID, intArg(args, "ttl_seconds"))
		return okOrErr(map[string]any{"url": urlStr}, err)
	default:
		return nil, "unavailable", fmt.Sprintf("unsupported host op %q", op)
	}
}

// dispatchExtMemoryOp executes memory.search and memory.store on MemoryCallbacks.
func (e *Executor) dispatchExtMemoryOp(ctx context.Context, op string, args map[string]any) (any, string, string) {
	cb, ok := e.cfg.Callbacks.(contract.MemoryCallbacks)
	// Return unavailable when host callbacks do not expose long-term memory.
	if !ok {
		return nil, "unavailable", fmt.Sprintf("memory callbacks unavailable for %q", op)
	}
	scope := stringArg(args, "scope")
	if op == "memory.search" {
		out, err := cb.MemorySearch(ctx, scope, stringArg(args, "prefix"), intArg(args, "limit"))
		return okOrErr(out, err)
	}
	return okOrErr(map[string]any{"stored": true}, cb.MemoryStore(ctx, scope, stringArg(args, "key"), args["value"]))
}

// dispatchExtResourceOp executes skill.load, mcp.call, and resource.get on ResourceCallbacks.
func (e *Executor) dispatchExtResourceOp(ctx context.Context, op string, args map[string]any) (any, string, string) {
	cb, ok := e.cfg.Callbacks.(contract.ResourceCallbacks)
	// Return unavailable when host callbacks do not expose skills, MCP, or resources.
	if !ok {
		return nil, "unavailable", fmt.Sprintf("resource callbacks unavailable for %q", op)
	}
	switch op {
	case "skill.load":
		doc, err := cb.SkillLoad(ctx, stringArg(args, "id"), stringArg(args, "version"))
		return okOrErr(doc, err)
	case "mcp.call":
		out, err := cb.MCPCall(ctx, stringArg(args, "server"), stringArg(args, "tool"), mapArg(args, "args"))
		return okOrErr(out, err)
	case "resource.get":
		uri := firstNonEmpty(stringArg(args, "uri"), stringArg(args, "name"))
		out, err := cb.Resource(ctx, uri)
		return okOrErr(out, err)
	default:
		return nil, "unavailable", fmt.Sprintf("unsupported host op %q", op)
	}
}

// dispatchExtSkillLearningOp executes skill.record_outcome and skill.propose via a minimal local interface assertion.
func (e *Executor) dispatchExtSkillLearningOp(ctx context.Context, op string, args map[string]any) (any, string, string) {
	cb, ok := e.cfg.Callbacks.(skillLearningCallbacks)
	// Return unavailable when host callbacks do not implement skill learning hooks.
	if !ok {
		return nil, "unavailable", fmt.Sprintf("skill learning callbacks unavailable for %q", op)
	}
	// Route outcome recording separately from proposal submission to enforce per-op payload checks.
	if op == "skill.record_outcome" {
		successful, isBool := args["successful"].(bool)
		// Reject missing or non-boolean outcome flags before mutating learning counters.
		if !isBool {
			return nil, "error", "skill.record_outcome requires boolean args.successful"
		}
		return okOrErr(map[string]any{"recorded": true}, cb.SkillRecordOutcome(ctx, successful))
	}
	name := strings.TrimSpace(stringArg(args, "name"))
	// Reject blank skill proposal names before invoking host policy logic.
	if name == "" {
		return nil, "error", "skill.propose requires args.name"
	}
	proposed, err := cb.SkillPropose(ctx, name, stringArg(args, "reason"))
	return okOrErr(map[string]any{"proposed": proposed}, err)
}

// invokeClientToolCallback prefers ClientToolCallbacks.ClientToolRequest when implemented, falling back to HarnessCallbacks.
func (e *Executor) invokeClientToolCallback(ctx context.Context, req contract.ClientToolRequest) (contract.ToolCallResult, error) {
	// Prefer additive ClientToolCallbacks when the host implements it explicitly.
	if cb, ok := e.cfg.Callbacks.(contract.ClientToolCallbacks); ok {
		return cb.ClientToolRequest(ctx, req)
	}
	return e.cfg.Callbacks.RequestClientTool(ctx, req)
}

// okOrErr formats callback return values into procunit's (value, errKind, errMsg) tuple.
func okOrErr(val any, err error) (any, string, string) {
	// Propagate callback errors under the standard "error" kind.
	if err != nil {
		return nil, "error", err.Error()
	}
	return val, "", ""
}

// validateAndEmitUI enforces the 64 KiB payload cap before calling EmitUI.
func validateAndEmitUI(ctx context.Context, cb contract.HarnessCallbacks, event map[string]any) (any, string, string) {
	// Reject unserializable or oversized UI event payloads before delivery.
	if err := contract.ValidateUIEventSize(event); err != nil {
		return nil, "error", err.Error()
	}
	if err := cb.EmitUI(ctx, event); err != nil {
		// Map ErrSuspendPending defensively if a sink signals suspension.
		if errors.Is(err, contract.ErrSuspendPending) {
			return nil, "suspend", err.Error()
		}
		return nil, "error", err.Error()
	}
	return map[string]any{"emitted": true}, "", ""
}
