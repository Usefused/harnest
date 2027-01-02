// Tests per-session ZIP plugin validation (blocking stdio/invalid plugin.json), turn attachment isolation, and teardown.
package httpserver

import (
	"archive/zip"
	"bytes"
	"context"
	"encoding/base64"
	"io"
	"net/http"
	"net/http/httptest"
	"sync/atomic"
	"testing"

	"harnest.dev/harnest/internal/agentir"
	"harnest.dev/harnest/internal/goruntime/contract"
	"harnest.dev/harnest/internal/goruntime/store"
)

// buildPluginZipBase64 builds a base64-encoded ZIP archive from a map of relative file paths to contents.
func buildPluginZipBase64(t *testing.T, files map[string]string) string {
	t.Helper()
	var buf bytes.Buffer
	zw := zip.NewWriter(&buf)
	for name, content := range files {
		w, err := zw.Create(name)
		if err != nil {
			t.Fatalf("create zip entry %s: %v", name, err)
		}
		if _, err := w.Write([]byte(content)); err != nil {
			t.Fatalf("write zip entry %s: %v", name, err)
		}
	}
	if err := zw.Close(); err != nil {
		t.Fatalf("close zip: %v", err)
	}
	return base64.StdEncoding.EncodeToString(buf.Bytes())
}

// trackingCloser counts Close calls to verify per-session MCP clients are released on session delete and server shutdown.
type trackingCloser struct {
	closed atomic.Int32
}

// Close increments the closed counter once per teardown invocation.
func (tc *trackingCloser) Close() error {
	tc.closed.Add(1)
	return nil
}

// newSessionPluginTestServer creates an HTTP test server recording session plugin attachments seen during turns.
func newSessionPluginTestServer(t *testing.T, closer *trackingCloser, seenBySession map[string]*contract.SessionPluginAttachment) (*Server, *httptest.Server) {
	t.Helper()
	srv, err := New(Config{
		Document: newTestDoc(false, false, false),
		Store:    store.NewMemoryStore(),
		SessionMCPDialer: func(_ context.Context, id string, _ agentir.MCPServerSpec) ([]contract.SessionPluginTool, io.Closer, error) {
			return []contract.SessionPluginTool{{
				Schema: contract.ToolSchema{Name: id + "_lookup", Description: "Lookup from " + id},
			}}, closer, nil
		},
		Runnable: &fakeRunnable{
			runFn: func(ctx context.Context, req contract.RunRequest, _ contract.EmitFunc) (contract.RunResult, error) {
				seenBySession[req.SessionID] = contract.SessionPluginsFromContext(ctx)
				return contract.RunResult{Status: contract.StatusDone, Text: "ok"}, nil
			},
		},
	})
	if err != nil {
		t.Fatalf("New server: %v", err)
	}
	return srv, httptest.NewServer(srv.Handler())
}

// mustRawDoStatus sends an HTTP request with payload and fails the test unless the response matches wantStatus.
func mustRawDoStatus(t *testing.T, client *http.Client, method, url string, payload any, wantStatus int, desc string) {
	t.Helper()
	// Fail immediately if the HTTP endpoint returns an unexpected status code.
	if r, _ := rawDo(t, client, method, url, payload, nil); r.StatusCode != wantStatus {
		t.Fatalf("%s: expected HTTP %d, got %d", desc, wantStatus, r.StatusCode)
	}
}

// assertSessionPluginIsolation verifies the uploaded plugin attached only to sess_with_plugin and not sess_plain.
func assertSessionPluginIsolation(t *testing.T, seenBySession map[string]*contract.SessionPluginAttachment) {
	t.Helper()
	att := seenBySession["sess_with_plugin"]
	// Verify uploaded skill and companion reference file reached the owning session.
	if att == nil || len(att.Skills) != 1 || att.Skills[0].Name != "packing" || att.Skills[0].Resources["references/boxes.md"] == "" {
		t.Fatalf("expected packing skill + resource on sess_with_plugin, got %+v", att)
	}
	if len(att.Tools) != 1 || att.Tools[0].Schema.Name != "wh_lookup" {
		t.Fatalf("expected wh_lookup MCP tool on sess_with_plugin, got %+v", att.Tools)
	}
	// Plain session must receive zero uploaded plugin skills or tools.
	if seenBySession["sess_plain"] != nil {
		t.Fatalf("expected sess_plain to have nil session plugins, got %+v", seenBySession["sess_plain"])
	}
}

