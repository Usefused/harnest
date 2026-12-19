// Package agentir tests build.toml manifest parsing, validation, and bundle discovery.
package agentir

import (
	"os"
	"path/filepath"
	"testing"
)

// TestDiscoverToolBuildManifestsCoversPolyglotAndWasm verifies build.toml discovery, defaults, and containment.
func TestDiscoverToolBuildManifestsCoversPolyglotAndWasm(t *testing.T) {
	dir := t.TempDir()
	writeFixtureFile(t, dir, "tools/greeter/build.toml", `
build = ["go", "build", "-o", "bin/greeter", "."]
artifact = "bin/greeter"
mode = "serve"
`)
	writeFixtureFile(t, dir, "tools/ts_helper/build.toml", `
build = ["npm", "run", "build"]
artifact = "dist/units.mjs"
command = ["node", "{artifact}"]
`)
	writeFixtureFile(t, dir, "tools/wasm_math/build.toml", `
build = ["cargo", "build", "--target", "wasm32-wasip1", "--release"]
artifact = "target/wasm32-wasip1/release/math.wasm"
name = "math"
description = "Math tool"
`)
	writeFixtureFile(t, dir, "tools/_ignored/build.toml", "artifact = \"bin/ignored\"\n")

	// Add a symlinked tool directory escaping dir to ensure discovery skips outside targets.
	outside := t.TempDir()
	writeFixtureFile(t, outside, "build.toml", "artifact = \"bin/escape\"\n")
	_ = os.Symlink(outside, filepath.Join(dir, "tools", "escaped"))

	units, err := DiscoverToolBuildManifests(dir)
	if err != nil {
		t.Fatalf("DiscoverToolBuildManifests failed: %v", err)
	}
	if len(units) != 3 {
		t.Fatalf("expected 3 discovered build.toml units, got %d: %+v", len(units), units)
	}
	assertBuildManifestDefaults(t, units)
}

// assertBuildManifestDefaults verifies normalized runtime, mode, and command values on discovered manifests.
func assertBuildManifestDefaults(t *testing.T, units []DiscoveredBuildUnit) {
	t.Helper()
	byID := map[string]BuildManifest{}
	for _, u := range units {
		byID[u.ID] = u.Manifest
	}
	assertManifestShape(t, "greeter", byID["greeter"], "process_unit", "serve", "{artifact}")
	assertManifestShape(t, "ts_helper", byID["ts_helper"], "process_unit", "exec", "node")
	if m := byID["wasm_math"]; m.Runtime != "wasm" || m.Name != "math" {
		t.Fatalf("unexpected wasm_math manifest: %+v", m)
	}
}

// assertManifestShape validates runtime, mode, and command[0] for a discovered process_unit manifest.
func assertManifestShape(t *testing.T, id string, m BuildManifest, runtime, mode, cmd0 string) {
	t.Helper()
	if m.Runtime != runtime || m.Mode != mode || len(m.Command) == 0 || m.Command[0] != cmd0 {
		t.Fatalf("unexpected %s manifest: %+v", id, m)
	}
}

// TestBuildManifestValidationRejectsUnsafeConfig checks invalid paths, missing placeholders, and unknown fields.
func TestBuildManifestValidationRejectsUnsafeConfig(t *testing.T) {
	cases := []struct {
		name string
		toml string
	}{
		{"missing_artifact", "build = [\"go\", \"build\"]\n"},
		{"parent_escape", "artifact = \"../escape\"\n"},
		{"missing_placeholder", "artifact = \"dist/u.mjs\"\ncommand = [\"node\", \"dist/u.mjs\"]\n"},
		{"bad_mode", "artifact = \"bin/tool\"\nmode = \"daemon\"\n"},
		{"unknown_field", "artifact = \"bin/tool\"\nbogus = true\n"},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			dir := t.TempDir()
			p := filepath.Join(dir, "build.toml")
			if err := os.WriteFile(p, []byte(tc.toml), 0644); err != nil {
				t.Fatal(err)
			}
			if _, err := LoadBuildManifest(p); err == nil {
				t.Fatalf("expected error for %s, got nil", tc.name)
			}
		})
	}
}
