// Package loop tests Python-parity TokenPolicy limits, callbacks, reporters, and scoped overrides.
package loop

import (
	"context"
	"errors"
	"strings"
	"testing"

	"harnest.dev/harnest/internal/agentir"
	"harnest.dev/harnest/internal/goruntime/contract"
	"harnest.dev/harnest/internal/goruntime/llm"
)

type tokenPolicyFailLLM struct{}

func (tokenPolicyFailLLM) Stream(_ context.Context, _ llm.StreamRequest, _ contract.EmitFunc) (llm.StreamResult, error) {
	return llm.StreamResult{}, errors.New("upstream failure")
}

func tokenPolicyTestMessages() []contract.Message {
	return []contract.Message{
		{Role: "user", Content: []contract.ContentPart{{Type: "text", Text: "hello token policy"}}},
	}
}

func hasTokenAction(actions []string, target string) bool {
	for _, action := range actions {
		if action == target {
			return true
		}
	}
	return false
}

// TestTokenPolicyParityMaxModelCalls verifies per-agent counting, blocking, observe-only mode, and loop resets.
func TestTokenPolicyParityMaxModelCalls(t *testing.T) {
	policy := &contract.TokenPolicy{MaxModelCalls: 2}
	ctx := contract.WithTokenPolicyScope(context.Background(), policy, "")
	msgs := tokenPolicyTestMessages()
	for i := 1; i <= 2; i++ {
		_, _, rep, err := applyTokenPolicyForAgent(ctx, policy, msgs, nil, "agent", "s")
		if err != nil || rep.ModelCalls != i || rep.Exceeded {
			t.Fatalf("call %d: rep=%+v err=%v", i, rep, err)
		}
	}
	checkBlockedCall(t, ctx, policy, msgs)
	if got := contract.TokenBudgetStateFromContext(ctx).Calls("agent"); got != 2 {
		t.Fatalf("rejected attempt consumed reservation: calls=%d", got)
	}
	_, _, otherRep, otherErr := applyTokenPolicyForAgent(ctx, policy, msgs, nil, "other", "s")
	if otherErr != nil || otherRep.ModelCalls != 1 {
		t.Fatalf("expected per-agent independent budget, got rep=%+v err=%v", otherRep, otherErr)
	}

	checkLoopStopsAtCallLimit(t)

	checkObservedCallLimit(t, msgs)

	checkCallLimitNeedsState(t, msgs)
}

// checkBlockedCall makes the call that is over the limit.
func checkBlockedCall(t *testing.T, ctx context.Context, policy *contract.TokenPolicy, msgs []contract.Message) {
	t.Helper()
	var observed contract.TokenReport
	policy.Observer = func(_ context.Context, report contract.TokenReport) { observed = report }
	_, _, rep, err := applyTokenPolicyForAgent(ctx, policy, msgs, nil, "agent", "s")
	var budgetErr *contract.TokenBudgetExceededError
	if !errors.As(err, &budgetErr) || budgetErr.Kind != "model_calls" || budgetErr.Limit != 2 || budgetErr.Actual != 3 {
		t.Fatalf("expected model_calls budget error, got %T %v", err, err)
	}
	checkBlockedReports(t, observed, rep)
}

// checkBlockedReports checks what the caller and the observer are told.
func checkBlockedReports(t *testing.T, observed contract.TokenReport, rep contract.TokenReport) {
	t.Helper()
	if !rep.Exceeded || rep.ModelCalls != 3 || rep.Phase != "blocked" || !hasTokenAction(rep.Actions, "max_model_calls_exceeded") {
		t.Fatalf("unexpected blocked report: %+v", rep)
	}
	if observed.Phase != "blocked" || observed.ModelCalls != 3 || !observed.Exceeded {
		t.Fatalf("unexpected blocked observer report: %+v", observed)
	}
}

// checkCallLimitNeedsState applies a call limit without a run to count in.
func checkCallLimitNeedsState(t *testing.T, msgs []contract.Message) {
	t.Helper()
	// max_model_calls without invocation or scope state is a policy configuration error.
	if _, _, _, err := applyTokenPolicy(context.Background(), &contract.TokenPolicy{MaxModelCalls: 1}, msgs, nil, "s"); err == nil {
		t.Fatalf("expected TokenPolicyError without invocation state")
	} else {
		var policyErr *contract.TokenPolicyError
		if !errors.As(err, &policyErr) {
			t.Fatalf("expected TokenPolicyError, got %T %v", err, err)
		}
	}
}

