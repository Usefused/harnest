// Package goruntime exercises pack composition, tool binding and cumulative accounting with a deterministic model.
package goruntime

import (
	"context"
	"encoding/json"
	"strings"
	"testing"

	"harnest.dev/harnest/internal/agentir"
	"harnest.dev/harnest/internal/goruntime/contract"
	"harnest.dev/harnest/internal/goruntime/llm"
	"harnest.dev/harnest/internal/governance"
)

type regressionModel struct {
	calls            int
	tool             string
	id               string
	sawSyntheticData bool
}

// Stream asks for a single tool on step one and returns an answer on step two.
func (m *regressionModel) Stream(_ context.Context, req llm.StreamRequest, _ contract.EmitFunc) (llm.StreamResult, error) {
	m.calls++
	result := llm.StreamResult{Usage: llm.Usage{InputTokens: 6, OutputTokens: 2}}
	// Request either the authored test tool or this turn's automatic CSV reader.
	if m.calls == 1 {
		args := map[string]any{}
		// Use the validated identifier for a synthetic CSV.
		if m.tool == "read_csv" {
			args = map[string]any{"asset_id": m.id, "columns": []int{1}}
		}
		result.ToolCalls = []llm.ToolCall{{ID: "c1", Name: m.tool, Arguments: args}}
	} else {
		raw, _ := json.Marshal(req.Messages)
		m.sawSyntheticData = strings.Contains(string(raw), "PrivateCell")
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
	for _, which := range []string{"echo", "read_csv", "deny", "budget", "resume_budget"} {
		ctx := context.Background()
		dir := t.TempDir()
		doc := regressionDoc()
		p := &governance.ComposedPolicy{Enforcement: "strict"}
		m := &regressionModel{tool: which}
		// Exercise the same cumulative cap across a paused and uninterrupted run.
		if which == "budget" || which == "resume_budget" {
			m.tool = "echo"
			limit := 12
			p.Models = &agentir.ModelGovernanceSpec{TokenPolicy: &agentir.TokenPolicySpec{MaxTotalTokens: &limit}}
		}
		// All approval variants except the authored control use the same built-in reader.
		if which == "deny" {
			m.tool = "read_csv"
		}
		// The uninterrupted budget case never pauses.
		if which != "budget" {
			p.Tools = &agentir.ToolGovernanceSpec{RequireApproval: []agentir.GovernanceApprovalRule{{Tools: []string{"echo", "read_csv"}}}}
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
		rec, err := rt.Assets.Put(ctx, contract.AssetPutRequest{SessionID: "s", UserID: "u", MimeType: "text/csv", Filename: "regression.csv", Data: []byte("name\nPrivateCell\n")})
		// Use only the synthetic local file.
		if err != nil {
			t.Fatal(err)
		}
		m.id = rec.ID
		req := contract.RunRequest{RunID: "r", SessionID: "s", Principal: contract.Principal{UserID: "u"}, Input: []contract.ContentPart{{Type: "file", AssetID: m.id}}}
		res, err := rt.Entrypoint.Run(ctx, req, nil)
		defer rt.Close()
		// Both tool paths must respect approval, and a hard budget must stop the run.
		checkNativePackPolicy(t, rt.Runtime, which, res, err, m)
	}
}

// checkNativePackPolicy exercises approval grants, denials and resumed token accounting.
func checkNativePackPolicy(t *testing.T, rt *Runtime, which string, res contract.RunResult, err error, m *regressionModel) {
	t.Helper()
	ctx := context.Background()
	// No single step exceeds the budget. The second one takes the run above the total.
	if which != "budget" {
		// Require a real approval before the model sees any cells.
		if err != nil || res.Suspend == nil || m.calls != 1 || m.sawSyntheticData {
			t.Fatalf("%s did not wait for approval: %v %v", which, res.Status, err)
		}
		assertPrivateCellAbsent(t, rt, res)
		// A rejected approval must leave the original user's pending action usable.
		if which == "read_csv" {
			checkCSVApprovalOwner(t, rt, res.Suspend, m)
		}
		res, err = rt.Entrypoint.Resume(ctx, contract.ResumeRequest{
			RunID: "resumed", SessionID: "s", Principal: contract.Principal{UserID: "u"},
			ContinuationID: res.Suspend.ContinuationID, State: res.Suspend.State,
			Payload: map[string]any{"approved": which != "deny"},
		}, nil)
		assertPrivateCellAbsent(t, rt, res)
	}
	assertPackOutcome(t, which, res, err, m)
}

// checkCSVApprovalOwner refuses another principal before accessing the asset or model.
func checkCSVApprovalOwner(t *testing.T, rt *Runtime, pending *contract.SuspendInfo, m *regressionModel) {
	t.Helper()
	res, _ := rt.Entrypoint.Resume(context.Background(), contract.ResumeRequest{
		RunID: "foreign", SessionID: "s", Principal: contract.Principal{UserID: "other"},
		ContinuationID: pending.ContinuationID, State: pending.State, Payload: map[string]any{"approved": true},
	}, nil)
	// An invalid principal cannot authorize a second inference.
	if res.Status != contract.StatusFailed || m.calls != 1 || m.sawSyntheticData {
		t.Fatalf("approval accepted under a different owner: %s", res.Status)
	}
}

// assertPackOutcome checks the final status and which model calls saw private input.
func assertPackOutcome(t *testing.T, which string, res contract.RunResult, err error, m *regressionModel) {
	t.Helper()
	// A typed budget failure must reflect both calls including pre-approval usage.
	if strings.HasSuffix(which, "budget") {
		if res.ErrorCode != "token_budget_exceeded" || m.calls != 2 {
			t.Errorf("%s did not reject 16 tokens under a limit of 12: %s %v", which, res.ErrorCode, err)
		}
		return
	}
	// Only the approved reader can send file contents to the model.
	if err != nil || res.Status != contract.StatusDone || m.sawSyntheticData != (which == "read_csv") {
		t.Errorf("%s: status=%s data visible=%v err=%v", which, res.Status, m.sawSyntheticData, err)
	}
}

// assertPrivateCellAbsent checks both the checkpoint and the stored history.
func assertPrivateCellAbsent(t *testing.T, rt *Runtime, res contract.RunResult) {
	t.Helper()
	rec, err := rt.Store.GetSession(context.Background(), "s")
	// An absent session cannot prove the privacy guarantee.
	if err != nil || rec == nil {
		t.Fatalf("missing saved session: %v", err)
	}
	raw, err := json.Marshal([]any{res, rec})
	// A tool receipt may identify the file but must never contain its values.
	if err != nil || strings.Contains(string(raw), "PrivateCell") {
		t.Fatalf("unsafe session or approval receipt: %v", err)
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
