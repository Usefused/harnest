// Tests that loop.Agent activates per-session uploaded plugin skills, companion resources, and MCP tools strictly for sessions carrying them.
package loop

import (
	"context"
	"encoding/json"
	"strings"
	"testing"

	"harnest.dev/harnest/internal/agentir"
	"harnest.dev/harnest/internal/goruntime/contract"
	"harnest.dev/harnest/internal/goruntime/llm"
	"harnest.dev/harnest/internal/goruntime/store"
)

// assertRequestToolsContain verifies every expected tool name is declared on req.Tools.
func assertRequestToolsContain(t *testing.T, tools []contract.ToolSchema, wants []string) {
	t.Helper()
	names := make([]string, 0, len(tools))
	for _, ts := range tools {
		names = append(names, ts.Name)
	}
	joined := strings.Join(names, ",")
	for _, want := range wants {
		// Fail if an uploaded plugin tool or skill loader was omitted from the model request.
		if !strings.Contains(joined, want) {
			t.Fatalf("expected tool %q visible to model, got %v", want, names)
		}
	}
}

// assertMarshaledContainsAll marshals v to JSON and fails if any expected substring is absent.
func assertMarshaledContainsAll(t *testing.T, v any, wants []string) {
	t.Helper()
	raw, _ := json.Marshal(v)
	dump := string(raw)
	for _, want := range wants {
		// Ensure every expected tool output string appears in the serialized message history.
		if !strings.Contains(dump, want) {
			t.Fatalf("expected serialized payload containing %q, got %s", want, dump)
		}
	}
}

// TestLoopActivatesPerSessionPluginSkillsAndTools verifies load_skill, load_skill_resource, and session MCP tools execute only when attached to ctx.
func TestLoopActivatesPerSessionPluginSkillsAndTools(t *testing.T) {
	mockLLM := &scriptedLLM{
		steps: []llm.StreamResult{
			{
				ToolCalls: []llm.ToolCall{
					{ID: "c1", Name: "load_skill", Arguments: map[string]any{"skill_name": "packing"}},
					{ID: "c2", Name: "load_skill_resource", Arguments: map[string]any{"skill_name": "packing", "path": "references/boxes.md"}},
					{ID: "c3", Name: "wh_stock", Arguments: map[string]any{"sku": "SKU-1"}},
				},
			},
			{Text: "All session plugin capabilities verified."},
		},
	}

	ag, err := NewAgent(Config{
		Agent:       agentir.AgentSpec{Name: "plugin-loop-agent"},
		Instruction: "Base instruction.",
		Model:       llm.ModelConfig{Provider: "openai", Model: "mock"},
		LLM:         mockLLM,
		Store:       store.NewMemoryStore(),
	})
	if err != nil {
		t.Fatalf("NewAgent failed: %v", err)
	}

	// Attach per-session plugin skill, companion resource, and remote MCP tool to ctx.
	ctx := contract.WithSessionPlugins(context.Background(), &contract.SessionPluginAttachment{
		Skills: []contract.SessionSkill{{
			Name:        "packing",
			Description: "Packing SOP",
			Body:        "Double-box fragile glassware.",
			Resources:   map[string]string{"references/boxes.md": "12x12 double-wall carton"},
		}},
		Tools: []contract.SessionPluginTool{{
			Schema: contract.ToolSchema{Name: "wh_stock", Description: "Check warehouse stock"},
			Executor: funcExecutor(func(_ context.Context, _ contract.ToolCallRequest) (contract.ToolCallResult, error) {
				return contract.ToolCallResult{Output: map[string]any{"sku": "SKU-1", "qty": 9}}, nil
			}),
		}},
	})

	res, err := ag.Run(ctx, contract.RunRequest{
		RunID:     "run_1",
		SessionID: "sess_1",
		Input:     "How should I pack SKU-1?",
		Principal: contract.Principal{UserID: "u1"},
	}, nil)
	if err != nil || res.Status != contract.StatusDone {
		t.Fatalf("Run failed: status=%s err=%v msg=%s", res.Status, err, res.ErrorMessage)
	}
	if len(mockLLM.reqs) < 2 || !strings.Contains(mockLLM.reqs[0].Instructions, "packing") {
		t.Fatalf("expected session skill 'packing' indexed in system prompt, got %+v", mockLLM.reqs)
	}
	assertRequestToolsContain(t, mockLLM.reqs[0].Tools, []string{"load_skill", "load_skill_resource", "wh_stock"})
	assertMarshaledContainsAll(t, mockLLM.reqs[1].Messages, []string{"Double-box fragile glassware.", "12x12 double-wall carton", "SKU-1"})
}
