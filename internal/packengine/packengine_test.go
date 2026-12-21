// Tests offline pack.go compilation, ownership-safe ApplyOperations, migrations, dry-run, and custom commands.
package packengine

import (
	"bytes"
	"context"
	"os"
	"path/filepath"
	"strings"
	"testing"
)

// TestPackGoCompileInitUpgradeAndOwnership verifies end-to-end offline compilation and non-clobbering upgrades.
func TestPackGoCompileInitUpgradeAndOwnership(t *testing.T) {
	packDir := writeSampleGoPack(t)
	ctx := context.Background()
	desc, err := Describe(ctx, packDir)
	if err != nil || !desc.HasInitialize || len(desc.Migrations) != 1 || len(desc.Commands) != 1 {
		t.Fatalf("Describe failed: desc=%+v err=%v", desc, err)
	}
	projDir := t.TempDir()
	runInitAndCheckDryRun(t, ctx, packDir, projDir)
	runMigrationAndCheckOwnership(t, ctx, packDir, projDir)
	assertPackWhoami(t, ctx, packDir, projDir)
}

// writeSampleGoPack creates a temp directory with templates and a v2 pack.go.
func writeSampleGoPack(t *testing.T) string {
	t.Helper()
	packDir := t.TempDir()
	tplDir := filepath.Join(packDir, "templates")
	mustMkdirWrite(t, filepath.Join(tplDir, "ci-v1.yml"), "ci: v1 team={{.team}}\n")
	mustMkdirWrite(t, filepath.Join(tplDir, "ci-v2.yml"), "ci: v2 team={{.team}}\n")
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
		ctx.YAML().Set("acme.yaml", []string{"owner"}, ctx.Option("team"), hpack.Managed),
		ctx.Files().FromTemplate(".github/workflows/ci.yml", "ci-v1.yml", hpack.Managed),
		ctx.Files().WriteText("README-ACME.md", "starter\n", hpack.Managed),
	), nil
}).Migration(1, 2, func(ctx *hpack.Context) (*hpack.ChangePlan, error) {
	return hpack.Plan(
		ctx.YAML().RenameKey("acme.yaml", []string{"owner"}, []string{"team"}, hpack.Managed),
		ctx.Files().FromTemplate(".github/workflows/ci.yml", "ci-v2.yml", hpack.Managed),
		ctx.Files().WriteText("README-ACME.md", "updated\n", hpack.Managed),
	), nil
}).Command("whoami", "Show agent owner", func(ctx *hpack.CommandContext) error {
	data, err := os.ReadFile(filepath.Join(ctx.Args[0], "acme.yaml"))
	if err != nil {
		return err
	}
	_, err = fmt.Fprintf(ctx.Stdout, "%s", string(data))
	return err
})
`
	mustMkdirWrite(t, filepath.Join(packDir, "pack.go"), src)
	return packDir
}

// mustMkdirWrite writes content to path creating parent directories as needed.
func mustMkdirWrite(t *testing.T, path, content string) {
	t.Helper()
	if err := os.MkdirAll(filepath.Dir(path), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(path, []byte(content), 0o644); err != nil {
		t.Fatal(err)
	}
}

// runInitAndCheckDryRun verifies dry-run writes nothing before applying schema v1 init.
func runInitAndCheckDryRun(t *testing.T, ctx context.Context, packDir, projDir string) {
	t.Helper()
	opts := map[string]string{"team": "payments"}
	initResp, err := PlanInit(ctx, packDir, PlanRequest{AgentName: "demo", Options: opts})
	if err != nil {
		t.Fatalf("PlanInit failed: %v", err)
	}
	if _, err := ApplyOperations(projDir, "acme", "1.0.0", 1, opts, initResp.Operations, true); err != nil {
		t.Fatalf("dry-run ApplyOperations failed: %v", err)
	}
	if _, err := os.Stat(filepath.Join(projDir, "acme.yaml")); !os.IsNotExist(err) {
		t.Fatal("dry-run unexpectedly created acme.yaml")
	}
	if _, err := ApplyOperations(projDir, "acme", "1.0.0", 1, opts, initResp.Operations, false); err != nil {
		t.Fatalf("ApplyOperations init failed: %v", err)
	}
}

// runMigrationAndCheckOwnership ensures user edits trigger REVIEW while unmodified managed files upgrade.
func runMigrationAndCheckOwnership(t *testing.T, ctx context.Context, packDir, projDir string) {
	t.Helper()
	mustMkdirWrite(t, filepath.Join(projDir, "README-ACME.md"), "custom user edit\n")
	opts := map[string]string{"team": "payments"}
	migResp, err := PlanMigrate(ctx, packDir, 1, 2, PlanRequest{AgentName: "demo", Options: opts})
	if err != nil {
		t.Fatalf("PlanMigrate failed: %v", err)
	}
	migPlan, err := ApplyOperations(projDir, "acme", "2.0.0", 2, opts, migResp.Operations, false)
	if err != nil {
		t.Fatalf("ApplyOperations migrate failed: %v", err)
	}
	if len(migPlan.Reviews) != 1 || !strings.Contains(migPlan.Reviews[0], "README-ACME.md") {
		t.Fatalf("expected REVIEW for user-edited README-ACME.md, got %+v", migPlan)
	}
	readme, _ := os.ReadFile(filepath.Join(projDir, "README-ACME.md"))
	ci, _ := os.ReadFile(filepath.Join(projDir, ".github/workflows/ci.yml"))
	if string(readme) != "custom user edit\n" || string(ci) != "ci: v2 team=payments\n" {
		t.Fatalf("unexpected post-migration files: readme=%q ci=%q", string(readme), string(ci))
	}
}

// assertPackWhoami confirms RunCommand sees the migrated YAML key.
func assertPackWhoami(t *testing.T, ctx context.Context, packDir, projDir string) {
	t.Helper()
	var out bytes.Buffer
	if err := RunCommand(ctx, packDir, "whoami", []string{projDir}, nil, &out, &out); err != nil {
		t.Fatalf("RunCommand failed: %v", err)
	}
	if !strings.Contains(out.String(), "team: payments") {
		t.Fatalf("expected renamed YAML key in whoami output, got %q", out.String())
	}
}
