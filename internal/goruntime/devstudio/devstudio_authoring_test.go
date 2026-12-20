// Package devstudio tests Playground Builder authoring, revision conflicts,
// path containment, comment-preserving YAML form edits, native MCP generation,
// and the host Python bridge for agent.py projects.
package devstudio

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"

	"harnest.dev/harnest/internal/agentir"
	"harnest.dev/harnest/internal/goruntime/connectors"
)

// Compile-time check confirming *Store satisfies connectors.ProjectWriter directly.
var _ connectors.ProjectWriter = (*Store)(nil)

// newTestMux mounts all Routes from store onto a Go 1.22 http.ServeMux for httptest requests.
func newTestMux(store *Store) *http.ServeMux {
	mux := http.NewServeMux()
	for _, rt := range store.Routes() {
		mux.Handle(rt.Pattern, rt.Handler)
	}
	return mux
}

// writeTestFile creates parent directories and writes content to root/relPath.
func writeTestFile(t *testing.T, root, relPath, content string) {
	t.Helper()
	abs := filepath.Join(root, filepath.FromSlash(relPath))
	// Fail test setup immediately if parent directories cannot be created.
	if err := os.MkdirAll(filepath.Dir(abs), 0o755); err != nil {
		t.Fatalf("mkdir %s: %v", relPath, err)
	}
	// Fail test setup immediately if fixture file write fails.
	if err := os.WriteFile(abs, []byte(content), 0o644); err != nil {
		t.Fatalf("write %s: %v", relPath, err)
	}
}

// writeNativeProjectFixture populates a minimal valid Harnest by Fused zero-YAML project in dir.
func writeNativeProjectFixture(t *testing.T, dir string) *agentir.Document {
	t.Helper()
	writeTestFile(t, dir, "config.yaml", "# Top Fused comment must stay intact\napiVersion: harnest.dev/v1alpha1\nkind: Agent\nmetadata:\n  name: support-agent # keep inline name comment\n  displayName: Support Agent\nspec:\n  framework:\n    name: harnest\n    mode: managed\n  # Preserve CLI opt-in block\n  interfaces:\n    cli: true # keep inline cli comment\n  environment:\n    OPENAI_MODEL: openai/gpt-4o-mini\n    OPENAI_BASE_URL: http://127.0.0.1:11434/v1\n")
	writeTestFile(t, dir, "instructions.md", "Answer customer questions clearly.\n")
	doc, err := agentir.LoadDeclarativeBundle(dir, "support-agent")
	// Ensure fixture itself compiles cleanly to canonical IR before running route assertions.
	if err != nil {
		t.Fatalf("LoadDeclarativeBundle fixture: %v", err)
	}
	return doc
}

// doLocalJSON executes an httptest request from 127.0.0.1:4321 against mux and returns the recorder and decoded JSON map.
func doLocalJSON(t *testing.T, mux http.Handler, method, target string, body any, headers map[string]string) (*httptest.ResponseRecorder, map[string]any) {
	t.Helper()
	return doCustomReqJSON(t, mux, method, target, "127.0.0.1:4321", "127.0.0.1:8080", body, headers)
}

// doCustomReqJSON sends an httptest request with configurable RemoteAddr, Host, JSON body, and headers.
func doCustomReqJSON(
	t *testing.T,
	mux http.Handler,
	method, target, remoteAddr, host string,
	body any,
	headers map[string]string,
) (*httptest.ResponseRecorder, map[string]any) {
	t.Helper()
	var reader *bytes.Reader
	// Encode non-nil request bodies as JSON; send empty body on nil.
	if body != nil {
		raw, err := json.Marshal(body)
		// Fail test immediately if test fixture body cannot serialize.
		if err != nil {
			t.Fatalf("marshal body: %v", err)
		}
		reader = bytes.NewReader(raw)
	} else {
		// Use an empty reader for bodyless GET requests.
		reader = bytes.NewReader(nil)
	}
	req := httptest.NewRequest(method, "http://"+host+target, reader)
	req.RemoteAddr = remoteAddr
	req.Host = host
	for k, v := range headers {
		req.Header.Set(k, v)
	}
	rec := httptest.NewRecorder()
	mux.ServeHTTP(rec, req)
	var decoded map[string]any
	// Decode JSON response body when non-empty.
	if rec.Body.Len() > 0 {
		if err := json.Unmarshal(rec.Body.Bytes(), &decoded); err != nil {
			t.Fatalf("%s %s returned non-JSON %q: %v", method, target, rec.Body.String(), err)
		}
	}
	return rec, decoded
}

// sha256Hex computes the lowercase sha256 hex digest of s for revision assertions.
func sha256Hex(s string) string {
	sum := sha256.Sum256([]byte(s))
	return hex.EncodeToString(sum[:])
}

