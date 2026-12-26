// Package embedded_test exercises built-in skill hooks through the in-process Go SDK bridge.
package embedded_test

import (
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"sync/atomic"
	"testing"

	"github.com/usefused/harnest/sdk/go/harnest"
	"github.com/usefused/harnest/sdk/go/unit"
	"harnest.dev/harnest/embedded"
)

const inspectionID = "repo-inspection"

type inspectionSource struct{ testSkillSource }

// ListSkills exposes a descriptor whose stable ID differs from its display name.
func (inspectionSource) ListSkills(context.Context, string, string, int) (harnest.SkillPage, error) {
	return harnest.SkillPage{Items: []harnest.SkillDescriptor{{ID: inspectionID, Name: "Repo inspection", Description: "Inspect a repository"}}}, nil
}

// LoadSkill supplies real frontmatter for the SDK's decoded tool output.
func (inspectionSource) LoadSkill(_ context.Context, id, _ string) (harnest.SkillDocument, error) {
	return harnest.SkillDocument{Descriptor: harnest.SkillDescriptor{ID: id}, Content: "---\nname: repo-inspection\n---\nUse the repo tool."}, nil
}

// registerInspectionPolicy unlocks repo solely from the private state set by a successful hook.
func registerInspectionPolicy(reg *harnest.Registry) {
	reg.RegisterSkillSource("inspection", inspectionSource{})
	// Each inference must consult persisted state instead of matching skill names in prompt text.
	reg.BeforeModel(func(_ context.Context, mc harnest.ModelContext, req harnest.ModelCallRequest) (harnest.ModelCallRequest, error) {
		// A different session must never inherit a prior skill grant.
		if mc.ServerState["_loaded_skill"] != inspectionID {
			return req.HideTools("repo"), nil
		}
		return req, nil
	})
	// Verify both the SDK input alias and the structured result before saving the gate.
	reg.AfterTool(func(_ context.Context, tc *harnest.ToolHookContext) error {
		// Ordinary tools do not grant access.
		if tc.ToolName != "load_skill" {
			return nil
		}
		output, _ := tc.Output.(map[string]any)
		frontmatter, _ := output["frontmatter"].(map[string]any)
		// Neither a partial hook context nor an unsuccessful lookup may unlock the tool.
		if tc.Input["skill_name"] != inspectionID || output["name"] != inspectionID || frontmatter["name"] != inspectionID {
			return fmt.Errorf("missing skill input or result in AfterTool")
		}
		tc.SetServerStateDelta(map[string]any{"_loaded_skill": inspectionID})
		return nil
	})
}

// TestEmbeddedSkillUnlock verifies visibility on the next model step, a later turn and an unrelated session.
func TestEmbeddedSkillUnlock(t *testing.T) {
	reg := harnest.NewRegistry()
	registerInspectionPolicy(reg)
	var calls, executions atomic.Int32
	gateway := newInspectionGateway(t, &calls)
	// Count actual executions independently from the tool schemas sent to the gateway.
	repo := harnest.Tool("repo", "Inspect the repository.", func(_ *unit.Ctx, _ struct{}) (any, error) {
		executions.Add(1)
		return "inspection completed", nil
	})
	model := harnest.NewModel(harnest.ModelConfig{ID: "default", Provider: "openai", Model: "test-model", BaseURL: gateway.URL + "/v1", APIStyle: harnest.APIStyleChatCompletions, AllowEmptyAPIKey: true})
	agent := harnest.NewAgent(harnest.AgentConfig{Name: "inspection", History: harnest.HistorySession, Instruction: "Inspect a repository.", Model: model, Tools: []*harnest.ToolDef{repo}})
	rt, err := embedded.Start(context.Background(), agent, embedded.Options{Registry: reg, Name: "inspection"})
	// The test exercises real embedded registration and hook dispatch.
	if err != nil {
		t.Fatal(err)
	}
	defer rt.Close()
	for i, session := range []string{"first", "first", "other"} {
		result, err := rt.Run(context.Background(), embedded.RunRequest{RunID: fmt.Sprint("r", i), SessionID: session, UserID: "tester", Input: "Inspect the project."}, nil)
		// A missing tool or a failed hook cannot pass by ending the turn early.
		if err != nil || result.OutputText != "done" {
			t.Fatalf("turn %d: %+v %v", i, result, err)
		}
	}
	// The first turn needs three steps, then each follow-up needs only one.
	if calls.Load() != 5 || executions.Load() != 1 {
		t.Fatalf("model calls=%d repo executions=%d", calls.Load(), executions.Load())
	}
}

// newInspectionGateway checks the actual provider inventory while requesting a skill followed by its gated tool.
func newInspectionGateway(t *testing.T, calls *atomic.Int32) *httptest.Server {
	t.Helper()
	// The provider observes exactly the schema list chosen by the policy for each step.
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		var req struct {
			Stream bool
			Tools  []struct{ Function struct{ Name string } }
		}
		// Reject a broken fixture before inspecting the request.
		if err := json.NewDecoder(r.Body).Decode(&req); err != nil {
			t.Error(err)
			return
		}
		n := calls.Add(1)
		available := map[string]bool{}
		for _, tool := range req.Tools {
			available[tool.Function.Name] = true
		}
		// Require private state to survive the second turn but stay in the original session.
		if !available["load_skill"] || available["repo"] != (n >= 2 && n <= 4) {
			t.Errorf("model step %d received %v", n, available)
		}
		// Deliberately request the gated tool even if omitted to verify execution-time checks too.
		if n <= 2 {
			name, args := "load_skill", `{"skill_name":"repo-inspection"}`
			// The skill must take effect within this same invocation.
			if n == 2 {
				name, args = "repo", "{}"
			}
			call := map[string]any{"index": 0, "id": fmt.Sprint("call", n), "type": "function", "function": map[string]any{"name": name, "arguments": args}}
			writeFakeChatCompletion(w, req.Stream, map[string]any{"role": "assistant", "tool_calls": []any{call}}, "tool_calls")
			return
		}
		writeFakeChatCompletion(w, req.Stream, map[string]any{"role": "assistant", "content": "done"}, "stop")
	}))
	t.Cleanup(srv.Close)
	return srv
}
