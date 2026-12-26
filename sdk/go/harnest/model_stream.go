// Standard-library SSE streaming client for OpenAI Chat Completions and Responses with ModelLifecycle hooks.
package harnest

import (
	"bufio"
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"strings"
	"sync/atomic"
)

// Stream executes one streaming model call through the model's custom ModelLifecycle and HTTP transport.
func (m *Model) Stream(ctx context.Context, req ModelStreamRequest, emit func(ModelStreamEvent)) (ModelStreamResult, error) {
	// Reject nil model receivers with a clear diagnostic error.
	if m == nil {
		return ModelStreamResult{}, fmt.Errorf("harnest: model is nil")
	}
	resolved := m.resolveRuntimeModelConfig(req.Model)
	hc, err := m.transportClient(ctx, resolved)
	// Notify OnError if custom transport creation fails.
	if err != nil {
		m.notifyError(ctx, err, resolved)
		return ModelStreamResult{}, err
	}
	res, err := m.executeStreamProtocol(ctx, hc, resolved, req, emit)
	// Notify OnError before propagating any upstream HTTP or SSE stream failure.
	if err != nil {
		m.notifyError(ctx, err, resolved)
		return ModelStreamResult{}, err
	}
	return m.finalizeResponse(ctx, res, resolved)
}

// Close releases cached HTTP transport state and invokes ModelLifecycle.Close when configured.
func (m *Model) Close(ctx context.Context) error {
	// Nothing to close on a nil model pointer.
	if m == nil {
		return nil
	}
	m.mu.Lock()
	m.client = nil
	lifecycle := m.cfg.Lifecycle
	resolved := m.resolveRuntimeModelConfig(nil)
	m.mu.Unlock()

	// Skip lifecycle callback when no custom ModelLifecycle was attached.
	if lifecycle == nil {
		return nil
	}
	return lifecycle.Close(ctx, resolved)
}

// transportClient returns the cached custom http.Client from CreateTransport or a stdlib default client.
func (m *Model) transportClient(ctx context.Context, resolved ModelConfig) (*http.Client, error) {
	m.mu.Lock()
	defer m.mu.Unlock()
	// Reuse previously created transport so TLS sessions and connection pools persist across turns.
	if m.client != nil {
		return m.client, nil
	}
	// Ask ModelLifecycle for a custom transport (such as mTLS) when configured.
	if m.cfg.Lifecycle != nil {
		custom, err := m.cfg.Lifecycle.CreateTransport(ctx, resolved)
		// Propagate custom transport initialization failures directly.
		if err != nil {
			return nil, err
		}
		// Cache non-nil custom client returned by the author's lifecycle.
		if custom != nil {
			m.client = custom
			return m.client, nil
		}
	}
	client, err := certifiedClient(resolved.TLS)
	if err != nil {
		return nil, err
	}
	m.client = client
	return m.client, nil
}

// finalizeResponse runs ModelLifecycle.AfterResponse when configured and notifies OnError on hook failure.
func (m *Model) finalizeResponse(ctx context.Context, res ModelStreamResult, resolved ModelConfig) (ModelStreamResult, error) {
	// Return raw stream result directly when no custom lifecycle is registered.
	if m.cfg.Lifecycle == nil {
		return res, nil
	}
	updated, err := m.cfg.Lifecycle.AfterResponse(ctx, res, resolved)
	// Report AfterResponse errors to OnError for consistent lifecycle observability.
	if err != nil {
		m.notifyError(ctx, err, resolved)
		return ModelStreamResult{}, err
	}
	return updated, nil
}

// notifyError invokes ModelLifecycle.OnError when a custom lifecycle is attached.
func (m *Model) notifyError(ctx context.Context, err error, resolved ModelConfig) {
	// Guard against nil lifecycles or nil errors.
	if m.cfg.Lifecycle == nil || err == nil {
		return
	}
	m.cfg.Lifecycle.OnError(ctx, err, resolved)
}

// executeStreamProtocol dispatches streaming according to the model's configured APIStyle.
func (m *Model) executeStreamProtocol(ctx context.Context, hc *http.Client, resolved ModelConfig, req ModelStreamRequest, emit func(ModelStreamEvent)) (ModelStreamResult, error) {
	// Dispatch OpenAI Responses, Chat Completions, Anthropic Messages, or Gemini SSE framing.
	switch resolved.APIStyle {
	case APIStyleResponses:
		return m.streamResponsesAPI(ctx, hc, resolved, req, emit)
	case APIStyleChatCompletions:
		return m.streamChatCompletionsAPI(ctx, hc, resolved, req, emit)
	case APIStyleAnthropicMessages:
		return m.streamAnthropicMessagesAPI(ctx, hc, resolved, req, emit)
	case APIStyleGemini:
		return m.streamGeminiAPI(ctx, hc, resolved, req, emit)
	default:
		return ModelStreamResult{}, fmt.Errorf("harnest: unsupported model apiStyle %q for Go ModelLifecycle streaming", resolved.APIStyle)
	}
}

// prepareLifecycleRequest builds the HTTP request, runs BeforeRequest, and re-encodes any mutated JSON payload.
func (m *Model) prepareLifecycleRequest(ctx context.Context, endpoint string, resolved ModelConfig, payload map[string]any) (*http.Request, error) {
	initialBytes, err := json.Marshal(payload)
	// Fail immediately if initial request map contains unserializable values.
	if err != nil {
		return nil, fmt.Errorf("marshal model payload: %w", err)
	}
	httpReq, err := http.NewRequestWithContext(ctx, http.MethodPost, endpoint, bytes.NewReader(initialBytes))
	// Surface malformed endpoint URLs before running hooks.
	if err != nil {
		return nil, err
	}
	httpReq.Header.Set("Content-Type", "application/json")
	httpReq.Header.Set("Accept", "text/event-stream")
	applyAuthAndCustomHeaders(httpReq, resolved)

	// Invoke BeforeRequest so custom lifecycles can mutate headers, strip Authorization, or rewrite body fields.
	if m.cfg.Lifecycle != nil {
		mutated, err := m.cfg.Lifecycle.BeforeRequest(ctx, httpReq, payload, resolved)
		// Abort upstream call when BeforeRequest rejects or fails.
		if err != nil {
			return nil, err
		}
		// Replace payload map when BeforeRequest returns a non-nil replacement.
		if mutated != nil {
			payload = mutated
		}
	}
	// Strip Authorization header when empty API key mode left an empty or blank Bearer header.
	if resolved.AllowEmptyAPIKey && strings.TrimSpace(resolved.APIKey) == "" {
		stripEmptyBearerHeader(httpReq)
	}
	return resetRequestJSONBody(httpReq, payload)
}

// applyAuthAndCustomHeaders attaches optional Bearer auth and configured custom headers to httpReq.
func applyAuthAndCustomHeaders(httpReq *http.Request, resolved ModelConfig) {
	apiKey := strings.TrimSpace(resolved.APIKey)
	// Only set Authorization when a non-empty API key is present and not a placeholder empty token.
	if apiKey != "" {
		httpReq.Header.Set("Authorization", "Bearer "+apiKey)
	}
	for k, v := range resolved.Headers {
		// Skip blank header names to keep net/http header maps valid.
		if strings.TrimSpace(k) != "" {
			httpReq.Header.Set(k, v)
		}
	}
}

// stripEmptyBearerHeader removes empty "Bearer" Authorization headers while preserving custom auth set by BeforeRequest.
func stripEmptyBearerHeader(httpReq *http.Request) {
	auth := strings.TrimSpace(httpReq.Header.Get("Authorization"))
	// Only delete Authorization when it is blank or an empty Bearer prefix, keeping custom tokens intact.
	if auth == "" || strings.EqualFold(auth, "Bearer") {
		httpReq.Header.Del("Authorization")
	}
}

