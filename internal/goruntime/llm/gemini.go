// Package llm implements native streaming HTTP clients for OpenAI, Anthropic, and Gemini model APIs.
package llm

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"strings"
	"sync/atomic"

	"harnest.dev/harnest/internal/goruntime/contract"
)

// geminiCallSeq supplies process-unique fallback IDs across sequential Gemini turns.
var geminiCallSeq atomic.Int64

// geminiAccumulator aggregates text, reasoning, function calls, and usage from Gemini SSE chunks.
type geminiAccumulator struct {
	emit      contract.EmitFunc
	text      strings.Builder
	reasoning strings.Builder
	calls     []ToolCall
	usage     Usage
}

// streamGemini invokes the Gemini streamGenerateContent SSE endpoint and aggregates the turn result.
func streamGemini(ctx context.Context, hc *http.Client, req StreamRequest, emit contract.EmitFunc) (StreamResult, error) {
	// Strip optional "models/" prefix so configured IDs do not produce /v1beta/models/models/... URLs.
	modelName := strings.TrimPrefix(req.Model.Model, "models/")
	suffix := fmt.Sprintf("/v1beta/models/%s:streamGenerateContent?alt=sse", modelName)
	endpoint := joinURL(req.Model.BaseURL, suffix)
	resp, err := doWithRetry(ctx, hc, req.Model, func() (*http.Request, error) {
		httpReq, reqErr := newGeminiRequest(endpoint, req.Model.APIKey, req.Model.Headers, nil)
		// Abort immediately if request URL or headers fail validation.
		if reqErr != nil {
			return nil, reqErr
		}
		return finalizeRequestWithLifecycle(ctx, req.Model, httpReq, buildGeminiPayloadMap(req))
	})
	// Propagate terminal HTTP or context errors to the turn loop.
	if err != nil {
		return StreamResult{}, err
	}
	defer resp.Body.Close()

	acc := &geminiAccumulator{emit: emit}
	// Parse SSE frames sequentially until EOF.
	if err := readSSE(resp.Body, acc.handleFrame); err != nil {
		return StreamResult{}, err
	}
	return acc.result(), nil
}

// newGeminiRequest constructs a Gemini POST request using the x-goog-api-key header and custom headers.
func newGeminiRequest(endpoint, apiKey string, headers map[string]string, body []byte) (*http.Request, error) {
	httpReq, err := http.NewRequest(http.MethodPost, endpoint, bytes.NewReader(body))
	// Surface URL/request construction errors immediately.
	if err != nil {
		return nil, err
	}
	httpReq.Header.Set("Content-Type", "application/json")
	httpReq.Header.Set("Accept", "text/event-stream")
	trimmedKey := strings.TrimSpace(apiKey)
	// Send Gemini key via header rather than query string only when configured.
	if trimmedKey != "" {
		httpReq.Header.Set("x-goog-api-key", trimmedKey)
	}
	// Layer resolved model-level custom headers onto the outgoing request.
	applyCustomHeaders(httpReq, headers)
	return httpReq, nil
}

// buildGeminiPayloadMap translates a canonical StreamRequest into a Gemini generateContent JSON map.
func buildGeminiPayloadMap(req StreamRequest) map[string]any {
	payload := map[string]any{
		"contents": convertGeminiContents(req.Messages),
	}
	// Attach systemInstruction when agent instructions are non-empty.
	if req.Instructions != "" {
		payload["systemInstruction"] = map[string]any{
			"parts": []map[string]any{{"text": req.Instructions}},
		}
	}
	// Attach functionDeclarations when active tools exist.
	if len(req.Tools) > 0 {
		payload["tools"] = []map[string]any{
			{"functionDeclarations": convertGeminiTools(req.Tools)},
		}
	}
	// Add generationConfig only when at least one generation option or OutputSchema is set.
	if genCfg := buildGeminiGenerationConfig(req.Model, req.OutputSchema); len(genCfg) > 0 {
		payload["generationConfig"] = genCfg
	}
	return payload
}

