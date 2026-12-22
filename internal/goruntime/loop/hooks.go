// Package loop provides lifecycle hook dispatch, telemetry spans, permission/input guards, and effect application.
package loop

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"strings"

	"harnest.dev/harnest/internal/goruntime/contract"
)

// runTurnHook executes a lifecycle hook phase populated with turn state, server state, metadata, and agent identity.
func runTurnHook(ctx context.Context, cfg Config, st *turnState, phase, callID string, payload map[string]any) (contract.HookResponse, error) {
	// Skip hook dispatch cleanly when no HookExecutor is wired.
	if cfg.Hooks == nil {
		return contract.HookResponse{}, nil
	}
	req := contract.HookRequest{
		Phase:     phase,
		Framework: "harnest",
		AgentName: cfg.Agent.Name,
		CallID:    callID,
		Payload:   payload,
	}
	// Attach isolated clones of turn state maps so concurrent tool hooks remain race-free.
	if st != nil {
		req.InvocationID = st.runID
		req.SessionID = st.sessionID
		req.Principal = st.principal
		req.State = cloneMap(st.state)
		req.ServerState = cloneMap(st.serverState)
		req.Metadata = cloneMap(st.metadata)
	}
	return cfg.Hooks.RunPhase(ctx, req)
}

// runHook executes a lifecycle hook phase without an initialized turnState (such as pre-turn load errors).
func runHook(ctx context.Context, cfg Config, phase, runID, sessionID, callID string, principal contract.Principal, payload map[string]any) (contract.HookResponse, error) {
	// Skip hook dispatch cleanly when no HookExecutor is wired.
	if cfg.Hooks == nil {
		return contract.HookResponse{}, nil
	}
	return cfg.Hooks.RunPhase(ctx, contract.HookRequest{
		Phase:        phase,
		Framework:    "harnest",
		AgentName:    cfg.Agent.Name,
		InvocationID: runID,
		SessionID:    sessionID,
		CallID:       callID,
		Principal:    principal,
		Payload:      payload,
	})
}

// applyHookStateUpdates merges hook-returned StateDelta and ServerState mutations into turnState.
func applyHookStateUpdates(st *turnState, resp contract.HookResponse) {
	// Guard against nil turn state pointers.
	if st == nil {
		return
	}
	for k, v := range resp.StateDelta {
		st.state[k] = v
		st.stateDelta[k] = v
	}
	for k, v := range resp.ServerState {
		st.serverState[k] = v
	}
}

// wrapEventEmitter wraps emit with OutputPolicy filtering and on_event hook filtering.
func wrapEventEmitter(ctx context.Context, cfg Config, st *turnState, emit contract.EmitFunc) contract.EmitFunc {
	// Preserve nil emitters without wrapping.
	if emit == nil {
		return nil
	}
	policy := effectiveOutputPolicy(cfg)
	return func(ev contract.StreamEvent) {
		// Drop events prohibited by OutputPolicy before invoking hooks or caller emitters.
		if isEventSuppressedByPolicy(ev, policy) {
			return
		}
		ev = filterEventMetadata(ev, policy)
		// Run on_event hook filtering when a HookExecutor is configured.
		if cfg.Hooks != nil {
			payload := map[string]any{"type": ev.Type, "data": ev.Data}
			resp, err := runTurnHook(ctx, cfg, st, contract.PhaseOnEvent, "", payload)
			// Drop the event when the hook either sets DropEvent or returns ErrDropEvent.
			if errors.Is(err, contract.ErrDropEvent) || resp.DropEvent {
				return
			}
			// Apply hook-rewritten event data map when present so redaction/enrichment hooks take effect.
			if updated, ok := resp.Payload["data"].(map[string]any); ok {
				ev.Data = cloneMap(updated)
			}
		}
		emit(ev)
	}
}

