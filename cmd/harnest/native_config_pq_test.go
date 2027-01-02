// Verifies auth.requirePQ flows cleanly from config.yaml engine settings into compiled agent-ir.
package main

import (
	"testing"

	"harnest.dev/harnest/engine"
	"harnest.dev/harnest/internal/agentir"
)

// TestMergeAuthSettingsPreservesRequirePQ confirms RequirePQ propagates from engine.AuthSettings to AuthRuntimeSpec.
func TestMergeAuthSettingsPreservesRequirePQ(t *testing.T) {
	var rt agentir.RuntimeSpec
	mergeAuthSettingsIntoIR(&rt, &engine.AuthSettings{
		Mode:       "jwt_jwks",
		JWKSURLEnv: "HARNEST_JWKS_URL",
		RequirePQ:  true,
	})
	if rt.Auth == nil || !rt.Auth.RequirePQ || rt.Auth.Mode != "jwt_jwks" {
		t.Fatalf("expected RequirePQ=true jwt_jwks AuthRuntimeSpec, got %+v", rt.Auth)
	}
}
