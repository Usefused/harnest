// Sets up Studio servers for all tests, and tests access to the API and to source files.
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

const testConfig = "apiVersion: harnest.dev/v1alpha1\nkind: Agent\nmetadata:\n  name: alpha\nspec:\n  framework:\n    name: harnest\n"

// newTestStudio creates a server whose workspace contains one Go project. Credentials stay in a test folder.
func newTestStudio(t *testing.T, packs ...string) (*Server, string) {
	t.Helper()
	return newConfiguredStudio(t, Config{Setup: companySetup(packs...)})
}

// companySetup describes the first studio folder, or nothing.
func companySetup(folders ...string) *Setup {
	if len(folders) == 0 {
		return nil
	}
	return &Setup{Name: "acme", Version: "1.0.0", Title: "Acme", Dir: folders[0], Trusted: true}
}

// newConfiguredStudio is newTestStudio with further settings.
func newConfiguredStudio(t *testing.T, config Config) (*Server, string) {
	t.Helper()
	t.Setenv("HARNEST_BUILDER_CREDENTIALS_DIR", t.TempDir())
	config.Workspace = t.TempDir()
	project := filepath.Join(config.Workspace, "alpha")
	writeTestProjectFile(t, project, "config.yaml", testConfig)
	writeTestProjectFile(t, project, "instructions.md", "Be helpful.\n")
	writeTestProjectFile(t, project, "agent.go", "package agent\n")
	srv, err := New(config)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = srv.Close() })
	return srv, project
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

// call sends an authenticated request, checks the status and returns the decoded answer.
func call(t *testing.T, srv *Server, method, target string, body any, status int) map[string]any {
	t.Helper()
	recorder := doStudioRequest(t, srv, method, target, "Bearer "+srv.Token(), body)
	answer := map[string]any{}
	if recorder.Code != status || json.Unmarshal(recorder.Body.Bytes(), &answer) != nil {
		t.Fatalf("%s %s: got %d, want %d: %s", method, target, recorder.Code, status, recorder.Body.String())
	}
	return answer
}

// readTestFile returns the text of a project file, or an empty text when it is missing.
func readTestFile(t *testing.T, project, rel string) string {
	t.Helper()
	raw, err := os.ReadFile(filepath.Join(project, filepath.FromSlash(rel)))
	if err != nil && !os.IsNotExist(err) {
		t.Fatal(err)
	}
	return string(raw)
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

// TestSaveFilesAppliesAllOrNothing keeps permissions, returns new revisions and never saves half a change.
func TestSaveFilesAppliesAllOrNothing(t *testing.T) {
	srv, project := newTestStudio(t)
	script := filepath.Join(project, "run.sh")
	writeTestProjectFile(t, project, "run.sh", "echo 1\n")
	if err := os.Chmod(script, 0o755); err != nil {
		t.Fatal(err)
	}
	revision := call(t, srv, "GET", "/api/file?project=alpha&path=run.sh", nil, 200)["revision"]
	change := func(text string, revision any) map[string]any {
		return map[string]any{"path": "run.sh", "text": text, "revision": revision}
	}
	save := func(status int, files ...map[string]any) map[string]any {
		return call(t, srv, "PUT", "/api/files", map[string]any{"project": "alpha", "files": files}, status)
	}
	saved := save(200, change("echo 2\n", revision))["files"].([]any)[0].(map[string]any)
	// The editor saves again with the revision it got back.
	save(200, change("echo 3\n", saved["revision"]))
	if info, err := os.Stat(script); err != nil || info.Mode().Perm() != 0o755 {
		t.Fatalf("permissions changed: %v %v", info.Mode(), err)
	}
	save(409, map[string]any{"path": "new.md", "text": "x", "revision": ""}, change("echo 4\n", "stale"))
	if readTestFile(t, project, "new.md") != "" || readTestFile(t, project, "run.sh") != "echo 3\n" {
		t.Fatal("a refused change was saved partly")
	}
}

// TestFilesOutsideTheProjectStayHidden covers traversal, links, hidden files and folders that were never opened.
func TestFilesOutsideTheProjectStayHidden(t *testing.T) {
	srv, project := newTestStudio(t)
	secret := t.TempDir()
	writeTestProjectFile(t, secret, "config.yaml", testConfig)
	writeTestProjectFile(t, project, ".env", "KEY=1\n")
	if err := os.Symlink(filepath.Join(secret, "config.yaml"), filepath.Join(project, "link.yaml")); err != nil {
		t.Fatal(err)
	}
	for target, status := range map[string]int{
		"project=alpha&path=../alpha/agent.go": 400, "project=alpha&path=link.yaml": 400, "project=alpha&path=.env": 422,
		"project=" + secret + "&path=config.yaml": 404, "project=../&path=config.yaml": 400,
	} {
		call(t, srv, "GET", "/api/file?"+target, nil, status)
	}
	// Opening the folder is an explicit choice that makes it available.
	opened := call(t, srv, "POST", "/api/project/open", map[string]any{"path": secret}, 200)
	call(t, srv, "GET", "/api/file?path=config.yaml&project="+opened["project"].(string), nil, 200)
}

// TestWorkspaceDescribesWhatTheBrowserNeeds protects the fields without which the component list stays empty.
func TestWorkspaceDescribesWhatTheBrowserNeeds(t *testing.T) {
	srv, _ := newTestStudio(t)
	workspace := call(t, srv, "GET", "/api/workspace", nil, 200)
	for _, field := range []string{"name", "path", "projects", "catalog", "packs", "cli", "llm"} {
		if workspace[field] == nil {
			t.Errorf("/api/workspace has no %s", field)
		}
	}
	if len(workspace["catalog"].([]any)) != len(catalog) {
		t.Error("the component list is incomplete")
	}
	project := call(t, srv, "GET", "/api/project?project=alpha", nil, 200)
	if owned := project["ownership"].(map[string]any); owned["resources"] == nil || owned["agents"] == nil {
		t.Errorf("empty lists must not be null: %v", owned)
	}
}
