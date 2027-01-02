// Package httpserver stream frame helpers translate internal StreamEvents into the v0.5.1
// response.* wire frames and fold them into the public "output" items and "usage" totals.
package httpserver

import (
	"sync"

	"harnest.dev/harnest/internal/goruntime/contract"
)

// turnOutput accumulates v0.5.1 public output items and token usage from one turn's frames.
type turnOutput struct {
	mu       sync.Mutex
	items    []map[string]any
	sawText  bool
	sawDelta bool
	hasUsage bool
	input    int
	output   int
}

// observeUsage sums per-model-call token counts reported by internal "usage" events.
func (o *turnOutput) observeUsage(ev contract.StreamEvent) {
	// Only usage events contribute token counts.
	if o == nil || ev.Type != "usage" {
		return
	}
	o.mu.Lock()
	defer o.mu.Unlock()
	o.hasUsage = true
	o.input += intFromAny(firstMapVal(ev.Data, "input_tokens", "inputTokens"))
	o.output += intFromAny(firstMapVal(ev.Data, "output_tokens", "outputTokens"))
}

// usageMap returns {inputTokens, outputTokens, totalTokens} or nil when no call reported usage.
func (o *turnOutput) usageMap() map[string]any {
	// Never invent counts for turns whose model calls reported nothing.
	if o == nil || !o.hasUsage {
		return nil
	}
	o.mu.Lock()
	defer o.mu.Unlock()
	return map[string]any{"inputTokens": o.input, "outputTokens": o.output, "totalTokens": o.input + o.output}
}

// observeFrame converts one translated frame into its public output item, folding adjacent text.
func (o *turnOutput) observeFrame(name string, frame map[string]any) {
	// Nil recorders (non-streaming helpers) collect nothing.
	if o == nil {
		return
	}
	item := outputItemFromFrame(name, frame)
	// Frames without an output representation are skipped.
	if item == nil {
		return
	}
	o.mu.Lock()
	defer o.mu.Unlock()
	// Track streamed state_delta items so result-level StateDelta is not duplicated.
	if name == "response.state_delta" {
		o.sawDelta = true
	}
	// Fold adjacent assistant text from the same agent like v0.5.1 public_output.
	if name == "response.text.delta" {
		o.sawText = true
		if last := o.lastItemLocked(); last != nil && foldableMessages(last, item) {
			content := last["content"].([]map[string]any)
			content[0]["text"] = content[0]["text"].(string) + item["content"].([]map[string]any)[0]["text"].(string)
			return
		}
	}
	o.items = append(o.items, item)
}

// lastItemLocked returns the most recent output item; caller holds o.mu.
func (o *turnOutput) lastItemLocked() map[string]any {
	// No previous item exists before the first frame.
	if len(o.items) == 0 {
		return nil
	}
	return o.items[len(o.items)-1]
}

// foldableMessages reports whether two message items share type, role, and agent attribution.
func foldableMessages(previous, current map[string]any) bool {
	return previous["type"] == "message" && current["type"] == "message" &&
		previous["role"] == current["role"] && previous["agent"] == current["agent"]
}

// publicItems returns the folded output items, adding non-streamed state deltas and final text when needed.
func (o *turnOutput) publicItems(text string, stateDelta map[string]any) []map[string]any {
	items := []map[string]any{}
	sawText := false
	sawDelta := false
	// Copy observed items when a recorder collected streamed frames.
	if o != nil {
		o.mu.Lock()
		items = append(items, o.items...)
		sawText = o.sawText
		sawDelta = o.sawDelta
		o.mu.Unlock()
	}
	// Expose result-level stateDelta as a state_delta output item when no state_delta frame was streamed.
	if !sawDelta && len(stateDelta) > 0 {
		items = append(items, map[string]any{"type": "state_delta", "delta": shallowCopyMap(stateDelta)})
	}
	// Non-streaming runnables report text only on the result, so expose it as one message item.
	if !sawText && text != "" {
		items = append(items, messageItem(text, nil))
	}
	return items
}

// messageItem builds one assistant message output item.
func messageItem(text string, agent any) map[string]any {
	item := map[string]any{"type": "message", "role": "assistant", "content": []map[string]any{{"type": "output_text", "text": text}}}
	// Attribute subagent text only when the event named its agent.
	if agent != nil {
		item["agent"] = agent
	}
	return item
}

