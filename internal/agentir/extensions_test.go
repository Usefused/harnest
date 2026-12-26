// Package agentir tests the native Go and declarative extensions/<name>/extension.yaml loader.
package agentir

import (
	"os"
	"path/filepath"
	"reflect"
	"strings"
	"testing"
)

// writeMinimalNativeBundle initializes config.yaml and instructions.md inside dir for extension loader tests.
func writeMinimalNativeBundle(t *testing.T, dir, name string) {
	t.Helper()
	writeFixtureFile(t, dir, "config.yaml", "apiVersion: harnest.dev/v1alpha1\nkind: Agent\nmetadata:\n  name: "+name+"\n")
	writeFixtureFile(t, dir, "instructions.md", "Assist users with Harnest by Fused extensions.\n")
}

// TestExtensionsTopologicalOrderGoContributionsAndZeroPython verifies dependency ordering, Go contributions, digests, and zero-Python runtime.
func TestExtensionsTopologicalOrderGoContributionsAndZeroPython(t *testing.T) {
	dir := t.TempDir()
	writeMinimalNativeBundle(t, dir, "ext-agent")
	writeGoExtensionTreeFixture(t, dir)

	ordered, err := loadOrderedExtensions(dir)
	// Confirm topological discovery succeeds across audit, core, and zeta.
	if err != nil {
		t.Fatalf("loadOrderedExtensions failed: %v", err)
	}
	gotOrder := []string{ordered[0].Name, ordered[1].Name, ordered[2].Name}
	wantOrder := []string{"audit", "core", "zeta"}
	// Confirm Kahn ordering with lexical tie-breaking emits ["audit", "core", "zeta"].
	if !reflect.DeepEqual(gotOrder, wantOrder) {
		t.Fatalf("extension topological order = %v, want %v", gotOrder, wantOrder)
	}

	doc, err := LoadDeclarativeBundle(dir, "")
	// Confirm full bundle synthesis merges all contributed skills, MCP, tools, subagents, and lifecycle hooks.
	if err != nil {
		t.Fatalf("LoadDeclarativeBundle failed: %v", err)
	}
	assertMergedGoExtensionDocument(t, doc)
	verifyExtensionDigestIgnoresLocalSecretsAndCaches(t, filepath.Join(dir, "extensions", "core"), ordered[1].Digest)
}

// writeGoExtensionTreeFixture creates three pure-Go extensions exercising requires.extensions and all 5 contribution kinds.
func writeGoExtensionTreeFixture(t *testing.T, dir string) {
	t.Helper()
	// Extension "zeta" depends on "core" and contributes a tool + subagent.
	writeFixtureFile(t, dir, "extensions/zeta/extension.yaml", `apiVersion: harnest.dev/v1alpha1
kind: Extension
metadata:
  name: zeta
  version: 1.0.0
runtime:
  entrypoint: extension:Extension
requires:
  extensions:
    - core
contributes:
  tools:
    - tools/
  subagents:
    - subagents/
capabilities:
  - content.tools
  - content.subagents
`)
	writeFixtureFile(t, dir, "extensions/zeta/extension.go", "package zeta\n")
	writeFixtureFile(t, dir, "extensions/zeta/tools/zeta_tool.go", "package tools\n")
	writeFixtureFile(t, dir, "extensions/zeta/subagents/auditor/instructions.md", "Audit compliance.\n")

	// Extension "core" has no dependencies and contributes a skill, MCP server, and tool.
	writeFixtureFile(t, dir, "extensions/core/extension.yaml", `apiVersion: harnest.dev/v1alpha1
kind: Extension
metadata:
  name: core
  version: 2.0.0-rc.1+build.7
runtime:
  language: go
  entrypoint: extension.go
contributes:
  skills:
    - skills/
  mcp:
    - mcp/
  tools:
    - tools/
capabilities:
  - content.skills
  - content.mcp
  - content.tools
`)
	writeFixtureFile(t, dir, "extensions/core/extension.go", "package core\n")
	writeFixtureFile(t, dir, "extensions/core/skills/handbook/SKILL.md", "---\nname: handbook\ndescription: Core handbook\n---\nSteps.\n")
	writeFixtureFile(t, dir, "extensions/core/mcp/docs.yaml", "transport: streamable_http\nurl: https://mcp.example.com/docs\n")
	writeFixtureFile(t, dir, "extensions/core/tools/core_tool.go", "package tools\n")

	// Extension "audit" has no dependencies (sorts lexically before "core") and contributes a Go lifecycle hook.
	writeFixtureFile(t, dir, "extensions/audit/extension.yaml", `apiVersion: harnest.dev/v1alpha1
kind: Extension
metadata:
  name: audit
  version: 0.1.0
runtime:
  entrypoint: extension.go
contributes:
  lifecycle:
    - lifecycle/
capabilities:
  - lifecycle.agent
  - storage.custom
`)
	writeFixtureFile(t, dir, "extensions/audit/extension.go", "package audit\n")
	writeFixtureFile(t, dir, "extensions/audit/lifecycle/trace_hook.go", "package lifecycle\n")
}