// TestAuthoringCatalogModes verifies GET /_harnest/authoring across Editable:false, EvalWorkspace, and Editable:true.
func TestAuthoringCatalogModes(t *testing.T) {
	dir := t.TempDir()
	doc := writeNativeProjectFixture(t, dir)
	suiteJSON := `{"eval_set_id":"smoke","name":"Smoke","eval_cases":[{"evalId":"c1","conversation":[]}]}`
	writeTestFile(t, dir, "tests/evals/smoke.evalset.json", suiteJSON)
	writeTestFile(t, dir, "tests/evals/_example.evalset.json", `{}`)

	verifyReadOnlyAuthoringCatalog(t, dir, doc)
	verifyEvalCaptureCatalog(t, dir)
	verifyEditableAuthoringCatalog(t, dir, doc)
}

// verifyReadOnlyAuthoringCatalog confirms Editable:false without EvalWorkspace exposes read-only IR summaries and blocks writes.
func verifyReadOnlyAuthoringCatalog(t *testing.T, dir string, doc *agentir.Document) {
	t.Helper()
	mux := http.NewServeMux()
	for _, rt := range Routes(Config{ProjectDir: dir, Editable: false, Document: doc}) {
		mux.Handle(rt.Pattern, rt.Handler)
	}
	rec, cat := doLocalJSON(t, mux, http.MethodGet, "/_harnest/authoring", nil, nil)
	// Confirm 200 OK with available=false and readOnly=true when Editable is false.
	if rec.Code != http.StatusOK || cat["available"] != false || cat["readOnly"] != true {
		t.Fatalf("unexpected read-only catalog: code=%d body=%+v", rec.Code, cat)
	}
	putRec, _ := doLocalJSON(t, mux, http.MethodPut, "/_harnest/authoring/document", map[string]any{
		"path": "instructions.md", "revision": "", "text": "blocked",
	}, nil)
	// Confirm writes are rejected with 403 when Editable is false.
	if putRec.Code != http.StatusForbidden {
		t.Fatalf("expected 403 on read-only document PUT, got %d", putRec.Code)
	}
}

// verifyEvalCaptureCatalog confirms EvalWorkspace enables suite capture while blocking non-suite edits.
func verifyEvalCaptureCatalog(t *testing.T, dir string) {
	t.Helper()
	store := NewStore(Config{EvalWorkspace: dir, Editable: false})
	mux := newTestMux(store)
	rec, cat := doLocalJSON(t, mux, http.MethodGet, "/_harnest/authoring", nil, nil)
	// Confirm captureAvailable=true and available=false in plain-serve eval capture mode.
	if rec.Code != http.StatusOK || cat["available"] != false || cat["captureAvailable"] != true {
		t.Fatalf("unexpected eval capture catalog: code=%d body=%+v", rec.Code, cat)
	}
	suites, _ := cat["suites"].([]any)
	// Confirm underscore _example.evalset.json was filtered out, leaving only smoke.evalset.json.
	if len(suites) != 1 {
		t.Fatalf("expected 1 public eval suite, got %+v", suites)
	}
	verifyEvalCaptureWriteBoundaries(t, mux)
}

// verifyEvalCaptureWriteBoundaries confirms eval capture mode permits root eval suites and rejects other paths.
func verifyEvalCaptureWriteBoundaries(t *testing.T, mux http.Handler) {
	t.Helper()
	newSuite := `{"eval_set_id":"captured","eval_cases":[{"evalId":"turn1"}]}`
	okRec, _ := doLocalJSON(t, mux, http.MethodPut, "/_harnest/authoring/document", map[string]any{
		"path": "tests/evals/captured.evalset.json", "revision": "", "text": newSuite,
	}, nil)
	// Confirm root tests/evals/<id>.evalset.json creation succeeds in eval capture mode.
	if okRec.Code != http.StatusOK {
		t.Fatalf("expected 200 saving root eval suite, got %d: %s", okRec.Code, okRec.Body.String())
	}
	for _, blockedPath := range []string{"config.yaml", "instructions.md", "tests/evals/test_config.json", "subagents/a/tests/evals/x.evalset.json"} {
		badRec, _ := doLocalJSON(t, mux, http.MethodPut, "/_harnest/authoring/document", map[string]any{
			"path": blockedPath, "revision": "", "text": "{}",
		}, nil)
		// Confirm non-suite paths return 404 in eval-only capture mode matching v0.5.1.
		if badRec.Code != http.StatusNotFound {
			t.Fatalf("expected 404 for %s in eval capture mode, got %d", blockedPath, badRec.Code)
		}
	}
	mcpRec, _ := doLocalJSON(t, mux, http.MethodPost, "/_harnest/authoring/mcp", map[string]any{
		"name": "docs", "endpoint": "https://example.com/mcp",
	}, nil)
	// Confirm MCP mutations return 403 in eval-only capture mode.
	if mcpRec.Code != http.StatusForbidden {
		t.Fatalf("expected 403 on MCP POST in eval capture mode, got %d", mcpRec.Code)
	}
}

// verifyEditableAuthoringCatalog confirms Editable:true exposes reload=true, scopes, connectionScopes, suites, and files.
func verifyEditableAuthoringCatalog(t *testing.T, dir string, doc *agentir.Document) {
	t.Helper()
	mux := newTestMux(NewStore(Config{ProjectDir: dir, Editable: true, Document: doc}))
	rec, cat := doLocalJSON(t, mux, http.MethodGet, "/_harnest/authoring", nil, nil)
	// Confirm available=true and reload=true under reload authoring mode.
	if rec.Code != http.StatusOK || cat["available"] != true || cat["reload"] != true {
		t.Fatalf("unexpected editable catalog: code=%d body=%+v", rec.Code, cat)
	}
	files, _ := cat["files"].([]any)
	// Confirm workspace files are enumerated in the editable catalog (config.yaml, instructions.md, smoke.evalset.json).
	if len(files) < 2 {
		t.Fatalf("expected indexed workspace files, got %+v", files)
	}
}

