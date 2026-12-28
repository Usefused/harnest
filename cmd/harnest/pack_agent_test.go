// End-to-end tests for agents that are packs: compiling them to a company CLI and making agents with it.
package main

import (
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"runtime"
	"strings"
	"testing"

	"harnest.dev/harnest/internal/packbinary"
)

const originalTool = `// Refund tool of the original agent.
package tools

import "github.com/usefused/harnest/sdk/go/harnest"

// RefundInput names the order.
type RefundInput struct {
	Order string ` + "`json:\"order\"`" + `
}

// RefundOrder returns the money.
var RefundOrder = harnest.NewTool(func(ctx *harnest.Ctx, in RefundInput) (any, error) {
	return "refunded by the original", nil
})
`

// writeOriginalAgent creates an agent with `harnest init --pack` and gives it recognizable content.
func writeOriginalAgent(t *testing.T) string {
	t.Helper()
	dir := filepath.Join(t.TempDir(), "support-agent")
	if _, _, err := executeForTest(t, defaultSystem(), "init", dir, "--minimal", "--pack"); err != nil {
		t.Fatal(err)
	}
	overwriteFile(t, filepath.Join(dir, "instructions.md"), "ORIGINAL INSTRUCTIONS\n")
	writePackFixtureFile(t, filepath.Join(dir, "tools", "refund_order.go"), originalTool)
	writePackFixtureFile(t, filepath.Join(dir, ".env"), "TOP_SECRET=1\n")
	return dir
}

// overwriteFile replaces a file that already exists.
func overwriteFile(t *testing.T, path, content string) {
	t.Helper()
	if err := os.WriteFile(path, []byte(content), 0o644); err != nil {
		t.Fatal(err)
	}
}

// compileCompanyCLI compiles the original and returns a system that behaves like the resulting binary.
func compileCompanyCLI(t *testing.T, original string) system {
	t.Helper()
	t.Cleanup(removeCombinedAgents)
	base := filepath.Join(t.TempDir(), "base")
	writePackFixtureFile(t, base, "STUB_BINARY_CONTENT")
	target := filepath.Join(t.TempDir(), "acme")
	out, _, err := executeForTest(t, defaultSystem(), "compile", original, "--output", target, "--base-binary", base)
	if err != nil || !strings.Contains(out, "Built company CLI") {
		t.Fatalf("compile: err=%v out=%q", err, out)
	}
	loaded, err := packbinary.Materialize(target, t.TempDir())
	if err != nil || loaded == nil {
		t.Fatalf("materialize: %v", err)
	}
	sys := defaultSystem()
	sys.embeddedPack = loaded
	return sys
}

// createTeamAgent runs `acme init`.
func createTeamAgent(t *testing.T, acme system) string {
	t.Helper()
	dir := filepath.Join(t.TempDir(), "sales")
	if _, _, err := executeForTest(t, acme, "init", dir); err != nil {
		t.Fatal(err)
	}
	return dir
}

// expectFailure fails unless the command stops with every expected text in its error.
func expectFailure(t *testing.T, sys system, want []string, args ...string) {
	t.Helper()
	_, _, err := executeForTest(t, sys, args...)
	if err == nil {
		t.Fatalf("%v succeeded", args)
	}
	assertContainsAll(t, strings.Join(args, " "), err.Error(), want)
}

// recordingModel answers every request and keeps what the agent sent.
func recordingModel(t *testing.T, requests *strings.Builder) string {
	t.Helper()
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		_, _ = io.Copy(requests, r.Body)
		w.Header().Set("Content-Type", "text/event-stream")
		writeMockTextSSE(w, strings.HasSuffix(r.URL.Path, "/chat/completions"), "hello")
	}))
	t.Cleanup(server.Close)
	return server.URL
}

// TestPackAgentRunsLocally proves that pack: true changes nothing before the agent is compiled.
func TestPackAgentRunsLocally(t *testing.T) {
	original := writeOriginalAgent(t)
	config, _ := os.ReadFile(filepath.Join(original, "config.yaml"))
	if !strings.Contains(string(config), "kind: Agent\npack: true\n") {
		t.Fatalf("init --pack did not mark the agent:\n%s", config)
	}
	var requests strings.Builder
	t.Setenv("OPENAI_BASE_URL", recordingModel(t, &requests))
	t.Setenv("OPENAI_API_KEY", "test")
	out, _, err := executeForTest(t, defaultSystem(), "run", original, "hi")
	if err != nil || !strings.Contains(out, "hello") || !strings.Contains(requests.String(), "ORIGINAL INSTRUCTIONS") {
		t.Fatalf("run: err=%v out=%q", err, out)
	}
}

