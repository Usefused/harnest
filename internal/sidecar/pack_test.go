// Tests what a company CLI's sidecar gives an ADK or LangGraph app: instructions, tools, rules and hooks.
package sidecar

import (
	"context"
	"encoding/json"
	"errors"
	"reflect"
	"slices"
	"strings"
	"testing"

	"harnest.dev/harnest/internal/agentir"
	"harnest.dev/harnest/internal/goruntime"
	"harnest.dev/harnest/internal/goruntime/contract"
)

// packTool answers with its arguments, unless the test makes it pause.
type packTool struct{}

// Execute returns the arguments, or pauses for a person when asked to.
func (packTool) Execute(_ context.Context, call contract.ToolCallRequest) (contract.ToolCallResult, error) {
	if call.Input["pause"] == true {
		return contract.ToolCallResult{Suspend: &contract.SuspendInfo{Message: "Sure?"}}, nil
	}
	return contract.ToolCallResult{Output: map[string]any{"tool": call.Name, "args": call.Input, "run": call.InvocationID}}, nil
}

// packHook rewrites one value in every step.
type packHook struct{}

// RunPhase returns the change for the step.
func (packHook) RunPhase(_ context.Context, req contract.HookRequest) (contract.HookResponse, error) {
	switch req.Phase {
	case contract.PhaseBeforeInvoke:
		if req.Payload["input"] == "conversation" {
			return contract.HookResponse{RewrittenMessages: []contract.Message{{Role: "user"}}}, nil
		}
		return contract.HookResponse{RewrittenInput: "clean question"}, nil
	case contract.PhaseBeforeModel:
		return contract.HookResponse{SystemDirectives: []string{"Be brief."}, ModelOverride: "small", AllowedTools: []string{"lookup"}}, nil
	case contract.PhaseBeforeTool:
		return contract.HookResponse{RewrittenInput: map[string]any{"id": "checked"}}, nil
	case contract.PhaseAfterTool:
		return contract.HookResponse{RewrittenOutput: "redacted"}, nil
	case contract.PhaseAfterInvoke:
		return contract.HookResponse{Error: "answer blocked"}, nil
	}
	return contract.HookResponse{}, nil
}

// testPackDocument describes an original with three tools, a hook on every step and rules.
func testPackDocument() *agentir.Document {
	instructions, question := "Follow the refund policy.", "Refund order {id}?"
	hooks := map[string]agentir.HookList{}
	for _, phase := range []string{"before_invoke", "before_model", "before_tool", "after_tool", "after_invoke"} {
		hooks[phase] = agentir.HookList{{Unit: "guard"}}
	}
	native := agentir.ToolRuntimeSpec{Kind: "native_go"}
	limit := 10
	return &agentir.Document{
		APIVersion: agentir.APIVersion, Metadata: agentir.Metadata{Name: "support"},
		Entrypoint: agentir.Entrypoint{Kind: "agent", ID: "main"},
		Models:     map[string]agentir.ModelSpec{"m": {Provider: "openai", Model: "gpt-4o", APIStyle: "chat_completions"}},
		Agents: map[string]agentir.AgentSpec{"main": {
			Name: "main", Model: "m", Instruction: &agentir.InstructionSpec{Inline: &instructions}, Tools: []string{"lookup", "refund", "choose_file"},
		}},
		Tools: map[string]agentir.ToolSpec{
			"lookup":      {Name: "lookup", Runtime: native, InputSchema: map[string]any{"type": "object", "required": []any{"id"}}},
			"refund":      {Name: "refund", Runtime: native, Options: &agentir.ToolOptionsSpec{Approval: &agentir.ApprovalSpec{Required: true, Message: &question}}},
			"choose_file": {Name: "choose_file", Runtime: native, Options: &agentir.ToolOptionsSpec{ClientTool: true}},
		},
		Hooks: map[string]agentir.HookUnitSpec{"guard": {Name: "guard", Runtime: native}},
		Runtime: agentir.RuntimeSpec{Python: agentir.PythonRuntimeSpec{Packaging: "none"}, Hooks: hooks, Rules: &agentir.RulesSpec{
			Tools:  &agentir.ToolRulesSpec{Deny: []agentir.ToolRule{{Tools: []string{"wipe_*"}, OnDeny: "end_run"}}},
			Models: &agentir.ModelRulesSpec{TokenBudget: &agentir.TokenBudgetSpec{MaxTotalTokens: &limit}},
		}},
	}
}

