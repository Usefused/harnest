// Unit tests for client-tool options, permission/timeout metadata, rich Ctx accessors, and extended host ops.
package unit_test

import (
	"bufio"
	"bytes"
	"context"
	"encoding/base64"
	"encoding/json"
	"fmt"
	"io"
	"strings"
	"testing"

	"github.com/usefused/harnest/sdk/go/internal/unit"
)

type pickColorInput struct {
	Prompt string `json:"prompt" desc:"Color picker prompt"`
}

// TestClientToolAndExtendedOptionsDescribe verifies client_tool, permission, private_input, and timeout options in describe.
func TestClientToolAndExtendedOptionsDescribe(t *testing.T) {
	clientDef := unit.WithClientTool[pickColorInput]().
		Description("Pick a color in the browser").
		Permission("ui:pick").
		PrivateInput().
		ClientToolTimeout(90)
	serverDef := unit.Tool(func(_ *unit.Ctx, in pickColorInput) (any, error) {
		return in.Prompt, nil
	}).Description("Server color helper").
		ClientTool().
		Approval("Approve?").
		ApprovalTimeout(120)

	var out bytes.Buffer
	in := `{"v":1,"id":"d-1","op":"describe"}` + "\n"
	// Serve one describe request over in-memory streams.
	if err := unit.Serve(strings.NewReader(in), &out, nil, unit.Named("pick_color", clientDef), unit.Named("color_helper", serverDef)); err != nil {
		t.Fatalf("Serve failed: %v", err)
	}
	optsByName := decodeDescribeOptions(t, out.Bytes())
	assertOptionEqual(t, optsByName["pick_color"], "client_tool", true)
	assertOptionEqual(t, optsByName["pick_color"], "permission", "ui:pick")
	assertOptionEqual(t, optsByName["pick_color"], "private_input", true)
	assertOptionEqual(t, optsByName["pick_color"], "client_tool_timeout_seconds", float64(90))
	assertOptionEqual(t, optsByName["color_helper"], "client_tool", true)
	assertOptionEqual(t, optsByName["color_helper"], "approval_timeout_seconds", float64(120))
}

// TestCredentialRedaction verifies Credential never leaks raw secrets in fmt verbs or JSON output.
func TestCredentialRedaction(t *testing.T) {
	cred := unit.NewCredential("super-secret-token")
	// Verify Reveal returns the underlying secret value intentionally.
	if cred.Reveal() != "super-secret-token" {
		t.Fatalf("Reveal mismatch: got %q", cred.Reveal())
	}
	// Verify String and GoString both emit the redaction placeholder.
	if fmt.Sprintf("%s", cred) != unit.RedactedCredentialValue || fmt.Sprintf("%#v", cred) != unit.RedactedCredentialValue {
		t.Fatalf("expected redacted formatting, got %q / %#v", cred, cred)
	}
	encoded, err := json.Marshal(cred)
	// Verify JSON marshaling emits the quoted redaction placeholder.
	if err != nil || string(encoded) != `"`+unit.RedactedCredentialValue+`"` {
		t.Fatalf("unexpected JSON encoding: %s (err=%v)", encoded, err)
	}
}

// TestRichCtxMetadataAndExtendedHostOps exercises invocation metadata, UI cap, and all extended host ops over Serve.
func TestRichCtxMetadataAndExtendedHostOps(t *testing.T) {
	def := unit.Tool(exerciseRichCtx).Description("Exercise extended unit.Ctx APIs")
	req := map[string]any{
		"v": 1, "id": "inv-1", "op": "invoke", "unit": "rich", "input": map[string]any{},
		"ctx": map[string]any{
			"invocation_id":     "run-42",
			"call_id":           "call-7",
			"session_id":        "sess-9",
			"framework":         "native",
			"agent_name":        "child",
			"parent_agent_name": "root",
			"depth":             1,
			"metadata":          map[string]any{"tier": "pro"},
			"principal":         "alice",
		},
	}
	result := runWithMockHost(t, def, req)
	assertRichCtxResult(t, result)
}

