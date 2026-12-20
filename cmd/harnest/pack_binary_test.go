// Tests pure-Go pack initialization, validation, branding, and binary stamping.
package main

import (
	"os"
	"path/filepath"
	"strings"
	"testing"

	"harnest.dev/harnest/internal/packbinary"
)

// TestSanitizeCLIName verifies branded CLI command names reject control characters and invalid tokens.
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

// TestPackInitValidateAndBuildRoundTrip verifies pure-Go pack init, validate, and binary stamping.
func TestPackInitValidateAndBuildRoundTrip(t *testing.T) {
	packDir := filepath.Join(t.TempDir(), "acme-pack")
	assertPackInitAndValidate(t, packDir)
	assertPackBuildAndBrand(t, packDir)
}

// assertPackInitAndValidate creates and validates a sample pure-Go pack directory.
func assertPackInitAndValidate(t *testing.T, packDir string) {
	t.Helper()
	stdout, _, err := executeForTest(t, defaultSystem(), "pack", "init", "acme", "--output", packDir)
	// Confirm pack init emits creation confirmation before validating.
	if err != nil || !strings.Contains(stdout, "Created pack") {
		t.Fatalf("pack init failed: err=%v out=%s", err, stdout)
	}
	stdout, _, err = executeForTest(t, defaultSystem(), "pack", "validate", packDir)
	// Ensure the generated manifest passes pure-Go pack validation.
	if err != nil || !strings.Contains(stdout, "[ok]") {
		t.Fatalf("pack validate failed: err=%v out=%s", err, stdout)
	}
}

// assertPackBuildAndBrand stamps a stub binary with the pack and checks embedded branding resolution.
func assertPackBuildAndBrand(t *testing.T, packDir string) {
	t.Helper()
	outDir := filepath.Join(t.TempDir(), "dist")
	baseBin := filepath.Join(t.TempDir(), "base-harnest")
	if err := os.WriteFile(baseBin, []byte("STUB_BINARY_CONTENT"), 0o755); err != nil {
		t.Fatal(err)
	}
	stdout, _, err := executeForTest(t, defaultSystem(), "pack", "build", packDir, "--output", outDir, "--base-binary", baseBin)
	// Verify pack build produces the branded command summary.
	if err != nil || !strings.Contains(stdout, "Command: acme") {
		t.Fatalf("pack build failed: err=%v out=%s", err, stdout)
	}
	loaded, err := packbinary.Materialize(filepath.Join(outDir, "acme"), t.TempDir())
	// Confirm the stamped executable carries the acme manifest payload.
	if err != nil || loaded == nil || loaded.Manifest.Command != "acme" {
		t.Fatalf("Materialize failed: err=%v loaded=%+v", err, loaded)
	}
	app := &application{system: defaultSystem(), version: "0.5.0", embeddedPack: loaded}
	// Confirm cliName switches to the embedded pack command name.
	if got := app.cliName(); got != "acme" {
		t.Fatalf("expected branded cliName acme, got %q", got)
	}
}
