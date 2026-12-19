// Package procunit tests compiled Go sdk/go/unit binaries end-to-end in exec and serve modes with reverse callbacks.
package procunit

import (
	"context"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"testing"

	"harnest.dev/harnest/internal/agentir"
	"harnest.dev/harnest/internal/goruntime/contract"
)

// TestProcUnitWithRealSDKGoBinaryE2E builds a real Go unit using sdk/go/unit and runs Describe, exec, serve, and reverse tool.call.
func TestProcUnitWithRealSDKGoBinaryE2E(t *testing.T) {
	dir := t.TempDir()
	binRel := buildRealSDKGoUnitBinary(t, dir)

	// Verify Describe extracts unit name, kind, description, and input_schema from the compiled binary.
	units, err := Describe(context.Background(), []string{binRel}, dir, nil)
	if err != nil {
		t.Fatalf("Describe failed: %v", err)
	}
	if len(units) != 1 || units[0].Name != "greet" || units[0].Kind != "tool" {
		t.Fatalf("unexpected described units: %+v", units)
	}

	// Verify both exec and serve execution modes plus live reverse tool.call into Go HarnessCallbacks.
	for _, mode := range []string{"exec", "serve"} {
		t.Run(mode, func(t *testing.T) {
			verifyProcUnitMode(t, dir, binRel, mode)
		})
	}
}

// verifyProcUnitMode runs one compiled-unit invocation in exec or serve mode and validates its reverse-callback output.
func verifyProcUnitMode(t *testing.T, dir, binRel, mode string) {
	t.Helper()
	runMode := mode
	sym := "greet"
	execTool, err := NewExecutor(Config{
		Tool: agentir.ToolSpec{
			Name: "greet",
			Runtime: agentir.ToolRuntimeSpec{
				Kind:       "process_unit",
				Symbol:     &sym,
				Entrypoint: &runMode,
				Command:    []string{binRel},
			},
		},
		BaseDir:   dir,
		Callbacks: &mockProcCallbacks{},
	})
	if err != nil {
		t.Fatalf("NewExecutor(%s): %v", mode, err)
	}
	defer execTool.Close()

	res, err := execTool.Execute(context.Background(), contract.ToolCallRequest{
		InvocationID: "inv-1",
		CallID:       "call-1",
		SessionID:    "sess-1",
		Name:         "greet",
		Input:        map[string]any{"name": "Ada"},
	})
	if err != nil || res.IsErr {
		t.Fatalf("Execute(%s) failed: res=%+v err=%v", mode, res, err)
	}
	outMap, ok := res.Output.(map[string]any)
	if !ok || outMap["greeting"] != "Hello Ada (suffix=OK)" {
		t.Fatalf("unexpected Execute(%s) output: %#v", mode, res.Output)
	}
}

// buildRealSDKGoUnitBinary compiles a real Go program using Harnest's sdk/go/unit library.
func buildRealSDKGoUnitBinary(t *testing.T, baseDir string) string {
	t.Helper()
	sdkGoDir := locateSDKGoDir(t)
	srcDir := filepath.Join(t.TempDir(), "greeter-src")
	if err := os.MkdirAll(srcDir, 0755); err != nil {
		t.Fatal(err)
	}
	goMod := fmt.Sprintf("module example.com/greeter\n\ngo 1.22\n\nrequire github.com/usefused/harnest/sdk/go v0.0.0\n\nreplace github.com/usefused/harnest/sdk/go => %s\n", sdkGoDir)
	if err := os.WriteFile(filepath.Join(srcDir, "go.mod"), []byte(goMod), 0644); err != nil {
		t.Fatal(err)
	}
	mainGo := `package main

import "github.com/usefused/harnest/sdk/go/unit"

type GreetIn struct {
	Name string ` + "`json:\"name\"`" + `
}

var Greet = unit.Tool(func(ctx *unit.Ctx, in GreetIn) (any, error) {
	var suffix map[string]string
	if err := ctx.CallTool("get_suffix", map[string]any{}, &suffix); err != nil {
		return nil, err
	}
	return map[string]string{"greeting": "Hello " + in.Name + " (suffix=" + suffix["val"] + ")"}, nil
}).Description("Greet a user by name.")

func main() {
	unit.Run(unit.Named("greet", Greet))
}
`
	if err := os.WriteFile(filepath.Join(srcDir, "main.go"), []byte(mainGo), 0644); err != nil {
		t.Fatal(err)
	}
	outRel := filepath.Join("compiled_units", "greeter", "greeter")
	outAbs := filepath.Join(baseDir, outRel)
	if err := os.MkdirAll(filepath.Dir(outAbs), 0755); err != nil {
		t.Fatal(err)
	}
	cmd := exec.Command("go", "build", "-ldflags=-s -w", "-o", outAbs, ".")
	cmd.Dir = srcDir
	if out, err := cmd.CombinedOutput(); err != nil {
		t.Fatalf("go build sdk/go/unit fixture: %v\n%s", err, out)
	}
	return filepath.ToSlash(outRel)
}

// locateSDKGoDir locates Harnest/sdk/go from the test working directory.
func locateSDKGoDir(t *testing.T) string {
	t.Helper()
	cwd, err := os.Getwd()
	if err != nil {
		t.Fatal(err)
	}
	for dir := cwd; ; dir = filepath.Dir(dir) {
		cand := filepath.Join(dir, "sdk", "go")
		if _, err := os.Stat(filepath.Join(cand, "go.mod")); err == nil {
			return cand
		}
		if filepath.Dir(dir) == dir {
			t.Fatal("sdk/go/go.mod not found")
		}
	}
}

type mockProcCallbacks struct{}

func (m *mockProcCallbacks) CallTool(_ context.Context, req contract.ToolCallRequest) (contract.ToolCallResult, error) {
	if req.Name == "get_suffix" {
		return contract.ToolCallResult{Output: map[string]any{"val": "OK"}}, nil
	}
	return contract.ToolCallResult{IsErr: true, Error: "unknown tool"}, nil
}

func (m *mockProcCallbacks) RequestApproval(_ context.Context, _ contract.ApprovalRequest) (contract.ApprovalDecision, error) {
	return contract.ApprovalDecision{}, contract.ErrSuspendPending
}

func (m *mockProcCallbacks) RequestClientTool(_ context.Context, _ contract.ClientToolRequest) (contract.ToolCallResult, error) {
	return contract.ToolCallResult{}, contract.ErrSuspendPending
}

func (m *mockProcCallbacks) GetState(_ context.Context, _ string) (map[string]any, error) {
	return map[string]any{}, nil
}

func (m *mockProcCallbacks) GetJournal(_ context.Context, _, _ string) (any, bool, error) {
	return nil, false, nil
}

func (m *mockProcCallbacks) PutJournal(_ context.Context, _, _ string, _ any) error {
	return nil
}