// assertMergedGoExtensionDocument verifies dependency-ordered merging, ExtensionSpec metadata, and Python.Required=false.
func assertMergedGoExtensionDocument(t *testing.T, doc *Document) {
	t.Helper()
	// Pure Go extensions must never mark Python required.
	if doc.Runtime.Python.Required || doc.Runtime.Python.Packaging != "none" {
		t.Fatalf("expected pure-Go extensions to keep python.required=false, got %+v", doc.Runtime.Python)
	}
	// Because "core" precedes "zeta" in dependency order, root.Tools must record "core_tool" before "zeta_tool".
	wantTools := []string{"core_tool", "zeta_tool"}
	if !reflect.DeepEqual(doc.Agents["ext-agent"].Tools, wantTools) {
		t.Fatalf("root.Tools = %v, want dependency-ordered %v", doc.Agents["ext-agent"].Tools, wantTools)
	}
	assertMergedGoExtensionEntities(t, doc)
}

// assertMergedGoExtensionEntities verifies contributed skill, MCP server, subagent, lifecycle hook, and ExtensionSpec fields.
func assertMergedGoExtensionEntities(t *testing.T, doc *Document) {
	t.Helper()
	// Verify contributed skill and MCP server were merged into doc.
	if _, ok := doc.Skills["handbook"]; !ok || doc.MCPServers["docs"].Transport != "streamable_http" {
		t.Fatalf("expected contributed skill and MCP server merged, got skills=%+v mcp=%+v", doc.Skills, doc.MCPServers)
	}
	// Verify contributed subagent and Go lifecycle hook were merged into doc.
	if _, ok := doc.Agents["auditor"]; !ok || doc.Hooks["trace_hook"].Runtime.Kind != "native_go" {
		t.Fatalf("expected contributed subagent and Go lifecycle hook merged, got agents=%+v hooks=%+v", doc.Agents, doc.Hooks)
	}
	coreSpec := doc.Extensions["core"]
	// Verify ExtensionSpec recorded Language, Version, and sha256 Digest.
	if coreSpec.Language != "go" || coreSpec.Version != "2.0.0-rc.1+build.7" || !strings.HasPrefix(coreSpec.Digest, "sha256:") {
		t.Fatalf("unexpected core ExtensionSpec: %+v", coreSpec)
	}
}

// verifyExtensionDigestIgnoresLocalSecretsAndCaches confirms .env, .git, and __pycache__/*.pyc do not alter the digest.
func verifyExtensionDigestIgnoresLocalSecretsAndCaches(t *testing.T, extDir, before string) {
	t.Helper()
	writeFixtureFile(t, extDir, ".env", "SECRET_KEY=ignored\n")
	writeFixtureFile(t, extDir, ".git/HEAD", "ref: refs/heads/main\n")
	writeFixtureFile(t, extDir, "__pycache__/extension.pyc", "bytecode")
	after, err := computeExtensionDigest(extDir)
	// Confirm digest calculation succeeds and matches the pre-cache digest identically.
	if err != nil || after != before {
		t.Fatalf("expected stable extension digest %q, got %q (err=%v)", before, after, err)
	}
}