// resetRequestJSONBody marshals payload onto httpReq.Body and updates ContentLength and GetBody.
func resetRequestJSONBody(httpReq *http.Request, payload map[string]any) (*http.Request, error) {
	finalBytes, err := json.Marshal(payload)
	// Surface JSON encoding errors caused by custom BeforeRequest mutations.
	if err != nil {
		return nil, fmt.Errorf("marshal mutated model payload: %w", err)
	}
	httpReq.Body = io.NopCloser(bytes.NewReader(finalBytes))
	httpReq.ContentLength = int64(len(finalBytes))
	httpReq.GetBody = func() (io.ReadCloser, error) {
		return io.NopCloser(bytes.NewReader(finalBytes)), nil
	}
	return httpReq, nil
}

// openSSEStream executes httpReq and verifies a 2xx streaming response status.
func openSSEStream(hc *http.Client, httpReq *http.Request) (*http.Response, error) {
	resp, err := hc.Do(httpReq)
	// Propagate transport, TLS, or context cancellation errors directly.
	if err != nil {
		return nil, err
	}
	// Convert non-2xx upstream status codes into descriptive errors with response snippet.
	if resp.StatusCode < 200 || resp.StatusCode >= 300 {
		defer resp.Body.Close()
		snippet, _ := io.ReadAll(io.LimitReader(resp.Body, 4096))
		return nil, fmt.Errorf("model HTTP %d: %s", resp.StatusCode, strings.TrimSpace(string(snippet)))
	}
	return resp, nil
}

// streamChatCompletionsAPI executes an OpenAI Chat Completions streaming call and aggregates events.
func (m *Model) streamChatCompletionsAPI(ctx context.Context, hc *http.Client, resolved ModelConfig, req ModelStreamRequest, emit func(ModelStreamEvent)) (ModelStreamResult, error) {
	payload := buildChatCompletionsPayload(resolved, req)
	endpoint := joinEndpointURL(resolved.BaseURL, "/chat/completions")
	httpReq, err := m.prepareLifecycleRequest(ctx, endpoint, resolved, payload)
	// Abort before network dial if BeforeRequest failed.
	if err != nil {
		return ModelStreamResult{}, err
	}
	resp, err := openSSEStream(hc, httpReq)
	// Propagate upstream connection or HTTP status errors.
	if err != nil {
		return ModelStreamResult{}, err
	}
	defer resp.Body.Close()

	acc := &chatStreamState{emit: emit, calls: make(map[int]*ModelToolCall), maxIdx: -1}
	// Consume SSE stream frames until [DONE] or EOF.
	if err := consumeSSE(resp.Body, acc.onFrame); err != nil {
		return ModelStreamResult{}, err
	}
	return acc.finalize(), nil
}

// buildChatCompletionsPayload constructs the OpenAI Chat Completions request body map.
func buildChatCompletionsPayload(resolved ModelConfig, req ModelStreamRequest) map[string]any {
	payload := map[string]any{
		"model":          resolved.Model,
		"messages":       encodeChatMessages(req.Instructions, req.Messages),
		"stream":         true,
		"stream_options": map[string]any{"include_usage": true},
	}
	// Include function tool schemas only when tools are active for this turn.
	if len(req.Tools) > 0 {
		payload["tools"] = encodeChatTools(req.Tools)
	}
	applySamplingParams(payload, resolved, "max_tokens", false)
	return payload
}

// encodeChatMessages converts canonical ModelMessages into OpenAI Chat Completions messages.
func encodeChatMessages(instructions string, msgs []ModelMessage) []map[string]any {
	out := make([]map[string]any, 0, len(msgs)+1)
	// Prepend system instructions first when present.
	if instructions != "" {
		out = append(out, map[string]any{"role": "system", "content": instructions})
	}
	for _, msg := range msgs {
		out = append(out, encodeSingleChatMessage(msg))
	}
	return out
}

// encodeSingleChatMessage converts one ModelMessage into a Chat Completions message object.
func encodeSingleChatMessage(msg ModelMessage) map[string]any {
	role := msg.Role
	// Default empty message roles to user.
	if role == "" {
		role = "user"
	}
	item := map[string]any{
		"role":    role,
		"content": extractMessageText(msg),
	}
	// Preserve tool_call_id correlation on tool result turns.
	if role == "tool" && msg.ToolCallID != "" {
		item["tool_call_id"] = msg.ToolCallID
	}
	// Attach assistant tool_calls array when message content carries tool_call parts.
	if calls := extractMessageToolCalls(msg); len(calls) > 0 {
		item["tool_calls"] = formatChatToolCalls(calls)
	}
	return item
}

// formatChatToolCalls serializes ModelToolCalls into OpenAI Chat Completions assistant tool_calls entries.
func formatChatToolCalls(calls []ModelToolCall) []map[string]any {
	out := make([]map[string]any, 0, len(calls))
	for _, tc := range calls {
		rawArgs, _ := json.Marshal(tc.Arguments)
		out = append(out, map[string]any{
			"id":   tc.ID,
			"type": "function",
			"function": map[string]any{
				"name":      tc.Name,
				"arguments": string(rawArgs),
			},
		})
	}
	return out
}

// encodeChatTools converts ModelToolSchemas into OpenAI Chat Completions function tool declarations.
func encodeChatTools(tools []ModelToolSchema) []map[string]any {
	out := make([]map[string]any, 0, len(tools))
	for _, t := range tools {
		schema := t.InputSchema
		// Ensure parameters is always a valid JSON Schema object.
		if schema == nil {
			schema = map[string]any{"type": "object", "properties": map[string]any{}}
		}
		out = append(out, map[string]any{
			"type": "function",
			"function": map[string]any{
				"name":        t.Name,
				"description": t.Description,
				"parameters":  schema,
			},
		})
	}
	return out
}

// applySamplingParams writes optional temperature, max tokens, top_p, and reasoning settings into payload.
func applySamplingParams(payload map[string]any, cfg ModelConfig, maxTokensKey string, nestedReasoning bool) {
	// Include temperature override when non-nil.
	if cfg.Temperature != nil {
		payload["temperature"] = *cfg.Temperature
	}
	// Include output token cap under protocol-specific key name.
	if cfg.MaxOutputTokens != nil {
		payload[maxTokensKey] = *cfg.MaxOutputTokens
	}
	// Include nucleus sampling override when non-nil.
	if cfg.TopP != nil {
		payload["top_p"] = *cfg.TopP
	}
	effort := resolveReasoningEffort(cfg)
	// Skip reasoning fields when neither ReasoningEffort nor Thinking was requested.
	if effort == "" {
		return
	}
	// Responses API nests effort inside a reasoning object whereas Chat Completions uses reasoning_effort.
	if nestedReasoning {
		payload["reasoning"] = map[string]any{"effort": effort}
		return
	}
	payload["reasoning_effort"] = effort
}

// resolveReasoningEffort derives the effective reasoning effort from ReasoningEffort or Thinking boolean.
func resolveReasoningEffort(cfg ModelConfig) string {
	// Explicit ReasoningEffort takes precedence when set.
	if strings.TrimSpace(cfg.ReasoningEffort) != "" {
		return strings.TrimSpace(cfg.ReasoningEffort)
	}
	// Translate binary Thinking flag to portable medium/none effort levels matching Python LiteLLMModel.
	if cfg.Thinking != nil {
		// Map true to "medium" reasoning effort and false to "none".
		if *cfg.Thinking {
			return "medium"
		}
		return "none"
	}
	return ""
}

// chatStreamState accumulates incremental Chat Completions SSE chunks.
type chatStreamState struct {
	emit      func(ModelStreamEvent)
	text      strings.Builder
	reasoning strings.Builder
	calls     map[int]*ModelToolCall
	maxIdx    int
	usage     ModelUsage
	hasUsage  bool
}

// chatChunkPayload models one JSON SSE frame from OpenAI Chat Completions.
type chatChunkPayload struct {
	Choices []struct {
		Delta struct {
			Content          string `json:"content"`
			ReasoningContent string `json:"reasoning_content"`
			Reasoning        string `json:"reasoning"`
			ToolCalls        []struct {
				Index    int    `json:"index"`
				ID       string `json:"id"`
				Function struct {
					Name      string `json:"name"`
					Arguments string `json:"arguments"`
				} `json:"function"`
			} `json:"tool_calls"`
		} `json:"delta"`
	} `json:"choices"`
	Usage *struct {
		PromptTokens        int `json:"prompt_tokens"`
		CompletionTokens    int `json:"completion_tokens"`
		PromptTokensDetails struct {
			CachedTokens int `json:"cached_tokens"`
		} `json:"prompt_tokens_details"`
	} `json:"usage"`
	Error *struct {
		Message string `json:"message"`
	} `json:"error"`
}