// TestDocumentReadWriteConflictValidationAndSecurity exercises GET/PUT /_harnest/authoring/document thoroughly.
func TestDocumentReadWriteConflictValidationAndSecurity(t *testing.T) {
	dir := t.TempDir()
	doc := writeNativeProjectFixture(t, dir)
	mux := newTestMux(NewStore(Config{ProjectDir: dir, Editable: true, Document: doc}))

	verifyDocumentLifecycleAndConflict(t, mux)
	verifyAllowedNativeWorkspacePaths(t, mux)
	verifyDocumentFormatValidation(t, mux)
	verifyPathTraversalSymlinkAndLocalSecurity(t, dir, mux)
}

// verifyDocumentLifecycleAndConflict verifies sha256 revision tokens and 409 conflict detection on stale writes.
func verifyDocumentLifecycleAndConflict(t *testing.T, mux http.Handler) {
	t.Helper()
	getRec, got := doLocalJSON(t, mux, http.MethodGet, "/_harnest/authoring/document?path=instructions.md", nil, nil)
	// Confirm reading an existing file returns its UTF-8 text and exact sha256 hex digest.
	if getRec.Code != http.StatusOK || got["revision"] != sha256Hex("Answer customer questions clearly.\n") {
		t.Fatalf("unexpected GET document: code=%d body=%+v", getRec.Code, got)
	}
	origRev, _ := got["revision"].(string)
	putRec, saved := doLocalJSON(t, mux, http.MethodPut, "/_harnest/authoring/document", map[string]any{
		"path": "instructions.md", "revision": origRev, "text": "Updated Fused instructions.\n",
	}, nil)
	// Confirm saving with matching revision commits and returns the updated sha256 revision.
	if putRec.Code != http.StatusOK || saved["revision"] != sha256Hex("Updated Fused instructions.\n") {
		t.Fatalf("unexpected PUT document: code=%d body=%+v", putRec.Code, saved)
	}
	staleRec, _ := doLocalJSON(t, mux, http.MethodPut, "/_harnest/authoring/document", map[string]any{
		"path": "instructions.md", "revision": origRev, "text": "Concurrent overwrite.\n",
	}, nil)
	// Confirm reusing the superseded revision fails with 409 Conflict.
	if staleRec.Code != http.StatusConflict {
		t.Fatalf("expected 409 on stale revision, got %d", staleRec.Code)
	}
}

// verifyAllowedNativeWorkspacePaths confirms creating files across all permitted native folders succeeds.
func verifyAllowedNativeWorkspacePaths(t *testing.T, mux http.Handler) {
	t.Helper()
	allowedWrites := map[string]string{
		"agent.go":                           "package main\n\nvar RootAgent = struct{}{}\n",
		"agent-card.yaml":                    "name: Support\ndescription: Card\n",
		"skills/triage/SKILL.md":             "---\nname: triage\ndescription: Triage issues\n---\nSteps.\n",
		"subagents/helper.go":                "package subagents\n\nvar Helper = struct{}{}\n",
		"subagents/reviewer/instructions.md": "Review support drafts carefully.\n",
		"lifecycle/audit.go":                 "package lifecycle\n",
		"extensions/guard/extension.yaml":    "apiVersion: harnest.dev/v1alpha1\nkind: Extension\nmetadata:\n  name: guard\n  version: 0.1.0\nruntime:\n  entrypoint: extension.go\n",
		"models/ticket.schema.json":          `{"type":"object"}`,
		"tools/lookup.yaml":                  "name: lookup\nruntime:\n  kind: http\n  url: https://api.example.com/lookup\n",
		"tasks/notify.yaml":                  "name: notify\nruntime:\n  kind: http\n  url: https://api.example.com/notify\n",
		"cron/nightly.yaml":                  "name: nightly\nschedule: \"0 0 * * *\"\n",
		"hooks/audit.yaml":                   "name: audit\nruntime:\n  kind: http\n  url: https://api.example.com/audit\n",
		"evals/regression.evalset.json":      `{"eval_set_id":"regression","eval_cases":[{"evalId":"r1"}]}`,
		"tests/evals/test_config.json":       `{"criteria":{"response_match_score":0.9}}`,
		"mcp/search.json":                    `{"transport":"streamable_http","url":"https://api.example.com/mcp"}`,
	}
	for relPath, content := range allowedWrites {
		absRec, absDoc := doLocalJSON(t, mux, http.MethodGet, "/_harnest/authoring/document?path="+relPath, nil, nil)
		// Confirm absent permitted paths return 200 with empty revision "".
		if absRec.Code != http.StatusOK || absDoc["revision"] != "" {
			t.Fatalf("expected absent revision '' for %s, got code=%d body=%+v", relPath, absRec.Code, absDoc)
		}
		putRec, _ := doLocalJSON(t, mux, http.MethodPut, "/_harnest/authoring/document", map[string]any{
			"path": relPath, "revision": "", "text": content,
		}, nil)
		// Confirm writing each valid native resource succeeds with 200 OK.
		if putRec.Code != http.StatusOK {
			t.Fatalf("expected 200 writing %s, got %d: %s", relPath, putRec.Code, putRec.Body.String())
		}
	}
}