// isEventSuppressedByPolicy checks OutputPolicy visibility flags for a streaming event.
func isEventSuppressedByPolicy(ev contract.StreamEvent, policy contract.OutputPolicy) bool {
	if ev.Type == "reasoning.delta" {
		return !policy.Thinking
	}
	if ev.Type == "tool.call" || ev.Type == "tool.result" {
		return !policy.ToolActivity
	}
	if strings.HasPrefix(ev.Type, "subagent.") {
		return !policy.SubagentMessages
	}
	// Hide decision result events in dot, bare underscore, and response-framed forms unless enabled.
	if isDecisionResultEvent(ev.Type) {
		return !policy.DecisionResults
	}
	return false
}

// isDecisionResultEvent reports whether evType identifies a decision result event across canonical event names.
func isDecisionResultEvent(evType string) bool {
	return evType == "decision.result" || evType == "decision_result" || evType == "response.decision_result"
}

// filterEventMetadata enforces AgentMetadataMode (suppress, normalized, or raw) on emitted event data maps.
func filterEventMetadata(ev contract.StreamEvent, policy contract.OutputPolicy) contract.StreamEvent {
	mode := policy.EffectiveAgentMetadataMode()
	// Leave payload untouched when raw mode is active or Data carries no keys.
	if mode == contract.AgentMetadataModeRaw || len(ev.Data) == 0 {
		return ev
	}
	_, hasMeta := ev.Data["agent_metadata"]
	_, hasRaw := ev.Data["raw_agent_metadata"]
	// Skip map cloning when neither metadata key appears on this event.
	if !hasMeta && !hasRaw {
		return ev
	}
	cp := cloneMap(ev.Data)
	// Suppress mode removes normalized agent_metadata along with raw metadata.
	if mode == contract.AgentMetadataModeSuppress {
		delete(cp, "agent_metadata")
	}
	// Normalized and suppress modes never surface raw_agent_metadata on emitted events.
	delete(cp, "raw_agent_metadata")
	ev.Data = cp
	return ev
}

// startSpan opens a telemetry span when TelemetryRecorder is configured, returning a no-op end callback otherwise.
func startSpan(ctx context.Context, rec contract.TelemetryRecorder, name string, attrs map[string]any) (context.Context, contract.TelemetrySpan) {
	if rec == nil {
		return ctx, noopSpan{}
	}
	spanCtx, span := rec.StartSpan(ctx, name, attrs)
	if span == nil {
		return spanCtx, noopSpan{}
	}
	return spanCtx, span
}

// noopSpan implements contract.TelemetrySpan with zero overhead when telemetry is disabled.
type noopSpan struct{}

// SetAttribute is a no-op when telemetry is disabled.
func (noopSpan) SetAttribute(string, any) {}

// RecordError is a no-op when telemetry is disabled.
func (noopSpan) RecordError(error) {}

// End is a no-op when telemetry is disabled.
func (noopSpan) End() {}

// filterHiddenTools removes any tool named in before_model HideTools from the active tool slice.
func filterHiddenTools(tools []contract.ToolSchema, hide []string) []contract.ToolSchema {
	// Keep full tool list when hook did not specify any tools to hide.
	if len(hide) == 0 {
		return tools
	}
	hideSet := make(map[string]struct{}, len(hide))
	for _, name := range hide {
		hideSet[name] = struct{}{}
	}
	out := make([]contract.ToolSchema, 0, len(tools))
	for _, tool := range tools {
		// Retain only tools not present in the hidden set.
		if _, blocked := hideSet[tool.Name]; !blocked {
			out = append(out, tool)
		}
	}
	return out
}

// appendSystemDirectives appends per-call hook system directives to base instructions without mutating session history.
func appendSystemDirectives(base string, directives []string) string {
	// Fast-path return when the hook supplied no transient directives.
	if len(directives) == 0 {
		return base
	}
	var parts []string
	// Keep existing base instructions first to preserve upstream prompt-cache prefixes.
	if strings.TrimSpace(base) != "" {
		parts = append(parts, base)
	}
	for _, d := range directives {
		trimmed := strings.TrimSpace(d)
		// Omit empty directive strings to avoid redundant blank lines.
		if trimmed != "" {
			parts = append(parts, trimmed)
		}
	}
	return strings.Join(parts, "\n\n")
}

