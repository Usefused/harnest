// Tests `harnest studio` CLI argument validation (full server tests run in internal/studio).
package main

import (
	"path/filepath"
	"strings"
	"testing"
)

// TestStudioWorkspaceValidation rejects out-of-range ports and non-existent workspace directories.
func TestStudioWorkspaceValidation(t *testing.T) {
	if _, err := studioWorkspace(t.TempDir(), 80); err == nil || !strings.Contains(err.Error(), "1024") {
		t.Fatalf("expected port range error, got %v", err)
	}
	missing := filepath.Join(t.TempDir(), "does-not-exist")
	if _, err := studioWorkspace(missing, 1940); err == nil {
		t.Fatal("expected missing workspace error")
	}
}
