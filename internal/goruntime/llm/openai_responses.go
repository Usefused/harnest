// Package llm implements native streaming HTTP clients for OpenAI, Anthropic, and Gemini model APIs.
package llm

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"strings"

	"harnest.dev/harnest/internal/goruntime/contract"
)

// responsesAccumulator tracks incremental text, reasoning, tool calls, and usage for OpenAI Responses SSE.
type responsesAccumulator struct {
	emit      contract.EmitFunc
	text      strings.Builder
	reasoning strings.Builder
	calls     map[string]*ToolCall
	callOrder []string
	usage     Usage
}

// streamOpenAIResponses invokes the OpenAI Responses API over SSE and aggregates the turn result.
func streamOpenAIResponses(ctx context.Context, hc *http.Client, req StreamRequest, emit contract.EmitFunc) (StreamResult, error) {
	body, err := buildResponsesPayload(req)
	// Fail before entering retry loop when payload serialization fails.
	if err != nil {
		return StreamResult{}, err
	}
	endpoint := joinURL(req.Model.BaseURL, "/responses")
	resp, err := doWithRetry(ctx, hc, req.Model, func() (*http.Request, error) {
		return newJSONRequest(endpoint, req.Model.APIKey, body)
	})
	// Propagate terminal HTTP or context errors to the turn loop.
	if err != nil {
		return StreamResult{}, err
	}
	defer resp.Body.Close()

	acc := &responsesAccumulator{
		emit:  emit,
		calls: make(map[string]*ToolCall),
	}
	// Parse SSE frames sequentially until stream completes or errors.
	if err := readSSE(resp.Body, acc.handleFrame); err != nil {
		return StreamResult{}, err
	}
	return acc.result(), nil
}

// newJSONRequest creates an HTTP POST request carrying JSON body and optional Bearer auth.
func newJSONRequest(endpoint, apiKey string, body []byte) (*http.Request, error) {
	httpReq, err := http.NewRequest(http.MethodPost, endpoint, bytes.NewReader(body))
	// Surface URL/request construction failures immediately.
	if err != nil {
		return nil, err
	}
	httpReq.Header.Set("Content-Type", "application/json")
	httpReq.Header.Set("Accept", "text/event-stream")
	// Attach Bearer authorization only when an API key was resolved.
	if apiKey != "" {
		httpReq.Header.Set("Authorization", "Bearer "+apiKey)
	}
	return httpReq, nil
}

// buildResponsesPayload translates a canonical StreamRequest into OpenAI Responses JSON.
func buildResponsesPayload(req StreamRequest) ([]byte, error) {
	payload := map[string]any{
		"model":  req.Model.Model,
		"input":  convertResponsesInput(req.Messages),
		"stream": true,
	}
	// Include top-level instructions when provided by the agent spec.
	if req.Instructions != "" {
		payload["instructions"] = req.Instructions
	}
	// Attach function tool declarations only when active tools exist.
	if len(req.Tools) > 0 {
		payload["tools"] = convertResponsesTools(req.Tools)
	}
	applyResponsesGeneration(payload, req.Model)
	return json.Marshal(payload)
}

// applyResponsesGeneration copies sampling and reasoning settings into the Responses request map.
func applyResponsesGeneration(payload map[string]any, cfg ModelConfig) {
	// Include optional temperature when configured.
	if cfg.Temperature != nil {
		payload["temperature"] = *cfg.Temperature
	}
	// Map output token cap to OpenAI Responses field name.
	if cfg.MaxOutputTokens != nil {
		payload["max_output_tokens"] = *cfg.MaxOutputTokens
	}
	// Include top_p nucleus sampling when configured.
	if cfg.TopP != nil {
		payload["top_p"] = *cfg.TopP
	}
	// Attach reasoning effort object when reasoning is requested.
	if cfg.ReasoningEffort != "" {
		payload["reasoning"] = map[string]any{"effort": cfg.ReasoningEffort}
	}
}

// convertResponsesInput maps canonical messages into OpenAI Responses input items.
func convertResponsesInput(msgs []contract.Message) []map[string]any {
	items := make([]map[string]any, 0, len(msgs))
	for _, msg := range msgs {
		items = append(items, messageToResponsesItems(msg)...)
	}
	return items
}