// checkObservedCallLimit exceeds a limit that only reports.
func checkObservedCallLimit(t *testing.T, msgs []contract.Message) {
	t.Helper()
	// Observe-only mode reports violations without blocking dispatch.
	observeOnly := &contract.TokenPolicy{MaxModelCalls: 1, Enforce: contract.Bool(false)}
	observeCtx := contract.WithTokenPolicyScope(context.Background(), observeOnly, "")
	_, _, firstRep, firstErr := applyTokenPolicyForAgent(observeCtx, observeOnly, msgs, nil, "agent", "s")
	_, _, secondRep, secondErr := applyTokenPolicyForAgent(observeCtx, observeOnly, msgs, nil, "agent", "s")
	if firstErr != nil || secondErr != nil || firstRep.Exceeded || !secondRep.Exceeded || secondRep.ModelCalls != 2 {
		t.Fatalf("observe-only calls: first=%+v/%v second=%+v/%v", firstRep, firstErr, secondRep, secondErr)
	}
	if !hasTokenAction(secondRep.Actions, "max_model_calls_exceeded") {
		t.Fatalf("expected model call action in observe-only report: %+v", secondRep)
	}
}

// checkLoopStopsAtCallLimit runs an agent whose second model call is over the limit.
func checkLoopStopsAtCallLimit(t *testing.T) {
	t.Helper()
	// A full loop counts every model step in one run and stops before the second dispatch.
	mock := &scriptedLLM{steps: []llm.StreamResult{{ToolCalls: []llm.ToolCall{{ID: "c1", Name: "noop"}}}}}
	agent, err := NewAgent(Config{
		Agent:       agentir.AgentSpec{Name: "limited", Model: "m"},
		LLM:         mock,
		TokenPolicy: &contract.TokenPolicy{MaxModelCalls: 1},
		Tools: map[string]ToolBinding{
			"noop": {
				Schema: contract.ToolSchema{Name: "noop"},
				Executor: funcExecutor(func(_ context.Context, _ contract.ToolCallRequest) (contract.ToolCallResult, error) {
					return contract.ToolCallResult{Output: "ok"}, nil
				}),
			},
		},
	})
	if err != nil {
		t.Fatalf("NewAgent: %v", err)
	}
	res, runErr := agent.Run(context.Background(), contract.RunRequest{RunID: "r1", Input: "go"}, nil)
	if runErr == nil || res.Status != contract.StatusFailed || res.ErrorCode != "token_budget_exceeded" {
		t.Fatalf("expected token_budget_exceeded failure, got res=%+v err=%v", res, runErr)
	}
	if len(mock.reqs) != 1 {
		t.Fatalf("expected blocked model call before dispatch, got %d requests", len(mock.reqs))
	}
}

// TestTokenPolicyParityContextWindowReserve verifies context_window reserves max(reserve, max_output) capacity.
func TestTokenPolicyParityContextWindowReserve(t *testing.T) {
	fixedCount := func(_ context.Context, _ []contract.Message, _ []contract.ToolSchema) (contract.TokenCount, error) {
		return contract.TokenCount{Tokens: 100, Estimated: false}, nil
	}
	msgs := tokenPolicyTestMessages()
	policy := &contract.TokenPolicy{ContextWindow: 120, ReserveOutputTokens: 25, CountTokens: fixedCount}
	_, _, rep, err := applyTokenPolicyForAgent(context.Background(), policy, msgs, nil, "agent", "s")
	var budgetErr *contract.TokenBudgetExceededError
	if !errors.As(err, &budgetErr) || budgetErr.Kind != "context_window" || budgetErr.Limit != 120 || budgetErr.Actual != 125 {
		t.Fatalf("expected context_window budget error for 100+25 > 120, got %T %v", err, err)
	}
	if !rep.Exceeded || rep.ContextWindow != 120 || rep.ReserveOutputTokens != 25 || !hasTokenAction(rep.Actions, "max_context_window_exceeded") {
		t.Fatalf("unexpected context report: %+v", rep)
	}
	checkReserveBoundary(t, fixedCount, msgs)
}

