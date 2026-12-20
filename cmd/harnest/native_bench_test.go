// Tests the size, linked modules, ZIP inventory and behavior of real native executables.
package main

import (
	"bytes"
	"debug/buildinfo"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"strings"
	"testing"

	"harnest.dev/harnest/internal/agentir"
	"harnest.dev/harnest/internal/agentpack"
)

// assertMinimalExecutable measures the signed artifact and checks internal code as well as dependencies.
func assertMinimalExecutable(t *testing.T, bin string) {
	t.Helper()
	data, err := os.ReadFile(bin)
	if err != nil {
		t.Fatal(err)
	}
	t.Logf("Minimal signed binary: %d bytes", len(data))
	if len(data) >= 14<<20 {
		t.Fatalf("minimal binary is %d bytes, exceeds 14 MiB", len(data))
	}
	assertLinkedModules(t, bin, nil, []string{"github.com/tetratelabs/wazero", "modernc.org/sqlite", "github.com/redis/go-redis/v9", "github.com/jackc/pgx/v5", "github.com/gorilla/websocket"})
	for _, symbol := range []string{"pyunit.", "procunit.", "devstudio.", "connectors.", "mcp.", "work.", "graph.", "skills.", "store.NewSQLite", "llm.streamAnthropic", "llm.streamGemini", "httpserver.(*Server).mountPlayground"} {
		if bytes.Contains(data, []byte("harnest.dev/harnest/internal/goruntime/"+symbol)) {
			t.Errorf("minimal executable retained %s", symbol)
		}
	}
	if bytes.Contains(data, []byte("harnest.dev/harnest/internal/goruntime.(*httpToolExecutor).Execute")) {
		t.Error("minimal executable retained the HTTP tool executor")
	}
	report := readNativeReport(t, bin)
	if report.BinaryBytes != len(data) || report.LauncherBytes >= len(data) || report.LauncherBytes == 0 {
		t.Errorf("invalid byte accounting: %+v", report)
	}
}

// assertLinkedModules reads Go's linker metadata from the finished, signed executable.
func assertLinkedModules(t *testing.T, bin string, required, absent []string) {
	t.Helper()
	info, err := buildinfo.ReadFile(bin)
	if err != nil {
		t.Fatal(err)
	}
	modules := map[string]bool{}
	for _, dep := range info.Deps {
		modules[dep.Path] = true
	}
	for _, name := range required {
		if !modules[name] {
			t.Errorf("missing dependency %s", name)
		}
	}
	for _, name := range absent {
		if modules[name] {
			t.Errorf("unexpected dependency %s", name)
		}
	}
}

type nativeReport struct {
	BinaryBytes, LauncherBytes int
	Capabilities               map[string]bool
	PythonRequired             bool
}

// readNativeReport decodes the public report next to an executable.
func readNativeReport(t *testing.T, bin string) nativeReport {
	t.Helper()
	var report nativeReport
	if err := json.Unmarshal(mustReadTestFile(t, bin+".build-report.json"), &report); err != nil {
		t.Fatal(err)
	}
	return report
}

// nativeInventory reads ZIP entries independently of the compiler's build report.
func nativeInventory(t *testing.T, bin string) []string {
	t.Helper()
	archive, _, err := agentpack.ReadExecutable(bin)
	if err != nil {
		t.Fatal(err)
	}
	defer archive.Close()
	var names []string
	for _, f := range archive.File {
		names = append(names, f.Name)
	}
	return names
}

