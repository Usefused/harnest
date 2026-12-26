// Tests that hook files left in the retired hooks/ folder stop the load with upgrade guidance.
package agentir

import (
	"strings"
	"testing"
)

// TestRetiredHooksFolderFailsWithUpgradeCommand covers every supported language, subagents, and unrelated folders.
func TestRetiredHooksFolderFailsWithUpgradeCommand(t *testing.T) {
	for _, tc := range []struct {
		file, wantFolder string
	}{
		{"hooks/audit.go", "hooks/"},
		{"hooks/audit.py", "hooks/"},
		{"hooks/audit.ts", "hooks/"},
		{"hooks/audit.yaml", "hooks/"},
		{"hooks/audit.wasm", "hooks/"},
		{"subagents/billing/hooks/audit.js", "subagents/billing/hooks/"},
		{"hooks/_example.py", ""},
		{"hooks/pre-commit.sh", ""},
	} {
		t.Run(tc.file, func(t *testing.T) {
			dir := t.TempDir()
			writeFixtureFile(t, dir, "config.yaml", "metadata:\n  name: demo\n")
			writeFixtureFile(t, dir, "instructions.md", "Help.")
			writeFixtureFile(t, dir, tc.file, "x")
			_, err := LoadDeclarativeBundle(dir, "demo")
			// Folders without hook files belong to the user and must keep loading.
			if tc.wantFolder == "" {
				if err != nil {
					t.Fatalf("unrelated folder was rejected: %v", err)
				}
				return
			}
			if err == nil || !strings.HasPrefix(err.Error(), tc.wantFolder+" is no longer read") || !strings.Contains(err.Error(), "harnest upgrade") {
				t.Fatalf("expected upgrade guidance for %s, got %v", tc.wantFolder, err)
			}
		})
	}
}
