// Verifies loading, validation and discovery of explicitly selected harnest-loop bundles
// (spec.framework.name: harnest) and that the Python contract never absorbs loop-only settings.
package engine

import (
	"encoding/json"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"harnest.dev/harnest/internal/agentir"
)

// writeZeroCodeNativeAgent writes a zero-code native bundle (config.yaml + instructions.md + agent-card.yaml) without pyproject.toml.
func writeZeroCodeNativeAgent(t *testing.T, project, name, configYAML, instructions string) string {
	t.Helper()
	directory := filepath.Join(project, "agents", name)
	// Create the agent directory tree for the test fixture.
	if err := os.MkdirAll(directory, 0o755); err != nil {
		t.Fatal(err)
	}
	mustWrite(t, filepath.Join(directory, "config.yaml"), configYAML)
	// Write instructions.md only when non-empty so tests can also exercise agent.go without instructions.md.
	if instructions != "" {
		mustWrite(t, filepath.Join(directory, "instructions.md"), instructions)
	}
	mustWrite(t, filepath.Join(directory, "agent-card.yaml"), fmt.Sprintf(`name: %s
description: Go-native Harnest by Fused agent.
version: 1.0.0
supportedInterfaces:
  - url: https://example.com/a2a
    protocolBinding: JSONRPC
    protocolVersion: "1.0"
capabilities:
  streaming: true
defaultInputModes: [text/plain]
defaultOutputModes: [text/plain]
skills:
  - id: answer
    name: Answer
    description: Answer questions.
    tags: [support]
`, name))
	return directory
}

// TestLoadBundleDefaultsRuntimeForZeroCodeAndAgentGo verifies zero-code and agent.go loop bundle defaults.
func TestLoadBundleDefaultsRuntimeForZeroCodeAndAgentGo(t *testing.T) {
	project := t.TempDir()
	configYAML := `apiVersion: harnest.dev/v1alpha1
kind: Agent
metadata:
  name: go-native-bot
spec:
  framework:
    name: harnest
  enabled: true
`
	dir := writeZeroCodeNativeAgent(t, project, "go-native-bot", configYAML, "Answer concisely.\n")
	mustWrite(t, filepath.Join(dir, "tools", "lookup.yaml"), "description: Lookup\nruntime:\n  kind: http\n  url: https://api.example.com/lookup\n")
	bundle, err := LoadBundle(dir)
	// Confirm zero-code native bundle loads cleanly without agent.go, agent.py, or pyproject.toml.
	if err != nil {
		t.Fatalf("LoadBundle failed for zero-code native agent: %v", err)
	}
	assertZeroCodeNativeBundleDefaults(t, bundle)

	goDir := writeZeroCodeNativeAgent(t, project, "go-code-bot", strings.ReplaceAll(configYAML, "go-native-bot", "go-code-bot"), "")
	mustWrite(t, filepath.Join(goDir, "agent.go"), "package main\n\nvar RootAgent = struct{}{}\n")
	goBundle, err := LoadBundle(goDir)
	// Confirm agent.go native bundle defaults spec.entrypoint to agent:RootAgent and allows omitted instructions.md.
	if err != nil {
		t.Fatalf("LoadBundle failed for agent.go native bundle: %v", err)
	}
	assertAgentGoNativeBundleDefaults(t, goBundle)
}

// assertZeroCodeNativeBundleDefaults verifies explicit framework, empty entrypoint, packaging=none, and instructions path.
func assertZeroCodeNativeBundleDefaults(t *testing.T, bundle Bundle) {
	t.Helper()
	// Confirm the explicit loop selection survives loading untouched.
	if !bundle.Config.Spec.Framework.IsLoopEngine() {
		t.Fatalf("expected explicit framework 'harnest', got %q", bundle.Config.Spec.Framework.Name)
	}
	// Confirm zero-code native bundles leave spec.entrypoint empty.
	if bundle.Config.Spec.Entrypoint != "" {
		t.Fatalf("expected omitted entrypoint to stay '', got %q", bundle.Config.Spec.Entrypoint)
	}
	// Confirm pure native bundles default runtime packaging to none.
	if bundle.Config.Spec.Runtime.Packaging != "none" {
		t.Fatalf("expected zero-Python runtime packaging 'none', got %q", bundle.Config.Spec.Runtime.Packaging)
	}
	// Confirm instructions.md path was resolved and populated.
	if bundle.InstructionsPath == "" {
		t.Fatal("expected resolved InstructionsPath for zero-code native bundle")
	}
}

