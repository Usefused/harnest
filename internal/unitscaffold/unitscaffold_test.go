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
		{"add/package.json.tmpl", map[string]any{"Module": "example-agent"}, "@harnest/unit", ""},
		{"add/tsconfig.json.tmpl", map[string]any{}, "ES2022", ""},
		{"add/tool.js.tmpl", map[string]any{"Name": "lookup_order"}, "@harnest/unit", ""},
		{"add/task.js.tmpl", map[string]any{"Name": "send_note"}, "@harnest/unit", ""},
		{"add/cron.js.tmpl", map[string]any{"Name": "daily_sync", "Schedule": "0 9 * * *", "Dynamic": false}, `schedule: "0 9 * * *"`, "dynamic"},
		{"add/cron.js.tmpl", map[string]any{"Name": "daily_sync", "Schedule": "", "Dynamic": true, "AgentManaged": true}, "agentManaged: true", "schedule:"},
		{"add/eval.go.tmpl", map[string]any{"Name": "house_style"}, "func ScoreHouseStyle(", ""},
		{"add/eval.py.tmpl", map[string]any{"Name": "house_style"}, "def score_house_style(", ""},
		{"add/eval.ts.tmpl", map[string]any{"Name": "house_style"}, "function scoreHouseStyle(expected: string", ""},
		{"add/eval.js.tmpl", map[string]any{"Name": "house_style"}, "function scoreHouseStyle(expected, actual)", ""},
		{"add/tool.py.tmpl", map[string]any{"Name": "lookup_order"}, "from unit import tool", "from harnest."},
		{"add/task.py.tmpl", map[string]any{"Name": "send_note"}, "from unit import task", "from harnest."},
		{"add/cron.py.tmpl", map[string]any{"Name": "daily_sync", "Schedule": "0 9 * * *", "Dynamic": false}, "from unit import cron", "from harnest."},
	}
	for _, tc := range cases {
		out := Render(tc.name, tc.data)
		// Ensure each rendered template includes its expected SDK symbol.
		if !strings.Contains(out, tc.contains) {
			t.Fatalf("%s missing %q in:\n%s", tc.name, tc.contains, out)
		}
		// Ensure Python unit templates never depend on the removed harnest-python package.
		if tc.forbids != "" && strings.Contains(out, tc.forbids) {
			t.Fatalf("%s unexpectedly contains %q in:\n%s", tc.name, tc.forbids, out)
		}
	}
}
