// Tests Wave 2 native config merging, WASM/non-tool unit registration, reload snapshots, and native CLI scaffolds.
package main

import (
	"os"
	"path/filepath"
	"testing"
	"time"

	"harnest.dev/harnest/engine"
	"harnest.dev/harnest/internal/agentir"
	"harnest.dev/harnest/internal/goruntime/procunit"
)

// TestMergeBundleConfigIntoIR verifies all Wave 0 config.yaml sections merge cleanly into IR.
func TestMergeBundleConfigIntoIR(t *testing.T) {
	doc := &agentir.Document{
		APIVersion: agentir.APIVersion,
		Metadata:   agentir.Metadata{Name: "cfg-test"},
		Entrypoint: agentir.Entrypoint{Kind: "agent", ID: "cfg-test"},
		Runtime:    agentir.RuntimeSpec{Python: agentir.PythonRuntimeSpec{Packaging: "none"}},
	}
	bundle := engine.Bundle{
		Config: engine.AgentConfig{
			Server: &engine.AgentServerSettings{
				A2A:             true,
				AGUI:            true,
				Live:            true,
				OpenAPI:         true,
				FrameworkServer: true,
				Playground:      &engine.AgentPlaygroundSettings{Enabled: true},
				Limits:          &engine.AgentServerLimits{MaxRequestBytes: 2048},
				HTTP:            &engine.AgentHTTPSettings{AllowRemote: true, RequestTimeoutSeconds: 15.5},
			},
			Spec: engine.AgentConfigSpec{
				Storage: &engine.StorageSettings{
					Sessions:   &engine.StorageBackendConfig{Kind: "sqlite", Path: "s.db"},
					Durability: &engine.StorageBackendConfig{Kind: "sqlite", Path: "d.db"},
					Assets:     &engine.StorageBackendConfig{Kind: "local", Path: "assets"},
					Memory:     &engine.StorageBackendConfig{Kind: "memory"},
					Feedback:   &engine.StorageBackendConfig{Kind: "memory"},
					Evals:      &engine.StorageBackendConfig{Kind: "sqlite", Path: "e.db"},
					Custom:     map[string]engine.StorageBackendConfig{"audit": {Kind: "postgres", URLEnv: "AUDIT_DB_URL"}},
				},
				Telemetry: &engine.TelemetryConfig{Enabled: true, EndpointEnv: "OTEL_ENDPOINT"},
				Auth: &engine.AuthSettings{
					Mode:           "bearer_env",
					TokenEnv:       "API_TOKEN",
					HeaderName:     "Authorization",
					RequiredClaims: map[string]string{"role": "admin"},
				},
				Permissions: engine.Permissions{
					Network:    engine.NetworkPermissions{Outbound: []string{"api.example.com"}},
					Filesystem: engine.FilesystemPermissions{ReadOnly: []string{"/data"}, ReadWrite: []string{"/tmp"}},
				},
				Secrets: []engine.SecretBinding{{EnvironmentVariable: "MY_KEY", SecretRef: "vault://my-key"}},
			},
		},
	}
	mergeBundleConfigIntoIR(doc, bundle)
	assertMergedServerAndRuntime(t, doc)
}

// assertMergedServerAndRuntime checks every merged IR field for TestMergeBundleConfigIntoIR.
func assertMergedServerAndRuntime(t *testing.T, doc *agentir.Document) {
	t.Helper()
	assertMergedServerFields(t, doc.Runtime.Server)
	assertMergedRuntimeSections(t, doc.Runtime)
}

