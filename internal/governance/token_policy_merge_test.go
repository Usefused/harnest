// File token_policy_merge_test.go verifies governance token-policy floor merging carries the extended IR fields.
package governance

import (
	"testing"

	"harnest.dev/harnest/internal/agentir"
)

// TestMergeTokenPolicyFloorCarriesNewFields verifies new tokenPolicy fields survive floor merging from either operand.
func TestMergeTokenPolicyFloorCarriesNewFields(t *testing.T) {
	maxCalls, reserve, param := 4, 512, "max_completion_tokens"
	enabled, observe, enforce := true, true, false
	src := &agentir.TokenPolicySpec{
		MaxModelCalls:        &maxCalls,
		ReserveOutputTokens:  &reserve,
		OutputTokenParameter: &param,
		Enabled:              &enabled,
		Observe:              &observe,
		Enforce:              &enforce,
	}

	// dst nil: every new field is copied from src.
	only := mergeTokenPolicyFloor(nil, src)
	if only == nil || only.MaxModelCalls == nil || *only.MaxModelCalls != 4 ||
		only.ReserveOutputTokens == nil || *only.ReserveOutputTokens != 512 ||
		only.OutputTokenParameter == nil || *only.OutputTokenParameter != "max_completion_tokens" ||
		only.Enabled == nil || !*only.Enabled || only.Observe == nil || !*only.Observe || only.Enforce == nil || *only.Enforce {
		t.Fatalf("dst=nil merge lost fields: %+v", only)
	}

	// dst has an unrelated cap only: src's new fields must still be carried.
	limit := 100
	merged := mergeTokenPolicyFloor(&agentir.TokenPolicySpec{MaxInputTokens: &limit}, src)
	if merged == nil || merged.MaxInputTokens == nil || *merged.MaxInputTokens != 100 {
		t.Fatalf("dst cap dropped: %+v", merged)
	}
	if merged.MaxModelCalls == nil || *merged.MaxModelCalls != 4 ||
		merged.ReserveOutputTokens == nil || *merged.ReserveOutputTokens != 512 ||
		merged.OutputTokenParameter == nil || *merged.OutputTokenParameter != "max_completion_tokens" ||
		merged.Enabled == nil || !*merged.Enabled || merged.Observe == nil || !*merged.Observe || merged.Enforce == nil || *merged.Enforce {
		t.Fatalf("merge dropped src new fields: %+v", merged)
	}

	// The larger output reserve wins and the merged spec never aliases src pointers.
	bigger := 1024
	src.ReserveOutputTokens = &bigger
	merged = mergeTokenPolicyFloor(&agentir.TokenPolicySpec{ReserveOutputTokens: &reserve}, src)
	if merged.ReserveOutputTokens == nil || *merged.ReserveOutputTokens != 1024 {
		t.Fatalf("expected larger reserve to win, got %+v", merged.ReserveOutputTokens)
	}
	bigger = 1
	if merged.ReserveOutputTokens == nil || *merged.ReserveOutputTokens != 1024 {
		t.Fatalf("merged reserve must not alias source pointer")
	}

	// Explicit dst controls win; dst-unset controls fall back to src; results stay cloned.
	dstParam, dstEnabled := "max_tokens", false
	srcParam, srcEnabled := "max_output_tokens", true
	merged = mergeTokenPolicyFloor(
		&agentir.TokenPolicySpec{OutputTokenParameter: &dstParam, Enabled: &dstEnabled},
		&agentir.TokenPolicySpec{OutputTokenParameter: &srcParam, Enabled: &srcEnabled, Observe: &observe, Enforce: &enforce},
	)
	if merged.OutputTokenParameter == nil || *merged.OutputTokenParameter != "max_tokens" {
		t.Fatalf("expected dst outputTokenParameter to win, got %+v", merged.OutputTokenParameter)
	}
	if merged.Enabled == nil || *merged.Enabled {
		t.Fatalf("expected dst Enabled=false to win, got %+v", merged.Enabled)
	}
	if merged.Observe == nil || !*merged.Observe {
		t.Fatalf("expected src Observe to be carried, got %+v", merged.Observe)
	}
	if merged.Enforce == nil || *merged.Enforce {
		t.Fatalf("expected src Enforce to be carried, got %+v", merged.Enforce)
	}
	srcParam, srcEnabled = "max_output_tokens", false
	if merged.OutputTokenParameter == nil || *merged.OutputTokenParameter != "max_tokens" ||
		merged.Enabled == nil || *merged.Enabled {
		t.Fatalf("merged controls must not alias source pointers")
	}
}