// onFrame parses one Chat Completions SSE frame and emits incremental deltas.
func (s *chatStreamState) onFrame(_, data string) error {
	trimmed := strings.TrimSpace(data)
	// Ignore blank keepalives and the standard [DONE] stream terminator.
	if trimmed == "" || trimmed == "[DONE]" {
		return nil
	}
	var chunk chatChunkPayload
	// Surface malformed upstream JSON chunks immediately.
	if err := json.Unmarshal([]byte(trimmed), &chunk); err != nil {
		return fmt.Errorf("decode chat completions SSE chunk: %w", err)
	}
	// Surface upstream error payloads embedded inside 200 SSE streams.
	if chunk.Error != nil && chunk.Error.Message != "" {
		return fmt.Errorf("chat completions stream error: %s", chunk.Error.Message)
	}
	s.recordChunkUsage(&chunk)
	// Process primary choice delta when present.
	if len(chunk.Choices) > 0 {
		s.recordChoiceDelta(&chunk)
	}
	return nil
}

// recordChunkUsage captures final token accounting when a chunk carries usage statistics.
func (s *chatStreamState) recordChunkUsage(chunk *chatChunkPayload) {
	// Most intermediate delta chunks omit usage.
	if chunk.Usage == nil {
		return
	}
	s.usage = ModelUsage{
		InputTokens:  chunk.Usage.PromptTokens,
		OutputTokens: chunk.Usage.CompletionTokens,
		CachedTokens: chunk.Usage.PromptTokensDetails.CachedTokens,
	}
	s.hasUsage = true
}

// recordChoiceDelta emits reasoning/text deltas and accumulates indexed tool call argument fragments.
func (s *chatStreamState) recordChoiceDelta(chunk *chatChunkPayload) {
	delta := chunk.Choices[0].Delta
	reasoning := delta.ReasoningContent
	// Fall back to reasoning field used by compatible reasoning endpoints.
	if reasoning == "" {
		reasoning = delta.Reasoning
	}
	// Emit reasoning tokens before visible assistant text.
	if reasoning != "" {
		s.reasoning.WriteString(reasoning)
		emitStreamEvent(s.emit, ModelStreamEvent{
			Type: "reasoning.delta",
			Text: reasoning,
			Data: map[string]any{"text": reasoning},
		})
	}
	// Emit visible assistant text deltas when non-empty.
	if delta.Content != "" {
		s.text.WriteString(delta.Content)
		emitStreamEvent(s.emit, ModelStreamEvent{
			Type: "text.delta",
			Text: delta.Content,
			Data: map[string]any{"text": delta.Content},
		})
	}
	for _, tc := range delta.ToolCalls {
		s.mergeToolFragment(tc.Index, tc.ID, tc.Function.Name, tc.Function.Arguments)
	}
}

// mergeToolFragment appends one indexed tool call delta into the tracked tool calls map.
func (s *chatStreamState) mergeToolFragment(idx int, id, name, argsFrag string) {
	entry, exists := s.calls[idx]
	// Allocate a new tool call slot on first sight of this index.
	if !exists {
		entry = &ModelToolCall{}
		s.calls[idx] = entry
		// Track highest seen tool call index for deterministic final iteration.
		if idx > s.maxIdx {
			s.maxIdx = idx
		}
	}
	// Capture tool call ID from initial fragment.
	if id != "" {
		entry.ID = id
	}
	// Record function name once so endpoints repeating full names do not concatenate duplicates.
	if name != "" && entry.Name == "" {
		entry.Name = name
	}
	entry.rawArgs += argsFrag
}

// finalize parses accumulated tool call JSON arguments, emits tool.call and usage events, and returns the result.
func (s *chatStreamState) finalize() ModelStreamResult {
	var calls []ModelToolCall
	for i := 0; i <= s.maxIdx; i++ {
		entry, ok := s.calls[i]
		// Skip sparse indices if upstream omitted any slot.
		if !ok {
			continue
		}
		entry.Arguments = parseJSONArgsMap(entry.rawArgs)
		tcCopy := *entry
		calls = append(calls, tcCopy)
		emitStreamEvent(s.emit, ModelStreamEvent{
			Type:     "tool.call",
			ToolCall: &tcCopy,
			Data:     map[string]any{"id": tcCopy.ID, "name": tcCopy.Name, "arguments": tcCopy.Arguments},
		})
	}
	// Emit usage event when token counts were reported by upstream.
	if s.hasUsage {
		usageCopy := s.usage
		emitStreamEvent(s.emit, ModelStreamEvent{
			Type:  "usage",
			Usage: &usageCopy,
			Data: map[string]any{
				"input_tokens":  usageCopy.InputTokens,
				"output_tokens": usageCopy.OutputTokens,
				"cached_tokens": usageCopy.CachedTokens,
			},
		})
	}
	return ModelStreamResult{
		Text:      s.text.String(),
		Reasoning: s.reasoning.String(),
		ToolCalls: calls,
		Usage:     s.usage,
	}
}

// streamResponsesAPI executes an OpenAI Responses API streaming call and aggregates events.
func (m *Model) streamResponsesAPI(ctx context.Context, hc *http.Client, resolved ModelConfig, req ModelStreamRequest, emit func(ModelStreamEvent)) (ModelStreamResult, error) {
	payload := buildResponsesAPIPayload(resolved, req)
	endpoint := joinEndpointURL(resolved.BaseURL, "/responses")
	httpReq, err := m.prepareLifecycleRequest(ctx, endpoint, resolved, payload)
	// Abort before network dial if BeforeRequest failed.
	if err != nil {
		return ModelStreamResult{}, err
	}
	resp, err := openSSEStream(hc, httpReq)
	// Propagate upstream connection or HTTP status errors.
	if err != nil {
		return ModelStreamResult{}, err
	}
	defer resp.Body.Close()

	acc := &responsesStreamState{emit: emit, calls: make(map[string]*ModelToolCall)}
	// Consume Responses SSE events until completion or EOF.
	if err := consumeSSE(resp.Body, acc.onFrame); err != nil {
		return ModelStreamResult{}, err
	}
	return acc.finalize(), nil
}

// buildResponsesAPIPayload constructs the OpenAI Responses API request body map.
func buildResponsesAPIPayload(resolved ModelConfig, req ModelStreamRequest) map[string]any {
	payload := map[string]any{
		"model":  resolved.Model,
		"input":  encodeResponsesInput(req.Messages),
		"stream": true,
	}
	// Attach top-level system instructions when present.
	if req.Instructions != "" {
		payload["instructions"] = req.Instructions
	}
	// Attach function tool declarations when active tools exist.
	if len(req.Tools) > 0 {
		payload["tools"] = encodeResponsesTools(req.Tools)
	}
	applySamplingParams(payload, resolved, "max_output_tokens", true)
	return payload
}

// encodeResponsesInput translates canonical ModelMessages into OpenAI Responses input items.
func encodeResponsesInput(msgs []ModelMessage) []map[string]any {
	items := make([]map[string]any, 0, len(msgs))
	for _, msg := range msgs {
		// Tool output messages map to function_call_output items keyed by call_id.
		if msg.Role == "tool" {
			items = append(items, map[string]any{
				"type":    "function_call_output",
				"call_id": msg.ToolCallID,
				"output":  extractMessageText(msg),
			})
			continue
		}
		role := msg.Role
		// Default blank roles to user.
		if role == "" {
			role = "user"
		}
		// Include message text item when non-empty.
		if text := extractMessageText(msg); text != "" {
			items = append(items, map[string]any{"role": role, "content": text})
		}
		items = append(items, encodeResponsesToolCallItems(msg)...)
	}
	return items
}