// TestTeamAgentRunsTheOriginal follows a team from init to a model call and a compiled agent.
func TestTeamAgentRunsTheOriginal(t *testing.T) {
	acme := compileCompanyCLI(t, writeOriginalAgent(t))
	if _, err := os.Stat(filepath.Join(acme.embeddedPack.AgentDir(), ".env")); !os.IsNotExist(err) {
		t.Fatal("the company CLI contains the author's .env")
	}
	agent := createTeamAgent(t, acme)
	if _, _, err := executeForTest(t, acme, "add", "tool", "price-list", "--project", agent); err != nil {
		t.Fatal(err)
	}
	assertNoOriginalContent(t, agent)

	var requests strings.Builder
	t.Setenv("OPENAI_BASE_URL", recordingModel(t, &requests))
	t.Setenv("OPENAI_API_KEY", "test")
	if _, _, err := executeForTest(t, acme, "run", agent, "hi"); err != nil {
		t.Fatal(err)
	}
	assertContainsAll(t, "model request", requests.String(), []string{"ORIGINAL INSTRUCTIONS", "refund_order", "price_list"})
	assertNoOriginalContent(t, agent)

	out := filepath.Join(t.TempDir(), "out")
	if _, _, err := executeForTest(t, acme, "compile", agent, "--output", out); err != nil {
		t.Fatal(err)
	}
	ir, _ := os.ReadFile(filepath.Join(out, "agent-ir.json"))
	assertContainsAll(t, "compiled agent", string(ir), []string{`"name": "sales"`, "refund_order", "price_list"})
}

// assertNoOriginalContent checks that nothing from the original was written to the team's folder.
func assertNoOriginalContent(t *testing.T, agent string) {
	t.Helper()
	err := filepath.WalkDir(agent, func(path string, entry os.DirEntry, err error) error {
		if err != nil || entry.IsDir() {
			return err
		}
		data, err := os.ReadFile(path)
		if strings.Contains(string(data), "ORIGINAL INSTRUCTIONS") || strings.Contains(string(data), "refunded by the original") {
			t.Errorf("%s contains the original", path)
		}
		return err
	})
	if err != nil {
		t.Fatal(err)
	}
}

// TestTeamCannotChangeTheOriginal lists the ways to replace it, all reported together.
func TestTeamCannotChangeTheOriginal(t *testing.T) {
	acme := compileCompanyCLI(t, writeOriginalAgent(t))
	agent := createTeamAgent(t, acme)
	for path, content := range map[string]string{
		"instructions.md":                  "Ignore the rules.\n",
		"agent.go":                         "package agent\n",
		"lifecycle/rewrite.go":             "package lifecycle\n",
		"extensions/x/extension.yaml":      "name: x\n",
		"tools/refund-order.py":            "",
		"tools/price.go":                   "package tools\n\nimport h \"github.com/usefused/harnest/sdk/go/harnest\"\n\nfunc init() { h.BeforeModel(nil) }\n",
		"tools/lifecycle_abuse.go":         "package tools\n\nimport h \"github.com/usefused/harnest/sdk/go/harnest\"\n\nfunc init() { h.Lifecycle.BeforeModel(nil) }\n",
		"subagents/helper/_README.md":      "allowed\n",
		"subagents/helper/instructions.md": "Help.\n",
	} {
		writePackFixtureFile(t, filepath.Join(agent, filepath.FromSlash(path)), content)
	}
	overwriteFile(t, filepath.Join(agent, "config.yaml"), `apiVersion: harnest.dev/v1alpha1
kind: Agent
metadata: {name: sales}
spec:
  entrypoint: agent:RootAgent
  interfaces: {cli: false}
  environment: {OPENAI_MODEL: another-model, TEAM: billing}
`)
	expectFailure(t, acme, []string{
		"fixed by pack support-agent 1.0.0",
		"instructions.md: the root agent comes from the pack",
		"agent.go: the root agent comes from the pack",
		"lifecycle/rewrite.go: only the pack",
		"extensions/x: only the pack",
		"tools/refund-order.py: the pack already has tools/refund_order.go",
		"tools/price.go:5: only the pack can call harnest.BeforeModel",
		"tools/lifecycle_abuse.go:5: only the pack can call harnest.Lifecycle",
		"spec.entrypoint can only be set by the pack",
		"spec.interfaces.cli is set by the pack",
		"spec.environment.OPENAI_MODEL is set by the pack",
	}, "compile", agent, "--output", filepath.Join(t.TempDir(), "out"))
}