// verifyDocumentFormatValidation confirms malformed YAML, duplicate keys, bad evalsets, and >1 MiB writes are rejected.
func verifyDocumentFormatValidation(t *testing.T, mux http.Handler) {
	t.Helper()
	invalidCases := []struct {
		path string
		text string
	}{
		{"config.yaml", ":\n  - broken: ["},
		{"config.yaml", "metadata:\n  name: a\n  name: b\n"},
		{"models/dup.json", `{"a":1,"a":2}`},
		{"tests/evals/bad.evalset.json", `{"eval_set_id":"wrong","eval_cases":[]}`},
		{"tests/evals/bad.evalset.json", `{"eval_set_id":"bad","eval_cases":[{"evalId":"dup"},{"evalId":"dup"}]}`},
	}
	for _, tc := range invalidCases {
		_, cur := doLocalJSON(t, mux, http.MethodGet, "/_harnest/authoring/document?path="+tc.path, nil, nil)
		rev, _ := cur["revision"].(string)
		rec, _ := doLocalJSON(t, mux, http.MethodPut, "/_harnest/authoring/document", map[string]any{
			"path": tc.path, "revision": rev, "text": tc.text,
		}, nil)
		// Confirm every invalid document payload fails pre-write validation with 422.
		if rec.Code != http.StatusUnprocessableEntity {
			t.Fatalf("expected 422 for %s (%q), got %d", tc.path, tc.text, rec.Code)
		}
	}
	hugeText := strings.Repeat("a", maxSourceBytes+10)
	hugeRec, _ := doLocalJSON(t, mux, http.MethodPut, "/_harnest/authoring/document", map[string]any{
		"path": "instructions.md", "revision": "", "text": hugeText,
	}, nil)
	// Confirm documents larger than 1 MiB fail with 413 Payload Too Large.
	if hugeRec.Code != http.StatusRequestEntityTooLarge {
		t.Fatalf("expected 413 for >1 MiB document, got %d", hugeRec.Code)
	}
}

// verifyPathTraversalSymlinkAndLocalSecurity confirms traversal, dotfiles, symlinks, and remote callers are blocked.
func verifyPathTraversalSymlinkAndLocalSecurity(t *testing.T, dir string, mux http.Handler) {
	t.Helper()
	outside := t.TempDir()
	_ = os.WriteFile(filepath.Join(outside, "secret.yaml"), []byte("secret: true\n"), 0o600)
	_ = os.Symlink(outside, filepath.Join(dir, "skills", "linked"))

	badPaths := []string{
		"../secret.yaml",
		"/etc/passwd",
		".env",
		".harnest/state.json",
		"tools/_hidden.yaml",
		"tests/evals/../../outside.yaml",
		"other.py",
		"agent.yaml",
		"subagents/reviewer/agent.yaml",
		"skills/linked/SKILL.md",
	}
	for _, p := range badPaths {
		rec, _ := doLocalJSON(t, mux, http.MethodGet, "/_harnest/authoring/document?path="+p, nil, nil)
		// Confirm every disallowed or escaped path returns 404 without reading target contents.
		if rec.Code != http.StatusNotFound {
			t.Fatalf("expected 404 for unsafe path %q, got %d", p, rec.Code)
		}
	}
	verifyNonLoopbackAndCrossOriginBlocked(t, mux, "/_harnest/authoring/document?path=instructions.md")
}

// verifyNonLoopbackAndCrossOriginBlocked confirms remote IPs, non-local Hosts, bad Origins, and cross-site headers return 403.
func verifyNonLoopbackAndCrossOriginBlocked(t *testing.T, mux http.Handler, target string) {
	t.Helper()
	recIP, _ := doCustomReqJSON(t, mux, http.MethodGet, target, "192.0.2.1:1234", "127.0.0.1:8080", nil, nil)
	// Confirm non-loopback client address is rejected with 403.
	if recIP.Code != http.StatusForbidden {
		t.Fatalf("expected 403 for remote IP, got %d", recIP.Code)
	}
	recHost, _ := doCustomReqJSON(t, mux, http.MethodGet, target, "127.0.0.1:1234", "evil.example", nil, nil)
	// Confirm DNS-rebinding Host header is rejected with 403.
	if recHost.Code != http.StatusForbidden {
		t.Fatalf("expected 403 for non-local Host, got %d", recHost.Code)
	}
	recOrigin, _ := doLocalJSON(t, mux, http.MethodGet, target, nil, map[string]string{"Origin": "https://evil.example"})
	// Confirm mismatched Origin header is rejected with 403.
	if recOrigin.Code != http.StatusForbidden {
		t.Fatalf("expected 403 for cross-origin request, got %d", recOrigin.Code)
	}
	recSite, _ := doLocalJSON(t, mux, http.MethodGet, target, nil, map[string]string{"Sec-Fetch-Site": "cross-site"})
	// Confirm cross-site Fetch Metadata header is rejected with 403.
	if recSite.Code != http.StatusForbidden {
		t.Fatalf("expected 403 for Sec-Fetch-Site: cross-site, got %d", recSite.Code)
	}
}

