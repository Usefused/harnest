// Tests generalized capability-based runtime pruning for embedded agent executables.
package main

import (
	"encoding/json"
	"os"
	"path/filepath"
	"testing"

	"harnest.dev/harnest/internal/agentpack"
)

// capabilityPackFixture constructs a runtime pack containing core, CLI-only, and optional subsystem files.
func capabilityPackFixture(t *testing.T, extraPaths []string) (string, string, agentpack.Manifest, int64) {
	t.Helper()
	pack, artifact, m := executableFixture(t, "#!/bin/sh\nexit 0\n")
	store := filepath.Join(pack, "objects")
	var harnestSize int64
	for _, rel := range extraPaths {
		src := filepath.Join(t.TempDir(), filepath.Base(rel))
		content := []byte("module:" + rel + "\n")
		if err := os.WriteFile(src, content, 0644); err != nil {
			t.Fatal(err)
		}
		file, err := agentpack.StoreFile(src, store)
		if err != nil {
			t.Fatal(err)
		}
		file.Path = rel
		m.Files = append(m.Files, file)
		harnestSize += file.Size
	}
	report := runtimeBuildReport{
		Version:  1,
		Kind:     "runtime",
		Packages: []packDistributionReport{{Name: "harnest", Version: "0.0.0", Size: harnestSize}},
	}
	report.setFiles(m.Files)
	obj, err := storeReportObject(pack, store, report)
	if err != nil {
		t.Fatal(err)
	}
	m.Files = append(m.Files, obj)
	m.Seal()
	if err := agentpack.WriteManifest(pack, m); err != nil {
		t.Fatal(err)
	}
	return pack, artifact, m, harnestSize
}

// runCapabilityPrune writes reportJSON into artifact and returns the pruned file set and sealed report.
func runCapabilityPrune(t *testing.T, pack, artifact string, m agentpack.Manifest, reportJSON string) (map[string]bool, runtimeBuildReport, agentpack.RuntimePayload) {
	t.Helper()
	if err := os.WriteFile(filepath.Join(artifact, buildReportFile), []byte(reportJSON), 0600); err != nil {
		t.Fatal(err)
	}
	payload := agentpack.RuntimePayload{Manifest: m, Pack: pack, Embedded: true}
	stage, err := selectExecutableRuntime(&payload, artifact, pack)
	if err != nil {
		t.Fatal(err)
	}
	paths := map[string]bool{}
	for _, f := range payload.Files {
		paths[f.Path] = true
	}
	data, err := os.ReadFile(filepath.Join(stage, buildReportFile))
	if err != nil {
		t.Fatal(err)
	}
	var sealed runtimeBuildReport
	if err := json.Unmarshal(data, &sealed); err != nil {
		t.Fatal(err)
	}
	return paths, sealed, payload
}

// minimalFixturePaths returns a representative inventory across core, CLI-only, and optional modules.
func minimalFixturePaths() []string {
	return []string{
		// Core runtime & shared safety modules (always retained).
		"packages/harnest/runtime.py",
		"packages/harnest/_eval_components.py",
		"packages/harnest/runtime_openapi.py",
		"packages/harnest/server_limits.py",
		"packages/harnest/server_transports.py",
		"packages/harnest/runtime_auth.py",
		"packages/harnest/http_lifecycle.py",
		"packages/harnest/server_config.py",
		"packages/harnest/telemetry.py",
		// Neutral HTTP kernel.
		"packages/harnest/neutral_runtime.py",
		"packages/harnest/_http/app.py",
		"packages/harnest/runtime_sse.py",
		"packages/harnest/runtime_session_wire.py",
		// Framework native server.
		"packages/harnest/frameworks/adk/server.py",
		// Always-pruned CLI/dev/test modules.
		"packages/harnest/upgrade.py",
		"packages/harnest/upgrade_layout.py",
		"packages/harnest/testing.py",
		"packages/harnest/testing_storage.py",
		"packages/harnest/studio_server.py",
		"packages/harnest/_studio/index.html",
		// Online evaluations & eval authoring.
		"packages/harnest/_eval_worker.py",
		"packages/harnest/_http/routes_online_eval.py",
		"packages/harnest/evals.py",
		"packages/harnest/judges.py",
		// Compiled units & non-Python SDK templates.
		"packages/harnest/compiled_units.py",
		"packages/harnest/compiled_units_go.py",
		"packages/harnest/units.py",
		"packages/harnest/units_cli.py",
		"packages/harnest/_unit_sdk/go/go.mod",
		"packages/harnest/_unit_sdk/node/index.js",
		"packages/harnest/_unit_sdk.json",
		// Optional subsystems.
		"packages/harnest/feedback.py",
		"packages/harnest/feedback_http.py",
		"packages/harnest/_http/routes_feedback.py",
		"packages/harnest/_learning_runtime.py",
		"packages/harnest/learning.py",
		"packages/harnest/runtime_a2a.py",
		"packages/harnest/_http/routes_a2a.py",
		"packages/harnest/runtime_agui.py",
		"packages/harnest/_http/routes_agui.py",
		"packages/harnest/runtime_live.py",
		"packages/harnest/_http/routes_live.py",
		"packages/harnest/playground.py",
		"packages/harnest/_http/routes_playground.py",
		"packages/harnest/_playground/index.html",
		"packages/harnest/evaluators/adk/adapter.py",
	}
}