// TestNativeExecutableStorageAndLive proves toggling optional features changes the linked program and mounted routes.
func TestNativeExecutableStorageAndLive(t *testing.T) {
	root := t.TempDir()
	dir := filepath.Join(root, "tiny")
	runCLICommand(t, "init", dir, "--framework", "harnest", "--minimal")
	config := filepath.Join(dir, "config.yaml")
	base := string(mustReadTestFile(t, config))
	db := filepath.ToSlash(filepath.Join(root, "sessions.db"))
	if err := os.WriteFile(config, []byte(base+fmt.Sprintf("\n  storage:\n    sessions:\n      kind: sqlite\n      path: %q\nserver:\n  live: true\n", db)), 0644); err != nil {
		t.Fatal(err)
	}
	bin := filepath.Join(root, "tiny.exe")
	runCLICommand(t, "compile", dir, "-o", bin, "--format", "executable")
	assertLinkedModules(t, bin, []string{"modernc.org/sqlite", "github.com/gorilla/websocket"}, []string{"github.com/tetratelabs/wazero", "github.com/jackc/pgx/v5", "github.com/redis/go-redis/v9"})
	_, port := startCompiledNativeServe(t, bin, "http://127.0.0.1")
	resp, err := http.Get(fmt.Sprintf("http://127.0.0.1:%d/agent", port))
	if err != nil {
		t.Fatal(err)
	}
	defer resp.Body.Close()
	data, err := io.ReadAll(resp.Body)
	if err != nil || !bytes.Contains(data, []byte(`"/live"`)) || !fileExists(db) {
		t.Fatalf("expected live and SQLite: %s, %v", data, err)
	}
}

// TestNativeExecutablePythonAuthoring builds the same zero-code loop project before and after adding a Python tool unit.
func TestNativeExecutablePythonAuthoring(t *testing.T) {
	python, ok := findExistingRepoPython()
	if !ok {
		python, _ = exec.LookPath("python3")
	}
	if python == "" {
		python, _ = exec.LookPath("python")
	}
	if python == "" {
		t.Skip("no Python interpreter for Python unit inspection")
	}
	t.Setenv("HARNEST_PYTHON", python)
	root := t.TempDir()
	dir := writeMinimalHybridCLIProject(t, root)
	mock := newPolyglotMockLLM(t, "worker-Ada")
	defer mock.Close()
	// An unused helper is a build input, not a server-side Python worker.
	if err := os.Remove(filepath.Join(dir, "tools", "echo.py")); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(dir, "helper.py"), []byte("def ping(value: str) -> str:\n    return value\n"), 0644); err != nil {
		t.Fatal(err)
	}
	bare := filepath.Join(root, "bare.exe")
	runCLICommand(t, "compile", dir, "-o", bare, "--format", "executable", "--embed-python")
	assertMinimalExecutable(t, bare)
	if names := nativeInventory(t, bare); !slices.Equal(names, []string{"executable.json", "agent/agent-ir.json", "agent/instructions.md"}) {
		t.Fatalf("unexpected files: %v", names)
	}
	_, _, stop := startCompiledNativeServeHandle(t, bare, mock.URL)
	stop()
	checkPythonToolBinary(t, root, dir, python, mock.URL)
}

// checkPythonToolBinary executes a decorated Python tool and a local helper after relocation.
func checkPythonToolBinary(t *testing.T, root, dir, python, url string) {
	t.Helper()
	source := `from harnest.agent import tool
from helper import ping

@tool
def greet(name: str) -> str:
    """Greet a visitor."""
    return ping("worker-" + name)
`
	if err := os.WriteFile(filepath.Join(dir, "tools", "greet.py"), []byte(source), 0644); err != nil {
		t.Fatal(err)
	}
	bin := filepath.Join(root, "with-tool.exe")
	runCLICommand(t, "compile", dir, "-o", bin, "--format", "executable")
	report := readNativeReport(t, bin)
	if !report.PythonRequired || !report.Capabilities["PythonUnit"] {
		t.Fatalf("missing Python worker: %+v", report)
	}
	names := nativeInventory(t, bin)
	if slices.Contains(names, "agent/sdk/python/unit/describe.py") {
		t.Error("embedded the build-only Python AST inspector")
	}
	for _, name := range []string{"agent/sdk/python/unit/__main__.py", "agent/tools/greet.py", "agent/helper.py"} {
		if !slices.Contains(names, name) {
			t.Errorf("missing %q in %v", name, names)
		}
	}
	cmd := exec.Command(bin, "run", "--output", "json", "greet Ada")
	cmd.Dir = t.TempDir()
	cmd.Env = append(os.Environ(), "HARNEST_PYTHON="+python, "OPENAI_BASE_URL="+url, "OPENAI_API_KEY=test-key", "PYTHONPATH="+filepath.Join(sourceCheckoutRoot(), "src"))
	out, err := cmd.CombinedOutput()
	if err != nil || !strings.Contains(string(out), "worker-Ada") {
		t.Fatalf("Python worker failed: %v\n%s", err, out)
	}
}

