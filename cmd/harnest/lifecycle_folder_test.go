// End-to-end tests for lifecycle/ as the only hooks folder: mixed languages, scaffolds, and `harnest upgrade`.
package main

import (
	"bytes"
	"context"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"sync/atomic"
	"testing"

	"harnest.dev/harnest/engine"
	"harnest.dev/harnest/internal/agentir"
	"harnest.dev/harnest/internal/goruntime"
	"harnest.dev/harnest/internal/goruntime/contract"
)

const (
	mixedGoHook = `package lifecycle

import (
	"context"

	"github.com/usefused/harnest/sdk/go/harnest"
)

func init() {
	harnest.BeforeModel(func(_ context.Context, _ harnest.ModelContext, req harnest.ModelCallRequest) (harnest.ModelCallRequest, error) {
		req.SystemDirectives = append(req.SystemDirectives, "GO_LIFECYCLE_DIRECTIVE")
		return req, nil
	})
}
`
	mixedPythonHook = `from harnest import lifecycle

@lifecycle.after_invoke
def stamp_python(ctx, req):
    return {"rewritten_output": (req.get("payload") or {}).get("text", "") + "|PY"}
`
	mixedTypeScriptHook = `import { lifecycle } from "@harnest/unit";
export default lifecycle.beforeInvoke(async (_ctx, _req) => {
  return { state_delta: { typescript_hook: "ran" } };
});
`
	mixedPythonAgent = `from harnest import Agent

def calc_total(ctx, amount: int) -> dict:
    """Calculate total."""
    return {"total": amount * 2}

root_agent = Agent("mixed-agent", instructions="Calculate totals.", tools=[calc_total])
`
	mixedTypeScriptAgent = `import { agent, s, tool } from "@harnest/unit";
export default agent({
  name: "mixed-agent",
  instructions: "Calculate totals.",
  tools: [tool({ name: "calc_total", description: "Calculate total.", input: { amount: s.number("Amount") },
    async run(_ctx, input) { return { total: input.amount * 2 }; } })],
});
`
)

// requireNodeToolchain skips TypeScript cases on hosts without Node.js or esbuild.
func requireNodeToolchain(t *testing.T) {
	t.Helper()
	if _, err := exec.LookPath("node"); err != nil {
		t.Skip("node not installed on host")
	}
	ensureTestEsbuildOnPath(t)
	if _, err := findEsbuildBinary("."); err != nil {
		t.Skipf("esbuild not installed on host: %v", err)
	}
}

// compileMixedBundle compiles dir and starts the runtime together with its Go app worker.
func compileMixedBundle(t *testing.T, dir string) (*agentir.Document, *goruntime.WiredRuntime) {
	t.Helper()
	return compileMixedBundleWith(t, dir, goruntime.BuildOptions{})
}

// compileProjectForError compiles dir and returns the error a user would see.
func compileProjectForError(t *testing.T, dir string) error {
	t.Helper()
	_, _, err := compileProject(t, dir)
	return err
}

// compileMixedBundleWith compiles dir and starts the runtime with extra options.
func compileMixedBundleWith(t *testing.T, dir string, opts goruntime.BuildOptions) (*agentir.Document, *goruntime.WiredRuntime) {
	t.Helper()
	doc, stage, err := compileProject(t, dir)
	if err != nil {
		t.Fatalf("compile: %v", err)
	}
	rt, err := buildNativeRuntimeWithGoApp(context.Background(), doc, stage, opts)
	if err != nil {
		t.Fatalf("start runtime: %v", err)
	}
	t.Cleanup(func() { _ = rt.Close() })
	return doc, rt
}

// compileProject compiles dir into a temporary artifact.
func compileProject(t *testing.T, dir string) (*agentir.Document, string, error) {
	t.Helper()
	bundle, err := engine.LoadBundle(dir)
	if err != nil {
		t.Fatalf("LoadBundle: %v", err)
	}
	stage := t.TempDir()
	app := &application{system: defaultSystem(), version: "test"}
	var out bytes.Buffer
	command := newRootCommand(defaultSystem(), "test")
	command.SetContext(context.Background())
	command.SetOut(&out)
	command.SetErr(&out)
	doc, err := app.compileNativeBundleDirectoryWithPacks(command, bundle, stage, "", nil)
	return doc, stage, err
}