// checkReserveBoundary fills the window exactly and by one token too many.
func checkReserveBoundary(t *testing.T, fixedCount func(_ context.Context, _ []contract.Message, _ []contract.ToolSchema) (contract.TokenCount, error), msgs []contract.Message) {
	t.Helper()
	if _, _, _, err := applyTokenPolicyForAgent(context.Background(), &contract.TokenPolicy{ContextWindow: 120, ReserveOutputTokens: 20, CountTokens: fixedCount}, msgs, nil, "agent", "s"); err != nil {
		t.Fatalf("expected 100+20 <= 120 to pass, got %v", err)
	}
	// Python uses max(reserve_output_tokens, max_output_tokens) for the context reservation.
	if _, _, _, err := applyTokenPolicyForAgent(context.Background(), &contract.TokenPolicy{ContextWindow: 120, MaxOutputTokens: 21, CountTokens: fixedCount}, msgs, nil, "agent", "s"); err == nil {
		t.Fatalf("expected max_output_tokens=21 reservation to fail at 100+21 > 120")
	}
	if _, _, _, err := applyTokenPolicyForAgent(context.Background(), &contract.TokenPolicy{ContextWindow: 120, MaxOutputTokens: 20, CountTokens: fixedCount}, msgs, nil, "agent", "s"); err != nil {
		t.Fatalf("expected max_output_tokens=20 reservation to pass at 100+20 = 120, got %v", err)
	}
}

// TestTokenPolicyParityCustomCountTokens verifies custom counters drive estimates, provenance, and failures.
func TestTokenPolicyParityCustomCountTokens(t *testing.T) {
	calls := 0
	var receivedTools []contract.ToolSchema
	policy := &contract.TokenPolicy{
		MaxInputTokens: 50,
		CountTokens: func(_ context.Context, msgs []contract.Message, tools []contract.ToolSchema) (contract.TokenCount, error) {
			calls++
			receivedTools = tools
			if len(msgs) == 0 {
				t.Fatalf("count_tokens received no messages")
			}
			return contract.TokenCount{Tokens: 60, Estimated: false}, nil
		},
	}
	tools := []contract.ToolSchema{{Name: "lookup"}}
	_, _, rep, err := applyTokenPolicy(context.Background(), policy, tokenPolicyTestMessages(), tools, "s")
	var budgetErr *contract.TokenBudgetExceededError
	if !errors.As(err, &budgetErr) || budgetErr.Kind != "input" || budgetErr.Limit != 50 || budgetErr.Actual != 60 {
		t.Fatalf("expected custom counted input budget error, got %T %v", err, err)
	}
	checkCounterUse(t, calls, receivedTools, rep)
	checkCounterProblems(t)
}

// checkCounterUse checks what the counter received and how its result is reported.
func checkCounterUse(t *testing.T, calls int, receivedTools []contract.ToolSchema, rep contract.TokenReport) {
	t.Helper()
	if calls != 1 || len(receivedTools) != 1 || receivedTools[0].Name != "lookup" {
		t.Fatalf("custom counter usage: calls=%d tools=%+v", calls, receivedTools)
	}
	if rep.EstimatedInputTokens != 60 || rep.InputTokensEstimated {
		t.Fatalf("expected exact custom count provenance, got %+v", rep)
	}
}

