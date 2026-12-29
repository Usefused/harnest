// Unit tests verifying sub-second timeout ceiling, stdin EOF cancellation,
// resumption reason preservation, scoped credentials, skill/MCP helpers, and inline reverse ops.
package unit_test

import (
	"bufio"
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"strings"
	"testing"
	"time"

	"github.com/usefused/harnest/sdk/go/internal/unit"
)

// TestTimeoutSubSecondCeiling verifies positive sub-second Timeout durations ceil to 1s instead of 0s.
func TestTimeoutSubSecondCeiling(t *testing.T) {
	cases := []struct {
		name  string
		limit time.Duration
		want  float64
	}{
		{name: "250ms ceils to 1s", limit: 250 * time.Millisecond, want: 1},
		{name: "499ms ceils to 1s", limit: 499 * time.Millisecond, want: 1},
		{name: "1s stays 1s", limit: time.Second, want: 1},
		{name: "1200ms ceils to 2s", limit: 1200 * time.Millisecond, want: 2},
		{name: "2s stays 2s", limit: 2 * time.Second, want: 2},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			def := unit.Tool(func(_ *unit.Ctx, _ struct{}) (any, error) { return nil, nil }).
				Description("timeout check").
				Timeout(tc.limit)
			var out bytes.Buffer
			in := `{"v":1,"id":"d-t","op":"describe"}` + "\n"
			// Serve describe over in-memory buffers so timeout serialization is isolated.
			if err := unit.Serve(strings.NewReader(in), &out, nil, unit.Named("t", def)); err != nil {
				t.Fatalf("Serve failed: %v", err)
			}
			opts := decodeDescribeOptions(t, out.Bytes())
			assertOptionEqual(t, opts["t"], "timeout_seconds", tc.want)
		})
	}
}

// TestStdinEOFCancelsInFlightHostCalls verifies closing stdin unblocks waiting reverse calls with kind "cancelled".
func TestStdinEOFCancelsInFlightHostCalls(t *testing.T) {
	started := make(chan struct{})
	def := unit.Tool(func(ctx *unit.Ctx, _ struct{}) (any, error) {
		close(started)
		var out any
		err := ctx.CallTool("slow_tool", nil, &out)
		var hostErr *unit.HostError
		// Return the structured error kind so the test verifies exact cancellation semantics.
		if errors.As(err, &hostErr) {
			return map[string]any{"kind": hostErr.Kind, "message": hostErr.Message}, nil
		}
		return nil, fmt.Errorf("expected HostError, got %v", err)
	}).Description("waits on reverse call")

	inR, inW := io.Pipe()
	outR, outW := io.Pipe()
	errCh := make(chan error, 1)
	go func() {
		errCh <- unit.Serve(inR, outW, nil, unit.Named("waiter", def))
		_ = outW.Close()
	}()
	reqLine := `{"v":1,"id":"eof-1","op":"invoke","unit":"waiter","input":{},"ctx":{"invocation_id":"i","call_id":"c"}}` + "\n"
	go func() { _, _ = inW.Write([]byte(reqLine)) }()

	reader := bufio.NewReader(outR)
	// Wait until the worker emits the reverse call frame, then close stdin without replying.
	firstLine, err := reader.ReadBytes('\n')
	if err != nil {
		t.Fatalf("read call frame: %v", err)
	}
	if !strings.Contains(string(firstLine), `"call"`) {
		t.Fatalf("expected reverse call frame, got %s", firstLine)
	}
	<-started
	_ = inW.Close()

	finalLine, err := reader.ReadBytes('\n')
	if err != nil {
		t.Fatalf("read final response after EOF: %v", err)
	}
	if serveErr := <-errCh; serveErr != nil {
		t.Fatalf("Serve failed: %v", serveErr)
	}
	var env struct {
		Done map[string]any `json:"done"`
	}
	if err := json.Unmarshal(bytes.TrimSpace(finalLine), &env); err != nil {
		t.Fatalf("decode final response: %v", err)
	}
	if env.Done["kind"] != "cancelled" {
		t.Fatalf("expected cancelled kind after EOF, got %#v", env.Done)
	}
}

