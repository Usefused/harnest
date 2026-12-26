// Package llm implements native streaming HTTP clients for OpenAI, Anthropic, and Gemini model APIs.
package llm

import (
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"strings"

	"harnest.dev/harnest/internal/goruntime/contract"
)

// chatAccumulator tracks incremental text, reasoning, indexed tool calls, and usage for Chat Completions SSE.
type chatAccumulator struct {
	emit      contract.EmitFunc
	text      strings.Builder
	reasoning strings.Builder
	calls     map[int]*ToolCall
	maxIndex  int
	usage     Usage
}

// streamOpenAIChat invokes the OpenAI Chat Completions API over SSE and aggregates the turn result.
func streamOpenAIChat(ctx context.Context, hc *http.Client, req StreamRequest, emit contract.EmitFunc) (StreamResult, error) {
	endpoint := joinURL(req.Model.BaseURL, "/chat/completions")
	resp, err := doWithRetry(ctx, hc, req.Model, func() (*http.Request, error) {
		httpReq, reqErr := newJSONRequest(endpoint, req.Model.APIKey, req.Model.Headers, nil)
		// Abort immediately if request URL or headers fail validation.
		if reqErr != nil {
			return nil, reqErr
		}
		return finalizeRequestWithLifecycle(ctx, req.Model, httpReq, buildChatPayloadMap(req))
	})
	// Propagate terminal HTTP or context errors to the turn loop.
	if err != nil {
		return StreamResult{}, err
	}
	defer resp.Body.Close()

	acc := &chatAccumulator{
		emit:     emit,
		calls:    make(map[int]*ToolCall),
		maxIndex: -1,
	}
	// Parse SSE frames sequentially until [DONE] or EOF.
	if err := readSSE(resp.Body, acc.handleFrame); err != nil {
		return StreamResult{}, err
	}
	return acc.result(), nil
}

// buildChatPayloadMap translates a canonical StreamRequest into an OpenAI Chat Completions JSON map.
func buildChatPayloadMap(req StreamRequest) map[string]any {
	payload := map[string]any{
		"model":          req.Model.Model,
		"messages":       convertChatMessages(req.Instructions, req.Messages),
		"stream":         true,
		"stream_options": map[string]any{"include_usage": true},
	}
	// Attach function tool definitions only when active tools exist.
	if len(req.Tools) > 0 {
		payload["tools"] = convertChatTools(req.Tools)
	}
	// Wire structured JSON Schema output into OpenAI Chat response_format when declared.
	if len(req.OutputSchema) > 0 {
		payload["response_format"] = map[string]any{
			"type": "json_schema",
			"json_schema": map[string]any{
				"name":   "output",
				"schema": req.OutputSchema,
				"strict": true,
			},
		}
	}
	applyChatGeneration(payload, req.Model)
	return payload
}

// applyChatGeneration copies sampling and reasoning effort parameters into the Chat payload.
func applyChatGeneration(payload map[string]any, cfg ModelConfig) {
	// Include optional temperature when configured.
	if cfg.Temperature != nil {
		payload["temperature"] = *cfg.Temperature
	}
	// Map output token cap to max_tokens.
	if cfg.MaxOutputTokens != nil {
		payload["max_tokens"] = *cfg.MaxOutputTokens
	}
	// Include top_p when configured.
	if cfg.TopP != nil {
		payload["top_p"] = *cfg.TopP
	}
	applyChatReasoning(payload, cfg)
}

// applyChatReasoning maps ReasoningEffort or tri-state EffectiveThinking onto Chat reasoning_effort.
func applyChatReasoning(payload map[string]any, cfg ModelConfig) {
	// Attach explicit reasoning_effort when configured for reasoning-capable models.
	if cfg.ReasoningEffort != "" {
		payload["reasoning_effort"] = cfg.ReasoningEffort
		return
	}
	// Honor tri-state thinking flags so explicit false disables reasoning on Chat Completions models.
	if eff := cfg.EffectiveThinking(); eff != nil {
		effort := "none"
		if *eff {
			effort = "medium"
		}
		payload["reasoning_effort"] = effort
	}
}

// convertChatMessages builds the OpenAI chat message list starting with optional system instructions.
func convertChatMessages(instructions string, msgs []contract.Message) []map[string]any {
	out := make([]map[string]any, 0, len(msgs)+1)
	// Prepend system instruction first for prompt-cache prefix stability.
	if instructions != "" {
		out = append(out, map[string]any{
			"role":    "system",
			"content": instructions,
		})
	}
	for _, msg := range msgs {
		out = append(out, convertSingleChatMessage(msg))
	}
	return out
}