// TestExtensionsPythonRequirementTriggers verifies Python extensions or Go extensions contributing .py units set Python.Required=true.
func TestExtensionsPythonRequirementTriggers(t *testing.T) {
	t.Run("python-extension-entrypoint", func(t *testing.T) {
		dir := t.TempDir()
		writeMinimalNativeBundle(t, dir, "py-ext-agent")
		writeFixtureFile(t, dir, "extensions/py_ext/extension.yaml", "apiVersion: harnest.dev/v1alpha1\nkind: Extension\nmetadata:\n  name: py_ext\n  version: 0.1.0\nruntime:\n  entrypoint: extension:extension\n")
		writeFixtureFile(t, dir, "extensions/py_ext/extension.py", "extension = object()\n")
		doc, err := LoadDeclarativeBundle(dir, "")
		// Confirm Python extension sets Language=python and flips runtime.python.required=true.
		if err != nil || !doc.Runtime.Python.Required || doc.Extensions["py_ext"].Language != "python" {
			t.Fatalf("expected Python extension to set required=true, got doc=%+v err=%v", doc, err)
		}
	})

	t.Run("go-extension-contributing-py-tool", func(t *testing.T) {
		dir := t.TempDir()
		writeMinimalNativeBundle(t, dir, "hybrid-ext-agent")
		writeFixtureFile(t, dir, "extensions/hybrid/extension.yaml", "apiVersion: harnest.dev/v1alpha1\nkind: Extension\nmetadata:\n  name: hybrid\n  version: 0.1.0\nruntime:\n  entrypoint: extension.go\ncontributes:\n  tools: [tools/]\ncapabilities:\n  - content.tools\n")
		writeFixtureFile(t, dir, "extensions/hybrid/extension.go", "package hybrid\n")
		writeFixtureFile(t, dir, "extensions/hybrid/tools/score.py", "def score(x: int) -> int:\n    return x\n")
		doc, err := LoadDeclarativeBundle(dir, "")
		// Confirm Go extension contributing a .py unit flips runtime.python.required=true.
		if err != nil || !doc.Runtime.Python.Required || doc.Tools["score"].Runtime.Kind != "python_unit" {
			t.Fatalf("expected contributed .py tool to require Python, got doc=%+v err=%v", doc, err)
		}
	})
}

// TestExtensionsValidationErrors exercises strict YAML, capabilities, reserved paths, capability gates, symlinks, and cycles.
func TestExtensionsValidationErrors(t *testing.T) {
	verifyManifestAndSchemaRejections(t)
	verifyContributionAndCapabilityGateRejections(t)
	verifyDependencyCycleMissingAndCollisionRejections(t)
	verifySymlinkContainmentRejections(t)
}

// verifyManifestAndSchemaRejections checks duplicate keys, unknown fields, bad apiVersion/kind, bad semver, and bad entrypoint.
func verifyManifestAndSchemaRejections(t *testing.T) {
	t.Helper()
	baseHeader := "apiVersion: harnest.dev/v1alpha1\nkind: Extension\nmetadata:\n  name: sample\n  version: 1.0.0\nruntime:\n  entrypoint: extension.go\n"
	cases := []struct {
		name     string
		manifest string
		wantErr  string
	}{
		{"duplicate-key", baseHeader + "capabilities: []\ncapabilities: []\n", "duplicate"},
		{"multi-doc", baseHeader + "---\n{}\n", "exactly one YAML document"},
		{"unknown-field", baseHeader + "extra: true\n", "unknown"},
		{"wrong-api-version", strings.Replace(baseHeader, "harnest.dev/v1alpha1", "v1", 1), "apiVersion/kind"},
		{"wrong-kind", strings.Replace(baseHeader, "Extension", "Plugin", 1), "apiVersion/kind"},
		{"name-folder-mismatch", strings.Replace(baseHeader, "name: sample", "name: other", 1), "must match folder"},
		{"numeric-version", strings.Replace(baseHeader, "1.0.0", "1.2", 1), "non-empty string"},
		{"leading-zero-semver", strings.Replace(baseHeader, "1.0.0", "\"01.2.3\"", 1), "semantic version"},
		{"bad-entrypoint", strings.Replace(baseHeader, "extension.go", "other.go", 1), "entrypoint"},
		{"lang-entrypoint-conflict", "apiVersion: harnest.dev/v1alpha1\nkind: Extension\nmetadata:\n  name: sample\n  version: 1.0.0\nruntime:\n  language: python\n  entrypoint: extension.go\n", "conflicts"},
		{"unknown-capability", baseHeader + "capabilities: [lifecycle.everything]\n", "unknown Harnest Extension capabilities"},
		{"duplicate-capability", baseHeader + "capabilities: [lifecycle.agent, lifecycle.agent]\n", "duplicate Harnest Extension capabilities"},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			dir := t.TempDir()
			writeMinimalNativeBundle(t, dir, "bad-ext")
			writeFixtureFile(t, dir, "extensions/sample/extension.yaml", tc.manifest)
			writeFixtureFile(t, dir, "extensions/sample/extension.go", "package sample\n")
			_, err := LoadDeclarativeBundle(dir, "")
			// Confirm invalid manifest fails with the expected diagnostic substring.
			if err == nil || !strings.Contains(err.Error(), tc.wantErr) {
				t.Fatalf("err = %v, want substring %q", err, tc.wantErr)
			}
		})
	}
}

