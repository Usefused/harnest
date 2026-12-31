// Package loop implements the event-sourced native Harnest turn loop and guardrails.
package loop

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"sort"
	"strings"
	"sync"
	"time"

	"harnest.dev/harnest/internal/agentir"
	"harnest.dev/harnest/internal/goruntime/contract"
	"harnest.dev/harnest/internal/goruntime/llm"
	"harnest.dev/harnest/internal/goruntime/skills"
	features "harnest.dev/harnest/internal/nativefeatures"
)

// batchAction captures whether tool execution finished or hit an interactive suspend boundary.
type batchAction struct {
	Outcomes         []toolOutcome
	Suspend          *contract.SuspendInfo
	SuspendIdx       int
	SuspendReason    string
	MidCallToolState map[string]any
	SubagentSuspend  *subagentSuspendState
	FailedCode       string
	FailedMsg        string
}

// executeToolBatch runs a step's tool calls concurrently up to maxToolConcurrency in deterministic order.
func executeToolBatch(ctx context.Context, cfg Config, st *turnState, calls []llm.ToolCall, startIdx int, prior []toolOutcome) batchAction {
	// Scan for interactive boundaries (approval or clientTool) sequentially at their exact slot before parallel dispatch.
	if boundaryIdx := findNextInteractiveIndex(cfg, st, calls, startIdx); boundaryIdx >= 0 {
		return handleInteractivePrefix(ctx, cfg, st, calls, startIdx, boundaryIdx, prior)
	}
	outs := make([]toolOutcome, len(calls))
	copy(outs, prior)
	runParallelSlice(ctx, cfg, st, calls, startIdx, len(calls), outs)
	// Hard-stop the turn immediately when any before_tool deny rule requested on_deny=end_run.
	if endIdx := findFirstEndRun(outs, startIdx, len(calls)); endIdx >= 0 {
		return batchAction{FailedCode: "policy_denied", FailedMsg: outs[endIdx].Err}
	}
	// Surface the earliest mid-call suspension emitted during parallel execution.
	if midIdx := findFirstMidCallSuspend(outs, startIdx, len(calls)); midIdx >= 0 {
		return buildMidCallSuspendAction(outs, midIdx)
	}
	return batchAction{Outcomes: outs}
}

// handleInteractivePrefix executes tools before an interactive boundary, then triggers suspend or continues if sync-resolved.
func handleInteractivePrefix(ctx context.Context, cfg Config, st *turnState, calls []llm.ToolCall, startIdx, boundaryIdx int, prior []toolOutcome) batchAction {
	outs := make([]toolOutcome, len(calls))
	copy(outs, prior)
	// Execute any preceding non-interactive tools deterministically before pausing at boundaryIdx.
	if boundaryIdx > startIdx {
		runParallelSlice(ctx, cfg, st, calls, startIdx, boundaryIdx, outs)
		if endIdx := findFirstEndRun(outs, startIdx, boundaryIdx); endIdx >= 0 {
			return batchAction{FailedCode: "policy_denied", FailedMsg: outs[endIdx].Err}
		}
		if midIdx := findFirstMidCallSuspend(outs, startIdx, boundaryIdx); midIdx >= 0 {
			return buildMidCallSuspendAction(outs, midIdx)
		}
	}
	tc := calls[boundaryIdx]
	binding, _ := st.lookupTool(cfg, tc.Name)
	// Try synchronous callbacks first if host provided an interactive resolver.
	resolved, outcome, suspend, failCode, failMsg := resolveInteractiveCall(ctx, cfg, st, tc, binding)
	if !resolved {
		return batchAction{Outcomes: outs, Suspend: suspend, SuspendIdx: boundaryIdx, SuspendReason: suspend.Reason}
	}
	if failCode != "" {
		return batchAction{FailedCode: failCode, FailedMsg: failMsg}
	}
	// Propagate mid-call suspension returned by an approved tool executor.
	if outcome.Result.Suspend != nil {
		outs[boundaryIdx] = outcome
		return buildMidCallSuspendAction(outs, boundaryIdx)
	}
	outs[boundaryIdx] = outcome
	// Continue with remaining tools in the batch after boundaryIdx resolved synchronously.
	if boundaryIdx+1 < len(calls) {
		return executeToolBatch(ctx, cfg, st, calls, boundaryIdx+1, outs)
	}
	return batchAction{Outcomes: outs}
}

// findFirstEndRun returns the lowest index in [start, end) whose outcome demands immediate turn termination.
func findFirstEndRun(outs []toolOutcome, start, end int) int {
	for i := start; i < end; i++ {
		if outs[i].EndRun {
			return i
		}
	}
	return -1
}

// findFirstMidCallSuspend returns the lowest index in [start, end) whose tool result requested suspension.
func findFirstMidCallSuspend(outs []toolOutcome, start, end int) int {
	for i := start; i < end; i++ {
		if outs[i].Result.Suspend != nil {
			return i
		}
	}
	return -1
}

// buildMidCallSuspendAction wraps a tool- or subagent-returned SuspendInfo with checkpoint metadata.
func buildMidCallSuspendAction(outs []toolOutcome, idx int) batchAction {
	info := *outs[idx].Result.Suspend
	suspendReason := "mid_call"
	// Preserve subagent suspension marker so Resume dispatches back to the child subagent Runnable.
	if outs[idx].SubagentSuspend != nil {
		suspendReason = "subagent_suspend"
		if info.Reason == "" {
			info.Reason = suspendReason
		}
	} else if info.Reason == "" {
		// Default reason to mid_call when the tool omitted an explicit suspension label.
		info.Reason = "mid_call"
	}
	info.Payload = withSuspendedCallIdentity(info.Payload, outs[idx].Call)
	return batchAction{
		Outcomes:         outs,
		Suspend:          &info,
		SuspendIdx:       idx,
		SuspendReason:    suspendReason,
		MidCallToolState: cloneMap(info.State),
		SubagentSuspend:  outs[idx].SubagentSuspend,
	}
}