// TestMinimalCapabilityReportPrunesUnusedSubsystems verifies minimal embedded pruning and accounting.
func TestMinimalCapabilityReportPrunesUnusedSubsystems(t *testing.T) {
	pack, artifact, m, initialSize := capabilityPackFixture(t, minimalFixturePaths())
	minimalReport := `{
		"onlineEvaluations": false,
		"durability": false,
		"compiledUnits": false,
		"feedback": false,
		"learning": false,
		"a2a": false,
		"agui": false,
		"live": false,
		"sandboxes": false,
		"skills": false,
		"mcp": false,
		"tasks": false,
		"playground": false,
		"frameworkServer": false,
		"neutralServer": true
	}`
	paths, sealed, payload := runCapabilityPrune(t, pack, artifact, m, minimalReport)
	if payload.Digest == m.Digest {
		t.Fatal("expected trimmed embedded runtime to receive a distinct digest")
	}
	mustKeep := []string{
		"packages/harnest/runtime.py",
		"packages/harnest/_eval_components.py",
		"packages/harnest/neutral_runtime.py",
		"packages/harnest/_http/app.py",
		"packages/harnest/runtime_openapi.py",
	}
	for _, p := range mustKeep {
		if !paths[p] {
			t.Fatalf("expected core/neutral file %s to be retained", p)
		}
	}
	mustPrune := []string{
		"packages/harnest/upgrade.py",
		"packages/harnest/testing.py",
		"packages/harnest/studio_server.py",
		"packages/harnest/_studio/index.html",
		"packages/harnest/evals.py",
		"packages/harnest/judges.py",
		"packages/harnest/_eval_worker.py",
		"packages/harnest/_http/routes_online_eval.py",
		"packages/harnest/compiled_units.py",
		"packages/harnest/units.py",
		"packages/harnest/_unit_sdk/go/go.mod",
		"packages/harnest/_unit_sdk/node/index.js",
		"packages/harnest/_unit_sdk.json",
		"packages/harnest/feedback.py",
		"packages/harnest/_http/routes_feedback.py",
		"packages/harnest/_learning_runtime.py",
		"packages/harnest/learning.py",
		"packages/harnest/runtime_a2a.py",
		"packages/harnest/_http/routes_a2a.py",
		"packages/harnest/runtime_agui.py",
		"packages/harnest/_http/routes_agui.py",
		"packages/harnest/runtime_live.py",
		"packages/harnest/_http/routes_live.py",
		"packages/harnest/playground.py",
		"packages/harnest/_http/routes_playground.py",
		"packages/harnest/_playground/index.html",
		"packages/harnest/evaluators/adk/adapter.py",
		"packages/harnest/frameworks/adk/server.py",
	}
	for _, p := range mustPrune {
		if paths[p] {
			t.Fatalf("expected unused file %s to be pruned", p)
		}
	}
	if sealed.Packages[0].Size >= initialSize {
		t.Fatalf("expected harnest package size to shrink: before=%d after=%d", initialSize, sealed.Packages[0].Size)
	}
}

