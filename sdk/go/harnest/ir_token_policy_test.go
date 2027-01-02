// File ir_token_policy_test.go verifies the SDK emits the extended TokenPolicy fields into IR.
package harnest_test

import (
	"testing"

	"github.com/usefused/harnest/sdk/go/harnest"
)

// TestTokenPolicyNewFieldsEmitIntoIR verifies new TokenPolicy fields survive buildIRTokenPolicy and IR emission.
func TestTokenPolicyNewFieldsEmitIntoIR(t *testing.T) {
	reg := harnest.NewRegistry()
	model := harnest.NewModel(harnest.ModelConfig{Provider: "openai", Model: "gpt-test"})
	enabled, observe, enforce := true, true, false
	agent := harnest.NewAgent(harnest.AgentConfig{
		Name:        "token_agent",
		Instruction: "Work.",
		Model:       model,
		TokenPolicy: &harnest.TokenPolicy{
			Enabled:              &enabled,
			Observe:              &observe,
			Enforce:              &enforce,
			MaxModelCalls:        9,
			ContextWindow:        16000,
			ReserveOutputTokens:  1024,
			OutputTokenParameter: "max_completion_tokens",
			MaxInputTokens:       4000,
		},
	})
	desc, err := reg.BuildAppDescription(agent)
	if err != nil {
		t.Fatalf("BuildAppDescription: %v", err)
	}
	tp := desc.Agents["token_agent"].TokenPolicy
	if tp == nil {
		t.Fatalf("expected emitted tokenPolicy")
	}
	assertOptInt(t, "maxModelCalls", tp.MaxModelCalls, 9)
	assertOptInt(t, "contextWindow", tp.ContextWindow, 16000)
	assertOptInt(t, "reserveOutputTokens", tp.ReserveOutputTokens, 1024)
	assertOptString(t, "outputTokenParameter", tp.OutputTokenParameter, "max_completion_tokens")
	assertOptBool(t, "enabled", tp.Enabled, true)
	assertOptBool(t, "observe", tp.Observe, true)
	assertOptBool(t, "enforce", tp.Enforce, false)
	assertOptInt(t, "maxInputTokens", tp.MaxInputTokens, 4000)

	// Unset optional controls stay nil so IR output stays minimal.
	plain := harnest.NewAgent(harnest.AgentConfig{
		Name: "plain_token_agent", Instruction: "Work.", Model: model,
		TokenPolicy: &harnest.TokenPolicy{MaxInputTokens: 100},
	})
	plainDesc, err := reg.BuildAppDescription(plain)
	if err != nil {
		t.Fatalf("BuildAppDescription plain: %v", err)
	}
	plainTP := plainDesc.Agents["plain_token_agent"].TokenPolicy
	if plainTP == nil || plainTP.MaxModelCalls != nil || plainTP.ContextWindow != nil ||
		plainTP.ReserveOutputTokens != nil || plainTP.OutputTokenParameter != nil ||
		plainTP.Enabled != nil || plainTP.Observe != nil || plainTP.Enforce != nil {
		t.Fatalf("unexpected unset fields emitted: %+v", plainTP)
	}
}