// encodeResponsesToolCallItems extracts embedded assistant tool calls as Responses function_call items.
func encodeResponsesToolCallItems(msg ModelMessage) []map[string]any {
	calls := extractMessageToolCalls(msg)
	// Return nil fast when message contains no tool calls.
	if len(calls) == 0 {
		return nil
	}
	out := make([]map[string]any, 0, len(calls))
	for _, tc := range calls {
		rawArgs, _ := json.Marshal(tc.Arguments)
		out = append(out, map[string]any{
			"type":      "function_call",
			"call_id":   tc.ID,
			"name":      tc.Name,
			"arguments": string(rawArgs),
		})
	}
	return out
}

// encodeResponsesTools converts ModelToolSchemas into OpenAI Responses function tool objects.
func encodeResponsesTools(tools []ModelToolSchema) []map[string]any {
	out := make([]map[string]any, 0, len(tools))
	for _, t := range tools {
		schema := t.InputSchema
		// Provide an empty object schema when tool has no parameters.
		if schema == nil {
			schema = map[string]any{"type": "object", "properties": map[string]any{}}
		}
		out = append(out, map[string]any{
			"type":        "function",
			"name":        t.Name,
			"description": t.Description,
			"parameters":  schema,
		})
	}
	return out
}

// responsesStreamState accumulates OpenAI Responses SSE frames.
type responsesStreamState struct {
	emit      func(ModelStreamEvent)
	text      strings.Builder
	reasoning strings.Builder
	calls     map[string]*ModelToolCall
	order     []string
	usage     ModelUsage
	hasUsage  bool
}

// responsesFramePayload models one OpenAI Responses SSE JSON event.
type responsesFramePayload struct {
	Type      string `json:"type"`
	Delta     string `json:"delta"`
	ItemID    string `json:"item_id"`
	Arguments string `json:"arguments"`
	Item      *struct {
		ID        string `json:"id"`
		Type      string `json:"type"`
		CallID    string `json:"call_id"`
		Name      string `json:"name"`
		Arguments string `json:"arguments"`
	} `json:"item"`
	Response *struct {
		Usage *struct {
			InputTokens        int `json:"input_tokens"`
			OutputTokens       int `json:"output_tokens"`
			InputTokensDetails struct {
				CachedTokens int `json:"cached_tokens"`
			} `json:"input_tokens_details"`
		} `json:"usage"`
		Error *struct {
			Message string `json:"message"`
		} `json:"error"`
	} `json:"response"`
	Error *struct {
		Message string `json:"message"`
	} `json:"error"`
}

// onFrame processes one OpenAI Responses SSE event frame.
func (s *responsesStreamState) onFrame(eventName, data string) error {
	trimmed := strings.TrimSpace(data)
	// Ignore blank keepalives and [DONE] sentinels.
	if trimmed == "" || trimmed == "[DONE]" {
		return nil
	}
	var ev responsesFramePayload
	// Surface malformed JSON frames immediately.
	if err := json.Unmarshal([]byte(trimmed), &ev); err != nil {
		return fmt.Errorf("decode responses SSE event: %w", err)
	}
	evType := ev.Type
	// Fall back to SSE event header name when JSON payload omits type.
	if evType == "" {
		evType = eventName
	}
	return s.dispatchResponsesEvent(evType, &ev)
}

// dispatchResponsesEvent updates text, reasoning, tool call, or usage state for one Responses event.
func (s *responsesStreamState) dispatchResponsesEvent(evType string, ev *responsesFramePayload) error {
	// Route each Responses SSE event family to its dedicated accumulator helper.
	switch evType {
	case "response.output_text.delta":
		s.addTextDelta(ev.Delta)
	case "response.reasoning_summary_text.delta", "response.reasoning_text.delta", "response.reasoning.delta":
		s.addReasoningDelta(ev.Delta)
	case "response.output_item.added", "response.output_item.done":
		s.recordOutputItem(ev)
	case "response.function_call_arguments.delta":
		s.appendCallArgs(ev.ItemID, ev.Delta, false)
	case "response.function_call_arguments.done":
		s.appendCallArgs(ev.ItemID, ev.Arguments, true)
	case "response.completed", "response.done":
		s.recordCompletedUsage(ev)
	case "response.failed", "error":
		return extractResponsesError(ev)
	}
	return nil
}

// addTextDelta appends and emits a visible text delta when non-empty.
func (s *responsesStreamState) addTextDelta(delta string) {
	// Ignore empty deltas to avoid zero-length stream events.
	if delta == "" {
		return
	}
	s.text.WriteString(delta)
	emitStreamEvent(s.emit, ModelStreamEvent{
		Type: "text.delta",
		Text: delta,
		Data: map[string]any{"text": delta},
	})
}

// addReasoningDelta appends and emits a reasoning delta when non-empty.
func (s *responsesStreamState) addReasoningDelta(delta string) {
	// Ignore empty deltas to avoid zero-length stream events.
	if delta == "" {
		return
	}
	s.reasoning.WriteString(delta)
	emitStreamEvent(s.emit, ModelStreamEvent{
		Type: "reasoning.delta",
		Text: delta,
		Data: map[string]any{"text": delta},
	})
}

// getOrCreateCall returns the tracked ModelToolCall for itemKey, preserving arrival order.
func (s *responsesStreamState) getOrCreateCall(itemKey string) *ModelToolCall {
	// Return existing slot if already initialized by an earlier frame.
	if tc, ok := s.calls[itemKey]; ok {
		return tc
	}
	tc := &ModelToolCall{}
	s.calls[itemKey] = tc
	s.order = append(s.order, itemKey)
	return tc
}

// recordOutputItem records function_call metadata from output_item.added or output_item.done frames.
func (s *responsesStreamState) recordOutputItem(ev *responsesFramePayload) {
	// Ignore non-function output items such as message wrappers.
	if ev.Item == nil || ev.Item.Type != "function_call" {
		return
	}
	key := ev.Item.ID
	// Fall back to CallID when item ID is absent.
	if key == "" {
		key = ev.Item.CallID
	}
	tc := s.getOrCreateCall(key)
	// Prefer explicit CallID for downstream tool result correlation.
	if ev.Item.CallID != "" {
		tc.ID = ev.Item.CallID
	} else if tc.ID == "" {
		// Fall back to item.ID when call_id was omitted.
		tc.ID = ev.Item.ID
	}
	// Record function name when supplied.
	if ev.Item.Name != "" {
		tc.Name = ev.Item.Name
	}
	// Overwrite arguments when item.done provides the full argument payload.
	if ev.Item.Arguments != "" {
		tc.rawArgs = ev.Item.Arguments
	}
}

// appendCallArgs appends streamed argument deltas or sets completed argument JSON on a tracked call.
func (s *responsesStreamState) appendCallArgs(itemID, text string, replaceAll bool) {
	// Ignore frames missing an item key or carrying empty text.
	if itemID == "" || text == "" {
		return
	}
	tc := s.getOrCreateCall(itemID)
	// Replace accumulated deltas when arguments.done delivers the complete JSON string.
	if replaceAll {
		tc.rawArgs = text
		return
	}
	tc.rawArgs += text
}

// recordCompletedUsage captures token usage from a response.completed event.
func (s *responsesStreamState) recordCompletedUsage(ev *responsesFramePayload) {
	// Skip when usage block is omitted by compatible endpoints.
	if ev.Response == nil || ev.Response.Usage == nil {
		return
	}
	s.usage = ModelUsage{
		InputTokens:  ev.Response.Usage.InputTokens,
		OutputTokens: ev.Response.Usage.OutputTokens,
		CachedTokens: ev.Response.Usage.InputTokensDetails.CachedTokens,
	}
	s.hasUsage = true
}

// extractResponsesError extracts a descriptive error message from a failed Responses SSE frame.
func extractResponsesError(ev *responsesFramePayload) error {
	// Prefer top-level error message when present.
	if ev.Error != nil && ev.Error.Message != "" {
		return fmt.Errorf("responses stream error: %s", ev.Error.Message)
	}
	// Fall back to nested response.error on response.failed events.
	if ev.Response != nil && ev.Response.Error != nil && ev.Response.Error.Message != "" {
		return fmt.Errorf("responses stream failed: %s", ev.Response.Error.Message)
	}
	return fmt.Errorf("responses stream failed")
}