// TestNativeExecutableEmbeddedPython runs a relocatable CPython distribution without a host interpreter.
func TestNativeExecutableEmbeddedPython(t *testing.T) {
	pythonRoot := os.Getenv(envPythonRoot)
	if pythonRoot == "" {
		t.Skip("set HARNEST_PYTHON_ROOT to an extracted relocatable CPython distribution")
	}
	root := t.TempDir()
	dir := writeMinimalHybridCLIProject(t, root)
	mock := newPolyglotMockLLM(t, "embedded-Ada")
	defer mock.Close()
	// The host needs the unit SDK even when Python is absent from PATH.
	if python, ok := findExistingRepoPython(); ok && os.Getenv("HARNEST_PYTHON") == "" {
		t.Setenv("HARNEST_PYTHON", python)
	}
	if err := os.WriteFile(filepath.Join(dir, "tools", "echo.py"), []byte("def greet(name: str) -> str:\n    \"\"\"Greet a visitor.\"\"\"\n    return 'embedded-' + name\n"), 0644); err != nil {
		t.Fatal(err)
	}
	bin := filepath.Join(root, "embedded.exe")
	runCLICommand(t, "compile", dir, "-o", bin, "--format", "executable", "--embed-python", "--python-root", pythonRoot)
	if err := os.Rename(dir, filepath.Join(root, "moved")); err != nil {
		t.Fatal(err)
	}
	cmd := exec.Command(bin, "run", "--output", "json", "greet Ada")
	cmd.Dir = t.TempDir()
	cmd.Env = []string{"PATH=" + cmd.Dir, "OPENAI_API_KEY=test-key", "OPENAI_BASE_URL=" + mock.URL}
	out, err := cmd.CombinedOutput()
	if err != nil || !strings.Contains(string(out), "embedded-Ada") {
		t.Fatalf("embedded worker failed: %v\n%s", err, out)
	}
}

// TestNativeExecutableRequirements ensures embedded workers avoid unselected optional dependencies.
func TestNativeExecutableRequirements(t *testing.T) {
	root := t.TempDir()
	project := `[project]
name="test"
dependencies=["common"]
[project.optional-dependencies]
reports=["chart"]
unused=["huge"]
`
	if err := os.WriteFile(filepath.Join(root, "pyproject.toml"), []byte(project), 0644); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(root, compileSelectionFile), []byte("version: 1\nextras: [reports]\n"), 0644); err != nil {
		t.Fatal(err)
	}
	requirements, err := nativePythonRequirements(root)
	if err != nil || !slices.Equal(requirements, []string{"chart", "common"}) {
		t.Fatalf("unexpected worker requirements: %v, %v", requirements, err)
	}
}

// TestNativeExecutableAssets distinguishes dynamic skill resources from explicit allowlists and stale workers.
func TestNativeExecutableAssets(t *testing.T) {
	doc := &agentir.Document{
		Skills: map[string]agentir.SkillSpec{
			"dynamic": {Path: "skills/open/SKILL.md"},
			"limited": {Path: "skills/limited", Resources: []string{"data.csv"}},
		},
		Tasks: map[string]agentir.TaskSpec{"report": {Runtime: agentir.ToolRuntimeSpec{Kind: "process_unit", Command: []string{"node", "./compiled_units/report/units.mjs"}}}},
	}
	include := nativeAssetFilter(doc)
	for path, want := range map[string]bool{
		"skills/open/refs/contents.txt": true, "skills/open-old/README.md": false,
		"skills/limited/SKILL.md": true, "skills/limited/data.csv": true, "skills/limited/unused.txt": false,
		"compiled_units/report/units.mjs": true, "compiled_units/old/tool": false, "agent.py": false,
	} {
		if include(path) != want {
			t.Errorf("expected inclusion of %s to be %t", path, want)
		}
	}
}
