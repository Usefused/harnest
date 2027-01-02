// Package loop examines token accounting, budget reductions, and transcript cleanup.
package loop

import (
	"context"
	"strings"
	"testing"

	"harnest.dev/harnest/internal/agentir"
	"harnest.dev/harnest/internal/goruntime/contract"
	"harnest.dev/harnest/internal/goruntime/llm"
)

// TestTokenReductionRequiresWholeExchanges checks whether a shortened prompt remains a valid conversation.
func TestTokenReductionRequiresWholeExchanges(t *testing.T) {
	step := llm.ToolCall{ID: "c1", Name: "lookup", Arguments: map[string]any{"q": "query"}}
	input := []contract.Message{
		{Role: "user", Content: []contract.ContentPart{{Type: "text", Text: "check the record"}}},
		{Role: "assistant", Content: []contract.ContentPart{buildToolCallPart(step)}},
		{Role: "tool", Name: "lookup", ToolCallID: "c1", Content: []contract.ContentPart{{Type: "text", Text: "result"}}},
	}
	for _, mode := range []string{"truncate", "compact"} {
		policy := &contract.TokenPolicy{MaxInputTokens: 8, OnExceed: mode}
		msgs, _, report, err := applyTokenPolicy(context.Background(), policy, input, nil, "s")
		// Rejecting an impossible reduction is safer than sending an orphaned tool result.
		if err == nil || len(msgs) != 0 {
			t.Errorf("%s accepted an exchange that cannot fit: %v", mode, msgs)
		}
		long := []contract.Message{{Role: "user", Content: []contract.ContentPart{{Type: "text", Text: strings.Repeat("a", 400)}}}}
		_, _, report, err = applyTokenPolicy(context.Background(), policy, long, nil, "s")
		// An explicit error is appropriate when no further content can be removed.
		if err == nil || report.EstimatedInputTokens <= policy.MaxInputTokens {
			t.Errorf("%s returned estimate %d against limit %d", mode, report.EstimatedInputTokens, policy.MaxInputTokens)
		}
	}
}

// TestTokenTrimKeepsValidSuffix drops an entire old batch and preserves the current user input.
func TestTokenTrimKeepsValidSuffix(t *testing.T) {
	pair := []contract.Message{
		{Role: "assistant", Content: []contract.ContentPart{buildToolCallPart(llm.ToolCall{ID: "a", Name: "read"})}},
		{Role: "tool", ToolCallID: "a", Content: []contract.ContentPart{{Type: "text", Text: "result"}}},
		{Role: "user", Content: []contract.ContentPart{{Type: "text", Text: "latest"}}},
	}
	for _, mode := range []string{"truncate", "compact"} {
		policy := &contract.TokenPolicy{MaxInputTokens: 4, OnExceed: mode}
		msgs, _, report, err := applyTokenPolicy(context.Background(), policy, pair, nil, "s")
		// An incomplete suffix would leave a tool result before the user message.
		if err != nil || len(msgs) != 1 || msgs[0].Role != "user" || report.DroppedMessages != 2 || report.EstimatedInputTokens > 4 {
			t.Fatalf("%s trim returned %v %+v %v", mode, msgs, report, err)
		}
	}
}

// TestGovernedToolPreamble excludes intermediate answer text from pending tool checkpoints.
func TestGovernedToolPreamble(t *testing.T) {
	mock := &scriptedLLM{steps: []llm.StreamResult{
		{Text: "provisional", ToolCalls: []llm.ToolCall{{ID: "a", Name: "confirm"}}},
	}}
	// Only the final invocation hook may publish an answer in this fixture.
	hook := hookFunc(func(_ context.Context, req contract.HookRequest) (contract.HookResponse, error) {
		// No provisional assistant text is safe to publish.
		if req.Phase == contract.PhaseAfterInvoke {
			return contract.HookResponse{RewrittenOutput: "approved"}, nil
		}
		return contract.HookResponse{}, nil
	})
	agent, err := NewAgent(Config{Agent: agentir.AgentSpec{Name: "demo", Model: "m"}, LLM: mock, Hooks: hook,
		Tools: map[string]ToolBinding{"confirm": {Schema: contract.ToolSchema{Name: "confirm"}, Options: &agentir.ToolOptionsSpec{Approval: agentir.StringApproval("Confirm?")}}}})
	// A setup error must never masquerade as suppressed output.
	if err != nil {
		t.Fatal(err)
	}
	res, err := agent.Run(context.Background(), contract.RunRequest{RunID: "run", Input: "start"}, nil)
	// Check the full pending state, including both transcript and prompt windows.
	if err != nil || res.Suspend == nil || strings.Contains(stringifyHookValue(res.Suspend), "provisional") {
		t.Fatalf("unsafe tool checkpoint: %v", err)
	}
}

