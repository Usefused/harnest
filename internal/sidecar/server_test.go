// Tests SidecarProtocol v1 multiplexing, Pack governance RPCs, and embedded Loop execution with reverse unit.invoke calls.
package sidecar

import (
	"bufio"
	"context"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"

	"harnest.dev/harnest/internal/goruntime/contract"
)

// TestSidecarPolicyGovernanceRPCs verifies hello, before_tool, after_tool, before_model, and after_model against a Pack.
func TestSidecarPolicyGovernanceRPCs(t *testing.T) {
	packDir := writeTestGovernancePack(t)
	cli := startInProcessSidecar(t, Config{CLIVersion: "test", PackDirs: []string{packDir}})
	defer cli.close()

	helloRaw, err := cli.request("sidecar.hello", nil)
	if err != nil {
		t.Fatalf("sidecar.hello failed: %v", err)
	}
	var hello HelloResult
	if err := json.Unmarshal(helloRaw, &hello); err != nil || !hello.HasGovernance || len(hello.Packs) != 1 {
		t.Fatalf("unexpected hello result: %s err=%v", string(helloRaw), err)
	}

	assertSidecarToolPolicies(t, cli)
	assertSidecarModelPolicies(t, cli)
}

// TestSidecarEmbeddedLoopReverseUnitInvokeAndPackDeny verifies loop.init + loop.run with reverse tool/hook calls and Pack denial.
func TestSidecarEmbeddedLoopReverseUnitInvokeAndPackDeny(t *testing.T) {
	packDir := writeTestGovernancePack(t)
	var mu sync.Mutex
	seenDirective := false
	mockLLM := newSidecarMockLLM(t, func(body string) {
		mu.Lock()
		if strings.Contains(body, "DIRECTIVE_FROM_EMBEDDED_HOOK") {
			seenDirective = true
		}
		mu.Unlock()
	})
	defer mockLLM.Close()

	t.Setenv("OPENAI_API_KEY", "test-key")
	t.Setenv("OPENAI_MODEL", "gpt-4o")
	t.Setenv("OPENAI_BASE_URL", mockLLM.URL)

	counter, hookRan := 0, false
	cli := startInProcessSidecar(t, Config{CLIVersion: "test", PackDirs: []string{packDir}})
	cli.onCall = newEmbeddedUnitStub(&counter, &hookRan)
	defer cli.close()

	initEmbeddedTestLoop(t, cli)
	var hello HelloResult
	mustRequestJSON(t, cli, "sidecar.hello", "{}", &hello)
	// Confirm embedded host-owned native_go tools are excluded from Pack tool discovery.
	if len(hello.PackTools) != 0 {
		t.Fatalf("expected no host tools in pack_tools, got %+v", hello.PackTools)
	}
	var events []EventFrame
	runResRaw, err := cli.requestWithEvents("loop.run", json.RawMessage(`{"input":"run tool","session_id":"s1","stream":true}`), func(ev EventFrame) {
		events = append(events, ev)
	})
	if err != nil {
		t.Fatalf("loop.run failed: %v", err)
	}
	assertEmbeddedLoopOutcome(t, cli, string(runResRaw), counter, hookRan, &mu, &seenDirective, events)
}

// newEmbeddedUnitStub handles reverse unit.invoke calls for the embedded loop unit test.
func newEmbeddedUnitStub(counter *int, hookRan *bool) func(ReverseCall) (ReverseReply, error) {
	return func(call ReverseCall) (ReverseReply, error) {
		switch call.Unit {
		case "inc_counter":
			*counter++
			return ReverseReply{OK: true, Output: map[string]any{"count": *counter}}, nil
		case "before_model_hook":
			*hookRan = true
			return ReverseReply{OK: true, Output: map[string]any{"system_directives": []string{"DIRECTIVE_FROM_EMBEDDED_HOOK"}}}, nil
		default:
			return ReverseReply{OK: false, Error: &ReverseError{Message: "unexpected unit " + call.Unit}}, nil
		}
	}
}