// checkCounterProblems uses the built-in estimate and counters that fail.
func checkCounterProblems(t *testing.T) {
	t.Helper()
	// Default estimator remains flagged as estimated when no custom counter is configured.
	_, _, defaultRep, err := applyTokenPolicy(context.Background(), &contract.TokenPolicy{}, tokenPolicyTestMessages(), nil, "s")
	if err != nil || !defaultRep.InputTokensEstimated || defaultRep.EstimatedInputTokens <= 0 {
		t.Fatalf("expected built-in estimate provenance, got rep=%+v err=%v", defaultRep, err)
	}
	// Counter errors and negative counts must abort before dispatch.
	failPolicy := &contract.TokenPolicy{CountTokens: func(_ context.Context, _ []contract.Message, _ []contract.ToolSchema) (contract.TokenCount, error) {
		return contract.TokenCount{}, errors.New("counter unavailable")
	}}
	if _, _, _, err := applyTokenPolicy(context.Background(), failPolicy, tokenPolicyTestMessages(), nil, "s"); err == nil || !strings.Contains(err.Error(), "count_tokens") {
		t.Fatalf("expected count_tokens error, got %v", err)
	}
	negativePolicy := &contract.TokenPolicy{CountTokens: func(_ context.Context, _ []contract.Message, _ []contract.ToolSchema) (contract.TokenCount, error) {
		return contract.TokenCount{Tokens: -1}, nil
	}}
	if _, _, _, err := applyTokenPolicy(context.Background(), negativePolicy, tokenPolicyTestMessages(), nil, "s"); err == nil {
		t.Fatalf("expected negative token count error")
	}
}

// TestTokenPolicyParityObserverReports verifies before/blocked/after/error observer phases and observation opt-out.
func TestTokenPolicyParityObserverReports(t *testing.T) {
	msgs := tokenPolicyTestMessages()
	checkBlockedReport(t, msgs)

	checkBeforeReport(t, msgs)

	checkLoopReports(t)

	checkErrorReport(t)

	// Observe=false suppresses observer callbacks without disabling enforcement.
	suppressed := 0
	optOut := &contract.TokenPolicy{
		Observer: func(_ context.Context, _ contract.TokenReport) { suppressed++ },
		Observe:  contract.Bool(false),
	}
	if _, _, _, err := applyTokenPolicy(context.Background(), optOut, msgs, nil, "s"); err != nil || suppressed != 0 {
		t.Fatalf("Observe=false should suppress observer: calls=%d err=%v", suppressed, err)
	}
}

// checkErrorReport reports a call that fails.
func checkErrorReport(t *testing.T) {
	t.Helper()
	var errorReports []contract.TokenReport
	errPolicy := &contract.TokenPolicy{Observer: func(_ context.Context, report contract.TokenReport) { errorReports = append(errorReports, report) }}
	errAgent, err := NewAgent(Config{
		Agent:       agentir.AgentSpec{Name: "oberr", Model: "m"},
		LLM:         tokenPolicyFailLLM{},
		TokenPolicy: errPolicy,
	})
	if err != nil {
		t.Fatalf("NewAgent error case: %v", err)
	}
	if _, err := errAgent.Run(context.Background(), contract.RunRequest{RunID: "re", Input: "hi"}, nil); err == nil {
		t.Fatalf("expected upstream failure")
	}
	if len(errorReports) != 2 || errorReports[0].Phase != "before" || errorReports[1].Phase != "error" {
		t.Fatalf("expected before+error observer reports, got %+v", errorReports)
	}
}

// checkLoopReports reports a whole run, with the usage of the model.
func checkLoopReports(t *testing.T) {
	t.Helper()
	var loopReports []contract.TokenReport
	loopPolicy := &contract.TokenPolicy{
		MaxInputTokens:  1000,
		MaxOutputTokens: 100,
		Observer:        func(_ context.Context, report contract.TokenReport) { loopReports = append(loopReports, report) },
	}
	mock := &scriptedLLM{steps: []llm.StreamResult{{Text: "done", Usage: llm.Usage{InputTokens: 12, OutputTokens: 4, CachedTokens: 3}}}}
	agent, err := NewAgent(Config{
		Agent:       agentir.AgentSpec{Name: "obs", Model: "m"},
		LLM:         mock,
		TokenPolicy: loopPolicy,
	})
	if err != nil {
		t.Fatalf("NewAgent: %v", err)
	}
	res, err := agent.Run(context.Background(), contract.RunRequest{RunID: "r", Input: "hi"}, nil)
	if err != nil || res.Status != contract.StatusDone {
		t.Fatalf("observer run failed: res=%+v err=%v", res, err)
	}
	checkUsageReport(t, loopReports)
}