// TestReportActualUsageOverage checks reporting when the model exceeds the actual usage limit.
func TestReportActualUsageOverage(t *testing.T) {
	for _, dryRun := range []bool{false, true} {
		mock := &scriptedLLM{steps: []llm.StreamResult{{Text: "done", Usage: llm.Usage{InputTokens: 25, OutputTokens: 5}}}}
		agent, err := NewAgent(Config{Agent: agentir.AgentSpec{Name: "demo", Model: "m"}, LLM: mock, TokenPolicy: &contract.TokenPolicy{MaxTotalTokens: 20, DryRun: dryRun, OnExceed: "warn"}})
		// Exclude setup failures from the data.
		if err != nil {
			t.Fatal(err)
		}
		var reports []map[string]any
		// Observe every accounting report delivered to the external subscriber.
		capture := func(ev contract.StreamEvent) {
			// Only record token reports.
			if ev.Type == "token.report" {
				reports = append(reports, ev.Data)
			}
		}
		res, err := agent.Run(context.Background(), contract.RunRequest{RunID: "r", Input: "question"}, capture)
		// The subscriber must see an actual usage violation even in warn mode.
		if len(reports) == 0 || reports[len(reports)-1]["exceeded"] != true {
			t.Errorf("missing actual token violation report (dryRun=%t)", dryRun)
		}
		// Warning and dry-run policies continue with the actual counts visible.
		if err != nil || res.Status != contract.StatusDone || len(reports) != 2 || reports[1]["total_tokens"] != 30 {
			t.Errorf("dryRun=%t status=%v events=%v err=%v", dryRun, res.Status, reports, err)
		}
	}
}

// TestDiscardIncompleteToolBatches inspects dangling tool-call recovery for incomplete multi-call batches.
func TestDiscardIncompleteToolBatches(t *testing.T) {
	first := buildToolCallPart(llm.ToolCall{ID: "a", Name: "a"})
	second := buildToolCallPart(llm.ToolCall{ID: "b", Name: "b"})
	assistant := contract.Message{Role: "assistant", Content: []contract.ContentPart{first, second}}
	answered := contract.Message{Role: "tool", Name: "a", ToolCallID: "a", Content: []contract.ContentPart{{Type: "text", Text: "ok"}}}
	secondReply := answered
	secondReply.Name, secondReply.ToolCallID = "b", "b"
	// A complete out-of-order batch is valid and must remain intact.
	if got := sanitizeDanglingToolCalls([]contract.Message{assistant, secondReply, answered}); len(got) != 3 {
		t.Errorf("valid batch was discarded: %v", got)
	}
	duplicate := contract.Message{Role: "assistant", Content: []contract.ContentPart{first, first}}
	missing := contract.Message{Role: "assistant", Content: []contract.ContentPart{{Type: "tool_call"}}}
	for _, input := range [][]contract.Message{{assistant, answered}, {assistant, answered, answered}, {answered}, {duplicate, answered}, {missing, answered}} {
		cleaned := sanitizeDanglingToolCalls(input)
		var roles []string
		for _, msg := range cleaned {
			roles = append(roles, msg.Role+"-"+msg.ToolCallID)
		}
		// An incomplete group cannot be safely replayed in either form.
		if len(cleaned) != 0 {
			t.Errorf("incomplete tool group survived cleanup: %v", roles)
		}
	}
}