// verifyContributionAndCapabilityGateRejections checks reserved roots, traversal, overlap, and all 5 capability gates.
func verifyContributionAndCapabilityGateRejections(t *testing.T) {
	t.Helper()
	cases := []struct {
		name    string
		tail    string
		mkDirs  []string
		wantErr string
	}{
		{"reserved-extension-go", "capabilities: [content.tools]\ncontributes:\n  tools: [extension.go/]\n", nil, "safe package-relative"},
		{"reserved-go-mod", "capabilities: [content.tools]\ncontributes:\n  tools: [go.mod/]\n", nil, "safe package-relative"},
		{"reserved-lib", "capabilities: [content.tools]\ncontributes:\n  tools: [lib/]\n", []string{"lib"}, "safe package-relative"},
		{"traversal", "capabilities: [content.tools]\ncontributes:\n  tools: [../outside/]\n", nil, "safe package-relative"},
		{"missing-dir", "capabilities: [content.tools]\ncontributes:\n  tools: [missing/]\n", nil, "existing regular directory"},
		{"overlapping-paths", "capabilities: [content.tools, content.skills]\ncontributes:\n  tools: [pkg/]\n  skills: [pkg/skills/]\n", []string{"pkg/skills"}, "overlap"},
		{"gate-tools", "contributes:\n  tools: [tools/]\n", []string{"tools"}, "content.tools"},
		{"gate-mcp", "contributes:\n  mcp: [mcp/]\n", []string{"mcp"}, "content.mcp"},
		{"gate-skills", "contributes:\n  skills: [skills/]\n", []string{"skills"}, "content.skills"},
		{"gate-subagents", "contributes:\n  subagents: [subagents/]\n", []string{"subagents"}, "content.subagents"},
		{"gate-lifecycle", "capabilities: [content.tools]\ncontributes:\n  lifecycle: [lifecycle/]\n", []string{"lifecycle"}, "contributes.lifecycle"},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			dir := t.TempDir()
			writeMinimalNativeBundle(t, dir, "gate-test")
			extDir := filepath.Join(dir, "extensions", "sample")
			writeFixtureFile(t, dir, "extensions/sample/extension.yaml", "apiVersion: harnest.dev/v1alpha1\nkind: Extension\nmetadata:\n  name: sample\n  version: 0.1.0\nruntime:\n  entrypoint: extension.go\n"+tc.tail)
			writeFixtureFile(t, dir, "extensions/sample/extension.go", "package sample\n")
			for _, sub := range tc.mkDirs {
				_ = os.MkdirAll(filepath.Join(extDir, filepath.FromSlash(sub)), 0o755)
			}
			_, err := LoadDeclarativeBundle(dir, "")
			// Confirm reserved paths, overlaps, and missing capabilities fail closed.
			if err == nil || !strings.Contains(err.Error(), tc.wantErr) {
				t.Fatalf("err = %v, want substring %q", err, tc.wantErr)
			}
		})
	}
}