// exerciseRichCtx invokes every extended unit.Ctx accessor and host op against the mock protocol host.
func exerciseRichCtx(ctx *unit.Ctx, _ struct{}) (any, error) {
	// Enforce the 64 KiB cap locally before emitting to the host.
	if err := ctx.EmitUI(context.Background(), map[string]any{"blob": strings.Repeat("a", unit.MaxUIEventBytes)}); err == nil {
		return nil, fmt.Errorf("expected oversized UI event error")
	}
	if err := ctx.EmitUI(context.Background(), map[string]any{"type": "toast", "msg": "ok"}); err != nil {
		return nil, err
	}
	cred, err := ctx.Credentials().Resolve(context.Background(), "api_key")
	if err != nil || cred.Reveal() != "tok-123" || cred.String() != unit.RedactedCredentialValue {
		return nil, fmt.Errorf("credential resolve failed: %v", err)
	}
	if err := exerciseSessionAndStores(ctx); err != nil {
		return nil, err
	}
	return collectCtxMeta(ctx), nil
}

// exerciseSessionAndStores verifies Session, Assets, Journal, Memory, Skills, MCP, ClientTool, and Resource ops.
func exerciseSessionAndStores(ctx *unit.Ctx) error {
	ns := ctx.Session().Namespace("cart")
	if err := exercisePublicSession(ns); err != nil {
		return err
	}
	if err := exerciseServerSession(ns); err != nil {
		return err
	}
	return exerciseAssetsAndResources(ctx)
}

// exercisePublicSession verifies public session Set, Get, Update, and Delete operations.
func exercisePublicSession(ns unit.Session) error {
	if err := ns.Set("item", "book"); err != nil {
		return err
	}
	var item string
	if found, err := ns.Get("item", &item); err != nil || !found || item != "book" {
		return fmt.Errorf("session.get failed: found=%v val=%q err=%v", found, item, err)
	}
	if err := ns.Update(map[string]any{"qty": 2}); err != nil {
		return err
	}
	return ns.Delete("item")
}

// exerciseServerSession verifies server-private session SetServer, GetServer, ServerSnapshot, and DeleteServer.
func exerciseServerSession(ns unit.Session) error {
	if err := ns.SetServer("flag", true); err != nil {
		return err
	}
	var flag bool
	if found, err := ns.GetServer("flag", &flag); err != nil || !found || !flag {
		return fmt.Errorf("session.get_server failed: %v %v %v", found, flag, err)
	}
	if snap, err := ns.ServerSnapshot(); err != nil || snap["flag"] != true {
		return fmt.Errorf("session.server_snapshot failed: %v %v", snap, err)
	}
	return ns.DeleteServer("flag")
}

// exerciseAssetsAndResources checks Assets, Journal, Memory, Skills, MCP, ClientTool, and Resource host calls.
func exerciseAssetsAndResources(ctx *unit.Ctx) error {
	if _, err := ctx.Assets().Put("a.txt", "text/plain", []byte("hi")); err != nil {
		return err
	}
	asset, err := ctx.Assets().Get("a-1")
	if err != nil || string(asset.Data) != "hi" {
		return fmt.Errorf("asset.get failed: %q %v", asset.Data, err)
	}
	if _, err := ctx.Assets().Stat("a-1"); err != nil {
		return err
	}
	if u, err := ctx.Assets().URL("a-1", 60); err != nil || u != "https://example.com/a-1" {
		return fmt.Errorf("asset.url failed: %q %v", u, err)
	}
	if err := ctx.Assets().Delete("a-1"); err != nil {
		return err
	}
	return exerciseAuxOps(ctx)
}

// exerciseAuxOps exercises Journal, Memory, Skills, MCP, RequestClientTool, and Resource calls.
func exerciseAuxOps(ctx *unit.Ctx) error {
	if err := exerciseJournalAndMemory(ctx); err != nil {
		return err
	}
	return exerciseSkillsMCPAndClientTool(ctx)
}

