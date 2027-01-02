// Package llm tests OutputSchema wire formats and tri-state thinking across built-in protocols.
package llm

import (
	"testing"

	"harnest.dev/harnest/internal/agentir"
)

// TestOutputSchemaAndTriStateThinkingAcrossProviders verifies structured output and tri-state thinking across OpenAI, Anthropic, and Gemini.
func TestOutputSchemaAndTriStateThinkingAcrossProviders(t *testing.T) {
	schema := map[string]any{"type": "object", "properties": map[string]any{"ok": map[string]any{"type": "boolean"}}}
	f := false
	tr := true
	budget := 2048
	req := StreamRequest{
		Model:        ModelConfig{Model: "m", ThinkingEnabled: &f},
		OutputSchema: schema,
	}
	if _, ok := buildResponsesPayloadMap(req)["text"].(map[string]any); !ok {
		t.Fatalf("expected Responses text.format for OutputSchema")
	}
	if _, ok := buildChatPayloadMap(req)["response_format"].(map[string]any); !ok {
		t.Fatalf("expected Chat response_format for OutputSchema")
	}
	assertAnthropicAndGeminiSchemaThinking(t, req, tr, budget)
}

// assertAnthropicAndGeminiSchemaThinking verifies Anthropic/Gemini OutputSchema, ThinkingBudget, conflict error, and IR resolution.
func assertAnthropicAndGeminiSchemaThinking(t *testing.T, req StreamRequest, tr bool, budget int) {
	t.Helper()
	anthOff := buildAnthropicPayloadMap(req)
	if _, ok := anthOff["output_config"].(map[string]any); !ok || anthOff["thinking"].(map[string]any)["type"] != "disabled" {
		t.Fatalf("expected Anthropic output_config and disabled thinking, got %+v", anthOff)
	}
	gemOff := buildGeminiPayloadMap(req)["generationConfig"].(map[string]any)
	if gemOff["responseSchema"] == nil || gemOff["thinkingConfig"].(map[string]any)["includeThoughts"] != false {
		t.Fatalf("expected Gemini responseSchema and disabled thinking, got %+v", gemOff)
	}
	// Verify custom ThinkingBudget is respected rather than hardcoded 1024 on Anthropic and Gemini.
	assertThinkingBudgetsAndConflict(t, tr, budget)
}

// assertThinkingBudgetsAndConflict verifies custom ThinkingBudget, conflict errors, and IR resolution.
func assertThinkingBudgetsAndConflict(t *testing.T, tr bool, budget int) {
	t.Helper()
	reqBudget := StreamRequest{Model: ModelConfig{Model: "m", ThinkingEnabled: &tr, ThinkingBudget: &budget}}
	anthOn := buildAnthropicPayloadMap(reqBudget)
	if anthOn["thinking"].(map[string]any)["budget_tokens"] != 2048 {
		t.Fatalf("expected Anthropic budget_tokens=2048, got %+v", anthOn["thinking"])
	}
	gemOn := buildGeminiPayloadMap(reqBudget)["generationConfig"].(map[string]any)
	if gemOn["thinkingConfig"].(map[string]any)["thinkingBudget"] != 2048 {
		t.Fatalf("expected Gemini thinkingBudget=2048, got %+v", gemOn["thinkingConfig"])
	}
	// Verify conflicting ThinkingEnabled and ReasoningEffort is rejected.
	if err := validateThinkingConfig(ModelConfig{ThinkingEnabled: &tr, ReasoningEffort: "high"}); err == nil {
		t.Fatalf("expected conflict error when both ThinkingEnabled and ReasoningEffort are set")
	}
	// Verify ResolveModelConfig populates tri-state ThinkingEnabled and ThinkingBudget from IR.
	resolved := ResolveModelConfig(agentir.ModelSpec{Provider: "anthropic", Model: "c", APIStyle: APIStyleAnthropicMessages, ThinkingEnabled: &tr, ThinkingBudget: &budget})
	if resolved.ThinkingEnabled == nil || !*resolved.ThinkingEnabled || resolved.ThinkingBudget == nil || *resolved.ThinkingBudget != 2048 {
		t.Fatalf("unexpected resolved thinking config: %+v", resolved)
	}
}
