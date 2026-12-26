// Tests for Harnest Studio HTTP security, UI packs, workspace files, authoring, jobs, preview, and AI builder.
package studio

import (
	"bytes"
	"encoding/json"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"testing"
)

// newTestStudio creates a Server rooted at a temporary workspace containing one Loop project.
func newTestStudio(t *testing.T, packs ...string) (*Server, string) {
	t.Helper()
	ws := t.TempDir()
	proj := filepath.Join(ws, "alpha")
	if err := os.MkdirAll(proj, 0o755); err != nil {
		t.Fatal(err)
	}
	writeTestProjectFile(t, proj, "config.yaml", "apiVersion: harnest.dev/v1alpha1\nkind: Agent\nmetadata:\n  name: alpha\nspec:\n  framework:\n    name: harnest\n")
	writeTestProjectFile(t, proj, "instructions.md", "Be helpful.\n")
	writeTestProjectFile(t, proj, "agent.go", "package agent\n")
	srv, err := New(Config{Workspace: ws, Port: 0, Packs: packs})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = srv.Close() })
	return srv, proj
}

// writeTestProjectFile creates a file relative to dir for Studio test fixtures.
func writeTestProjectFile(t *testing.T, dir, rel, content string) {
	t.Helper()
	full := filepath.Join(dir, filepath.FromSlash(rel))
	if err := os.MkdirAll(filepath.Dir(full), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(full, []byte(content), 0o644); err != nil {
		t.Fatal(err)
	}
}

// doStudioRequest sends a loopback request against srv.Handler() with optional auth header and JSON body.
func doStudioRequest(t *testing.T, srv *Server, method, target, auth string, body any) *httptest.ResponseRecorder {
	t.Helper()
	var reader io.Reader
	if body != nil {
		raw, err := json.Marshal(body)
		if err != nil {
			t.Fatal(err)
		}
		reader = bytes.NewReader(raw)
	}
	req := httptest.NewRequest(method, "http://127.0.0.1:1940"+target, reader)
	req.Host = "127.0.0.1:1940"
	if auth != "" {
		req.Header.Set("Authorization", auth)
	}
	if body != nil {
		req.Header.Set("Content-Type", "application/json")
	}
	rec := httptest.NewRecorder()
	srv.Handler().ServeHTTP(rec, req)
	return rec
}

// TestStudioSecurityAndAuthBootstrap verifies CSP nonce injection, Origin/Host rejection, and bearer-to-cookie auth.
func TestStudioSecurityAndAuthBootstrap(t *testing.T) {
	srv, _ := newTestStudio(t)
	// Index injects the per-launch CSP nonce and serves Playground selects.js cleanly.
	index := doStudioRequest(t, srv, http.MethodGet, "/", "", nil)
	if index.Code != http.StatusOK || !strings.Contains(index.Body.String(), srv.StyleNonce()) {
		t.Fatalf("unexpected index response: code=%d", index.Code)
	}
	sel := doStudioRequest(t, srv, http.MethodGet, "/assets/selects.js", "", nil)
	if sel.Code != http.StatusOK {
		t.Fatalf("expected /assets/selects.js 200, got %d", sel.Code)
	}
	// Missing auth must return 401.
	unauth := doStudioRequest(t, srv, http.MethodGet, "/api/workspace", "", nil)
	if unauth.Code != http.StatusUnauthorized {
		t.Fatalf("expected 401 without token, got %d", unauth.Code)
	}
	// Cross-origin requests must be rejected with 403.
	badOrigin := httptest.NewRequest(http.MethodGet, "http://127.0.0.1:1940/api/workspace", nil)
	badOrigin.Host = "127.0.0.1:1940"
	badOrigin.Header.Set("Origin", "https://evil.example")
	recOrigin := httptest.NewRecorder()
	srv.Handler().ServeHTTP(recOrigin, badOrigin)
	if recOrigin.Code != http.StatusForbidden {
		t.Fatalf("expected 403 for foreign Origin, got %d", recOrigin.Code)
	}
	// Bearer token on /api/workspace sets an HttpOnly session cookie usable for subsequent calls.
	ws := doStudioRequest(t, srv, http.MethodGet, "/api/workspace", "Bearer "+srv.Token(), nil)
	if ws.Code != http.StatusOK || len(ws.Result().Cookies()) == 0 {
		t.Fatalf("expected 200 and session cookie, got code=%d cookies=%v", ws.Code, ws.Result().Cookies())
	}
	cookie := ws.Result().Cookies()[0]
	reqUI := httptest.NewRequest(http.MethodGet, "http://127.0.0.1:1940/api/ui?safe=true", nil)
	reqUI.Host = "127.0.0.1:1940"
	reqUI.AddCookie(cookie)
	recUI := httptest.NewRecorder()
	srv.Handler().ServeHTTP(recUI, reqUI)
	if recUI.Code != http.StatusOK || !strings.Contains(recUI.Body.String(), "fused-studio") {
		t.Fatalf("expected cookie-authenticated /api/ui 200, got code=%d body=%s", recUI.Code, recUI.Body.String())
	}
}

// TestStudioFilesRevisionsAndDiagnostics covers discovery, optimistic locking, traversal blocking, and Go/YAML checks.
func TestStudioFilesRevisionsAndDiagnostics(t *testing.T) {
	srv, _ := newTestStudio(t)
	auth := "Bearer " + srv.Token()
	proj := doStudioRequest(t, srv, http.MethodGet, "/api/project?project=alpha", auth, nil)
	if proj.Code != http.StatusOK || !strings.Contains(proj.Body.String(), `"root":"agent.go"`) {
		t.Fatalf("unexpected /api/project: code=%d body=%s", proj.Code, proj.Body.String())
	}
	fileRec := doStudioRequest(t, srv, http.MethodGet, "/api/file?project=alpha&path=instructions.md", auth, nil)
	var doc map[string]string
	_ = json.Unmarshal(fileRec.Body.Bytes(), &doc)
	// Wrong revision must return 409 conflict.
	conflict := doStudioRequest(t, srv, http.MethodPut, "/api/files", auth, map[string]any{
		"project": "alpha", "files": []map[string]string{{"path": "instructions.md", "text": "x", "revision": "bad"}},
	})
	if conflict.Code != http.StatusConflict {
		t.Fatalf("expected 409 conflict, got %d", conflict.Code)
	}
	// Correct revision persists cleanly.
	saved := doStudioRequest(t, srv, http.MethodPut, "/api/files", auth, map[string]any{
		"project": "alpha", "files": []map[string]string{{"path": "instructions.md", "text": "Updated.\n", "revision": doc["revision"]}},
	})
	if saved.Code != http.StatusOK {
		t.Fatalf("expected 200 save, got %d %s", saved.Code, saved.Body.String())
	}
	// Traversal paths must be refused.
	escape := doStudioRequest(t, srv, http.MethodGet, "/api/file?project=alpha&path=../secret", auth, nil)
	if escape.Code != http.StatusBadRequest {
		t.Fatalf("expected 400 on traversal, got %d", escape.Code)
	}
	// Go syntax errors must be reported as diagnostics.
	diag := doStudioRequest(t, srv, http.MethodPost, "/api/diagnostics", auth, map[string]string{
		"path": "agent.go", "text": "package agent\nfunc broken( {",
	})
	if diag.Code != http.StatusOK || !strings.Contains(diag.Body.String(), `"severity":"error"`) {
		t.Fatalf("expected Go syntax diagnostic, got %d %s", diag.Code, diag.Body.String())
	}
}

// TestSDKParityStudioInit ensures the command behind the Studio preview preserves every SDK.
func TestSDKParityStudioInit(t *testing.T) {
	for _, lang := range []string{"go", "python", "ts"} {
		args, _, _, err := buildInitArgs(t.TempDir(), "", "sample", lang, "minimal")
		// Falling back to a declarative project loses the chosen SDK root.
		if err != nil || !strings.HasSuffix(strings.Join(args, " "), " --lang "+lang+" --minimal") {
			t.Fatalf("init %s: %v %v", lang, args, err)
		}
	}
}

// TestSDKParityStudioRoots checks Studio ownership against each compiler entry module.
func TestSDKParityStudioRoots(t *testing.T) {
	for _, root := range []string{"agent.go", "agent.py", "agent.ts", "agent.js", "agent.mjs", "agent.mts"} {
		srv, dir := newTestStudio(t)
		// Keep exactly one project root without discarding the seeded source.
		if root != "agent.go" {
			if err := os.Rename(filepath.Join(dir, "agent.go"), filepath.Join(dir, root)); err != nil {
				t.Fatal(err)
			}
		}
		child := "subagents/child/" + root
		writeTestProjectFile(t, dir, child, "")
		rec := doStudioRequest(t, srv, "GET", "/api/project?project=alpha", "Bearer "+srv.Token(), nil)
		var info struct {
			Root      string
			Ownership struct{ Agents []struct{ ID string } }
		}
		// An unrecognized file would fall back to config.yaml, obscuring ownership.
		if rec.Code != 200 || json.Unmarshal(rec.Body.Bytes(), &info) != nil || info.Root != root {
			t.Fatalf("%s: %d %s", root, rec.Code, rec.Body.String())
		}
		// A helper must not be treated as the entry point of an additional child.
		if len(info.Ownership.Agents) != 2 || info.Ownership.Agents[1].ID != child {
			t.Fatalf("%s: %s", root, rec.Body.String())
		}
	}
}

// TestStudioComponentsDeleteRestoreAndMCP exercises Loop scaffolding, trash/restore, and HTTP MCP YAML planning.
func TestStudioComponentsDeleteRestoreAndMCP(t *testing.T) {
	srv, proj := newTestStudio(t)
	auth := "Bearer " + srv.Token()
	created := doStudioRequest(t, srv, http.MethodPost, "/api/component", auth, map[string]any{
		"project": "alpha", "kind": "tool", "name": "lookup_order", "options": map[string]any{"lang": "py"},
	})
	if created.Code != http.StatusOK || !strings.Contains(created.Body.String(), "tools/lookup_order.py") {
		t.Fatalf("component create failed: %d %s", created.Code, created.Body.String())
	}
	preview := doStudioRequest(t, srv, http.MethodPost, "/api/capabilities/delete-preview", auth, map[string]any{
		"project": "alpha", "path": "tools/lookup_order.py",
	})
	var prev map[string]any
	_ = json.Unmarshal(preview.Body.Bytes(), &prev)
	del := doStudioRequest(t, srv, http.MethodPost, "/api/capabilities/delete", auth, map[string]any{
		"project": "alpha", "path": "tools/lookup_order.py", "revision": prev["revision"],
	})
	var delResp map[string]any
	_ = json.Unmarshal(del.Body.Bytes(), &delResp)
	restored := doStudioRequest(t, srv, http.MethodPost, "/api/capabilities/restore", auth, map[string]any{
		"project": "alpha", "identity": delResp["identity"],
	})
	if restored.Code != http.StatusOK {
		t.Fatalf("restore failed: %d %s", restored.Code, restored.Body.String())
	}
	plan := doStudioRequest(t, srv, http.MethodPost, "/api/mcp/plan", auth, map[string]any{
		"project": "alpha", "resource": "billing", "owner": "agent.go", "kind": "http", "url": "https://mcp.example/billing", "bearer": "tok",
	})
	var planResp map[string]any
	_ = json.Unmarshal(plan.Body.Bytes(), &planResp)
	apply := doStudioRequest(t, srv, http.MethodPost, "/api/mcp/apply", auth, map[string]any{"review": planResp["mcp_review"]})
	if apply.Code != http.StatusOK {
		t.Fatalf("mcp apply failed: %d %s", apply.Code, apply.Body.String())
	}
	data, err := os.ReadFile(filepath.Join(proj, "mcp", "billing.yaml"))
	if err != nil || !strings.Contains(string(data), "BILLING_MCP_TOKEN") {
		t.Fatalf("expected mcp/billing.yaml with env ref, err=%v data=%s", err, data)
	}
}

// TestStudioAssistantProposeAndAGUI verifies native LLM proposals and AG-UI SSE events against a mock server.
func TestStudioAssistantProposeAndAGUI(t *testing.T) {
	mockLLM := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		w.Header().Set("Content-Type", "text/event-stream")
		_, _ = io.WriteString(w, "data: {\"choices\":[{\"delta\":{\"content\":\"Use tools/lookup.go\"}}]}\n\n")
		_, _ = io.WriteString(w, "data: {\"choices\":[{\"delta\":{},\"finish_reason\":\"stop\"}]}\n\n")
		_, _ = io.WriteString(w, "data: [DONE]\n\n")
	}))
	defer mockLLM.Close()
	t.Setenv("HARNEST_BUILDER_MODEL", "mock-model")
	t.Setenv("HARNEST_BUILDER_API_KEY", "test-key")
	t.Setenv("HARNEST_BUILDER_API_BASE", mockLLM.URL+"/v1")

	srv, _ := newTestStudio(t)
	auth := "Bearer " + srv.Token()
	prop := doStudioRequest(t, srv, http.MethodPost, "/api/propose", auth, map[string]any{
		"project": "alpha", "prompt": "How do I add a tool?", "paths": []string{"config.yaml"},
	})
	if prop.Code != http.StatusOK || !strings.Contains(prop.Body.String(), "Use tools/lookup.go") {
		t.Fatalf("propose failed: %d %s", prop.Code, prop.Body.String())
	}
	sse := doStudioRequest(t, srv, http.MethodPost, "/api/agui", auth, map[string]any{
		"threadId": "t1", "runId": "r1",
		"messages":       []map[string]string{{"role": "user", "content": "Help"}},
		"forwardedProps": map[string]any{"project": "alpha", "paths": []string{"config.yaml"}},
	})
	body := sse.Body.String()
	for _, want := range []string{"RUN_STARTED", "studio.activity", "studio.proposal", "RUN_FINISHED", "Use tools/lookup.go"} {
		if !strings.Contains(body, want) {
			t.Fatalf("AG-UI SSE missing %q:\n%s", want, body)
		}
	}
}

