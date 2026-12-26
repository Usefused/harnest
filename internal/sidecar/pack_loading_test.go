// Tests pack loading failures and recovery across requests to a single sidecar.
package sidecar

import (
	"encoding/json"
	"path/filepath"
	"strings"
	"testing"
)

// Use the same valid loop for the failed initialization and the post-repair retry.
const packTestLoop = `{"app":{
	"entrypoint":{"kind":"agent","id":"main"},
	"models":{"default":{"provider":"openai","model":"gpt-4o","apiStyle":"chat_completions"}},
	"agents":{"main":{"name":"main","model":"default","instruction":{"inline":"Test"}}}
}}`

// TestSidecarInvalidPackRecovery verifies retries keep failing until the manifest is repaired.
func TestSidecarInvalidPackRecovery(t *testing.T) {
	dir := t.TempDir()
	path := filepath.Join(dir, "pack.yaml")
	mustWriteSidecarFixture(t, path, "apiVersion: harnest.dev/pack/v1\nversion: 1.0.0\n")
	cli := startInProcessSidecar(t, Config{PackDirs: []string{dir}})
	defer cli.close()

	assertPackFailurePersists(t, cli, "requires apiVersion")

	// Repair the same file without restarting the sidecar, then verify actual policy enforcement.
	mustWriteSidecarFixture(t, path, `apiVersion: harnest.dev/pack/v1
name: guard
version: 1.0.0
governance:
  tools:
    deny: [delete_db]
`)
	var hello HelloResult
	mustRequestJSON(t, cli, "sidecar.hello", "{}", &hello)
	// A successful retry must publish both the policy and the corrected pack metadata.
	if !hello.HasGovernance || len(hello.PackDetails) != 1 || hello.PackDetails[0].Name != "guard" {
		t.Fatalf("unexpected pack after repair: %+v", hello)
	}
	assertRepairedToolPolicy(t, cli)
	var loop HelloResult
	mustRequestJSON(t, cli, "loop.init", packTestLoop, &loop)
	// The embedded loop must share the policy recovered by the standalone runtime.
	if !loop.HasGovernance {
		t.Fatal("embedded loop started without the repaired pack")
	}
	assertRepairedToolPolicy(t, cli)
}

// assertRepairedToolPolicy checks the active runtime enforces the repaired manifest.
func assertRepairedToolPolicy(t *testing.T, cli *testSidecarClient) {
	t.Helper()
	var reply PolicyBeforeToolReply
	mustRequestJSON(t, cli, "policy.before_tool", `{"tool":"delete_db"}`, &reply)
	// Advertising the pack alone is insufficient if the runtime did not install its rules.
	if reply.Decision != "deny" {
		t.Fatalf("expected repaired pack to deny delete_db, got %+v", reply)
	}
}

// TestSidecarConflictingPacks verifies composition errors cannot publish a partial policy.
func TestSidecarConflictingPacks(t *testing.T) {
	first, second := t.TempDir(), t.TempDir()
	const header = "apiVersion: harnest.dev/pack/v1\nversion: 1.0.0\n"
	mustWriteSidecarFixture(t, filepath.Join(first, "pack.yaml"), header+"name: first\ngovernance:\n  auth:\n    mode: bearer_env\n")
	mustWriteSidecarFixture(t, filepath.Join(second, "pack.yaml"), header+"name: second\ngovernance:\n  auth:\n    mode: jwt_jwks\n")
	cli := startInProcessSidecar(t, Config{PackDirs: []string{first, second}})
	defer cli.close()

	assertPackFailurePersists(t, cli, "conflicting auth modes")
}

// assertPackFailurePersists checks both runtime builders and policy calls after a failed handshake.
func assertPackFailurePersists(t *testing.T, cli *testSidecarClient, want string) {
	t.Helper()
	// Keep using the original server so the retries exercise its shared pack cache.
	for _, req := range []struct{ op, params string }{
		{"sidecar.hello", "{}"},
		{"sidecar.hello", "{}"},
		{"policy.before_tool", `{"tool":"delete_db"}`},
		{"pack.tool_call", `{"name":"lookup"}`},
		{"loop.init", packTestLoop},
	} {
		result, err := cli.request(req.op, json.RawMessage(req.params))
		// Each call must return the pack error instead of a successful ungoverned result.
		if err == nil || !strings.Contains(err.Error(), want) {
			t.Errorf("%s: expected %q, got result %s, error %v", req.op, want, result, err)
		}
	}
}