// checkUsageReport checks the two reports of a run.
func checkUsageReport(t *testing.T, loopReports []contract.TokenReport) {
	t.Helper()
	if len(loopReports) != 2 || loopReports[0].Phase != "before" || loopReports[1].Phase != "after" {
		t.Fatalf("expected before+after observer reports, got %+v", loopReports)
	}
	after := loopReports[1]
	if after.AgentName != "obs" || after.InputTokens != 12 || after.OutputTokens != 4 || after.TotalTokens != 16 || after.CachedInputTokens != 3 || after.MaxOutputTokens != 100 {
		t.Fatalf("unexpected after observer report: %+v", after)
	}
}

// checkBeforeReport reports a call before it is made.
func checkBeforeReport(t *testing.T, msgs []contract.Message) {
	t.Helper()
	var beforeReports []contract.TokenReport
	beforePolicy := &contract.TokenPolicy{
		MaxInputTokens: 1000,
		Observer:       func(_ context.Context, report contract.TokenReport) { beforeReports = append(beforeReports, report) },
	}
	beforeCtx := contract.WithTokenPolicyScope(context.Background(), beforePolicy, "")
	if _, _, _, err := applyTokenPolicyForAgent(beforeCtx, beforePolicy, msgs, nil, "obs", "s"); err != nil {
		t.Fatalf("expected before report success: %v", err)
	}
	if len(beforeReports) != 1 || beforeReports[0].Phase != "before" || beforeReports[0].AgentName != "obs" || beforeReports[0].ModelCalls != 1 {
		t.Fatalf("unexpected before observer reports: %+v", beforeReports)
	}
}

// checkBlockedReport reports a blocked call.
func checkBlockedReport(t *testing.T, msgs []contract.Message) {
	t.Helper()
	var blockedReports []contract.TokenReport
	blockedPolicy := &contract.TokenPolicy{
		MaxInputTokens: 1,
		Observer:       func(_ context.Context, report contract.TokenReport) { blockedReports = append(blockedReports, report) },
	}
	blockedCtx := contract.WithTokenPolicyScope(context.Background(), blockedPolicy, "")
	if _, _, _, err := applyTokenPolicyForAgent(blockedCtx, blockedPolicy, msgs, nil, "obs", "s"); err == nil {
		t.Fatalf("expected blocked input policy error")
	}
	if len(blockedReports) != 1 || blockedReports[0].Phase != "blocked" || !blockedReports[0].Exceeded || blockedReports[0].AgentName != "obs" {
		t.Fatalf("unexpected blocked observer reports: %+v", blockedReports)
	}
}

// TestTokenPolicyParityScopedOverrides verifies scope-wide, agent-specific, disable, and base-enabled behavior.
func TestTokenPolicyParityScopedOverrides(t *testing.T) {
	base := &contract.TokenPolicy{MaxInputTokens: 100}
	override := &contract.TokenPolicy{MaxInputTokens: 10}
	if got := contract.ResolveTokenPolicy(context.Background(), base, "a"); got != base {
		t.Fatalf("expected base policy, got %+v", got)
	}
	ctx := contract.WithTokenPolicyScope(context.Background(), override, "")
	if got := contract.ResolveTokenPolicy(ctx, base, "a"); got != override {
		t.Fatalf("expected scope-wide override, got %+v", got)
	}
	agentCtx := contract.WithTokenPolicyScope(ctx, nil, "a")
	if got := contract.ResolveTokenPolicy(agentCtx, base, "a"); got != nil {
		t.Fatalf("expected agent-specific nil override to disable policy, got %+v", got)
	}
	if got := contract.ResolveTokenPolicy(agentCtx, base, "b"); got != override {
		t.Fatalf("expected other agent to keep scope-wide override, got %+v", got)
	}
	// Agent-specific overrides win over newer scope-wide entries, matching Python mapping semantics.
	newerWide := &contract.TokenPolicy{MaxInputTokens: 20}
	agentPreferred := contract.WithTokenPolicyScope(ctx, newerWide, "")
	agentSpecific := contract.WithTokenPolicyScope(agentPreferred, override, "a")
	if got := contract.ResolveTokenPolicy(agentSpecific, base, "a"); got != override {
		t.Fatalf("expected agent-specific override to beat scope-wide, got %+v", got)
	}
	if got := contract.ResolveTokenPolicy(contract.WithTokenPolicyScope(agentSpecific, nil, "a"), newerWide, "a"); got != nil {
		t.Fatalf("expected nested nil agent override to disable, got %+v", got)
	}
	// No configured base policy means no adapter, so scoped overrides cannot activate one.
	if got := contract.ResolveTokenPolicy(ctx, nil, "a"); got != nil {
		t.Fatalf("expected nil default policy to stay nil, got %+v", got)
	}
	disabledBase := &contract.TokenPolicy{Enabled: contract.Bool(false)}
	if got := contract.ResolveTokenPolicy(context.Background(), disabledBase, "a"); got != nil {
		t.Fatalf("expected Enabled=false base policy to be inactive, got %+v", got)
	}
	if got := contract.ResolveTokenPolicy(ctx, disabledBase, "a"); got != override {
		t.Fatalf("expected scope override to enable configured adapter, got %+v", got)
	}

	checkOverrideBlocksRun(t, disabledBase)

	checkOverrideDisablesPolicy(t)
}

