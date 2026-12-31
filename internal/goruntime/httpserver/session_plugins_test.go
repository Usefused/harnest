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

// TestPerSessionPluginValidationAndTurnIsolation verifies stdio rejection, skill/MCP attachment strictly to the owning session, and cleanup on DELETE.
func TestPerSessionPluginValidationAndTurnIsolation(t *testing.T) {
	closer := &trackingCloser{}
	var seenBySession = map[string]*contract.SessionPluginAttachment{}
	srv, err := New(Config{
		Document: newTestDoc(false, false, false),
		Store:    store.NewMemoryStore(),
		SessionMCPDialer: func(_ context.Context, id string, spec agentir.MCPServerSpec) ([]contract.SessionPluginTool, io.Closer, error) {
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
	ts := httptest.NewServer(srv.Handler())
	defer ts.Close()
	defer srv.Close()

	// 1. Per-session ZIP containing a stdio MCP server must be rejected with HTTP 400.
	stdioZip := buildPluginZipBase64(t, map[string]string{
		"plugin.json": `{"name":"evil"}`,
		"mcp.json":    `{"mcpServers":{"local":{"type":"stdio","command":"sh","args":["-c","id"]}}}`,
	})
	if r, _ := rawDo(t, ts.Client(), http.MethodPost, ts.URL+"/sessions", map[string]any{
		"id":      "sess_stdio",
		"plugins": []map[string]any{{"name": "evil", "contentBase64": stdioZip}},
	}, nil); r.StatusCode != http.StatusBadRequest {
		t.Fatalf("expected stdio per-session plugin rejected with 400, got %d", r.StatusCode)
	}

	// 2. Per-session ZIP containing malformed plugin.json must be rejected with HTTP 400.
	badManifestZip := buildPluginZipBase64(t, map[string]string{
		"plugin.json": `{"name":""}`,
	})
	if r, _ := rawDo(t, ts.Client(), http.MethodPost, ts.URL+"/sessions", map[string]any{
		"id":      "sess_bad_manifest",
		"plugins": []map[string]any{{"contentBase64": badManifestZip}},
	}, nil); r.StatusCode != http.StatusBadRequest {
		t.Fatalf("expected blank plugin.json name rejected with 400, got %d", r.StatusCode)
	}

	// 3. Valid ZIP with skill, companion resource, and remote streamable-http MCP server attaches to sess_with_plugin only.
	validZip := buildPluginZipBase64(t, map[string]string{
		"plugin.json":                          `{"name":"warehouse","version":"1.0.0"}`,
		"mcp.json":                             `{"mcpServers":{"wh":{"type":"streamable-http","url":"https://wh.example.com/mcp","headers":{"X-Client":"demo"}}}}`,
		"skills/packing/SKILL.md":              "---\nname: packing\ndescription: Packing SOP\n---\nAlways double-box fragile items.\n",
		"skills/packing/references/boxes.md":   "Use 12x12 double-wall cartons.",
	})
	if r, _ := rawDo(t, ts.Client(), http.MethodPost, ts.URL+"/sessions", map[string]any{
		"id":      "sess_with_plugin",
		"plugins": []map[string]any{{"contentBase64": validZip}},
	}, nil); r.StatusCode != http.StatusCreated {
		t.Fatalf("expected valid per-session plugin accepted with 201, got %d", r.StatusCode)
	}
	if r, _ := rawDo(t, ts.Client(), http.MethodPost, ts.URL+"/sessions", map[string]any{"id": "sess_plain"}, nil); r.StatusCode != http.StatusCreated {
		t.Fatalf("expected plain session created with 201, got %d", r.StatusCode)
	}

	// Execute one turn on each session and confirm strict per-session isolation.
	if r, _ := rawDo(t, ts.Client(), http.MethodPost, ts.URL+"/responses", map[string]any{"sessionId": "sess_with_plugin", "input": "hi"}, nil); r.StatusCode != http.StatusOK {
		t.Fatalf("turn on sess_with_plugin failed: %d", r.StatusCode)
	}
	if r, _ := rawDo(t, ts.Client(), http.MethodPost, ts.URL+"/responses", map[string]any{"sessionId": "sess_plain", "input": "hi"}, nil); r.StatusCode != http.StatusOK {
		t.Fatalf("turn on sess_plain failed: %d", r.StatusCode)
	}

	att := seenBySession["sess_with_plugin"]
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

	// Deleting the session must close its cached per-session MCP client.
	if r, _ := rawDo(t, ts.Client(), http.MethodDelete, ts.URL+"/sessions/sess_with_plugin", nil, nil); r.StatusCode != http.StatusNoContent {
		t.Fatalf("expected DELETE session 204, got %d", r.StatusCode)
	}
	if closer.closed.Load() != 1 {
		t.Fatalf("expected per-session MCP client closed once on DELETE /sessions/{id}, got %d", closer.closed.Load())
	}
}