// finalize emits completed tool.call and usage events and returns the aggregated Responses result.
func (s *responsesStreamState) finalize() ModelStreamResult {
	calls := make([]ModelToolCall, 0, len(s.order))
	for _, key := range s.order {
		tc := s.calls[key]
		tc.Arguments = parseJSONArgsMap(tc.rawArgs)
		tcCopy := *tc
		calls = append(calls, tcCopy)
		emitStreamEvent(s.emit, ModelStreamEvent{
			Type:     "tool.call",
			ToolCall: &tcCopy,
			Data:     map[string]any{"id": tcCopy.ID, "name": tcCopy.Name, "arguments": tcCopy.Arguments},
		})
	}
	// Emit usage event when upstream provided token counts.
	if s.hasUsage {
		usageCopy := s.usage
		emitStreamEvent(s.emit, ModelStreamEvent{
			Type:  "usage",
			Usage: &usageCopy,
			Data: map[string]any{
				"input_tokens":  usageCopy.InputTokens,
				"output_tokens": usageCopy.OutputTokens,
				"cached_tokens": usageCopy.CachedTokens,
			},
		})
	}
	return ModelStreamResult{
		Text:      s.text.String(),
		Reasoning: s.reasoning.String(),
		ToolCalls: calls,
		Usage:     s.usage,
	}
}

// consumeSSE parses an HTTP Server-Sent Events stream and invokes handler for each event frame.
func consumeSSE(r io.Reader, handler func(eventName, data string) error) error {
	scanner := bufio.NewScanner(r)
	scanner.Buffer(make([]byte, 64*1024), 4*1024*1024)
	var eventName string
	var dataLines []string
	for scanner.Scan() {
		line := scanner.Text()
		// Blank lines delimit complete SSE frames per W3C Server-Sent Events specification.
		if line == "" {
			// Abort immediately if the frame callback reports a stream error.
			if err := flushSSEFrame(&eventName, &dataLines, handler); err != nil {
				return err
			}
			continue
		}
		collectSSELine(line, &eventName, &dataLines)
	}
	// Check underlying stream read errors before flushing trailing EOF data.
	if err := scanner.Err(); err != nil {
		return err
	}
	return flushSSEFrame(&eventName, &dataLines, handler)
}

// collectSSELine records event: or data: fields from one non-empty SSE line.
func collectSSELine(line string, eventName *string, dataLines *[]string) {
	// Ignore comment/heartbeat lines beginning with a colon.
	if strings.HasPrefix(line, ":") {
		return
	}
	// Record SSE event type header.
	if strings.HasPrefix(line, "event:") {
		*eventName = strings.TrimSpace(strings.TrimPrefix(line, "event:"))
		return
	}
	// Append SSE data line payload after stripping at most one leading space.
	if strings.HasPrefix(line, "data:") {
		val := strings.TrimPrefix(line, "data:")
		val = strings.TrimPrefix(val, " ")
		*dataLines = append(*dataLines, val)
	}
}

// flushSSEFrame dispatches buffered SSE data lines to handler and resets frame state.
func flushSSEFrame(eventName *string, dataLines *[]string, handler func(eventName, data string) error) error {
	// Skip frames that carried no data lines.
	if len(*dataLines) == 0 {
		*eventName = ""
		return nil
	}
	ev := *eventName
	joined := strings.Join(*dataLines, "\n")
	*eventName = ""
	*dataLines = (*dataLines)[:0]
	return handler(ev, joined)
}

// extractMessageText concatenates textual parts or plain Text fallback from a ModelMessage.
func extractMessageText(msg ModelMessage) string {
	// Use top-level Text convenience field when Content slice is empty.
	if len(msg.Content) == 0 {
		return msg.Text
	}
	var sb strings.Builder
	for _, part := range msg.Content {
		// Concatenate text-bearing parts while skipping tool_call descriptors.
		if part.Type == "" || part.Type == "text" || part.Type == "output_text" || part.Type == "input_text" {
			sb.WriteString(part.Text)
		} else if part.Type == "data" && part.Data != nil {
			// Serialize structured data parts as inline JSON text.
			raw, _ := json.Marshal(part.Data)
			sb.Write(raw)
		}
	}
	return sb.String()
}

// extractMessageToolCalls extracts assistant tool_call parts embedded inside a ModelMessage.
func extractMessageToolCalls(msg ModelMessage) []ModelToolCall {
	var calls []ModelToolCall
	for _, part := range msg.Content {
		// Only inspect explicit tool_call parts carrying structured metadata.
		if part.Type != "tool_call" || part.Data == nil {
			continue
		}
		id, _ := part.Data["id"].(string)
		name, _ := part.Data["name"].(string)
		args, _ := part.Data["arguments"].(map[string]any)
		// Normalize nil arguments to an empty map for valid JSON object serialization.
		if args == nil {
			args = map[string]any{}
		}
		calls = append(calls, ModelToolCall{ID: id, Name: name, Arguments: args})
	}
	return calls
}

// parseJSONArgsMap parses raw JSON tool arguments into a map, defaulting empty input to {}.
func parseJSONArgsMap(raw string) map[string]any {
	trimmed := strings.TrimSpace(raw)
	// Empty argument text represents a zero-parameter tool call.
	if trimmed == "" {
		return map[string]any{}
	}
	var out map[string]any
	// Fall back to wrapping non-object JSON under "raw" so arguments are never lost.
	if err := json.Unmarshal([]byte(trimmed), &out); err != nil || out == nil {
		return map[string]any{"raw": trimmed}
	}
	return out
}

// joinEndpointURL appends an API path suffix to base without duplicating /v1 segments.
func joinEndpointURL(base, suffix string) string {
	trimmed := strings.TrimRight(base, "/")
	// Strip duplicate /v1 prefix if both base and suffix include /v1.
	if strings.HasPrefix(suffix, "/v1/") && strings.HasSuffix(trimmed, "/v1") {
		return trimmed + strings.TrimPrefix(suffix, "/v1")
	}
	return trimmed + suffix
}

// emitStreamEvent invokes emit safely when non-nil.
func emitStreamEvent(emit func(ModelStreamEvent), ev ModelStreamEvent) {
	// Allow callers to pass nil emit when only final ModelStreamResult is needed.
	if emit == nil {
		return
	}
	emit(ev)
}

var sdkGeminiCallSeq atomic.Int64

// streamAnthropicMessagesAPI executes an Anthropic Messages (or Bedrock Anthropic) SSE stream with ModelLifecycle hooks.
func (m *Model) streamAnthropicMessagesAPI(ctx context.Context, hc *http.Client, resolved ModelConfig, req ModelStreamRequest, emit func(ModelStreamEvent)) (ModelStreamResult, error) {
	payload := buildAnthropicStreamPayload(resolved, req)
	endpoint := resolveAnthropicStreamEndpoint(resolved)
	httpReq, err := m.prepareLifecycleRequest(ctx, endpoint, resolved, payload)
	// Abort before dialing upstream if BeforeRequest failed.
	if err != nil {
		return ModelStreamResult{}, err
	}
	applyAnthropicHeaders(httpReq, resolved)
	resp, err := openSSEStream(hc, httpReq)
	// Propagate connection or non-2xx HTTP errors.
	if err != nil {
		return ModelStreamResult{}, err
	}
	defer resp.Body.Close()

	acc := &sdkAnthropicStreamState{emit: emit, calls: make(map[int]*ModelToolCall)}
	// Consume Anthropic SSE frames until message_stop or EOF.
	if err := consumeSSE(resp.Body, acc.onFrame); err != nil {
		return ModelStreamResult{}, err
	}
	return acc.finalize(), nil
}

