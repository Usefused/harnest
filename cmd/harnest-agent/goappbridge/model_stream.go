// Streams LLM inference turns over POST /model/stream for Go models declaring custom ModelLifecycle transports or hooks.
package goappbridge

import (
	"bufio"
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"strings"

	"harnest.dev/harnest/internal/goruntime/contract"
	"harnest.dev/harnest/internal/goruntime/llm"
)

// modelLifecycleTag marks an llm.ModelConfig with its Go App model ID so llmStreamProxy routes turns to POST /model/stream.
type modelLifecycleTag struct {
	modelID string
}

// CreateTransport is unused in-process because custom transports execute inside agent-app via POST /model/stream.
func (modelLifecycleTag) CreateTransport(context.Context, llm.ModelConfig) (*http.Client, error) {
	return nil, nil
}

// BeforeRequest is unused in-process because request hooks execute inside agent-app via POST /model/stream.
func (modelLifecycleTag) BeforeRequest(_ context.Context, _ *http.Request, body map[string]any, _ llm.ModelConfig) (map[string]any, error) {
	return body, nil
}

// AfterResponse is unused in-process because response hooks execute inside agent-app via POST /model/stream.
func (modelLifecycleTag) AfterResponse(_ context.Context, res llm.StreamResult, _ llm.ModelConfig) (llm.StreamResult, error) {
	return res, nil
}

// OnError is unused in-process because error hooks execute inside agent-app via POST /model/stream.
func (modelLifecycleTag) OnError(context.Context, error, llm.ModelConfig) {}

// Close is unused in-process because POST /shutdown closes ModelLifecycles inside agent-app.
func (modelLifecycleTag) Close(context.Context, llm.ModelConfig) error {
	return nil
}

// llmStreamProxy routes ModelLifecycle-tagged models and advertised custom ModelProviders through agent-app's POST /model/stream.
type llmStreamProxy struct {
	bridge    *Bridge
	fallback  llm.Client
	providers map[string]struct{}
}

// providerStreamClient adapts a single bridge-backed custom ModelProvider registration into llm.Client.
type providerStreamClient struct {
	bridge *Bridge
}

// Stream forwards custom ModelProvider requests directly to agent-app's POST /model/stream endpoint.
func (c *providerStreamClient) Stream(ctx context.Context, req llm.StreamRequest, emit contract.EmitFunc) (llm.StreamResult, error) {
	proxy := &llmStreamProxy{bridge: c.bridge}
	return proxy.streamViaGoApp(ctx, resolveStreamModelID(req.Model), req, emit)
}

// Stream dispatches tagged ModelLifecycle turns and registered ModelProvider turns to agent-app, delegating others to fallback.
func (p *llmStreamProxy) Stream(ctx context.Context, req llm.StreamRequest, emit contract.EmitFunc) (llm.StreamResult, error) {
	if tag, ok := req.Model.Lifecycle.(modelLifecycleTag); ok {
		return p.streamViaGoApp(ctx, tag.modelID, req, emit)
	}
	// Route models whose provider or providerPackage matches an advertised Go App ModelProvider over the bridge.
	if p.matchesProvider(req.Model) {
		return p.streamViaGoApp(ctx, resolveStreamModelID(req.Model), req, emit)
	}
	return p.fallback.Stream(ctx, req, emit)
}

// matchesProvider reports whether cfg.Provider or cfg.ProviderPackage matches a bridge-advertised ModelProvider.
func (p *llmStreamProxy) matchesProvider(cfg llm.ModelConfig) bool {
	if len(p.providers) == 0 {
		return false
	}
	if _, ok := p.providers[normalizeProviderKey(cfg.ProviderPackage)]; ok {
		return true
	}
	_, ok := p.providers[normalizeProviderKey(cfg.Provider)]
	return ok
}

// normalizeProviderKey trims and lowercases provider identifiers for case-insensitive lookup.
func normalizeProviderKey(name string) string {
	return strings.ToLower(strings.TrimSpace(name))
}

// resolveStreamModelID returns the model identifier sent in POST /model/stream for custom ModelProvider calls.
func resolveStreamModelID(cfg llm.ModelConfig) string {
	if m := strings.TrimSpace(cfg.Model); m != "" {
		return m
	}
	return strings.TrimSpace(cfg.Provider)
}

// streamViaGoApp posts ModelStreamRequest to POST /model/stream and consumes NDJSON stream frames until "done" or "error".
func (p *llmStreamProxy) streamViaGoApp(
	ctx context.Context,
	modelID string,
	req llm.StreamRequest,
	emit contract.EmitFunc,
) (llm.StreamResult, error) {
	payload, err := json.Marshal(buildWireModelStreamRequest(modelID, req))
	// Surface JSON encoding failures immediately.
	if err != nil {
		return llm.StreamResult{}, fmt.Errorf("marshal model stream request: %w", err)
	}
	httpReq, err := http.NewRequestWithContext(ctx, http.MethodPost, p.bridge.baseURL+"/model/stream", bytes.NewReader(payload))
	if err != nil {
		return llm.StreamResult{}, err
	}
	httpReq.Header.Set("Content-Type", "application/json")
	httpReq.Header.Set("Authorization", "Bearer "+p.bridge.token)
	resp, err := p.bridge.streamClient.Do(httpReq)
	// Propagate connection or context cancellation errors.
	if err != nil {
		return llm.StreamResult{}, fmt.Errorf("call Go app /model/stream: %w", err)
	}
	defer resp.Body.Close()
	// Decode structured JSON errors when agent-app returns non-200 before starting the NDJSON stream.
	if resp.StatusCode != http.StatusOK {
		raw, _ := io.ReadAll(io.LimitReader(resp.Body, maxBridgeResponseBytes))
		return llm.StreamResult{}, decodeBridgeHTTPError("/model/stream", resp.StatusCode, raw)
	}
	return consumeNDJSONModelStream(resp.Body, emit)
}

