// Tests that `harnest init --lang` scopes every generated _README.md folder guide to the chosen language.
package main

import (
	"os"
	"path/filepath"
	"strings"
	"testing"
)

// allScaffoldGuidePaths lists every _README.md written by guided `harnest init` scaffolds.
var allScaffoldGuidePaths = []string{
	"lib/_README.md",
	"models/_README.md",
	"tools/_README.md",
	"tasks/_README.md",
	"cron/_README.md",
	"lifecycle/_README.md",
	"sandbox/_README.md",
	"extensions/_README.md",
	"mcp/_README.md",
	"agent-plugins/_README.md",
	"skills/_README.md",
	"subagents/_README.md",
	"tests/unit/_README.md",
	"tests/smoke/_README.md",
	"tests/evals/_README.md",
}

// languageGuideExpectations specifies required per-folder snippets and forbidden cross-language tokens.
type languageGuideExpectations struct {
	initFlag  string
	forbidden []string
	required  map[string][]string
}

// TestInitLangScopesGeneratedFolderReadmes verifies --lang go, py, and ts omit instructions for other languages.
func TestInitLangScopesGeneratedFolderReadmes(t *testing.T) {
	cases := []languageGuideExpectations{
		{
			initFlag: "go",
			forbidden: []string{
				"```python", "```ts", "@harnest/sdk",
				"from harnest.sdk import", "TypeScript", "JavaScript", "Python",
				"esbuild", "unittest", "node:test", "spec.units", ".py", ".ts",
				"tools/lookup.yaml", "sandbox/calculations.yaml", "kind: http",
			},
			required: map[string][]string{
				"lib/_README.md":         {"package lib", "go.mod"},
				"models/_README.md":      {"package models", "harnest.SchemaFor"},
				"tools/_README.md":       {"tools/lookup.go", "sdk/go/harnest"},
				"tasks/_README.md":       {"tasks/prepare_report.go", "harnest.NewTask"},
				"cron/_README.md":        {"cron/daily_report.go", "harnest.NewCron"},
				"lifecycle/_README.md":   {"models.go", "harnest.Decide", "lifecycle/audit.go"},
				"sandbox/_README.md":     {"sandbox/calculations.go", `ctx.Sandbox("calculations").Run(code)`},
				"extensions/_README.md":  {"language: go", "extension.go", "harnest.RegisterExtension"},
				"subagents/_README.md":   {"subagents/billing/instructions.md", "agent.go"},
				"tests/unit/_README.md":  {"*_test.go", "package unit_test"},
				"tests/smoke/_README.md": {"tests/smoke/*_test.go", "HARNEST_TEST_BASE_URL"},
			},
		},
		{
			initFlag: "py",
			forbidden: []string{
				"```go", "```ts", "sdk/go/harnest", "@harnest/sdk",
				"\npackage ", "go.mod", "TypeScript", "JavaScript",
				"esbuild", "node:test", "spec.units", ".go", ".ts",
				"tools/lookup.yaml", "sandbox/calculations.yaml", "kind: http", "from `unit`",
			},
			required: map[string][]string{
				"lib/_README.md":         {"lib/audit.py", "from lib.audit import record_change"},
				"models/_README.md":      {"models/SupportResponse.schema.json", "TypedDict", ".harnest/sdk/models/models.py"},
				"tools/_README.md":       {"tools/lookup.py", "from harnest.sdk import tool"},
				"tasks/_README.md":       {"tasks/prepare_report.py", "from harnest.sdk import task"},
				"cron/_README.md":        {"cron/daily_report.py", "from harnest.sdk import cron"},
				"lifecycle/_README.md":   {"models.py", "extract_memory", "@lifecycle.before_model", "lifecycle/audit.py"},
				"sandbox/_README.md":     {"configure_app", "await ctx.sandboxes.calculations.run(code)"},
				"extensions/_README.md":  {"language: python", "entrypoint: extension:extension", "extension.py"},
				"subagents/_README.md":   {"subagents/billing/instructions.md", "agent.py"},
				"tests/unit/_README.md":  {"tests/unit/test_*.py", "import unittest"},
				"tests/smoke/_README.md": {"tests/smoke/test_*.py", "HARNEST_TEST_BASE_URL"},
			},
		},
		{
			initFlag: "ts",
			forbidden: []string{
				"```go", "```python", "sdk/go/harnest", "from harnest.sdk import",
				"\npackage ", "go.mod", "Python", "unittest", "spec.units", ".go", ".py",
				"tools/lookup.yaml", "sandbox/calculations.yaml", "kind: http",
			},
			required: map[string][]string{
				"lib/_README.md":         {"lib/audit.ts", `from "../lib/audit.ts"`},
				"models/_README.md":      {"models/SupportResponse.schema.json", "TypeScript interfaces", ".harnest/sdk/models/models.ts"},
				"tools/_README.md":       {"tools/lookup.ts", "@harnest/sdk"},
				"tasks/_README.md":       {"tasks/prepare_report.ts", "@harnest/sdk"},
				"cron/_README.md":        {"cron/daily_report.ts", "@harnest/sdk"},
				"lifecycle/_README.md":   {"models.ts", "extractMemory", "lifecycle.beforeModel", "lifecycle/audit.ts"},
				"sandbox/_README.md":     {"configureApp", "await ctx.sandboxes.calculations.run(code)"},
				"extensions/_README.md":  {"language: typescript", "entrypoint: extension.ts", "extension.ts"},
				"subagents/_README.md":   {"subagents/billing/instructions.md", "agent.ts"},
				"tests/unit/_README.md":  {"tests/unit/*.test.ts", "node:test"},
				"tests/smoke/_README.md": {"tests/smoke/*.test.ts", "HARNEST_TEST_BASE_URL"},
			},
		},
	}

	for _, tc := range cases {
		t.Run(tc.initFlag, func(t *testing.T) {
			project := filepath.Join(t.TempDir(), "scoped-agent")
			// Exercise the full `harnest init --lang` CLI path so normalization aliases are covered.
			if _, _, err := executeForTest(t, defaultSystem(), "init", project, "--lang", tc.initFlag); err != nil {
				t.Fatalf("init --lang %s failed: %v", tc.initFlag, err)
			}
			assertLanguageScopedGuides(t, project, tc)
		})
	}
}

