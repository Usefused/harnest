// File token_policy_merge_test.go verifies governance token-policy floor merging carries the extended IR fields.
package governance

import (
	"reflect"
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
	if !reflect.DeepEqual(only, src) {
		t.Fatalf("dst=nil merge lost fields: %+v", only)
	}

	// dst has an unrelated cap only: src's new fields must still be carried.
	limit := 100
	merged := mergeTokenPolicyFloor(&agentir.TokenPolicySpec{MaxInputTokens: &limit}, src)
	want := *src
	want.MaxInputTokens = &limit
	if !reflect.DeepEqual(merged, &want) {
		t.Fatalf("merge dropped fields: %+v", merged)
	}

	checkLargerReserveWins(t, reserve, src)

	checkExplicitControlsWin(t, observe, enforce)
}

// checkExplicitControlsWin merges controls that both sides set.
func checkExplicitControlsWin(t *testing.T, observe bool, enforce bool) {
	t.Helper()
	// Explicit dst controls win; dst-unset controls fall back to src; results stay cloned.
	dstParam, dstEnabled := "max_tokens", false
	srcParam, srcEnabled := "max_output_tokens", true
	merged := mergeTokenPolicyFloor(
		&agentir.TokenPolicySpec{OutputTokenParameter: &dstParam, Enabled: &dstEnabled},
		&agentir.TokenPolicySpec{OutputTokenParameter: &srcParam, Enabled: &srcEnabled, Observe: &observe, Enforce: &enforce},
	)
	checkMergedControls(t, merged)
	srcParam, srcEnabled = "max_output_tokens", false
	if merged.OutputTokenParameter == nil || *merged.OutputTokenParameter != "max_tokens" ||
		merged.Enabled == nil || *merged.Enabled {
		t.Fatalf("merged controls must not alias source pointers")
	}
}

// checkMergedControls checks which side each control came from.
func checkMergedControls(t *testing.T, merged *agentir.TokenPolicySpec) {
	t.Helper()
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
}

// checkLargerReserveWins merges two output reserves.
func checkLargerReserveWins(t *testing.T, reserve int, src *agentir.TokenPolicySpec) {
	t.Helper()
	// The larger output reserve wins and the merged spec never aliases src pointers.
	bigger := 1024
	src.ReserveOutputTokens = &bigger
	merged := mergeTokenPolicyFloor(&agentir.TokenPolicySpec{ReserveOutputTokens: &reserve}, src)
	if merged.ReserveOutputTokens == nil || *merged.ReserveOutputTokens != 1024 {
		t.Fatalf("expected larger reserve to win, got %+v", merged.ReserveOutputTokens)
	}
	bigger = 1
	if merged.ReserveOutputTokens == nil || *merged.ReserveOutputTokens != 1024 {
		t.Fatalf("merged reserve must not alias source pointer")
	}
}
