// Wire encoders for streaming and non-streaming OpenAI chat completions answers.

package fakellm

import (
	"encoding/json"
	"fmt"
	"net/http"
	"strings"
	"time"
)

// defaultUsage is reported when a turn does not set its own usage.
var defaultUsage = Usage{PromptTokens: 10, CompletionTokens: 5}

// errorEnvelope builds an OpenAI-style error document.
func errorEnvelope(message string) map[string]any {
	return map[string]any{"error": map[string]any{"message": message, "type": "fakellm_error", "code": nil}}
}

// writeJSON writes a JSON document with the given status.
func writeJSON(w http.ResponseWriter, status int, body any) {
	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(status)
	_ = json.NewEncoder(w).Encode(body)
}

// writeInjectedError answers with the scripted HTTP error.
func writeInjectedError(w http.ResponseWriter, turn Turn) {
	// A raw body wins so tests can inject non-JSON failures.
	if turn.ErrorBody != "" {
		w.Header().Set("Content-Type", "application/json")
		w.WriteHeader(turn.Status)
		_, _ = w.Write([]byte(turn.ErrorBody))
		return
	}
	writeJSON(w, turn.Status, errorEnvelope(fmt.Sprintf("fakellm injected failure %d", turn.Status)))
}

// usageOf resolves the usage reported for a turn.
func usageOf(turn Turn) Usage {
	// Turn-specific usage overrides the default.
	if turn.Usage != nil {
		return *turn.Usage
	}
	return defaultUsage
}

// callID returns the scripted call id or a deterministic generated one.
func callID(req Request, i int, call ToolCall) string {
	// Explicit ids let tests assert call/result correlation.
	if call.ID != "" {
		return call.ID
	}
	return fmt.Sprintf("call_fake_%d_%d", req.Index, i)
}

// arguments returns the JSON argument string, defaulting to an empty object.
func arguments(call ToolCall) string {
	// Models always send a JSON object, even for zero-argument tools.
	if call.Arguments == "" {
		return "{}"
	}
	return call.Arguments
}

// completionBody builds the non-streaming chat completion document.
func completionBody(req Request, turn Turn) map[string]any {
	message := map[string]any{"role": "assistant", "content": turn.Text}
	finish := "stop"
	// Reasoning is exposed through the reasoning_content extension field.
	if turn.Reasoning != "" {
		message["reasoning_content"] = turn.Reasoning
	}
	// Tool calls switch the finish reason and carry null content.
	if len(turn.ToolCalls) > 0 {
		finish = "tool_calls"
		var calls []map[string]any
		for i, call := range turn.ToolCalls {
			calls = append(calls, map[string]any{
				"id": callID(req, i, call), "type": "function",
				"function": map[string]any{"name": call.Name, "arguments": arguments(call)},
			})
		}
		message["tool_calls"] = calls
		// OpenAI sends null content when only tools are requested.
		if turn.Text == "" {
			message["content"] = nil
		}
	}
	usage := usageOf(turn)
	return map[string]any{
		"id": fmt.Sprintf("chatcmpl-fake-%d", req.Index), "object": "chat.completion",
		"created": time.Now().Unix(), "model": req.Model,
		"choices": []map[string]any{{"index": 0, "message": message, "finish_reason": finish}},
		"usage": map[string]any{
			"prompt_tokens": usage.PromptTokens, "completion_tokens": usage.CompletionTokens,
			"total_tokens": usage.PromptTokens + usage.CompletionTokens,
		},
	}
}

// streamWriter writes chat.completion.chunk frames for one answer.
type streamWriter struct {
	w       http.ResponseWriter
	flusher http.Flusher
	id      string
	model   string
	delay   time.Duration
}