// messageToResponsesItems converts one canonical Message into one or more Responses input items.
func messageToResponsesItems(msg contract.Message) []map[string]any {
	// Tool result messages become function_call_output items linked by call_id.
	if msg.Role == "tool" {
		return []map[string]any{{
			"type":    "function_call_output",
			"call_id": msg.ToolCallID,
			"output":  messageText(msg),
		}}
	}
	var items []map[string]any
	// Preserve assistant text content before appending any embedded function calls.
	if text := messageText(msg); text != "" {
		role := msg.Role
		// Default blank roles safely to user.
		if role == "" {
			role = "user"
		}
		items = append(items, map[string]any{
			"role":    role,
			"content": text,
		})
	}
	for _, tc := range extractToolCalls(msg) {
		rawArgs, _ := json.Marshal(tc.Arguments)
		items = append(items, map[string]any{
			"type":      "function_call",
			"call_id":   tc.ID,
			"name":      tc.Name,
			"arguments": string(rawArgs),
		})
	}
	return items
}

// convertResponsesTools formats canonical tool schemas as OpenAI Responses function tools.
func convertResponsesTools(tools []contract.ToolSchema) []map[string]any {
	out := make([]map[string]any, 0, len(tools))
	for _, t := range tools {
		params := t.InputSchema
		// Provide an empty object schema when a tool has no declared parameter schema.
		if params == nil {
			params = map[string]any{"type": "object", "properties": map[string]any{}}
		}
		out = append(out, map[string]any{
			"type":        "function",
			"name":        t.Name,
			"description": t.Description,
			"parameters":  params,
		})
	}
	return out
}

// responsesEventPayload captures the fields parsed from OpenAI Responses SSE JSON payloads.
type responsesEventPayload struct {
	Type      string         `json:"type"`
	Delta     string         `json:"delta"`
	ItemID    string         `json:"item_id"`
	Arguments string         `json:"arguments"`
	CallID    string         `json:"call_id"`
	Item      *responsesItem `json:"item"`
	Response  *responsesMeta `json:"response"`
	Error     *responsesErr  `json:"error"`
}

// responsesItem describes an output item in output_item.added/done frames.
type responsesItem struct {
	ID        string `json:"id"`
	Type      string `json:"type"`
	CallID    string `json:"call_id"`
	Name      string `json:"name"`
	Arguments string `json:"arguments"`
}

// responsesMeta carries usage and failure metadata on response.completed/failed frames.
type responsesMeta struct {
	Usage *responsesUsage `json:"usage"`
	Error *responsesErr   `json:"error"`
}

// responsesUsage captures OpenAI Responses token counts including cached input tokens.
type responsesUsage struct {
	InputTokens        int `json:"input_tokens"`
	OutputTokens       int `json:"output_tokens"`
	InputTokensDetails struct {
		CachedTokens int `json:"cached_tokens"`
	} `json:"input_tokens_details"`
}

// responsesErr describes an error object reported in a Responses SSE stream.
type responsesErr struct {
	Message string `json:"message"`
	Code    string `json:"code"`
}

// handleFrame processes one OpenAI Responses SSE frame.
func (a *responsesAccumulator) handleFrame(frame sseFrame) error {
	trimmed := strings.TrimSpace(frame.Data)
	// Ignore terminal sentinel frames when servers emit [DONE].
	if trimmed == "" || trimmed == "[DONE]" {
		return nil
	}
	var ev responsesEventPayload
	// Surface malformed JSON rather than silently dropping stream state.
	if err := json.Unmarshal([]byte(trimmed), &ev); err != nil {
		return fmt.Errorf("decode responses SSE event: %w", err)
	}
	evType := ev.Type
	// Fall back to the SSE event header name if JSON type was omitted.
	if evType == "" {
		evType = frame.Event
	}
	return a.dispatchEvent(evType, &ev)
}

// dispatchEvent routes a parsed Responses SSE event to its specialized handler.
func (a *responsesAccumulator) dispatchEvent(evType string, ev *responsesEventPayload) error {
	switch evType {
	case "response.output_text.delta":
		a.appendText(ev.Delta)
	case "response.reasoning_summary_text.delta", "response.reasoning_text.delta", "response.reasoning.delta":
		a.appendReasoning(ev.Delta)
	case "response.output_item.added", "response.output_item.done":
		a.handleOutputItem(ev.Item)
	case "response.function_call_arguments.delta":
		a.appendToolArgs(ev.ItemID, ev.Delta)
	case "response.function_call_arguments.done":
		a.finishToolArgs(ev.ItemID, ev.Arguments)
	case "response.completed", "response.done":
		a.recordUsage(ev.Response)
	case "response.failed", "error":
		return responsesStreamError(ev)
	}
	return nil
}