// buildGeminiGenerationConfig collects optional Gemini generation, thinking, and structured output parameters.
func buildGeminiGenerationConfig(cfg ModelConfig, outputSchema map[string]any) map[string]any {
	gen := map[string]any{}
	// Include optional temperature when configured.
	if cfg.Temperature != nil {
		gen["temperature"] = *cfg.Temperature
	}
	// Map output token cap to maxOutputTokens.
	if cfg.MaxOutputTokens != nil {
		gen["maxOutputTokens"] = *cfg.MaxOutputTokens
	}
	// Include optional topP when configured.
	if cfg.TopP != nil {
		gen["topP"] = *cfg.TopP
	}
	// Wire structured JSON Schema output into Gemini responseMimeType/responseSchema.
	if len(outputSchema) > 0 {
		gen["responseMimeType"] = "application/json"
		gen["responseSchema"] = outputSchema
	}
	applyGeminiThinking(gen, cfg)
	return gen
}

// applyGeminiThinking encodes tri-state thinking preferences and budget into Gemini thinkingConfig.
func applyGeminiThinking(gen map[string]any, cfg ModelConfig) {
	eff := cfg.EffectiveThinking()
	// Leave thinkingConfig unset when the caller did not specify a preference.
	if eff == nil {
		return
	}
	// Explicitly disable thoughts and budget when thinking is set to false.
	if !*eff {
		gen["thinkingConfig"] = map[string]any{"includeThoughts": false, "thinkingBudget": 0}
		return
	}
	tc := map[string]any{"includeThoughts": true}
	// Forward explicit ThinkingBudget when configured.
	if cfg.ThinkingBudget != nil && *cfg.ThinkingBudget >= 0 {
		tc["thinkingBudget"] = *cfg.ThinkingBudget
	}
	gen["thinkingConfig"] = tc
}

// convertGeminiContents maps canonical messages into alternating Gemini user/model content entries.
func convertGeminiContents(msgs []contract.Message) []map[string]any {
	out := make([]map[string]any, 0, len(msgs))
	for _, msg := range msgs {
		role, parts := convertSingleGeminiContent(msg)
		// Omit empty messages so payloads never carry "parts": null.
		if len(parts) == 0 {
			continue
		}
		// Coalesce consecutive same-role turns (such as parallel functionResponse parts).
		if len(out) > 0 && out[len(out)-1]["role"] == role {
			prev := out[len(out)-1]["parts"].([]map[string]any)
			out[len(out)-1]["parts"] = append(prev, parts...)
			continue
		}
		out = append(out, map[string]any{"role": role, "parts": parts})
	}
	return out
}

// convertSingleGeminiContent transforms one canonical Message into a Gemini role and non-empty parts slice.
func convertSingleGeminiContent(msg contract.Message) (string, []map[string]any) {
	// Tool result messages become user functionResponse parts.
	if msg.Role == "tool" {
		name := firstNonEmpty(msg.Name, msg.ToolCallID)
		return "user", []map[string]any{{
			"functionResponse": map[string]any{
				"name":     name,
				"response": map[string]any{"result": formatToolMessageText(msg)},
			},
		}}
	}
	role := "user"
	// Map canonical assistant turns to Gemini's "model" role.
	if msg.Role == "assistant" {
		role = "model"
	}
	parts := make([]map[string]any, 0, len(msg.Content))
	for _, part := range msg.Content {
		if part.Type == "tool_call" {
			continue
		}
		if gPart, ok := geminiContentPart(part); ok {
			parts = append(parts, gPart)
		}
	}
	for _, tc := range extractToolCalls(msg) {
		parts = append(parts, map[string]any{
			"functionCall": map[string]any{
				"name": tc.Name,
				"args": tc.Arguments,
			},
		})
	}
	return role, parts
}

// geminiContentPart converts one canonical ContentPart into a Gemini inlineData, fileData, or text part.
func geminiContentPart(part contract.ContentPart) (map[string]any, bool) {
	if isTextPart(part) {
		if part.Text == "" {
			return nil, false
		}
		return map[string]any{"text": part.Text}, true
	}
	switch part.Type {
	case "image", "audio", "video", "file":
		return geminiMediaPart(part), true
	case "data":
		return map[string]any{"text": marshalDataPart(part.Data)}, true
	case "asset_ref":
		return map[string]any{"text": formatAssetRef(part)}, true
	default:
		return nil, false
	}
}

