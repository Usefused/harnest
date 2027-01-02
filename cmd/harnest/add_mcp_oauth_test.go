// Tests `harnest add mcp --oauth` scaffolding and flag validation.
package main

import (
	"path/filepath"
	"strings"
	"testing"

	"harnest.dev/harnest/internal/agentir"
)

// TestAddMCPOAuthFlags verifies `harnest add mcp --oauth --oauth-scope` writes valid YAML and rejects invalid flag combos.
func TestAddMCPOAuthFlags(t *testing.T) {
	project := filepath.Join(t.TempDir(), "oauth-cli")
	if _, _, err := executeForTest(t, defaultSystem(), "init", project, "--lang", "py", "--minimal"); err != nil {
		t.Fatalf("init minimal agent failed: %v", err)
	}

	stdout, _, err := executeForTest(
		t,
		defaultSystem(),
		"add", "mcp", "github",
		"--project", project,
		"--url", "https://mcp.example.com/mcp",
		"--oauth",
		"--oauth-scope", "repo",
		"--oauth-scope", "read:user",
	)
	if err != nil {
		t.Fatalf("add mcp --oauth failed: %v", err)
	}
	// Confirm the generated YAML loads cleanly via agentir and passes ValidateDeep.
	doc, err := agentir.LoadDeclarativeBundle(project, "")
	if err != nil {
		t.Fatalf("LoadDeclarativeBundle failed: %v", err)
	}
	if err := doc.ValidateDeep(); err != nil {
		t.Fatalf("ValidateDeep failed: %v", err)
	}
	oauth := doc.MCPServers["github"].OAuth
	if !oauth.IsEnabled() || len(oauth.Scopes) != 2 || oauth.Scopes[0] != "repo" {
		t.Fatalf("unexpected scaffolded oauth spec: %+v", oauth)
	}
	if !strings.Contains(stdout, "/mcp/github/oauth/start") {
		t.Fatalf("expected OAuth start hint in CLI output, got %q", stdout)
	}

	// Reject --oauth-scope without --oauth and reject mixing --oauth with --token-env.
	assertAddMCPOAuthFlagError(t, []string{"add", "mcp", "bad1", "--project", project, "--url", "https://mcp.example.com/mcp", "--oauth-scope", "repo"}, "--oauth-scope requires --oauth")
	assertAddMCPOAuthFlagError(t, []string{"add", "mcp", "bad2", "--project", project, "--url", "https://mcp.example.com/mcp", "--oauth", "--token-env", "MY_TOKEN"}, "cannot be combined")
}

// assertAddMCPOAuthFlagError runs the CLI with args and asserts an error containing wantSub.
func assertAddMCPOAuthFlagError(t *testing.T, args []string, wantSub string) {
	t.Helper()
	_, _, err := executeForTest(t, defaultSystem(), args...)
	// Verify invalid flag combinations fail fast before writing files.
	if err == nil || !strings.Contains(err.Error(), wantSub) {
		t.Fatalf("expected error containing %q for args %v, got %v", wantSub, args, err)
	}
}