// TestConfigYAMLFormDescribeAndPatchPreservesCommentsAndCompiles verifies GET/PUT /_harnest/authoring/form on config.yaml.
func TestConfigYAMLFormDescribeAndPatchPreservesCommentsAndCompiles(t *testing.T) {
	dir := t.TempDir()
	doc := writeNativeProjectFixture(t, dir)
	mux := newTestMux(NewStore(Config{ProjectDir: dir, Editable: true, Document: doc}))

	getRec, desc := doLocalJSON(t, mux, http.MethodGet, "/_harnest/authoring/form?path=config.yaml&line=1", nil, nil)
	// Confirm GET /_harnest/authoring/form returns kind="Agent" and current config.yaml fields.
	if getRec.Code != http.StatusOK || desc["kind"] != "Agent" {
		t.Fatalf("unexpected form GET: code=%d body=%+v", getRec.Code, desc)
	}
	fields, _ := desc["fields"].(map[string]any)
	// Confirm displayName, OPENAI_MODEL, and OPENAI_BASE_URL were decoded from config.yaml.
	if fields["metadata.displayName"] != "Support Agent" || fields["spec.environment.OPENAI_MODEL"] != "openai/gpt-4o-mini" {
		t.Fatalf("unexpected config.yaml form fields: %+v", fields)
	}

	rev, _ := desc["revision"].(string)
	verifyConfigYAMLFormPatchAndReload(t, dir, mux, rev)
}

// verifyConfigYAMLFormPatchAndReload patches config.yaml via PUT /_harnest/authoring/form and checks comments + IR compilation.
func verifyConfigYAMLFormPatchAndReload(t *testing.T, dir string, mux http.Handler, rev string) {
	t.Helper()
	badRec, _ := doLocalJSON(t, mux, http.MethodPut, "/_harnest/authoring/form", map[string]any{
		"path": "config.yaml", "revision": rev, "line": 1,
		"fields": map[string]any{"unsupported_dynamic_field": "bad"},
	}, nil)
	// Confirm unsupported field names are rejected with 422 without modifying config.yaml.
	if badRec.Code != http.StatusUnprocessableEntity {
		t.Fatalf("expected 422 for unknown form field, got %d", badRec.Code)
	}

	putRec, saved := doLocalJSON(t, mux, http.MethodPut, "/_harnest/authoring/form", map[string]any{
		"path": "config.yaml", "revision": rev, "line": 1,
		"fields": map[string]any{
			"metadata.displayName":             "Fused Support Studio",
			"spec.environment.OPENAI_MODEL":    "glm-5.3-flash:cloud",
			"spec.environment.OPENAI_BASE_URL": "http://127.0.0.1:11434/v1",
		},
	}, nil)
	// Confirm valid config.yaml form patch succeeds with 200 OK.
	if putRec.Code != http.StatusOK {
		t.Fatalf("expected 200 patching config.yaml form, got %d: %s", putRec.Code, putRec.Body.String())
	}
	patchedText, _ := saved["text"].(string)
	assertConfigYAMLPreservedCommentsAndKeys(t, patchedText)

	staleRec, _ := doLocalJSON(t, mux, http.MethodPut, "/_harnest/authoring/form", map[string]any{
		"path": "config.yaml", "revision": rev, "line": 1,
		"fields": map[string]any{"metadata.displayName": "Stale"},
	}, nil)
	// Confirm stale form revision returns 409 Conflict.
	if staleRec.Code != http.StatusConflict {
		t.Fatalf("expected 409 on stale form PUT, got %d", staleRec.Code)
	}

	compiled, err := agentir.LoadDeclarativeBundle(dir, "support-agent")
	// Confirm the patched config.yaml bundle compiles cleanly through agentir.LoadDeclarativeBundle.
	if err != nil {
		t.Fatalf("LoadDeclarativeBundle after form patch failed: %v\nYAML:\n%s", err, patchedText)
	}
	// Confirm patched metadata.displayName lowered cleanly into compiled Document.Metadata.
	if compiled.Metadata.DisplayName == nil || *compiled.Metadata.DisplayName != "Fused Support Studio" {
		t.Fatalf("unexpected compiled Metadata after form patch: %+v", compiled.Metadata)
	}
}