// resolveAnthropicStreamEndpoint selects standard Anthropic Messages or Bedrock invoke-with-response-stream URL.
func resolveAnthropicStreamEndpoint(cfg ModelConfig) string {
	// Route Bedrock-backed Anthropic models through the Bedrock Runtime streaming path when configured.
	if strings.EqualFold(cfg.Provider, "bedrock") || (strings.TrimSpace(cfg.BedrockRegion) != "" && strings.Contains(cfg.BaseURL, "bedrock")) {
		base := strings.TrimRight(cfg.BaseURL, "/")
		// Default to AWS Bedrock regional endpoint when BaseURL was left unset.
		if base == "" {
			region := cfg.BedrockRegion
			if strings.TrimSpace(region) == "" {
				region = "us-east-1"
			}
			base = "https://bedrock-runtime." + region + ".amazonaws.com"
		}
		return fmt.Sprintf("%s/model/%s/invoke-with-response-stream", base, url.PathEscape(cfg.Model))
	}
	return joinEndpointURL(cfg.BaseURL, "/v1/messages")
}

// applyAnthropicHeaders sets Anthropic API version and x-api-key headers while preserving lifecycle overrides.
func applyAnthropicHeaders(httpReq *http.Request, cfg ModelConfig) {
	// Attach anthropic-version when not already supplied by custom headers.
	if httpReq.Header.Get("anthropic-version") == "" {
		httpReq.Header.Set("anthropic-version", "2023-06-01")
	}
	apiKey := strings.TrimSpace(cfg.APIKey)
	// Direct Anthropic endpoints authenticate via x-api-key rather than Bearer Authorization.
	if apiKey != "" && !strings.EqualFold(cfg.Provider, "bedrock") {
		httpReq.Header.Set("x-api-key", apiKey)
		stripEmptyBearerHeader(httpReq)
	}
}

// buildAnthropicStreamPayload builds the Anthropic Messages JSON body honoring ThinkingEnabled, ThinkingBudget, and PromptCache.
func buildAnthropicStreamPayload(cfg ModelConfig, req ModelStreamRequest) map[string]any {
	maxTokens := 4096
	// Use explicit MaxOutputTokens when positive; Anthropic requires max_tokens on every request.
	if cfg.MaxOutputTokens != nil && *cfg.MaxOutputTokens > 0 {
		maxTokens = *cfg.MaxOutputTokens
	}
	promptCache := cfg.PromptCache != nil && *cfg.PromptCache
	payload := map[string]any{
		"model":      cfg.Model,
		"messages":   encodeAnthropicMessages(req.Messages),
		"max_tokens": maxTokens,
		"stream":     true,
	}
	// Attach system instructions with optional ephemeral cache breakpoint when PromptCache is enabled.
	if req.Instructions != "" {
		if promptCache {
			payload["system"] = []map[string]any{{
				"type":          "text",
				"text":          req.Instructions,
				"cache_control": map[string]any{"type": "ephemeral"},
			}}
		} else {
			payload["system"] = req.Instructions
		}
	}
	// Attach tool declarations when active tools exist.
	if len(req.Tools) > 0 {
		payload["tools"] = encodeAnthropicTools(req.Tools, promptCache)
	}
	applyAnthropicThinkingAndSampling(payload, cfg, maxTokens)
	return payload
}

// applyAnthropicThinkingAndSampling writes extended thinking controls or fallback sampling parameters.
func applyAnthropicThinkingAndSampling(payload map[string]any, cfg ModelConfig, maxTokens int) {
	eff := effectiveModelThinking(cfg)
	// Emit explicit disabled block when thinking is turned off.
	if eff != nil && !*eff {
		payload["thinking"] = map[string]any{"type": "disabled"}
		applyBasicSampling(payload, cfg)
		return
	}
	// Emit enabled extended thinking block when opted in via ThinkingEnabled or Thinking.
	if eff != nil && *eff {
		budget := 1024
		if cfg.ThinkingBudget != nil && *cfg.ThinkingBudget > 0 {
			budget = *cfg.ThinkingBudget
		}
		if maxTokens <= budget {
			payload["max_tokens"] = budget + 1024
		}
		payload["thinking"] = map[string]any{"type": "enabled", "budget_tokens": budget}
		return
	}
	applyBasicSampling(payload, cfg)
}

// applyBasicSampling writes optional temperature and top_p fields onto payload.
func applyBasicSampling(payload map[string]any, cfg ModelConfig) {
	if cfg.Temperature != nil {
		payload["temperature"] = *cfg.Temperature
	}
	if cfg.TopP != nil {
		payload["top_p"] = *cfg.TopP
	}
}

// effectiveModelThinking resolves tri-state thinking preferring ThinkingEnabled over legacy Thinking.
func effectiveModelThinking(cfg ModelConfig) *bool {
	// Prefer explicit ThinkingEnabled when set.
	if cfg.ThinkingEnabled != nil {
		return cfg.ThinkingEnabled
	}
	return cfg.Thinking
}

// encodeAnthropicMessages maps canonical ModelMessages into Anthropic user/assistant turns.
func encodeAnthropicMessages(msgs []ModelMessage) []map[string]any {
	out := make([]map[string]any, 0, len(msgs))
	for _, msg := range msgs {
		role, blocks := convertSDKAnthropicMessage(msg)
		// Omit empty turns so Anthropic never rejects blank content blocks.
		if len(blocks) == 0 {
			continue
		}
		// Coalesce consecutive same-role turns per Anthropic Messages API rules.
		if len(out) > 0 && out[len(out)-1]["role"] == role {
			prev := out[len(out)-1]["content"].([]map[string]any)
			out[len(out)-1]["content"] = append(prev, blocks...)
			continue
		}
		out = append(out, map[string]any{"role": role, "content": blocks})
	}
	return out
}

// convertSDKAnthropicMessage converts one ModelMessage into an Anthropic role and content blocks slice.
func convertSDKAnthropicMessage(msg ModelMessage) (string, []map[string]any) {
	// Encode tool results inside user messages using tool_result blocks.
	if msg.Role == "tool" {
		return "user", []map[string]any{{
			"type":        "tool_result",
			"tool_use_id": msg.ToolCallID,
			"content":     extractMessageText(msg),
		}}
	}
	role := "user"
	// Preserve assistant role while normalizing other roles to user.
	if msg.Role == "assistant" {
		role = "assistant"
	}
	var blocks []map[string]any
	if txt := extractMessageText(msg); txt != "" {
		blocks = append(blocks, map[string]any{"type": "text", "text": txt})
	}
	for _, tc := range extractMessageToolCalls(msg) {
		blocks = append(blocks, map[string]any{
			"type":  "tool_use",
			"id":    tc.ID,
			"name":  tc.Name,
			"input": tc.Arguments,
		})
	}
	return role, blocks
}

// encodeAnthropicTools formats ModelToolSchemas as Anthropic tool definitions with optional cache breakpoint.
func encodeAnthropicTools(tools []ModelToolSchema, promptCache bool) []map[string]any {
	out := make([]map[string]any, 0, len(tools))
	for _, t := range tools {
		schema := t.InputSchema
		if schema == nil {
			schema = map[string]any{"type": "object", "properties": map[string]any{}}
		}
		out = append(out, map[string]any{
			"name":         t.Name,
			"description":  t.Description,
			"input_schema": schema,
		})
	}
	// Mark final tool as ephemeral cache breakpoint when prompt caching is enabled.
	if promptCache && len(out) > 0 {
		out[len(out)-1]["cache_control"] = map[string]any{"type": "ephemeral"}
	}
	return out
}

type sdkAnthropicStreamState struct {
	emit      func(ModelStreamEvent)
	text      strings.Builder
	reasoning strings.Builder
	calls     map[int]*ModelToolCall
	order     []int
	usage     ModelUsage
	hasUsage  bool
}

type sdkAnthropicEvent struct {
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
		Usage *struct {
			InputTokens          int `json:"input_tokens"`
			CacheReadInputTokens int `json:"cache_read_input_tokens"`
		} `json:"usage"`
	} `json:"message"`
	Usage *struct {
		OutputTokens int `json:"output_tokens"`
	} `json:"usage"`
	Error *struct {
		Message string `json:"message"`
	} `json:"error"`
}