// filterAllowedTools restricts active tools to the names returned by hook AllowedTools.
// A nil slice means no allowlist override; a non-nil empty slice denies all tools.
func filterAllowedTools(tools []contract.ToolSchema, allowed []string) []contract.ToolSchema {
	// Keep full tool list when hook did not specify an allowlist override.
	if allowed == nil {
		return tools
	}
	allowSet := make(map[string]struct{}, len(allowed))
	for _, name := range allowed {
		allowSet[name] = struct{}{}
	}
	out := make([]contract.ToolSchema, 0, len(tools))
	for _, tool := range tools {
		if _, ok := allowSet[tool.Name]; ok {
			out = append(out, tool)
		}
	}
	return out
}

// checkAgentPermissions verifies req.Principal.Claims grants every permission required by AgentSpec.Permissions.
func checkAgentPermissions(required []string, principal contract.Principal) error {
	// Allow invocation immediately when the agent declares no required permissions.
	if len(required) == 0 {
		return nil
	}
	granted := extractPrincipalPermissions(principal.Claims)
	for _, perm := range required {
		trimmed := strings.TrimSpace(perm)
		if trimmed == "" {
			continue
		}
		if _, ok := granted[trimmed]; !ok {
			return fmt.Errorf("missing required permission %q", trimmed)
		}
	}
	return nil
}

// extractPrincipalPermissions gathers permission/scope strings from Principal.Claims.
func extractPrincipalPermissions(claims map[string]any) map[string]struct{} {
	granted := make(map[string]struct{})
	// Inspect "permissions" plus OAuth2 "scopes" and space-delimited "scope" claim keys.
	for _, key := range []string{"permissions", "scopes", "scope"} {
		addClaimValues(granted, claims[key])
	}
	return granted
}

// addClaimValues normalizes []string, []any, or whitespace-delimited string claims into dst.
func addClaimValues(dst map[string]struct{}, raw any) {
	switch vals := raw.(type) {
	case []string:
		for _, v := range vals {
			dst[strings.TrimSpace(v)] = struct{}{}
		}
	case []any:
		for _, item := range vals {
			if s, ok := item.(string); ok && strings.TrimSpace(s) != "" {
				dst[strings.TrimSpace(s)] = struct{}{}
			}
		}
	case string:
		for _, token := range strings.Fields(vals) {
			dst[token] = struct{}{}
		}
	}
}

// validateInputSchema validates RunRequest.Input against AgentSpec.InputSchema when declared.
func validateInputSchema(schema map[string]any, input any) error {
	// Skip validation when the agent omits an inputSchema.
	if len(schema) == 0 {
		return nil
	}
	normalized, err := normalizeSchemaInput(schema, input)
	if err != nil {
		return err
	}
	return validateSchemaValue(schema, normalized, "$")
}

// normalizeSchemaInput JSON-normalizes input so Go structs and integer types match JSON Schema checks.
func normalizeSchemaInput(schema map[string]any, input any) (any, error) {
	// Parse string input as JSON when the schema expects a structured type.
	if s, ok := input.(string); ok {
		expected, _ := schema["type"].(string)
		if expected == "object" || expected == "array" {
			var parsed any
			if err := json.Unmarshal([]byte(s), &parsed); err != nil {
				return nil, fmt.Errorf("input is not valid JSON for %s schema: %w", expected, err)
			}
			return parsed, nil
		}
		return s, nil
	}
	raw, err := json.Marshal(input)
	if err != nil {
		return nil, fmt.Errorf("input cannot be marshaled for schema validation: %w", err)
	}
	var normalized any
	if err := json.Unmarshal(raw, &normalized); err != nil {
		return nil, err
	}
	return normalized, nil
}