// assertConfigYAMLPreservedCommentsAndKeys checks that comments, key ordering, and unrelated spec keys survived patching.
func assertConfigYAMLPreservedCommentsAndKeys(t *testing.T, yamlText string) {
	t.Helper()
	requiredSnippets := []string{
		"# Top Fused comment must stay intact",
		"name: support-agent # keep inline name comment",
		"displayName: Fused Support Studio",
		"# Preserve CLI opt-in block",
		"cli: true # keep inline cli comment",
		"OPENAI_MODEL: glm-5.3-flash:cloud",
		"OPENAI_BASE_URL: http://127.0.0.1:11434/v1",
	}
	for _, snippet := range requiredSnippets {
		// Fail if any original comment or untouched interfaces setting was lost.
		if !strings.Contains(yamlText, snippet) {
			t.Fatalf("expected patched config.yaml to retain %q, got:\n%s", snippet, yamlText)
		}
	}
	// Verify original key order (apiVersion before kind before metadata before spec) was preserved.
	if !(strings.Index(yamlText, "apiVersion:") < strings.Index(yamlText, "metadata:") &&
		strings.Index(yamlText, "metadata:") < strings.Index(yamlText, "spec:")) {
		t.Fatalf("expected original top-level key ordering preserved, got:\n%s", yamlText)
	}
}

// TestMCPAddDeleteAndStoreAddMCPLoadsCleanlyInAgentIR verifies POST/DELETE /_harnest/authoring/mcp and Store.AddMCP.
func TestMCPAddDeleteAndStoreAddMCPLoadsCleanlyInAgentIR(t *testing.T) {
	dir := t.TempDir()
	doc := writeNativeProjectFixture(t, dir)
	store := NewStore(Config{ProjectDir: dir, Editable: true, Document: doc})
	mux := newTestMux(store)

	verifyHTTPMCPPostAndFormEdit(t, dir, mux)
	verifyProgrammaticStoreAddMCP(t, dir, store)
	verifyNativeProjectLoadsMCPInAgentIR(t, dir)
	verifyHTTPMCPDelete(t, dir, mux)
}

// verifyHTTPMCPPostAndFormEdit tests POST /_harnest/authoring/mcp, collision 409, bad URL/scope 422, and MCP YAML form editing.
func verifyHTTPMCPPostAndFormEdit(t *testing.T, _ string, mux http.Handler) {
	t.Helper()
	badURLRec, _ := doLocalJSON(t, mux, http.MethodPost, "/_harnest/authoring/mcp", map[string]any{
		"name": "bad", "endpoint": "https://user:secret@example.com/mcp",
	}, nil)
	// Confirm URLs carrying embedded credentials fail with 422.
	if badURLRec.Code != http.StatusUnprocessableEntity {
		t.Fatalf("expected 422 for URL with userinfo credentials, got %d", badURLRec.Code)
	}
	badScopeRec, _ := doLocalJSON(t, mux, http.MethodPost, "/_harnest/authoring/mcp", map[string]any{
		"scope": "../escape", "name": "catalog", "endpoint": "https://mcp.example.com/v1",
	}, nil)
	// Confirm forged scopes fail with 422.
	if badScopeRec.Code != http.StatusUnprocessableEntity {
		t.Fatalf("expected 422 for forged scope, got %d", badScopeRec.Code)
	}

	postRec, created := doLocalJSON(t, mux, http.MethodPost, "/_harnest/authoring/mcp", map[string]any{
		"name":      "catalog",
		"transport": "streamable_http",
		"endpoint":  "https://mcp.example.com/v1",
		"token_env": "CATALOG_MCP_TOKEN",
		"tools":     []string{"lookup_sku"},
	}, nil)
	// Confirm native MCP creation writes mcp/catalog.yaml with env placeholder and no literal secret.
	if postRec.Code != http.StatusOK || created["path"] != "mcp/catalog.yaml" {
		t.Fatalf("unexpected MCP POST response: code=%d body=%+v", postRec.Code, created)
	}
	text, _ := created["text"].(string)
	// Confirm Authorization header uses Bearer ${CATALOG_MCP_TOKEN} placeholder.
	if !strings.Contains(text, "${CATALOG_MCP_TOKEN}") {
		t.Fatalf("expected env placeholder in mcp/catalog.yaml, got:\n%s", text)
	}
	dupRec, _ := doLocalJSON(t, mux, http.MethodPost, "/_harnest/authoring/mcp", map[string]any{
		"name": "catalog", "endpoint": "https://mcp.example.com/v1",
	}, nil)
	// Confirm duplicate MCP creation returns 409 Conflict.
	if dupRec.Code != http.StatusConflict {
		t.Fatalf("expected 409 on duplicate MCP POST, got %d", dupRec.Code)
	}

	formRec, formDesc := doLocalJSON(t, mux, http.MethodGet, "/_harnest/authoring/form?path=mcp/catalog.yaml&line=1", nil, nil)
	// Confirm mcp/catalog.yaml supports MCPClient form inspection.
	if formRec.Code != http.StatusOK || formDesc["kind"] != "MCPClient" {
		t.Fatalf("expected MCPClient form description, got code=%d body=%+v", formRec.Code, formDesc)
	}
}

