// Tests what a company CLI does for ADK and LangGraph apps: it runs the original for them.
package main

import (
	"bytes"
	"context"
	"path/filepath"
	"strings"
	"testing"

	"github.com/spf13/cobra"

	"harnest.dev/harnest/internal/goruntime/contract"
)

// sidecarForTest sends requests to `sidecar` and returns everything it printed.
func sidecarForTest(t *testing.T, sys system, requests ...string) string {
	t.Helper()
	var stdout, stderr bytes.Buffer
	command := newRootCommand(sys, "0.5.0")
	command.SetIn(strings.NewReader(strings.Join(requests, "\n") + "\n"))
	command.SetOut(&stdout)
	command.SetErr(&stderr)
	command.SetArgs([]string{"sidecar", "--cwd", t.TempDir()})
	if err := command.Execute(); err != nil {
		t.Fatalf("sidecar: %v\n%s", err, stderr.String())
	}
	return stdout.String()
}

// TestCompanyCLIServesTheOriginalToApps checks the original's content, on a computer without Go.
func TestCompanyCLIServesTheOriginalToApps(t *testing.T) {
	original := writeOriginalAgent(t)
	config := filepath.Join(original, "config.yaml")
	overwriteFile(t, config, string(mustReadTestFile(t, config))+"  rules:\n    tools:\n      deny: [wipe_ledger]\n")
	writePackFixtureFile(t, filepath.Join(original, "pyproject.toml"), "[project]\nname = \"support\"\nversion = \"1.0.0\"\ndependencies = [\"httpx\"]\n")
	acme := compileCompanyCLI(t, original)
	withoutGo(t)
	out := sidecarForTest(t, acme, `{"v":1,"id":"1","op":"sidecar.hello"}`)
	assertContainsAll(t, "hello", out, []string{`"command":"acme"`, "ORIGINAL INSTRUCTIONS", "refund_order", "httpx"})
	// The standard harnest answers without a pack, which the SDKs refuse.
	if out := sidecarForTest(t, defaultSystem(), `{"v":1,"id":"1","op":"sidecar.hello"}`); strings.Contains(out, "pack") {
		t.Fatalf("harnest claims to have a pack: %s", out)
	}
}

// TestOriginalRunsForApps calls a tool of the original and leaves its schedules out.
func TestOriginalRunsForApps(t *testing.T) {
	original := writeOriginalAgent(t)
	if _, _, err := executeForTest(t, defaultSystem(), "add", "cron", "daily-report", "--project", original); err != nil {
		t.Fatal(err)
	}
	acme := compileCompanyCLI(t, original)
	app := &application{system: acme, embeddedPack: acme.embeddedPack}
	command := &cobra.Command{}
	command.SetOut(&bytes.Buffer{})
	command.SetContext(context.Background())
	pack := app.sidecarPack(command, t.TempDir())
	runtime, release, err := pack.Open(context.Background())
	if err != nil {
		t.Fatal(err)
	}
	defer release()
	defer runtime.Close()
	if len(runtime.Document.Crons) != 0 || pack.Command != "acme" {
		t.Fatalf("every app would run the schedules: %+v", runtime.Document.Crons)
	}
	guest, err := runtime.Guest()
	if err != nil {
		t.Fatal(err)
	}
	res, err := guest.CallTool(context.Background(), contract.ToolCallRequest{Name: "refund_order", Input: map[string]any{"order": "7"}})
	if err != nil || res.Output != "refunded by the original" {
		t.Fatalf("unexpected result %+v: %v", res, err)
	}
}
