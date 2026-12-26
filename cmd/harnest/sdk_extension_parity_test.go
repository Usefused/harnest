// Checks TypeScript extension installation, compilation and invocation through the public CLI.
package main

import (
	"path/filepath"
	"slices"
	"testing"

	"harnest.dev/harnest/cmd/harnest-agent/goappbridge"
	"harnest.dev/harnest/internal/agentir"
	"harnest.dev/harnest/internal/goruntime"
	"harnest.dev/harnest/internal/goruntime/contract"
)

// TestSDKParityTypeScriptExtension loads a standalone package and calls its tool from a compiled agent.
func TestSDKParityTypeScriptExtension(t *testing.T) {
	ensureTestEsbuildOnPath(t)
	requireParityTools(t, "ts")
	source := filepath.Join(t.TempDir(), "audit")
	author := initProjectForTest(t, "author", "--lang", "ts", "--minimal")
	t.Chdir(author)
	// Validate the canonical scaffold and its manifest through the real install command.
	if _, _, err := executeForTest(t, defaultSystem(), "extensions", "init", "audit", "--output", source, "--contribute", "tools"); err != nil {
		t.Fatal(err)
	}
	assertFilesContain(t, source, map[string]string{"extension.yaml": "entrypoint: extension.ts", "extension.ts": "export const extension"})
	writeE2EFile(t, filepath.Join(source, "extension.ts"), `// Register a resource to prove the entrypoint was loaded.
import { registerProvider } from "@harnest/sdk";
registerProvider("resource", "audit", () => null);
`, 0644)
	writeE2EFile(t, filepath.Join(source, "tools", "audit_note.ts"), `// Returns a value from the installed extension.
import { tool, s } from "@harnest/sdk";
export default tool({
  description: "Read audit note.",
  input: { note: s.string("Note") },
  /** Record the name of the loaded extension and the requested note. */
  async run(_ctx, input) { return "audit:" + input.note; }
});
`, 0644)
	for _, lang := range []string{"go", "python", "ts"} {
		t.Run(lang, func(t *testing.T) {
			// The compiler and any Python worker should use the same supported interpreter.
			if lang == "python" {
				t.Setenv("HARNEST_PYTHON", parityPython(t))
			}
			checkExtensionProject(t, lang, source)
		})
	}
}

// checkExtensionProject installs the same package in each supported root language.
func checkExtensionProject(t *testing.T, lang, source string) {
	project := initProjectForTest(t, "review", "--lang", lang, "--minimal")
	// Installation must preserve the manifest and both kinds of contributions.
	if _, _, err := executeForTest(t, defaultSystem(), "extensions", "install", source, "--project", project); err != nil {
		t.Fatal(err)
	}
	out := filepath.Join(t.TempDir(), "out")
	// Compilation must preserve extension ownership and create the Node worker.
	if _, stderr, err := executeForTest(t, defaultSystem(), "compile", project, "--output", out); err != nil {
		t.Fatalf("compile: %v %s", err, stderr)
	}
	doc, err := agentir.LoadFile(filepath.Join(out, "agent-ir.json"))
	// Each root language must lower the contributed tool to a real process worker.
	if err != nil || doc.Extensions["audit"].Language != "typescript" || doc.Tools["audit_note"].Runtime.Kind != "process_unit" {
		t.Fatalf("missing extension or tool metadata: %v", err)
	}
	// Verify both loading of the entrypoint and visibility of the contributed tool.
	if !doc.HasBinding("resource") || !slices.Contains(doc.Agents[doc.Entrypoint.ID].Tools, "audit_note") {
		t.Fatalf("extension registrations missing: %v %v", doc.Runtime.Bindings, doc.Agents[doc.Entrypoint.ID].Tools)
	}
	runExtensionTool(t, doc, out)
}

// runExtensionTool ensures the runtime actually loads the emitted JavaScript.
func runExtensionTool(t *testing.T, doc *agentir.Document, out string) {
	rt, err := goappbridge.BuildRuntime(t.Context(), doc, out, goruntime.BuildOptions{StateDir: t.TempDir()})
	// The manifest alone cannot demonstrate that the SDK resolved correctly.
	if err != nil {
		t.Fatal(err)
	}
	defer rt.Close()
	unit := rt.Tools["audit_note"]
	// The tool must also be installed in the runtime catalog.
	if unit == nil {
		t.Fatal("extension tool is unavailable")
	}
	got, err := unit.Execute(t.Context(), contract.ToolCallRequest{Name: "audit_note", CallID: "call", InvocationID: "inv", Input: map[string]any{"note": "reviewed"}})
	// A successful invocation checks the bundled implementation and argument mapping.
	if err != nil || got.IsErr || got.Output != "audit:reviewed" {
		t.Fatalf("extension result: %+v %v", got, err)
	}
}
