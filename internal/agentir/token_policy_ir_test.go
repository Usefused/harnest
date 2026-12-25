// File token_policy_ir_test.go verifies new IR tokenPolicy fields round-trip and validate.
package agentir

import (
	"encoding/json"
	"testing"
)

// TestTokenPolicyIRNewFieldsRoundTripAndValidation verifies the extended tokenPolicy IR surface.
func TestTokenPolicyIRNewFieldsRoundTripAndValidation(t *testing.T) {
	maxCalls, ctxWin, reserve := 12, 8000, 512
	param := "max_completion_tokens"
	enabled, observe, enforce := true, true, false
	spec := TokenPolicySpec{
		MaxModelCalls:        &maxCalls,
		ContextWindow:        &ctxWin,
		ReserveOutputTokens:  &reserve,
		OutputTokenParameter: &param,
		Enabled:              &enabled,
		Observe:              &observe,
		Enforce:              &enforce,
	}
	raw, err := json.Marshal(spec)
	if err != nil {
		t.Fatalf("marshal: %v", err)
	}
	var decoded TokenPolicySpec
	if err := json.Unmarshal(raw, &decoded); err != nil {
		t.Fatalf("unmarshal: %v", err)
	}
	if decoded.MaxModelCalls == nil || *decoded.MaxModelCalls != 12 ||
		decoded.ContextWindow == nil || *decoded.ContextWindow != 8000 ||
		decoded.ReserveOutputTokens == nil || *decoded.ReserveOutputTokens != 512 ||
		decoded.OutputTokenParameter == nil || *decoded.OutputTokenParameter != "max_completion_tokens" ||
		decoded.Enabled == nil || !*decoded.Enabled ||
		decoded.Observe == nil || !*decoded.Observe ||
		decoded.Enforce == nil || *decoded.Enforce {
		t.Fatalf("unexpected round-trip tokenPolicy: %+v", decoded)
	}
	if err := validateTokenPolicy("a1", &decoded); err != nil {
		t.Fatalf("valid tokenPolicy rejected: %v", err)
	}

	// Zero reserve is valid (no reservation); zero max calls and zero context window are not.
	zero := 0
	if err := validateTokenPolicy("a1", &TokenPolicySpec{ReserveOutputTokens: &zero}); err != nil {
		t.Fatalf("zero reserveOutputTokens should validate: %v", err)
	}
	if err := validateTokenPolicy("a1", &TokenPolicySpec{MaxModelCalls: &zero}); err == nil {
		t.Fatalf("expected zero maxModelCalls rejected")
	}
	if err := validateTokenPolicy("a1", &TokenPolicySpec{ContextWindow: &zero}); err == nil {
		t.Fatalf("expected zero contextWindow rejected")
	}
	negative := -1
	if err := validateTokenPolicy("a1", &TokenPolicySpec{ReserveOutputTokens: &negative}); err == nil {
		t.Fatalf("expected negative reserveOutputTokens rejected")
	}
	badParam := "output_tokens"
	if err := validateTokenPolicy("a1", &TokenPolicySpec{OutputTokenParameter: &badParam}); err == nil {
		t.Fatalf("expected unsupported outputTokenParameter rejected")
	}
	emptyParam := ""
	if err := validateTokenPolicy("a1", &TokenPolicySpec{OutputTokenParameter: &emptyParam}); err == nil {
		t.Fatalf("expected empty outputTokenParameter rejected (schema enumerates exact names)")
	}
	paddedParam := " max_tokens "
	if err := validateTokenPolicy("a1", &TokenPolicySpec{OutputTokenParameter: &paddedParam}); err == nil {
		t.Fatalf("expected padded outputTokenParameter rejected (schema enumerates exact names)")
	}
}
