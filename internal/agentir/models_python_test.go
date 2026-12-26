// Verifies generated SDK type files against the supported Python interpreter.
package agentir

import (
	"os/exec"
	"path/filepath"
	"testing"

	"harnest.dev/harnest/internal/pythonhost"
)

// TestSDKParityModelGeneration checks required, optional, recursive and unusual field names.
func TestSDKParityModelGeneration(t *testing.T) {
	dir := t.TempDir()
	models := map[string]map[string]any{
		"Row": {"type": "object", "required": []any{"id"}, "properties": map[string]any{"id": map[string]any{"type": "integer"}, "display-name": map[string]any{"type": "string"}, "children": map[string]any{"type": "array", "items": map[string]any{"$ref": "#/Row"}}}},
	}
	// The sync path must create the Python module alongside the other SDK outputs.
	if err := GenerateModels(models, dir); err != nil {
		t.Fatal(err)
	}
	py, err := pythonhost.Find()
	if err != nil {
		t.Fatal(err)
	}
	script := `import runpy, sys
row=runpy.run_path(sys.argv[1])["Row"]
assert row.__required_keys__ == {"id"}
assert row.__optional_keys__ == {"display-name","children"}`
	// Validate by loading the generated file, not by comparing a source substring.
	if out, err := exec.Command(py, "-c", script, filepath.Join(dir, "models.py")).CombinedOutput(); err != nil {
		t.Fatalf("%v %s", err, out)
	}
}
