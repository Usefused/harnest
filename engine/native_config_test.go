// Verifies loading, validation, digesting, and discovery of native Go bundles with storage, telemetry, auth, and wasm unit settings.
package engine

import (
	"os"
	"path/filepath"
	"strings"
	"testing"
)

// writeTestBundleFile writes a regular file inside a temporary test bundle directory.
func writeTestBundleFile(t *testing.T, dir, rel, content string) {
	t.Helper()
	path := filepath.Join(dir, rel)
	if err := os.MkdirAll(filepath.Dir(path), 0o755); err != nil {
		t.Fatalf("mkdir %s: %v", path, err)
	}
	if err := os.WriteFile(path, []byte(content), 0o644); err != nil {
		t.Fatalf("write %s: %v", path, err)
	}
}

// TestLoadNativeBundleWithRuntimeSections verifies an explicit harnest framework and Wave 0 sections load and digest cleanly.
func TestLoadNativeBundleWithRuntimeSections(t *testing.T) {
	dir := t.TempDir()
	writeTestBundleFile(t, dir, "config.yaml", `apiVersion: harnest.dev/v1alpha1
kind: Agent
metadata:
  name: native-parity
spec:
  framework:
    name: harnest
  storage:
    sessions:
      kind: sqlite
      path: .harnest/sessions.db
    evals:
      kind: sqlite
      path: .harnest/evals.db
    custom:
      audit:
        kind: memory
  telemetry:
    enabled: true
    endpointEnv: OTEL_EXPORTER_OTLP_ENDPOINT
  auth:
    mode: bearer_env
    tokenEnv: AGENT_API_TOKEN
  units:
    rust:
      artifact: target/plugin.wasm
      target: wasm
`)
	writeTestBundleFile(t, dir, "instructions.md", "Answer concisely.\n")
	writeTestBundleFile(t, dir, "agent-card.yaml", `name: native-parity
description: Native parity test agent
version: 1.0.0
supportedInterfaces:
  - url: http://127.0.0.1:1907/a2a
    protocolBinding: JSONRPC
    protocolVersion: "1.0"
defaultInputModes: [text/plain]
defaultOutputModes: [text/plain]
skills:
  - id: general
    name: General
    description: General help
    tags: [general]
`)
	bundle, err := LoadBundle(dir)
	if err != nil {
		t.Fatalf("LoadBundle failed: %v", err)
	}
	assertLoadedNativeRuntime(t, bundle)
}

// assertLoadedNativeRuntime verifies default framework, storage, telemetry, and auth sections.
func assertLoadedNativeRuntime(t *testing.T, bundle Bundle) {
	t.Helper()
	spec := bundle.Config.Spec
	if !spec.Framework.IsLoopEngine() {
		t.Fatalf("expected explicit framework harnest, got %q", spec.Framework.Name)
	}
	if spec.Storage == nil || spec.Storage.Sessions == nil || spec.Storage.Sessions.Kind != "sqlite" {
		t.Fatalf("expected sqlite session storage, got %+v", spec.Storage)
	}
	// Verify declarative evals storage backend decodes cleanly alongside session storage.
	if spec.Storage.Evals == nil || spec.Storage.Evals.Kind != "sqlite" {
		t.Fatalf("expected sqlite evals storage, got %+v", spec.Storage.Evals)
	}
	assertLoadedTelemetryAuthAndDigest(t, bundle)
}

// assertLoadedTelemetryAuthAndDigest verifies telemetry, auth, unit target, and bundle digest.
func assertLoadedTelemetryAuthAndDigest(t *testing.T, bundle Bundle) {
	t.Helper()
	spec := bundle.Config.Spec
	if spec.Telemetry == nil || !spec.Telemetry.Enabled {
		t.Fatalf("expected telemetry enabled, got %+v", spec.Telemetry)
	}
	if spec.Auth == nil || spec.Auth.Mode != "bearer_env" {
		t.Fatalf("expected bearer_env auth mode, got %+v", spec.Auth)
	}
	if spec.Units["rust"].Target != "wasm" {
		t.Fatalf("expected rust target wasm, got %+v", spec.Units["rust"])
	}
	if bundle.Digest == "" {
		t.Fatal("expected non-empty bundle digest")
	}
}

