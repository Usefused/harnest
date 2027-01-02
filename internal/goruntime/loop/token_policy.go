// Package loop implements non-destructive TokenPolicy request reduction, dry-run reporting, and budget enforcement.
package loop

import (
	"context"
	"encoding/json"
	"fmt"

	"harnest.dev/harnest/internal/goruntime/contract"
	"harnest.dev/harnest/internal/goruntime/llm"
)

// truncatedToolSuffix marks tool output content trimmed by TokenPolicy.MaxToolResultChars.
const truncatedToolSuffix = "…[truncated]"

// applyTokenPolicy runs non-destructive reductions, estimates prompt tokens, and enforces TokenPolicy limits.
func applyTokenPolicy(
	ctx context.Context,
	policy *contract.TokenPolicy,
	msgs []contract.Message,
	tools []contract.ToolSchema,
	sessionID string,
) ([]contract.Message, []contract.ToolSchema, contract.TokenReport, error) {
	return applyTokenPolicyForAgent(ctx, policy, msgs, tools, "", sessionID)
}

// applyTokenPolicyForAgent applies a resolved TokenPolicy for one model call and agent identity.
func applyTokenPolicyForAgent(
	ctx context.Context,
	policy *contract.TokenPolicy,
	msgs []contract.Message,
	tools []contract.ToolSchema,
	agentName string,
	sessionID string,
) ([]contract.Message, []contract.ToolSchema, contract.TokenReport, error) {
	// Skip reduction and reporting when no active TokenPolicy is configured.
	if policy == nil || !policy.IsEnabled() {
		return msgs, tools, contract.TokenReport{}, nil
	}
	if err := policy.Validate(); err != nil {
		return msgs, tools, contract.TokenReport{}, err
	}
	report := newTokenPolicyReport(agentName, policy)
	outMsgs := cloneMessages(msgs)
	outTools := append([]contract.ToolSchema(nil), tools...)

	var err error
	outMsgs, outTools, err = reduceTokenPolicyInputs(ctx, policy, outMsgs, outTools, &report)
	if err != nil {
		err = failTokenPolicy(ctx, policy, &report, "error", err)
		return nil, nil, report, err
	}
	if err := estimatePolicyInputCount(ctx, policy, outMsgs, outTools, &report); err != nil {
		err = failTokenPolicy(ctx, policy, &report, "error", err)
		return nil, nil, report, err
	}
	if err := checkModelCallAdmission(ctx, policy, &report); err != nil {
		err = failTokenPolicy(ctx, policy, &report, "blocked", err)
		return outMsgs, outTools, report, err
	}
	if err := enforcePolicyPromptLimits(ctx, policy, &outMsgs, &outTools, &report, sessionID, agentName); err != nil {
		err = failTokenPolicy(ctx, policy, &report, "blocked", err)
		return outMsgs, outTools, report, err
	}
	if err := enforcePolicyModelCalls(ctx, policy, &report, agentName, sessionID); err != nil {
		err = failTokenPolicy(ctx, policy, &report, "blocked", err)
		return outMsgs, outTools, report, err
	}
	report.Phase = "before"
	notifyTokenObserver(ctx, policy, report)
	return outMsgs, outTools, report, nil
}

// newTokenPolicyReport builds the initial before-phase report for one agent call.
func newTokenPolicyReport(agentName string, policy *contract.TokenPolicy) contract.TokenReport {
	return contract.TokenReport{
		AgentName:           agentName,
		Phase:               "before",
		MaxInputTokens:      policy.MaxInputTokens,
		MaxOutputTokens:     policy.MaxOutputTokens,
		ContextWindow:       policy.ContextWindow,
		ReserveOutputTokens: policy.EffectiveReserveOutputTokens(),
		DryRun:              policy.DryRun,
	}
}