// frame writes one data frame and flushes it to the engine.
func (sw *streamWriter) frame(choices []map[string]any, usage map[string]any) {
	body := map[string]any{
		"id": sw.id, "object": "chat.completion.chunk", "created": time.Now().Unix(),
		"model": sw.model, "choices": choices,
	}
	// Usage rides on its own trailing frame with no choices, like include_usage.
	if usage != nil {
		body["usage"] = usage
	}
	raw, _ := json.Marshal(body)
	_, _ = fmt.Fprintf(sw.w, "data: %s\n\n", raw)
	sw.flusher.Flush()
	// Optional pacing keeps long answers observable by cancellation tests.
	if sw.delay > 0 {
		time.Sleep(sw.delay)
	}
}

// delta writes a choice frame carrying the given delta and finish reason.
func (sw *streamWriter) delta(delta map[string]any, finish any) {
	sw.frame([]map[string]any{{"index": 0, "delta": delta, "finish_reason": finish}}, nil)
}

// splitText breaks text into word-sized stream chunks.
func splitText(turn Turn) []string {
	// Explicit chunks win so tests control delta boundaries.
	if len(turn.Chunks) > 0 {
		return turn.Chunks
	}
	var out []string
	words := strings.SplitAfter(turn.Text, " ")
	for _, word := range words {
		// SplitAfter yields a trailing empty element that carries no text.
		if word != "" {
			out = append(out, word)
		}
	}
	return out
}

// writeStream answers with an SSE chat completion.
func writeStream(w http.ResponseWriter, req Request, turn Turn) {
	flusher, ok := w.(http.Flusher)
	// Every net/http writer flushes; anything else is a harness bug.
	if !ok {
		writeJSON(w, http.StatusInternalServerError, errorEnvelope("fakellm: no flusher"))
		return
	}
	w.Header().Set("Content-Type", "text/event-stream")
	w.Header().Set("Cache-Control", "no-cache")
	w.WriteHeader(http.StatusOK)
	sw := &streamWriter{w: w, flusher: flusher, id: fmt.Sprintf("chatcmpl-fake-%d", req.Index), model: req.Model, delay: turn.Delay}
	sw.delta(map[string]any{"role": "assistant", "content": ""}, nil)
	// A malformed stream emits garbage after the opening frame and then hangs up.
	if turn.Malformed {
		_, _ = fmt.Fprint(w, "data: {not-json\n\n")
		flusher.Flush()
		return
	}
	sw.content(turn)
	// A truncated stream closes after content without a finish frame or [DONE].
	if turn.Truncate {
		return
	}
	sw.finish(req, turn)
}

// content streams reasoning and text deltas.
func (sw *streamWriter) content(turn Turn) {
	// Reasoning precedes text, mirroring reasoning-model providers.
	if turn.Reasoning != "" {
		sw.delta(map[string]any{"reasoning_content": turn.Reasoning}, nil)
	}
	for _, chunk := range splitText(turn) {
		sw.delta(map[string]any{"content": chunk}, nil)
	}
}

// finish streams tool calls, the finish frame, usage and the [DONE] terminator.
func (sw *streamWriter) finish(req Request, turn Turn) {
	finish := "stop"
	// Tool calls arrive as an announcement frame followed by an arguments frame.
	if len(turn.ToolCalls) > 0 {
		finish = "tool_calls"
		for i, call := range turn.ToolCalls {
			id := callID(req, i, call)
			sw.delta(map[string]any{"tool_calls": []map[string]any{{
				"index": i, "id": id, "type": "function",
				"function": map[string]any{"name": call.Name, "arguments": ""},
			}}}, nil)
			sw.delta(map[string]any{"tool_calls": []map[string]any{{
				"index": i, "function": map[string]any{"arguments": arguments(call)},
			}}}, nil)
		}
	}
	sw.delta(map[string]any{}, finish)
	usage := usageOf(turn)
	sw.frame([]map[string]any{}, map[string]any{
		"prompt_tokens": usage.PromptTokens, "completion_tokens": usage.CompletionTokens,
		"total_tokens": usage.PromptTokens + usage.CompletionTokens,
	})
	_, _ = fmt.Fprint(sw.w, "data: [DONE]\n\n")
	sw.flusher.Flush()
}