// checkOverrideDisablesPolicy runs an agent whose policy the caller turns off.
func checkOverrideDisablesPolicy(t *testing.T) {
	t.Helper()
	// Loop integration: scope-wide nil disables an enabled base policy for the run.
	enabledMock := &scriptedLLM{steps: []llm.StreamResult{{Text: "ok"}}}
	enabledAgent, err := NewAgent(Config{
		Agent:       agentir.AgentSpec{Name: "scoped", Model: "m"},
		LLM:         enabledMock,
		TokenPolicy: &contract.TokenPolicy{MaxInputTokens: 1},
	})
	if err != nil {
		t.Fatalf("NewAgent enabled: %v", err)
	}
	disableCtx := contract.WithTokenPolicyScope(context.Background(), nil, "scoped")
	disabledRes, disabledErr := enabledAgent.Run(disableCtx, contract.RunRequest{RunID: "r3", Input: "hi"}, nil)
	if disabledErr != nil || disabledRes.Status != contract.StatusDone || len(enabledMock.reqs) != 1 {
		t.Fatalf("expected nil scope override to disable policy: res=%+v err=%v reqs=%d", disabledRes, disabledErr, len(enabledMock.reqs))
	}
}

// checkOverrideBlocksRun runs an agent whose policy is off until the caller sets one.
func checkOverrideBlocksRun(t *testing.T, disabledBase *contract.TokenPolicy) {
	t.Helper()
	// Loop integration: disabled base runs clean, scope override blocks before dispatch.
	silentMock := &scriptedLLM{steps: []llm.StreamResult{{Text: "ok"}}}
	agent, err := NewAgent(Config{
		Agent:       agentir.AgentSpec{Name: "scoped", Model: "m"},
		LLM:         silentMock,
		TokenPolicy: disabledBase,
	})
	if err != nil {
		t.Fatalf("NewAgent scoped: %v", err)
	}
	res, err := agent.Run(context.Background(), contract.RunRequest{RunID: "r1", Input: "hi"}, nil)
	if err != nil || res.Status != contract.StatusDone {
		t.Fatalf("disabled base policy should not block: res=%+v err=%v", res, err)
	}
	blocking := &contract.TokenPolicy{
		MaxInputTokens: 1,
		CountTokens: func(_ context.Context, _ []contract.Message, _ []contract.ToolSchema) (contract.TokenCount, error) {
			return contract.TokenCount{Tokens: 50}, nil
		},
	}
	blockCtx := contract.WithTokenPolicyScope(context.Background(), blocking, "scoped")
	blockedRes, blockedErr := agent.Run(blockCtx, contract.RunRequest{RunID: "r2", Input: "hi"}, nil)
	if blockedErr == nil || blockedRes.Status != contract.StatusFailed || blockedRes.ErrorCode != "token_budget_exceeded" {
		t.Fatalf("expected scoped override to block: res=%+v err=%v", blockedRes, blockedErr)
	}
	if len(silentMock.reqs) != 1 {
		t.Fatalf("expected scoped block before second dispatch, got %d requests", len(silentMock.reqs))
	}
}