// failTokenPolicy records the terminal phase, notifies observers, and returns err.
func failTokenPolicy(ctx context.Context, policy *contract.TokenPolicy, report *contract.TokenReport, phase string, err error) error {
	report.Phase = phase
	notifyTokenObserver(ctx, policy, *report)
	return err
}

// reduceTokenPolicyInputs applies truncation, turn limiting, tool selection, and request transform in order.
func reduceTokenPolicyInputs(ctx context.Context, policy *contract.TokenPolicy, msgs []contract.Message, tools []contract.ToolSchema, report *contract.TokenReport) ([]contract.Message, []contract.ToolSchema, error) {
	msgs, report.TruncatedToolResults = truncateToolResults(msgs, policy.MaxToolResultChars, &report.Actions)
	msgs, report.DroppedMessages = keepRecentTurns(msgs, policy.KeepRecentTurns, &report.Actions)
	tools, err := applyToolSelector(ctx, policy.ToolSelector, msgs, tools, report)
	// Abort before dialing the model when a custom ToolSelector fails.
	if err != nil {
		return nil, nil, err
	}
	return applyRequestTransform(ctx, policy.RequestTransform, msgs, tools, report)
}

// estimatePolicyInputCount estimates prompt tokens with a custom counter when configured.
func estimatePolicyInputCount(ctx context.Context, policy *contract.TokenPolicy, msgs []contract.Message, tools []contract.ToolSchema, report *contract.TokenReport) error {
	count, err := estimatePromptTokenCount(ctx, policy, msgs, tools)
	if err != nil {
		return err
	}
	report.EstimatedInputTokens = count.Tokens
	report.InputTokensEstimated = count.Estimated
	return nil
}

// checkModelCallAdmission rejects max_model_calls without invocation or scoped budget state.
func checkModelCallAdmission(ctx context.Context, policy *contract.TokenPolicy, report *contract.TokenReport) error {
	// max_model_calls requires invocation or scoped state, mirroring Python token_runtime admission.
	if policy.MaxModelCalls <= 0 || contract.TokenBudgetStateFromContext(ctx) != nil {
		return nil
	}
	report.Phase = "blocked"
	return &contract.TokenPolicyError{Message: "max_model_calls requires a Harnest invocation or token_policy_scope"}
}

// enforcePolicyPromptLimits applies OnExceed behavior when input or context_window limits are exceeded.
func enforcePolicyPromptLimits(
	ctx context.Context,
	policy *contract.TokenPolicy,
	msgs *[]contract.Message,
	tools *[]contract.ToolSchema,
	report *contract.TokenReport,
	sessionID, agentName string,
) error {
	reserve := policy.EffectiveReserveOutputTokens()
	inputExceeded := policy.MaxInputTokens > 0 && report.EstimatedInputTokens > policy.MaxInputTokens
	contextExceeded := policy.ContextWindow > 0 && report.EstimatedInputTokens+reserve > policy.ContextWindow
	if !inputExceeded && !contextExceeded {
		return nil
	}
	reducedMsgs, reducedTools, updated, err := enforcePromptExceed(ctx, policy, *msgs, *tools, *report, sessionID, inputExceeded, contextExceeded)
	*msgs, *tools, *report = reducedMsgs, reducedTools, updated
	if err == nil {
		return nil
	}
	report.ModelCalls = currentModelCalls(ctx, agentName)
	report.Phase = "blocked"
	if budgetErr, ok := err.(*contract.TokenBudgetExceededError); ok {
		budgetErr.Report = *report
	}
	return err
}

// enforcePolicyModelCalls accounts one model call and returns a budget error when the limit blocks it.
func enforcePolicyModelCalls(ctx context.Context, policy *contract.TokenPolicy, report *contract.TokenReport, agentName, sessionID string) error {
	calls, callExceeded := accountModelCall(ctx, policy, agentName)
	report.ModelCalls = calls
	if !callExceeded {
		return nil
	}
	report.Exceeded = true
	report.Actions = append(report.Actions, "max_model_calls_exceeded")
	if !policy.EnforcementEnabled() || policy.DryRun || policy.OnExceed == "warn" {
		return nil
	}
	report.Phase = "blocked"
	return &contract.TokenBudgetExceededError{
		Kind:      "model_calls",
		Limit:     policy.MaxModelCalls,
		Actual:    calls,
		SessionID: sessionID,
		Report:    *report,
	}
}