// verifyDependencyCycleMissingAndCollisionRejections checks missing dependencies, self-dependencies, cycles, and casefold collisions.
func verifyDependencyCycleMissingAndCollisionRejections(t *testing.T) {
	t.Helper()
	t.Run("missing-dep", func(t *testing.T) {
		dir := t.TempDir()
		writeMinimalNativeBundle(t, dir, "dep-test")
		writeSimpleGoExt(t, dir, "alpha", []string{"missing"})
		// Confirm missing extension dependency is rejected.
		if _, err := LoadDeclarativeBundle(dir, ""); err == nil || !strings.Contains(err.Error(), "requires missing extensions") {
			t.Fatalf("expected missing extension error, got %v", err)
		}
	})
	t.Run("self-dep", func(t *testing.T) {
		dir := t.TempDir()
		writeMinimalNativeBundle(t, dir, "self-test")
		writeSimpleGoExt(t, dir, "alpha", []string{"alpha"})
		// Confirm self-dependency is rejected.
		if _, err := LoadDeclarativeBundle(dir, ""); err == nil || !strings.Contains(err.Error(), "cannot require itself") {
			t.Fatalf("expected self-dependency error, got %v", err)
		}
	})
	t.Run("cycle-dep", func(t *testing.T) {
		dir := t.TempDir()
		writeMinimalNativeBundle(t, dir, "cycle-test")
		writeSimpleGoExt(t, dir, "alpha", []string{"beta"})
		writeSimpleGoExt(t, dir, "beta", []string{"alpha"})
		// Confirm dependency cycle is rejected.
		if _, err := LoadDeclarativeBundle(dir, ""); err == nil || !strings.Contains(err.Error(), "dependency cycle") {
			t.Fatalf("expected cycle error, got %v", err)
		}
	})
	// Check casefold collision detection directly in memory so case-insensitive macOS APFS still exercises the guard.
	err := validateCasefoldExtensionNames([]discoveredExtension{{Name: "Audit"}, {Name: "audit"}})
	if err == nil || !strings.Contains(err.Error(), "name collision") {
		t.Fatalf("expected casefold collision error, got %v", err)
	}
}

// writeSimpleGoExt writes a minimal Go extension declaring optional requires.extensions.
func writeSimpleGoExt(t *testing.T, dir, name string, reqs []string) {
	t.Helper()
	reqBlock := ""
	// Render requires.extensions list when non-empty.
	if len(reqs) > 0 {
		reqBlock = "requires:\n  extensions: [" + strings.Join(reqs, ", ") + "]\n"
	}
	writeFixtureFile(t, dir, "extensions/"+name+"/extension.yaml", "apiVersion: harnest.dev/v1alpha1\nkind: Extension\nmetadata:\n  name: "+name+"\n  version: 0.1.0\nruntime:\n  entrypoint: extension.go\n"+reqBlock)
	writeFixtureFile(t, dir, "extensions/"+name+"/extension.go", "package "+name+"\n")
}

// verifySymlinkContainmentRejections ensures symlinked manifests, entrypoints, and nested files are rejected.
func verifySymlinkContainmentRejections(t *testing.T) {
	t.Helper()
	for _, relTarget := range []string{"extension.yaml", "extension.go", "helpers/linked.go"} {
		t.Run(relTarget, func(t *testing.T) {
			dir := t.TempDir()
			writeMinimalNativeBundle(t, dir, "sym-test")
			writeSimpleGoExt(t, dir, "unsafe", nil)
			outside := filepath.Join(t.TempDir(), "outside.txt")
			_ = os.WriteFile(outside, []byte("package unsafe\n"), 0o644)
			dest := filepath.Join(dir, "extensions", "unsafe", filepath.FromSlash(relTarget))
			_ = os.MkdirAll(filepath.Dir(dest), 0o755)
			_ = os.Remove(dest)
			_ = os.Symlink(outside, dest)
			_, err := LoadDeclarativeBundle(dir, "")
			// Confirm symlinked files inside an extension package are rejected.
			if err == nil || !strings.Contains(err.Error(), "symlink") {
				t.Fatalf("expected symlink rejection for %s, got %v", relTarget, err)
			}
		})
	}
}
