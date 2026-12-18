// Package llm implements native streaming HTTP clients for OpenAI, Anthropic, and Gemini model APIs.
package llm

import (
	"context"
	"encoding/json"
	"os"
	"strings"

	"harnest.dev/harnest/internal/agentir"
	"harnest.dev/harnest/internal/goruntime/contract"
)

// APIStyle constants identify the supported upstream wire protocols.
const (
	APIStyleResponses         = "responses"
	APIStyleChatCompletions   = "chat_completions"
	APIStyleAnthropicMessages = "anthropic_messages"
	APIStyleGemini            = "gemini"
)

// ModelConfig holds the resolved endpoint, credentials, and generation parameters for a model call.
type ModelConfig struct {
	Provider        string
	Model           string
	BaseURL         string
	APIKey          string
	APIStyle        string
	Thinking        bool
	ReasoningEffort string
	Temperature     *float64
	MaxOutputTokens *int
	TopP            *float64
	MaxAttempts     int
	InitialBackoff  int
}

// ToolCall represents a single model-initiated tool invocation parsed from a stream.
type ToolCall struct {
	ID        string         `json:"id"`
	Name      string         `json:"name"`
	Arguments map[string]any `json:"arguments"`
	RawArgs   string         `json:"-"`
}

// Usage captures token accounting returned by an upstream LLM response.
type Usage struct {
	InputTokens  int `json:"input_tokens"`
	OutputTokens int `json:"output_tokens"`
	CachedTokens int `json:"cached_tokens,omitempty"`
}

// StreamRequest contains the canonical conversation inputs and tool schemas sent to an LLM.
type StreamRequest struct {
	Model        ModelConfig
	Instructions string
	Messages     []contract.Message
	Tools        []contract.ToolSchema
	OutputSchema map[string]any
}

// StreamResult holds the aggregated text, reasoning, tool calls, and token usage from one LLM step.
type StreamResult struct {
	Text      string
	Reasoning string
	ToolCalls []ToolCall
	Usage     Usage
}

// Client streams a single LLM inference turn and emits canonical incremental StreamEvents.
type Client interface {
	Stream(ctx context.Context, req StreamRequest, emit contract.EmitFunc) (StreamResult, error)
}

// ResolveModelConfig resolves environment variable overrides and defaults from an IR ModelSpec.
func ResolveModelConfig(spec agentir.ModelSpec) ModelConfig {
	cfg := ModelConfig{
		Provider:        spec.Provider,
		Model:           resolveEnvString(spec.ModelEnv, spec.Model),
		BaseURL:         resolveBaseURL(spec),
		APIKey:          resolveEnvValue(spec.APIKeyEnv),
		APIStyle:        spec.APIStyle,
		ReasoningEffort: derefString(spec.ReasoningEffort),
		MaxAttempts:     3,
		InitialBackoff:  250,
	}
	// Apply explicit thinking flag when provided in the model spec.
	if spec.Thinking != nil {
		cfg.Thinking = *spec.Thinking
	}
	// Copy sampling parameters when generation defaults are present.
	if spec.Generation != nil {
		cfg.Temperature = spec.Generation.Temperature
		cfg.MaxOutputTokens = spec.Generation.MaxOutputTokens
		cfg.TopP = spec.Generation.TopP
	}
	// Override default retry policy when the model spec defines custom limits.
	if spec.Retry != nil {
		applyRetryConfig(&cfg, spec.Retry)
	}
	return cfg
}

// applyRetryConfig copies non-nil retry settings into the resolved model configuration.
func applyRetryConfig(cfg *ModelConfig, retry *agentir.RetrySpec) {
	// Ensure at least one attempt even if caller passes zero or negative values.
	if retry.MaxAttempts != nil && *retry.MaxAttempts > 0 {
		cfg.MaxAttempts = *retry.MaxAttempts
	}
	// Allow explicit zero backoff for deterministic unit tests.
	if retry.InitialBackoffMs != nil && *retry.InitialBackoffMs >= 0 {
		cfg.InitialBackoff = *retry.InitialBackoffMs
	}
}