// enforcePromptExceed applies OnExceed behavior for MaxInputTokens and context_window violations.
func enforcePromptExceed(
	ctx context.Context,
	policy *contract.TokenPolicy,
	msgs []contract.Message,
	tools []contract.ToolSchema,
	report contract.TokenReport,
	sessionID string,
	inputExceeded, contextExceeded bool,
) ([]contract.Message, []contract.ToolSchema, contract.TokenReport, error) {
	report.Exceeded = true
	if inputExceeded {
		report.Actions = append(report.Actions, "max_input_tokens_exceeded")
	}
	if contextExceeded {
		report.Actions = append(report.Actions, "max_context_window_exceeded")
	}
	// DryRun and observe-only policies surface violations without stopping or reducing the request.
	if !policy.EnforcementEnabled() || policy.DryRun {
		return msgs, tools, report, nil
	}
	switch policy.OnExceed {
	case "warn":
		report.Actions = append(report.Actions, "on_exceed_warn")
		return msgs, tools, report, nil
	case "truncate", "compact":
		return reduceToBudget(ctx, msgs, tools, policy, report, sessionID, promptReductionLimit(policy))
	default:
		return msgs, tools, report, promptBudgetError(policy, report, sessionID, inputExceeded, contextExceeded)
	}
}

// promptBudgetError builds the highest-priority budget error for the violated prompt limits.
func promptBudgetError(
	policy *contract.TokenPolicy,
	report contract.TokenReport,
	sessionID string,
	inputExceeded, contextExceeded bool,
) *contract.TokenBudgetExceededError {
	// Input budget takes precedence over context_window, matching Python violation ordering.
	if inputExceeded || !contextExceeded {
		return &contract.TokenBudgetExceededError{
			Kind:      "input",
			Limit:     policy.MaxInputTokens,
			Actual:    report.EstimatedInputTokens,
			SessionID: sessionID,
			Report:    report,
		}
	}
	return &contract.TokenBudgetExceededError{
		Kind:      "context_window",
		Limit:     policy.ContextWindow,
		Actual:    report.EstimatedInputTokens + policy.EffectiveReserveOutputTokens(),
		SessionID: sessionID,
		Report:    report,
	}
}

// promptReductionLimit returns the tightest configured prompt ceiling after reserving output capacity.
func promptReductionLimit(policy *contract.TokenPolicy) int {
	limit := 0
	if policy.MaxInputTokens > 0 {
		limit = policy.MaxInputTokens
	}
	if policy.ContextWindow > 0 {
		candidate := policy.ContextWindow - policy.EffectiveReserveOutputTokens()
		if limit == 0 || candidate < limit {
			limit = candidate
		}
	}
	return limit
}

// reduceToBudget trims whole exchanges and rejects a request whose required suffix cannot fit.
func reduceToBudget(
	ctx context.Context,
	msgs []contract.Message,
	tools []contract.ToolSchema,
	policy *contract.TokenPolicy,
	report contract.TokenReport,
	sessionID string,
	limit int,
) ([]contract.Message, []contract.ToolSchema, contract.TokenReport, error) {
	// Compact mode prefers shortening tool output over removing history.
	if policy.OnExceed == "compact" {
		var count int
		msgs, count = truncateToolResults(msgs, 512, &report.Actions)
		report.TruncatedToolResults += count
	}
	trimmed, dropped := trimMessagesToTokenBudget(msgs, tools, limit)
	report.DroppedMessages += dropped
	count, err := estimatePromptTokenCount(ctx, policy, trimmed, tools)
	if err != nil {
		return nil, nil, report, err
	}
	report.EstimatedInputTokens = count.Tokens
	report.InputTokensEstimated = count.Estimated
	report.Actions = append(report.Actions, fmt.Sprintf("on_exceed_%s:%d", policy.OnExceed, dropped))
	reserve := policy.EffectiveReserveOutputTokens()
	inputStill := policy.MaxInputTokens > 0 && report.EstimatedInputTokens > policy.MaxInputTokens
	contextStill := policy.ContextWindow > 0 && report.EstimatedInputTokens+reserve > policy.ContextWindow
	// The system prefix, tools and active input may exceed the budget on their own.
	if inputStill || contextStill {
		return nil, nil, report, promptBudgetError(policy, report, sessionID, inputStill, contextStill)
	}
	return trimmed, tools, report, nil
}

