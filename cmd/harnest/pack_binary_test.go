// Tests how a company CLI names itself, and holds the file helper of the pack tests.
package main

import (
	"os"
	"path/filepath"
	"strings"
	"testing"
)

// TestSanitizeCLIName verifies company CLI names reject control characters and invalid tokens.
func TestSanitizeCLIName(t *testing.T) {
	if got := sanitizeCLIName("acme-agent"); got != "acme-agent" {
		t.Fatalf("expected acme-agent, got %q", got)
	}
	for _, bad := range []string{"", "UPPER", "acme\nline", "../evil"} {
		if got := sanitizeCLIName(bad); got != "" {
			t.Fatalf("expected empty sanitized name for %q, got %q", bad, got)
		}
	}
}

// TestWithCLINameEnvSetsAndReplacesBrand verifies subprocess branding env injection without duplication.
func TestWithCLINameEnvSetsAndReplacesBrand(t *testing.T) {
	base := []string{"PATH=/bin", cliNameEnv + "=old"}
	updated := withCLINameEnv(base, "acme")
	count := 0
	found := ""
	for _, entry := range updated {
		if strings.HasPrefix(entry, cliNameEnv+"=") {
			count++
			found = entry
		}
	}
	if count != 1 || found != cliNameEnv+"=acme" {
		t.Fatalf("unexpected env slice: %v", updated)
	}
}

// writePackFixtureFile creates parent folders and writes content inside a test fixture.
func writePackFixtureFile(t *testing.T, path, content string) {
	t.Helper()
	if err := os.MkdirAll(filepath.Dir(path), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(path, []byte(content), 0o644); err != nil {
		t.Fatal(err)
	}
}
