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

// anthropicAccumulator tracks streamed content blocks and token usage for Anthropic Messages SSE.
type anthropicAccumulator struct {
	emit      contract.EmitFunc
	text      strings.Builder
	reasoning strings.Builder
	blocks    map[int]*ToolCall
	order     []int
	usage     Usage
}

// streamAnthropicMessages invokes the Anthropic Messages API over SSE and aggregates the turn result.
func streamAnthropicMessages(ctx context.Context, hc *http.Client, req StreamRequest, emit contract.EmitFunc) (StreamResult, error) {
	body, err := buildAnthropicPayload(req)
	// Fail before entering retry loop when payload serialization fails.
	if err != nil {
		return StreamResult{}, err
	}
	endpoint := joinURL(req.Model.BaseURL, "/v1/messages")
	resp, err := doWithRetry(ctx, hc, req.Model, func() (*http.Request, error) {
		return newAnthropicRequest(endpoint, req.Model.APIKey, body)
	})
	// Propagate terminal HTTP or context errors to the turn loop.
	if err != nil {
		return StreamResult{}, err
	}
	defer resp.Body.Close()

	acc := &anthropicAccumulator{
		emit:   emit,
		blocks: make(map[int]*ToolCall),
	}
	// Parse SSE frames sequentially until message_stop or EOF.
	if err := readSSE(resp.Body, acc.handleFrame); err != nil {
		return StreamResult{}, err
	}
	return acc.result(), nil
}

// newAnthropicRequest builds an HTTP POST request with Anthropic authentication and version headers.
func newAnthropicRequest(endpoint, apiKey string, body []byte) (*http.Request, error) {
	httpReq, err := http.NewRequest(http.MethodPost, endpoint, bytes.NewReader(body))
	// Surface URL/request construction errors immediately.
	if err != nil {
		return nil, err
	}
	httpReq.Header.Set("Content-Type", "application/json")
	httpReq.Header.Set("Accept", "text/event-stream")
	httpReq.Header.Set("anthropic-version", "2023-06-01")
	// Attach x-api-key header when configured.
	if apiKey != "" {
		httpReq.Header.Set("x-api-key", apiKey)
	}
	return httpReq, nil
}

// buildAnthropicPayload translates a canonical StreamRequest into Anthropic Messages JSON.
func buildAnthropicPayload(req StreamRequest) ([]byte, error) {
	maxTokens := 4096
	// Respect explicit max output tokens when provided; Anthropic requires max_tokens.
	if req.Model.MaxOutputTokens != nil && *req.Model.MaxOutputTokens > 0 {
		maxTokens = *req.Model.MaxOutputTokens
	}
	payload := map[string]any{
		"model":      req.Model.Model,
		"messages":   convertAnthropicMessages(req.Messages),
		"max_tokens": maxTokens,
		"stream":     true,
	}
	// Attach system prompt when non-empty.
	if req.Instructions != "" {
		payload["system"] = req.Instructions
	}
	// Attach tool definitions when active tools exist.
	if len(req.Tools) > 0 {
		payload["tools"] = convertAnthropicTools(req.Tools)
	}
	applyAnthropicGeneration(payload, req.Model, maxTokens)
	return json.Marshal(payload)
}

// applyAnthropicGeneration adds sampling and extended-thinking controls to the Anthropic payload.
func applyAnthropicGeneration(payload map[string]any, cfg ModelConfig, maxTokens int) {
	thinkingEnabled := false
	// Enable Anthropic extended thinking with a valid budget strictly below max_tokens.
	if cfg.Thinking {
		budget := 1024
		if maxTokens <= budget {
			budget = maxTokens / 2
		}
		if budget >= 1024 {
			payload["thinking"] = map[string]any{"type": "enabled", "budget_tokens": budget}
			thinkingEnabled = true
		}
	}
	// Anthropic forbids temperature and top_p when extended thinking is enabled.
	if thinkingEnabled {
		return
	}
	// Include optional temperature when configured.
	if cfg.Temperature != nil {
		payload["temperature"] = *cfg.Temperature
	}
	// Include optional top_p when configured.
	if cfg.TopP != nil {
		payload["top_p"] = *cfg.TopP
	}
}