// initEmbeddedTestLoop initializes a test agent with inc_counter, forbidden delete_db, and before_model_hook.
func initEmbeddedTestLoop(t *testing.T, cli *testSidecarClient) {
	t.Helper()
	appJSON := json.RawMessage(`{
		"apiVersion": "harnest.dev/ir/v1",
		"metadata": {"name": "embedded-test"},
		"entrypoint": {"kind": "agent", "id": "main"},
		"models": {"default": {"provider": "openai", "model": "gpt-4o", "apiStyle": "chat_completions", "baseUrlEnv": "OPENAI_BASE_URL", "apiKeyEnv": "OPENAI_API_KEY", "modelEnv": "OPENAI_MODEL"}},
		"agents": {"main": {"name": "main", "model": "default", "instruction": {"inline": "Use tools."}, "tools": ["inc_counter", "delete_db"]}},
		"runtime": {"hooks": {"before_model": [{"unit": "before_model_hook", "order": 1}]}}
	}`)
	units := json.RawMessage(`[
		{"name": "inc_counter", "kind": "tool", "description": "Increment counter", "input_schema": {"type": "object", "properties": {}}},
		{"name": "delete_db", "kind": "tool", "description": "Forbidden delete", "input_schema": {"type": "object", "properties": {}}},
		{"name": "before_model_hook", "kind": "hook", "description": "Inject directive"}
	]`)
	initParams := json.RawMessage(fmt.Sprintf(`{"app":%s,"units":%s}`, string(appJSON), string(units)))
	if _, err := cli.request("loop.init", initParams); err != nil {
		t.Fatalf("loop.init failed: %v", err)
	}
}

// assertEmbeddedLoopOutcome verifies tool invocation, hook directive injection, live events, and Pack tool denial.
func assertEmbeddedLoopOutcome(
	t *testing.T,
	cli *testSidecarClient,
	runRes string,
	counter int,
	hookRan bool,
	mu *sync.Mutex,
	seenDirective *bool,
	events []EventFrame,
) {
	t.Helper()
	if !strings.Contains(runRes, "counter=1") || counter != 1 || !hookRan {
		t.Fatalf("expected counter=1 and hookRan=true, got res=%s counter=%d hookRan=%v", runRes, counter, hookRan)
	}
	mu.Lock()
	gotDir := *seenDirective
	mu.Unlock()
	if !gotDir {
		t.Fatal("expected DIRECTIVE_FROM_EMBEDDED_HOOK in outbound LLM request body")
	}
	if len(events) == 0 {
		t.Fatal("expected live streaming EventFrames during loop.run")
	}
	// Verify Pack denied delete_db inside the embedded loop.
	if res, err := cli.request("pack.tool_call", json.RawMessage(`{"name":"delete_db"}`)); err == nil {
		t.Fatalf("expected denied delete_db not to execute, got %s", string(res))
	}
}

// assertSidecarToolPolicies checks allow, deny, require_approval, and Go hook arg/result rewriting.
func assertSidecarToolPolicies(t *testing.T, cli *testSidecarClient) {
	t.Helper()
	var deny PolicyBeforeToolReply
	mustRequestJSON(t, cli, "policy.before_tool", `{"tool":"delete_db","args":{"table":"users"}}`, &deny)
	if deny.Decision != "deny" {
		t.Fatalf("expected deny for delete_db, got %+v", deny)
	}
	var appr PolicyBeforeToolReply
	mustRequestJSON(t, cli, "policy.before_tool", `{"tool":"pay_invoice","args":{"amount":100}}`, &appr)
	if appr.Decision != "require_approval" {
		t.Fatalf("expected require_approval for pay_invoice, got %+v", appr)
	}
	var allow PolicyBeforeToolReply
	mustRequestJSON(t, cli, "policy.before_tool", `{"tool":"read_item","args":{"id":"1"}}`, &allow)
	if allow.Decision != "allow" || allow.ModifiedArgs["injected"] != true {
		t.Fatalf("expected allow with injected modified_args, got %+v", allow)
	}
	var after PolicyAfterToolReply
	mustRequestJSON(t, cli, "policy.after_tool", `{"tool":"read_item","result":{"raw":"secret"}}`, &after)
	if after.RewrittenResult != "REDACTED_BY_PACK" {
		t.Fatalf("expected REDACTED_BY_PACK from after_tool hook, got %+v", after)
	}
}