// TestTokenPolicyParityZeroValueCompatibility verifies unset new fields preserve existing Go behavior.
func TestTokenPolicyParityZeroValueCompatibility(t *testing.T) {
	msgs := []contract.Message{{Role: "user", Content: []contract.ContentPart{{Type: "text", Text: strings.Repeat("a", 100)}}}}
	// Zero-value Enabled/Observe/Enforce keep legacy enforcement active.
	_, _, _, err := applyTokenPolicy(context.Background(), &contract.TokenPolicy{MaxInputTokens: 5}, msgs, nil, "s")
	var budgetErr *contract.TokenBudgetExceededError
	if !errors.As(err, &budgetErr) || budgetErr.Kind != "input" {
		t.Fatalf("expected legacy input enforcement, got %v", err)
	}
	var cfg llm.ModelConfig
	clampModelMaxOutputTokens(&cfg, &contract.TokenPolicy{MaxOutputTokens: 32})
	if cfg.MaxOutputTokens == nil || *cfg.MaxOutputTokens != 32 {
		t.Fatalf("expected legacy max output clamp, got %+v", cfg.MaxOutputTokens)
	}
	checkObserveOnly(t, msgs)
	checkDisabledPolicy(t, msgs)
	checkOutputParameter(t, msgs)
}

// checkOutputParameter checks the accepted parameter names.
func checkOutputParameter(t *testing.T, msgs []contract.Message) {
	t.Helper()
	// OutputTokenParameter accepts only Python's supported names and still clamps the model config.
	if err := (&contract.TokenPolicy{OutputTokenParameter: "bogus"}).Validate(); err == nil {
		t.Fatalf("expected invalid output_token_parameter to fail validation")
	}
	if _, _, _, err := applyTokenPolicy(context.Background(), &contract.TokenPolicy{OutputTokenParameter: "bogus"}, msgs, nil, "s"); err == nil {
		t.Fatalf("expected invalid output_token_parameter to fail apply")
	}
	paramCfg := llm.ModelConfig{}
	clampModelMaxOutputTokens(&paramCfg, &contract.TokenPolicy{MaxOutputTokens: 20, OutputTokenParameter: contract.OutputTokenParameterMaxCompletionTokens})
	if paramCfg.MaxOutputTokens == nil || *paramCfg.MaxOutputTokens != 20 {
		t.Fatalf("expected output_token_parameter policy to clamp output tokens, got %+v", paramCfg.MaxOutputTokens)
	}
}

// checkDisabledPolicy applies a policy that is off.
func checkDisabledPolicy(t *testing.T, msgs []contract.Message) {
	t.Helper()
	// Enabled=false skips the policy entirely.
	disabled := &contract.TokenPolicy{MaxInputTokens: 5, Enabled: contract.Bool(false)}
	_, _, disabledRep, err := applyTokenPolicy(context.Background(), disabled, msgs, nil, "s")
	if err != nil || disabledRep.Exceeded || disabledRep.EstimatedInputTokens != 0 {
		t.Fatalf("expected disabled policy no-op, got rep=%+v err=%v", disabledRep, err)
	}
}

// checkObserveOnly exceeds limits that only report.
func checkObserveOnly(t *testing.T, msgs []contract.Message) {
	t.Helper()
	// Enforce=false converts limits to observe-only reports.
	observeOnly := &contract.TokenPolicy{MaxInputTokens: 5, Enforce: contract.Bool(false)}
	_, _, rep, err := applyTokenPolicy(context.Background(), observeOnly, msgs, nil, "s")
	if err != nil || !rep.Exceeded || !hasTokenAction(rep.Actions, "max_input_tokens_exceeded") {
		t.Fatalf("expected observe-only report, got rep=%+v err=%v", rep, err)
	}
	var observeCfg llm.ModelConfig
	clampModelMaxOutputTokens(&observeCfg, &contract.TokenPolicy{MaxOutputTokens: 32, Enforce: contract.Bool(false)})
	if observeCfg.MaxOutputTokens != nil {
		t.Fatalf("expected observe-only policy not to clamp output tokens, got %+v", observeCfg.MaxOutputTokens)
	}
}