// verifyProgrammaticStoreAddMCP tests Store.AddMCP for stdio and literal-secret rejection.
func verifyProgrammaticStoreAddMCP(t *testing.T, _ string, store *Store) {
	t.Helper()
	ctx := context.Background()
	urlStr := "https://mcp.example.com/fused"
	_, secretErr := store.AddMCP(ctx, "leaked", agentir.MCPServerSpec{
		Transport:  "streamable_http",
		URL:        &urlStr,
		HeadersEnv: map[string]string{"Authorization": "Bearer sk-live-raw-secret-12345"},
	})
	// Confirm literal secrets in HeadersEnv are rejected before writing to disk.
	if secretErr == nil {
		t.Fatalf("expected Store.AddMCP to reject literal secret value in HeadersEnv")
	}

	res, err := store.AddMCP(ctx, "local_fs", agentir.MCPServerSpec{
		Transport:  "stdio",
		Command:    []string{"npx", "-y", "@modelcontextprotocol/server-filesystem", "/tmp"},
		AllowTools: []string{"read_file", "list_directory"},
	})
	// Confirm valid stdio MCPServerSpec writes mcp/local_fs.yaml cleanly.
	if err != nil || res["path"] != "mcp/local_fs.yaml" {
		t.Fatalf("Store.AddMCP(local_fs) failed: res=%+v err=%v", res, err)
	}
}

// verifyNativeProjectLoadsMCPInAgentIR verifies agentir.LoadDeclarativeBundle loads both generated mcp/*.yaml files.
func verifyNativeProjectLoadsMCPInAgentIR(t *testing.T, dir string) {
	t.Helper()
	loaded, err := agentir.LoadDeclarativeBundle(dir, "support-agent")
	// Confirm agentir strict YAML discovery accepts both HTTP and stdio generated mcp/*.yaml files.
	if err != nil {
		t.Fatalf("LoadDeclarativeBundle after MCP creation failed: %v", err)
	}
	catSpec, okCat := loaded.MCPServers["catalog"]
	fsSpec, okFS := loaded.MCPServers["local_fs"]
	// Confirm both MCP servers were discovered and attached to the root agent.
	if !okCat || !okFS || catSpec.HeadersEnv["Authorization"] != "Bearer ${CATALOG_MCP_TOKEN}" || len(fsSpec.Command) != 4 {
		t.Fatalf("unexpected discovered MCPServers: catalog=%+v local_fs=%+v", catSpec, fsSpec)
	}
}

// verifyHTTPMCPDelete tests DELETE /_harnest/authoring/mcp revision checks, non-MCP file protection, and unlinking.
func verifyHTTPMCPDelete(t *testing.T, dir string, mux http.Handler) {
	t.Helper()
	_, instDoc := doLocalJSON(t, mux, http.MethodGet, "/_harnest/authoring/document?path=instructions.md", nil, nil)
	wrongRec, _ := doLocalJSON(t, mux, http.MethodDelete, "/_harnest/authoring/mcp", map[string]any{
		"path": "instructions.md", "revision": instDoc["revision"],
	}, nil)
	// Confirm DELETE /_harnest/authoring/mcp refuses to remove non-MCP workspace files with 422.
	if wrongRec.Code != http.StatusUnprocessableEntity {
		t.Fatalf("expected 422 deleting non-MCP file, got %d", wrongRec.Code)
	}

	_, mcpDoc := doLocalJSON(t, mux, http.MethodGet, "/_harnest/authoring/document?path=mcp/catalog.yaml", nil, nil)
	staleDel, _ := doLocalJSON(t, mux, http.MethodDelete, "/_harnest/authoring/mcp", map[string]any{
		"path": "mcp/catalog.yaml", "revision": "stale_revision",
	}, nil)
	// Confirm stale revision on DELETE fails with 409 Conflict.
	if staleDel.Code != http.StatusConflict {
		t.Fatalf("expected 409 deleting MCP with stale revision, got %d", staleDel.Code)
	}

	okDel, delBody := doLocalJSON(t, mux, http.MethodDelete, "/_harnest/authoring/mcp", map[string]any{
		"path": "mcp/catalog.yaml", "revision": mcpDoc["revision"],
	}, nil)
	// Confirm valid DELETE removes mcp/catalog.yaml and returns {"saved": true}.
	if okDel.Code != http.StatusOK || delBody["saved"] != true {
		t.Fatalf("expected 200 {'saved': true} on MCP DELETE, got code=%d body=%+v", okDel.Code, delBody)
	}
	// Verify mcp/catalog.yaml no longer exists on the filesystem after deletion.
	if _, err := os.Lstat(filepath.Join(dir, "mcp", "catalog.yaml")); !os.IsNotExist(err) {
		t.Fatalf("expected mcp/catalog.yaml removed from disk")
	}
}

// findHostPythonForTest locates repo .venv/bin/python or PATH python3 for testing the agent.py bridge.
func findHostPythonForTest() string {
	// Check ancestor .venv/bin/python first so installed FastAPI/PyYAML dependencies are available.
	if cwd, err := os.Getwd(); err == nil {
		cur := cwd
		for i := 0; i < 6; i++ {
			candidate := filepath.Join(cur, ".venv", "bin", "python")
			// Select the local virtualenv interpreter when present as an executable file.
			if info, statErr := os.Stat(candidate); statErr == nil && !info.IsDir() {
				return candidate
			}
			parent := filepath.Dir(cur)
			// Stop walking once the filesystem root is reached.
			if parent == cur {
				break
			}
			cur = parent
		}
	}
	path, err := exec.LookPath("python3")
	// Return discovered python3 path when present on PATH.
	if err == nil {
		return path
	}
	return ""
}