// trimMessagesToTokenBudget removes whole exchanges without repeatedly copying or recounting the prefix.
func trimMessagesToTokenBudget(msgs []contract.Message, tools []contract.ToolSchema, limit int) ([]contract.Message, int) {
	prefix := leadingSystemCount(msgs)
	start := prefix
	chars := promptChars(msgs, tools)
	// Never split the newest exchange or leave a response detached from its call.
	for start < len(msgs) && (chars+3)/4 > limit {
		end, _ := exchangeEnd(msgs, start)
		// Let the caller report an impossible limit instead of dropping the final input.
		if end == len(msgs) {
			break
		}
		chars -= totalMessageChars(msgs[start:end])
		start = end
	}
	return append(msgs[:prefix:prefix], msgs[start:]...), start - prefix
}

// estimatePromptTokenCount uses a custom CountTokens callback when configured, otherwise the character estimator.
func estimatePromptTokenCount(ctx context.Context, policy *contract.TokenPolicy, msgs []contract.Message, tools []contract.ToolSchema) (contract.TokenCount, error) {
	if policy != nil && policy.CountTokens != nil {
		count, err := policy.CountTokens(ctx, cloneMessages(msgs), append([]contract.ToolSchema(nil), tools...))
		if err != nil {
			return contract.TokenCount{}, fmt.Errorf("token policy count_tokens: %w", err)
		}
		if count.Tokens < 0 {
			return contract.TokenCount{}, &contract.TokenPolicyError{Message: "count_tokens must return a non-negative token count"}
		}
		return count, nil
	}
	return contract.TokenCount{Tokens: estimatePromptTokens(msgs, tools), Estimated: true}, nil
}

// accountModelCall records one model attempt and reports whether MaxModelCalls was exceeded.
func accountModelCall(ctx context.Context, policy *contract.TokenPolicy, agentName string) (int, bool) {
	limit := policy.MaxModelCalls
	state := contract.TokenBudgetStateFromContext(ctx)
	// Without shared state each direct call behaves like Python's ephemeral single-call budget.
	if state == nil {
		return 1, false
	}
	block := limit > 0 && policy.EnforcementEnabled() && !policy.DryRun && policy.OnExceed != "warn"
	count, rejected := state.ReserveModelCall(agentName, limit, block)
	if rejected {
		return count, true
	}
	return count, limit > 0 && count > limit
}

// currentModelCalls returns the admitted model call count without reserving a new attempt.
func currentModelCalls(ctx context.Context, agentName string) int {
	state := contract.TokenBudgetStateFromContext(ctx)
	if state == nil {
		return 0
	}
	return state.Calls(agentName)
}

// notifyTokenObserver delivers a content-free report, swallowing observer panics like Python's observe helpers.
func notifyTokenObserver(ctx context.Context, policy *contract.TokenPolicy, report contract.TokenReport) {
	// Respect disabled observation and missing observers without altering enforcement.
	if policy == nil || policy.Observer == nil || !policy.ObservationEnabled() {
		return
	}
	defer func() {
		_ = recover()
	}()
	policy.Observer(ctx, report)
}