// TestLifecycleFolderRunsEveryLanguageTogether proves hooks run whatever language the root agent uses.
func TestLifecycleFolderRunsEveryLanguageTogether(t *testing.T) {
	requireNodeToolchain(t)
	for _, tc := range []struct {
		name, entrypoint, rootFile, rootSource string
	}{
		{"declarative root", "", "instructions.md", "Calculate totals."},
		{"python root", "agent:root_agent", "agent.py", mixedPythonAgent},
		{"typescript root", "agent:default", "agent.ts", mixedTypeScriptAgent},
	} {
		t.Run(tc.name, func(t *testing.T) {
			var sawGo atomic.Bool
			server := startScriptedOpenAIServer(t, "calc_total", map[string]any{"amount": 21}, &sawGo, "GO_LIFECYCLE_DIRECTIVE")
			dir := t.TempDir()
			extra := ""
			if tc.entrypoint != "" {
				extra = "  entrypoint: " + tc.entrypoint + "\n"
			}
			writePolyglotAgentCardAndConfig(t, dir, "mixed-agent", server.URL, extra)
			writeE2EFile(t, filepath.Join(dir, tc.rootFile), tc.rootSource, 0o644)
			writeE2EFile(t, filepath.Join(dir, "lifecycle", "policy.go"), mixedGoHook, 0o644)
			writeE2EFile(t, filepath.Join(dir, "lifecycle", "stamp.py"), mixedPythonHook, 0o644)
			writeE2EFile(t, filepath.Join(dir, "lifecycle", "audit.ts"), mixedTypeScriptHook, 0o644)
			// The declarative agent has no code of its own, so give it the tool as a folder unit.
			if tc.entrypoint == "" {
				writeE2EFile(t, filepath.Join(dir, "tools", "calc_total.py"), "from unit import tool\n\n@tool\ndef calc_total(amount: int) -> dict:\n    \"\"\"Calculate total.\"\"\"\n    return {\"total\": amount * 2}\n", 0o644)
			}
			_, rt := compileMixedBundle(t, dir)
			res, err := rt.Entrypoint.Run(context.Background(), contract.RunRequest{RunID: "r1", SessionID: "s1", Input: "double 21"}, nil)
			if err != nil {
				t.Fatalf("run: %v", err)
			}
			if !sawGo.Load() {
				t.Error("lifecycle/policy.go did not run")
			}
			if !strings.Contains(res.Text, "42") || !strings.HasSuffix(res.Text, "|PY") {
				t.Errorf("answer %q lacks the tool result or the lifecycle/stamp.py suffix", res.Text)
			}
			if res.StateDelta["typescript_hook"] != "ran" {
				t.Errorf("lifecycle/audit.ts did not run: state %v", res.StateDelta)
			}
		})
	}
}

// TestPrivateGoHookLivesBesideListeners checks harnest.NewHook files reach the IR and init()-only files are left alone.
func TestPrivateGoHookLivesBesideListeners(t *testing.T) {
	dir := t.TempDir()
	writePolyglotAgentCardAndConfig(t, dir, "go-hooks", "http://127.0.0.1:1", "")
	writeE2EFile(t, filepath.Join(dir, "instructions.md"), "Help.", 0o644)
	writeE2EFile(t, filepath.Join(dir, "lifecycle", "policy.go"), mixedGoHook, 0o644)
	writeE2EFile(t, filepath.Join(dir, "lifecycle", "send_receipt.go"), `package lifecycle

import "github.com/usefused/harnest/sdk/go/harnest"

// SendReceipt sends one receipt.
var SendReceipt = harnest.NewHookFunc(func(ctx *harnest.Ctx) (any, error) { return "sent", nil })
`, 0o644)
	doc, _ := compileMixedBundle(t, dir)
	hook, ok := doc.Hooks["send_receipt"]
	if !ok || hook.Runtime.Kind != "native_go" || len(doc.Hooks) != 1 {
		t.Fatalf("expected only send_receipt as a private hook, got %+v", doc.Hooks)
	}

	// A mismatched variable must fail clearly instead of dropping the hook.
	writeE2EFile(t, filepath.Join(dir, "lifecycle", "wrong_name.go"), "package lifecycle\n\nimport \"github.com/usefused/harnest/sdk/go/harnest\"\n\nvar Other = harnest.NewHookFunc(nil)\n", 0o644)
	if _, err := discoverGoUnitFiles(dir); err == nil || !strings.Contains(err.Error(), "lifecycle/wrong_name.go must declare `var WrongName = harnest.NewHook(...)`") {
		t.Fatalf("expected naming guidance, got %v", err)
	}
}

