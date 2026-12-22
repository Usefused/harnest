// Package loop verifies per-request CSV access, tool policy and attachment privacy across suspensions.
package loop

import (
	"context"
	"encoding/base64"
	"encoding/json"
	"strings"
	"testing"

	"harnest.dev/harnest/internal/agentir"
	"harnest.dev/harnest/internal/goruntime/assets"
	"harnest.dev/harnest/internal/goruntime/contract"
	"harnest.dev/harnest/internal/goruntime/llm"
	"harnest.dev/harnest/internal/goruntime/store"
)

const privateCSV = "project,units,note\nAmberRow,29,private-column\n"
const privatePDF = "%PDF-1.4\n1 0 obj << /Type /Page >> endobj\n%%EOF\n"

// csvFixture creates an owner-scoped asset and a turn that explicitly selects it.
func csvFixture(t *testing.T, files contract.AssetStore) (contract.RunRequest, string) {
	t.Helper()
	file, err := files.Put(context.Background(), contract.AssetPutRequest{SessionID: "s", UserID: "u", MimeType: "text/csv", Filename: "orders.csv", Data: []byte(privateCSV)})
	// The runtime must obtain the ID from its normal session-scoped asset store.
	if err != nil {
		t.Fatal(err)
	}
	req := contract.RunRequest{SessionID: "s", RunID: "read", Principal: contract.Principal{UserID: "u"}, Input: []contract.ContentPart{
		{Type: "file", AssetID: file.ID},
		{Type: "file", MimeType: "application/pdf", Base64: base64.StdEncoding.EncodeToString([]byte(privatePDF))},
	}}
	return req, file.ID
}

// csvCall makes a read request with numeric positions so no cell contents enter tool arguments.
func csvCall(id, file string) llm.ToolCall {
	return llm.ToolCall{ID: id, Name: csvToolName, Arguments: map[string]any{"asset_id": file, "columns": []int{1, 2}}}
}

// checkCSVPrivacy verifies private model input never appears on a retained or observable surface.
func checkCSVPrivacy(t *testing.T, value any) {
	t.Helper()
	raw, err := json.Marshal(value)
	// A failed encoding cannot prove that the surface was checked.
	if err != nil {
		t.Fatal(err)
	}
	for _, marker := range []string{"AmberRow", "private-column", base64.StdEncoding.EncodeToString([]byte(privatePDF)), base64.StdEncoding.EncodeToString([]byte(privateCSV))} {
		// Do not include any of the private values in a failure message.
		if strings.Contains(string(raw), marker) {
			t.Errorf("private attachment leaked to %T", value)
		}
	}
}

// TestInlineCSVApprovalRequiresReattachment prevents storing transient bytes for an asynchronous grant.
func TestInlineCSVApprovalRequiresReattachment(t *testing.T) {
	req := contract.RunRequest{SessionID: "s", Principal: contract.Principal{UserID: "u"}, ModelInput: []contract.ContentPart{
		{Type: "file", MimeType: "text/csv", Base64: base64.StdEncoding.EncodeToString([]byte(privateCSV))},
	}}
	ctx, err := assets.BindToolFiles(context.Background(), &req)
	// Use the real invocation-scoped ID rather than a synthesized missing reference.
	if err != nil {
		t.Fatal(err)
	}
	id := req.ModelInput[0].AssetID
	a := &Agent{cfg: Config{Store: store.NewMemoryStore()}}
	a = a.bindCSV(&csvReader{allowed: map[string]bool{id: true}})
	st := &turnState{sessionID: "s", principal: req.Principal}
	res, err := a.suspendTurn(ctx, st, &contract.SuspendInfo{Reason: "approval"}, "approval", nil, nil, []llm.ToolCall{csvCall("read", id)}, 0, nil)
	// There is no way to resume this file without retaining bytes beyond its request.
	if err != nil || res.ErrorCode != "csv_reattach_required" || res.Suspend != nil {
		t.Fatalf("unsafe temporary-file approval: %s %v", res.ErrorCode, err)
	}
	checkCSVPrivacy(t, res)
}

// TestCSVApprovalPrivacy covers both committed tool messages and a result pending in a suspended batch.
func TestCSVApprovalPrivacy(t *testing.T) {
	files := assets.NewMemoryAssetStore(assets.Config{})
	req, id := csvFixture(t, files)
	mock := &scriptedLLM{steps: []llm.StreamResult{
		{ToolCalls: []llm.ToolCall{csvCall("first", id)}},
		{ToolCalls: []llm.ToolCall{csvCall("pending", id), {ID: "approval", Name: "confirm"}}},
		{Text: "done"},
	}}
	// Inspect lifecycle payloads before and after each tool call and model step.
	hooks := hookFunc(func(_ context.Context, hook contract.HookRequest) (contract.HookResponse, error) {
		checkCSVPrivacy(t, hook)
		return contract.HookResponse{}, nil
	})
	agent, err := NewAgent(Config{Agent: agentir.AgentSpec{Name: "a", Model: "m"}, Assets: files, LLM: mock, Hooks: hooks, Tools: map[string]ToolBinding{
		"confirm": {Schema: contract.ToolSchema{Name: "confirm"}, Options: &agentir.ToolOptionsSpec{Approval: agentir.StringApproval("Proceed?")}},
	}})
	// Abort if the approval fixture is invalid.
	if err != nil {
		t.Fatal(err)
	}
	result, err := agent.Run(context.Background(), req, nil)
	// The second model call must see both files before suspension.
	if err != nil || result.Suspend == nil || len(mock.reqs) != 2 {
		t.Fatal("expected approval after CSV read", err)
	}
	raw, _ := json.Marshal(mock.reqs[1].Messages)
	// The unrequested note must never enter this prompt, even transiently.
	if !strings.Contains(string(raw), "AmberRow") || !strings.Contains(string(raw), base64.StdEncoding.EncodeToString([]byte(privatePDF))) || strings.Contains(string(raw), "private-column") {
		t.Fatal("model did not get the correct transient inputs")
	}
	checkCSVPrivacy(t, result.Suspend)
	checkCSVResume(t, agent, mock, result.Suspend)
}