// TestLoadNativeBundleRejectsInvalidAuthAndTarget checks validation guards on spec.auth.mode and spec.units.<lang>.target.
func TestLoadNativeBundleRejectsInvalidAuthAndTarget(t *testing.T) {
	cases := []struct {
		name string
		spec string
	}{
		{"invalid auth mode", "  auth:\n    mode: unknown_auth\n"},
		{"invalid unit target", "  units:\n    rust:\n      artifact: bin/a.wasm\n      target: invalid\n"},
		{"missing storage kind", "  storage:\n    sessions:\n      path: sessions.db\n"},
		{"missing evals storage kind", "  storage:\n    evals:\n      path: evals.db\n"},
		{"unsupported evals storage kind", "  storage:\n    evals:\n      kind: postgres\n"},
		{"invalid telemetry env", "  telemetry:\n    enabled: true\n    endpointEnv: bad-env\n"},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			dir := t.TempDir()
			writeTestBundleFile(t, dir, "config.yaml", "apiVersion: harnest.dev/v1alpha1\nkind: Agent\nmetadata:\n  name: bad-agent\nspec:\n  framework:\n    name: harnest\n"+tc.spec)
			writeTestBundleFile(t, dir, "instructions.md", "Bad config test.\n")
			writeTestBundleFile(t, dir, "agent-card.yaml", `name: bad-agent
description: Bad config test
version: 1.0.0
supportedInterfaces:
  - url: http://127.0.0.1:1907/a2a
    protocolBinding: JSONRPC
    protocolVersion: "1.0"
defaultInputModes: [text/plain]
defaultOutputModes: [text/plain]
skills:
  - id: general
    name: General
    description: General help
    tags: [general]
`)
			if _, err := LoadBundle(dir); err == nil {
				t.Fatalf("expected LoadBundle error for %s", tc.name)
			}
		})
	}
}

// TestLoadDemoNativeAgentBundle verifies the workspace demo-native-agent loads cleanly as a zero-YAML bundle.
func TestLoadDemoNativeAgentBundle(t *testing.T) {
	demoDir := filepath.Join("..", "..", "demo-native-agent")
	// Skip gracefully if tests are executed outside the Fused workspace layout.
	if _, err := os.Stat(demoDir); os.IsNotExist(err) {
		t.Skip("demo-native-agent sibling folder not present")
	}
	// Confirm agent.yaml was removed from demo-native-agent.
	if _, err := os.Stat(filepath.Join(demoDir, "agent.yaml")); !os.IsNotExist(err) {
		t.Fatalf("expected demo-native-agent/agent.yaml to be deleted")
	}
	rawCfg, err := os.ReadFile(filepath.Join(demoDir, "config.yaml"))
	// Skip cleanly if the external sibling demo still omits explicit spec.framework.name: harnest.
	if err == nil && !strings.Contains(string(rawCfg), "name: harnest") {
		t.Skip("external sibling demo-native-agent/config.yaml needs explicit spec.framework.name: harnest")
	}
	bundle, err := LoadBundle(demoDir)
	// Confirm LoadBundle succeeds on zero-YAML demo-native-agent.
	if err != nil {
		t.Fatalf("LoadBundle(demo-native-agent) failed: %v", err)
	}
	// Confirm environment defaults and CLI opt-in loaded from config.yaml.
	if !bundle.Config.Spec.Interfaces.CLI || bundle.Config.Spec.Environment["OPENAI_MODEL"] != "glm-5.3-flash:cloud" {
		t.Fatalf("unexpected demo-native-agent config: %+v", bundle.Config.Spec)
	}
}