// withSuspendedCallIdentity copies a unit's suspend payload and fills tool_name, call_id, and input from
// the suspended tool call, so mid-call approvals name the real tool (v0.5.1 PendingApproval.action)
// instead of a generic "approval" with empty arguments. Unit-supplied keys always win.
func withSuspendedCallIdentity(payload map[string]any, call llm.ToolCall) map[string]any {
	out := make(map[string]any, len(payload)+3)
	for k, v := range payload {
		out[k] = v
	}
	// Only backfill missing identity keys; units may deliberately set their own action label.
	if _, ok := out["tool_name"]; !ok && call.Name != "" {
		out["tool_name"] = call.Name
	}
	// Preserve an explicit unit call_id, otherwise correlate with the model's tool call ID.
	if _, ok := out["call_id"]; !ok && call.ID != "" {
		out["call_id"] = call.ID
	}
	_, hasArgs := out["arguments"]
	_, hasInput := out["input"]
	// Surface the model's arguments for the approval card unless the unit already provided some.
	if !hasArgs && !hasInput && call.Arguments != nil {
		out["input"] = call.Arguments
	}
	return out
}

// isClientToolBinding reports whether binding delegates execution to the client session, including private input tools.
func isClientToolBinding(binding ToolBinding) bool {
	// Private input is always collected by the client UI, even if an older descriptor omitted client_tool.
	return binding.Options != nil && (binding.Options.ClientTool || binding.Options.PrivateInput)
}

// findNextInteractiveIndex finds the earliest tool call in [startIdx, len) needing approval or client execution.
func findNextInteractiveIndex(cfg Config, st *turnState, calls []llm.ToolCall, startIdx int) int {
	for i := startIdx; i < len(calls); i++ {
		binding, ok := st.lookupTool(cfg, calls[i].Name)
		if !ok || binding.Options == nil {
			continue
		}
		// Pause sequentially before tools requiring approval, client execution, or private client input.
		if requiresApproval(binding.Options) || isClientToolBinding(binding) {
			return i
		}
	}
	return -1
}

// requiresApproval reports whether ToolOptionsSpec requires human confirmation before execution.
func requiresApproval(opts *agentir.ToolOptionsSpec) bool {
	if opts == nil || opts.Approval == nil {
		return false
	}
	return opts.Approval.RequiresApproval()
}

// resolveInteractiveCall checks tool permission, then approval before client execution so dual-flagged tools require confirmation first.
func resolveInteractiveCall(ctx context.Context, cfg Config, st *turnState, tc llm.ToolCall, binding ToolBinding) (bool, toolOutcome, *contract.SuspendInfo, string, string) {
	_, bound := st.lookupTool(cfg, tc.Name)
	// Reject unauthorized tools before requesting approval or delegating to the client session.
	if errMsg := checkBoundToolPermission(ctx, cfg, st, tc.Name, binding, bound); errMsg != "" {
		return true, toolOutcome{Call: tc, Result: contract.ToolCallResult{IsErr: true, Error: errMsg}, Err: errMsg}, nil, "", ""
	}
	// Reject durable: true on private_input tools so secrets are never written into durable replay journals.
	if isPrivateInputTool(binding) && binding.Options != nil && binding.Options.Durable {
		errMsg := fmt.Sprintf("tool %q cannot combine private_input with durable execution", tc.Name)
		return true, toolOutcome{Call: tc, Result: contract.ToolCallResult{IsErr: true, Error: errMsg}, Err: errMsg}, nil, "", ""
	}
	// Enforce approval gates prior to delegating execution to the client session.
	if requiresApproval(binding.Options) {
		return trySyncApproval(ctx, cfg, st, tc, binding)
	}
	return trySyncClientTool(ctx, cfg, st, tc)
}

// privateInputConfirmation replaces secret client-tool payloads so sensitive values never enter LLM history or transcripts.
const privateInputConfirmation = "Private input received (redacted)."

// isPrivateInputTool reports whether binding marks client-submitted values as private/secret.
func isPrivateInputTool(binding ToolBinding) bool {
	return binding.Options != nil && binding.Options.PrivateInput
}

// isDisallowedPrivateDurable reports whether a bound tool illegally combines private_input and durable replay.
func isDisallowedPrivateDurable(binding ToolBinding, bound bool) bool {
	return bound && isPrivateInputTool(binding) && binding.Options.Durable
}

// validateBoundToolInput validates arguments against InputSchema when bound is true.
func validateBoundToolInput(binding ToolBinding, bound bool, args map[string]any) string {
	if !bound {
		return ""
	}
	if err := ValidateToolInput(binding.Schema.InputSchema, args); err != nil {
		return err.Error()
	}
	return ""
}

// privateInputResponseText returns the configured safe response for a private_input tool or the default redacted confirmation.
func privateInputResponseText(binding ToolBinding) string {
	// Honor authored safe confirmation text when configured on the tool spec.
	if binding.Options != nil && binding.Options.PrivateInputResponse != nil {
		if txt := strings.TrimSpace(*binding.Options.PrivateInputResponse); txt != "" {
			return txt
		}
	}
	return privateInputConfirmation
}

// sanitizePrivateInputResult redacts secret client-tool output values before they reach model messages, transcripts, or events.
func sanitizePrivateInputResult(binding ToolBinding, res contract.ToolCallResult) contract.ToolCallResult {
	// Leave non-private tool results untouched.
	if !isPrivateInputTool(binding) {
		return res
	}
	// Strip output payloads on error as well so failed submissions cannot leak raw secret values.
	if res.IsErr {
		res.Output = nil
		return res
	}
	res.Output = privateInputResponseText(binding)
	return res
}

// approvalArgumentHash computes a deterministic SHA-256 hex digest of canonical JSON-encoded tool arguments.
func approvalArgumentHash(args map[string]any) string {
	// Encode empty/nil maps uniformly as "{}" so suspend and resume digests match reliably.
	if len(args) == 0 {
		sum := sha256.Sum256([]byte("{}"))
		return hex.EncodeToString(sum[:])
	}
	raw, err := json.Marshal(args)
	if err != nil {
		sum := sha256.Sum256([]byte(fmt.Sprint(args)))
		return hex.EncodeToString(sum[:])
	}
	sum := sha256.Sum256(raw)
	return hex.EncodeToString(sum[:])
}

// interpolateApprovalPrompt substitutes {arg} placeholders in template using values from args.
func interpolateApprovalPrompt(template string, args map[string]any) string {
	// Skip scanning when no placeholders or arguments exist.
	if len(args) == 0 || !strings.Contains(template, "{") {
		return template
	}
	out := template
	for k, v := range args {
		placeholder := "{" + k + "}"
		if strings.Contains(out, placeholder) {
			out = strings.ReplaceAll(out, placeholder, fmt.Sprint(v))
		}
	}
	return out
}