// exerciseJournalAndMemory verifies journal.put/get and memory.store/search round-trips.
func exerciseJournalAndMemory(ctx *unit.Ctx) error {
	if err := ctx.Journal().Put("k", "v"); err != nil {
		return err
	}
	var jv string
	if found, err := ctx.Journal().Get("k", &jv); err != nil || !found || jv != "v" {
		return fmt.Errorf("journal.get failed: %v %q %v", found, jv, err)
	}
	if err := ctx.Memory().Store("user", "pref", "dark"); err != nil {
		return err
	}
	if mem, err := ctx.Memory().Search("user", "p", 5); err != nil || mem["pref"] != "dark" {
		return fmt.Errorf("memory.search failed: %v %v", mem, err)
	}
	return nil
}

// exerciseSkillsMCPAndClientTool verifies skill ops, mcp.call, client_tool.request, and resource.get.
func exerciseSkillsMCPAndClientTool(ctx *unit.Ctx) error {
	if err := exerciseSkillOps(ctx); err != nil {
		return err
	}
	var mcpOut map[string]any
	if err := ctx.MCP("docs").Call("search", map[string]any{"q": "go"}, &mcpOut); err != nil || mcpOut["ok"] != true {
		return fmt.Errorf("mcp.call failed: %v %v", mcpOut, err)
	}
	if ctOut, err := ctx.RequestClientTool(context.Background(), "pick", nil); err != nil || ctOut != "blue" {
		return fmt.Errorf("client_tool.request failed: %v %v", ctOut, err)
	}
	if res, err := ctx.Resource("db"); err != nil || res != "pool" {
		return fmt.Errorf("resource.get failed: %v %v", res, err)
	}
	return nil
}

// exerciseSkillOps verifies skill.load, skill.record_outcome, and skill.propose (including blank-name rejection).
func exerciseSkillOps(ctx *unit.Ctx) error {
	if doc, err := ctx.Skills().Load("triage", "v1"); err != nil || doc.Content != "skill-body" {
		return fmt.Errorf("skill.load failed: %v %v", doc, err)
	}
	if err := ctx.Skills().RecordOutcome(true); err != nil {
		return fmt.Errorf("skill.record_outcome failed: %v", err)
	}
	if accepted, err := ctx.Skills().Propose("triage_flow", "reusable"); err != nil || !accepted {
		return fmt.Errorf("skill.propose failed: accepted=%v err=%v", accepted, err)
	}
	if _, err := ctx.Skills().Propose("   ", "blank"); err == nil {
		return fmt.Errorf("expected blank skill.propose name error")
	}
	return nil
}

// collectCtxMeta copies invocation metadata fields for verification in the test assertion.
func collectCtxMeta(ctx *unit.Ctx) map[string]any {
	meta := ctx.Metadata()
	meta["tier"] = "mutated"
	return map[string]any{
		"invocation_id":     ctx.InvocationID(),
		"call_id":           ctx.CallID(),
		"session_id":        ctx.SessionID(),
		"framework":         ctx.Framework(),
		"agent_name":        ctx.AgentName(),
		"parent_agent_name": ctx.ParentAgentName(),
		"depth":             ctx.Depth(),
		"is_root":           ctx.IsRoot(),
		"idempotency_key":   ctx.IdempotencyKey(),
		"metadata_tier":     ctx.Metadata()["tier"],
		"principal":         ctx.Principal(),
	}
}

// assertRichCtxResult validates invocation metadata and defensive metadata copying.
func assertRichCtxResult(t *testing.T, done map[string]any) {
	t.Helper()
	// Check derived idempotency key and hierarchy metadata.
	if done["idempotency_key"] != "run-42:call-7" || done["parent_agent_name"] != "root" || done["is_root"] != false {
		t.Fatalf("unexpected rich ctx metadata: %#v", done)
	}
	// Verify Metadata() returned a defensive copy rather than exposing internal state.
	if done["metadata_tier"] != "pro" || done["session_id"] != "sess-9" || done["framework"] != "native" {
		t.Fatalf("unexpected metadata/session fields: %#v", done)
	}
}

