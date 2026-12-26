// Tests the pure-Go pack authoring SDK (options, plan flattening, init, migrations, commands, templates).
package pack

import (
	"bytes"
	"encoding/json"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"testing"
)

// newTestPack constructs a sample v2 pack supporting init, 1->2 migration, templates, and whoami.
func newTestPack() *Pack {
	p := New(Config{
		SchemaVersion: 2,
		TemplatesDir:  "templates",
		Skills:        []string{"skills/acme-standards"},
		Packages:      []string{"pydantic>=2.0"},
		Options: []OptionSpec{
			{Name: "team", Required: true},
			{Name: "env", Default: "dev", Choices: []string{"dev", "prod"}},
		},
	})
	p.Initialize(func(ctx *Context) (*ChangePlan, error) {
		nested := Plan(ctx.YAML().Set("acme.yaml", []string{"team"}, ctx.Option("team")))
		return Plan(
			nested,
			ctx.Files().FromTemplate(".github/workflows/ci.yml", "ci.yml", Managed),
		), nil
	})
	p.Migration(1, 2, func(ctx *Context) (*ChangePlan, error) {
		return Plan(
			ctx.YAML().RenameKey("acme.yaml", []string{"owner"}, []string{"team"}, Managed),
			ctx.Files().WriteText(".github/workflows/ci.yml", "v2\n", Managed),
		), nil
	})
	p.Command("whoami", "Print active team", func(ctx *CommandContext) error {
		_, err := fmt.Fprintf(ctx.Stdout, "args=%s\n", strings.Join(ctx.Args, ","))
		return err
	})
	return p
}

// TestPackDescribeInitMigrateAndCommand exercises the full Serve wire contract.
func TestPackDescribeInitMigrateAndCommand(t *testing.T) {
	packDir := t.TempDir()
	tplDir := filepath.Join(packDir, "templates")
	if err := os.MkdirAll(tplDir, 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(tplDir, "ci.yml"), []byte("team={{.team}} env={{.env}}\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	p := newTestPack()

	var descBuf, errBuf bytes.Buffer
	if code := Serve(p, []string{"--describe"}, nil, &descBuf, &errBuf); code != 0 {
		t.Fatalf("describe failed (%d): %s", code, errBuf.String())
	}
	var desc Description
	if err := json.Unmarshal(descBuf.Bytes(), &desc); err != nil || !desc.HasInitialize || len(desc.Commands) != 1 || len(desc.Skills) != 1 {
		t.Fatalf("unexpected description: %+v err=%v", desc, err)
	}

	reqBody := fmt.Sprintf(`{"agentName":"demo","packDir":%q,"options":{"team":"payments"}}`, packDir)
	var initBuf bytes.Buffer
	if code := Serve(p, []string{"--plan-init"}, strings.NewReader(reqBody), &initBuf, &errBuf); code != 0 {
		t.Fatalf("plan-init failed (%d): %s", code, errBuf.String())
	}
	var initResp PlanResponse
	if err := json.Unmarshal(initBuf.Bytes(), &initResp); err != nil || len(initResp.Operations) != 2 {
		t.Fatalf("unexpected init plan: %+v err=%v", initResp, err)
	}
	if initResp.Operations[1].Kind != "write_text" || initResp.Operations[1].Content != "team=payments env=dev\n" {
		t.Fatalf("expected rendered template content, got %+v", initResp.Operations[1])
	}

	var migBuf bytes.Buffer
	if code := Serve(p, []string{"--plan-migrate", "--from", "1", "--to", "2"}, strings.NewReader(reqBody), &migBuf, &errBuf); code != 0 {
		t.Fatalf("plan-migrate failed (%d): %s", code, errBuf.String())
	}
	var migResp PlanResponse
	if err := json.Unmarshal(migBuf.Bytes(), &migResp); err != nil || len(migResp.Operations) != 2 || migResp.Operations[0].Kind != "yaml_rename_key" {
		t.Fatalf("unexpected migrate plan: %+v err=%v", migResp, err)
	}

	var cmdBuf bytes.Buffer
	if code := Serve(p, []string{"--run-command", "whoami", "--", "a", "b"}, nil, &cmdBuf, &errBuf); code != 0 {
		t.Fatalf("run-command failed (%d): %s", code, errBuf.String())
	}
	if cmdBuf.String() != "args=a,b\n" {
		t.Fatalf("unexpected command output: %q", cmdBuf.String())
	}
}

// TestPackOptionValidation rejects missing required options and invalid choice values.
func TestPackOptionValidation(t *testing.T) {
	p := newTestPack()
	var out, errBuf bytes.Buffer
	if code := Serve(p, []string{"--plan-init"}, strings.NewReader(`{"agentName":"demo","options":{}}`), &out, &errBuf); code == 0 {
		t.Fatal("expected missing required option error")
	}
	errBuf.Reset()
	if code := Serve(p, []string{"--plan-init"}, strings.NewReader(`{"agentName":"demo","options":{"team":"x","env":"staging"}}`), &out, &errBuf); code == 0 {
		t.Fatal("expected invalid choice error")
	}
}