// TestStudioUIPackTrustAndPreviewProxy checks untrusted module gating and preview /responses proxying.
func TestStudioUIPackTrustAndPreviewProxy(t *testing.T) {
	packDir := t.TempDir()
	writeTestProjectFile(t, packDir, "pack.yaml", "apiVersion: harnest.dev/pack/v1\nname: acme-ui\nversion: 1.0.0\ntitle: Acme UI\nstudio:\n  ui:\n    apiVersion: harnest.dev/studio-ui/v1\n    assets: [mod.js]\n    contributions:\n      - id: mod\n        slot: service\n        entry: mod.js\n        mode: module\n        title: Mod\n")
	writeTestProjectFile(t, packDir, "mod.js", "export function activate(){}\n")
	srv, _ := newTestStudio(t, packDir)
	auth := "Bearer " + srv.Token()
	// Untrusted external packs must not expose mode: module contributions in /api/ui.
	ui := doStudioRequest(t, srv, http.MethodGet, "/api/ui", auth, nil)
	if ui.Code != http.StatusOK || strings.Contains(ui.Body.String(), "acme-ui/mod") {
		t.Fatalf("untrusted module leaked into /api/ui: %s", ui.Body.String())
	}
	// Proxy /api/preview/message to a mock local Loop server and check response forwarding.
	mockAgent := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/healthz":
			w.WriteHeader(http.StatusOK)
		case "/agent":
			_, _ = io.WriteString(w, `{"name":"alpha"}`)
		case "/responses":
			_, _ = io.WriteString(w, `{"id":"resp-1","status":"completed","outputText":"hello from loop"}`)
		default:
			w.WriteHeader(http.StatusNotFound)
		}
	}))
	defer mockAgent.Close()
	port := parseMockPort(t, mockAgent.URL)
	srv.previews.mu.Lock()
	srv.previews.active["alpha"] = &previewInstance{Project: "alpha", Port: port, JobID: "mock"}
	srv.previews.mu.Unlock()
	reply := doStudioRequest(t, srv, http.MethodPost, "/api/preview/message", auth, map[string]any{
		"project": "alpha", "conversation": "c1", "input": "hi",
	})
	if reply.Code != http.StatusOK || !strings.Contains(reply.Body.String(), "hello from loop") {
		t.Fatalf("preview message proxy failed: %d %s", reply.Code, reply.Body.String())
	}
}