// onFrame processes one Anthropic Messages SSE frame.
func (s *sdkAnthropicStreamState) onFrame(eventName, data string) error {
	trimmed := strings.TrimSpace(data)
	// Ignore empty keepalive frames.
	if trimmed == "" || trimmed == "[DONE]" {
		return nil
	}
	var ev sdkAnthropicEvent
	// Surface malformed JSON payloads immediately.
	if err := json.Unmarshal([]byte(trimmed), &ev); err != nil {
		return fmt.Errorf("decode anthropic SSE event: %w", err)
	}
	return s.dispatch(firstString(ev.Type, eventName), &ev)
}

// dispatch updates text, thinking, tool call, or usage state for one Anthropic SSE event.
func (s *sdkAnthropicStreamState) dispatch(evType string, ev *sdkAnthropicEvent) error {
	switch evType {
	case "message_start":
		s.recordStartUsage(ev)
	case "content_block_start":
		s.startToolUseBlock(ev)
	case "content_block_delta":
		s.applyDelta(ev)
	case "message_delta":
		s.recordDeltaUsage(ev)
	case "error":
		return anthropicStreamError(ev)
	}
	return nil
}

// startToolUseBlock initializes tracking for a streamed Anthropic tool_use content block.
func (s *sdkAnthropicStreamState) startToolUseBlock(ev *sdkAnthropicEvent) {
	// Skip non-tool blocks such as text or thinking blocks.
	if ev.ContentBlock == nil || ev.ContentBlock.Type != "tool_use" {
		return
	}
	s.calls[ev.Index] = &ModelToolCall{ID: ev.ContentBlock.ID, Name: ev.ContentBlock.Name}
	s.order = append(s.order, ev.Index)
}

// recordDeltaUsage updates cumulative output tokens from a message_delta event.
func (s *sdkAnthropicStreamState) recordDeltaUsage(ev *sdkAnthropicEvent) {
	// Record output usage only when reported as a positive integer.
	if ev.Usage != nil && ev.Usage.OutputTokens > 0 {
		s.usage.OutputTokens = ev.Usage.OutputTokens
		s.hasUsage = true
	}
}

// anthropicStreamError builds a descriptive error from an Anthropic SSE error frame.
func anthropicStreamError(ev *sdkAnthropicEvent) error {
	// Prefer the upstream error message when supplied.
	if ev.Error != nil && ev.Error.Message != "" {
		return fmt.Errorf("anthropic stream error: %s", ev.Error.Message)
	}
	return fmt.Errorf("anthropic stream error")
}

// recordStartUsage records prompt and cached input tokens from message_start.
func (s *sdkAnthropicStreamState) recordStartUsage(ev *sdkAnthropicEvent) {
	if ev.Message == nil || ev.Message.Usage == nil {
		return
	}
	s.usage.InputTokens = ev.Message.Usage.InputTokens
	s.usage.CachedTokens = ev.Message.Usage.CacheReadInputTokens
	s.hasUsage = true
}

// applyDelta appends incremental text, thinking, or tool JSON fragments.
func (s *sdkAnthropicStreamState) applyDelta(ev *sdkAnthropicEvent) {
	if ev.Delta == nil {
		return
	}
	switch ev.Delta.Type {
	case "text_delta":
		if ev.Delta.Text != "" {
			s.text.WriteString(ev.Delta.Text)
			emitStreamEvent(s.emit, ModelStreamEvent{Type: "text.delta", Text: ev.Delta.Text, Data: map[string]any{"text": ev.Delta.Text}})
		}
	case "thinking_delta":
		if ev.Delta.Thinking != "" {
			s.reasoning.WriteString(ev.Delta.Thinking)
			emitStreamEvent(s.emit, ModelStreamEvent{Type: "reasoning.delta", Text: ev.Delta.Thinking, Data: map[string]any{"text": ev.Delta.Thinking}})
		}
	case "input_json_delta":
		if tc, ok := s.calls[ev.Index]; ok {
			tc.rawArgs += ev.Delta.PartialJSON
		}
	}
}

// finalize emits accumulated tool.call and usage events and returns ModelStreamResult.
func (s *sdkAnthropicStreamState) finalize() ModelStreamResult {
	calls := make([]ModelToolCall, 0, len(s.order))
	for _, idx := range s.order {
		tc := s.calls[idx]
		tc.Arguments = parseJSONArgsMap(tc.rawArgs)
		tcCopy := *tc
		calls = append(calls, tcCopy)
		emitStreamEvent(s.emit, ModelStreamEvent{
			Type:     "tool.call",
			ToolCall: &tcCopy,
			Data:     map[string]any{"id": tcCopy.ID, "name": tcCopy.Name, "arguments": tcCopy.Arguments},
		})
	}
	if s.hasUsage {
		usageCopy := s.usage
		emitStreamEvent(s.emit, ModelStreamEvent{
			Type:  "usage",
			Usage: &usageCopy,
			Data:  map[string]any{"input_tokens": usageCopy.InputTokens, "output_tokens": usageCopy.OutputTokens, "cached_tokens": usageCopy.CachedTokens},
		})
	}
	return ModelStreamResult{Text: s.text.String(), Reasoning: s.reasoning.String(), ToolCalls: calls, Usage: s.usage}
}

// streamGeminiAPI executes a Gemini (or Vertex AI Gemini) SSE stream with ModelLifecycle hooks.
func (m *Model) streamGeminiAPI(ctx context.Context, hc *http.Client, resolved ModelConfig, req ModelStreamRequest, emit func(ModelStreamEvent)) (ModelStreamResult, error) {
	payload := buildGeminiStreamPayload(resolved, req)
	endpoint := resolveGeminiStreamEndpoint(resolved)
	httpReq, err := m.prepareLifecycleRequest(ctx, endpoint, resolved, payload)
	// Abort before dialing upstream if BeforeRequest failed.
	if err != nil {
		return ModelStreamResult{}, err
	}
	if apiKey := strings.TrimSpace(resolved.APIKey); apiKey != "" && !isVertexModelConfig(resolved) {
		httpReq.Header.Set("x-goog-api-key", apiKey)
		stripEmptyBearerHeader(httpReq)
	}
	resp, err := openSSEStream(hc, httpReq)
	// Propagate connection or non-2xx HTTP errors.
	if err != nil {
		return ModelStreamResult{}, err
	}
	defer resp.Body.Close()

	acc := &sdkGeminiStreamState{emit: emit}
	if err := consumeSSE(resp.Body, acc.onFrame); err != nil {
		return ModelStreamResult{}, err
	}
	return acc.finalize(), nil
}

// isVertexModelConfig reports whether cfg targets Google Cloud Vertex AI.
func isVertexModelConfig(cfg ModelConfig) bool {
	p := strings.ToLower(strings.TrimSpace(cfg.Provider))
	return p == "vertex" || p == "vertex_ai" || strings.TrimSpace(cfg.VertexProject) != ""
}

// resolveGeminiStreamEndpoint builds standard Gemini API or Vertex AI streamGenerateContent SSE URL.
func resolveGeminiStreamEndpoint(cfg ModelConfig) string {
	modelName := strings.TrimPrefix(cfg.Model, "models/")
	// Route Vertex AI configs to regional publisher model stream endpoint.
	if isVertexModelConfig(cfg) {
		loc := cfg.VertexLocation
		if strings.TrimSpace(loc) == "" {
			loc = "us-central1"
		}
		base := strings.TrimRight(cfg.BaseURL, "/")
		if base == "" {
			base = "https://" + loc + "-aiplatform.googleapis.com"
		}
		proj := cfg.VertexProject
		return fmt.Sprintf("%s/v1/projects/%s/locations/%s/publishers/google/models/%s:streamGenerateContent?alt=sse", base, proj, loc, modelName)
	}
	return joinEndpointURL(cfg.BaseURL, fmt.Sprintf("/v1beta/models/%s:streamGenerateContent?alt=sse", modelName))
}

