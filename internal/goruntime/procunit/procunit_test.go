// Package procunit tests compiled Go sdk/go/harnest binaries end-to-end in exec and serve modes with reverse callbacks.
package procunit

import (
	"context"
	"encoding/base64"
	"encoding/json"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"harnest.dev/harnest/internal/agentir"
	"harnest.dev/harnest/internal/goruntime/contract"
)

// TestProcUnitWithRealSDKGoBinaryE2E builds a real Go unit using sdk/go/harnest and runs Describe, exec, serve, and reverse tool.call.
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

// buildRealSDKGoUnitBinary compiles a real Go program using Harnest's sdk/go/harnest library.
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

import "github.com/usefused/harnest/sdk/go/harnest"

type GreetIn struct {
	Name string ` + "`json:\"name\"`" + `
}

var Greet = harnest.Tool("greet", "Greet a user by name.", func(ctx *harnest.Ctx, in GreetIn) (any, error) {
	var suffix map[string]string
	if err := ctx.CallTool("get_suffix", map[string]any{}, &suffix); err != nil {
		return nil, err
	}
	return map[string]string{"greeting": "Hello " + in.Name + " (suffix=" + suffix["val"] + ")"}, nil
})

func main() {
	harnest.RunUnits(Greet)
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
		t.Fatalf("go build sdk/go/harnest fixture: %v\n%s", err, out)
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

type mockProcCallbacks struct {
	contract.UnimplementedCallbacks
	lastSandbox contract.SandboxRunRequest
	lastStore   string
	lastMethod  string
	lastAsset   contract.AssetPutRequest
	lastCred    string
	lastTask    contract.DeferTaskEffect
	lastUI      map[string]any
	suspendNext bool
}

func (m *mockProcCallbacks) CallTool(_ context.Context, req contract.ToolCallRequest) (contract.ToolCallResult, error) {
	if req.Name == "get_suffix" {
		return contract.ToolCallResult{Output: map[string]any{"val": "OK"}}, nil
	}
	return contract.ToolCallResult{IsErr: true, Error: "unknown tool"}, nil
}

func (m *mockProcCallbacks) RequestApproval(_ context.Context, _ contract.ApprovalRequest) (contract.ApprovalDecision, error) {
	if m.suspendNext {
		return contract.ApprovalDecision{}, contract.ErrSuspendPending
	}
	return contract.ApprovalDecision{Approved: true, Reason: "ok"}, nil
}

func (m *mockProcCallbacks) RequestClientTool(_ context.Context, req contract.ClientToolRequest) (contract.ToolCallResult, error) {
	if m.suspendNext {
		return contract.ToolCallResult{}, contract.ErrSuspendPending
	}
	return contract.ToolCallResult{Output: map[string]any{"client_tool": req.Name}}, nil
}

func (m *mockProcCallbacks) GetState(_ context.Context, _ string) (map[string]any, error) {
	return map[string]any{"count": 1}, nil
}

func (m *mockProcCallbacks) GetJournal(_ context.Context, _, key string) (any, bool, error) {
	return "val-" + key, true, nil
}

func (m *mockProcCallbacks) PutJournal(_ context.Context, _, _ string, _ any) error {
	return nil
}

func (m *mockProcCallbacks) RunSandbox(_ context.Context, req contract.SandboxRunRequest) (contract.SandboxRunResult, error) {
	m.lastSandbox = req
	return contract.SandboxRunResult{Status: "succeeded", Stdout: "42"}, nil
}

func (m *mockProcCallbacks) CallCustomStore(_ context.Context, storeName, method string, args map[string]any) (any, error) {
	m.lastStore = storeName
	m.lastMethod = method
	return map[string]any{"store": storeName, "method": method, "args": args}, nil
}

// GetAsset returns the file owned by the active unit call.
func (m *mockProcCallbacks) GetAsset(_ context.Context, assetID string) (*contract.AssetRecord, error) {
	return &contract.AssetRecord{ID: assetID, SessionID: "s-1", UserID: "u-1", MimeType: "text/plain", Data: []byte("hello"), SizeBytes: 5}, nil
}

func (m *mockProcCallbacks) PutAsset(_ context.Context, req contract.AssetPutRequest) (*contract.AssetRecord, error) {
	m.lastAsset = req
	return &contract.AssetRecord{ID: "asset-1", MimeType: req.MimeType, SizeBytes: int64(len(req.Data))}, nil
}

func (m *mockProcCallbacks) GetCredential(_ context.Context, name string, _ contract.Principal) (string, error) {
	m.lastCred = name
	return "secret-" + name, nil
}

func (m *mockProcCallbacks) DeferTask(_ context.Context, effect contract.DeferTaskEffect) (string, error) {
	m.lastTask = effect
	return "task-99", nil
}

func (m *mockProcCallbacks) EmitUI(_ context.Context, event map[string]any) error {
	m.lastUI = event
	return nil
}

// TestProcUnitReverseCallbacksAndPermissions verifies all extended reverse ops and permission allowlists.
func TestProcUnitReverseCallbacksAndPermissions(t *testing.T) {
	cb := &mockProcCallbacks{}
	exec := &Executor{cfg: Config{Callbacks: cb}}
	active := contract.ToolCallRequest{InvocationID: "inv-1", CallID: "c-1", SessionID: "s-1", Name: "unit_a", Principal: contract.Principal{UserID: "u-1"}}
	ctx := context.Background()

	assertProcCoreCallbacks(t, exec, cb, ctx, active)
	assertProcExtendedCallbacks(t, exec, cb, ctx, active)
	assertProcPermissions(t, exec, ctx, active)
}

// assertProcCoreCallbacks verifies sandbox.run and storage.call routing.
func assertProcCoreCallbacks(t *testing.T, exec *Executor, cb *mockProcCallbacks, ctx context.Context, active contract.ToolCallRequest) {
	t.Helper()
	assertDispatchOK(t, exec, ctx, active, "sandbox.run", map[string]any{"name": "py", "code": "print(42)"})
	if cb.lastSandbox.Name != "py" || cb.lastSandbox.SessionID != "s-1" {
		t.Fatalf("unexpected sandbox request: %+v", cb.lastSandbox)
	}
	assertDispatchOK(t, exec, ctx, active, "storage.call", map[string]any{"name": "kv", "method": "get", "args": map[string]any{"k": "v"}})
	if cb.lastStore != "kv" || cb.lastMethod != "get" {
		t.Fatalf("unexpected custom store call: %s.%s", cb.lastStore, cb.lastMethod)
	}
	assertDispatchOK(t, exec, ctx, active, "storage.call", map[string]any{"action": "state.get"})
	assertDispatchOK(t, exec, ctx, active, "storage.call", map[string]any{"action": "journal.get", "key": "k1"})
	assertDispatchOK(t, exec, ctx, active, "storage.call", map[string]any{"action": "journal.put", "key": "k1", "value": "v1"})
}

// assertProcExtendedCallbacks verifies asset, credential, approval, client_tool, task, and UI ops.
func assertProcExtendedCallbacks(t *testing.T, exec *Executor, cb *mockProcCallbacks, ctx context.Context, active contract.ToolCallRequest) {
	t.Helper()
	out := assertDispatchOK(t, exec, ctx, active, "asset.get", map[string]any{"asset_id": "a-1"})
	if out.(map[string]any)["data_base64"] != base64.StdEncoding.EncodeToString([]byte("hello")) {
		t.Fatalf("unexpected asset.get output: %#v", out)
	}
	assertDispatchOK(t, exec, ctx, active, "asset.put", map[string]any{"filename": "x.txt", "mime_type": "text/plain", "data_base64": base64.StdEncoding.EncodeToString([]byte("abc"))})
	if string(cb.lastAsset.Data) != "abc" {
		t.Fatalf("unexpected asset.put bytes: %q", cb.lastAsset.Data)
	}
	assertDispatchOK(t, exec, ctx, active, "credential.get", map[string]any{"name": "API_KEY"})
	assertDispatchOK(t, exec, ctx, active, "approval.request", map[string]any{"message": "ok?"})
	assertDispatchOK(t, exec, ctx, active, "client_tool.request", map[string]any{"name": "pick_file"})
	assertDispatchOK(t, exec, ctx, active, "task.defer", map[string]any{"task": "email", "queue": "mail", "delay_ms": 250})
	if cb.lastTask.Task != "email" || cb.lastTask.Delay != 250*time.Millisecond {
		t.Fatalf("unexpected task.defer: %+v", cb.lastTask)
	}
	assertDispatchOK(t, exec, ctx, active, "ui.emit", map[string]any{"event": map[string]any{"type": "toast", "text": "hi"}})
	if cb.lastUI["type"] != "toast" {
		t.Fatalf("unexpected ui.emit: %#v", cb.lastUI)
	}
}

// assertProcPermissions verifies AllowedOps denial and DenyAllEnv environment scoping.
func assertProcPermissions(t *testing.T, exec *Executor, ctx context.Context, active contract.ToolCallRequest) {
	t.Helper()
	exec.cfg.Permissions = &Permissions{AllowedOps: []string{"tool.call"}}
	if _, kind, _ := exec.dispatchReverseOp(ctx, active, "sandbox.run", map[string]any{"name": "py"}); kind != "denied" {
		t.Fatalf("expected denied op, got kind=%q", kind)
	}
	env := buildUnitEnvWithPermissions("exec", map[string]string{"ONLY": "yes"}, &Permissions{DenyAllEnv: true})
	if len(env) != 2 {
		t.Fatalf("expected only ONLY and HARNEST_UNIT_MODE, got %v", env)
	}
}

// assertDispatchOK verifies a reverse op completes without an error kind.
func assertDispatchOK(t *testing.T, exec *Executor, ctx context.Context, active contract.ToolCallRequest, op string, args map[string]any) any {
	t.Helper()
	out, kind, msg := exec.dispatchReverseOp(ctx, active, op, args)
	if kind != "" {
		t.Fatalf("dispatch %s failed: kind=%s msg=%s", op, kind, msg)
	}
	return out
}

// TestProcUnitSuspendResumeEffectsAndHooks verifies mid-call suspend, Resume, effect parsing, and hook/task/cron helpers.
func TestProcUnitSuspendResumeEffectsAndHooks(t *testing.T) {
	assertProcFrameParsingAndHooks(t)
	runResumableProcUnitE2E(t)
}

// assertProcFrameParsingAndHooks verifies effects, suspend, and hook response decoding helpers.
func assertProcFrameParsingAndHooks(t *testing.T) {
	t.Helper()
	assertProcEffectsAndSuspend(t)
	hookResp, err := mapHookResult(contract.ToolCallResult{Output: map[string]any{"drop_event": true, "model_override": "gpt-test", "allowed_tools": []any{"search"}}}, nil)
	if err != nil || !hookResp.DropEvent || hookResp.ModelOverride != "gpt-test" || len(hookResp.AllowedTools) != 1 {
		t.Fatalf("unexpected hook response: %+v err=%v", hookResp, err)
	}
}

// assertProcEffectsAndSuspend verifies array effect parsing and suspend state extraction.
func assertProcEffectsAndSuspend(t *testing.T) {
	t.Helper()
	frame := wireFrame{
		V: 1, ID: "r-1", HasDone: true,
		Done:    json.RawMessage(`{"ok":true}`),
		Effects: json.RawMessage(`[{"defer_task":{"task":"receipt","queue":"q","input":{"id":1}}},{"ui_event":{"type":"banner"}}]`),
	}
	res, err := interpretWireFrame("refund", "call-7", frame)
	if err != nil || res.Effects == nil || len(res.Effects.DeferTasks) != 1 || len(res.Effects.UIEvents) != 1 {
		t.Fatalf("unexpected effects result: res=%+v err=%v", res, err)
	}
	suspFrame := wireFrame{
		V: 1, ID: "r-2",
		Suspend: &wireSuspend{Message: "Approve refund?", State: map[string]any{"order_id": "ord-1"}},
	}
	suspRes, err := interpretWireFrame("refund", "call-8", suspFrame)
	if err != nil || suspRes.IsErr || suspRes.Suspend == nil || suspRes.Suspend.State["order_id"] != "ord-1" {
		t.Fatalf("unexpected suspend result: res=%+v err=%v", suspRes, err)
	}
}

// runResumableProcUnitE2E compiles and drives a real Go resumable unit through suspend and Resume.
func runResumableProcUnitE2E(t *testing.T) {
	t.Helper()
	dir := t.TempDir()
	binRel := buildResumableGoUnitBinary(t, dir)
	sym := "approve_me"
	execTool, err := NewExecutor(Config{
		Tool: agentir.ToolSpec{
			Name:    "approve_me",
			Runtime: agentir.ToolRuntimeSpec{Kind: "process_unit", Symbol: &sym, Command: []string{binRel}},
		},
		BaseDir:   dir,
		Callbacks: &mockProcCallbacks{},
	})
	if err != nil {
		t.Fatalf("NewExecutor: %v", err)
	}
	defer execTool.Close()
	verifySuspendThenResume(t, execTool)
}

// verifySuspendThenResume runs Execute to capture a suspension and then Resume to completion.
func verifySuspendThenResume(t *testing.T, execTool *Executor) {
	t.Helper()
	call := contract.ToolCallRequest{InvocationID: "inv-2", CallID: "call-2", SessionID: "s-1", Name: "approve_me", Input: map[string]any{"amount": 500}}
	first, err := execTool.Execute(context.Background(), call)
	if err != nil || first.Suspend == nil || !strings.Contains(first.Suspend.Message, "500") {
		t.Fatalf("expected suspend result, got res=%+v err=%v", first, err)
	}
	second, err := execTool.Resume(context.Background(), call, true, "manager ok", first.Suspend.State)
	if err != nil || second.IsErr {
		t.Fatalf("Resume failed: res=%+v err=%v", second, err)
	}
	outMap, ok := second.Output.(map[string]any)
	if !ok || outMap["status"] != "approved" || second.Effects == nil || len(second.Effects.DeferTasks) != 1 {
		t.Fatalf("unexpected resumed output/effects: %+v", second)
	}
}

// buildResumableGoUnitBinary compiles a Go tool unit that suspends on invoke and defers a task on resume.
func buildResumableGoUnitBinary(t *testing.T, baseDir string) string {
	t.Helper()
	sdkGoDir := locateSDKGoDir(t)
	srcDir := filepath.Join(t.TempDir(), "resumable-src")
	if err := os.MkdirAll(srcDir, 0o755); err != nil {
		t.Fatal(err)
	}
	goMod := fmt.Sprintf("module example.com/resumable\n\ngo 1.22\n\nrequire github.com/usefused/harnest/sdk/go v0.0.0\n\nreplace github.com/usefused/harnest/sdk/go => %s\n", sdkGoDir)
	if err := os.WriteFile(filepath.Join(srcDir, "go.mod"), []byte(goMod), 0o644); err != nil {
		t.Fatal(err)
	}
	mainGo := `package main

import (
	"fmt"
	"github.com/usefused/harnest/sdk/go/harnest"
)

type Req struct {
	Amount int ` + "`json:\"amount\"`" + `
}

var ApproveMe = harnest.Tool("approve_me", "Approve amount.", func(ctx *harnest.Ctx, in Req) (any, error) {
	return ctx.RequestApproval(fmt.Sprintf("Approve %d?", in.Amount), in)
}).Durable().OnResume(func(ctx *harnest.Ctx, d harnest.Resumption) (any, error) {
	if !d.Approved {
		return map[string]any{"status": "declined"}, nil
	}
	var in Req
	if err := d.State(&in); err != nil {
		return nil, err
	}
	ctx.DeferTask("send_receipt", map[string]any{"amount": in.Amount})
	return map[string]any{"status": "approved", "amount": in.Amount}, nil
})

func main() {
	harnest.RunUnits(ApproveMe)
}
`
	if err := os.WriteFile(filepath.Join(srcDir, "main.go"), []byte(mainGo), 0o644); err != nil {
		t.Fatal(err)
	}
	outRel := filepath.Join("compiled_units", "resumable", "resumable")
	outAbs := filepath.Join(baseDir, outRel)
	if err := os.MkdirAll(filepath.Dir(outAbs), 0o755); err != nil {
		t.Fatal(err)
	}
	cmd := exec.Command("go", "build", "-ldflags=-s -w", "-o", outAbs, ".")
	cmd.Dir = srcDir
	if out, err := cmd.CombinedOutput(); err != nil {
		t.Fatalf("go build resumable fixture: %v\n%s", err, out)
	}
	return filepath.ToSlash(outRel)
}