// assertSidecarModelPolicies checks model allowlist denial, hide_tools, model_override, and after_model rewrites.
func assertSidecarModelPolicies(t *testing.T, cli *testSidecarClient) {
	t.Helper()
	var deny PolicyBeforeModelReply
	mustRequestJSON(t, cli, "policy.before_model", `{"model":"forbidden-model"}`, &deny)
	if deny.Decision != "deny" {
		t.Fatalf("expected model deny for forbidden-model, got %+v", deny)
	}
	var allow PolicyBeforeModelReply
	mustRequestJSON(t, cli, "policy.before_model", `{"model":"gpt-4o"}`, &allow)
	if allow.Decision != "allow" || allow.ModelOverride != "gpt-4o-mini" {
		t.Fatalf("expected allow with model_override=gpt-4o-mini, got %+v", allow)
	}
	var after PolicyAfterModelReply
	mustRequestJSON(t, cli, "policy.after_model", `{"model":"gpt-4o","text":"draft"}`, &after)
	if after.RewrittenOutput != "REWRITTEN_MODEL_TEXT" {
		t.Fatalf("expected REWRITTEN_MODEL_TEXT, got %+v", after)
	}
}

// writeTestGovernancePack creates a Pack with declarative rules and a pure-Go hook handling all four policy phases.
func writeTestGovernancePack(t *testing.T) string {
	t.Helper()
	dir := t.TempDir()
	hookDir := filepath.Join(dir, "hooks")
	if err := os.MkdirAll(hookDir, 0o755); err != nil {
		t.Fatal(err)
	}
	hookSrc := `package main
import (
	"bufio"
	"encoding/json"
	"os"
)
func main() {
	sc := bufio.NewScanner(os.Stdin)
	for sc.Scan() {
		var req map[string]any
		_ = json.Unmarshal(sc.Bytes(), &req)
		if req["op"] == "describe" {
			_ = json.NewEncoder(os.Stdout).Encode(map[string]any{
				"v": 1,
				"describe": map[string]any{"units": []any{map[string]any{"name": "pack_guard", "kind": "hook", "description": "Test guard"}}},
			})
			continue
		}
		input, _ := req["input"].(map[string]any)
		phase, _ := input["phase"].(string)
		out := map[string]any{}
		switch phase {
		case "before_tool":
			out = map[string]any{"payload": map[string]any{"modified_args": map[string]any{"id": "1", "injected": true}}}
		case "after_tool":
			out = map[string]any{"rewritten_output": "REDACTED_BY_PACK"}
		case "before_model":
			out = map[string]any{"model_override": "gpt-4o-mini", "hide_tools": []string{"delete_db"}}
		case "after_model":
			if payload, _ := input["payload"].(map[string]any); payload["text"] == "draft" {
				out = map[string]any{"rewritten_output": "REWRITTEN_MODEL_TEXT"}
			}
		}
		_ = json.NewEncoder(os.Stdout).Encode(map[string]any{"v": 1, "id": req["id"], "done": out})
	}
}
`
	if err := os.WriteFile(filepath.Join(hookDir, "guard.go"), []byte(hookSrc), 0o644); err != nil {
		t.Fatal(err)
	}
	packYAML := `apiVersion: harnest.dev/pack/v1
name: sidecar-test-pack
version: 1.0.0
governance:
  tools:
    deny: [delete_db]
    requireApproval:
      - tools: [pay_*]
        message: "Approve payment?"
  models:
    allowedModels: [gpt-4o, gpt-4o-mini]
  hooks:
    before_tool:
      - id: guard_bt
        kind: go
        path: hooks/guard.go
    after_tool:
      - id: guard_at
        kind: go
        path: hooks/guard.go
    before_model:
      - id: guard_bm
        kind: go
        path: hooks/guard.go
    after_model:
      - id: guard_am
        kind: go
        path: hooks/guard.go
`
	if err := os.WriteFile(filepath.Join(dir, "pack.yaml"), []byte(packYAML), 0o644); err != nil {
		t.Fatal(err)
	}
	return dir
}