// outputItemFromFrame maps one response.* frame onto the matching v0.5.1 public output item.
func outputItemFromFrame(name string, frame map[string]any) map[string]any {
	var item map[string]any
	// Each incremental frame type has exactly one output item projection.
	switch name {
	case "response.text.delta":
		text, _ := frame["delta"].(string)
		return messageItem(text, frame["agent"])
	case "response.thinking.delta":
		text, _ := frame["delta"].(string)
		item = map[string]any{"type": "thinking", "content": []map[string]any{{"type": "thinking_text", "text": text}}}
	case "response.tool_call":
		item = map[string]any{"type": "tool_call", "id": frame["id"], "name": frame["name"], "arguments": frame["arguments"]}
	case "response.tool_result":
		item = map[string]any{"type": "tool_result", "callId": frame["callId"], "name": frame["name"], "output": frame["output"]}
	case "response.state_delta":
		item = map[string]any{"type": "state_delta", "delta": frame["delta"]}
	case "response.ui_event":
		item = map[string]any{"type": "ui_event", "name": frame["name"], "value": frame["value"]}
	case "response.agent_activity":
		item = map[string]any{"type": "agent_activity", "activity": frame["activity"]}
		copyOptionalStrings(item, frame, "target", "code")
	case "response.decision_result":
		item = map[string]any{"type": "decision_result", "value": frame["value"]}
	default:
		return nil
	}
	copyOptionalStrings(item, frame, "agent")
	return item
}

// translateStreamEvent maps internal StreamEvent types onto v0.5.1 response.* frames, dropping internal-only events.
func translateStreamEvent(ev contract.StreamEvent, seq int, respID, sessID string) (string, map[string]any, bool) {
	base := map[string]any{"sequence": seq, "responseId": respID, "sessionId": sessID}
	copyOptionalStrings(base, ev.Data, "agent")
	// Dispatch internal runtime event names onto the v0.5.1 stream_frame vocabulary.
	switch ev.Type {
	case "text.delta", "message":
		return framed(base, "response.text.delta", "delta", stringOrEmpty(ev.Data["text"]))
	case "reasoning.delta", "thinking":
		return framed(base, "response.thinking.delta", "delta", stringOrEmpty(ev.Data["text"]))
	case "tool.call", "tool_call":
		base["id"] = firstMapVal(ev.Data, "call_id", "id")
		base["arguments"] = firstMapVal(ev.Data, "input", "arguments")
		return framed(base, "response.tool_call", "name", ev.Data["name"])
	case "tool.result", "tool_result":
		base["callId"] = firstMapVal(ev.Data, "call_id", "callId", "id")
		base["output"] = firstMapVal(ev.Data, "output", "result")
		return framed(base, "response.tool_result", "name", ev.Data["name"])
	case "state.delta", "state_delta", "EventStateDelta":
		return framed(base, "response.state_delta", "delta", extractStateDeltaPayload(ev.Data))
	case "ui.emit", "ui.event", "ui_event", "EventUI":
		return translateUIEvent(ev, base)
	case "agent_activity":
		copyOptionalStrings(base, ev.Data, "target", "code")
		return framed(base, "response.agent_activity", "activity", ev.Data["activity"])
	case "decision_result", "decision.result":
		return framed(base, "response.decision_result", "value", ev.Data["value"])
	default:
		return "", nil, false
	}
}

// framed finalizes one frame by setting its type and primary field.
func framed(base map[string]any, frameType, key string, value any) (string, map[string]any, bool) {
	base["type"] = frameType
	base[key] = value
	return frameType, base, true
}

// translateUIEvent formats a ui.emit / ui_event StreamEvent as a response.ui_event wire frame.
func translateUIEvent(ev contract.StreamEvent, base map[string]any) (string, map[string]any, bool) {
	name := firstNonEmptyStr(firstString(ev.Data, "name", "type", "component"), "ui")
	val := firstMapVal(ev.Data, "value", "data", "event")
	// Fall back to the full event data map when no nested value key was used.
	if val == nil {
		val = ev.Data
	}
	base["name"] = name
	return framed(base, "response.ui_event", "value", val)
}

// extractStateDeltaPayload unwraps ev.Data["delta"] when present or returns ev.Data directly.
func extractStateDeltaPayload(data map[string]any) any {
	// Return empty object when state delta data is nil.
	if data == nil {
		return map[string]any{}
	}
	// Unwrap nested "delta" map emitted by LoopProtocol v1 or Python hooks.
	if delta, exists := data["delta"]; exists && delta != nil {
		return delta
	}
	return data
}

// copyOptionalStrings copies non-empty string values for keys from src into dst.
func copyOptionalStrings(dst, src map[string]any, keys ...string) {
	for _, key := range keys {
		// Only validated, non-empty strings are public attribution fields.
		if value, ok := src[key].(string); ok && value != "" {
			dst[key] = value
		}
	}
}

// stringOrEmpty returns value when it is a string, otherwise "".
func stringOrEmpty(value any) string {
	text, _ := value.(string)
	return text
}

// intFromAny converts JSON or Go numeric values to int, defaulting to 0.
func intFromAny(value any) int {
	// Accept the numeric representations produced by Go callers and JSON decoding.
	switch n := value.(type) {
	case int:
		return n
	case int64:
		return int(n)
	case float64:
		return int(n)
	default:
		return 0
	}
}

// firstMapVal returns the first non-nil value among candidate map keys.
func firstMapVal(m map[string]any, keys ...string) any {
	// Guard against nil data maps.
	if m == nil {
		return nil
	}
	for _, k := range keys {
		// Return the first present non-nil entry.
		if v, exists := m[k]; exists && v != nil {
			return v
		}
	}
	return nil
}