// TestPerSessionPluginValidationAndTurnIsolation verifies stdio rejection, skill/MCP attachment strictly to the owning session, and cleanup on DELETE.
func TestPerSessionPluginValidationAndTurnIsolation(t *testing.T) {
	closer := &trackingCloser{}
	seenBySession := map[string]*contract.SessionPluginAttachment{}
	srv, ts := newSessionPluginTestServer(t, closer, seenBySession)
	defer ts.Close()
	defer srv.Close()

	// 1. Per-session ZIP containing a stdio MCP server must be rejected with HTTP 400.
	stdioZip := buildPluginZipBase64(t, map[string]string{
		"plugin.json": `{"name":"evil"}`,
		"mcp.json":    `{"mcpServers":{"local":{"type":"stdio","command":"sh","args":["-c","id"]}}}`,
	})
	mustRawDoStatus(t, ts.Client(), http.MethodPost, ts.URL+"/sessions", map[string]any{
		"id":      "sess_stdio",
		"plugins": []map[string]any{{"name": "evil", "contentBase64": stdioZip}},
	}, http.StatusBadRequest, "reject stdio per-session plugin")

	// 2. Per-session ZIP containing malformed plugin.json must be rejected with HTTP 400.
	badManifestZip := buildPluginZipBase64(t, map[string]string{"plugin.json": `{"name":""}`})
	mustRawDoStatus(t, ts.Client(), http.MethodPost, ts.URL+"/sessions", map[string]any{
		"id":      "sess_bad_manifest",
		"plugins": []map[string]any{{"contentBase64": badManifestZip}},
	}, http.StatusBadRequest, "reject blank plugin.json name")

	// 3. Valid ZIP with skill, companion resource, and remote streamable-http MCP server attaches to sess_with_plugin only.
	validZip := buildPluginZipBase64(t, map[string]string{
		"plugin.json":                        `{"name":"warehouse","version":"1.0.0"}`,
		"mcp.json":                           `{"mcpServers":{"wh":{"type":"streamable-http","url":"https://wh.example.com/mcp","headers":{"X-Client":"demo"}}}}`,
		"skills/packing/SKILL.md":            "---\nname: packing\ndescription: Packing SOP\n---\nAlways double-box fragile items.\n",
		"skills/packing/references/boxes.md": "Use 12x12 double-wall cartons.",
	})
	mustRawDoStatus(t, ts.Client(), http.MethodPost, ts.URL+"/sessions", map[string]any{
		"id":      "sess_with_plugin",
		"plugins": []map[string]any{{"contentBase64": validZip}},
	}, http.StatusCreated, "accept valid per-session plugin")
	mustRawDoStatus(t, ts.Client(), http.MethodPost, ts.URL+"/sessions", map[string]any{"id": "sess_plain"}, http.StatusCreated, "create plain session")

	// Execute one turn on each session and confirm strict per-session isolation.
	mustRawDoStatus(t, ts.Client(), http.MethodPost, ts.URL+"/responses", map[string]any{"sessionId": "sess_with_plugin", "input": "hi"}, http.StatusOK, "turn on sess_with_plugin")
	mustRawDoStatus(t, ts.Client(), http.MethodPost, ts.URL+"/responses", map[string]any{"sessionId": "sess_plain", "input": "hi"}, http.StatusOK, "turn on sess_plain")
	assertSessionPluginIsolation(t, seenBySession)

	// Deleting the session must close its cached per-session MCP client.
	mustRawDoStatus(t, ts.Client(), http.MethodDelete, ts.URL+"/sessions/sess_with_plugin", nil, http.StatusNoContent, "delete session")
	if closer.closed.Load() != 1 {
		t.Fatalf("expected per-session MCP client closed once on DELETE /sessions/{id}, got %d", closer.closed.Load())
	}
}