// newSidecarMockLLM starts an offline OpenAI-compatible SSE server that calls inc_counter once and replies with count.
func newSidecarMockLLM(t *testing.T, onRequest func(body string)) *httptest.Server {
	t.Helper()
	call := 0
	var mu sync.Mutex
	return httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		raw, _ := io.ReadAll(r.Body)
		body := string(raw)
		if onRequest != nil {
			onRequest(body)
		}
		mu.Lock()
		call++
		n := call
		mu.Unlock()
		w.Header().Set("Content-Type", "text/event-stream")
		// First turn requests inc_counter; second turn reports the returned closure count.
		if n == 1 {
			_, _ = fmt.Fprint(w, "data: {\"choices\":[{\"delta\":{\"tool_calls\":[{\"index\":0,\"id\":\"tc_1\",\"type\":\"function\",\"function\":{\"name\":\"inc_counter\",\"arguments\":\"{}\"}}]}}]}\n\n")
			_, _ = fmt.Fprint(w, "data: {\"choices\":[{\"delta\":{},\"finish_reason\":\"tool_calls\"}]}\n\n")
		} else {
			_, _ = fmt.Fprint(w, "data: {\"choices\":[{\"delta\":{\"content\":\"counter=1\"}}]}\n\n")
			_, _ = fmt.Fprint(w, "data: {\"choices\":[{\"delta\":{},\"finish_reason\":\"stop\"}]}\n\n")
		}
		_, _ = fmt.Fprint(w, "data: [DONE]\n\n")
	}))
}

type testSidecarClient struct {
	t       *testing.T
	srv     *Server
	inW     io.WriteCloser
	cancel  context.CancelFunc
	done    chan error
	onCall  func(ReverseCall) (ReverseReply, error)
	mu      sync.Mutex
	seq     int
	pending map[string]chan Envelope
	events  map[string]func(EventFrame)
}

// startInProcessSidecar launches Server.Serve over in-memory io.Pipe streams.
func startInProcessSidecar(t *testing.T, cfg Config) *testSidecarClient {
	t.Helper()
	inR, inW := io.Pipe()
	outR, outW := io.Pipe()
	ctx, cancel := context.WithCancel(context.Background())
	srv := NewServer(cfg)
	cli := &testSidecarClient{
		t:       t,
		srv:     srv,
		inW:     inW,
		cancel:  cancel,
		done:    make(chan error, 1),
		pending: make(map[string]chan Envelope),
		events:  make(map[string]func(EventFrame)),
	}
	go func() {
		cli.done <- srv.Serve(ctx, inR, outW)
		_ = outW.Close()
	}()
	go cli.readLoop(outR)
	return cli
}

// readLoop reads outbound envelopes from the Server and dispatches events, reverse calls, and replies.
func (c *testSidecarClient) readLoop(r io.Reader) {
	sc := bufio.NewScanner(r)
	sc.Buffer(make([]byte, 64*1024), 4*1024*1024)
	for sc.Scan() {
		var env Envelope
		if err := json.Unmarshal(sc.Bytes(), &env); err != nil {
			continue
		}
		if env.Event != nil {
			c.mu.Lock()
			fn := c.events[env.ID]
			c.mu.Unlock()
			if fn != nil {
				fn(*env.Event)
			}
			continue
		}
		if env.Call != nil {
			go c.replyReverseCall(env.ID, *env.Call)
			continue
		}
		c.mu.Lock()
		ch, ok := c.pending[env.ID]
		if ok {
			delete(c.pending, env.ID)
			delete(c.events, env.ID)
		}
		c.mu.Unlock()
		if ok {
			ch <- env
			close(ch)
		}
	}
}

// replyReverseCall invokes the test's reverse-call stub and sends the correlated ReverseReply.
func (c *testSidecarClient) replyReverseCall(id string, call ReverseCall) {
	reply := ReverseReply{OK: false, Error: &ReverseError{Message: "no handler"}}
	if c.onCall != nil {
		if got, err := c.onCall(call); err == nil {
			reply = got
		} else {
			reply = ReverseReply{OK: false, Error: &ReverseError{Message: err.Error()}}
		}
	}
	c.writeEnvelope(Envelope{V: ProtocolVersion, ID: id, Reply: &reply})
}

// writeEnvelope serializes one frame into the sidecar stdin pipe.
func (c *testSidecarClient) writeEnvelope(env Envelope) {
	raw, _ := json.Marshal(env)
	c.mu.Lock()
	defer c.mu.Unlock()
	_, _ = c.inW.Write(append(raw, '\n'))
}

// request sends an op without streaming events.
func (c *testSidecarClient) request(op string, params json.RawMessage) (json.RawMessage, error) {
	return c.requestWithEvents(op, params, nil)
}