// convertSingleChatMessage converts one canonical Message into a Chat Completions message object.
func convertSingleChatMessage(msg contract.Message) map[string]any {
	role := msg.Role
	// Default empty role to user.
	if role == "" {
		role = "user"
	}
	var content any = messageText(msg)
	// Tool outputs stay plain strings in Chat Completions; user/assistant messages may carry multimodal arrays.
	if role == "tool" {
		content = formatToolMessageText(msg)
	} else if hasMultimodalParts(msg) {
		content = convertChatParts(msg.Content)
	}
	item := map[string]any{
		"role":    role,
		"content": content,
	}
	// Attach tool_call_id on tool result messages.
	if role == "tool" && msg.ToolCallID != "" {
		item["tool_call_id"] = msg.ToolCallID
	}
	// Serialize embedded assistant tool calls onto the OpenAI tool_calls array.
	if calls := extractToolCalls(msg); len(calls) > 0 {
		item["tool_calls"] = encodeChatToolCalls(calls)
	}
	return item
}

// convertChatParts encodes canonical ContentParts into OpenAI Chat Completions content blocks.
func convertChatParts(parts []contract.ContentPart) []map[string]any {
	out := make([]map[string]any, 0, len(parts))
	for _, part := range parts {
		if part.Type == "tool_call" {
			continue
		}
		if item, ok := chatContentPart(part); ok {
			out = append(out, item)
		}
	}
	return out
}

// chatContentPart maps a single ContentPart into an OpenAI Chat Completions content object.
func chatContentPart(part contract.ContentPart) (map[string]any, bool) {
	if isTextPart(part) {
		if part.Text == "" {
			return nil, false
		}
		return map[string]any{"type": "text", "text": part.Text}, true
	}
	switch part.Type {
	case "image":
		return chatImagePart(part), true
	case "audio":
		return chatAudioPart(part), true
	case "file":
		return chatFilePart(part), true
	case "video":
		return map[string]any{"type": "text", "text": formatMediaPlaceholder("video", part)}, true
	case "data":
		return map[string]any{"type": "text", "text": marshalDataPart(part.Data)}, true
	case "asset_ref":
		return map[string]any{"type": "text", "text": formatAssetRef(part)}, true
	default:
		return nil, false
	}
}

// chatImagePart serializes an image ContentPart for Chat Completions.
func chatImagePart(part contract.ContentPart) map[string]any {
	if ref := urlOrDataURI(part, "image/png"); ref != "" {
		return map[string]any{"type": "image_url", "image_url": map[string]any{"url": ref}}
	}
	return map[string]any{"type": "text", "text": formatMediaPlaceholder("image", part)}
}

// chatAudioPart serializes an audio ContentPart for Chat Completions.
func chatAudioPart(part contract.ContentPart) map[string]any {
	if part.Base64 != "" {
		return map[string]any{
			"type": "input_audio",
			"input_audio": map[string]any{
				"data":   part.Base64,
				"format": audioFormat(part.MimeType),
			},
		}
	}
	return map[string]any{"type": "text", "text": formatMediaPlaceholder("audio", part)}
}

// chatFilePart serializes a file ContentPart for Chat Completions.
func chatFilePart(part contract.ContentPart) map[string]any {
	if part.URL != "" {
		return map[string]any{"type": "file", "file": map[string]any{"filename": part.Filename, "file_url": part.URL}}
	}
	if dataURI := urlOrDataURI(part, "application/octet-stream"); dataURI != "" {
		return map[string]any{"type": "file", "file": map[string]any{"filename": part.Filename, "file_data": dataURI}}
	}
	return map[string]any{"type": "text", "text": formatMediaPlaceholder("file", part)}
}

// encodeChatToolCalls formats canonical ToolCalls into OpenAI Chat assistant tool_calls objects.
func encodeChatToolCalls(calls []ToolCall) []map[string]any {
	out := make([]map[string]any, 0, len(calls))
	for _, tc := range calls {
		args, _ := json.Marshal(tc.Arguments)
		out = append(out, map[string]any{
			"id":   tc.ID,
			"type": "function",
			"function": map[string]any{
				"name":      tc.Name,
				"arguments": string(args),
			},
		})
	}
	return out
}

// convertChatTools formats canonical ToolSchemas into OpenAI Chat function tool declarations.
func convertChatTools(tools []contract.ToolSchema) []map[string]any {
	out := make([]map[string]any, 0, len(tools))
	for _, t := range tools {
		params := t.InputSchema
		// Provide an empty object schema when none was specified.
		if params == nil {
			params = map[string]any{"type": "object", "properties": map[string]any{}}
		}
		out = append(out, map[string]any{
			"type": "function",
			"function": map[string]any{
				"name":        t.Name,
				"description": t.Description,
				"parameters":  params,
			},
		})
	}
	return out
}

