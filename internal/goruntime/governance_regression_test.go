// Package goruntime exercises pack composition, tool binding and cumulative accounting with a deterministic model.
package goruntime

import (
	"context"
	"strings"
	"testing"

	"harnest.dev/harnest/internal/agentir"
	"harnest.dev/harnest/internal/goruntime/contract"
	"harnest.dev/harnest/internal/goruntime/llm"
	"harnest.dev/harnest/internal/governance"
)

// regressionModel counts its calls.
type regressionModel struct{ calls int }

// Stream asks for a single tool on step one and returns an answer on step two.
func (m *regressionModel) Stream(_ context.Context, _ llm.StreamRequest, _ contract.EmitFunc) (llm.StreamResult, error) {
	m.calls++
	result := llm.StreamResult{Usage: llm.Usage{InputTokens: 6, OutputTokens: 2}}
	if m.calls == 1 {
		result.ToolCalls = []llm.ToolCall{{ID: "c1", Name: "echo", Arguments: map[string]any{}}}
	} else {
		result.Text = "complete"
	}
	return result, nil
}

// regressionDoc returns the smallest native chat document with one ordinary tool for comparison.
func regressionDoc() *agentir.Document {
	instr := "NativePack"
	return &agentir.Document{
		APIVersion: agentir.APIVersion, Metadata: agentir.Metadata{Name: "regression"},
		Entrypoint: agentir.Entrypoint{Kind: "agent", ID: "main"},
		Models:     map[string]agentir.ModelSpec{"m": {Provider: "openai", Model: "gpt-4o", APIStyle: "chat_completions"}},
		Agents:     map[string]agentir.AgentSpec{"main": {Name: "main", Model: "m", Instruction: &agentir.InstructionSpec{Inline: &instr}, Tools: []string{"echo"}}},
		Tools:      map[string]agentir.ToolSpec{"echo": {Name: "echo", Runtime: agentir.ToolRuntimeSpec{Kind: "native_go"}}},
		Runtime:    agentir.RuntimeSpec{Python: agentir.PythonRuntimeSpec{Packaging: "none"}},
	}
}

// TestNativePackApprovalAndRunBudget runs default BuildFull under approval requirements and a cumulative budget.
func TestNativePackApprovalAndRunBudget(t *testing.T) {
	for _, which := range []string{"approve", "deny", "budget", "resume_budget"} {
		ctx := context.Background()
		dir := t.TempDir()
		doc := regressionDoc()
		p := &governance.ComposedPolicy{Enforcement: "strict"}
		m := &regressionModel{}
		// Exercise the same cumulative cap across a paused and uninterrupted run.
		if which == "budget" || which == "resume_budget" {
			limit := 12
			p.Models = &agentir.ModelGovernanceSpec{TokenPolicy: &agentir.TokenPolicySpec{MaxTotalTokens: &limit}}
		}
		// The uninterrupted budget case never pauses.
		if which != "budget" {
			p.Tools = &agentir.ToolGovernanceSpec{RequireApproval: []agentir.GovernanceApprovalRule{{Tools: []string{"echo"}}}}
		}
		// Ensure the real application of a policy to the IR succeeds.
		if err := governance.ApplyToDocument(ctx, doc, p, dir); err != nil {
			t.Fatal(err)
		}
		rt, err := BuildFull(ctx, doc, dir, BuildOptions{LLMClient: m, NativeGoTools: map[string]contract.ToolExecutor{"echo": funcTool(regressionEcho)}})
		// Reject build errors independently of a failed run.
		if err != nil {
			t.Fatal(err)
		}
		req := contract.RunRequest{RunID: "r", SessionID: "s", Principal: contract.Principal{UserID: "u"}, Input: "go"}
		res, err := rt.Entrypoint.Run(ctx, req, nil)
		defer rt.Close()
		// The tool must wait for approval, and a hard budget must stop the run.
		checkNativePackPolicy(t, rt.Runtime, which, res, err, m)
	}
}

// checkNativePackPolicy exercises approval grants, denials and resumed token accounting.
func checkNativePackPolicy(t *testing.T, rt *Runtime, which string, res contract.RunResult, err error, m *regressionModel) {
	t.Helper()
	ctx := context.Background()
	// No single step exceeds the budget. The second one takes the run above the total.
	if which != "budget" {
		// Require a real approval before the tool runs.
		if err != nil || res.Suspend == nil || m.calls != 1 {
			t.Fatalf("%s did not wait for approval: %v %v", which, res.Status, err)
		}
		res, err = rt.Entrypoint.Resume(ctx, contract.ResumeRequest{
			RunID: "resumed", SessionID: "s", Principal: contract.Principal{UserID: "u"},
			ContinuationID: res.Suspend.ContinuationID, State: res.Suspend.State,
			Payload: map[string]any{"approved": which != "deny"},
		}, nil)
	}
	assertPackOutcome(t, which, res, err, m)
}

// assertPackOutcome checks the final status and the number of model calls.
func assertPackOutcome(t *testing.T, which string, res contract.RunResult, err error, m *regressionModel) {
	t.Helper()
	// A typed budget failure must reflect both calls including pre-approval usage.
	if strings.HasSuffix(which, "budget") {
		if res.ErrorCode != "token_budget_exceeded" || m.calls != 2 {
			t.Errorf("%s did not reject 16 tokens under a limit of 12: %s %v", which, res.ErrorCode, err)
		}
		return
	}
	// The model answers after an approval and after a denial.
	if err != nil || res.Status != contract.StatusDone || m.calls != 2 {
		t.Errorf("%s: status=%s calls=%d err=%v", which, res.Status, m.calls, err)
	}
}

// regressionEcho returns a simple tool response to require a second model call.
func regressionEcho(_ context.Context, _ contract.ToolCallRequest) (contract.ToolCallResult, error) {
	return contract.ToolCallResult{Output: "ok"}, nil
}

// TestComposeGlobAndLiteralModel checks a concrete model accepted by each allowlist and by their intersection.
func TestComposeGlobAndLiteralModel(t *testing.T) {
	var packs []*governance.LoadedPack
	for name, pat := range map[string]string{"family": "gpt-*", "specific": "gpt-4o"} {
		models := &agentir.ModelGovernanceSpec{AllowedModels: []string{pat}}
		// Each constraint accepts the same concrete model in isolation.
		if err := governance.CheckModelAllowed(models, "openai", "gpt-4o"); err != nil {
			t.Fatal(err)
		}
		packs = append(packs, &governance.LoadedPack{Manifest: governance.PackManifest{Name: name, Governance: &governance.GovernanceSpec{Models: models}}})
	}
	p, err := governance.Compose(packs)
	// Confirm the policy composed before assessing the effective model list.
	if err != nil {
		t.Fatal(err)
	}
	// The intersection must include a model accepted by both packs.
	if err := governance.CheckModelAllowed(p.Models, "openai", "gpt-4o"); err != nil {
		t.Errorf("composed models=%v effective decision=%v", p.Models.AllowedModels, err)
	}
}