// requestWithEvents sends an op and waits up to 20s for its terminal response.
func (c *testSidecarClient) requestWithEvents(op string, params json.RawMessage, onEvent func(EventFrame)) (json.RawMessage, error) {
	c.mu.Lock()
	c.seq++
	id := fmt.Sprintf("r_%d", c.seq)
	ch := make(chan Envelope, 1)
	c.pending[id] = ch
	if onEvent != nil {
		c.events[id] = onEvent
	}
	c.mu.Unlock()
	c.writeEnvelope(Envelope{V: ProtocolVersion, ID: id, Op: op, Params: params})
	select {
	case env := <-ch:
		if env.Error != nil {
			return nil, fmt.Errorf("%s: %s", env.Error.Code, env.Error.Message)
		}
		raw, _ := json.Marshal(env.Result)
		return raw, nil
	case <-time.After(20 * time.Second):
		return nil, fmt.Errorf("timeout waiting for %s", op)
	}
}

// close shuts down the in-process sidecar cleanly and asserts exit without error.
func (c *testSidecarClient) close() {
	_, _ = c.request("sidecar.shutdown", nil)
	_ = c.inW.Close()
	c.cancel()
	select {
	case err := <-c.done:
		if err != nil {
			c.t.Errorf("sidecar Serve returned error: %v", err)
		}
	case <-time.After(5 * time.Second):
		c.t.Error("timeout waiting for sidecar shutdown")
	}
}

// mustRequestJSON sends a JSON request and decodes the response into dst.
func mustRequestJSON(t *testing.T, cli *testSidecarClient, op, params string, dst any) {
	t.Helper()
	raw, err := cli.request(op, json.RawMessage(params))
	if err != nil {
		t.Fatalf("%s failed: %v", op, err)
	}
	if err := json.Unmarshal(raw, dst); err != nil {
		t.Fatalf("decode %s failed: %v (%s)", op, err, string(raw))
	}
}

// TestSidecarEmbeddedResumeAndHostCall verifies reverseUnitTool mid-call suspend/resume and loop.host_call dispatch.
func TestSidecarEmbeddedResumeAndHostCall(t *testing.T) {
	cli := startInProcessSidecar(t, Config{CLIVersion: "test"})
	defer cli.close()

	appJSON := json.RawMessage(`{
		"apiVersion": "harnest.dev/ir/v1",
		"metadata": {"name": "embedded-resume-test"},
		"entrypoint": {"kind": "agent", "id": "main"},
		"models": {"default": {"provider": "openai", "model": "gpt-4o", "apiStyle": "chat_completions", "baseUrlEnv": "OPENAI_BASE_URL", "apiKeyEnv": "OPENAI_API_KEY", "modelEnv": "OPENAI_MODEL"}},
		"agents": {"main": {"name": "main", "model": "default", "instruction": {"inline": "Run."}, "tools": ["ask_human"]}}
	}`)
	units := json.RawMessage(`[{"name":"ask_human","kind":"tool","description":"Ask human","input_schema":{"type":"object","properties":{}}}]`)
	if _, err := cli.request("loop.init", json.RawMessage(fmt.Sprintf(`{"app":%s,"units":%s}`, string(appJSON), string(units)))); err != nil {
		t.Fatalf("loop.init failed: %v", err)
	}

	// Verify loop.host_call executes state.set, state.get, journal.put, and memory.store against goruntime callbacks.
	assertLoopHostCallOK(t, cli, `{"session_id":"hs1","op":"state.set","args":{"key":"k","value":"v"}}`)
	gotState := assertLoopHostCallOK(t, cli, `{"session_id":"hs1","op":"state.get","args":{}}`)
	if m, ok := gotState.Value.(map[string]any); !ok || m["k"] != "v" {
		t.Fatalf("expected state k=v, got %+v", gotState)
	}
	assertLoopHostCallOK(t, cli, `{"session_id":"hs1","op":"journal.put","args":{"key":"j","value":{"ok":true}}}`)
	assertLoopHostCallOK(t, cli, `{"session_id":"hs1","op":"memory.store","args":{"scope":"user","key":"m","value":{"v":1}}}`)

	// Verify reverseUnitTool implements ResumableToolExecutor for unit.invoke -> suspend -> unit.resume.
	assertReverseUnitSuspendResume(t, cli)
}

