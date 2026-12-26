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
	endpoint := joinURL(req.Model.BaseURL, "/v1/messages")
	resp, err := doWithRetry(ctx, hc, req.Model, func() (*http.Request, error) {
		httpReq, reqErr := newAnthropicRequest(endpoint, req.Model.APIKey, req.Model.Headers, nil)
		// Abort immediately if request URL or headers fail validation.
		if reqErr != nil {
			return nil, reqErr
		}
		return finalizeRequestWithLifecycle(ctx, req.Model, httpReq, buildAnthropicPayloadMap(req))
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

// newAnthropicRequest builds an HTTP POST request with Anthropic authentication, version, and custom headers.
func newAnthropicRequest(endpoint, apiKey string, headers map[string]string, body []byte) (*http.Request, error) {
	httpReq, err := http.NewRequest(http.MethodPost, endpoint, bytes.NewReader(body))
	// Surface URL/request construction errors immediately.
	if err != nil {
		return nil, err
	}
	httpReq.Header.Set("Content-Type", "application/json")
	httpReq.Header.Set("Accept", "text/event-stream")
	httpReq.Header.Set("anthropic-version", "2023-06-01")
	trimmedKey := strings.TrimSpace(apiKey)
	// Attach x-api-key header only when a non-empty API key is configured.
	if trimmedKey != "" {
		httpReq.Header.Set("x-api-key", trimmedKey)
	}
	// Attach resolved model-level custom headers after defaults.
	applyCustomHeaders(httpReq, headers)
	return httpReq, nil
}

// buildAnthropicPayloadMap translates a canonical StreamRequest into an Anthropic Messages JSON map.
func buildAnthropicPayloadMap(req StreamRequest) map[string]any {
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
	// Attach system prompt when non-empty, adding an ephemeral cache breakpoint when prompt caching is enabled.
	if req.Instructions != "" {
		if req.Model.PromptCache {
			payload["system"] = []map[string]any{{
				"type":          "text",
				"text":          req.Instructions,
				"cache_control": map[string]any{"type": "ephemeral"},
			}}
		} else {
			payload["system"] = req.Instructions
		}
	}
	// Attach tool definitions when active tools exist.
	if len(req.Tools) > 0 {
		payload["tools"] = convertAnthropicTools(req.Tools, req.Model.PromptCache)
	}
	// Wire structured JSON Schema output via Anthropic output_config.format when declared.
	if len(req.OutputSchema) > 0 {
		payload["output_config"] = map[string]any{
			"format": map[string]any{
				"type":   "json_schema",
				"schema": req.OutputSchema,
			},
		}
	}
	applyAnthropicGeneration(payload, req.Model, maxTokens)
	return payload
}

// applyAnthropicGeneration adds sampling and extended-thinking controls to the Anthropic payload.
func applyAnthropicGeneration(payload map[string]any, cfg ModelConfig, maxTokens int) {
	// Respect tri-state thinking settings including explicit false and custom ThinkingBudget.
	if applyAnthropicThinking(payload, cfg, maxTokens) {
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

// applyAnthropicThinking encodes tri-state thinking settings and returns true when extended thinking is enabled.
func applyAnthropicThinking(payload map[string]any, cfg ModelConfig, maxTokens int) bool {
	eff := cfg.EffectiveThinking()
	// Emit explicit disabled block when thinking is turned off.
	if eff != nil && !*eff {
		payload["thinking"] = map[string]any{"type": "disabled"}
		return false
	}
	// Skip thinking configuration unless thinking is enabled or reasoning effort implies a budget.
	if eff == nil && strings.TrimSpace(cfg.ReasoningEffort) == "" {
		return false
	}
	budget := resolveAnthropicThinkingBudget(cfg)
	// Raise default max_tokens when caller supplied a large ThinkingBudget without an explicit maxOutputTokens cap.
	if cfg.MaxOutputTokens == nil && maxTokens <= budget {
		maxTokens = budget + 1024
		payload["max_tokens"] = maxTokens
	} else if maxTokens <= budget {
		// Clamp budget strictly below an explicit max_tokens cap so Anthropic accepts the request.
		budget = maxTokens / 2
	}
	if budget >= 1024 {
		payload["thinking"] = map[string]any{"type": "enabled", "budget_tokens": budget}
		return true
	}
	return false
}

// resolveAnthropicThinkingBudget selects explicit ThinkingBudget, effort-mapped budget, or Anthropic's 1024 minimum.
func resolveAnthropicThinkingBudget(cfg ModelConfig) int {
	// Honor explicit ThinkingBudget when configured above zero.
	if cfg.ThinkingBudget != nil && *cfg.ThinkingBudget > 0 {
		return *cfg.ThinkingBudget
	}
	switch strings.ToLower(strings.TrimSpace(cfg.ReasoningEffort)) {
	case "low":
		return 2048
	case "medium":
		return 4096
	case "high":
		return 8192
	case "xhigh":
		return 16384
	default:
		return 1024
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
			"content":     formatToolMessageText(msg),
		}}
	}
	role := msg.Role
	// Default empty or system-like turn roles safely to user.
	if role != "assistant" {
		role = "user"
	}
	var blocks []map[string]any
	for _, part := range msg.Content {
		if part.Type == "tool_call" {
			continue
		}
		if block, ok := anthropicContentBlock(part); ok {
			blocks = append(blocks, block)
		}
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

// anthropicContentBlock maps a canonical ContentPart into an Anthropic content block.
func anthropicContentBlock(part contract.ContentPart) (map[string]any, bool) {
	if isTextPart(part) {
		if part.Text == "" {
			return nil, false
		}
		return map[string]any{"type": "text", "text": part.Text}, true
	}
	switch part.Type {
	case "image":
		return anthropicSourceBlock("image", part, "image/png"), true
	case "file":
		return anthropicSourceBlock("document", part, "application/pdf"), true
	case "audio", "video":
		return map[string]any{"type": "text", "text": formatMediaPlaceholder(part.Type, part)}, true
	case "data":
		return map[string]any{"type": "text", "text": marshalDataPart(part.Data)}, true
	case "asset_ref":
		return map[string]any{"type": "text", "text": formatAssetRef(part)}, true
	default:
		return nil, false
	}
}

// anthropicSourceBlock builds an Anthropic base64 or URL media block, falling back to descriptive text.
func anthropicSourceBlock(blockType string, part contract.ContentPart, defaultMime string) map[string]any {
	if part.Base64 != "" {
		return map[string]any{
			"type": blockType,
			"source": map[string]any{
				"type":       "base64",
				"media_type": mimeOrDefault(part.MimeType, defaultMime),
				"data":       part.Base64,
			},
		}
	}
	if part.URL != "" {
		return map[string]any{
			"type": blockType,
			"source": map[string]any{
				"type": "url",
				"url":  part.URL,
			},
		}
	}
	return map[string]any{"type": "text", "text": formatMediaPlaceholder(part.Type, part)}
}

// convertAnthropicTools formats canonical ToolSchemas into Anthropic tool definitions with optional prompt caching.
func convertAnthropicTools(tools []contract.ToolSchema, promptCache bool) []map[string]any {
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
	// Mark the final tool entry as an ephemeral cache breakpoint so the full tool prefix is cached.
	if promptCache && len(out) > 0 {
		out[len(out)-1]["cache_control"] = map[string]any{"type": "ephemeral"}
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