// assertMergedServerFields verifies server toggles and numeric limits merged from config.yaml.
func assertMergedServerFields(t *testing.T, srv agentir.ServerRuntimeSpec) {
	t.Helper()
	flags := []struct {
		name string
		val  bool
	}{
		{"a2a", srv.A2A},
		{"agui", srv.AGUI},
		{"live", srv.Live},
		{"openapi", srv.OpenAPI},
		{"playground", srv.Playground},
		{"frameworkServer", srv.FrameworkServer},
		{"allowRemote", srv.AllowRemote},
	}
	// Check each server surface toggle via a loop to keep cyclomatic complexity low.
	for _, f := range flags {
		if !f.val {
			t.Fatalf("expected server flag %s to be true, got %+v", f.name, srv)
		}
	}
	if srv.MaxRequestBytes == nil || *srv.MaxRequestBytes != 2048 {
		t.Fatalf("expected maxRequestBytes 2048, got %+v", srv.MaxRequestBytes)
	}
	if srv.RequestTimeoutSeconds == nil || *srv.RequestTimeoutSeconds != 15.5 {
		t.Fatalf("expected requestTimeoutSeconds 15.5, got %+v", srv.RequestTimeoutSeconds)
	}
}

// assertMergedRuntimeSections verifies storage, telemetry, auth, permissions, and secrets fields.
func assertMergedRuntimeSections(t *testing.T, rt agentir.RuntimeSpec) {
	t.Helper()
	assertMergedStorageAndTelemetry(t, rt)
	assertMergedAuthAndPolicy(t, rt)
}

// assertMergedStorageAndTelemetry verifies merged storage backends and telemetry settings.
func assertMergedStorageAndTelemetry(t *testing.T, rt agentir.RuntimeSpec) {
	t.Helper()
	// Confirm sessions, evals, and custom backends all populate from config.yaml spec.storage.
	if rt.Storage.Sessions == nil || rt.Storage.Evals == nil || *rt.Storage.Evals.Path != "e.db" || rt.Storage.Custom["audit"].URLEnv == nil {
		t.Fatalf("expected merged storage backends including evals, got %+v", rt.Storage)
	}
	// Confirm OpenTelemetry enablement and endpoint env var merged cleanly.
	if !rt.Telemetry.Enabled || rt.Telemetry.EndpointEnv == nil || *rt.Telemetry.EndpointEnv != "OTEL_ENDPOINT" {
		t.Fatalf("expected merged telemetry config, got %+v", rt.Telemetry)
	}
}

// assertMergedAuthAndPolicy verifies merged auth, permissions, and secrets settings.
func assertMergedAuthAndPolicy(t *testing.T, rt agentir.RuntimeSpec) {
	t.Helper()
	if rt.Auth == nil || rt.Auth.Mode != "bearer_env" || rt.Auth.RequiredClaims["role"] != "admin" {
		t.Fatalf("expected merged auth config, got %+v", rt.Auth)
	}
	if rt.Permissions == nil || len(rt.Permissions.NetworkOutbound) != 1 || len(rt.Secrets) != 1 {
		t.Fatalf("expected merged permissions and secrets, got %+v %+v", rt.Permissions, rt.Secrets)
	}
}

// writeWasmFixture writes a minimal valid WASM header file at rel inside srcDir.
func writeWasmFixture(t *testing.T, srcDir, rel string) {
	t.Helper()
	path := filepath.Join(srcDir, rel)
	if err := os.MkdirAll(filepath.Dir(path), 0o755); err != nil {
		t.Fatalf("mkdir %s: %v", path, err)
	}
	if err := os.WriteFile(path, []byte("\x00asm\x01\x00\x00\x00"), 0o644); err != nil {
		t.Fatalf("write %s: %v", path, err)
	}
}

// assertNonToolDescriptors registers and checks task, cron, and hook unit descriptors.
func assertNonToolDescriptors(t *testing.T, doc *agentir.Document) {
	t.Helper()
	descriptors := []procunit.UnitDescriptor{
		{Name: "sync_job", Kind: "task", Options: map[string]any{"queue": "jobs"}},
		{Name: "daily_job", Kind: "cron", Options: map[string]any{"schedule": "0 9 * * *"}},
		{Name: "post_turn", Kind: "hook"},
	}
	// Verify protocol v1 non-tool descriptors populate Tasks, Crons, and Hooks maps.
	for _, d := range descriptors {
		if err := registerDescribedUnit(doc, "root", []string{"./bin"}, "exec", 30, d); err != nil {
			t.Fatalf("register %s failed: %v", d.Kind, err)
		}
	}
	if doc.Tasks["sync_job"].Queue != "jobs" || doc.Crons["daily_job"].Schedule != "0 9 * * *" || doc.Hooks["post_turn"].Name != "post_turn" {
		t.Fatalf("unexpected non-tool descriptor registrations")
	}
}