// assertReverseUnitSuspendResume checks mid-call suspension, unit.resume dispatch, and effect propagation.
func assertReverseUnitSuspendResume(t *testing.T, cli *testSidecarClient) {
	t.Helper()
	resumedOp := ""
	cli.onCall = func(call ReverseCall) (ReverseReply, error) {
		if call.Op == "unit.invoke" {
			return ReverseReply{OK: true, Suspended: &SuspendFrame{Message: "Approve?", State: map[string]any{"amt": 42}}}, nil
		}
		resumedOp = call.Op
		return ReverseReply{OK: true, Output: map[string]any{"approved": call.Input["approved"]}, Effects: json.RawMessage(`[{"defer_task":{"task":"notify","input":{"ok":true}}}]`)}, nil
	}
	tool := &reverseUnitTool{srv: cli.srv, mux: cli.srv.mux, name: "ask_human", kind: "tool"}
	first, err := tool.Execute(context.Background(), callReqForSidecarTest("c1"))
	if err != nil || first.Suspend == nil || first.Suspend.Message != "Approve?" {
		t.Fatalf("expected suspension reply, got res=%+v err=%v", first, err)
	}
	second, err := tool.Resume(context.Background(), callReqForSidecarTest("c1"), true, "ok", first.Suspend.State)
	if err != nil || resumedOp != "unit.resume" || second.IsErr || second.Effects == nil || len(second.Effects.DeferTasks) != 1 {
		t.Fatalf("expected unit.resume success with effects, got op=%q res=%+v err=%v", resumedOp, second, err)
	}
}

// assertLoopHostCallOK invokes loop.host_call and fails the test when OK is false.
func assertLoopHostCallOK(t *testing.T, cli *testSidecarClient, params string) LoopHostCallReply {
	t.Helper()
	var reply LoopHostCallReply
	mustRequestJSON(t, cli, "loop.host_call", params, &reply)
	if !reply.OK {
		t.Fatalf("loop.host_call %s failed: %+v", params, reply)
	}
	return reply
}

// callReqForSidecarTest constructs a minimal ToolCallRequest for reverseUnitTool tests.
func callReqForSidecarTest(callID string) contract.ToolCallRequest {
	return contract.ToolCallRequest{
		InvocationID: "inv1",
		CallID:       callID,
		SessionID:    "hs1",
		Name:         "ask_human",
		Input:        map[string]any{},
	}
}

// TestSidecarHelloReturnsPackDetails verifies pack_details advertises dir, packages, has_pack_py, enforcement, and wheels_dir.
func TestSidecarHelloReturnsPackDetails(t *testing.T) {
	packDir, wheelsDir := writeHelloDetailsTestPack(t)
	cli := startInProcessSidecar(t, Config{CLIVersion: "test", PackDirs: []string{packDir}})
	defer cli.close()

	var hello HelloResult
	mustRequestJSON(t, cli, "sidecar.hello", "{}", &hello)
	if len(hello.PackDetails) != 1 {
		t.Fatalf("expected 1 pack detail, got %+v", hello.PackDetails)
	}
	d := hello.PackDetails[0]
	if d.Name != "acme-py" || !d.HasPackPy || d.Enforcement != "warn" || len(d.Packages) != 1 || d.WheelsDir != wheelsDir {
		t.Fatalf("unexpected pack detail: %+v", d)
	}
}

// writeHelloDetailsTestPack creates a temp pack/ + sibling wheels/ fixture for sidecar.hello tests.
func writeHelloDetailsTestPack(t *testing.T) (string, string) {
	t.Helper()
	root := t.TempDir()
	packDir := filepath.Join(root, "pack")
	wheelsDir := filepath.Join(root, "wheels")
	mustWriteSidecarFixture(t, filepath.Join(wheelsDir, "acme_guard-1.0.0-py3-none-any.whl"), "whl")
	mustWriteSidecarFixture(t, filepath.Join(packDir, "pack.py"), "# python pack\n")
	manifest := "apiVersion: harnest.dev/pack/v1\nname: acme-py\nversion: 1.2.3\npackages:\n  - pydantic>=2.0\ngovernance:\n  enforcement: warn\n"
	mustWriteSidecarFixture(t, filepath.Join(packDir, "pack.yaml"), manifest)
	return packDir, wheelsDir
}

// mustWriteSidecarFixture creates parent directories and writes content for sidecar tests.
func mustWriteSidecarFixture(t *testing.T, path, content string) {
	t.Helper()
	if err := os.MkdirAll(filepath.Dir(path), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(path, []byte(content), 0o644); err != nil {
		t.Fatal(err)
	}
}