// trySyncClientTool invokes HarnessCallbacks.RequestClientTool or emits a client_tool suspension.
func trySyncClientTool(ctx context.Context, cfg Config, st *turnState, tc llm.ToolCall) (bool, toolOutcome, *contract.SuspendInfo, string, string) {
	binding, bound := st.lookupTool(cfg, tc.Name)
	// Reject unauthorized client tools immediately before invoking callbacks or suspending the run.
	if errMsg := checkBoundToolPermission(ctx, cfg, st, tc.Name, binding, bound); errMsg != "" {
		return true, toolOutcome{Call: tc, Result: contract.ToolCallResult{IsErr: true, Error: errMsg}, Err: errMsg}, nil, "", ""
	}
	if cfg.Callbacks != nil {
		res, err := cfg.Callbacks.RequestClientTool(ctx, contract.ClientToolRequest{
			SessionID: st.sessionID,
			RunID:     st.runID,
			CallID:    tc.ID,
			Name:      tc.Name,
			Input:     tc.Arguments,
		})
		if err == nil {
			return true, toolOutcome{Call: tc, Result: sanitizePrivateInputResult(binding, res)}, nil, "", ""
		}
		if !errors.Is(err, ErrSuspendPending) {
			return true, toolOutcome{Call: tc, Result: contract.ToolCallResult{IsErr: true, Error: err.Error()}, Err: err.Error()}, nil, "", ""
		}
	}
	contID := formatContinuationID("ct", st.runID, tc.ID)
	payload := map[string]any{
		"tool_name": tc.Name,
		"call_id":   tc.ID,
		"input":     tc.Arguments,
	}
	applyClientToolSuspendMetadata(payload, binding)
	return false, toolOutcome{}, &contract.SuspendInfo{
		Reason:         "client_tool",
		ContinuationID: contID,
		Message:        fmt.Sprintf("Client execution required for tool %q", tc.Name),
		Payload:        payload,
	}, "", ""
}

// applyClientToolSuspendMetadata attaches private-input markers, form schema, and timeout overrides onto a client-tool wait payload.
func applyClientToolSuspendMetadata(payload map[string]any, binding ToolBinding) {
	// Signal private input and its expected form schema to client UIs so secret entry can be masked and validated.
	if isPrivateInputTool(binding) {
		payload["private_input"] = true
		if len(binding.Schema.InputSchema) > 0 {
			payload["input_schema"] = binding.Schema.InputSchema
		}
	}
	// Propagate explicit client tool timeout into SuspendInfo payload for UI/host enforcement.
	if binding.Options != nil && binding.Options.ClientToolTimeoutSeconds != nil && *binding.Options.ClientToolTimeoutSeconds > 0 {
		payload["timeout_seconds"] = *binding.Options.ClientToolTimeoutSeconds
	}
}

// trySyncApproval invokes HarnessCallbacks.RequestApproval or emits an approval suspension.
func trySyncApproval(ctx context.Context, cfg Config, st *turnState, tc llm.ToolCall, binding ToolBinding) (bool, toolOutcome, *contract.SuspendInfo, string, string) {
	promptFallback := fmt.Sprintf("Approval required to execute tool %q", tc.Name)
	var approvalSpec *agentir.ApprovalSpec
	if binding.Options != nil {
		approvalSpec = binding.Options.Approval
	}
	promptMsg := interpolateApprovalPrompt(approvalSpec.PromptMessage(promptFallback), tc.Arguments)
	argHash := approvalArgumentHash(tc.Arguments)
	if cfg.Callbacks != nil {
		dec, err := cfg.Callbacks.RequestApproval(ctx, contract.ApprovalRequest{
			SessionID: st.sessionID,
			RunID:     st.runID,
			ToolName:  tc.Name,
			CallID:    tc.ID,
			Message:   promptMsg,
			Input:     tc.Arguments,
		})
		if err == nil {
			return handleApprovalDecision(ctx, cfg, st, tc, binding, dec.Approved, dec.Reason)
		}
		if !errors.Is(err, ErrSuspendPending) {
			return true, toolOutcome{}, nil, "approval_error", err.Error()
		}
	}
	contID := formatContinuationID("apr", st.runID, tc.ID)
	payload := map[string]any{
		"tool_name":     tc.Name,
		"call_id":       tc.ID,
		"input":         tc.Arguments,
		"argument_hash": argHash,
	}
	// Propagate explicit approval timeout into SuspendInfo payload for UI/host expiration.
	if binding.Options != nil && binding.Options.ApprovalTimeoutSeconds != nil && *binding.Options.ApprovalTimeoutSeconds > 0 {
		payload["timeout_seconds"] = *binding.Options.ApprovalTimeoutSeconds
	}
	return false, toolOutcome{}, &contract.SuspendInfo{
		Reason:         "approval",
		ContinuationID: contID,
		Message:        promptMsg,
		Payload:        payload,
	}, "", ""
}

// handleApprovalDecision runs the tool when approved or applies onDeny policy when rejected.
func handleApprovalDecision(ctx context.Context, cfg Config, st *turnState, tc llm.ToolCall, binding ToolBinding, approved bool, reason string) (bool, toolOutcome, *contract.SuspendInfo, string, string) {
	if approved {
		out := executeSingleTool(ctx, cfg, st, tc)
		return true, out, nil, "", ""
	}
	// Honor onDeny="end_run" by aborting the turn; default "tell_model" feeds denial back as tool error.
	if binding.Options != nil && binding.Options.OnDeny != nil && *binding.Options.OnDeny == "end_run" {
		msg := "tool approval denied"
		if reason != "" {
			msg = reason
		}
		return true, toolOutcome{}, nil, "approval_denied", msg
	}
	denyMsg := "Tool execution denied by user."
	if reason != "" {
		denyMsg = fmt.Sprintf("Tool execution denied: %s", reason)
	}
	return true, toolOutcome{
		Call:   tc,
		Result: contract.ToolCallResult{IsErr: true, Error: denyMsg, Output: denyMsg},
	}, nil, "", ""
}

// runParallelSlice executes calls[start:end] bounded by maxToolConcurrency while preserving slice order.
func runParallelSlice(ctx context.Context, cfg Config, st *turnState, calls []llm.ToolCall, start, end int, outs []toolOutcome) {
	limit := effectiveToolConcurrency(cfg.Agent)
	sem := make(chan struct{}, limit)
	var wg sync.WaitGroup
	for i := start; i < end; i++ {
		wg.Add(1)
		go func(idx int) {
			defer wg.Done()
			sem <- struct{}{}
			defer func() { <-sem }()
			outs[idx] = executeSingleTool(ctx, cfg, st, calls[idx])
		}(i)
	}
	wg.Wait()
}