// TestResumptionReasonPreserved verifies decision.reason flows into OnResume handlers.
func TestResumptionReasonPreserved(t *testing.T) {
	def := unit.Tool(func(_ *unit.Ctx, _ struct{}) (any, error) {
		return nil, nil
	}).Description("resumable tool").OnResume(func(_ *unit.Ctx, r unit.Resumption) (any, error) {
		return map[string]any{"approved": r.Approved, "reason": r.Reason}, nil
	})
	var out bytes.Buffer
	req := `{"v":1,"id":"res-1","op":"resume","unit":"resumable","state":{"ok":true},"decision":{"approved":false,"reason":"budget exceeded"},"ctx":{"invocation_id":"i","call_id":"c"}}` + "\n"
	// Execute a single resume frame directly over Serve.
	if err := unit.Serve(strings.NewReader(req), &out, nil, unit.Named("resumable", def)); err != nil {
		t.Fatalf("Serve failed: %v", err)
	}
	var env struct {
		Done map[string]any `json:"done"`
	}
	if err := json.Unmarshal(bytes.TrimSpace(out.Bytes()), &env); err != nil {
		t.Fatalf("decode resume response: %v", err)
	}
	if env.Done["approved"] != false || env.Done["reason"] != "budget exceeded" {
		t.Fatalf("unexpected resumption payload: %#v", env.Done)
	}
}

// TestExtendedReverseOpsAlignment verifies scoped credentials, skill list/resource, MCP read/prompt, TaskDefer, and RequestApprovalLive.
func TestExtendedReverseOpsAlignment(t *testing.T) {
	seenOps := map[string]map[string]any{}
	def := unit.Tool(func(ctx *unit.Ctx, _ struct{}) (any, error) {
		return runAlignmentReverseOps(ctx)
	}).Description("exercise alignment reverse ops")

	inR, inW := io.Pipe()
	outR, outW := io.Pipe()
	errCh := make(chan error, 1)
	go func() {
		errCh <- unit.Serve(inR, outW, nil, unit.Named("align", def))
		_ = outW.Close()
	}()
	reqLine := `{"v":1,"id":"al-1","op":"invoke","unit":"align","input":{},"ctx":{"invocation_id":"i","call_id":"c"}}` + "\n"
	go func() { _, _ = inW.Write([]byte(reqLine)) }()

	done := pumpAlignmentHost(t, outR, inW, errCh, seenOps)
	assertAlignmentResults(t, done, seenOps)
}

// assertAlignmentResults validates done payloads and credential.get scope forwarding.
func assertAlignmentResults(t *testing.T, done map[string]any, seenOps map[string]map[string]any) {
	t.Helper()
	assertAlignmentDone(t, done)
	assertAlignmentCredScopes(t, seenOps)
}

// assertAlignmentDone checks task deferral, inline approval, and skill resource outputs.
func assertAlignmentDone(t *testing.T, done map[string]any) {
	t.Helper()
	if done["task_id"] != "t-9" || done["approved"] != true || done["approval_reason"] != "lgtm" {
		t.Fatalf("unexpected done payload: %#v", done)
	}
	if done["resource_str"] != "plain text" || done["resource_obj"] != "wrapped text" {
		t.Fatalf("unexpected skill resource decode results: %#v", done)
	}
}

// assertAlignmentCredScopes checks scoped credential.get sends cleaned scopes while Resolve omits them.
func assertAlignmentCredScopes(t *testing.T, seenOps map[string]map[string]any) {
	t.Helper()
	scopes, ok := seenOps["credential.get:scoped"]["scopes"].([]any)
	if !ok || len(scopes) != 2 || scopes[0] != "read" || scopes[1] != "write" {
		t.Fatalf("expected cleaned scopes on credential.get, got %#v", seenOps["credential.get:scoped"])
	}
	if _, hasScopes := seenOps["credential.get:plain"]["scopes"]; hasScopes {
		t.Fatalf("expected plain Resolve to omit scopes, got %#v", seenOps["credential.get:plain"])
	}
}

// runAlignmentReverseOps invokes each newly added reverse-op helper in sequence.
func runAlignmentReverseOps(ctx *unit.Ctx) (any, error) {
	resStr, resObj, err := runSkillAndMCPChecks(ctx)
	if err != nil {
		return nil, err
	}
	if err := runCredChecks(ctx); err != nil {
		return nil, err
	}
	taskID, err := ctx.TaskDefer(context.Background(), "notify", map[string]any{"id": 1}, "priority", 250)
	if err != nil {
		return nil, err
	}
	decision, err := ctx.RequestApprovalLive(context.Background(), "Proceed?", map[string]any{"x": 1}, map[string]any{"s": 2})
	if err != nil {
		return nil, err
	}
	return map[string]any{
		"resource_str":    resStr,
		"resource_obj":    resObj,
		"task_id":         taskID,
		"approved":        decision.Approved,
		"approval_reason": decision.Reason,
	}, nil
}