// assertAgentGoNativeBundleDefaults verifies agent:RootAgent entrypoint default, packaging=none, and optional instructions.md.
func assertAgentGoNativeBundleDefaults(t *testing.T, bundle Bundle) {
	t.Helper()
	// Confirm agent.go defaults omitted spec.entrypoint to agent:RootAgent.
	if bundle.Config.Spec.Entrypoint != "agent:RootAgent" {
		t.Fatalf("expected omitted agent.go entrypoint to default to 'agent:RootAgent', got %q", bundle.Config.Spec.Entrypoint)
	}
	// Confirm pure Go bundle defaults runtime packaging to none.
	if bundle.Config.Spec.Runtime.Packaging != "none" {
		t.Fatalf("expected pure Go runtime packaging 'none', got %q", bundle.Config.Spec.Runtime.Packaging)
	}
	// Confirm instructions.md is optional when agent.go defines inline instructions.
	if bundle.InstructionsPath != "" {
		t.Fatalf("expected empty InstructionsPath when agent.go omits instructions.md, got %q", bundle.InstructionsPath)
	}
}

// TestLoadBundleExplicitHarnestFrameworkAndPythonExtensionHostDefault verifies Python extension discovery defaults packaging to host.
func TestLoadBundleExplicitHarnestFrameworkAndPythonExtensionHostDefault(t *testing.T) {
	project := t.TempDir()
	configYAML := `apiVersion: harnest.dev/v1alpha1
kind: Agent
metadata:
  name: hybrid-bot
spec:
  framework:
    name: harnest
    mode: managed
`
	dir := writeZeroCodeNativeAgent(t, project, "hybrid-bot", configYAML, "Use Python extension.\n")
	mustWrite(t, filepath.Join(dir, "extensions", "py_audit", "extension.yaml"), `apiVersion: harnest.dev/v1alpha1
kind: Extension
metadata:
  name: py_audit
  version: 0.1.0
runtime:
  entrypoint: extension:extension
capabilities:
  - lifecycle.agent
`)
	mustWrite(t, filepath.Join(dir, "extensions", "py_audit", "extension.py"), "extension = object()\n")
	bundle, err := LoadBundle(dir)
	// Confirm hybrid native bundle with a Python extension loads cleanly and defaults packaging to host.
	if err != nil {
		t.Fatalf("LoadBundle failed for hybrid native agent: %v", err)
	}
	// Confirm framework remains harnest.
	if bundle.Config.Spec.Framework.Name != "harnest" {
		t.Fatalf("expected framework 'harnest', got %q", bundle.Config.Spec.Framework.Name)
	}
	// Confirm Python extension sets runtime packaging default to host.
	if bundle.Config.Spec.Runtime.Packaging != "host" {
		t.Fatalf("expected Python-using native agent packaging 'host', got %q", bundle.Config.Spec.Runtime.Packaging)
	}
}

// TestLoadBundleRejectsInvalidNativeConfigs verifies YAML entrypoint rejection, packaging conflicts, package on harnest, and missing modules.
func TestLoadBundleRejectsInvalidNativeConfigs(t *testing.T) {
	t.Run("rejects-yaml-and-plugin-package", verifyRejectedYAMLEntrypointAndPluginPackage)
	t.Run("rejects-packaging-conflict-and-missing-modules", verifyRejectedPackagingAndMissingModules)
}

// verifyRejectedYAMLEntrypointAndPluginPackage confirms *.yaml entrypoints and spec.framework.package on harnest fail closed.
func verifyRejectedYAMLEntrypointAndPluginPackage(t *testing.T) {
	project := t.TempDir()
	yamlDir := writeZeroCodeNativeAgent(t, project, "yaml-entry", "apiVersion: harnest.dev/v1alpha1\nkind: Agent\nmetadata:\n  name: yaml-entry\nspec:\n  framework:\n    name: harnest\n  entrypoint: agent.yaml\n", "Hi\n")
	// Confirm *.yaml entrypoints are rejected by module:symbol validation.
	if _, err := LoadBundle(yamlDir); err == nil || !strings.Contains(err.Error(), "module:symbol") {
		t.Fatalf("expected module:symbol rejection for agent.yaml entrypoint, got %v", err)
	}

	pkgDir := writeZeroCodeNativeAgent(t, project, "bad-pkg", "apiVersion: harnest.dev/v1alpha1\nkind: Agent\nmetadata:\n  name: bad-pkg\nspec:\n  framework:\n    name: harnest\n    package: harnest-extra>=0.1\n", "Hi\n")
	// Confirm built-in harnest framework rejects spec.framework.package.
	if _, err := LoadBundle(pkgDir); err == nil || !strings.Contains(err.Error(), "only for framework plugins") {
		t.Fatalf("expected plugin-package rejection, got %v", err)
	}
}