// runWithMockHost drives unit.Serve over pipes and replies to reverse host ops from a deterministic stub.
func runWithMockHost(t *testing.T, def *unit.Definition, req map[string]any) map[string]any {
	t.Helper()
	inR, inW := io.Pipe()
	outR, outW := io.Pipe()
	errCh := make(chan error, 1)
	go func() {
		errCh <- unit.Serve(inR, outW, nil, unit.Named("rich", def))
		_ = outW.Close()
	}()
	rawReq, _ := json.Marshal(req)
	go func() { _, _ = inW.Write(append(rawReq, '\n')) }()
	return pumpMockHost(t, outR, inW, errCh)
}

// pumpMockHost answers reverse host calls until the unit emits its terminal done or failed frame.
func pumpMockHost(t *testing.T, outR *io.PipeReader, inW *io.PipeWriter, errCh <-chan error) map[string]any {
	t.Helper()
	reader := bufio.NewReader(outR)
	for {
		line, err := reader.ReadBytes('\n')
		if err != nil {
			t.Fatalf("read unit frame: %v", err)
		}
		var frame map[string]any
		if err := json.Unmarshal(line, &frame); err != nil {
			t.Fatalf("decode frame: %v", err)
		}
		if callMap, ok := frame["call"].(map[string]any); ok {
			reply, _ := json.Marshal(map[string]any{
				"v": 1, "id": frame["id"],
				"reply": map[string]any{"seq": callMap["seq"], "ok": mockHostReply(callMap["op"].(string))},
			})
			_, _ = inW.Write(append(reply, '\n'))
			continue
		}
		_ = inW.Close()
		if serveErr := <-errCh; serveErr != nil {
			t.Fatalf("Serve error: %v", serveErr)
		}
		if frame["failed"] != nil {
			t.Fatalf("unit failed: %#v", frame["failed"])
		}
		return frame["done"].(map[string]any)
	}
}

// mockHostReply returns deterministic ok payloads for each extended unit host op.
func mockHostReply(op string) any {
	replies := map[string]any{
		"credential.get":        map[string]any{"name": "api_key", "value": "tok-123"},
		"state.get":             map[string]any{"cart:item": "book"},
		"state.server_get":      map[string]any{"found": true, "value": true},
		"state.server_snapshot": map[string]any{"cart:flag": true},
		"asset.put":             map[string]any{"id": "a-1", "mime_type": "text/plain", "size_bytes": 2},
		"asset.stat":            map[string]any{"id": "a-1", "mime_type": "text/plain", "size_bytes": 2},
		"asset.get":             map[string]any{"id": "a-1", "mime_type": "text/plain", "data_base64": base64.StdEncoding.EncodeToString([]byte("hi"))},
		"asset.url":             map[string]any{"url": "https://example.com/a-1"},
		"journal.get":           map[string]any{"found": true, "value": "v"},
		"memory.search":         map[string]any{"pref": "dark"},
		"skill.load":            map[string]any{"descriptor": map[string]any{"id": "triage", "name": "triage", "description": "d"}, "content": "skill-body"},
		"skill.record_outcome":  map[string]any{"recorded": true},
		"skill.propose":         map[string]any{"accepted": true},
		"mcp.call":              map[string]any{"ok": true},
		"client_tool.request":   "blue",
		"resource.get":          "pool",
	}
	if val, ok := replies[op]; ok {
		return val
	}
	return map[string]any{"ok": true}
}

// decodeDescribeOptions parses a describe NDJSON line and maps unit name to options.
func decodeDescribeOptions(t *testing.T, raw []byte) map[string]map[string]any {
	t.Helper()
	var env struct {
		Describe struct {
			Units []struct {
				Name    string         `json:"name"`
				Options map[string]any `json:"options"`
			} `json:"units"`
		} `json:"describe"`
	}
	if err := json.Unmarshal(bytes.TrimSpace(raw), &env); err != nil {
		t.Fatalf("decode describe: %v", err)
	}
	out := make(map[string]map[string]any, len(env.Describe.Units))
	for _, u := range env.Describe.Units {
		out[u.Name] = u.Options
	}
	return out
}

// assertOptionEqual verifies one expected key/value pair inside a unit descriptor options map.
func assertOptionEqual(t *testing.T, opts map[string]any, key string, want any) {
	t.Helper()
	if opts[key] != want {
		t.Fatalf("option %q = %#v, want %#v", key, opts[key], want)
	}
}