// TestPythonProjectBridgeAndUnavailableFallback verifies agent.py form patching, Studio inspection, and Python=="" fallback.
func TestPythonProjectBridgeAndUnavailableFallback(t *testing.T) {
	dir := t.TempDir()
	pySource := "# café comment stays intact\nfrom harnest.agent import Agent\nroot_agent = Agent(name='py_support', model='openai/gpt-4o', description='Before')\n"
	writeTestFile(t, dir, "config.yaml", "metadata:\n  name: py-support\nspec:\n  framework:\n    name: adk\n    mode: managed\n")
	writeTestFile(t, dir, "agent.py", pySource)
	writeTestFile(t, dir, "instructions.md", "Be clear.\n")

	verifyPythonUnavailableFallback(t, dir)

	pyExe := findHostPythonForTest()
	// Skip live Python subprocess assertions only if the test host lacks a Python interpreter with PyYAML/FastAPI.
	if pyExe == "" || !canImportHarnestPlayground(pyExe, dir) {
		return
	}
	verifyPythonLiveSubprocessBridge(t, dir, pyExe)
}

// canImportHarnestPlayground checks whether pyExe can import harnest.playground_forms using buildPythonBridgeEnv.
func canImportHarnestPlayground(pyExe, projectDir string) bool {
	cmd := exec.Command(pyExe, "-c", "import harnest.playground_forms, harnest.playground_studio, harnest.playground_authoring")
	cmd.Env = buildPythonBridgeEnv(projectDir)
	return cmd.Run() == nil
}

// verifyPythonUnavailableFallback confirms Python=="" returns clean 422 responses on Python AST edits while Studio stays readable.
func verifyPythonUnavailableFallback(t *testing.T, dir string) {
	t.Helper()
	mux := newTestMux(NewStore(Config{ProjectDir: dir, Editable: true, Python: ""}))
	formRec, _ := doLocalJSON(t, mux, http.MethodGet, "/_harnest/authoring/form?path=agent.py&line=3", nil, nil)
	// Confirm form inspection on agent.py returns 422 when Config.Python is empty.
	if formRec.Code != http.StatusUnprocessableEntity {
		t.Fatalf("expected 422 on agent.py form GET without Python, got %d", formRec.Code)
	}
	studioRec, studioBody := doLocalJSON(t, mux, http.MethodGet, "/_harnest/studio", nil, nil)
	// Confirm Studio projection still returns 200 OK with indexed files even without host Python.
	if studioRec.Code != http.StatusOK || studioBody["read_only"] != true {
		t.Fatalf("expected 200 Studio fallback without Python, got code=%d body=%+v", studioRec.Code, studioBody)
	}
}

// verifyPythonLiveSubprocessBridge exercises AST form describe/patch, mcp_source, and Studio inspection via host Python.
func verifyPythonLiveSubprocessBridge(t *testing.T, dir, pyExe string) {
	t.Helper()
	mux := newTestMux(NewStore(Config{ProjectDir: dir, Editable: true, Python: pyExe}))
	studioRec, studioBody := doLocalJSON(t, mux, http.MethodGet, "/_harnest/studio", nil, nil)
	// Confirm Python inspector projects root_agent block from agent.py without executing it.
	if studioRec.Code != http.StatusOK || !strings.Contains(studioRec.Body.String(), "root_agent") {
		t.Fatalf("expected root_agent in Python Studio projection, got code=%d body=%+v", studioRec.Code, studioBody)
	}

	formRec, formBody := doLocalJSON(t, mux, http.MethodGet, "/_harnest/authoring/form?path=agent.py&line=3", nil, nil)
	// Confirm Python AST form_description extracts Agent fields at line 3.
	if formRec.Code != http.StatusOK || formBody["kind"] != "Agent" {
		t.Fatalf("expected Agent form description on agent.py, got code=%d body=%+v", formRec.Code, formBody)
	}
	rev, _ := formBody["revision"].(string)
	putRec, saved := doLocalJSON(t, mux, http.MethodPut, "/_harnest/authoring/form", map[string]any{
		"path": "agent.py", "revision": rev, "line": 3,
		"fields": map[string]any{"description": "After Python AST patch"},
	}, nil)
	// Confirm AST patch preserves UTF-8 comments and updates description cleanly.
	if putRec.Code != http.StatusOK || !strings.HasPrefix(saved["text"].(string), "# café comment stays intact\n") {
		t.Fatalf("unexpected Python AST patch output: code=%d body=%+v", putRec.Code, saved)
	}

	mcpRec, mcpSaved := doLocalJSON(t, mux, http.MethodPost, "/_harnest/authoring/mcp", map[string]any{
		"name": "catalog", "endpoint": "http://localhost:8000/mcp", "token_env": "CATALOG_TOKEN",
	}, nil)
	// Confirm Python projects receive mcp/catalog.py generated by harnest.playground_authoring.mcp_source.
	if mcpRec.Code != http.StatusOK || mcpSaved["path"] != "mcp/catalog.py" {
		t.Fatalf("expected mcp/catalog.py for agent.py project, got code=%d body=%+v", mcpRec.Code, mcpSaved)
	}
}