// convertAnthropicMessages maps canonical messages into alternating Anthropic user/assistant turns.
func convertAnthropicMessages(msgs []contract.Message) []map[string]any {
	out := make([]map[string]any, 0, len(msgs))
	for _, msg := range msgs {
		role, blocks := convertSingleAnthropicMessage(msg)
		// Omit empty messages instead of emitting invalid zero-length text blocks.
		if len(blocks) == 0 {
			continue
		}
		// Coalesce consecutive same-role turns (such as parallel tool_result blocks or doom-loop nudges).
		if len(out) > 0 && out[len(out)-1]["role"] == role {
			prev := out[len(out)-1]["content"].([]map[string]any)
			out[len(out)-1]["content"] = append(prev, blocks...)
			continue
		}
		out = append(out, map[string]any{"role": role, "content": blocks})
	}
	return out
}

// convertSingleAnthropicMessage converts one canonical Message into an Anthropic role and content block slice.
func convertSingleAnthropicMessage(msg contract.Message) (string, []map[string]any) {
	// Anthropic encodes tool results inside user messages as tool_result content blocks.
	if msg.Role == "tool" {
		return "user", []map[string]any{{
			"type":        "tool_result",
			"tool_use_id": msg.ToolCallID,
			"content":     messageText(msg),
		}}
	}
	role := msg.Role
	// Default empty or system-like turn roles safely to user.
	if role != "assistant" {
		role = "user"
	}
	var blocks []map[string]any
	if text := messageText(msg); text != "" {
		blocks = append(blocks, map[string]any{"type": "text", "text": text})
	}
	for _, tc := range extractToolCalls(msg) {
		blocks = append(blocks, map[string]any{
			"type":  "tool_use",
			"id":    tc.ID,
			"name":  tc.Name,
			"input": tc.Arguments,
		})
	}
	return role, blocks
}

// convertAnthropicTools formats canonical ToolSchemas into Anthropic tool definitions.
func convertAnthropicTools(tools []contract.ToolSchema) []map[string]any {
	out := make([]map[string]any, 0, len(tools))
	for _, t := range tools {
		schema := t.InputSchema
		// Provide an empty object input_schema when none was declared.
		if schema == nil {
			schema = map[string]any{"type": "object", "properties": map[string]any{}}
		}
		out = append(out, map[string]any{
			"name":         t.Name,
			"description":  t.Description,
			"input_schema": schema,
		})
	}
	return out
}

// anthropicEvent captures fields from Anthropic SSE JSON payloads.
type anthropicEvent struct {
	Type         string `json:"type"`
	Index        int    `json:"index"`
	ContentBlock *struct {
		Type string `json:"type"`
		ID   string `json:"id"`
		Name string `json:"name"`
	} `json:"content_block"`
	Delta *struct {
		Type        string `json:"type"`
		Text        string `json:"text"`
		Thinking    string `json:"thinking"`
		PartialJSON string `json:"partial_json"`
	} `json:"delta"`
	Message *struct {
		Usage *anthropicUsage `json:"usage"`
	} `json:"message"`
	Usage *anthropicUsage `json:"usage"`
	Error *struct {
		Message string `json:"message"`
	} `json:"error"`
}

// anthropicUsage models Anthropic input, cache-read, and output token counts.
type anthropicUsage struct {
	InputTokens          int `json:"input_tokens"`
	OutputTokens         int `json:"output_tokens"`
	CacheReadInputTokens int `json:"cache_read_input_tokens"`
}

