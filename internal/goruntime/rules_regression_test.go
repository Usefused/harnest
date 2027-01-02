// Package goruntime exercises rules, tool binding and cumulative accounting with a deterministic model.
package goruntime

import (
	"context"
	"strings"
	"testing"

	"harnest.dev/harnest/internal/agentir"
	"harnest.dev/harnest/internal/goruntime/contract"
	"harnest.dev/harnest/internal/goruntime/llm"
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
	instr := "Help"
	return &agentir.Document{
		APIVersion: agentir.APIVersion, Metadata: agentir.Metadata{Name: "regression"},
		Entrypoint: agentir.Entrypoint{Kind: "agent", ID: "main"},
		Models:     map[string]agentir.ModelSpec{"m": {Provider: "openai", Model: "gpt-4o", APIStyle: "chat_completions"}},
		Agents:     map[string]agentir.AgentSpec{"main": {Name: "main", Model: "m", Instruction: &agentir.InstructionSpec{Inline: &instr}, Tools: []string{"echo"}}},
		Tools:      map[string]agentir.ToolSpec{"echo": {Name: "echo", Runtime: agentir.ToolRuntimeSpec{Kind: "native_go"}}},
		Runtime:    agentir.RuntimeSpec{Python: agentir.PythonRuntimeSpec{Packaging: "none"}},
	}
}

// TestRulesApprovalAndRunBudget runs default BuildFull under approval requirements and a cumulative budget.
func TestRulesApprovalAndRunBudget(t *testing.T) {
	for _, which := range []string{"approve", "deny", "budget", "resume_budget"} {
		ctx := context.Background()
		dir := t.TempDir()
		doc := regressionDoc()
		p := &agentir.RulesSpec{}
		doc.Runtime.Rules = p
		m := &regressionModel{}
		// Exercise the same cumulative cap across a paused and uninterrupted run.
		if which == "budget" || which == "resume_budget" {
			limit := 12
			p.Models = &agentir.ModelRulesSpec{TokenBudget: &agentir.TokenBudgetSpec{MaxTotalTokens: &limit}}
		}
		// The uninterrupted budget case never pauses.
		if which != "budget" {
			p.Tools = &agentir.ToolRulesSpec{RequireApproval: []agentir.ToolRule{{Tools: []string{"echo"}}}}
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
		checkRules(t, rt.Runtime, which, res, err, m)
	}
}

// TestDenyRuleEndsRun checks that a blocked tool never runs, even when the model calls it by name.
func TestDenyRuleEndsRun(t *testing.T) {
	doc := regressionDoc()
	doc.Runtime.Rules = &agentir.RulesSpec{Tools: &agentir.ToolRulesSpec{Deny: []agentir.ToolRule{{Tools: []string{"echo"}, OnDeny: "end_run"}}}}
	ran := false
	echo := funcTool(func(ctx context.Context, call contract.ToolCallRequest) (contract.ToolCallResult, error) {
		ran = true
		return regressionEcho(ctx, call)
	})
	rt, err := BuildFull(context.Background(), doc, t.TempDir(), BuildOptions{LLMClient: &regressionModel{}, NativeGoTools: map[string]contract.ToolExecutor{"echo": echo}})
	if err != nil {
		t.Fatal(err)
	}
	defer rt.Close()
	res, err := rt.Entrypoint.Run(context.Background(), contract.RunRequest{RunID: "r", SessionID: "s", Input: "go"}, nil)
	if err != nil || res.ErrorCode != "policy_denied" || ran {
		t.Fatalf("the rule did not end the run: %+v ran=%v err=%v", res, ran, err)
	}
}

// checkRules exercises approval grants, denials and resumed token accounting.
func checkRules(t *testing.T, rt *Runtime, which string, res contract.RunResult, err error, m *regressionModel) {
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
	assertRulesOutcome(t, which, res, err, m)
}

// assertRulesOutcome checks the final status and the number of model calls.
func assertRulesOutcome(t *testing.T, which string, res contract.RunResult, err error, m *regressionModel) {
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
