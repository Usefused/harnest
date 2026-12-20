// Hook, task, and cron execution helpers for the wazero WebAssembly executor.
package wasm

import (
	"context"
	"encoding/json"
	"strings"

	"harnest.dev/harnest/internal/goruntime/contract"
)

// ExecuteHook invokes a lifecycle hook unit inside the WASM module and maps its output to HookResponse.
func (e *Executor) ExecuteHook(ctx context.Context, req contract.HookRequest) (contract.HookResponse, error) {
	unitName := resolveUnitName(e.cfg.ModuleName, req.Phase)
	call := contract.ToolCallRequest{
		InvocationID: req.InvocationID,
		CallID:       req.CallID,
		SessionID:    req.SessionID,
		Name:         unitName,
		Input:        req.Payload,
		Principal:    req.Principal,
	}
	ctx = WithCallMetadata(ctx, CallMetadata{
		Framework: req.Framework,
		AgentName: req.AgentName,
		Metadata:  req.Metadata,
	})
	res, err := e.Execute(ctx, call)
	return mapWasmHookResult(res, err)
}

// ExecuteTask invokes a background task unit inside the WASM module with taskName and input.
func (e *Executor) ExecuteTask(ctx context.Context, taskName string, input map[string]any, call contract.ToolCallRequest) (contract.ToolCallResult, error) {
	call.Name = resolveUnitName(taskName, e.cfg.ModuleName)
	call.Input = input
	return e.Execute(ctx, call)
}

// ExecuteCron invokes a scheduled cron unit inside the WASM module with an empty input object.
func (e *Executor) ExecuteCron(ctx context.Context, cronName string, call contract.ToolCallRequest) (contract.ToolCallResult, error) {
	call.Name = resolveUnitName(cronName, e.cfg.ModuleName)
	call.Input = map[string]any{}
	return e.Execute(ctx, call)
}

// resolveUnitName picks the first non-blank identifier among preferred and fallback names.
func resolveUnitName(preferred, fallback string) string {
	// Prefer the explicit caller-supplied unit identifier when present.
	if trimmed := strings.TrimSpace(preferred); trimmed != "" {
		return trimmed
	}
	return strings.TrimSpace(fallback)
}

// mapWasmHookResult translates a WASM ToolCallResult into contract.HookResponse.
func mapWasmHookResult(res contract.ToolCallResult, err error) (contract.HookResponse, error) {
	// Propagate executor/transport errors without fabricating a hook response.
	if err != nil {
		return contract.HookResponse{}, err
	}
	// Surface hook-level execution errors via HookResponse.Error.
	if res.IsErr {
		return contract.HookResponse{Error: res.Error}, nil
	}
	out, ok := res.Output.(map[string]any)
	// Treat non-object outputs cleanly as a no-op hook response.
	if !ok {
		return contract.HookResponse{}, nil
	}
	resp := contract.HookResponse{
		ModelOverride:    firstString(out, "model_override"),
		Error:            firstString(out, "error"),
		AllowedTools:     stringSliceField(out["allowed_tools"]),
		HideTools:        stringSliceField(out["hide_tools"]),
		SystemDirectives: stringSliceField(out["system_directives"]),
		ShortCircuitText: optStringField(out, "short_circuit_text"),
		FinishResult:     out["finish_result"],
		RewrittenInput:   out["rewritten_input"],
		RewrittenOutput:  out["rewritten_output"],
		StatusCode:       intArg(out, "status_code"),
		Hidden:           optBoolField(out, "hidden"),
		TTLSeconds:       optFloatField(out, "ttl_seconds"),
		IncludeHidden:    optBoolField(out, "include_hidden"),
	}
	applyWasmHookMaps(&resp, out)
	applyWasmHookPrincipals(&resp, out)
	return resp, nil
}

// applyWasmHookMaps populates drop_event, headers, state deltas, scores, and payload onto resp.
func applyWasmHookMaps(resp *contract.HookResponse, out map[string]any) {
	// Preserve explicit drop_event flag when returned by the hook module.
	if drop, ok := out["drop_event"].(bool); ok {
		resp.DropEvent = drop
	}
	resp.Headers = stringMapField(out["headers"])
	resp.StateDelta = optMapField(out, "state_delta")
	resp.ServerState = optMapField(out, "server_state")
	resp.Scores = optMapField(out, "scores")
	// Prefer explicit nested payload map; otherwise expose the top-level output map.
	if payload, ok := out["payload"].(map[string]any); ok {
		resp.Payload = payload
	} else {
		resp.Payload = out
	}
}

// applyWasmHookPrincipals decodes optional caller and agent runtime principal objects onto resp.
func applyWasmHookPrincipals(resp *contract.HookResponse, out map[string]any) {
	// Decode caller auth principal when returned by authenticate hooks.
	if raw, ok := out["principal"]; ok && raw != nil {
		var p contract.HookPrincipal
		if decodeWasmJSON(raw, &p) {
			resp.Principal = &p
		}
	}
	// Decode agent runtime principal when returned by http_agent_principal hooks.
	if raw, ok := out["agent_principal"]; ok && raw != nil {
		var ap contract.AgentRuntimePrincipal
		if decodeWasmJSON(raw, &ap) {
			resp.AgentPrincipal = &ap
		}
	}
}

// decodeWasmJSON round-trips a dynamic JSON value into target and reports success.
func decodeWasmJSON(raw any, target any) bool {
	encoded, err := json.Marshal(raw)
	// Reject unserializable dynamic values cleanly.
	if err != nil {
		return false
	}
	return json.Unmarshal(encoded, target) == nil
}

// optStringField returns a pointer to key's string value when present.
func optStringField(m map[string]any, key string) *string {
	if v, ok := m[key].(string); ok {
		return &v
	}
	return nil
}

// optBoolField returns a pointer to key's bool value when present.
func optBoolField(m map[string]any, key string) *bool {
	if v, ok := m[key].(bool); ok {
		return &v
	}
	return nil
}

// optFloatField returns a pointer to key's numeric float64 value when present.
func optFloatField(m map[string]any, key string) *float64 {
	switch v := m[key].(type) {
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

// optMapField returns key's object map when present and non-nil.
func optMapField(m map[string]any, key string) map[string]any {
	if val, ok := m[key].(map[string]any); ok && val != nil {
		return val
	}
	return nil
}

// stringSliceField converts an untyped JSON array into a slice of strings.
func stringSliceField(raw any) []string {
	items, ok := raw.([]any)
	// Return nil cleanly when absent or not an array.
	if !ok || len(items) == 0 {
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

// stringMapField converts a JSON map of strings into map[string]string.
func stringMapField(raw any) map[string]string {
	m, ok := raw.(map[string]any)
	// Return nil cleanly when headers are absent or not an object.
	if !ok || len(m) == 0 {
		return nil
	}
	out := make(map[string]string, len(m))
	for k, v := range m {
		if s, isStr := v.(string); isStr {
			out[k] = s
		}
	}
	return out
}