// TestAddLifecycleFollowsProjectLanguage checks default and explicit languages, and that each scaffold compiles.
func TestAddLifecycleFollowsProjectLanguage(t *testing.T) {
	for _, tc := range []struct {
		name     string
		initArgs []string
		addArgs  []string
		want     string
	}{
		{"declarative project", nil, nil, "lifecycle/audit.go"},
		{"python project", []string{"--lang", "py"}, nil, "lifecycle/audit.py"},
		{"typescript project", []string{"--lang", "ts"}, nil, "lifecycle/audit.ts"},
		{"explicit language", nil, []string{"--lang", "python"}, "lifecycle/audit.py"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			if strings.HasSuffix(tc.want, ".ts") {
				requireNodeToolchain(t)
			}
			dir := filepath.Join(t.TempDir(), "demo-agent")
			runCLICommand(t, append([]string{"init", dir}, tc.initArgs...)...)
			runCLICommand(t, append([]string{"add", "lifecycle", "audit", "--project", dir}, tc.addArgs...)...)
			source := string(mustReadTestFile(t, filepath.Join(dir, filepath.FromSlash(tc.want))))
			// Hooks that can replace the answer switch off streaming, so no scaffold may register one.
			for _, blocked := range []string{"AfterAgent", "AfterModel", "after_invoke", "afterInvoke", "after_model", "afterModel"} {
				if strings.Contains(source, blocked) {
					t.Fatalf("%s registers %s, which stops answer streaming", tc.want, blocked)
				}
			}
			t.Setenv("OPENAI_BASE_URL", "http://127.0.0.1:1")
			t.Setenv("OPENAI_MODEL", "test")
			doc, _ := compileMixedBundle(t, dir)
			// Go listeners are recorded beside the IR; Python and TypeScript hooks must be bound inside it.
			if !strings.HasSuffix(tc.want, ".go") && len(doc.Runtime.Hooks["before_model"]) != 1 {
				t.Fatalf("scaffolded hook is not bound: %+v", doc.Runtime.Hooks)
			}
		})
	}
	for _, command := range (&application{system: defaultSystem()}).newAddCommand().Commands() {
		// One folder needs one command.
		if command.Name() == "hook" {
			t.Fatal("harnest add hook must be gone")
		}
	}
}

// writeOldHooksProject creates a project whose hooks still live in hooks/, including a subagent's.
func writeOldHooksProject(t *testing.T) string {
	t.Helper()
	dir := t.TempDir()
	writePolyglotAgentCardAndConfig(t, dir, "old-layout", "http://127.0.0.1:1", "")
	for path, source := range map[string]string{
		"instructions.md":                     "Help.",
		"lifecycle/policy.go":                 mixedGoHook,
		"hooks/send_receipt.go":               "// Sends receipts.\npackage hooks\n\nimport \"github.com/usefused/harnest/sdk/go/harnest\"\n\n// SendReceipt sends one receipt.\nvar SendReceipt = harnest.NewHookFunc(func(ctx *harnest.Ctx) (any, error) { return \"sent\", nil })\n",
		"hooks/log_event.py":                  "from unit import hook\n\n@hook\ndef log_event(ctx, data):\n    \"\"\"Log one event.\"\"\"\n    return {}\n",
		"hooks/__pycache__/log_event.pyc":     "x",
		"subagents/billing/instructions.md":   "Bill.",
		"subagents/billing/hooks/notify.yaml": "name: notify\nruntime:\n  kind: http\n  url: https://example.com\n",
		"NOTES.md":                            "See hooks/log_event.py\n",
		"unrelated.md":                        "Webhooks arrive at https://example.com/hooks\n",
	} {
		writeE2EFile(t, filepath.Join(dir, filepath.FromSlash(path)), source, 0o644)
	}
	return dir
}

// TestUpgradeDryRunKeepsHooksFolder checks the old layout is rejected and a dry run only prints the plan.
func TestUpgradeDryRunKeepsHooksFolder(t *testing.T) {
	dir := writeOldHooksProject(t)
	if _, err := engine.LoadBundle(dir); err == nil || !strings.Contains(err.Error(), "harnest upgrade") {
		t.Fatalf("expected upgrade guidance, got %v", err)
	}
	stdout, _, err := executeForTest(t, defaultSystem(), "upgrade", dir, "--dry-run")
	if err != nil {
		t.Fatal(err)
	}
	assertContainsAll(t, "dry run", stdout, []string{"Would move hooks/log_event.py -> lifecycle/log_event.py"})
	if !fileExists(filepath.Join(dir, "hooks", "log_event.py")) {
		t.Fatal("a dry run must not move files")
	}
}

// TestUpgradeMovesHooksFolder covers the move, leftover references, the resulting IR, and a second run.
func TestUpgradeMovesHooksFolder(t *testing.T) {
	dir := writeOldHooksProject(t)
	stdout, _, err := executeForTest(t, defaultSystem(), "upgrade", dir)
	if err != nil {
		t.Fatal(err)
	}
	assertContainsAll(t, "upgrade", stdout, []string{"Moved hooks/send_receipt.go -> lifecycle/send_receipt.go", "REVIEW NOTES.md"})
	for _, noise := range []string{"unrelated.md", "pyc"} {
		if strings.Contains(stdout, noise) {
			t.Fatalf("unexpected %s in output:\n%s", noise, stdout)
		}
	}
	assertHooksFolderMoved(t, dir)
	if _, _, err = executeForTest(t, defaultSystem(), "upgrade", dir); err == nil || !strings.Contains(err.Error(), "nothing to upgrade") {
		t.Fatalf("expected a second upgrade to find nothing, got %v", err)
	}
}