// geminiMediaPart maps binary or URL media parts into Gemini inlineData or fileData blocks.
func geminiMediaPart(part contract.ContentPart) map[string]any {
	mime := mimeOrDefault(part.MimeType, "application/octet-stream")
	if part.Base64 != "" {
		return map[string]any{
			"inlineData": map[string]any{
				"mimeType": mime,
				"data":     part.Base64,
			},
		}
	}
	if part.URL != "" {
		return map[string]any{
			"fileData": map[string]any{
				"mimeType": mime,
				"fileUri":  part.URL,
			},
		}
	}
	return map[string]any{"text": formatMediaPlaceholder(part.Type, part)}
}

// convertGeminiTools maps canonical ToolSchemas into Gemini functionDeclarations.
func convertGeminiTools(tools []contract.ToolSchema) []map[string]any {
	out := make([]map[string]any, 0, len(tools))
	for _, t := range tools {
		decl := map[string]any{
			"name":        t.Name,
			"description": t.Description,
		}
		// Attach parameter schema when defined on the tool.
		if t.InputSchema != nil {
			decl["parameters"] = t.InputSchema
		}
		out = append(out, decl)
	}
	return out
}

// geminiChunk models one streamed GenerateContentResponse SSE JSON payload.
type geminiChunk struct {
	Candidates []struct {
		Content struct {
			Parts []geminiPart `json:"parts"`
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

// geminiPart models text, thought, or functionCall parts returned by Gemini.
type geminiPart struct {
	Text         string `json:"text"`
	Thought      bool   `json:"thought"`
	FunctionCall *struct {
		ID   string         `json:"id"`
		Name string         `json:"name"`
		Args map[string]any `json:"args"`
	} `json:"functionCall"`
}

// handleFrame parses one Gemini SSE frame and applies its parts and usage metadata.
func (a *geminiAccumulator) handleFrame(frame sseFrame) error {
	trimmed := strings.TrimSpace(frame.Data)
	// Ignore empty heartbeats.
	if trimmed == "" {
		return nil
	}
	var chunk geminiChunk
	// Surface malformed JSON payloads immediately.
	if err := json.Unmarshal([]byte(trimmed), &chunk); err != nil {
		return fmt.Errorf("decode gemini SSE chunk: %w", err)
	}
	// Propagate explicit API error payloads inside the SSE stream.
	if chunk.Error != nil && chunk.Error.Message != "" {
		return fmt.Errorf("gemini stream error: %s", chunk.Error.Message)
	}
	a.applyUsage(&chunk)
	// Process candidate content parts when present.
	if len(chunk.Candidates) > 0 {
		for _, part := range chunk.Candidates[0].Content.Parts {
			a.applyPart(part)
		}
	}
	return nil
}

// applyUsage updates cumulative Gemini token usage counters.
func (a *geminiAccumulator) applyUsage(chunk *geminiChunk) {
	// Skip chunks that omit usageMetadata.
	if chunk.UsageMetadata == nil {
		return
	}
	a.usage = Usage{
		InputTokens:  chunk.UsageMetadata.PromptTokenCount,
		OutputTokens: chunk.UsageMetadata.CandidatesTokenCount,
		CachedTokens: chunk.UsageMetadata.CachedContentTokenCount,
	}
}

// applyPart routes a Gemini candidate part to reasoning, text, or tool calls.
func (a *geminiAccumulator) applyPart(part geminiPart) {
	// Record function calls with unique atomic fallback call IDs when Gemini omits IDs.
	if part.FunctionCall != nil {
		seq := geminiCallSeq.Add(1)
		id := firstNonEmpty(part.FunctionCall.ID, fmt.Sprintf("gemini_call_%d", seq))
		args := part.FunctionCall.Args
		if args == nil {
			args = map[string]any{}
		}
		a.calls = append(a.calls, ToolCall{
			ID:        id,
			Name:      part.FunctionCall.Name,
			Arguments: args,
		})
		return
	}
	// Skip empty text segments.
	if part.Text == "" {
		return
	}
	// Separate thought parts into reasoning.delta while preserving answer text.delta.
	if part.Thought {
		a.reasoning.WriteString(part.Text)
		emitEvent(a.emit, "reasoning.delta", map[string]any{"text": part.Text})
		return
	}
	a.text.WriteString(part.Text)
	emitEvent(a.emit, "text.delta", map[string]any{"text": part.Text})
}

// result returns the aggregated Gemini turn result.
func (a *geminiAccumulator) result() StreamResult {
	return StreamResult{
		Text:      a.text.String(),
		Reasoning: a.reasoning.String(),
		ToolCalls: a.calls,
		Usage:     a.usage,
	}
}