// executeSingleTool keeps skill loads on the normal tool lifecycle and delegates nested agents separately.
func executeSingleTool(ctx context.Context, cfg Config, st *turnState, tc llm.ToolCall) toolOutcome {
	var out toolOutcome
	// Built-in loaders retain precedence over subagents with a conflicting name.
	if sub, ok := cfg.Subagents[tc.Name]; ok && !isSkillLoader(ctx, cfg, tc.Name) {
		out = executeSubagentTool(ctx, cfg, st, tc, sub)
	} else {
		out = executeBoundOrCallbackTool(ctx, cfg, st, tc)
	}
	recordExecutedTool(ctx, out)
	return out
}

// recordExecutedTool records completed non-error tool calls onto the turn ActiveRunTracker when present.
func recordExecutedTool(ctx context.Context, out toolOutcome) {
	// Skip failed or suspended tool calls so outcome learning reflects only completed executions.
	if out.Result.IsErr || out.Err != "" || out.Result.Suspend != nil {
		return
	}
	contract.ActiveRunTrackerFromContext(ctx).RecordTool(out.Call.Name)
}

// checkStepToolVisibility rejects hallucinated calls to tools hidden or excluded by before_model for the current step.
func checkStepToolVisibility(st *turnState, name string) string {
	// Skip step visibility checks when no turnState is attached.
	if st == nil {
		return ""
	}
	// Never execute a recursive scheduling request, even if the model guessed the tool name.
	if st.scheduled && name == contract.CronToolName {
		return "scheduled turns cannot manage schedules"
	}
	// Reject explicitly hidden tools even if the model ignored schema filtering.
	if st.stepHiddenTools[name] {
		return fmt.Sprintf("tool %q is hidden for this step", name)
	}
	// Reject tools absent from a non-nil before_model AllowedTools allowlist.
	if st.stepAllowedTools != nil && !st.stepAllowedTools[name] {
		return fmt.Sprintf("tool %q is not allowed for this step", name)
	}
	return ""
}

// executeBoundOrCallbackTool runs built-ins, bound tools and callbacks through the same checks and hooks.
func executeBoundOrCallbackTool(ctx context.Context, cfg Config, st *turnState, tc llm.ToolCall) toolOutcome {
	spanCtx, span := startSpan(ctx, cfg.Telemetry, "tool.execute", map[string]any{
		"tool":    tc.Name,
		"call_id": tc.ID,
	})
	defer span.End()

	// Block calls to tools hidden or disallowed by before_model, still honoring before_tool end_run hard-stops.
	if visErr := checkStepToolVisibility(st, tc.Name); visErr != "" {
		return blockHiddenOrEndRun(spanCtx, span, cfg, st, tc, visErr)
	}
	binding, bound := st.lookupTool(cfg, tc.Name)
	// Reject unauthorized tool calls at execution time even if hallucinated despite schema filtering.
	if errMsg := checkBoundToolPermission(spanCtx, cfg, st, tc.Name, binding, bound); errMsg != "" {
		return failToolOutcome(spanCtx, span, cfg, st, tc, errMsg)
	}
	// Unbound tools use the zero binding and cannot opt into replay.
	isDurable := binding.Options != nil && binding.Options.Durable
	// Reject durable: true combined with private_input so secrets are never persisted to replay journals.
	if isDisallowedPrivateDurable(binding, bound) {
		return blockedToolOutcome(span, tc, fmt.Sprintf("tool %q cannot combine private_input with durable execution", tc.Name))
	}
	jKey := durableJournalKey(tc)
	// Return cached durable output on replay hit before re-invoking side-effectful tools.
	if hit, ok := maybeDurableReplay(spanCtx, span, cfg, st.sessionID, jKey, isDurable); ok {
		return toolOutcome{Call: tc, Result: hit}
	}
	before := runBeforeToolHook(spanCtx, cfg, st, tc)
	// Do not fire on_tool_error when before_tool intentionally blocks a tool call.
	if before.errMsg != "" {
		return blockedOutcomeForAction(span, before.call, before.errMsg, before.endRun)
	}
	// A synthetic response skips the actual loader and cannot mark a skill as loaded.
	if before.shortCircuit != nil {
		return shortCircuitOutcome(before)
	}
	// Validate tool arguments against InputSchema before calling the executor so malformed calls get repair feedback.
	if schemaErr := validateBoundToolInput(binding, bound, before.call.Arguments); schemaErr != "" {
		return failToolOutcome(spanCtx, span, cfg, st, before.call, schemaErr)
	}
	callCtx, cancel := withToolTimeout(spanCtx, binding.Options)
	defer cancel()
	res, loaded, err := invokeToolExecutor(callCtx, cfg, st, before.call, binding, bound)
	out := finalizeToolOutcome(spanCtx, span, cfg, st, before.call, binding.OutputSchema, isDurable, jKey, res, err)
	// Defer the marker to ordered commit only if the load and after_tool both succeeded.
	if !out.Result.IsErr {
		out.LoadedSkill = loaded
	}
	return mergeHookDeltasIntoOutcome(out, before)
}

// checkBoundToolPermission enforces Authorizer or Options.Permission at call time and fails closed for undeclared permissions
// whenever an active AgentRuntimePrincipal is present (matching mcp.Client.AuthorizeTool).
func checkBoundToolPermission(ctx context.Context, cfg Config, st *turnState, name string, binding ToolBinding, bound bool) string {
	// Skip permission checks only for non-bound runtime tools (such as callbacks not in cfg.Tools).
	if !bound {
		return ""
	}
	// Delegate to binding.Authorizer under an active principal so dynamic MCP classifiers and static maps stay authoritative.
	if binding.Authorizer != nil {
		if ap, ok := resolveToolPrincipal(ctx, cfg, st); ok && isActiveAgentPrincipal(ap) {
			if err := binding.Authorizer(ctx, ap); err != nil {
				return err.Error()
			}
			return ""
		}
	}
	perm := boundToolPermission(binding)
	// When no permission is declared on a bound tool, fail closed if an active AgentRuntimePrincipal enforces grants.
	if perm == "" {
		if ap, ok := resolveToolPrincipal(ctx, cfg, st); ok && isActiveAgentPrincipal(ap) {
			return fmt.Sprintf("tool %q has no declared permission for active agent principal", name)
		}
		return ""
	}
	if hasToolPermission(ctx, perm, cfg, st) {
		return ""
	}
	return fmt.Sprintf("permission denied for tool %q (%s)", name, perm)
}

