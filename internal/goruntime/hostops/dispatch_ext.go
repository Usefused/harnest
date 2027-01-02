// File dispatch_ext.go dispatches additive companion callback interfaces and maps out-of-process HookResponse fields.
package hostops

import (
	"context"
	"encoding/json"
	"fmt"
	"strings"

	"harnest.dev/harnest/internal/goruntime/contract"
)

// dispatchAdditiveOp routes ExtendedUnitCallbacks, SkillLearningCallbacks, DecisionCallbacks, and StepCallbacks operations.
func dispatchAdditiveOp(
	ctx context.Context,
	cb contract.HarnessCallbacks,
	active contract.ToolCallRequest,
	op string,
	args map[string]any,
) (any, string, string) {
	// Route additive operations by subsystem onto optional companion interfaces.
	switch op {
	case "state.set", "state.update", "state.delete", "state.server_get", "state.server_set", "state.server_delete", "state.server_snapshot":
		return dispatchExtStateOp(ctx, cb, active.SessionID, op, args)
	case "asset.stat", "asset.delete", "asset.url":
		// The active call supplies ownership, never the tool arguments.
		return dispatchExtAssetOp(ctx, cb, active, op, args)
	case "memory.search", "memory.store":
		return dispatchExtMemoryOp(ctx, cb, op, args)
	case "skill.load", "mcp.call", "resource.get", "skill.list", "skill.load_resource", "mcp.read_resource", "mcp.get_prompt":
		return dispatchExtResourceOp(ctx, cb, op, args)
	case "skill.record_outcome", "skill.propose":
		return dispatchExtSkillLearningOp(ctx, cb, op, args)
	case "model.delta":
		// The emitter belongs to the active model invocation, never a caller-supplied ID.
		return dispatchModelDelta(active, args)
	case "decision.evaluate":
		return dispatchDecisionEvaluateOp(ctx, cb, args)
	// Pass the authenticated invocation to operations with turn-local ownership.
	case "session.lease", "subagent.call":
		return dispatchTurnOperation(ctx, cb, active, op, args)
	case "step.run":
		return dispatchStepRunOp(ctx, cb, active, args)
	default:
		return nil, "unavailable", fmt.Sprintf("unsupported host op %q", op)
	}
}

// dispatchTurnOperation requires an active session and never accepts an alternate owner.
func dispatchTurnOperation(ctx context.Context, cb contract.HarnessCallbacks, active contract.ToolCallRequest, op string, args map[string]any) (any, string, string) {
	host, ok := cb.(interface {
		TurnOperation(context.Context, contract.ToolCallRequest, string, map[string]any) (any, error)
	})
	// Older workers do not support session leases or imperative delegation.
	if !ok {
		return nil, "unavailable", "turn callbacks unavailable"
	}
	// Reject attempts to use a lease or a child outside the active session.
	if active.SessionID == "" || args["session_id"] != nil {
		return nil, "forbidden", "active session required"
	}
	return okOrErr(host.TurnOperation(ctx, active, op, args))
}

// dispatchExtStateOp executes writable public and server-private session state operations on SessionStateCallbacks.
func dispatchExtStateOp(
	ctx context.Context,
	rawCB contract.HarnessCallbacks,
	activeSession, op string,
	args map[string]any,
) (any, string, string) {
	cb, ok := rawCB.(contract.SessionStateCallbacks)
	// Fail clearly when host callbacks do not implement writable session state.
	if !ok {
		return nil, "unavailable", fmt.Sprintf("session state callbacks unavailable for %q", op)
	}
	sessID, err := ResolveSessionID(activeSession, args)
	// Enforce session isolation on all public and server-private state reads and mutations.
	if err != nil {
		return nil, "forbidden", err.Error()
	}
	return callSessionStateOp(ctx, cb, sessID, op, args)
}