// assertLanguageScopedGuides checks that every _README.md exists, avoids foreign language instructions, and includes expected guidance.
func assertLanguageScopedGuides(t *testing.T, project string, tc languageGuideExpectations) {
	t.Helper()
	for _, rel := range allScaffoldGuidePaths {
		raw, err := os.ReadFile(filepath.Join(project, filepath.FromSlash(rel)))
		// Fail immediately if a standard guide file was omitted during scaffolding.
		if err != nil {
			t.Fatalf("read %s: %v", rel, err)
		}
		contents := string(raw)
		assertNoForbiddenGuideTokens(t, rel, contents, tc.forbidden)
		assertRequiredGuideTokens(t, rel, contents, tc.required[rel])
	}
}

// assertNoForbiddenGuideTokens fails when contents mention another programming language's instructions or SDK.
func assertNoForbiddenGuideTokens(t *testing.T, rel, contents string, forbidden []string) {
	t.Helper()
	for _, token := range forbidden {
		// Reject leaked foreign-language snippets or prose in a single-language project.
		if strings.Contains(contents, token) {
			t.Errorf("%s unexpectedly contains %q:\n%s", rel, token, contents)
		}
	}
}

// assertRequiredGuideTokens fails when contents omit any expected language-specific guidance snippet.
func assertRequiredGuideTokens(t *testing.T, rel, contents string, required []string) {
	t.Helper()
	for _, token := range required {
		// Require concrete syntax and filenames for the project's selected language.
		if !strings.Contains(contents, token) {
			t.Errorf("%s missing %q:\n%s", rel, token, contents)
		}
	}
}

// TestInitWithoutLangKeepsPolyglotFolderReadmes verifies omitted --lang continues documenting Go, TypeScript, and Python units.
func TestInitWithoutLangKeepsPolyglotFolderReadmes(t *testing.T) {
	project := filepath.Join(t.TempDir(), "polyglot-agent")
	// Initialize without --lang to verify multi-language guides remain intact for polyglot projects.
	if _, _, err := executeForTest(t, defaultSystem(), "init", project); err != nil {
		t.Fatalf("init without --lang failed: %v", err)
	}
	for rel, tokens := range map[string][]string{
		"tools/_README.md":     {"tools/lookup.go", "tools/lookup.ts", "tools/lookup.py", "spec.units"},
		"tasks/_README.md":     {"tasks/prepare_report.go", "tasks/prepare_report.ts", "tasks/prepare_report.py"},
		"cron/_README.md":      {"cron/daily_report.go", "cron/daily_report.ts", "cron/daily_report.py"},
		"lifecycle/_README.md": {"lifecycle/audit.go", "lifecycle/audit.ts", "lifecycle/audit.py"},
	} {
		contents := string(mustReadTestFile(t, filepath.Join(project, filepath.FromSlash(rel))))
		assertRequiredGuideTokens(t, rel, contents, tokens)
	}
}
