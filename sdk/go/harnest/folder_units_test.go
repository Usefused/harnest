// Tests native Go folder unit builders, retryability helpers, unsupported-type rejection, and zero-TCP StartInProcess.
package harnest_test

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"net/http"
	"net/http/httptest"
	"testing"
	"time"

	"github.com/usefused/harnest/sdk/go/harnest"
	"github.com/usefused/harnest/sdk/go/internal/unit"
)

type folderEchoIn struct {
	Msg string `json:"msg"`
}

// TestFolderUnitsAndInProcessServer verifies NewTool, NewClientTool, NewTask, NewCron, NewCronTask, NewHook, NewHookFunc, and StartInProcess.
func TestFolderUnitsAndInProcessServer(t *testing.T) {
	reg := harnest.NewRegistry()
	root := harnest.NewAgent(harnest.AgentConfig{
		Name:    "inproc_demo",
		Model:   harnest.FromOpenAIEnvironment(),
		History: "session",
	})
	reg.RegisterModel(harnest.FromOpenAIEnvironment())

	echoTool := harnest.NewTool(func(ctx *harnest.Ctx, in folderEchoIn) (any, error) {
		ctx.DeferTask("audit_task", map[string]any{"msg": in.Msg})
		return map[string]string{"echo": in.Msg}, nil
	}).WithDescription("Custom echo description.").Durable()
	clientTool := harnest.NewClientTool[folderEchoIn]()
	auditTask := harnest.NewTask(func(_ *harnest.Ctx, in folderEchoIn) (any, error) {
		return map[string]string{"audited": in.Msg}, nil
	}).Queue("audit").MaxRetries(2)
	tickCron := harnest.NewCron("0 * * * *", func(_ *harnest.Ctx) (any, error) {
		return "tick", nil
	})
	auditCron := harnest.NewCronTask("30 * * * *", "audit_task")
	typedHook := harnest.NewHook(func(_ *harnest.Ctx, in folderEchoIn) (any, error) {
		return map[string]string{"hooked": in.Msg}, nil
	}).Description("Typed private hook.").Timeout(5 * time.Second)
	privHook := harnest.NewHookFunc(func(_ *harnest.Ctx) (any, error) {
		return map[string]bool{"ok": true}, nil
	})

	mustBind(t, reg, "", "tool", "echo", "Echoes a message.", echoTool)
	mustBind(t, reg, "", "tool", "pick_msg", "Picks a message on the client.", clientTool)
	mustBind(t, reg, "", "task", "audit_task", "Audits a message.", auditTask)
	mustBind(t, reg, "", "cron", "hourly_tick", "Ticks hourly.", tickCron)
	mustBind(t, reg, "", "cron", "half_hour_audit", "Runs audit_task.", auditCron)
	mustBind(t, reg, "", "hook", "typed_hook", "Typed hook.", typedHook)
	mustBind(t, reg, "", "hook", "priv_hook", "Private hook.", privHook)

	assertInProcessDispatch(t, reg, root)
}

// TestFolderUnitRejectionsAndRetryHelpers verifies unsupported folder unit rejection and NonRetryable/Retryable helpers.
func TestFolderUnitRejectionsAndRetryHelpers(t *testing.T) {
	reg := harnest.NewRegistry()
	legacyTool := unit.Tool(func(_ *unit.Ctx, in folderEchoIn) (any, error) {
		return in.Msg, nil
	})
	// Reject legacy *unit.Definition values now that native folder units require sdk/go/harnest builders.
	if err := reg.BindFolderUnit("", "tool", "legacy_echo", "Legacy tool.", legacyTool); err == nil {
		t.Fatalf("expected *unit.Definition to be rejected by BindFolderUnit")
	}
	// Reject arbitrary unsupported Go values passed to BindFolderUnit.
	if err := reg.BindFolderUnit("", "tool", "bad_type", "Bad.", "not-a-unit"); err == nil {
		t.Fatalf("expected string value to be rejected by BindFolderUnit")
	}
	// Reject mismatched folder kind bindings (e.g. *TaskDef bound under "tool").
	if err := reg.BindFolderUnit("", "tool", "wrong_kind", "Wrong.", harnest.NewTask(func(_ *harnest.Ctx, in folderEchoIn) (any, error) {
		return in.Msg, nil
	})); err == nil {
		t.Fatalf("expected kind mismatch to be rejected by BindFolderUnit")
	}
	assertRetryabilityHelpers(t)
}