// verifyRejectedPackagingAndMissingModules confirms packaging=none with Python extensions and missing entrypoint modules fail.
func verifyRejectedPackagingAndMissingModules(t *testing.T) {
	project := t.TempDir()
	packDir := writeZeroCodeNativeAgent(t, project, "bad-pack", "apiVersion: harnest.dev/v1alpha1\nkind: Agent\nmetadata:\n  name: bad-pack\nspec:\n  framework:\n    name: harnest\n  runtime:\n    packaging: none\n", "Hi\n")
	mustWrite(t, filepath.Join(packDir, "extensions", "py_ext", "extension.yaml"), "apiVersion: harnest.dev/v1alpha1\nkind: Extension\nmetadata:\n  name: py_ext\n  version: 0.1.0\nruntime:\n  entrypoint: extension:extension\n")
	mustWrite(t, filepath.Join(packDir, "extensions", "py_ext", "extension.py"), "extension = object()\n")
	// Confirm contradictory packaging=none fails when a Python extension is present.
	if _, err := LoadBundle(packDir); err == nil || !strings.Contains(err.Error(), "cannot be \"none\"") {
		t.Fatalf("expected packaging conflict error, got %v", err)
	}

	noModDir := writeZeroCodeNativeAgent(t, project, "no-mod", "apiVersion: harnest.dev/v1alpha1\nkind: Agent\nmetadata:\n  name: no-mod\nspec:\n  framework:\n    name: harnest\n  entrypoint: missing_mod:RootAgent\n", "Hi\n")
	// Confirm unresolvable module:symbol fails when neither .go nor .py module exists.
	if _, err := LoadBundle(noModDir); err == nil || !strings.Contains(err.Error(), "does not exist") {
		t.Fatalf("expected missing entrypoint module error, got %v", err)
	}

	adkDir := writeAgent(t, project, "no-adk-entry", true)
	mustWrite(t, filepath.Join(adkDir, "config.yaml"), "apiVersion: harnest.dev/v1alpha1\nkind: Agent\nmetadata:\n  name: no-adk-entry\nspec:\n  framework:\n    name: adk\n  runtime:\n    version: \"3.12\"\n    dependencyFile: pyproject.toml\n")
	// Confirm Python frameworks keep the v0.5.1 contract: an explicit module:symbol entrypoint.
	if _, err := LoadBundle(adkDir); err == nil || !strings.Contains(err.Error(), "module:symbol") {
		t.Fatalf("expected missing entrypoint error for adk, got %v", err)
	}
}

// TestE2EZeroCodeBundleDiscoverToValidatedIR verifies end-to-end discovery, LoadBundle, LoadDeclarativeBundle, and agent-ir.json round-trip.
func TestE2EZeroCodeBundleDiscoverToValidatedIR(t *testing.T) {
	project := t.TempDir()
	configYAML := `apiVersion: harnest.dev/v1alpha1
kind: Agent
metadata:
  name: e2e-declarative
spec:
  framework:
    name: harnest
  enabled: true
`
	dir := writeZeroCodeNativeAgent(t, project, "e2e-declarative", configYAML, "Reply helpfully.\n")
	mustWrite(t, filepath.Join(dir, "skills", "guide", "SKILL.md"), "---\nname: guide\ndescription: Guide\n---\nBody.\n")
	loadedBundle, err := LoadBundle(dir)
	// Confirm zero-code bundle loads via LoadBundle.
	if err != nil {
		t.Fatalf("LoadBundle failed: %v", err)
	}
	bundles, err := Discover(testPlan(project))
	// Confirm Discover enumerates the zero-code native bundle with its explicit harnest framework.
	if err != nil || len(bundles) != 1 || loadedBundle.Config.Spec.Framework.Name != "harnest" {
		t.Fatalf("Discover failed or unexpected framework: err=%v bundles=%#v", err, bundles)
	}
	verifyDeclarativeIRRoundTrip(t, dir, bundles[0].Config.Metadata.Name)
}

// verifyDeclarativeIRRoundTrip compiles a zero-code bundle to agent-ir.json on disk and verifies LoadFile + ValidateDeep.
func verifyDeclarativeIRRoundTrip(t *testing.T, dir, fallbackName string) {
	t.Helper()
	doc, err := agentir.LoadDeclarativeBundle(dir, fallbackName)
	// Confirm LoadDeclarativeBundle produces valid IR from config.yaml + instructions.md + folders.
	if err != nil {
		t.Fatalf("LoadDeclarativeBundle failed: %v", err)
	}
	irBytes, err := json.MarshalIndent(doc, "", "  ")
	// Confirm canonical Document marshals cleanly to JSON.
	if err != nil {
		t.Fatalf("marshal agent-ir.json failed: %v", err)
	}
	irPath := filepath.Join(dir, "agent-ir.json")
	mustWrite(t, irPath, string(irBytes))
	loaded, err := agentir.LoadFile(irPath)
	// Confirm LoadFile decodes the written agent-ir.json strictly.
	if err != nil {
		t.Fatalf("agentir.LoadFile failed: %v", err)
	}
	// Confirm deep validation passes on the reloaded IR artifact.
	if err := agentir.ValidateDeep(loaded); err != nil {
		t.Fatalf("agentir.ValidateDeep failed: %v", err)
	}
	// Confirm zero-Python native agent entrypoint and runtime packaging=none.
	if loaded.Entrypoint.Kind != "agent" || loaded.Runtime.Python.Required || loaded.Runtime.Python.Packaging != "none" {
		t.Fatalf("unexpected compiled IR: entrypoint=%#v runtime=%#v", loaded.Entrypoint, loaded.Runtime)
	}
}