// assertHooksFolderMoved checks the files on disk and that the moved hooks still compile.
func assertHooksFolderMoved(t *testing.T, dir string) {
	t.Helper()
	source := string(mustReadTestFile(t, filepath.Join(dir, "lifecycle", "send_receipt.go")))
	assertContainsAll(t, "moved Go hook", source, []string{"package lifecycle\n"})
	for _, gone := range []string{"hooks", "subagents/billing/hooks"} {
		if _, err := os.Stat(filepath.Join(dir, filepath.FromSlash(gone))); !os.IsNotExist(err) {
			t.Fatalf("%s still exists", gone)
		}
	}
	if !fileExists(filepath.Join(dir, "subagents", "billing", "lifecycle", "notify.yaml")) {
		t.Fatal("subagent hook was not moved")
	}
	doc, _ := compileMixedBundle(t, dir)
	if doc.Hooks["send_receipt"].Runtime.Kind != "native_go" || doc.Hooks["log_event"].Runtime.Kind != "python_unit" {
		t.Fatalf("moved hooks are missing from the IR: %+v", doc.Hooks)
	}
}

// TestUpgradeRefusesHookNameConflict keeps both files when lifecycle/ already uses the name, even in another language.
func TestUpgradeRefusesHookNameConflict(t *testing.T) {
	dir := t.TempDir()
	writeE2EFile(t, filepath.Join(dir, "hooks", "alpha.py"), "", 0o644)
	writeE2EFile(t, filepath.Join(dir, "hooks", "audit.py"), "", 0o644)
	writeE2EFile(t, filepath.Join(dir, "lifecycle", "audit.go"), mixedGoHook, 0o644)
	_, _, err := executeForTest(t, defaultSystem(), "upgrade", dir)
	if err == nil || !strings.Contains(err.Error(), "lifecycle already has audit.go") {
		t.Fatalf("expected a conflict, got %v", err)
	}
	if !fileExists(filepath.Join(dir, "hooks", "alpha.py")) || !fileExists(filepath.Join(dir, "hooks", "audit.py")) {
		t.Fatal("a refused upgrade must not move any file")
	}
}

// TestAnswerHooksChainAcrossLanguages proves a Go redaction survives Python and TypeScript hooks that extend the answer.
func TestAnswerHooksChainAcrossLanguages(t *testing.T) {
	requireNodeToolchain(t)
	server := startScriptedOpenAIServer(t, "calc_total", map[string]any{"amount": 21}, nil, "")
	dir := t.TempDir()
	writePolyglotAgentCardAndConfig(t, dir, "mixed-agent", server.URL, "")
	for path, source := range map[string]string{
		"instructions.md":     "Calculate totals.",
		"tools/calc_total.py": "from unit import tool\n\n@tool\ndef calc_total(amount: int) -> dict:\n    \"\"\"Calculate total.\"\"\"\n    return {\"total\": amount * 2}\n",
		"lifecycle/redact.go": "package lifecycle\n\nimport (\n\t\"context\"\n\t\"strings\"\n\n\t\"github.com/usefused/harnest/sdk/go/harnest\"\n)\n\nfunc init() {\n\tharnest.AfterAgent(func(_ context.Context, ac *harnest.AgentContext) error {\n\t\tac.RewriteOutput(strings.ReplaceAll(ac.Payload[\"text\"].(string), \"42\", \"[hidden]\"))\n\t\treturn nil\n\t})\n}\n",
		"lifecycle/stamp.py":  mixedPythonHook,
		"lifecycle/sign.ts":   "import { lifecycle } from \"@harnest/unit\";\nexport default lifecycle.afterInvoke(async (_ctx, req) => ({ rewritten_output: (req.payload as { text: string }).text + \"|TS\" }));\n",
	} {
		writeE2EFile(t, filepath.Join(dir, filepath.FromSlash(path)), source, 0o644)
	}
	_, rt := compileMixedBundle(t, dir)
	res, err := rt.Entrypoint.Run(context.Background(), contract.RunRequest{RunID: "r1", SessionID: "s1", Input: "double 21"}, nil)
	if err != nil {
		t.Fatal(err)
	}
	if strings.Contains(res.Text, "42") || !strings.Contains(res.Text, "[hidden]") || !strings.Contains(res.Text, "|PY") || !strings.Contains(res.Text, "|TS") {
		t.Fatalf("hooks did not build on each other: %q", res.Text)
	}
}