// resolveBaseURL picks the env-overridden URL, literal BaseURL, or protocol default.
func resolveBaseURL(spec agentir.ModelSpec) string {
	url := resolveEnvString(spec.BaseURLEnv, derefString(spec.BaseURL))
	// Use explicit URL when configured via env or literal field.
	if url != "" {
		return strings.TrimRight(url, "/")
	}
	// Fall back to canonical provider endpoints per API style.
	switch spec.APIStyle {
	case APIStyleAnthropicMessages:
		return "https://api.anthropic.com"
	case APIStyleGemini:
		return "https://generativelanguage.googleapis.com"
	default:
		return "https://api.openai.com/v1"
	}
}

// resolveEnvString returns the trimmed env var value when set, otherwise the fallback literal.
func resolveEnvString(envName *string, fallback string) string {
	// Prefer non-empty environment override so deployment secrets stay out of IR files.
	if envVal := resolveEnvValue(envName); envVal != "" {
		return envVal
	}
	return fallback
}

// resolveEnvValue safely reads a referenced environment variable when pointer is non-nil.
func resolveEnvValue(envName *string) string {
	// Skip lookup when no environment variable name was declared.
	if envName == nil || *envName == "" {
		return ""
	}
	return strings.TrimSpace(os.Getenv(*envName))
}

// derefString converts a nullable string pointer to an empty-default string.
func derefString(v *string) string {
	// Avoid nil pointer dereference for optional IR strings.
	if v == nil {
		return ""
	}
	return *v
}

// decodeToolArgs parses JSON tool argument text into a map, falling back safely on empty input.
func decodeToolArgs(raw string) map[string]any {
	trimmed := strings.TrimSpace(raw)
	// Empty argument strings represent zero-argument tool invocations.
	if trimmed == "" {
		return map[string]any{}
	}
	var parsed map[string]any
	// Preserve raw string under "raw" only if upstream emitted non-object JSON.
	if err := json.Unmarshal([]byte(trimmed), &parsed); err != nil || parsed == nil {
		return map[string]any{"raw": trimmed}
	}
	return parsed
}

// emitEvent forwards a StreamEvent only when the caller supplied a non-nil callback.
func emitEvent(emit contract.EmitFunc, eventType string, data map[string]any) {
	// Guard against nil emitters during non-streaming or internal calls.
	if emit == nil {
		return
	}
	emit(contract.StreamEvent{Type: eventType, Data: data})
}

// joinURL appends a relative endpoint path while avoiding duplicate version segments.
func joinURL(base, suffix string) string {
	trimmed := strings.TrimRight(base, "/")
	// Avoid duplicating /v1 or /v1beta when the configured base URL already includes it.
	if strings.HasPrefix(suffix, "/v1/") && strings.HasSuffix(trimmed, "/v1") {
		return trimmed + strings.TrimPrefix(suffix, "/v1")
	}
	if strings.HasPrefix(suffix, "/v1beta/") && strings.HasSuffix(trimmed, "/v1beta") {
		return trimmed + strings.TrimPrefix(suffix, "/v1beta")
	}
	return trimmed + suffix
}

// messageText concatenates text parts inside a canonical Message.
func messageText(msg contract.Message) string {
	var parts []string
	for _, part := range msg.Content {
		// Collect textual content parts while ignoring structured tool payloads.
		if part.Type == "text" || part.Type == "output_text" || part.Type == "" {
			if part.Text != "" {
				parts = append(parts, part.Text)
			}
		}
	}
	return strings.Join(parts, "")
}

// extractToolCalls pulls embedded assistant tool calls out of message content parts.
func extractToolCalls(msg contract.Message) []ToolCall {
	var calls []ToolCall
	for _, part := range msg.Content {
		// Only inspect explicit tool_call parts attached to assistant turns.
		if part.Type != "tool_call" || part.Data == nil {
			continue
		}
		id, _ := part.Data["id"].(string)
		name, _ := part.Data["name"].(string)
		args, _ := part.Data["arguments"].(map[string]any)
		// Normalize nil arguments map so JSON marshaling produces "{}" instead of null.
		if args == nil {
			args = map[string]any{}
		}
		calls = append(calls, ToolCall{ID: id, Name: name, Arguments: args})
	}
	return calls
}
