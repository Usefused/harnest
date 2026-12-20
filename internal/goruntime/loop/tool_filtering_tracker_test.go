// Package loop verifies Wave 9B HideTools execution enforcement, provider:model overrides, and ActiveRunTracker updates.
package loop

import (
	"context"
	"strings"
	"testing"

	"harnest.dev/harnest/internal/agentir"
	"harnest.dev/harnest/internal/goruntime/contract"
	"harnest.dev/harnest/internal/goruntime/llm"
)

// buildHideToolsTestAgent builds an Agent wired with secret_tool (hidden) and safe_tool (tracked).
func buildHideToolsTestAgent(t *testing.T, secretCalled, safeCalled *bool, trackedInv *string, trackedTools *[]string) *Agent {
	t.Helper()
	llmClient := &scriptedLLM{steps: []llm.StreamResult{
		{ToolCalls: []llm.ToolCall{{ID: "c1", Name: "secret_tool"}, {ID: "c2", Name: "safe_tool"}}},
		{Text: "done"},
	}}
	hooks := phaseFuncHook(func(_ context.Context, req contract.HookRequest) (contract.HookResponse, error) {
		if req.Phase == contract.PhaseBeforeModel {
			return contract.HookResponse{HideTools: []string{"secret_tool"}}, nil
		}
		return contract.HookResponse{}, nil
	})
	ag, err := NewAgent(Config{
		Agent: agentir.AgentSpec{Name: "a"},
		Model: llm.ModelConfig{Provider: "openai", Model: "m1"},
		LLM:   llmClient,
		Hooks: hooks,
		Tools: map[string]ToolBinding{
			"secret_tool": {
				Schema: contract.ToolSchema{Name: "secret_tool"},
				Executor: funcExecutor(func(context.Context, contract.ToolCallRequest) (contract.ToolCallResult, error) {
					*secretCalled = true
					return contract.ToolCallResult{Output: "secret"}, nil
				}),
			},
			"safe_tool": {
				Schema: contract.ToolSchema{Name: "safe_tool"},
				Executor: funcExecutor(func(ctx context.Context, _ contract.ToolCallRequest) (contract.ToolCallResult, error) {
					*safeCalled = true
					*trackedInv, *trackedTools = contract.ActiveRunTrackerFromContext(ctx).Snapshot()
					return contract.ToolCallResult{Output: "ok"}, nil
				}),
			},
		},
	})
	if err != nil {
		t.Fatalf("NewAgent failed: %v", err)
	}
	return ag
}

// TestBeforeModelHideToolsBlocksHallucinatedCall ensures hidden tools fail cleanly even when called by the model.
func TestBeforeModelHideToolsBlocksHallucinatedCall(t *testing.T) {
	var secretCalled, safeCalled bool
	var trackedTools []string
	var trackedInv string
	ag := buildHideToolsTestAgent(t, &secretCalled, &safeCalled, &trackedInv, &trackedTools)
	var toolErrors []string
	res, err := ag.Run(context.Background(), contract.RunRequest{RunID: "inv-42", SessionID: "s1", Input: "go"}, func(ev contract.StreamEvent) {
		if ev.Type == "tool.result" && ev.Data["is_error"] == true {
			toolErrors = append(toolErrors, ev.Data["name"].(string))
		}
	})
	assertHideToolsOutcome(t, res, err, secretCalled, safeCalled, toolErrors, trackedInv, trackedTools)
}

// assertHideToolsOutcome verifies the hidden tool was blocked, the allowed tool ran, and tracker carried RunID.
func assertHideToolsOutcome(t *testing.T, res contract.RunResult, err error, secretCalled, safeCalled bool, toolErrors []string, trackedInv string, trackedTools []string) {
	t.Helper()
	if err != nil || res.Status != contract.StatusDone {
		t.Fatalf("expected StatusDone, got status=%s err=%v", res.Status, err)
	}
	if secretCalled || !safeCalled || len(toolErrors) != 1 || toolErrors[0] != "secret_tool" {
		t.Fatalf("expected secret_tool blocked and safe_tool called: secret=%v safe=%v errs=%v", secretCalled, safeCalled, toolErrors)
	}
	if trackedInv != "inv-42" || len(trackedTools) != 0 {
		t.Fatalf("expected tracker inv-42 during safe_tool before completion, got inv=%q tools=%v", trackedInv, trackedTools)
	}
}

// TestBeforeModelProviderModelOverride uses ResolveModelClient when before_model returns provider:model.
func TestBeforeModelProviderModelOverride(t *testing.T) {
	primaryLLM := &scriptedLLM{steps: []llm.StreamResult{{Text: "primary"}}}
	altLLM := &scriptedLLM{steps: []llm.StreamResult{{Text: "alt-response"}}}
	var gotProvider, gotModel string
	ag, err := NewAgent(Config{
		Agent: agentir.AgentSpec{Name: "a"},
		Model: llm.ModelConfig{Provider: "openai", Model: "base-m"},
		LLM:   primaryLLM,
		Hooks: phaseFuncHook(func(_ context.Context, req contract.HookRequest) (contract.HookResponse, error) {
			if req.Phase == contract.PhaseBeforeModel {
				return contract.HookResponse{ModelOverride: "anthropic:claude-sonnet-4"}, nil
			}
			return contract.HookResponse{}, nil
		}),
		ResolveModelClient: func(provider, model string) (llm.Client, llm.ModelConfig, bool) {
			gotProvider, gotModel = provider, model
			return altLLM, llm.ModelConfig{Provider: provider, Model: model}, true
		},
	})
	if err != nil {
		t.Fatalf("NewAgent failed: %v", err)
	}
	res, err := ag.Run(context.Background(), contract.RunRequest{RunID: "r1", SessionID: "s1", Input: "hi"}, nil)
	if err != nil || res.Text != "alt-response" || gotProvider != "anthropic" || !strings.Contains(gotModel, "claude") {
		t.Fatalf("unexpected override result: text=%q err=%v provider=%q model=%q", res.Text, err, gotProvider, gotModel)
	}
}