// TestDiscoverPrebuiltWasmAndNonToolDescriptors checks WASM discovery and task/cron/hook IR registration.
func TestDiscoverPrebuiltWasmAndNonToolDescriptors(t *testing.T) {
	srcDir := t.TempDir()
	outDir := t.TempDir()
	for _, rel := range []string{"tools/calc.wasm", "tasks/digest.wasm", "cron/nightly.wasm", "lifecycle/audit.wasm"} {
		writeWasmFixture(t, srcDir, rel)
	}
	doc := &agentir.Document{
		Agents: map[string]agentir.AgentSpec{"root": {Name: "root"}},
	}
	changed, err := discoverPrebuiltWasmUnits(srcDir, outDir, doc, "root")
	if err != nil || !changed {
		t.Fatalf("discoverPrebuiltWasmUnits failed: changed=%v err=%v", changed, err)
	}
	if doc.Tools["calc"].Runtime.Kind != "wasm" || doc.Tasks["digest"].Runtime.Kind != "wasm" || doc.Crons["nightly"].Runtime.Kind != "wasm" || doc.Hooks["audit"].Runtime.Kind != "wasm" {
		t.Fatalf("expected wasm units in tools/tasks/crons/hooks, got tools=%v tasks=%v crons=%v hooks=%v", doc.Tools, doc.Tasks, doc.Crons, doc.Hooks)
	}
	assertNonToolDescriptors(t, doc)
}

// TestReloadSnapshotSkipsInternalDirectories checks polling snapshots exclude .harnest/ and detect authored changes.
func TestReloadSnapshotSkipsInternalDirectories(t *testing.T) {
	dir := t.TempDir()
	_ = os.MkdirAll(filepath.Join(dir, ".harnest"), 0o755)
	_ = os.WriteFile(filepath.Join(dir, ".harnest", "ignored.yaml"), []byte("a: 1\n"), 0o644)
	instPath := filepath.Join(dir, "instructions.md")
	_ = os.WriteFile(instPath, []byte("Initial instructions.\n"), 0o644)

	snap1 := snapshotNativeSourceFiles(dir)
	// Expect only instructions.md in the watched file snapshot while .harnest/ is excluded.
	if len(snap1) != 1 {
		t.Fatalf("expected 1 watched file, got %d (%v)", len(snap1), snap1)
	}
	_ = os.WriteFile(instPath, []byte("Updated instructions.\n"), 0o644)
	// Both texts are equally long, and two writes this close together can get the same time.
	later := time.Now().Add(time.Second)
	if err := os.Chtimes(instPath, later, later); err != nil {
		t.Fatal(err)
	}
	snap2 := snapshotNativeSourceFiles(dir)
	// Verify mutating instructions.md produces a distinct snapshot digest.
	if snapshotsEqual(snap1, snap2) {
		t.Fatal("expected snapshot change after editing instructions.md")
	}
	// A file system with whole seconds gives both edits the same time, and both texts have the same length.
	info, err := os.Stat(instPath)
	if err != nil {
		t.Fatal(err)
	}
	before := snapshotNativeSourceFiles(dir)
	_ = os.WriteFile(instPath, []byte("Changed instructions.\n"), 0o644)
	_ = os.Chtimes(instPath, info.ModTime(), info.ModTime())
	if snapshotsEqual(before, snapshotNativeSourceFiles(dir)) {
		t.Fatal("expected snapshot change after an edit within the same file time")
	}
	// An old file is compared by time and size alone, and must not look changed once it gets old.
	recent := fileStamp{modTime: 1, size: 2, sum: 3}
	if !recent.same(fileStamp{modTime: 1, size: 2}) {
		t.Fatal("a file that nobody touched looks changed")
	}
}
