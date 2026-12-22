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

// applyTokenPolicy runs non-destructive reductions, estimates prompt tokens, and enforces MaxInputTokens/OnExceed.
func applyTokenPolicy(
	ctx context.Context,
	policy *contract.TokenPolicy,
	msgs []contract.Message,
	tools []contract.ToolSchema,
	sessionID string,
) ([]contract.Message, []contract.ToolSchema, contract.TokenReport, error) {
	// Skip reduction and reporting when no TokenPolicy is configured.
	if policy == nil {
		return msgs, tools, contract.TokenReport{}, nil
	}
	report := contract.TokenReport{
		MaxInputTokens:  policy.MaxInputTokens,
		MaxOutputTokens: policy.MaxOutputTokens,
		DryRun:          policy.DryRun,
	}
	outMsgs := cloneMessages(msgs)
	outTools := append([]contract.ToolSchema(nil), tools...)

	outMsgs, report.TruncatedToolResults = truncateToolResults(outMsgs, policy.MaxToolResultChars, &report.Actions)
	outMsgs, report.DroppedMessages = keepRecentTurns(outMsgs, policy.KeepRecentTurns, &report.Actions)
	outTools, err := applyToolSelector(ctx, policy.ToolSelector, outMsgs, outTools, &report)
	// Abort before dialing the model when a custom ToolSelector fails.
	if err != nil {
		return nil, nil, report, err
	}
	outMsgs, outTools, err = applyRequestTransform(ctx, policy.RequestTransform, outMsgs, outTools, &report)
	// Abort before dialing the model when a custom RequestTransform fails.
	if err != nil {
		return nil, nil, report, err
	}
	report.EstimatedInputTokens = estimatePromptTokens(outMsgs, outTools)
	// Check configured input token cap after applying all request-time reductions.
	if policy.MaxInputTokens > 0 && report.EstimatedInputTokens > policy.MaxInputTokens {
		return enforceInputExceed(policy, outMsgs, outTools, report, sessionID)
	}
	return outMsgs, outTools, report, nil
}

// enforceInputExceed applies TokenPolicy.OnExceed ("error", "compact", "truncate", "warn") when input tokens exceed MaxInputTokens.
func enforceInputExceed(
	policy *contract.TokenPolicy,
	msgs []contract.Message,
	tools []contract.ToolSchema,
	report contract.TokenReport,
	sessionID string,
) ([]contract.Message, []contract.ToolSchema, contract.TokenReport, error) {
	report.Exceeded = true
	report.Actions = append(report.Actions, "max_input_tokens_exceeded")
	// DryRun always surfaces violations without modifying enforcement outcome.
	if policy.DryRun {
		return msgs, tools, report, nil
	}
	switch policy.OnExceed {
	case "warn":
		report.Actions = append(report.Actions, "on_exceed_warn")
		return msgs, tools, report, nil
	case "truncate", "compact":
		return reduceToBudget(msgs, tools, policy, report, sessionID)
	default:
		return msgs, tools, report, &contract.TokenBudgetExceededError{
			Kind:      "input",
			Limit:     policy.MaxInputTokens,
			Actual:    report.EstimatedInputTokens,
			SessionID: sessionID,
			Report:    report,
		}
	}
}

// reduceToBudget trims whole exchanges and rejects a request whose required suffix cannot fit.
func reduceToBudget(msgs []contract.Message, tools []contract.ToolSchema, policy *contract.TokenPolicy, report contract.TokenReport, sessionID string) ([]contract.Message, []contract.ToolSchema, contract.TokenReport, error) {
	// Compact mode prefers shortening tool output over removing history.
	if policy.OnExceed == "compact" {
		var count int
		msgs, count = truncateToolResults(msgs, 512, &report.Actions)
		report.TruncatedToolResults += count
	}
	trimmed, dropped := trimMessagesToTokenBudget(msgs, tools, policy.MaxInputTokens)
	report.DroppedMessages += dropped
	report.EstimatedInputTokens = estimatePromptTokens(trimmed, tools)
	report.Actions = append(report.Actions, fmt.Sprintf("on_exceed_%s:%d", policy.OnExceed, dropped))
	// The system prefix, tools and active input may exceed the budget on their own.
	if report.EstimatedInputTokens > policy.MaxInputTokens {
		return nil, nil, report, &contract.TokenBudgetExceededError{Kind: "input", Limit: policy.MaxInputTokens, Actual: report.EstimatedInputTokens, SessionID: sessionID, Report: report}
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

// clampModelMaxOutputTokens constrains modelCfg.MaxOutputTokens to policy.MaxOutputTokens before calling upstream LLMs.
func clampModelMaxOutputTokens(modelCfg *llm.ModelConfig, policy *contract.TokenPolicy) {
	// Skip clamping when policy or MaxOutputTokens limit is unset.
	if modelCfg == nil || policy == nil || policy.DryRun || policy.MaxOutputTokens <= 0 {
		return
	}
	if modelCfg.MaxOutputTokens == nil || *modelCfg.MaxOutputTokens <= 0 || *modelCfg.MaxOutputTokens > policy.MaxOutputTokens {
		v := policy.MaxOutputTokens
		modelCfg.MaxOutputTokens = &v
	}
}

// checkTokenPolicyOutput enforces TokenPolicy.MaxOutputTokens and MaxTotalTokens against reported usage.
func checkTokenPolicyOutput(policy *contract.TokenPolicy, priorAndInputTokens, outputTokens int, sessionID string, report contract.TokenReport) (contract.TokenReport, error) {
	// Skip checks entirely when no TokenPolicy is attached.
	if policy == nil {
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
		if !policy.DryRun && policy.OnExceed != "warn" {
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