// runCredChecks verifies plain and scoped credential resolution helpers.
func runCredChecks(ctx *unit.Ctx) error {
	if _, err := ctx.Credentials().Resolve(context.Background(), "plain"); err != nil {
		return err
	}
	scopedCred, err := ctx.Credentials().ResolveWithScopes(context.Background(), "oauth", []string{" read ", "", "write"})
	if err != nil || scopedCred.Reveal() != "tok-scoped" {
		return fmt.Errorf("ResolveWithScopes failed: %v", err)
	}
	return nil
}

// runSkillAndMCPChecks exercises Skills.List, LoadResource, MCP.ReadResource, and MCP.GetPrompt.
func runSkillAndMCPChecks(ctx *unit.Ctx) (string, string, error) {
	skills, err := ctx.Skills().List()
	if err != nil || len(skills) != 1 || skills[0].ID != "triage" {
		return "", "", fmt.Errorf("Skills.List failed: %+v %v", skills, err)
	}
	resStr, err := ctx.Skills().LoadResource("triage", "README.md")
	if err != nil {
		return "", "", err
	}
	resObj, err := ctx.Skills().LoadResource("triage", "wrapped.md")
	if err != nil {
		return "", "", err
	}
	if _, err := ctx.MCP("docs").ReadResource("doc://1"); err != nil {
		return "", "", err
	}
	if _, err := ctx.MCP("docs").GetPrompt("summarize", nil); err != nil {
		return "", "", err
	}
	return resStr, resObj, nil
}

// pumpAlignmentHost records reverse call args and replies with deterministic fixtures.
func pumpAlignmentHost(t *testing.T, outR *io.PipeReader, inW *io.PipeWriter, errCh <-chan error, seen map[string]map[string]any) map[string]any {
	t.Helper()
	reader := bufio.NewReader(outR)
	for {
		line, err := reader.ReadBytes('\n')
		if err != nil {
			t.Fatalf("read frame: %v", err)
		}
		var frame map[string]any
		if err := json.Unmarshal(line, &frame); err != nil {
			t.Fatalf("decode frame: %v", err)
		}
		if callMap, ok := frame["call"].(map[string]any); ok {
			op := callMap["op"].(string)
			args := callMap["args"].(map[string]any)
			key := alignmentCallKey(op, args)
			seen[key] = args
			reply, _ := json.Marshal(map[string]any{
				"v": 1, "id": frame["id"],
				"reply": map[string]any{"seq": callMap["seq"], "ok": alignmentReply(op, args)},
			})
			_, _ = inW.Write(append(reply, '\n'))
			continue
		}
		_ = inW.Close()
		if serveErr := <-errCh; serveErr != nil {
			t.Fatalf("Serve failed: %v", serveErr)
		}
		if frame["failed"] != nil {
			t.Fatalf("unit failed: %#v", frame["failed"])
		}
		return frame["done"].(map[string]any)
	}
}

// alignmentCallKey distinguishes plain vs scoped credential.get calls in the recorded map.
func alignmentCallKey(op string, args map[string]any) string {
	// Key credential.get calls separately so assertions can inspect both payloads.
	if op == "credential.get" {
		if args["name"] == "plain" {
			return "credential.get:plain"
		}
		return "credential.get:scoped"
	}
	return op
}

// alignmentReply returns deterministic host payloads for alignment reverse-op tests.
func alignmentReply(op string, args map[string]any) any {
	switch op {
	case "credential.get":
		if args["name"] == "plain" {
			return map[string]any{"name": "plain", "value": "tok-plain"}
		}
		return map[string]any{"name": "oauth", "value": "tok-scoped"}
	case "skill.list":
		return []map[string]any{{"id": "triage", "name": "triage", "description": "d"}}
	case "skill.load_resource":
		if args["path"] == "README.md" {
			return "plain text"
		}
		return map[string]any{"content": "wrapped text"}
	case "mcp.read_resource":
		return map[string]any{"uri": args["uri"], "contents": []any{}}
	case "mcp.get_prompt":
		return map[string]any{"messages": []any{}}
	case "task.defer":
		return map[string]any{"task_id": "t-9"}
	case "approval.request":
		return map[string]any{"approved": true, "reason": "lgtm"}
	default:
		return map[string]any{"ok": true}
	}
}