// blockedToolOutcome records telemetry and returns a failed toolOutcome without firing on_tool_error.
func blockedToolOutcome(span contract.TelemetrySpan, tc llm.ToolCall, errMsg string) toolOutcome {
	span.SetAttribute("is_error", true)
	span.SetAttribute("blocked_by_hook", true)
	return toolOutcome{Call: tc, Result: contract.ToolCallResult{IsErr: true, Error: errMsg}, Err: errMsg}
}

// blockHiddenOrEndRun checks before_tool for end_run hard-stops on hidden tools before falling back to visErr.
func blockHiddenOrEndRun(ctx context.Context, span contract.TelemetrySpan, cfg Config, st *turnState, tc llm.ToolCall, visErr string) toolOutcome {
	// Still evaluate before_tool so declarative on_deny=end_run rules terminate immediately even when hidden.
	if before := runBeforeToolHook(ctx, cfg, st, tc); before.endRun {
		return blockedOutcomeForAction(span, tc, before.errMsg, true)
	}
	return blockedToolOutcome(span, tc, visErr)
}

// blockedOutcomeForAction returns a hard-stop or soft-denial blocked outcome without firing on_tool_error.
func blockedOutcomeForAction(span contract.TelemetrySpan, tc llm.ToolCall, errMsg string, endRun bool) toolOutcome {
	out := blockedToolOutcome(span, tc, errMsg)
	// Promote to EndRun only when the blocking rule explicitly requested end_run termination.
	if endRun {
		out.EndRun = true
	}
	return out
}

// isEndRunPayload reports whether a hook denial payload explicitly requests hard turn termination.
func isEndRunPayload(payload map[string]any) bool {
	if len(payload) == 0 {
		return false
	}
	raw, ok := payload["on_deny"]
	return ok && strings.EqualFold(strings.TrimSpace(fmt.Sprint(raw)), "end_run")
}

// maybeDurableReplay returns a cached durable journal result when a matching replay entry exists.
func maybeDurableReplay(ctx context.Context, span contract.TelemetrySpan, cfg Config, sessionID, jKey string, isDurable bool) (contract.ToolCallResult, bool) {
	if !isDurable {
		return contract.ToolCallResult{}, false
	}
	hit, ok := checkDurableJournal(ctx, cfg, sessionID, jKey)
	if ok {
		span.SetAttribute("durable_hit", true)
	}
	return hit, ok
}

// shortCircuitOutcome converts a before_tool short-circuit action into a completed toolOutcome.
func shortCircuitOutcome(before beforeToolAction) toolOutcome {
	return toolOutcome{
		Call:             before.call,
		Result:           *before.shortCircuit,
		StateDelta:       before.stateDelta,
		ServerState:      before.serverState,
		HideTools:        before.hideTools,
		SystemDirectives: before.systemDirectives,
	}
}

// failToolOutcome records span errors, triggers on_tool_error, and returns a failed toolOutcome.
func failToolOutcome(ctx context.Context, span contract.TelemetrySpan, cfg Config, st *turnState, tc llm.ToolCall, errMsg string) toolOutcome {
	span.SetAttribute("is_error", true)
	_, _ = runTurnHook(ctx, cfg, st, contract.PhaseOnToolError, tc.ID, map[string]any{"tool": tc.Name, "error": errMsg})
	return toolOutcome{Call: tc, Result: contract.ToolCallResult{IsErr: true, Error: errMsg}, Err: errMsg}
}

// beforeToolAction carries mutations or short-circuits returned by before_tool without racing on turnState.
type beforeToolAction struct {
	call             llm.ToolCall
	errMsg           string
	endRun           bool
	shortCircuit     *contract.ToolCallResult
	stateDelta       map[string]any
	serverState      map[string]any
	hideTools        []string
	systemDirectives []string
}

// runBeforeToolHook executes the before_tool lifecycle hook and captures mutations for deterministic merging.
func runBeforeToolHook(ctx context.Context, cfg Config, st *turnState, tc llm.ToolCall) beforeToolAction {
	action := beforeToolAction{call: tc}
	resp, err := runTurnHook(ctx, cfg, st, contract.PhaseBeforeTool, tc.ID, map[string]any{
		"tool":  tc.Name,
		"input": tc.Arguments,
		// Populate "args" alongside "input" so Pack hooks written for sidecar/policy and native loops share one contract.
		"args": tc.Arguments,
	})
	if err != nil || resp.Error != "" {
		action.errMsg = hookErrorMessage(resp, err)
		action.endRun = isEndRunPayload(resp.Payload)
		return action
	}
	action.stateDelta = cloneMap(resp.StateDelta)
	action.serverState = cloneMap(resp.ServerState)
	action.hideTools = append([]string(nil), resp.HideTools...)
	action.systemDirectives = append([]string(nil), resp.SystemDirectives...)
	applyBeforeToolArgRewrite(&action, resp)
	// Allow before_tool to short-circuit execution with synthetic output.
	if resp.ShortCircuitText != nil {
		sc := contract.ToolCallResult{Output: *resp.ShortCircuitText}
		action.shortCircuit = &sc
	} else if resp.FinishResult != nil {
		sc := contract.ToolCallResult{Output: resp.FinishResult}
		action.shortCircuit = &sc
	}
	return action
}

// applyBeforeToolArgRewrite applies rewritten_input or Pack payload.modified_args onto the tool call arguments.
func applyBeforeToolArgRewrite(action *beforeToolAction, resp contract.HookResponse) {
	if rewritten, ok := resp.RewrittenInput.(map[string]any); ok {
		action.call.Arguments = cloneMap(rewritten)
		return
	}
	// Honor Pack before_tool modified_args payloads when RewrittenInput was not set directly.
	if modified, ok := resp.Payload["modified_args"].(map[string]any); ok {
		action.call.Arguments = cloneMap(modified)
	}
}

// mergeHookDeltasIntoOutcome merges before_tool mutations beneath after_tool mutations on one toolOutcome.
func mergeHookDeltasIntoOutcome(out toolOutcome, before beforeToolAction) toolOutcome {
	if len(before.stateDelta) > 0 {
		out.StateDelta = mergeMaps(before.stateDelta, out.StateDelta)
	}
	if len(before.serverState) > 0 {
		out.ServerState = mergeMaps(before.serverState, out.ServerState)
	}
	if len(before.hideTools) > 0 {
		out.HideTools = append(append([]string(nil), before.hideTools...), out.HideTools...)
	}
	if len(before.systemDirectives) > 0 {
		out.SystemDirectives = append(append([]string(nil), before.systemDirectives...), out.SystemDirectives...)
	}
	return out
}