// TestCapabilityFlagsRetainExactlyEnabledSubsystems verifies individual opt-ins retain their files.
func TestCapabilityFlagsRetainExactlyEnabledSubsystems(t *testing.T) {
	cases := []struct {
		name     string
		override string
		retained []string
		pruned   []string
	}{
		{
			name:     "compiledUnits",
			override: `"compiledUnits": true`,
			retained: []string{
				"packages/harnest/compiled_units.py",
				"packages/harnest/units.py",
				"packages/harnest/_unit_sdk/go/go.mod",
				"packages/harnest/_unit_sdk/node/index.js",
			},
			pruned: []string{"packages/harnest/runtime_a2a.py", "packages/harnest/feedback.py"},
		},
		{
			name:     "a2a",
			override: `"a2a": true`,
			retained: []string{"packages/harnest/runtime_a2a.py", "packages/harnest/_http/routes_a2a.py"},
			pruned:   []string{"packages/harnest/runtime_agui.py", "packages/harnest/compiled_units.py"},
		},
		{
			name:     "feedback",
			override: `"feedback": true`,
			retained: []string{"packages/harnest/feedback.py", "packages/harnest/_http/routes_feedback.py"},
			pruned:   []string{"packages/harnest/learning.py", "packages/harnest/playground.py"},
		},
		{
			name:     "onlineEvaluations",
			override: `"onlineEvaluations": true`,
			retained: []string{
				"packages/harnest/_eval_worker.py",
				"packages/harnest/_http/routes_online_eval.py",
				"packages/harnest/evals.py",
				"packages/harnest/judges.py",
			},
			pruned: []string{"packages/harnest/runtime_live.py"},
		},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			pack, artifact, m, _ := capabilityPackFixture(t, minimalFixturePaths())
			report := `{
				"onlineEvaluations": false, "compiledUnits": false, "feedback": false,
				"learning": false, "a2a": false, "agui": false, "live": false,
				"playground": false, "frameworkServer": false, "neutralServer": true,
				` + tc.override + `
			}`
			paths, _, _ := runCapabilityPrune(t, pack, artifact, m, report)
			for _, p := range tc.retained {
				if !paths[p] {
					t.Fatalf("%s: expected %s to be retained", tc.name, p)
				}
			}
			for _, p := range tc.pruned {
				if paths[p] {
					t.Fatalf("%s: expected %s to be pruned", tc.name, p)
				}
			}
		})
	}
}

// TestBidirectionalServerPruning verifies neutralServer=false strips Harnest HTTP while keeping native server and safety modules.
func TestBidirectionalServerPruning(t *testing.T) {
	pack, artifact, m, _ := capabilityPackFixture(t, minimalFixturePaths())
	report := `{
		"onlineEvaluations": false,
		"compiledUnits": false,
		"feedback": false,
		"learning": false,
		"a2a": false,
		"agui": false,
		"live": false,
		"playground": false,
		"frameworkServer": true,
		"neutralServer": false
	}`
	paths, _, _ := runCapabilityPrune(t, pack, artifact, m, report)
	mustKeep := []string{
		"packages/harnest/frameworks/adk/server.py",
		"packages/harnest/runtime_openapi.py",
		"packages/harnest/server_limits.py",
		"packages/harnest/server_transports.py",
		"packages/harnest/runtime_auth.py",
		"packages/harnest/http_lifecycle.py",
		"packages/harnest/server_config.py",
		"packages/harnest/telemetry.py",
	}
	for _, p := range mustKeep {
		if !paths[p] {
			t.Fatalf("frameworkServer=true must retain %s", p)
		}
	}
	mustPrune := []string{
		"packages/harnest/_http/app.py",
		"packages/harnest/neutral_runtime.py",
		"packages/harnest/runtime_sse.py",
		"packages/harnest/runtime_session_wire.py",
		"packages/harnest/runtime_a2a.py",
		"packages/harnest/runtime_agui.py",
		"packages/harnest/runtime_live.py",
		"packages/harnest/playground.py",
		"packages/harnest/_playground/index.html",
		"packages/harnest/evaluators/adk/adapter.py",
	}
	for _, p := range mustPrune {
		if paths[p] {
			t.Fatalf("frameworkServer=true must prune %s", p)
		}
	}
}

// TestOmittedCapabilityFieldsPreserveOlderBuildReports keeps nil capability booleans unpruned.
func TestOmittedCapabilityFieldsPreserveOlderBuildReports(t *testing.T) {
	// Include only capability-gated modules (no always-pruned CLI files) to verify nil fields do not prune.
	optionalPaths := []string{
		"packages/harnest/runtime.py",
		"packages/harnest/_eval_worker.py",
		"packages/harnest/evals.py",
		"packages/harnest/compiled_units.py",
		"packages/harnest/feedback.py",
		"packages/harnest/learning.py",
		"packages/harnest/runtime_a2a.py",
		"packages/harnest/runtime_agui.py",
		"packages/harnest/runtime_live.py",
		"packages/harnest/playground.py",
		"packages/harnest/frameworks/adk/server.py",
		"packages/harnest/_http/app.py",
	}
	pack, artifact, m, _ := capabilityPackFixture(t, optionalPaths)
	paths, _, payload := runCapabilityPrune(t, pack, artifact, m, `{}`)
	if payload.Digest != m.Digest {
		t.Fatal("expected omitted capability fields in older build report to preserve digest")
	}
	for _, p := range optionalPaths {
		if !paths[p] {
			t.Fatalf("expected %s to remain present for older build report", p)
		}
	}
}
