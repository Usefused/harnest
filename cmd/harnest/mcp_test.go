// Tests `harnest mcp` CLI flag parsing and error handling on native Harnest bundles.
package main

import (
	"path/filepath"
	"strings"
	"testing"
)

// TestMCPInspectRejectsMissingProjectAndInvalidCatalog verifies fail-closed CLI behavior on bad inputs.
func TestMCPInspectRejectsMissingProjectAndInvalidCatalog(t *testing.T) {
	missing := filepath.Join(t.TempDir(), "missing")
	if _, _, err := executeForTest(t, defaultSystem(), "mcp", "inspect", "--project", missing); err == nil {
		t.Fatal("expected error for missing project")
	}
	project := filepath.Join(t.TempDir(), "mcp-agent")
	if err := createMinimalNativeScaffold(project, "mcp-agent"); err != nil {
		t.Fatal(err)
	}
	// Unknown server names must report a clear missing-server error without dialing out.
	_, _, err := executeForTest(t, defaultSystem(), "mcp", "inspect", "nonexistent", "--project", project)
	if err == nil || !strings.Contains(err.Error(), "nonexistent") {
		t.Fatalf("expected unknown MCP server error, got %v", err)
	}
}

// TestParseMCPPromptArguments verifies key=value argument parsing and rejects malformed entries.
func TestParseMCPPromptArguments(t *testing.T) {
	parsed, err := parseMCPPromptArguments([]string{"topic=billing", "limit=5"})
	if err != nil || parsed["topic"] != "billing" || parsed["limit"] != "5" {
		t.Fatalf("unexpected parsed args: %+v err=%v", parsed, err)
	}
	if _, err := parseMCPPromptArguments([]string{"missing-equals"}); err == nil {
		t.Fatal("expected error for malformed prompt arg")
	}
}