// parseMockPort extracts the numeric TCP port from an httptest.Server URL.
func parseMockPort(t *testing.T, rawURL string) int {
	t.Helper()
	parts := strings.Split(rawURL, ":")
	var port int
	for _, ch := range parts[len(parts)-1] {
		port = port*10 + int(ch-'0')
	}
	return port
}

// TestStudioJobsKeepPacks proves that commands which create or build an agent receive the packs Studio was started with.
func TestStudioJobsKeepPacks(t *testing.T) {
	srv := &Server{cfg: Config{Packs: []string{"/packs/acme"}, Options: map[string]string{"team": "billing", "area": "eu"}}}
	for _, action := range []string{"compile", "test", "smoke", "eval", "run", "serve"} {
		if got := strings.Join(srv.withPackArgs(action, []string{"x"}), " "); got != "x --governance /packs/acme" {
			t.Fatalf("%s: %q", action, got)
		}
	}
	if got := strings.Join(srv.withPackArgs("init", []string{"init", "a"}), " "); got != "init a --option area=eu --option team=billing" {
		t.Fatalf("init: %q", got)
	}
	// These commands have no --governance flag.
	for _, action := range []string{"doctor", "sync"} {
		if got := srv.withPackArgs(action, []string{"x"}); len(got) != 1 {
			t.Fatalf("%s: %v", action, got)
		}
	}
}

// TestStudioInitUsesOriginalLanguage covers a company CLI, whose init has no language or profile flag.
func TestStudioInitUsesOriginalLanguage(t *testing.T) {
	srv := &Server{workspace: t.TempDir(), cfg: Config{AgentPack: true}}
	args, _, _, err := srv.buildCommandArgs("init", "", "sales", "", "python", "minimal", "", 0, "")
	if err != nil || len(args) != 2 || args[0] != "init" {
		t.Fatalf("args=%v err=%v", args, err)
	}
}