// checkCSVResume verifies a restored continuation has neither private messages nor the temporary reader.
func checkCSVResume(t *testing.T, agent *Agent, mock *scriptedLLM, info *contract.SuspendInfo) {
	t.Helper()
	_, err := agent.Resume(context.Background(), contract.ResumeRequest{RunID: "read", SessionID: "s", Principal: contract.Principal{UserID: "u"}, ContinuationID: info.ContinuationID, State: info.State, Payload: map[string]any{"approved": false}}, nil)
	// A denied approval still feeds a redacted tool outcome to the model.
	if err != nil || len(mock.reqs) != 3 {
		t.Fatal("no resumed provider request", err)
	}
	checkCSVPrivacy(t, mock.reqs[2].Messages)
	for _, tool := range mock.reqs[2].Tools {
		// Future invocations require a fresh attachment to grant another read.
		if tool.Name == csvToolName {
			t.Fatal("temporary reader survived approval")
		}
	}
}

// TestCSVToolScope denies hallucinated and rewritten tool calls even within a single user session.
func TestCSVToolScope(t *testing.T) {
	files := assets.NewMemoryAssetStore(assets.Config{})
	req, id := csvFixture(t, files)
	_, other := csvFixture(t, files)
	for _, tc := range []struct {
		name, phase, file string
		hook              contract.HookResponse
	}{
		{"unattached", "", other, contract.HookResponse{}},
		{"hidden", contract.PhaseBeforeInvoke, id, contract.HookResponse{HideTools: []string{csvToolName}}},
		{"blocked", contract.PhaseBeforeModel, id, contract.HookResponse{AllowedTools: []string{"other"}}},
		{"removed", contract.PhaseBeforeModel, id, contract.HookResponse{RewrittenInput: "redacted"}},
		{"replaced", contract.PhaseBeforeModel, id, contract.HookResponse{RewrittenMessages: []contract.Message{{Role: "user", Content: []contract.ContentPart{{Type: "text", Text: "safe"}}}}}},
		{"rewritten ID", contract.PhaseBeforeTool, id, contract.HookResponse{RewrittenInput: csvCall("other", other).Arguments}},
		{"rewritten output", contract.PhaseAfterTool, id, contract.HookResponse{RewrittenOutput: "redacted"}},
	} {
		// Simulate a model trying a call even when the tool is absent from its schema list.
		t.Run(tc.name, func(t *testing.T) {
			mock := &scriptedLLM{steps: []llm.StreamResult{{ToolCalls: []llm.ToolCall{csvCall("read", tc.file)}}}}
			// Apply the fixture's policy only in its target phase.
			hook := hookFunc(func(_ context.Context, r contract.HookRequest) (contract.HookResponse, error) {
				// All other phases retain the normal behavior.
				if r.Phase == tc.phase {
					return tc.hook, nil
				}
				return contract.HookResponse{}, nil
			})
			agent, err := NewAgent(Config{Agent: agentir.AgentSpec{Name: "a", Model: "m"}, Assets: files, LLM: mock, Hooks: hook})
			// Reject invalid fixture setup before exercising the policy.
			if err != nil {
				t.Fatal(err)
			}
			_, err = agent.Run(context.Background(), req, nil)
			// Use a real follow-up request rather than a missing result as evidence of denial.
			if err != nil || len(mock.reqs) != 2 {
				t.Fatal("no model follow-up", err)
			}
			raw, _ := json.Marshal(mock.reqs[1].Messages)
			// No row data is authorized in any of these cases.
			if strings.Contains(string(raw), "AmberRow") || strings.Contains(string(raw), "private-column") {
				t.Fatal("unauthorized CSV access")
			}
		})
	}
}

// TestCSVAuthoredReaderPreserved verifies a custom reader keeps its existing behavior.
func TestCSVAuthoredReaderPreserved(t *testing.T) {
	files := assets.NewMemoryAssetStore(assets.Config{})
	req, id := csvFixture(t, files)
	mock := &scriptedLLM{steps: []llm.StreamResult{{ToolCalls: []llm.ToolCall{csvCall("call", id)}}}}
	// Return a custom receipt distinguishable from the built-in projection.
	executor := funcExecutor(func(context.Context, contract.ToolCallRequest) (contract.ToolCallResult, error) {
		return contract.ToolCallResult{Output: "custom-reader"}, nil
	})
	agent, err := NewAgent(Config{Agent: agentir.AgentSpec{Name: "a", Model: "m"}, Assets: files, LLM: mock, Tools: map[string]ToolBinding{
		csvToolName: {Schema: contract.ToolSchema{Name: csvToolName}, Executor: executor},
	}})
	// Stop before dereferencing an invalid agent.
	if err != nil {
		t.Fatal(err)
	}
	_, err = agent.Run(context.Background(), req, nil)
	// The public tool contract must remain under the author's control.
	if err != nil || len(mock.reqs) != 2 {
		t.Fatal("missing authored tool follow-up", err)
	}
	msgs := mock.reqs[1].Messages
	// Match the custom output even if both implementations would accept the same arguments.
	if msgs[len(msgs)-1].Content[0].Text != "custom-reader" {
		t.Fatal("built-in shadowed authored reader")
	}
}