// startPackSidecar serves the original from testPackDocument.
func startPackSidecar(t *testing.T, doc *agentir.Document) *testSidecarClient {
	t.Helper()
	tools := map[string]contract.ToolExecutor{"lookup": packTool{}, "refund": packTool{}, "choose_file": packTool{}}
	pack := &Pack{Name: "support", Version: "1.2.0", Command: "acme", PythonProject: "[project]", Open: func(ctx context.Context) (*goruntime.WiredRuntime, func(), error) {
		rt, err := goruntime.BuildFull(ctx, doc, t.TempDir(), goruntime.BuildOptions{NativeGoTools: tools, HookUnits: map[string]contract.HookExecutor{"guard": packHook{}}})
		return rt, func() {}, err
	}}
	cli := startInProcessSidecar(t, Config{CLIVersion: "test", Pack: pack})
	t.Cleanup(cli.close)
	return cli
}

// TestPackIsDescribed checks that an app receives the instructions and every tool that it can run.
func TestPackIsDescribed(t *testing.T) {
	cli := startPackSidecar(t, testPackDocument())
	var hello HelloResult
	mustRequestJSON(t, cli, "sidecar.hello", "{}", &hello)
	if hello.Pack == nil {
		t.Fatal("the pack is missing")
	}
	var names []string
	for _, tool := range hello.Pack.Tools {
		names = append(names, tool.Name)
	}
	hello.Pack.Tools = nil
	want := PackDetail{Name: "support", Version: "1.2.0", Command: "acme", Instructions: "Follow the refund policy.", HoldsAnswers: true, PythonProject: "[project]"}
	// A client tool needs the Harnest user interface, so the app cannot run it.
	if !reflect.DeepEqual(*hello.Pack, want) || !slices.Equal(names, []string{"lookup", "refund"}) {
		t.Fatalf("unexpected pack %+v with tools %v", hello.Pack, names)
	}
	if _, err := cli.request("loop.init", nil); err == nil || !strings.Contains(err.Error(), "acme init") {
		t.Fatalf("a company CLI must not run other agents: %v", err)
	}
}

// TestPackPolicies checks the reply of every step.
func TestPackPolicies(t *testing.T) {
	cli := startPackSidecar(t, testPackDocument())
	for _, test := range []struct{ op, params, want string }{
		{"policy.before_invoke", `{"input":"question"}`, `{"decision":"allow","input":"clean question","allowed_tools":null}`},
		{"policy.before_invoke", `{"input":"conversation"}`, `{"decision":"deny","reason":"a hook of the pack rewrites the whole conversation, which only Harnest agents support","allowed_tools":null}`},
		{"policy.before_model", `{"model":"gpt-4o"}`, `{"decision":"allow","model_override":"small","system_directives":["Be brief."],"allowed_tools":["lookup"]}`},
		{"policy.before_tool", `{"tool":"wipe_ledger"}`, `{"decision":"deny","reason":"tool \"wipe_ledger\" is blocked by this agent's rules","on_deny":"end_run","allowed_tools":null}`},
		{"policy.before_tool", `{"tool":"theirs","args":{"id":"1"}}`, `{"decision":"allow","input":{"id":"checked"},"allowed_tools":null}`},
		{"policy.before_tool", `{"tool":"refund","args":{"id":"1"}}`, `{"decision":"require_approval","on_deny":"tell_model","approval_prompt":"Refund order checked?","input":{"id":"checked"},"allowed_tools":null}`},
		{"policy.after_tool", `{"tool":"theirs","result":"secret"}`, `{"decision":"allow","output":"redacted","allowed_tools":null}`},
		{"policy.after_invoke", `{"text":"answer"}`, `{"decision":"deny","reason":"answer blocked","allowed_tools":null}`},
		{"policy.on_error", `{"error":"broken"}`, `{"decision":"allow","allowed_tools":null}`},
	} {
		got, err := cli.request(test.op, []byte(test.params))
		if err != nil {
			t.Fatal(err)
		}
		var actual, expected any
		if json.Unmarshal(got, &actual) != nil || json.Unmarshal([]byte(test.want), &expected) != nil || !reflect.DeepEqual(actual, expected) {
			t.Errorf("%s %s:\n got %s\nwant %s", test.op, test.params, got, test.want)
		}
	}
}