// buildGeminiStreamPayload builds the Gemini generateContent JSON body including thinkingConfig.
func buildGeminiStreamPayload(cfg ModelConfig, req ModelStreamRequest) map[string]any {
	payload := map[string]any{
		"contents": encodeGeminiContents(req.Messages),
	}
	if req.Instructions != "" {
		payload["systemInstruction"] = map[string]any{
			"parts": []map[string]any{{"text": req.Instructions}},
		}
	}
	if len(req.Tools) > 0 {
		payload["tools"] = []map[string]any{
			{"functionDeclarations": encodeGeminiTools(req.Tools)},
		}
	}
	if gen := buildGeminiGenConfig(cfg, req.OutputSchema); len(gen) > 0 {
		payload["generationConfig"] = gen
	}
	return payload
}

// buildGeminiGenConfig encodes optional temperature, maxOutputTokens, topP, schema, and thinkingConfig.
func buildGeminiGenConfig(cfg ModelConfig, outputSchema map[string]any) map[string]any {
	gen := map[string]any{}
	if cfg.Temperature != nil {
		gen["temperature"] = *cfg.Temperature
	}
	if cfg.MaxOutputTokens != nil {
		gen["maxOutputTokens"] = *cfg.MaxOutputTokens
	}
	if cfg.TopP != nil {
		gen["topP"] = *cfg.TopP
	}
	if len(outputSchema) > 0 {
		gen["responseMimeType"] = "application/json"
		gen["responseSchema"] = outputSchema
	}
	// Map tri-state thinking flags and budget onto Gemini thinkingConfig.
	if eff := effectiveModelThinking(cfg); eff != nil {
		if !*eff {
			gen["thinkingConfig"] = map[string]any{"includeThoughts": false, "thinkingBudget": 0}
		} else {
			tc := map[string]any{"includeThoughts": true}
			if cfg.ThinkingBudget != nil && *cfg.ThinkingBudget >= 0 {
				tc["thinkingBudget"] = *cfg.ThinkingBudget
			}
			gen["thinkingConfig"] = tc
		}
	}
	return gen
}

// encodeGeminiContents converts canonical ModelMessages into Gemini user/model content entries.
func encodeGeminiContents(msgs []ModelMessage) []map[string]any {
	out := make([]map[string]any, 0, len(msgs))
	for _, msg := range msgs {
		role, parts := convertSDKGeminiMessage(msg)
		if len(parts) == 0 {
			continue
		}
		if len(out) > 0 && out[len(out)-1]["role"] == role {
			prev := out[len(out)-1]["parts"].([]map[string]any)
			out[len(out)-1]["parts"] = append(prev, parts...)
			continue
		}
		out = append(out, map[string]any{"role": role, "parts": parts})
	}
	return out
}

// convertSDKGeminiMessage converts one ModelMessage into a Gemini role and parts slice.
func convertSDKGeminiMessage(msg ModelMessage) (string, []map[string]any) {
	if msg.Role == "tool" {
		return "user", []map[string]any{{
			"functionResponse": map[string]any{
				"name":     firstString(msg.Name, msg.ToolCallID),
				"response": map[string]any{"result": extractMessageText(msg)},
			},
		}}
	}
	role := "user"
	if msg.Role == "assistant" {
		role = "model"
	}
	var parts []map[string]any
	if txt := extractMessageText(msg); txt != "" {
		parts = append(parts, map[string]any{"text": txt})
	}
	for _, tc := range extractMessageToolCalls(msg) {
		parts = append(parts, map[string]any{"functionCall": map[string]any{"name": tc.Name, "args": tc.Arguments}})
	}
	return role, parts
}

// encodeGeminiTools maps ModelToolSchemas into Gemini functionDeclarations.
func encodeGeminiTools(tools []ModelToolSchema) []map[string]any {
	out := make([]map[string]any, 0, len(tools))
	for _, t := range tools {
		decl := map[string]any{"name": t.Name, "description": t.Description}
		if t.InputSchema != nil {
			decl["parameters"] = t.InputSchema
		}
		out = append(out, decl)
	}
	return out
}

type sdkGeminiStreamState struct {
	emit     func(ModelStreamEvent)
	text     strings.Builder
	thought  strings.Builder
	calls    []ModelToolCall
	usage    ModelUsage
	hasUsage bool
}

type sdkGeminiChunk struct {
	Candidates []struct {
		Content struct {
			Parts []struct {
				Text         string `json:"text"`
				Thought      bool   `json:"thought"`
				FunctionCall *struct {
					ID   string         `json:"id"`
					Name string         `json:"name"`
					Args map[string]any `json:"args"`
				} `json:"functionCall"`
			} `json:"parts"`
		} `json:"content"`
	} `json:"candidates"`
	UsageMetadata *struct {
		PromptTokenCount        int `json:"promptTokenCount"`
		CandidatesTokenCount    int `json:"candidatesTokenCount"`
		CachedContentTokenCount int `json:"cachedContentTokenCount"`
	} `json:"usageMetadata"`
	Error *struct {
		Message string `json:"message"`
	} `json:"error"`
}

// onFrame parses one Gemini SSE chunk and emits incremental text, reasoning, and tool events.
func (s *sdkGeminiStreamState) onFrame(_, data string) error {
	trimmed := strings.TrimSpace(data)
	if trimmed == "" || trimmed == "[DONE]" {
		return nil
	}
	var chunk sdkGeminiChunk
	if err := json.Unmarshal([]byte(trimmed), &chunk); err != nil {
		return fmt.Errorf("decode gemini SSE chunk: %w", err)
	}
	if chunk.Error != nil && chunk.Error.Message != "" {
		return fmt.Errorf("gemini stream error: %s", chunk.Error.Message)
	}
	if chunk.UsageMetadata != nil {
		s.usage = ModelUsage{
			InputTokens:  chunk.UsageMetadata.PromptTokenCount,
			OutputTokens: chunk.UsageMetadata.CandidatesTokenCount,
			CachedTokens: chunk.UsageMetadata.CachedContentTokenCount,
		}
		s.hasUsage = true
	}
	if len(chunk.Candidates) > 0 {
		for _, part := range chunk.Candidates[0].Content.Parts {
			s.applyPart(part.Text, part.Thought, part.FunctionCall)
		}
	}
	return nil
}

// applyPart routes a single Gemini candidate part to reasoning, text, or tool calls.
func (s *sdkGeminiStreamState) applyPart(text string, thought bool, fc *struct {
	ID   string         `json:"id"`
	Name string         `json:"name"`
	Args map[string]any `json:"args"`
}) {
	if fc != nil {
		id := firstString(fc.ID, fmt.Sprintf("gemini_call_%d", sdkGeminiCallSeq.Add(1)))
		args := fc.Args
		if args == nil {
			args = map[string]any{}
		}
		tc := ModelToolCall{ID: id, Name: fc.Name, Arguments: args}
		s.calls = append(s.calls, tc)
		emitStreamEvent(s.emit, ModelStreamEvent{Type: "tool.call", ToolCall: &tc, Data: map[string]any{"id": tc.ID, "name": tc.Name, "arguments": tc.Arguments}})
		return
	}
	if text == "" {
		return
	}
	if thought {
		s.thought.WriteString(text)
		emitStreamEvent(s.emit, ModelStreamEvent{Type: "reasoning.delta", Text: text, Data: map[string]any{"text": text}})
		return
	}
	s.text.WriteString(text)
	emitStreamEvent(s.emit, ModelStreamEvent{Type: "text.delta", Text: text, Data: map[string]any{"text": text}})
}

// finalize emits usage if present and returns the aggregated Gemini ModelStreamResult.
func (s *sdkGeminiStreamState) finalize() ModelStreamResult {
	if s.hasUsage {
		usageCopy := s.usage
		emitStreamEvent(s.emit, ModelStreamEvent{
			Type:  "usage",
			Usage: &usageCopy,
			Data:  map[string]any{"input_tokens": usageCopy.InputTokens, "output_tokens": usageCopy.OutputTokens, "cached_tokens": usageCopy.CachedTokens},
		})
	}
	return ModelStreamResult{Text: s.text.String(), Reasoning: s.thought.String(), ToolCalls: s.calls, Usage: s.usage}
}