// clampModelMaxOutputTokens constrains modelCfg.MaxOutputTokens to policy.MaxOutputTokens before calling upstream LLMs.
func clampModelMaxOutputTokens(modelCfg *llm.ModelConfig, policy *contract.TokenPolicy) {
	// Skip clamping when policy, enforcement, or MaxOutputTokens limit is unset.
	if modelCfg == nil || policy == nil || !policy.IsEnabled() || !policy.EnforcementEnabled() || policy.DryRun || policy.MaxOutputTokens <= 0 {
		return
	}
	if modelCfg.MaxOutputTokens == nil || *modelCfg.MaxOutputTokens <= 0 || *modelCfg.MaxOutputTokens > policy.MaxOutputTokens {
		v := policy.MaxOutputTokens
		modelCfg.MaxOutputTokens = &v
	}
}

// checkTokenPolicyOutput enforces TokenPolicy.MaxOutputTokens and MaxTotalTokens against reported usage.
func checkTokenPolicyOutput(policy *contract.TokenPolicy, priorAndInputTokens, outputTokens int, sessionID string, report contract.TokenReport) (contract.TokenReport, error) {
	// Skip checks entirely when no active TokenPolicy is attached.
	if policy == nil || !policy.IsEnabled() {
		return report, nil
	}
	// A response has its own output cap and contributes to the full run total.
	limits := []struct {
		kind            string
		actual, maximum int
	}{
		{"output", outputTokens, policy.MaxOutputTokens},
		{"total", priorAndInputTokens + outputTokens, policy.MaxTotalTokens},
	}
	for _, limit := range limits {
		// Unset and satisfied ceilings do not add an action.
		if limit.maximum <= 0 || limit.actual <= limit.maximum {
			continue
		}
		report.Exceeded = true
		report.Actions = append(report.Actions, "max_"+limit.kind+"_tokens_exceeded")
		// Diagnostic policies report all crossings without stopping the model loop.
		if policy.EnforcementEnabled() && !policy.DryRun && policy.OnExceed != "warn" {
			return report, &contract.TokenBudgetExceededError{Kind: limit.kind, Limit: limit.maximum, Actual: limit.actual, SessionID: sessionID, Report: report}
		}
	}
	return report, nil
}

// truncateToolResults trims oversized tool message text parts without mutating stored transcripts.
func truncateToolResults(msgs []contract.Message, maxChars int, actions *[]string) ([]contract.Message, int) {
	// Skip truncation when MaxToolResultChars is disabled.
	if maxChars <= 0 {
		return msgs, 0
	}
	truncated := 0
	for i := range msgs {
		if msgs[i].Role != "tool" {
			continue
		}
		parts, changed := truncateMessageParts(msgs[i].Content, maxChars)
		if changed {
			msgs[i].Content = parts
			truncated++
		}
	}
	if truncated > 0 {
		*actions = append(*actions, fmt.Sprintf("truncate_tool_results:%d", truncated))
	}
	return msgs, truncated
}

// truncateMessageParts trims text parts longer than maxChars runes and marks them with truncatedToolSuffix.
func truncateMessageParts(parts []contract.ContentPart, maxChars int) ([]contract.ContentPart, bool) {
	out := make([]contract.ContentPart, len(parts))
	copy(out, parts)
	changed := false
	for i := range out {
		runes := []rune(out[i].Text)
		if len(runes) <= maxChars {
			continue
		}
		out[i].Text = string(runes[:maxChars]) + truncatedToolSuffix
		changed = true
	}
	return out, changed
}