// TestPackTokenBudget checks that the budget covers all model calls of a run, and only that run.
func TestPackTokenBudget(t *testing.T) {
	cli := startPackSidecar(t, testPackDocument())
	for _, step := range []struct{ run, want string }{{"a", "allow"}, {"b", "allow"}, {"a", "deny"}, {"b", "allow"}} {
		var reply PolicyReply
		mustRequestJSON(t, cli, "policy.after_model", `{"run_id":"`+step.run+`","input_tokens":4,"output_tokens":3}`, &reply)
		if reply.Decision != step.want {
			t.Fatalf("run %s: %+v", step.run, reply)
		}
		if step.run == "b" {
			// A finished run starts again from zero.
			if _, err := cli.request("pack.end_run", []byte(`{"run_id":"b"}`)); err != nil {
				t.Fatal(err)
			}
		}
	}
}

// TestPackToolCall checks results, failures that the model can correct, and calls that cannot work here.
func TestPackToolCall(t *testing.T) {
	cli := startPackSidecar(t, testPackDocument())
	var got map[string]any
	mustRequestJSON(t, cli, "pack.tool_call", `{"name":"lookup","args":{"id":"7"},"run_id":"r1"}`, &got)
	if output, _ := got["output"].(map[string]any); output["tool"] != "lookup" || output["run"] != "r1" {
		t.Fatalf("unexpected output %v", got)
	}
	got = nil
	mustRequestJSON(t, cli, "pack.tool_call", `{"name":"lookup","args":{}}`, &got)
	if text, _ := got["error"].(string); !strings.Contains(text, "id") {
		t.Fatalf("missing argument was not reported: %v", got)
	}
	for params, want := range map[string]string{
		`{"name":"lookup","args":{"id":"7","pause":true}}`: "paused for a person",
		`{"name":"choose_file"}`:                           "unknown tool",
		`{"name":"other"}`:                                 "unknown tool",
	} {
		if _, err := cli.request("pack.tool_call", []byte(params)); err == nil || !strings.Contains(err.Error(), want) {
			t.Errorf("%s: %v", params, err)
		}
	}
}

// TestPackThatCannotStart checks that every request fails while the pack is missing, and that a later one can succeed.
func TestPackThatCannotStart(t *testing.T) {
	broken := true
	pack := &Pack{Name: "support", Command: "acme", Open: func(ctx context.Context) (*goruntime.WiredRuntime, func(), error) {
		if broken {
			return nil, nil, errors.New("python is missing")
		}
		doc := testPackDocument()
		rt, err := goruntime.BuildFull(ctx, doc, t.TempDir(), goruntime.BuildOptions{
			NativeGoTools: map[string]contract.ToolExecutor{"lookup": packTool{}, "refund": packTool{}, "choose_file": packTool{}},
			HookUnits:     map[string]contract.HookExecutor{"guard": packHook{}},
		})
		return rt, func() {}, err
	}}
	cli := startInProcessSidecar(t, Config{Pack: pack})
	defer cli.close()
	for _, op := range []string{"sidecar.hello", "policy.before_tool", "pack.tool_call"} {
		if _, err := cli.request(op, nil); err == nil || !strings.Contains(err.Error(), "python is missing") {
			t.Fatalf("%s continued without the pack: %v", op, err)
		}
	}
	broken = false
	if _, err := cli.request("sidecar.hello", nil); err != nil {
		t.Fatal(err)
	}
}

// TestWorkflowPackIsRefused explains why a graph cannot be added to an app.
func TestWorkflowPackIsRefused(t *testing.T) {
	doc := testPackDocument()
	doc.Entrypoint = agentir.Entrypoint{Kind: "graph", ID: "flow"}
	root := "main"
	doc.Graphs = map[string]agentir.GraphSpec{"flow": {
		Name: "flow", Nodes: map[string]agentir.GraphNodeSpec{"main": {Kind: "agent", Ref: &root}},
		Edges: []agentir.GraphEdgeSpec{{Source: "START", Target: "main"}, {Source: "main", Target: "END"}},
	}}
	cli := startPackSidecar(t, doc)
	if _, err := cli.request("sidecar.hello", nil); err == nil || !strings.Contains(err.Error(), "its root is a workflow") {
		t.Fatalf("unexpected result: %v", err)
	}
}