// finalizeToolOutcome validates outputs before hooks or journaling.
func finalizeToolOutcome(ctx context.Context, span contract.TelemetrySpan, cfg Config, st *turnState, tc llm.ToolCall, outputSchema map[string]any, isDurable bool, jKey string, res contract.ToolCallResult, err error) toolOutcome {
	// Convert Go execution error into a tool error outcome for the model/doom-loop tracker.
	if err != nil {
		span.RecordError(err)
		span.SetAttribute("is_error", true)
		_, _ = runTurnHook(ctx, cfg, st, contract.PhaseOnToolError, tc.ID, map[string]any{"tool": tc.Name, "error": err.Error()})
		return toolOutcome{Call: tc, Result: contract.ToolCallResult{IsErr: true, Error: err.Error()}, Err: err.Error()}
	}
	if res.IsErr {
		span.SetAttribute("is_error", true)
		_, _ = runTurnHook(ctx, cfg, st, contract.PhaseOnToolError, tc.ID, map[string]any{"tool": tc.Name, "error": res.Error})
		return toolOutcome{Call: tc, Result: res, Err: res.Error}
	}
	if res.Suspend != nil {
		return toolOutcome{Call: tc, Result: res}
	}
	// Validate returned output against ToolSpec.OutputSchema before journaling or exposing to the model.
	if schemaErr := validateToolOutputSchema(outputSchema, res.Output); schemaErr != nil {
		return failToolOutcome(ctx, span, cfg, st, tc, schemaErr.Error())
	}
	out := applyAfterToolHook(ctx, cfg, st, tc, res)
	// Commit durable journal entry only after successful non-errored execution.
	if isDurable && !out.Result.IsErr {
		_ = putDurableJournal(ctx, cfg, st.sessionID, jKey, out.Result)
	}
	return out
}

// applyAfterToolHook runs after_tool and applies output rewrites, short-circuits, errors, and deferred mutations.
func applyAfterToolHook(ctx context.Context, cfg Config, st *turnState, tc llm.ToolCall, res contract.ToolCallResult) toolOutcome {
	out := toolOutcome{Call: tc, Result: res}
	resp, err := runTurnHook(ctx, cfg, st, contract.PhaseAfterTool, tc.ID, map[string]any{
		"tool": tc.Name,
		// The Go SDK reads input while pack hooks use args. Both see the executed arguments.
		"input":  tc.Arguments,
		"args":   tc.Arguments,
		"output": res.Output,
		// Populate "result" alongside "output" so Pack after_tool hooks share one payload contract across frameworks.
		"result": res.Output,
	})
	if err != nil || resp.Error != "" {
		errMsg := hookErrorMessage(resp, err)
		out.Result = contract.ToolCallResult{IsErr: true, Error: errMsg}
		out.Err = errMsg
		return out
	}
	out.StateDelta = cloneMap(resp.StateDelta)
	out.ServerState = cloneMap(resp.ServerState)
	out.HideTools = append([]string(nil), resp.HideTools...)
	out.SystemDirectives = append([]string(nil), resp.SystemDirectives...)
	applyAfterToolRewrite(&out, resp)
	return out
}

// applyAfterToolRewrite applies rewritten output, payload.rewritten_result, or short-circuit overrides.
func applyAfterToolRewrite(out *toolOutcome, resp contract.HookResponse) {
	if resp.RewrittenOutput != nil {
		out.Result.Output = resp.RewrittenOutput
	} else if rewritten, ok := resp.Payload["rewritten_result"]; ok && rewritten != nil {
		out.Result.Output = rewritten
	}
	if resp.ShortCircuitText != nil {
		out.Result.Output = *resp.ShortCircuitText
	} else if resp.FinishResult != nil {
		out.Result.Output = resp.FinishResult
	}
}

// withToolTimeout applies tool.options.timeoutSeconds when configured.
func withToolTimeout(ctx context.Context, opts *agentir.ToolOptionsSpec) (context.Context, context.CancelFunc) {
	if opts != nil && opts.TimeoutSeconds != nil && *opts.TimeoutSeconds > 0 {
		return context.WithTimeout(ctx, time.Duration(*opts.TimeoutSeconds)*time.Second)
	}
	return ctx, func() {}
}

// isSkillLoader identifies built-in tools without reserving their names in skill-free builds.
func isSkillLoader(ctx context.Context, cfg Config, name string) bool {
	if !features.Skills || (name != loadSkillToolName && name != loadSkillResourceToolName) {
		return false
	}
	return cfg.Skills != nil || len(sessionSkillsFromCtx(ctx)) > 0
}

// invokeToolExecutor dispatches validated calls and returns any full-skill marker alongside the result.
func invokeToolExecutor(ctx context.Context, cfg Config, st *turnState, tc llm.ToolCall, binding ToolBinding, bound bool) (contract.ToolCallResult, string, error) {
	// Resolve built-ins after visibility checks and before_tool argument rewrites.
	if isSkillLoader(ctx, cfg, tc.Name) {
		return executeLoadSkill(ctx, cfg, tc)
	}
	req := contract.ToolCallRequest{
		InvocationID: st.runID,
		CallID:       tc.ID,
		SessionID:    st.sessionID,
		Name:         tc.Name,
		Input:        tc.Arguments,
		Principal:    st.principal,
	}
	// Prefer an explicit executor over the host's generic tool callback.
	if bound && binding.Executor != nil {
		res, err := binding.Executor.Execute(ctx, req)
		return res, "", err
	}
	// Hosts may supply runtime tools without a static binding.
	if cfg.Callbacks != nil {
		res, err := cfg.Callbacks.CallTool(ctx, req)
		return res, "", err
	}
	return contract.ToolCallResult{}, "", fmt.Errorf("unknown tool %q", tc.Name)
}

