// Lets hooks in one phase build on each other: a later hook sees and may replace what an earlier hook rewrote.
package contract

import "encoding/json"

// ThreadHookRewrites returns the payload the next hook in phase must see after resp.
// Without it, a later hook would read the original answer and undo an earlier redaction.
func ThreadHookRewrites(phase string, payload map[string]any, resp HookResponse) map[string]any {
	keys, value := hookRewrite(phase, resp)
	// Most hooks only observe, and phases without a rewritable value have no keys.
	if value == nil || len(keys) == 0 {
		return payload
	}
	out := make(map[string]any, len(payload)+len(keys))
	for k, v := range payload {
		out[k] = v
	}
	for _, key := range keys {
		// Text hooks always read a string, even when an earlier hook returned structured data.
		if key == "text" {
			out[key] = hookText(value)
			continue
		}
		out[key] = value
	}
	return out
}

// SupersedeHookRewrites clears the rewrite recorded in dst when next supplies its own for the same phase.
// The fields overlap, so keeping both would let an earlier hook win by field instead of by order.
func SupersedeHookRewrites(phase string, dst *HookResponse, next HookResponse) {
	_, value := hookRewrite(phase, next)
	// Keep the earlier rewrite when the later hook left it alone.
	if value == nil {
		return
	}
	switch phase {
	case PhaseAfterInvoke, PhaseAfterModel, PhaseAfterTool:
		dst.FinishResult, dst.RewrittenOutput, dst.ShortCircuitText = nil, nil, nil
		dst.Payload = withoutKey(dst.Payload, "rewritten_result")
	case PhaseBeforeInvoke, PhaseBeforeTool:
		dst.RewrittenInput = nil
		dst.Payload = withoutKey(dst.Payload, "modified_args")
	}
}

// hookRewrite resolves the payload keys that carry phase's rewritable value and the value resp gives them.
func hookRewrite(phase string, resp HookResponse) ([]string, any) {
	switch phase {
	case PhaseAfterInvoke:
		return []string{"text"}, firstRewrite(resp.FinishResult, resp.RewrittenOutput, textRewrite(resp.ShortCircuitText))
	case PhaseAfterModel:
		return []string{"text"}, firstRewrite(textRewrite(resp.ShortCircuitText), resp.FinishResult, resp.RewrittenOutput)
	case PhaseAfterTool:
		return []string{"output", "result"}, firstRewrite(textRewrite(resp.ShortCircuitText), resp.FinishResult, resp.RewrittenOutput, resp.Payload["rewritten_result"])
	case PhaseBeforeInvoke:
		return []string{"input"}, resp.RewrittenInput
	case PhaseBeforeTool:
		return []string{"input", "args"}, firstRewrite(argsRewrite(resp.RewrittenInput), argsRewrite(resp.Payload["modified_args"]))
	default:
		return nil, nil
	}
}

// firstRewrite returns the first non-nil value, matching the order in which the loop applies them.
func firstRewrite(values ...any) any {
	for _, value := range values {
		if value != nil {
			return value
		}
	}
	return nil
}

// textRewrite unwraps an optional string without turning a nil pointer into a non-nil interface.
func textRewrite(text *string) any {
	if text == nil {
		return nil
	}
	return *text
}

// argsRewrite accepts only argument objects, because the loop ignores any other rewritten tool input.
func argsRewrite(value any) any {
	if args, ok := value.(map[string]any); ok && args != nil {
		return args
	}
	return nil
}

// hookText renders a rewritten answer the way the loop does: strings as they are, other values as JSON.
func hookText(value any) string {
	if text, ok := value.(string); ok {
		return text
	}
	raw, err := json.Marshal(value)
	// A hook value that JSON cannot represent never reaches the user either.
	if err != nil {
		return ""
	}
	return string(raw)
}

// withoutKey copies values without key so shared response maps are never changed in place.
func withoutKey(values map[string]any, key string) map[string]any {
	if _, exists := values[key]; !exists {
		return values
	}
	out := make(map[string]any, len(values))
	for k, v := range values {
		if k != key {
			out[k] = v
		}
	}
	return out
}
