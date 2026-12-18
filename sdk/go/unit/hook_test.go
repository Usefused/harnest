// Tests for private host-invoked hook units in the Go unit SDK.
package unit

import (
	"bufio"
	"bytes"
	"encoding/json"
	"io"
	"strings"
	"testing"
	"time"
)

type hookInput struct {
	SessionID string `json:"session_id" desc:"Active session id"`
	Step      int    `json:"step,omitempty"`
}

// TestHookDeclarationAndOptions verifies KindHook metadata, schemas, and option validation.
func TestHookDeclarationAndOptions(t *testing.T) {
	if KindHook != "hook" {
		t.Fatalf("KindHook = %q, want %q", KindHook, "hook")
	}
	typedHook := Hook(func(_ *Ctx, in hookInput) (any, error) {
		return map[string]any{"session": in.SessionID}, nil
	}).Description("Inspect session before prompt").Timeout(15 * time.Second).Durable()
	item, problems := describeUnit(Named("before_prompt", typedHook))
	if len(problems) != 0 || item.Kind != KindHook || item.Resumable {
		t.Fatalf("descriptor = %+v, problems = %v", item, problems)
	}
	assertHookOptions(t, item.Options)
	assertAlternateHookBuilders(t)
}

// assertHookOptions confirms hooks expose only timeout_seconds and durable, never queue or approval keys.
func assertHookOptions(t *testing.T, opts map[string]any) {
	t.Helper()
	if opts["timeout_seconds"] != 15 || opts["durable"] != true {
		t.Fatalf("hook options = %v", opts)
	}
	for _, forbidden := range []string{"queue", "max_retries", "schedule", "approval"} {
		if _, exists := opts[forbidden]; exists {
			t.Fatalf("hook options unexpectedly included %q: %v", forbidden, opts)
		}
	}
}

// assertAlternateHookBuilders checks dynamic map hooks, zero-input HookFunc, and invalid declarations.
func assertAlternateHookBuilders(t *testing.T) {
	t.Helper()
	mapHook := Hook(func(_ *Ctx, in map[string]any) (any, error) { return in, nil })
	if _, problems := describeUnit(Named("dyn", mapHook).WithDoc("Dynamic hook")); len(problems) != 0 {
		t.Fatalf("map hook problems: %v", problems)
	}
	noArgHook := HookFunc(func(_ *Ctx) (any, error) { return "ok", nil })
	if _, problems := describeUnit(Named("ping", noArgHook).WithDoc("Ping hook")); len(problems) != 0 {
		t.Fatalf("HookFunc problems: %v", problems)
	}
	badInput := Hook(func(_ *Ctx, _ string) (any, error) { return nil, nil })
	if len(badInput.problems) != 1 {
		t.Fatalf("expected non-object input problem, got %v", badInput.problems)
	}
	badOpts := HookFunc(func(_ *Ctx) (any, error) { return nil, nil }).
		Approval("no").Queue("q").MaxRetries(2).OnResume(func(*Ctx, Resumption) (any, error) { return nil, nil })
	if len(badOpts.problems) != 4 {
		t.Fatalf("expected 4 invalid-option problems on hook, got %v", badOpts.problems)
	}
}

// TestHookInvokeOverProtocol exercises describe and invoke with Ctx identity, logs, and host calls.
func TestHookInvokeOverProtocol(t *testing.T) {
	var logs bytes.Buffer
	d := newHookTestDispatcher(&logs)
	described := d.handle([]byte(`{"v":1,"id":"d-1","op":"describe"}`))
	if described.Describe == nil || len(described.Describe.Units) != 1 || described.Describe.Units[0].Kind != KindHook {
		t.Fatalf("unexpected describe response: %+v", described)
	}

	final := runHookHostExchange(t, d)
	done, ok := final["done"].(map[string]any)
	if !ok {
		t.Fatalf("expected done response, got %v", final)
	}
	assertHookResultFields(t, done, logs.String())
}

// newHookTestDispatcher builds a dispatcher with one hook that logs and calls back into host tools.
func newHookTestDispatcher(logs *bytes.Buffer) *dispatcher {
	return newDispatcher([]Registration{
		Named("before_prompt", Hook(func(ctx *Ctx, in hookInput) (any, error) {
			ctx.Log("info", "checking "+in.SessionID)
			var echoed map[string]any
			if err := ctx.CallTool("lookup", map[string]any{"id": in.SessionID}, &echoed); err != nil {
				return nil, err
			}
			return map[string]any{
				"invocation_id": ctx.InvocationID(),
				"call_id":       ctx.CallID(),
				"principal":     ctx.Principal(),
				"looked_up":     echoed["status"],
			}, nil
		})).WithDoc("Private hook"),
	}, logs)
}

// runHookHostExchange drives serve over pipes so host replies arrive after the hook emits its call.
func runHookHostExchange(t *testing.T, d *dispatcher) map[string]any {
	t.Helper()
	inReader, inWriter := io.Pipe()
	outReader, outWriter := io.Pipe()
	serveErr := make(chan error, 1)
	go func() {
		err := serve(d, inReader, outWriter)
		_ = outWriter.Close()
		serveErr <- err
	}()

	req := `{"v":1,"id":"h-1","op":"invoke","unit":"before_prompt","input":{"session_id":"s-9"},"ctx":{"invocation_id":"inv-1","call_id":"call-1","principal":"alice","deadline_ms":5000}}` + "\n"
	if _, err := io.WriteString(inWriter, req); err != nil {
		t.Fatal(err)
	}
	scanner := bufio.NewScanner(outReader)
	if !scanner.Scan() {
		t.Fatal("expected host call message from hook")
	}
	if _, err := io.WriteString(inWriter, `{"v":1,"id":"h-1","reply":{"seq":1,"ok":{"status":"active"}}}`+"\n"); err != nil {
		t.Fatal(err)
	}
	if !scanner.Scan() {
		t.Fatal("expected final done response from hook")
	}
	var final map[string]any
	if err := json.Unmarshal(scanner.Bytes(), &final); err != nil {
		t.Fatalf("invalid final JSON: %v", err)
	}
	_ = inWriter.Close()
	if err := <-serveErr; err != nil {
		t.Fatalf("serve failed: %v", err)
	}
	return final
}

// assertHookResultFields checks every Ctx field and log entry captured during hook execution.
func assertHookResultFields(t *testing.T, done map[string]any, logText string) {
	t.Helper()
	want := map[string]string{
		"invocation_id": "inv-1",
		"call_id":       "call-1",
		"principal":     "alice",
		"looked_up":     "active",
	}
	for key, expected := range want {
		if done[key] != expected {
			t.Fatalf("done[%q] = %v, want %q", key, done[key], expected)
		}
	}
	if !strings.Contains(logText, "checking s-9") {
		t.Fatalf("expected hook log line, got %q", logText)
	}
}