// executeLoadSkill checks the effective skill argument before reading a document or resource.
func executeLoadSkill(ctx context.Context, cfg Config, tc llm.ToolCall) (contract.ToolCallResult, string, error) {
	name := extractSkillArg(tc.Arguments, "skill_name", "skill_id", "id")
	version := extractSkillArg(tc.Arguments, "version")
	path := extractSkillArg(tc.Arguments, "resource", "path")
	// Respect the canonical path parameter on the dedicated resource tool.
	resourceTool := tc.Name == loadSkillResourceToolName
	if resourceTool {
		path = extractSkillArg(tc.Arguments, "path", "resource")
	}
	// Serve matching per-session uploaded plugin skills before falling back to static/dynamic agent skills.
	if sessSkill, ok := findSessionSkill(ctx, name); ok {
		return loadSessionSkillContent(sessSkill, path, resourceTool)
	}
	// Both loaders are restricted to attached skills and registered sources.
	if cfg.Skills == nil || !isAllowedAgentSkill(ctx, cfg, name) {
		return contract.ToolCallResult{}, "", fmt.Errorf("skill %q is not enabled for this agent", name)
	}
	// A resource read has its own hook result but does not load the whole skill.
	if resourceTool || path != "" {
		res, err := cfg.Skills.LoadSkillResource(ctx, name, path, version)
		return contract.ToolCallResult{Output: res.Content}, "", err
	}
	// Explicit versions return the source document with its stable descriptor ID.
	if version != "" {
		doc, err := cfg.Skills.LoadSkill(ctx, name, version)
		return contract.ToolCallResult{Output: doc}, firstNonEmpty(doc.Descriptor.ID, name), err
	}
	loaded, err := cfg.Skills.Load(ctx, name)
	return contract.ToolCallResult{Output: loaded}, loaded.Name, err
}

// findSessionSkill locates a per-session uploaded plugin skill by name on ctx.
func findSessionSkill(ctx context.Context, name string) (contract.SessionSkill, bool) {
	trimmed := strings.TrimSpace(name)
	if trimmed == "" {
		return contract.SessionSkill{}, false
	}
	for _, s := range sessionSkillsFromCtx(ctx) {
		if s.Name == trimmed {
			return s, true
		}
	}
	return contract.SessionSkill{}, false
}

// loadSessionSkillContent returns either a single companion resource file or the full LoadedSkill payload for a session skill.
func loadSessionSkillContent(s contract.SessionSkill, relPath string, resourceTool bool) (contract.ToolCallResult, string, error) {
	if resourceTool || relPath != "" {
		content, ok := s.Resources[relPath]
		// Reject undeclared or missing companion resource paths cleanly.
		if !ok {
			return contract.ToolCallResult{}, "", fmt.Errorf("skill %q resource %q not found", s.Name, relPath)
		}
		return contract.ToolCallResult{Output: content}, "", nil
	}
	resNames := make([]string, 0, len(s.Resources))
	resCopy := make(map[string]string, len(s.Resources))
	for k, v := range s.Resources {
		resNames = append(resNames, k)
		resCopy[k] = v
	}
	sort.Strings(resNames)
	loaded := skills.LoadedSkill{
		Summary: skills.Summary{
			Name:        s.Name,
			Description: s.Description,
			Resources:   resNames,
		},
		Frontmatter: s.Frontmatter,
		Body:        s.Body,
		Resources:   resCopy,
	}
	return contract.ToolCallResult{Output: loaded}, s.Name, nil
}

// extractSkillArg reads the first non-empty string argument among candidate keys.
func extractSkillArg(args map[string]any, keys ...string) string {
	for _, k := range keys {
		// Return the earliest populated string parameter.
		if s, ok := args[k].(string); ok && strings.TrimSpace(s) != "" {
			return strings.TrimSpace(s)
		}
	}
	return ""
}

// isAllowedAgentSkill reports whether skillName matches an entry in cfg.Agent.Skills or an active AgentSummaries entry.
func isAllowedAgentSkill(ctx context.Context, cfg Config, skillName string) bool {
	// Reject blank skill names immediately.
	if strings.TrimSpace(skillName) == "" {
		return false
	}
	for _, declared := range cfg.Agent.Skills {
		// Direct match against IR-declared skill identifiers.
		if declared == skillName || declared == "*" {
			return true
		}
	}
	for _, summary := range cfg.Skills.AgentSummaries(ctx, cfg.Agent.Skills) {
		// Match resolved static skill names and dynamic SkillSource descriptor IDs/names.
		if summary.Name == skillName {
			return true
		}
	}
	return false
}

// executeSubagentTool invokes a nested subagent Runnable inheriting parent hooks and propagating suspensions.
func executeSubagentTool(ctx context.Context, cfg Config, st *turnState, tc llm.ToolCall, sub SubagentBinding) toolOutcome {
	// Guard against unbounded recursive subagent delegation chains.
	if subagentDepthFromContext(ctx) >= MaxSubagentDepth {
		errMsg := fmt.Sprintf("subagent %q exceeded MaxSubagentDepth (%d)", sub.Name, MaxSubagentDepth)
		return toolOutcome{Call: tc, Result: contract.ToolCallResult{IsErr: true, Error: errMsg}, Err: errMsg}
	}
	prompt, _ := tc.Arguments["input"].(string)
	if prompt == "" {
		prompt, _ = tc.Arguments["message"].(string)
	}
	childSessionID := ""
	// Derive an isolated child session ID so nested subagents never overwrite the parent checkpoint.
	if st.sessionID != "" {
		childSessionID = fmt.Sprintf("%s::sub:%s", st.sessionID, tc.ID)
	}
	emitEvent(st.emit, "subagent.message", map[string]any{"subagent": sub.Name, "call_id": tc.ID, "input": prompt})
	target := attachParentHooks(sub.Runnable, cfg.Hooks, cfg.OutputPolicy, cfg.AgentPrincipal)
	childCtx := withSubagentDepth(ctx, subagentDepthFromContext(ctx)+1)
	res, err := target.Run(childCtx, contract.RunRequest{
		RunID:     fmt.Sprintf("%s_%s", st.runID, tc.ID),
		SessionID: childSessionID,
		Input:     prompt,
		State:     cloneMap(st.state),
		Principal: st.principal,
	}, st.emit)
	return convertSubagentResult(tc, sub.Name, childSessionID, res, err)
}