// applyToolEffects dispatches deferred tasks and UI events emitted by a completed tool result.
func applyToolEffects(ctx context.Context, cfg Config, st *turnState, callID string, effects *contract.ToolEffects) {
	// Skip when no effects or callbacks are attached.
	if effects == nil || cfg.Callbacks == nil {
		return
	}
	for _, task := range effects.DeferTasks {
		// Propagate run and call correlation IDs when omitted by the tool.
		if task.RunID == "" {
			task.RunID = st.runID
		}
		if task.CallID == "" {
			task.CallID = callID
		}
		_, _ = cfg.Callbacks.DeferTask(ctx, task)
	}
	for _, ev := range effects.UIEvents {
		_ = cfg.Callbacks.EmitUI(ctx, ev)
	}
}

// hookErrorResult extracts a HookResponse error or Go error into a non-empty message.
func hookErrorMessage(resp contract.HookResponse, err error) string {
	if err != nil {
		return err.Error()
	}
	return resp.Error
}

// resolveToolPrincipal returns the active AgentRuntimePrincipal from hook override, context, or static Config.
func resolveToolPrincipal(ctx context.Context, cfg Config, st *turnState) (contract.AgentRuntimePrincipal, bool) {
	// Turn-level hook override takes highest priority for dynamic per-turn scoping.
	if st != nil && st.agentPrincipal != nil {
		return *st.agentPrincipal, true
	}
	// Ambient context principal overrides static config so per-request runtime identity is enforced.
	if ctxPrincipal := contract.AgentPrincipalFromContext(ctx); ctxPrincipal != nil {
		return *ctxPrincipal, true
	}
	// Fall back to the static Config.AgentPrincipal when no hook or context principal is set.
	if cfg.AgentPrincipal != nil {
		return *cfg.AgentPrincipal, true
	}
	return contract.AgentRuntimePrincipal{}, false
}

// isActiveAgentPrincipal reports whether p enforces runtime permissions (subject or explicit grants present),
// matching the fail-closed check used by mcp.Client.AuthorizeTool.
func isActiveAgentPrincipal(p contract.AgentRuntimePrincipal) bool {
	return strings.TrimSpace(p.Subject) != "" || len(p.Permissions) > 0
}

// hasToolPermission reports whether the caller or agent principal satisfies a tool or MCP permission string.
func hasToolPermission(ctx context.Context, perm string, cfg Config, st *turnState) bool {
	target := strings.TrimSpace(perm)
	// Allow tools without a declared permission requirement when called directly.
	if target == "" {
		return true
	}
	// Check explicit AgentRuntimePrincipal first so runtime permissions stay authoritative.
	if ap, ok := resolveToolPrincipal(ctx, cfg, st); ok {
		return ap.HasPermission(target)
	}
	// Fall back to caller Principal.Claims permissions/scopes when no AgentRuntimePrincipal is configured.
	if st != nil {
		granted := extractPrincipalPermissions(st.principal.Claims)
		_, ok := granted[target]
		return ok
	}
	return false
}

// boundToolPermission returns the trimmed permission string declared on binding, or "" when absent.
func boundToolPermission(binding ToolBinding) string {
	// Treat tools lacking Options or Permission as undeclared.
	if binding.Options == nil || binding.Options.Permission == nil {
		return ""
	}
	return strings.TrimSpace(*binding.Options.Permission)
}

// filterToolsByPermission hides bound tools denied by permissions, failing closed on undeclared permissions
// whenever an active AgentRuntimePrincipal is enforcing runtime grants.
func filterToolsByPermission(ctx context.Context, tools []contract.ToolSchema, cfg Config, st *turnState) []contract.ToolSchema {
	out := make([]contract.ToolSchema, 0, len(tools))
	for _, t := range tools {
		binding, bound := cfg.Tools[t.Name]
		// Retain non-bound tools (such as built-in skill loaders or subagents) unchanged.
		if !bound {
			out = append(out, t)
			continue
		}
		// Enforce exact grants or fail closed for undeclared permissions under an active agent principal.
		if checkBoundToolPermission(ctx, cfg, st, t.Name, binding, true) == "" {
			out = append(out, t)
		}
	}
	return out
}

