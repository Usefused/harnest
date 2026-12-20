// Tests native Go folder unit builders, Ctx aliases, legacy unit promotion, and zero-TCP StartInProcess.
package harnest_test

import (
	"bytes"
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"testing"

	"github.com/usefused/harnest/sdk/go/harnest"
	"github.com/usefused/harnest/sdk/go/unit"
)

type folderEchoIn struct {
	Msg string `json:"msg"`
}

// TestFolderUnitsAndInProcessServer verifies NewTool/NewTask/NewCron/NewHook, legacy unit promotion, and StartInProcess.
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
	}).Durable()
	auditTask := harnest.NewTask(func(_ *harnest.Ctx, in folderEchoIn) (any, error) {
		return map[string]string{"audited": in.Msg}, nil
	}).Queue("audit").MaxRetries(2)
	tickCron := harnest.NewCron("0 * * * *", func(_ *harnest.Ctx) (any, error) {
		return "tick", nil
	})
	privHook := harnest.NewHookFunc(func(_ *harnest.Ctx) (any, error) {
		return map[string]bool{"ok": true}, nil
	})
	legacyTool := unit.Tool(func(_ *unit.Ctx, in folderEchoIn) (any, error) {
		return "legacy:" + in.Msg, nil
	}).Approval("Approve legacy?")

	mustBind(t, reg, "", "tool", "echo", "Echoes a message.", echoTool)
	mustBind(t, reg, "", "task", "audit_task", "Audits a message.", auditTask)
	mustBind(t, reg, "", "cron", "hourly_tick", "Ticks hourly.", tickCron)
	mustBind(t, reg, "", "hook", "priv_hook", "Private hook.", privHook)
	mustBind(t, reg, "", "tool", "legacy_echo", "Legacy unit tool.", legacyTool)

	assertInProcessDispatch(t, reg, root)
}

// mustBind invokes BindFolderUnit and fails the test immediately on error.
func mustBind(t *testing.T, reg *harnest.Registry, agentID, kind, name, doc string, def any) {
	t.Helper()
	if err := reg.BindFolderUnit(agentID, kind, name, doc, def); err != nil {
		t.Fatalf("BindFolderUnit(%s, %s): %v", kind, name, err)
	}
}

// assertInProcessDispatch verifies StartInProcess builds valid IR and executes tools in-memory without TCP listeners.
func assertInProcessDispatch(t *testing.T, reg *harnest.Registry, root *harnest.Agent) {
	t.Helper()
	handler, manifest, cleanup, err := reg.StartInProcess(context.Background(), root, nil)
	if err != nil {
		t.Fatalf("StartInProcess: %v", err)
	}
	defer func() { _ = cleanup(context.Background()) }()

	rootSpec := manifest.IR.Agents["inproc_demo"]
	if len(rootSpec.Tools) != 2 || manifest.IR.Tools["legacy_echo"].Options == nil {
		t.Fatalf("expected folder tools attached to root agent, got %+v tools=%+v", rootSpec, manifest.IR.Tools)
	}
	if _, ok := manifest.IR.Hooks["priv_hook"]; !ok {
		t.Fatalf("expected priv_hook in IR hooks, got %+v", manifest.IR.Hooks)
	}

	body, _ := json.Marshal(harnest.BridgeToolExecuteRequest{
		InvocationID: "inv-1",
		CallID:       "call-1",
		Name:         "echo",
		Input:        map[string]any{"msg": "native"},
	})
	req := httptest.NewRequest(http.MethodPost, "http://inproc/tool/execute", bytes.NewReader(body))
	rec := httptest.NewRecorder()
	handler.ServeHTTP(rec, req)
	if rec.Code != http.StatusOK {
		t.Fatalf("expected 200, got %d: %s", rec.Code, rec.Body.String())
	}
	var res harnest.BridgeToolCallResult
	if err := json.Unmarshal(rec.Body.Bytes(), &res); err != nil || res.IsErr {
		t.Fatalf("unexpected tool result: %+v err=%v", res, err)
	}
	if res.Effects == nil || len(res.Effects.DeferTasks) != 1 || res.Effects.DeferTasks[0].Task != "audit_task" {
		t.Fatalf("expected deferred task audit_task, got %+v", res.Effects)
	}
}