// assertRetryabilityHelpers verifies Retryable, RetryableError, NonRetryable, and IsRetryable semantics.
func assertRetryabilityHelpers(t *testing.T) {
	t.Helper()
	// Confirm nil errors stay nil across Retryable and NonRetryable wrappers.
	if harnest.NonRetryable(nil) != nil || harnest.Retryable(nil) != nil {
		t.Fatalf("expected nil error wrappers to return nil")
	}
	base := errors.New("boom")
	assertErrorRetryability(t, harnest.NonRetryable(base), false, "boom")
	transient := harnest.RetryableError(base)
	assertErrorRetryability(t, transient, true, "boom")
	assertErrorRetryability(t, harnest.Retryable(base), true, "boom")
	assertErrorRetryability(t, harnest.NonRetryable(transient), false, "boom")
}

// assertErrorRetryability checks that err is non-nil, matches wantMsg, and reports wantRetryable.
func assertErrorRetryability(t *testing.T, err error, wantRetryable bool, wantMsg string) {
	t.Helper()
	// Require a non-nil error matching the expected message text.
	if err == nil || err.Error() != wantMsg {
		t.Fatalf("got err=%v, want %q", err, wantMsg)
	}
	// Verify IsRetryable matches expected transient vs permanent classification.
	if harnest.IsRetryable(err) != wantRetryable {
		t.Fatalf("IsRetryable(%v) = %v, want %v", err, harnest.IsRetryable(err), wantRetryable)
	}
}

// mustBind invokes BindFolderUnit and fails the test immediately on error.
func mustBind(t *testing.T, reg *harnest.Registry, agentID, kind, name, doc string, def any) {
	t.Helper()
	// Fail immediately when a valid native folder unit fails binding.
	if err := reg.BindFolderUnit(agentID, kind, name, doc, def); err != nil {
		t.Fatalf("BindFolderUnit(%s, %s): %v", kind, name, err)
	}
}

// assertInProcessDispatch verifies StartInProcess builds valid IR and executes tools and hooks in-memory without TCP listeners.
func assertInProcessDispatch(t *testing.T, reg *harnest.Registry, root *harnest.Agent) {
	t.Helper()
	handler, manifest, cleanup, err := reg.StartInProcess(context.Background(), root, nil)
	// Require clean in-process startup for all native folder unit kinds.
	if err != nil {
		t.Fatalf("StartInProcess: %v", err)
	}
	defer func() { _ = cleanup(context.Background()) }()

	assertFolderUnitsManifest(t, manifest)
	res := invokeInProcessTool(t, handler, "echo", map[string]any{"msg": "native"})
	// Require deferred task side effect from echoTool execution.
	if res.Effects == nil || len(res.Effects.DeferTasks) != 1 || res.Effects.DeferTasks[0].Task != "audit_task" {
		t.Fatalf("expected deferred task audit_task, got %+v", res.Effects)
	}
	hookRes := invokeInProcessTool(t, handler, "typed_hook", map[string]any{"msg": "hook-msg"})
	outMap, _ := hookRes.Output.(map[string]any)
	// Confirm typed NewHook handler decodes input structs and returns output cleanly.
	if outMap["hooked"] != "hook-msg" {
		t.Fatalf("unexpected typed_hook output: %+v", hookRes.Output)
	}
	cronTaskRes := invokeInProcessTool(t, handler, "half_hour_audit", map[string]any{"msg": "scheduled"})
	cronMap, _ := cronTaskRes.Output.(map[string]any)
	// Confirm NewCronTask routes execution through its target Task unit.
	if cronMap["audited"] != "scheduled" {
		t.Fatalf("unexpected NewCronTask routed output: %+v", cronTaskRes.Output)
	}
}