// validateToolInputSchema checks tool arguments against InputSchema and reports unknown keys when forbidden.
func validateToolInputSchema(schema map[string]any, args map[string]any) error {
	// Skip validation when the tool declares no InputSchema.
	if len(schema) == 0 {
		return nil
	}
	normalized := map[string]any{}
	if args != nil {
		raw, err := json.Marshal(args)
		if err != nil {
			return fmt.Errorf("tool arguments cannot be marshaled: %w", err)
		}
		if err := json.Unmarshal(raw, &normalized); err != nil {
			return fmt.Errorf("tool arguments decode error: %w", err)
		}
	}
	if err := validateSchemaValue(schema, normalized, "$"); err != nil {
		return err
	}
	return checkUnknownToolArgs(schema, normalized)
}

// checkUnknownToolArgs provides repair guidance when additionalProperties=false rejects unexpected keys.
func checkUnknownToolArgs(schema map[string]any, args map[string]any) error {
	allowExtra, set := schema["additionalProperties"].(bool)
	if !set || allowExtra {
		return nil
	}
	props, _ := schema["properties"].(map[string]any)
	for k := range args {
		if _, ok := props[k]; !ok {
			return fmt.Errorf("unexpected argument %q; allowed keys are defined by schema properties", k)
		}
	}
	return nil
}

// validateToolOutputSchema validates a tool's returned output against ToolBinding.OutputSchema when declared.
func validateToolOutputSchema(schema map[string]any, out any) error {
	// Skip validation when no OutputSchema is attached to the tool binding.
	if len(schema) == 0 {
		return nil
	}
	raw, err := json.Marshal(out)
	if err != nil {
		return fmt.Errorf("tool output cannot be marshaled: %w", err)
	}
	var normalized any
	if err := json.Unmarshal(raw, &normalized); err != nil {
		return fmt.Errorf("tool output decode error: %w", err)
	}
	return validateSchemaValue(schema, normalized, "$")
}

// applyHookTurnMutations applies AgentPrincipal, HideTools, AllowedTools, and SystemDirectives from any hook response.
func applyHookTurnMutations(st *turnState, resp contract.HookResponse) {
	if st == nil {
		return
	}
	applyHookStateUpdates(st, resp)
	if resp.AgentPrincipal != nil {
		ap := *resp.AgentPrincipal
		st.agentPrincipal = &ap
	}
	st.tools = filterHiddenTools(st.tools, resp.HideTools)
	st.tools = filterAllowedTools(st.tools, resp.AllowedTools)
	st.baseInstr = appendSystemDirectives(st.baseInstr, resp.SystemDirectives)
}

// rewriteLastUserMessage replaces the latest input and revokes any model-only attachment override.
func rewriteLastUserMessage(st *turnState, rewritten any) {
	msg, ok := inputToMessage(rewritten)
	if !ok {
		return
	}
	// A replacement must not silently expose attachments removed by the hook.
	delete(st.modelContent, replaceLastUser(st.messages, msg))
	replaceLastUser(st.transcript, msg)
}

// replaceLastUser returns the rewritten index or a sentinel outside the model content map.
func replaceLastUser(msgs []contract.Message, replacement contract.Message) int {
	for i := len(msgs) - 1; i >= 0; i-- {
		// Tool results may follow the user input during a multi-step turn.
		if msgs[i].Role == "user" {
			msgs[i] = replacement
			return i
		}
	}
	return -1
}

// stringifyHookValue renders an arbitrary hook FinishResult/RewrittenOutput as text without dropping structured data.
func stringifyHookValue(val any) string {
	if s, ok := val.(string); ok {
		return s
	}
	raw, err := json.Marshal(val)
	if err != nil {
		return fmt.Sprint(val)
	}
	return string(raw)
}