// buildWireModelStreamRequest constructs the POST /model/stream JSON body including runtime model overrides.
func buildWireModelStreamRequest(modelID string, req llm.StreamRequest) map[string]any {
	provider := strings.TrimSpace(req.Model.Provider)
	// Fall back to ProviderPackage so app-side ModelProvider lookup resolves package-targeted models.
	if provider == "" {
		provider = strings.TrimSpace(req.Model.ProviderPackage)
	}
	modelOverride := map[string]any{
		"provider":            provider,
		"model":               req.Model.Model,
		"base_url":            req.Model.BaseURL,
		"api_style":           req.Model.APIStyle,
		"thinking":            req.Model.Thinking,
		"thinking_enabled":    req.Model.ThinkingEnabled,
		"thinking_budget":     req.Model.ThinkingBudget,
		"reasoning_effort":    req.Model.ReasoningEffort,
		"prompt_cache":        req.Model.PromptCache,
		"provider_package":    req.Model.ProviderPackage,
		"azure_deployment":    req.Model.AzureDeployment,
		"azure_api_version":   req.Model.AzureAPIVersion,
		"bedrock_region":      req.Model.BedrockRegion,
		"vertex_project":      req.Model.VertexProject,
		"vertex_location":     req.Model.VertexLocation,
		"credentials_file":    req.Model.CredentialsFile,
		"headers":             req.Model.Headers,
		"temperature":         req.Model.Temperature,
		"max_output_tokens":   req.Model.MaxOutputTokens,
		"top_p":               req.Model.TopP,
		"max_attempts":        req.Model.MaxAttempts,
		"initial_backoff_ms":  req.Model.InitialBackoff,
		"allow_empty_api_key": req.Model.AllowEmptyAPIKey,
	}
	return map[string]any{
		"model_id":      modelID,
		"model":         modelOverride,
		"instructions":  req.Instructions,
		"messages":      req.Messages,
		"tools":         req.Tools,
		"output_schema": req.OutputSchema,
	}
}

type wireModelStreamEvent struct {
	Type   string                 `json:"type"`
	Text   string                 `json:"text,omitempty"`
	Error  string                 `json:"error,omitempty"`
	Data   map[string]any         `json:"data,omitempty"`
	Result *wireModelStreamResult `json:"result,omitempty"`
}

type wireModelStreamResult struct {
	Text      string         `json:"text"`
	Reasoning string         `json:"reasoning"`
	ToolCalls []llm.ToolCall `json:"tool_calls"`
	Usage     llm.Usage      `json:"usage"`
}

// consumeNDJSONModelStream reads line-delimited JSON frames from POST /model/stream and emits incremental deltas.
func consumeNDJSONModelStream(body io.Reader, emit contract.EmitFunc) (llm.StreamResult, error) {
	reader := bufio.NewReader(body)
	var final llm.StreamResult
	sawDone := false
	for {
		line, readErr := reader.ReadBytes('\n')
		trimmed := bytes.TrimSpace(line)
		// Process any non-empty NDJSON frame before inspecting EOF.
		if len(trimmed) > 0 {
			done, res, frameErr := applyModelStreamFrame(trimmed, emit)
			if frameErr != nil {
				return llm.StreamResult{}, frameErr
			}
			if done {
				final = res
				sawDone = true
			}
		}
		// Stop cleanly on EOF after reading all frames.
		if readErr == io.EOF {
			break
		}
		if readErr != nil {
			return llm.StreamResult{}, fmt.Errorf("read /model/stream NDJSON: %w", readErr)
		}
	}
	// Fail closed if the stream closed unexpectedly without a terminal "done" or "error" frame.
	if !sawDone {
		return llm.StreamResult{}, fmt.Errorf("Go app /model/stream closed before emitting final result")
	}
	return final, nil
}

// applyModelStreamFrame handles one decoded ModelStreamEvent frame from POST /model/stream.
func applyModelStreamFrame(raw []byte, emit contract.EmitFunc) (bool, llm.StreamResult, error) {
	var ev wireModelStreamEvent
	// Reject malformed NDJSON event frames.
	if err := json.Unmarshal(raw, &ev); err != nil {
		return false, llm.StreamResult{}, fmt.Errorf("decode /model/stream frame: %w", err)
	}
	switch ev.Type {
	case "text.delta", "reasoning.delta":
		// Forward incremental text and reasoning deltas to the active turn emitter.
		if emit != nil {
			data := ev.Data
			if data == nil {
				data = map[string]any{"text": ev.Text}
			}
			emit(contract.StreamEvent{Type: ev.Type, Data: data})
		}
		return false, llm.StreamResult{}, nil
	case "error":
		msg := ev.Error
		if msg == "" {
			msg = "Go app model stream failed"
		}
		return false, llm.StreamResult{}, fmt.Errorf("%s", msg)
	case "done":
		if ev.Result == nil {
			return true, llm.StreamResult{}, nil
		}
		return true, llm.StreamResult{
			Text:      ev.Result.Text,
			Reasoning: ev.Result.Reasoning,
			ToolCalls: ev.Result.ToolCalls,
			Usage:     ev.Result.Usage,
		}, nil
	default:
		return false, llm.StreamResult{}, nil
	}
}
