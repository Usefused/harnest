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

// TestPackGoStampedBinaryInitUpgradeCommandAndSkills tests pack.go end-to-end inside a stamped branded CLI.
func TestPackGoStampedBinaryInitUpgradeCommandAndSkills(t *testing.T) {
	packDir := createStampedGoPackFixture(t)
	loaded := validateAndStampGoPack(t, packDir)
	sys := defaultSystem()
	sys.embeddedPack = loaded
	agentDir := filepath.Join(t.TempDir(), "my-agent")
	assertBrandedInitAndCommands(t, sys, agentDir)
	assertBrandedUpgradePreservesEdits(t, sys, agentDir, loaded)
}

// createStampedGoPackFixture creates a pack with pack.go (Initialize, Migration 1->2, Command), skills, and wheel.
func createStampedGoPackFixture(t *testing.T) string {
	t.Helper()
	dir := filepath.Join(t.TempDir(), "acme-go-pack")
	writePackFixtureFile(t, filepath.Join(dir, "skills", "acme-standards", "SKILL.md"), "---\nname: acme-standards\n---\n# Acme Standards\n")
	writePackFixtureFile(t, filepath.Join(dir, "wheels", "acme_guard-1.0.0-py3-none-any.whl"), "whl-bytes")
	writePackFixtureFile(t, filepath.Join(dir, "templates", "ci-v1.yml"), "ci: v1\n")
	writePackFixtureFile(t, filepath.Join(dir, "templates", "ci-v2.yml"), "ci: v2\n")
	manifest := `apiVersion: harnest.dev/pack/v1
name: acme
version: 2.0.0
title: Acme CLI
command: acme
skills:
  - skills/acme-standards
packages:
  - pydantic>=2.0
  - wheels/acme_guard-1.0.0-py3-none-any.whl
`
	writePackFixtureFile(t, filepath.Join(dir, "pack.yaml"), manifest)
	src := `package main

import (
	"fmt"
	"os"
	"path/filepath"
	hpack "github.com/usefused/harnest/sdk/go/pack"
)

var Pack = hpack.New(hpack.Config{
	SchemaVersion: 2,
	TemplatesDir:  "templates",
	Options:       []hpack.OptionSpec{{Name: "team", Required: true}},
}).Initialize(func(ctx *hpack.Context) (*hpack.ChangePlan, error) {
	return hpack.Plan(
		ctx.YAML().Set("acme.yaml", []string{"team"}, ctx.Option("team"), hpack.Managed),
		ctx.Files().FromTemplate("ci.yml", "ci-v1.yml", hpack.Managed),
		ctx.Files().WriteText("NOTES.md", "starter\n", hpack.Managed),
	), nil
}).Migration(1, 2, func(ctx *hpack.Context) (*hpack.ChangePlan, error) {
	return hpack.Plan(
		ctx.Files().FromTemplate("ci.yml", "ci-v2.yml", hpack.Managed),
		ctx.Files().WriteText("NOTES.md", "v2\n", hpack.Managed),
	), nil
}).Command("whoami", "Show agent team", func(ctx *hpack.CommandContext) error {
	raw, err := os.ReadFile(filepath.Join(ctx.Args[0], "acme.yaml"))
	if err != nil {
		return err
	}
	_, err = fmt.Fprint(ctx.Stdout, string(raw))
	return err
})
`
	writePackFixtureFile(t, filepath.Join(dir, "pack.go"), src)
	return dir
}

// writePackFixtureFile creates parent folders and writes content inside a test pack fixture.
func writePackFixtureFile(t *testing.T, path, content string) {
	t.Helper()
	if err := os.MkdirAll(filepath.Dir(path), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(path, []byte(content), 0o644); err != nil {
		t.Fatal(err)
	}
}

// validateAndStampGoPack runs pack validate + pack build and materializes the stamped manifest.
func validateAndStampGoPack(t *testing.T, packDir string) *packbinary.LoadedPack {
	t.Helper()
	if _, _, err := executeForTest(t, defaultSystem(), "pack", "validate", packDir); err != nil {
		t.Fatalf("pack validate failed: %v", err)
	}
	outDir := filepath.Join(t.TempDir(), "dist")
	baseBin := filepath.Join(t.TempDir(), "base-harnest")
	if err := os.WriteFile(baseBin, []byte("STUB_BINARY_CONTENT"), 0o755); err != nil {
		t.Fatal(err)
	}
	if _, _, err := executeForTest(t, defaultSystem(), "pack", "build", packDir, "--output", outDir, "--base-binary", baseBin); err != nil {
		t.Fatalf("pack build failed: %v", err)
	}
	loaded, err := packbinary.Materialize(filepath.Join(outDir, "acme"), t.TempDir())
	if err != nil || loaded == nil {
		t.Fatalf("Materialize failed: err=%v loaded=%+v", err, loaded)
	}
	if len(loaded.Manifest.Commands) != 1 || len(loaded.Manifest.Skills) != 1 || len(loaded.Manifest.Wheels) != 1 {
		t.Fatalf("unexpected stamped manifest: %+v", loaded.Manifest)
	}
	return loaded
}

// assertBrandedInitAndCommands verifies acme init, custom acme whoami, and acme skills show.
func assertBrandedInitAndCommands(t *testing.T, sys system, agentDir string) {
	t.Helper()
	if _, _, err := executeForTest(t, sys, "init", agentDir, "--option", "team=billing"); err != nil {
		t.Fatalf("branded init failed: %v", err)
	}
	whoamiOut, _, err := executeForTest(t, sys, "whoami", agentDir)
	if err != nil || !strings.Contains(whoamiOut, "team: billing") {
		t.Fatalf("branded whoami failed: err=%v out=%q", err, whoamiOut)
	}
	skillOut, _, err := executeForTest(t, sys, "skills", "show", "acme-standards")
	if err != nil || !strings.Contains(skillOut, "Acme Standards") {
		t.Fatalf("branded skills show failed: err=%v out=%q", err, skillOut)
	}
}

// assertBrandedUpgradePreservesEdits simulates a schema v1 lockfile and user edit before running branded upgrade.
func assertBrandedUpgradePreservesEdits(t *testing.T, sys system, agentDir string, _ *packbinary.LoadedPack) {
	t.Helper()
	lockPath := filepath.Join(agentDir, "harnest-packs.lock")
	lockBytes, err := os.ReadFile(lockPath)
	if err != nil {
		t.Fatal(err)
	}
	downgraded := strings.Replace(string(lockBytes), "schemaVersion: 2", "schemaVersion: 1", 1)
	if err := os.WriteFile(lockPath, []byte(downgraded), 0o644); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(agentDir, "NOTES.md"), []byte("user edit\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	upOut, _, err := executeForTest(t, sys, "upgrade", agentDir)
	if err != nil || !strings.Contains(upOut, "REVIEW") {
		t.Fatalf("branded upgrade expected REVIEW warning: err=%v out=%q", err, upOut)
	}
	ci, _ := os.ReadFile(filepath.Join(agentDir, "ci.yml"))
	notes, _ := os.ReadFile(filepath.Join(agentDir, "NOTES.md"))
	if string(ci) != "ci: v2\n" || string(notes) != "user edit\n" {
		t.Fatalf("unexpected post-upgrade state: ci=%q notes=%q", string(ci), string(notes))
	}
}