// convertSubagentResult translates a subagent RunResult into a toolOutcome, preserving suspensions intact.
func convertSubagentResult(tc llm.ToolCall, subName, childSessionID string, res contract.RunResult, err error) toolOutcome {
	if err != nil {
		return toolOutcome{Call: tc, Result: contract.ToolCallResult{IsErr: true, Error: err.Error()}, Err: err.Error()}
	}
	if res.Status == contract.StatusFailed {
		return toolOutcome{Call: tc, Result: contract.ToolCallResult{IsErr: true, Error: res.ErrorMessage}, Err: res.ErrorMessage}
	}
	// Propagate subagent approval or client-tool suspensions cleanly so the parent suspends instead of failing.
	if res.Status == contract.StatusSuspended && res.Suspend != nil {
		info := *res.Suspend
		return toolOutcome{
			Call:   tc,
			Result: contract.ToolCallResult{Suspend: &info},
			SubagentSuspend: &subagentSuspendState{
				Name:                subName,
				ChildSessionID:      childSessionID,
				ChildContinuationID: info.ContinuationID,
				ChildState:          cloneMap(info.State),
			},
			StateDelta: cloneMap(res.StateDelta),
		}
	}
	out := any(res.Text)
	// Prefer structured output when the subagent produced a typed Output payload.
	if res.Output != nil {
		out = res.Output
	}
	// Return StateDelta on the outcome so parallel tool execution stays race-free on st.
	return toolOutcome{
		Call:       tc,
		Result:     contract.ToolCallResult{Output: out},
		StateDelta: cloneMap(res.StateDelta),
	}
}

// durableJournalKey computes a stable cache key combining tool name, call ID, and canonical argument hash.
func durableJournalKey(tc llm.ToolCall) string {
	rawArgs, _ := json.Marshal(tc.Arguments)
	sum := sha256.Sum256(rawArgs)
	return fmt.Sprintf("durable:%s:%s:%s", tc.Name, tc.ID, hex.EncodeToString(sum[:8]))
}

// checkDurableJournal looks up a previously committed durable tool result via Callbacks or Store.
func checkDurableJournal(ctx context.Context, cfg Config, sessionID, key string) (contract.ToolCallResult, bool) {
	if sessionID == "" {
		return contract.ToolCallResult{}, false
	}
	var raw any
	var found bool
	var err error
	if cfg.Callbacks != nil {
		raw, found, err = cfg.Callbacks.GetJournal(ctx, sessionID, key)
	} else if cfg.Store != nil {
		raw, found, err = cfg.Store.GetJournal(ctx, sessionID, key)
	}
	if err != nil || !found {
		return contract.ToolCallResult{}, false
	}
	encoded, err := json.Marshal(raw)
	if err != nil {
		return contract.ToolCallResult{}, false
	}
	var res contract.ToolCallResult
	if err := json.Unmarshal(encoded, &res); err != nil {
		return contract.ToolCallResult{}, false
	}
	return res, true
}

// putDurableJournal persists a successful durable tool result via Callbacks or Store.
func putDurableJournal(ctx context.Context, cfg Config, sessionID, key string, res contract.ToolCallResult) error {
	if sessionID == "" {
		return nil
	}
	if cfg.Callbacks != nil {
		return cfg.Callbacks.PutJournal(ctx, sessionID, key, res)
	}
	if cfg.Store != nil {
		return cfg.Store.PutJournal(ctx, sessionID, key, res)
	}
	return nil
}

// observe updates consecutive failing tool-call tracking and returns ("", false) | ("nudge", true) | ("abort", true).
func (d *doomTracker) observe(outs []toolOutcome) string {
	if d.threshold <= 0 {
		return ""
	}
	for _, out := range outs {
		if !out.Result.IsErr {
			d.reset()
			continue
		}
		sig := toolCallSignature(out.Call)
		if sig == d.lastSig {
			d.count++
		} else {
			d.lastSig = sig
			d.count = 1
			d.nudged = false
		}
	}
	if d.count < d.threshold {
		return ""
	}
	// Inject one steering nudge on first threshold hit; abort cleanly if the identical failure repeats.
	if !d.nudged {
		d.nudged = true
		return "nudge"
	}
	return "abort"
}

// reset clears consecutive failure counters after any successful tool execution.
func (d *doomTracker) reset() {
	d.lastSig = ""
	d.count = 0
	d.nudged = false
}

// toolCallSignature builds a canonical signature string for doom-loop comparison.
func toolCallSignature(tc llm.ToolCall) string {
	raw, _ := json.Marshal(tc.Arguments)
	return tc.Name + ":" + string(raw)
}

// formatToolOutput converts a ToolCallResult into string text for LLM tool messages.
func formatToolOutput(res contract.ToolCallResult) string {
	if res.IsErr && res.Error != "" {
		return fmt.Sprintf("error: %s", res.Error)
	}
	if s, ok := res.Output.(string); ok {
		return s
	}
	raw, err := json.Marshal(res.Output)
	if err != nil {
		return fmt.Sprint(res.Output)
	}
	return string(raw)
}

// formatContinuationID constructs a bounded URL-safe [A-Za-z0-9_-] continuation identifier from prefix, runID, and callID.
func formatContinuationID(prefix, runID, callID string) string {
	safeRun := sanitizeURLToken(runID)
	safeCall := sanitizeURLToken(callID)
	// Fall back to a deterministic digest token when the provider omitted or produced an empty call ID.
	if safeCall == "" {
		sum := sha256.Sum256([]byte(callID))
		safeCall = hex.EncodeToString(sum[:6])
	}
	combined := fmt.Sprintf("%s_%s_%s", prefix, safeRun, safeCall)
	// Bound continuation IDs under 190 bytes with a collision-resistant hash suffix for strict proxy path limits.
	if len(combined) > 190 {
		sum := sha256.Sum256([]byte(prefix + ":" + runID + ":" + callID))
		return combined[:176] + "_" + hex.EncodeToString(sum[:6])
	}
	return combined
}

// sanitizeURLToken retains [A-Za-z0-9_-] characters verbatim and normalizes all other runes to underscores.
func sanitizeURLToken(raw string) string {
	var b strings.Builder
	b.Grow(len(raw))
	for _, r := range raw {
		// Keep URL-path-safe ASCII identifier characters unchanged so standard OpenAI/UUID IDs remain identical.
		if isURLSafeIdentifierRune(r) {
			b.WriteRune(r)
		} else {
			b.WriteByte('_')
		}
	}
	return b.String()
}

// isURLSafeIdentifierRune reports whether r is an ASCII letter, digit, underscore, or hyphen.
func isURLSafeIdentifierRune(r rune) bool {
	// Accept uppercase and lowercase ASCII letters.
	if (r >= 'a' && r <= 'z') || (r >= 'A' && r <= 'Z') {
		return true
	}
	return (r >= '0' && r <= '9') || r == '_' || r == '-'
}