// handleFrame parses and dispatches one Anthropic SSE frame.
func (a *anthropicAccumulator) handleFrame(frame sseFrame) error {
	trimmed := strings.TrimSpace(frame.Data)
	// Ignore empty heartbeats.
	if trimmed == "" {
		return nil
	}
	var ev anthropicEvent
	// Surface malformed JSON payloads immediately.
	if err := json.Unmarshal([]byte(trimmed), &ev); err != nil {
		return fmt.Errorf("decode anthropic SSE event: %w", err)
	}
	evType := firstNonEmpty(ev.Type, frame.Event)
	return a.dispatchEvent(evType, &ev)
}

// dispatchEvent routes an Anthropic SSE event by type.
func (a *anthropicAccumulator) dispatchEvent(evType string, ev *anthropicEvent) error {
	switch evType {
	case "message_start":
		a.applyStartUsage(ev)
	case "content_block_start":
		a.startBlock(ev)
	case "content_block_delta":
		a.applyBlockDelta(ev)
	case "message_delta":
		a.applyDeltaUsage(ev)
	case "error":
		// Return explicit stream error message when provided.
		if ev.Error != nil && ev.Error.Message != "" {
			return fmt.Errorf("anthropic stream error: %s", ev.Error.Message)
		}
		return fmt.Errorf("anthropic stream error")
	}
	return nil
}

// applyStartUsage records input and cache-read token counts from message_start.
func (a *anthropicAccumulator) applyStartUsage(ev *anthropicEvent) {
	// Guard against missing message or usage metadata.
	if ev.Message == nil || ev.Message.Usage == nil {
		return
	}
	a.usage.InputTokens = ev.Message.Usage.InputTokens
	a.usage.CachedTokens = ev.Message.Usage.CacheReadInputTokens
}

// applyDeltaUsage updates cumulative output token count from message_delta.
func (a *anthropicAccumulator) applyDeltaUsage(ev *anthropicEvent) {
	// Guard against missing usage block.
	if ev.Usage == nil {
		return
	}
	// Preserve earlier input tokens while updating output token count.
	if ev.Usage.OutputTokens > 0 {
		a.usage.OutputTokens = ev.Usage.OutputTokens
	}
}

// startBlock initializes a tracked ToolCall when a tool_use content block starts.
func (a *anthropicAccumulator) startBlock(ev *anthropicEvent) {
	// Ignore non-tool content blocks (text/thinking) since they stream directly.
	if ev.ContentBlock == nil || ev.ContentBlock.Type != "tool_use" {
		return
	}
	a.blocks[ev.Index] = &ToolCall{
		ID:   ev.ContentBlock.ID,
		Name: ev.ContentBlock.Name,
	}
	a.order = append(a.order, ev.Index)
}

// applyBlockDelta appends text, thinking, or partial tool JSON from content_block_delta.
func (a *anthropicAccumulator) applyBlockDelta(ev *anthropicEvent) {
	// Guard against missing delta payload.
	if ev.Delta == nil {
		return
	}
	switch ev.Delta.Type {
	case "text_delta":
		a.appendText(ev.Delta.Text)
	case "thinking_delta":
		a.appendThinking(ev.Delta.Thinking)
	case "input_json_delta":
		if tc, ok := a.blocks[ev.Index]; ok {
			tc.RawArgs += ev.Delta.PartialJSON
		}
	}
}

// appendText records and emits an Anthropic text_delta fragment.
func (a *anthropicAccumulator) appendText(text string) {
	// Skip zero-length fragments.
	if text == "" {
		return
	}
	a.text.WriteString(text)
	emitEvent(a.emit, "text.delta", map[string]any{"text": text})
}

// appendThinking records and emits an Anthropic thinking_delta fragment.
func (a *anthropicAccumulator) appendThinking(thinking string) {
	// Skip zero-length fragments.
	if thinking == "" {
		return
	}
	a.reasoning.WriteString(thinking)
	emitEvent(a.emit, "reasoning.delta", map[string]any{"text": thinking})
}

// result finalizes accumulated tool_use blocks and returns the StreamResult.
func (a *anthropicAccumulator) result() StreamResult {
	calls := make([]ToolCall, 0, len(a.order))
	for _, idx := range a.order {
		tc := a.blocks[idx]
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