// chatStreamChunk models one SSE JSON payload chunk from Chat Completions.
type chatStreamChunk struct {
	Choices []chatChoice `json:"choices"`
	Usage   *chatUsage   `json:"usage"`
	Error   *struct {
		Message string `json:"message"`
	} `json:"error"`
}

// chatChoice holds the incremental delta within a single choice.
type chatChoice struct {
	Delta struct {
		Content          string              `json:"content"`
		ReasoningContent string              `json:"reasoning_content"`
		Reasoning        string              `json:"reasoning"`
		ToolCalls        []chatToolCallDelta `json:"tool_calls"`
	} `json:"delta"`
}

// chatToolCallDelta captures one indexed tool call delta fragment.
type chatToolCallDelta struct {
	Index    int    `json:"index"`
	ID       string `json:"id"`
	Function struct {
		Name      string `json:"name"`
		Arguments string `json:"arguments"`
	} `json:"function"`
}

// chatUsage models token counts emitted in the final Chat Completions chunk.
type chatUsage struct {
	PromptTokens        int `json:"prompt_tokens"`
	CompletionTokens    int `json:"completion_tokens"`
	PromptTokensDetails struct {
		CachedTokens int `json:"cached_tokens"`
	} `json:"prompt_tokens_details"`
}

// handleFrame parses one Chat Completions SSE frame and updates accumulator state.
func (a *chatAccumulator) handleFrame(frame sseFrame) error {
	trimmed := strings.TrimSpace(frame.Data)
	// Stop parsing on empty heartbeats or the standard [DONE] sentinel.
	if trimmed == "" || trimmed == "[DONE]" {
		return nil
	}
	var chunk chatStreamChunk
	// Surface malformed JSON rather than losing partial response data.
	if err := json.Unmarshal([]byte(trimmed), &chunk); err != nil {
		return fmt.Errorf("decode chat completions SSE chunk: %w", err)
	}
	// Propagate inline stream error objects reported by proxies or compatible endpoints.
	if chunk.Error != nil && chunk.Error.Message != "" {
		return fmt.Errorf("chat completions stream error: %s", chunk.Error.Message)
	}
	a.applyUsage(chunk.Usage)
	// Process primary choice delta when present.
	if len(chunk.Choices) > 0 {
		a.applyDelta(&chunk.Choices[0])
	}
	return nil
}

// applyUsage updates token accounting when usage metadata is present on a chunk.
func (a *chatAccumulator) applyUsage(u *chatUsage) {
	// Ignore chunks without usage (most intermediate chunks omit usage).
	if u == nil {
		return
	}
	a.usage = Usage{
		InputTokens:  u.PromptTokens,
		OutputTokens: u.CompletionTokens,
		CachedTokens: u.PromptTokensDetails.CachedTokens,
	}
}

// applyDelta records text, reasoning, and tool call fragments from one choice delta.
func (a *chatAccumulator) applyDelta(ch *chatChoice) {
	reasoning := firstNonEmpty(ch.Delta.ReasoningContent, ch.Delta.Reasoning)
	// Emit reasoning tokens before text tokens when both appear in one chunk.
	if reasoning != "" {
		a.reasoning.WriteString(reasoning)
		emitEvent(a.emit, "reasoning.delta", map[string]any{"text": reasoning})
	}
	// Emit assistant text deltas when non-empty.
	if ch.Delta.Content != "" {
		a.text.WriteString(ch.Delta.Content)
		emitEvent(a.emit, "text.delta", map[string]any{"text": ch.Delta.Content})
	}
	for _, tc := range ch.Delta.ToolCalls {
		a.applyToolDelta(tc)
	}
}

// applyToolDelta merges a single indexed tool call delta into the tracked call map.
func (a *chatAccumulator) applyToolDelta(delta chatToolCallDelta) {
	tc, ok := a.calls[delta.Index]
	// Initialize slot on first fragment for this index.
	if !ok {
		tc = &ToolCall{}
		a.calls[delta.Index] = tc
		if delta.Index > a.maxIndex {
			a.maxIndex = delta.Index
		}
	}
	// Populate call ID and name when provided in the initial fragment.
	if delta.ID != "" {
		tc.ID = delta.ID
	}
	// Set call name once so compatible endpoints that repeat the full name do not duplicate it.
	if delta.Function.Name != "" && tc.Name == "" {
		tc.Name = delta.Function.Name
	}
	if delta.Function.Arguments != "" {
		tc.RawArgs += delta.Function.Arguments
	}
}

// result finalizes indexed tool calls in deterministic index order and returns StreamResult.
func (a *chatAccumulator) result() StreamResult {
	var calls []ToolCall
	for i := 0; i <= a.maxIndex; i++ {
		tc, ok := a.calls[i]
		// Skip sparse gaps if any upstream omitted an index.
		if !ok {
			continue
		}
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
