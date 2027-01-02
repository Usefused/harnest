// File token_policy_parity_test.go verifies the SDK TokenPolicy parity fields and validation helpers.
package harnest_test

import (
	"context"
	"testing"

	"github.com/usefused/harnest/sdk/go/harnest"
)

// TestTokenPolicyPythonParityFields verifies SDK TokenPolicy mirrors Python callbacks and extended limits.
func TestTokenPolicyPythonParityFields(t *testing.T) {
	called := false
	observed := false
	policy := harnest.TokenPolicy{
		Enabled:              harnest.Bool(true),
		Observe:              harnest.Bool(true),
		Enforce:              harnest.Bool(true),
		MaxModelCalls:        3,
		ContextWindow:        8192,
		ReserveOutputTokens:  512,
		OutputTokenParameter: "max_completion_tokens",
		CountTokens: func(_ context.Context, msgs []harnest.ModelMessage, tools []harnest.ModelToolSchema) (harnest.TokenCount, error) {
			called = true
			return harnest.TokenCount{Tokens: len(msgs) + len(tools), Estimated: true}, nil
		},
		Observer: func(_ context.Context, report harnest.TokenReport) {
			observed = report.ModelCalls == 1 && report.Phase == "before" && report.AgentName == "agent"
		},
	}
	count, err := policy.CountTokens(
		context.Background(),
		[]harnest.ModelMessage{{Role: "user", Text: "hello"}},
		[]harnest.ModelToolSchema{{Name: "lookup"}},
	)
	if err != nil || !called || count.Tokens != 2 || !count.Estimated {
		t.Fatalf("unexpected custom counter result: count=%+v called=%t err=%v", count, called, err)
	}
	policy.Observer(context.Background(), harnest.TokenReport{
		AgentName:            "agent",
		Phase:                "before",
		ModelCalls:           1,
		EstimatedInputTokens: count.Tokens,
		InputTokensEstimated: count.Estimated,
		ContextWindow:        policy.ContextWindow,
		ReserveOutputTokens:  policy.ReserveOutputTokens,
	})
	if !observed {
		t.Fatalf("observer did not receive expected report fields")
	}
}