// keepRecentTurns retains leading system messages plus the latest maxTurns user-anchored exchanges.
func keepRecentTurns(msgs []contract.Message, maxTurns int, actions *[]string) ([]contract.Message, int) {
	// Skip turn dropping when KeepRecentTurns is disabled.
	if maxTurns <= 0 {
		return msgs, 0
	}
	prefixLen := leadingSystemCount(msgs)
	body := msgs[prefixLen:]
	split := findTurnStartIndex(body, maxTurns)
	// Preserve messages untouched when history already fits within the turn window.
	if split <= 0 {
		return msgs, 0
	}
	split = alignSplitBeforeTool(body, split)
	if split <= 0 {
		return msgs, 0
	}
	out := make([]contract.Message, 0, prefixLen+len(body)-split)
	out = append(out, msgs[:prefixLen]...)
	out = append(out, body[split:]...)
	*actions = append(*actions, fmt.Sprintf("keep_recent_turns:%d", split))
	return out, split
}

// findTurnStartIndex walks backward counting user messages to find the start of the last maxTurns exchanges.
func findTurnStartIndex(body []contract.Message, maxTurns int) int {
	seen := 0
	for i := len(body) - 1; i >= 0; i-- {
		if body[i].Role == "user" {
			seen++
			if seen == maxTurns {
				return i
			}
		}
	}
	return 0
}

// applyToolSelector invokes an optional TokenPolicy.ToolSelector and records selection counts.
func applyToolSelector(
	ctx context.Context,
	selector contract.ToolSelectorFunc,
	msgs []contract.Message,
	tools []contract.ToolSchema,
	report *contract.TokenReport,
) ([]contract.ToolSchema, error) {
	// Skip tool selection when no selector callback is configured.
	if selector == nil {
		report.SelectedTools = len(tools)
		return tools, nil
	}
	selected, err := selector(ctx, msgs, tools)
	if err != nil {
		return nil, fmt.Errorf("token policy tool_selector: %w", err)
	}
	report.SelectedTools = len(selected)
	if removed := len(tools) - len(selected); removed > 0 {
		report.RemovedTools = removed
	}
	report.Actions = append(report.Actions, "tool_selector")
	return selected, nil
}

// applyRequestTransform invokes an optional TokenPolicy.RequestTransform prior to model dispatch.
func applyRequestTransform(
	ctx context.Context,
	transform contract.RequestTransformFunc,
	msgs []contract.Message,
	tools []contract.ToolSchema,
	report *contract.TokenReport,
) ([]contract.Message, []contract.ToolSchema, error) {
	// Skip transform when unset.
	if transform == nil {
		return msgs, tools, nil
	}
	nextMsgs, nextTools, err := transform(ctx, msgs, tools)
	if err != nil {
		return nil, nil, fmt.Errorf("token policy request_transform: %w", err)
	}
	report.SelectedTools = len(nextTools)
	report.Actions = append(report.Actions, "request_transform")
	return nextMsgs, nextTools, nil
}

// estimatePromptTokens approximates token usage for messages and tool schemas using 4 characters per token.
func estimatePromptTokens(msgs []contract.Message, tools []contract.ToolSchema) int {
	return (promptChars(msgs, tools) + 3) / 4
}

// promptChars accounts for the schema overhead once when deciding how many exchanges to retain.
func promptChars(msgs []contract.Message, tools []contract.ToolSchema) int {
	chars := totalMessageChars(msgs)
	for _, t := range tools {
		chars += len(t.Name) + len(t.Description)
		if t.InputSchema != nil {
			raw, _ := json.Marshal(t.InputSchema)
			chars += len(raw)
		}
	}
	return chars
}

// cloneMessages makes a copy of message slices and their Content slices so policy edits never mutate transcripts.
func cloneMessages(src []contract.Message) []contract.Message {
	out := make([]contract.Message, len(src))
	for i, m := range src {
		cp := m
		if len(m.Content) > 0 {
			cp.Content = append([]contract.ContentPart(nil), m.Content...)
		}
		out[i] = cp
	}
	return out
}

// tokenReportMap converts TokenReport into a generic event payload map.
func tokenReportMap(r contract.TokenReport) map[string]any {
	raw, _ := json.Marshal(r)
	var m map[string]any
	_ = json.Unmarshal(raw, &m)
	return m
}
