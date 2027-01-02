// Tests embedded multi-language unit and manifest templates in unitscaffold.
package unitscaffold

import (
	"strings"
	"testing"
)

// TestRenderUnitTemplates verifies all Go, JS/TS, and Python unit templates render cleanly with stdlib-only imports.
func TestRenderUnitTemplates(t *testing.T) {
	cases := []struct {
		name     string
		data     map[string]any
		contains string
		forbids  string
	}{
		{"add/go.mod.tmpl", map[string]any{"Module": "example-agent"}, "github.com/usefused/harnest/sdk/go", ""},
		{"add/package.json.tmpl", map[string]any{"Module": "example-agent"}, "@harnest/sdk", ""},
		{"add/tsconfig.json.tmpl", map[string]any{}, "ES2022", ""},
		{"add/tool.js.tmpl", map[string]any{"Name": "lookup_order"}, "@harnest/sdk", ""},
		{"add/task.js.tmpl", map[string]any{"Name": "send_note"}, "@harnest/sdk", ""},
		{"add/cron.js.tmpl", map[string]any{"Name": "daily_sync", "Schedule": "0 9 * * *", "Dynamic": false}, `schedule: "0 9 * * *"`, "dynamic"},
		{"add/cron.js.tmpl", map[string]any{"Name": "daily_sync", "Schedule": "", "Dynamic": true, "AgentManaged": true}, "agentManaged: true", "schedule:"},
		{"add/eval.go.tmpl", map[string]any{"Name": "house_style"}, "func ScoreHouseStyle(", ""},
		{"add/eval.py.tmpl", map[string]any{"Name": "house_style"}, "def score_house_style(", ""},
		{"add/eval.ts.tmpl", map[string]any{"Name": "house_style"}, "function scoreHouseStyle(expected: string", ""},
		{"add/eval.js.tmpl", map[string]any{"Name": "house_style"}, "function scoreHouseStyle(expected, actual)", ""},
		{"add/tool.py.tmpl", map[string]any{"Name": "lookup_order"}, "from harnest.sdk import tool", "from unit"},
		{"add/task.py.tmpl", map[string]any{"Name": "send_note"}, "from harnest.sdk import task", "from unit"},
		{"add/cron.py.tmpl", map[string]any{"Name": "daily_sync", "Schedule": "0 9 * * *", "Dynamic": false}, "from harnest.sdk import cron", "from unit"},
	}
	for _, tc := range cases {
		out := Render(tc.name, tc.data)
		// Ensure each rendered template includes its expected SDK symbol.
		if !strings.Contains(out, tc.contains) {
			t.Fatalf("%s missing %q in:\n%s", tc.name, tc.contains, out)
		}
		// Ensure Python unit templates import harnest.sdk and never the removed unit package.
		if tc.forbids != "" && strings.Contains(out, tc.forbids) {
			t.Fatalf("%s unexpectedly contains %q in:\n%s", tc.name, tc.forbids, out)
		}
	}
}

// TestRenderFolderGuidesFormatting verifies every embedded folder guide renders cleanly across all languages without blank-lineruns.
func TestRenderFolderGuidesFormatting(t *testing.T) {
	for _, lang := range []string{"", "go", "python", "ts"} {
		files := map[string]string{}
		WriteFolderGuides(files, lang)
		// Require every registered folder guide to populate a corresponding _README.md entry.
		if len(files) != len(GuideFolders()) {
			t.Fatalf("lang %q wrote %d guides, want %d", lang, len(files), len(GuideFolders()))
		}
		for _, folder := range GuideFolders() {
			out := RenderFolderGuide(folder, lang)
			assertCleanMarkdownGuide(t, folder, lang, out)
		}
	}
	selected := []string{"tools", "mcp", "lifecycle", "tests/evals"}
	subset := map[string]string{}
	WriteSelectedFolderGuides(subset, selected, "ts")
	// Confirm selective guide rendering emits only the requested folder guides.
	if len(subset) != len(selected) {
		t.Fatalf("WriteSelectedFolderGuides wrote %d guides, want %d", len(subset), len(selected))
	}
	for _, folder := range selected {
		if _, ok := subset[folder+"/_README.md"]; !ok {
			t.Fatalf("WriteSelectedFolderGuides missing %s/_README.md", folder)
		}
	}
}

// assertCleanMarkdownGuide ensures rendered Markdown guides start with a heading, end with one newline, and avoid prose blank-line runs.
func assertCleanMarkdownGuide(t *testing.T, folder, lang, out string) {
	t.Helper()
	// Require every folder guide to open with an H1 heading.
	if !strings.HasPrefix(out, "# ") {
		t.Errorf("%s (%q) does not start with '# ':\n%s", folder, lang, out)
	}
	// Reject triple blank lines anywhere and double blank lines outside PEP 8 Python code blocks.
	if strings.Contains(out, "\n\n\n\n") || (lang != "python" && strings.Contains(out, "\n\n\n")) {
		t.Errorf("%s (%q) contains unexpected blank-line runs:\n%s", folder, lang, out)
	}
	// Enforce a single trailing newline on every generated Markdown file.
	if !strings.HasSuffix(out, "\n") || strings.HasSuffix(out, "\n\n") {
		t.Errorf("%s (%q) must end with a single newline:\n%q", folder, lang, out)
	}
}