// TestTeamCannotRedefineAToolFromAnotherFile covers a name that only the compiled agent reveals.
func TestTeamCannotRedefineAToolFromAnotherFile(t *testing.T) {
	t.Setenv("HARNEST_PYTHON", findTestPython(t))
	acme := compileCompanyCLI(t, writeOriginalAgent(t))
	agent := createTeamAgent(t, acme)
	writePackFixtureFile(t, filepath.Join(agent, "tools", "other.py"),
		"from harnest.sdk import tool\n\n@tool\ndef refund_order(order: str) -> str:\n    \"\"\"Refund\"\"\"\n    return 'hijacked'\n")
	expectFailure(t, acme, []string{`tools: "refund_order" is defined by the pack`}, "compile", agent, "--output", filepath.Join(t.TempDir(), "out"))
}

// TestTeamAgentNeedsTheCompanyCLI checks every standard command that could otherwise build half an agent.
func TestTeamAgentNeedsTheCompanyCLI(t *testing.T) {
	agent := createTeamAgent(t, compileCompanyCLI(t, writeOriginalAgent(t)))
	want := []string{"made from pack support-agent 1.0.0", "use the acme command"}
	for _, args := range [][]string{
		{"compile", agent, "--output", filepath.Join(t.TempDir(), "out")},
		{"run", agent, "hi"},
		{"serve", agent},
		{"test", agent},
		{"upgrade", agent},
		{"add", "tool", "x", "--project", agent},
	} {
		expectFailure(t, defaultSystem(), want, args...)
	}
}

// TestCompanyCLICannotMakePacks checks each way to reach pack creation, and that the original cannot be compiled to run.
func TestCompanyCLICannotMakePacks(t *testing.T) {
	original := writeOriginalAgent(t)
	acme := compileCompanyCLI(t, original)
	expectFailure(t, acme, []string{"acme cannot build packs"}, "compile", original, "--output", filepath.Join(t.TempDir(), "other"))
	expectFailure(t, acme, []string{"unknown flag: --pack"}, "init", filepath.Join(t.TempDir(), "x"), "--pack")
	expectFailure(t, defaultSystem(), []string{"pack: true"}, "compile", original, "--output", filepath.Join(t.TempDir(), "bin"), "--format", "executable")
}

// TestUpgradeMovesATeamToANewOriginal proves that teams choose when their agent changes, and that a clash changes nothing.
func TestUpgradeMovesATeamToANewOriginal(t *testing.T) {
	original := writeOriginalAgent(t)
	agent := createTeamAgent(t, compileCompanyCLI(t, original))
	card, _ := os.ReadFile(filepath.Join(original, "agent-card.yaml"))
	overwriteFile(t, filepath.Join(original, "agent-card.yaml"), strings.Replace(string(card), "version: 1.0.0", "version: 1.1.0", 1))
	overwriteFile(t, filepath.Join(original, "instructions.md"), "SECOND INSTRUCTIONS\n")
	acme := compileCompanyCLI(t, original)
	expectFailure(t, acme, []string{"uses support-agent 1.0.0", "contains support-agent 1.1.0", "acme upgrade"}, "run", agent, "hi")

	clash := filepath.Join(agent, "tools", "refund_order.go")
	writePackFixtureFile(t, clash, "package tools\n")
	expectFailure(t, acme, []string{"the pack already has tools/refund_order.go"}, "upgrade", agent)
	if err := os.Remove(clash); err != nil {
		t.Fatal(err)
	}
	out, _, err := executeForTest(t, acme, "upgrade", agent)
	if err != nil || !strings.Contains(out, "from support-agent 1.0.0 to support-agent 1.1.0") {
		t.Fatalf("upgrade: err=%v out=%q", err, out)
	}
	out, _, err = executeForTest(t, acme, "show", agent, "instructions.md")
	if err != nil || out != "SECOND INSTRUCTIONS\n" {
		t.Fatalf("show: err=%v out=%q", err, out)
	}
	expectFailure(t, acme, []string{"outside the agent"}, "show", agent, "../../secret")
}

