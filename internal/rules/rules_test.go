// Tests what the rules allow, block and send for approval, and how they count tokens.
package rules

import (
	"context"
	"testing"

	"harnest.dev/harnest/internal/agentir"
	"harnest.dev/harnest/internal/goruntime/contract"
)

// TestBridgeUsageLifetime keeps counters only for runs that used tokens and have not ended.
func TestBridgeUsageLifetime(t *testing.T) {
	cap := 12
	e := NewEvaluator(&agentir.RulesSpec{Models: &agentir.ModelRulesSpec{TokenBudget: &agentir.TokenBudgetSpec{MaxTotalTokens: &cap}}})
	hooks := e.AsHookExecutor()
	for range 2 {
		e.CheckModel("openai", "gpt-4o", "r")
		// Checking permissions alone must never allocate a run counter.
		if len(e.usage) != 0 {
			t.Fatal("empty usage retained")
		}
		req := contract.HookRequest{Phase: contract.PhaseAfterModel, InvocationID: "r", Payload: map[string]any{"input_tokens": 6, "output_tokens": 2}}
		for i := range 2 {
			resp, err := hooks.RunPhase(context.Background(), req)
			// The strict cap is crossed on exactly the second response.
			if err != nil || (resp.Error != "") != (i == 1) {
				t.Fatalf("step %d unexpected usage decision: %s %v", i, resp.Error, err)
			}
		}
		// A reused run ID must never inherit usage from a finished run.
		if e.Forget("r"); len(e.usage) != 0 {
			t.Error("usage survived the run")
		}
	}
}

// TestEvaluatorRules checks tool, model and token decisions together.
func TestEvaluatorRules(t *testing.T) {
	limit := 100
	spec := &agentir.RulesSpec{
		Tools: &agentir.ToolRulesSpec{
			Allow:           []string{"read_*", "pay_*"},
			Deny:            []agentir.ToolRule{{Tools: []string{"read_secret*"}}},
			RequireApproval: []agentir.ToolRule{{Tools: []string{"pay_*"}, Message: "Approve payment", OnDeny: "end_run"}},
		},
		Models: &agentir.ModelRulesSpec{
			AllowedProviders: []string{"openai"},
			AllowedModels:    []string{"gpt-4o*"},
			TokenBudget:      &agentir.TokenBudgetSpec{MaxTotalTokens: &limit},
		},
	}
	ev := NewEvaluator(spec)
	assertToolDecisions(t, ev)
	assertModelDecisions(t, ev)
	if sum := Summarize(spec); sum.ToolRules != 4 || sum.ModelRules != 3 || Summarize(nil) != nil {
		t.Fatalf("unexpected summary: %+v", sum)
	}
}

// assertToolDecisions checks allow, deny-overrides-allow, approval, and allowlist enforcement.
func assertToolDecisions(t *testing.T, ev *Evaluator) {
	t.Helper()
	if d := ev.CheckTool("read_doc"); d.Decision != DecisionAllow {
		t.Fatalf("expected read_doc allow, got %+v", d)
	}
	if d := ev.CheckTool("read_secret_key"); d.Decision != DecisionDeny {
		t.Fatalf("expected deny to override allow, got %+v", d)
	}
	if d := ev.CheckTool("pay_invoice"); d.Decision != DecisionRequireApproval || d.OnDeny != "end_run" {
		t.Fatalf("expected require_approval with end_run, got %+v", d)
	}
	if d := ev.CheckTool("exec_shell"); d.Decision != DecisionDeny {
		t.Fatalf("expected unlisted tool denied by allowlist, got %+v", d)
	}
}

// assertModelDecisions checks allowed providers and models, and the token budget.
func assertModelDecisions(t *testing.T, ev *Evaluator) {
	t.Helper()
	if d := ev.CheckModel("openai", "gpt-4o-mini", "r1"); d.Decision != DecisionAllow {
		t.Fatalf("expected allowed model, got %+v", d)
	}
	for provider, model := range map[string]string{"other": "gpt-4o", "openai": "gpt-3"} {
		if d := ev.CheckModel(provider, model, "r1"); d.Decision != DecisionDeny {
			t.Fatalf("%s/%s must be blocked", provider, model)
		}
	}
	if d := ev.RecordModelUsage("r1", 60, 50); d.Decision != DecisionDeny {
		t.Fatalf("expected token budget deny, got %+v", d)
	}
}

// TestStricterDenyRuleWins checks that ending the run beats telling the model, in either order.
func TestStricterDenyRuleWins(t *testing.T) {
	soft := agentir.ToolRule{Tools: []string{"wipe_*"}, Message: "Ask an admin"}
	hard := agentir.ToolRule{Tools: []string{"wipe_ledger"}, Message: "Never wipe the ledger", OnDeny: "end_run"}
	for _, deny := range [][]agentir.ToolRule{{soft, hard}, {hard, soft}} {
		ev := NewEvaluator(&agentir.RulesSpec{Tools: &agentir.ToolRulesSpec{Deny: deny}})
		if d := ev.CheckTool("wipe_ledger"); d.OnDeny != "end_run" || d.Reason != hard.Message {
			t.Fatalf("unexpected decision %+v", d)
		}
		if d := ev.CheckTool("wipe_cache"); d.OnDeny != "tell_model" || d.Reason != soft.Message {
			t.Fatalf("unexpected decision %+v", d)
		}
	}
}