// TestPythonBundlesRejectLoopOnlySettings verifies the Python engine never silently accepts keys only the loop engine honors.
func TestPythonBundlesRejectLoopOnlySettings(t *testing.T) {
	cases := []struct {
		name    string
		extra   string
		wantKey string
	}{
		{name: "packaging", extra: "  runtime:\n    version: \"3.12\"\n    dependencyFile: pyproject.toml\n    packaging: host\n", wantKey: "spec.runtime.packaging"},
		{name: "storage", extra: "  storage:\n    sessions:\n      kind: sqlite\n", wantKey: "spec.storage"},
		{name: "telemetry", extra: "  telemetry:\n    enabled: true\n", wantKey: "spec.telemetry"},
		{name: "auth", extra: "  auth:\n    mode: none\n", wantKey: "spec.auth"},
		{name: "unit target", extra: "  units:\n    rust:\n      artifact: bin/a.wasm\n      target: wasm\n", wantKey: "spec.units.rust.target"},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			directory := writeAgent(t, t.TempDir(), "py-loop-only", true)
			path := filepath.Join(directory, "config.yaml")
			original, err := os.ReadFile(path)
			if err != nil {
				t.Fatal(err)
			}
			updated := string(original)
			// Replace the runtime block when the case supplies its own, otherwise append the extra spec key.
			if strings.HasPrefix(tc.extra, "  runtime:") {
				updated = strings.Replace(updated, "  runtime:\n    version: \"3.12\"\n    dependencyFile: pyproject.toml\n", tc.extra, 1)
			} else {
				updated += tc.extra
			}
			mustWrite(t, path, updated)
			_, err = LoadBundle(directory)
			// The error must name the key and the explicit opt-in that makes it valid.
			if err == nil || !strings.Contains(err.Error(), tc.wantKey) || !strings.Contains(err.Error(), `spec.framework.name is "harnest"`) {
				t.Fatalf("expected loop-only rejection for %s, got %v", tc.wantKey, err)
			}
		})
	}
}

// TestLoopBundleRejectsPythonAuthoredAgent verifies agent.py is an explicit error on the loop engine, with or without an entrypoint.
func TestLoopBundleRejectsPythonAuthoredAgent(t *testing.T) {
	const want = "does not support agent.py"
	configYAML := "apiVersion: harnest.dev/v1alpha1\nkind: Agent\nmetadata:\n  name: py-loop\nspec:\n  framework:\n    name: harnest\n"
	cases := map[string]string{"implicit entrypoint": configYAML, "explicit entrypoint": configYAML + "  entrypoint: agent:root_agent\n"}
	for name, config := range cases {
		t.Run(name, func(t *testing.T) {
			dir := writeZeroCodeNativeAgent(t, t.TempDir(), "py-loop", config, "Hi\n")
			mustWrite(t, filepath.Join(dir, "agent.py"), "root_agent = object()\n")
			// Python-authored root agents are unsupported on the loop engine; tools/*.py units remain fine.
			if _, err := LoadBundle(dir); err == nil || !strings.Contains(err.Error(), want) {
				t.Fatalf("expected agent.py rejection, got %v", err)
			}
		})
	}
}

// TestOmittedFrameworkNeverSelectsLoopEngine verifies an omitted spec.framework keeps the Python contract and error surface.
func TestOmittedFrameworkNeverSelectsLoopEngine(t *testing.T) {
	dir := writeZeroCodeNativeAgent(t, t.TempDir(), "no-framework", "apiVersion: harnest.dev/v1alpha1\nkind: Agent\nmetadata:\n  name: no-framework\nspec:\n  enabled: true\n", "Hi\n")
	// A zero-code folder without an explicit loop selection must fail like any incomplete Python project.
	if _, err := LoadBundle(dir); err == nil || !strings.Contains(err.Error(), "module:symbol") {
		t.Fatalf("expected the Python entrypoint error for an omitted framework, got %v", err)
	}
}