// callSessionStateOp dispatches one validated session state operation to SessionStateCallbacks.
func callSessionStateOp(
	ctx context.Context,
	cb contract.SessionStateCallbacks,
	sessID, op string,
	args map[string]any,
) (any, string, string) {
	key := StringArg(args, "key")
	// Execute the specific public or server-private session state mutation or lookup.
	switch op {
	case "state.set":
		return okOrErr(map[string]any{"saved": true}, cb.StateSet(ctx, sessID, key, args["value"]))
	case "state.update":
		return okOrErr(map[string]any{"saved": true}, cb.StateUpdate(ctx, sessID, MapArg(args, "updates")))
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
func dispatchExtAssetOp(
	ctx context.Context,
	rawCB contract.HarnessCallbacks,
	active contract.ToolCallRequest,
	op string,
	args map[string]any,
) (any, string, string) {
	cb, ok := rawCB.(contract.AssetCallbacks)
	// Return unavailable when host callbacks only implement basic Get/Put.
	if !ok {
		return nil, "unavailable", fmt.Sprintf("extended asset callbacks unavailable for %q", op)
	}
	assetID := FirstNonEmpty(StringArg(args, "asset_id"), StringArg(args, "id"))
	// Reject blank asset IDs before calling store implementations.
	if assetID == "" {
		return nil, "error", op + " requires args.asset_id or args.id"
	}
	rec, err := cb.AssetStat(ctx, assetID)
	// Check scope before revealing metadata, issuing a URL, or deleting a blob.
	if err != nil || !rec.OwnedBy(active.SessionID, active.Principal.UserID) {
		return nil, "not_found", fmt.Sprintf("asset %q not found", assetID)
	}
	// Dispatch the requested extended asset operation.
	switch op {
	case "asset.stat":
		// A custom metadata callback may have returned a complete record.
		meta := *rec
		meta.Data = nil
		return okOrErr(&meta, nil)
	case "asset.delete":
		return okOrErr(map[string]any{"deleted": true}, cb.AssetDelete(ctx, assetID))
	case "asset.url":
		urlStr, err := cb.AssetURL(ctx, assetID, IntArg(args, "ttl_seconds"))
		return okOrErr(map[string]any{"url": urlStr}, err)
	default:
		return nil, "unavailable", fmt.Sprintf("unsupported host op %q", op)
	}
}

// dispatchExtMemoryOp executes memory.search and memory.store on MemoryCallbacks.
func dispatchExtMemoryOp(
	ctx context.Context,
	rawCB contract.HarnessCallbacks,
	op string,
	args map[string]any,
) (any, string, string) {
	cb, ok := rawCB.(contract.MemoryCallbacks)
	// Return unavailable when host callbacks do not expose long-term memory.
	if !ok {
		return nil, "unavailable", fmt.Sprintf("memory callbacks unavailable for %q", op)
	}
	scope := StringArg(args, "scope")
	// Branch between prefix search queries and key-value writes.
	if op == "memory.search" {
		out, err := cb.MemorySearch(ctx, scope, StringArg(args, "prefix"), IntArg(args, "limit"))
		return okOrErr(out, err)
	}
	return okOrErr(map[string]any{"stored": true}, cb.MemoryStore(ctx, scope, StringArg(args, "key"), args["value"]))
}

// discoveryCallbacks keeps existing custom ResourceCallbacks source compatible.
type discoveryCallbacks interface {
	Discover(context.Context, string, map[string]any) (any, error)
}

// dispatchExtResourceOp routes both legacy and additive capability requests.
func dispatchExtResourceOp(
	ctx context.Context,
	rawCB contract.HarnessCallbacks,
	op string,
	args map[string]any,
) (any, string, string) {
	cb, ok := rawCB.(contract.ResourceCallbacks)
	// Return unavailable when host callbacks do not expose skills, MCP, or resources.
	if !ok {
		return nil, "unavailable", fmt.Sprintf("resource callbacks unavailable for %q", op)
	}
	// Route each resource discovery or MCP invocation to its dedicated method.
	switch op {
	// Route discovery through the same policy-aware runtime used by model tools.
	case "skill.list", "skill.load_resource", "mcp.read_resource", "mcp.get_prompt":
		d, ok := rawCB.(discoveryCallbacks)
		// Older custom callback implementations may lack discovery.
		if !ok {
			return nil, "unavailable", "discovery callbacks unavailable"
		}
		out, err := d.Discover(ctx, op, args)
		return okOrErr(out, err)
	case "skill.load":
		doc, err := cb.SkillLoad(ctx, StringArg(args, "id"), StringArg(args, "version"))
		return okOrErr(doc, err)
	case "mcp.call":
		out, err := cb.MCPCall(ctx, StringArg(args, "server"), StringArg(args, "tool"), MapArg(args, "args"))
		return okOrErr(out, err)
	case "resource.get":
		uri := FirstNonEmpty(StringArg(args, "uri"), StringArg(args, "name"))
		out, err := cb.Resource(ctx, uri)
		return okOrErr(out, err)
	default:
		return nil, "unavailable", fmt.Sprintf("unsupported host op %q", op)
	}
}

// dispatchExtSkillLearningOp executes skill.record_outcome and skill.propose on SkillLearningCallbacks.
func dispatchExtSkillLearningOp(
	ctx context.Context,
	rawCB contract.HarnessCallbacks,
	op string,
	args map[string]any,
) (any, string, string) {
	cb, ok := rawCB.(contract.SkillLearningCallbacks)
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
	name := strings.TrimSpace(StringArg(args, "name"))
	// Reject blank skill proposal names before invoking host policy logic.
	if name == "" {
		return nil, "error", "skill.propose requires args.name"
	}
	proposed, err := cb.SkillPropose(ctx, name, StringArg(args, "reason"))
	return okOrErr(map[string]any{"proposed": proposed}, err)
}

// dispatchStepRunOp runs the builtin version of a step. The active call decides the user and session, not the arguments.
func dispatchStepRunOp(
	ctx context.Context,
	rawCB contract.HarnessCallbacks,
	active contract.ToolCallRequest,
	args map[string]any,
) (any, string, string) {
	cb, ok := rawCB.(contract.StepCallbacks)
	// Hosts without lifecycle features cannot run their steps.
	if !ok {
		return nil, "unavailable", "lifecycle steps unavailable for \"step.run\""
	}
	step := strings.TrimSpace(StringArg(args, "step"))
	if step == "" {
		return nil, "error", "step.run requires args.step"
	}
	with, _ := args["with"].(map[string]any)
	input, err := json.Marshal(args["input"])
	if err != nil {
		return nil, "error", err.Error()
	}
	return okOrErr(cb.RunBuiltinStep(ctx, active, contract.BuiltinStepCall{
		Step: step, Builtin: strings.TrimSpace(StringArg(args, "builtin")), With: with, Input: input,
	}))
}

// dispatchDecisionEvaluateOp asks the host's decision model the questions in args about args.input.
func dispatchDecisionEvaluateOp(
	ctx context.Context,
	rawCB contract.HarnessCallbacks,
	args map[string]any,
) (any, string, string) {
	cb, ok := rawCB.(contract.DecisionCallbacks)
	// Hosts without typed decisions cannot answer.
	if !ok {
		return nil, "unavailable", "decision callbacks unavailable for \"decision.evaluate\""
	}
	var questions []contract.DecisionRequest
	raw, err := json.Marshal(args["questions"])
	if err == nil {
		err = json.Unmarshal(raw, &questions)
	}
	if err != nil {
		return nil, "error", "decision.evaluate requires a list in args.questions: " + err.Error()
	}
	answers, err := cb.EvaluateDecisions(ctx, args["input"], questions)
	return okOrErr(map[string]any{"answers": answers}, err)
}

// MapHookResult populates every canonical contract.HookResponse field from a hook unit ToolCallResult.
func MapHookResult(res contract.ToolCallResult, err error) (contract.HookResponse, error) {
	// Propagate transport or executor errors without fabricating a hook response.
	if err != nil {
		return contract.HookResponse{}, err
	}
	// Surface hook unit execution errors via HookResponse.Error.
	if res.IsErr {
		return contract.HookResponse{Error: res.Error}, nil
	}
	out, ok := res.Output.(map[string]any)
	// Ignore non-object outputs cleanly as a no-op hook response.
	if !ok {
		return contract.HookResponse{}, nil
	}
	resp := contract.HookResponse{
		ModelOverride:    StringArg(out, "model_override"),
		Error:            StringArg(out, "error"),
		AllowedTools:     StringSliceArg(out["allowed_tools"]),
		HideTools:        StringSliceArg(out["hide_tools"]),
		SystemDirectives: StringSliceArg(out["system_directives"]),
		ShortCircuitText: optStringArg(out, "short_circuit_text"),
		FinishResult:     out["finish_result"],
		RewrittenInput:   out["rewritten_input"],
		RewrittenOutput:  out["rewritten_output"],
		StatusCode:       IntArg(out, "status_code"),
		Hidden:           optBoolArg(out, "hidden"),
		TTLSeconds:       optFloatArg(out, "ttl_seconds"),
		IncludeHidden:    optBoolArg(out, "include_hidden"),
	}
	applyHookMapFields(&resp, out)
	applyHookPrincipals(&resp, out)
	return resp, nil
}

// applyHookMapFields fills drop_event, headers, state deltas, server state, scores, rewritten_messages, and payload onto resp.
func applyHookMapFields(resp *contract.HookResponse, out map[string]any) {
	// Apply explicit drop_event boolean flag when provided.
	if drop, ok := out["drop_event"].(bool); ok {
		resp.DropEvent = drop
	}
	resp.Headers = stringMapArg(out["headers"])
	resp.StateDelta = optMapArg(out, "state_delta")
	resp.ServerState = optMapArg(out, "server_state")
	resp.Scores = optMapArg(out, "scores")
	// Decode optional rewritten_messages array when returned by model hooks.
	if rawMsgs, ok := out["rewritten_messages"]; ok && rawMsgs != nil {
		var msgs []contract.Message
		if decodeViaJSON(rawMsgs, &msgs) {
			resp.RewrittenMessages = msgs
		}
	}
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

// dispatchModelDelta forwards only model text and reasoning within a provider call.
func dispatchModelDelta(active contract.ToolCallRequest, args map[string]any) (any, string, string) {
	// Ordinary units may not impersonate the model.
	if active.ModelEmit == nil {
		return nil, "denied", "model.delta requires a model provider"
	}
	kind, _ := args["type"].(string)
	text, ok := args["text"].(string)
	// Keep provider callbacks away from lifecycle and terminal events.
	if !ok || (kind != "text.delta" && kind != "reasoning.delta") {
		return nil, "error", "invalid model delta"
	}
	active.ModelEmit(contract.StreamEvent{Type: kind, Data: map[string]any{"text": text}})
	return nil, "", ""
}