// appendText records and emits an incremental assistant text delta.
func (a *responsesAccumulator) appendText(delta string) {
	// Skip empty deltas to avoid noisy zero-length events.
	if delta == "" {
		return
	}
	a.text.WriteString(delta)
	emitEvent(a.emit, "text.delta", map[string]any{"text": delta})
}

// appendReasoning records and emits an incremental reasoning delta.
func (a *responsesAccumulator) appendReasoning(delta string) {
	// Skip empty deltas to avoid noisy zero-length events.
	if delta == "" {
		return
	}
	a.reasoning.WriteString(delta)
	emitEvent(a.emit, "reasoning.delta", map[string]any{"text": delta})
}

// ensureCall initializes or retrieves a tracked ToolCall entry by item key.
func (a *responsesAccumulator) ensureCall(key string) *ToolCall {
	// Create entry on first sight while preserving arrival order.
	if tc, ok := a.calls[key]; ok {
		return tc
	}
	tc := &ToolCall{}
	a.calls[key] = tc
	a.callOrder = append(a.callOrder, key)
	return tc
}

// handleOutputItem captures metadata and arguments for function_call output items.
func (a *responsesAccumulator) handleOutputItem(item *responsesItem) {
	// Ignore non-tool items such as message or reasoning wrappers.
	if item == nil || item.Type != "function_call" {
		return
	}
	key := item.ID
	// Use CallID as fallback key when item.ID is omitted.
	if key == "" {
		key = item.CallID
	}
	tc := a.ensureCall(key)
	// Preserve previously recorded ID and name when subsequent output_item.done omits them.
	if id := firstNonEmpty(item.CallID, item.ID); id != "" {
		tc.ID = id
	}
	if item.Name != "" {
		tc.Name = item.Name
	}
	// Populate final arguments if item.done carries complete JSON.
	if item.Arguments != "" {
		tc.RawArgs = item.Arguments
	}
}

// appendToolArgs concatenates streamed function call argument fragments.
func (a *responsesAccumulator) appendToolArgs(itemID, delta string) {
	// Ignore fragments missing an item key.
	if itemID == "" || delta == "" {
		return
	}
	tc := a.ensureCall(itemID)
	tc.RawArgs += delta
}

// finishToolArgs sets the full argument JSON string when arguments.done arrives.
func (a *responsesAccumulator) finishToolArgs(itemID, args string) {
	// Keep delta-accumulated args if arguments.done payload is empty.
	if itemID == "" || args == "" {
		return
	}
	tc := a.ensureCall(itemID)
	tc.RawArgs = args
}

// recordUsage captures final token accounting from a completed Responses payload.
func (a *responsesAccumulator) recordUsage(meta *responsesMeta) {
	// Skip when provider omitted usage metadata.
	if meta == nil || meta.Usage == nil {
		return
	}
	a.usage = Usage{
		InputTokens:  meta.Usage.InputTokens,
		OutputTokens: meta.Usage.OutputTokens,
		CachedTokens: meta.Usage.InputTokensDetails.CachedTokens,
	}
}

// responsesStreamError formats an upstream stream failure message.
func responsesStreamError(ev *responsesEventPayload) error {
	// Prefer top-level error object when present.
	if ev.Error != nil && ev.Error.Message != "" {
		return fmt.Errorf("responses stream error: %s", ev.Error.Message)
	}
	// Fall back to nested response.error when reported under response.failed.
	if ev.Response != nil && ev.Response.Error != nil && ev.Response.Error.Message != "" {
		return fmt.Errorf("responses stream failed: %s", ev.Response.Error.Message)
	}
	return fmt.Errorf("responses stream failed")
}

// result finalizes accumulated tool call arguments and returns the completed StreamResult.
func (a *responsesAccumulator) result() StreamResult {
	calls := make([]ToolCall, 0, len(a.callOrder))
	for _, key := range a.callOrder {
		tc := a.calls[key]
		tc.Arguments = decodeToolArgs(tc.RawArgs)
		calls = append(calls, *tc)
	}
	return StreamResult{
		Text:      a.text.String(),
		Reasoning: a.reasoning.String(),
		ToolCalls: calls,
		Usage:     a.usage,
	}
}

// firstNonEmpty returns the first non-blank string argument.
func firstNonEmpty(a, b string) string {
	// Prefer primary value when populated.
	if a != "" {
		return a
	}
	return b
}