// assertFolderUnitsManifest checks that tools, client tools, tasks, crons, and hooks lowered into manifest.IR.
func assertFolderUnitsManifest(t *testing.T, manifest *harnest.AppManifest) {
	t.Helper()
	rootSpec := manifest.IR.Agents["inproc_demo"]
	// Verify both server and client folder tools attached to root agent and clientTool option lowered.
	if len(rootSpec.Tools) != 2 || manifest.IR.Tools["pick_msg"].Options == nil || !manifest.IR.Tools["pick_msg"].Options.ClientTool {
		t.Fatalf("expected echo and client pick_msg attached to root agent, got %+v tools=%+v", rootSpec, manifest.IR.Tools)
	}
	// Verify NewCron and NewCronTask both lowered into IR.Crons.
	if len(manifest.IR.Crons) != 2 || manifest.IR.Crons["half_hour_audit"].Task == nil {
		t.Fatalf("expected 2 crons including task-targeted half_hour_audit, got %+v", manifest.IR.Crons)
	}
	// Verify NewHook and NewHookFunc both lowered into IR.Hooks.
	if len(manifest.IR.Hooks) != 2 {
		t.Fatalf("expected typed_hook and priv_hook in IR hooks, got %+v", manifest.IR.Hooks)
	}
}

// invokeInProcessTool posts one /tool/execute request against handler and returns the decoded BridgeToolCallResult.
func invokeInProcessTool(t *testing.T, handler http.Handler, name string, input map[string]any) harnest.BridgeToolCallResult {
	t.Helper()
	body, _ := json.Marshal(harnest.BridgeToolExecuteRequest{
		InvocationID: "inv-1",
		CallID:       "call-" + name,
		Name:         name,
		Input:        input,
	})
	req := httptest.NewRequest(http.MethodPost, "http://inproc/tool/execute", bytes.NewReader(body))
	rec := httptest.NewRecorder()
	handler.ServeHTTP(rec, req)
	// Require HTTP 200 from in-process bridge handler.
	if rec.Code != http.StatusOK {
		t.Fatalf("expected 200 for %s, got %d: %s", name, rec.Code, rec.Body.String())
	}
	var res harnest.BridgeToolCallResult
	// Fail on JSON decode errors or unit execution errors.
	if err := json.Unmarshal(rec.Body.Bytes(), &res); err != nil || res.IsErr {
		t.Fatalf("unexpected %s result: %+v err=%v", name, res, err)
	}
	return res
}

// TestFolderSandboxAndMCPBindings verifies DockerSandbox (`sandbox/*.go`) and NewMCP (`mcp/*.go`) bind and attach to root IR.
func TestFolderSandboxAndMCPBindings(t *testing.T) {
	reg := harnest.NewRegistry()
	sbx := harnest.DockerSandbox("python:3.13-alpine").Language("python").NetworkNone().TimeoutSeconds(20).MaxOutputBytes(65536)
	// Confirm folder sandbox binding populates Name and attaches to Registry.
	if err := reg.BindFolderUnit("", "sandbox", "py_calc", "", sbx); err != nil {
		t.Fatalf("BindFolderUnit sandbox failed: %v", err)
	}
	mcpSrv := harnest.NewMCP(harnest.MCPConfig{URL: "https://mcp.example.com/mcp"})
	// Confirm folder MCP binding populates Name and attaches to Registry.
	if err := reg.BindFolderUnit("", "mcp", "knowledge", "", mcpSrv); err != nil {
		t.Fatalf("BindFolderUnit mcp failed: %v", err)
	}
	root := harnest.NewAgent(harnest.AgentConfig{Name: "sbx_demo"})
	_, manifest, cleanup, err := reg.StartInProcess(context.Background(), root, nil)
	// Require clean manifest lowering with attached sandbox and MCP server.
	if err != nil {
		t.Fatalf("StartInProcess failed: %v", err)
	}
	defer func() { _ = cleanup(context.Background()) }()
	agentSpec := manifest.IR.Agents["sbx_demo"]
	if len(agentSpec.Sandboxes) != 1 || agentSpec.Sandboxes[0] != "py_calc" || manifest.IR.Sandboxes["py_calc"].Provider != "docker" {
		t.Fatalf("expected py_calc sandbox attached to agent, got agent=%+v sandboxes=%+v", agentSpec, manifest.IR.Sandboxes)
	}
	if len(agentSpec.MCP) != 1 || agentSpec.MCP[0] != "knowledge" || manifest.IR.MCPServers["knowledge"].Transport != "streamable_http" {
		t.Fatalf("expected knowledge MCP attached to agent, got agent=%+v mcp=%+v", agentSpec, manifest.IR.MCPServers)
	}
}