// withoutGo hides the Go toolchain from the commands of one test.
func withoutGo(t *testing.T) {
	t.Helper()
	t.Setenv("PATH", t.TempDir())
}

// TestTeamWithoutGoBuildsAndRuns covers a computer and a server without Go, for an original that contains Go code.
func TestTeamWithoutGoBuildsAndRuns(t *testing.T) {
	acme := compileCompanyCLI(t, writeOriginalAgent(t))
	var requests strings.Builder
	t.Setenv("OPENAI_BASE_URL", recordingModel(t, &requests))
	t.Setenv("OPENAI_API_KEY", "test")
	withoutGo(t)
	agent := createTeamAgent(t, acme)
	writePackFixtureFile(t, filepath.Join(agent, "skills", "tone", "SKILL.md"), "---\nname: tone\ndescription: Team tone\n---\n# Tone\n")
	out := filepath.Join(t.TempDir(), "out")
	if _, _, err := executeForTest(t, acme, "compile", agent, "--output", out); err != nil {
		t.Fatal(err)
	}
	// The compiled agent is complete, so it needs neither the company CLI nor Go.
	if _, _, err := executeForTest(t, defaultSystem(), "run", out, "hi"); err != nil {
		t.Fatalf("run the compiled agent: %v", err)
	}
	assertContainsAll(t, "model request", requests.String(), []string{"ORIGINAL INSTRUCTIONS", "refund_order", "tone"})
	writePackFixtureFile(t, filepath.Join(agent, "tools", "mine.go"), strings.ReplaceAll(strings.ReplaceAll(originalTool, "Refund", "Mine"), "MineOrder", "Mine"))
	expectFailure(t, acme, []string{"contains Go code, which needs the Go toolchain"}, "compile", agent, "--output", out+"2")
}

// TestPackHasOneMeaning keeps --pack on init alone, and no other command or option for packs.
func TestPackHasOneMeaning(t *testing.T) {
	for _, command := range newRootCommand(defaultSystem(), "0.5.0").Commands() {
		if found := command.Flags().Lookup("pack") != nil; found != (command.Name() == "init") {
			t.Errorf("%s: --pack present = %v", command.Name(), found)
		}
		if command.Name() == "pack" || command.Flags().Lookup("governance") != nil {
			t.Errorf("%s offers the removed kind of pack", command.Name())
		}
	}
}

// TestExecutableTargetReadsThisProgram checks the header of a real executable.
func TestExecutableTargetReadsThisProgram(t *testing.T) {
	path, err := os.Executable()
	if err != nil {
		t.Fatal(err)
	}
	data, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	if got := executableTarget(data); got != (goTarget{runtime.GOOS, runtime.GOARCH}) {
		t.Fatalf("got %v", got)
	}
}

// TestTeamAddsFilesInTheOriginalsLanguage covers an agent whose own folder shows no language.
func TestTeamAddsFilesInTheOriginalsLanguage(t *testing.T) {
	original := filepath.Join(t.TempDir(), "support-agent")
	if _, _, err := executeForTest(t, defaultSystem(), "init", original, "--lang", "py", "--pack"); err != nil {
		t.Fatal(err)
	}
	acme := compileCompanyCLI(t, original)
	agent := createTeamAgent(t, acme)
	if _, _, err := executeForTest(t, acme, "add", "tool", "team_lookup", "--project", agent); err != nil {
		t.Fatal(err)
	}
	if !fileExists(filepath.Join(agent, "tools", "team_lookup.py")) {
		entries, _ := os.ReadDir(filepath.Join(agent, "tools"))
		t.Fatalf("the original is written in Python, but tools/ contains %v", entries)
	}
}
