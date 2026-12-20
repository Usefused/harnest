// Playground HTML, static assets, reload generation, traces, and /_harnest/* surface tests (WIRE-029..WIRE-031).
package wire

import (
	"encoding/json"
	"net/http"
	"strings"
	"testing"

	"harnest.dev/harnest/contracts/engine"
	"harnest.dev/harnest/contracts/fakellm"
)

// TestWIRE029_PlaygroundRootAndStatic verifies GET /, static assets, and dotfile/traversal guards (v0.5.1 playground.py).
func TestWIRE029_PlaygroundRootAndStatic(t *testing.T) {
	eng, _ := core(t, fakellm.Text("ok"))
	rootResp, rootRaw := doHTTP(t, eng, http.MethodGet, "/", nil, nil)
	if rootResp.StatusCode != http.StatusOK || !strings.Contains(string(rootRaw), "<html") {
		t.Fatalf("GET / status=%d missing HTML document", rootResp.StatusCode)
	}
	if cc := rootResp.Header.Get("Cache-Control"); cc != "no-store" {
		t.Fatalf("GET / Cache-Control=%q want no-store", cc)
	}
	assertPlaygroundAsset(t, eng, "/_harnest/playground.js", "javascript")
	assertPlaygroundAsset(t, eng, "/_harnest/playground.css", "text/css")
	// Hidden files and path traversal attempts must never be served.
	for _, bad := range []string{"/_harnest/.secret", "/_harnest/%2e%2e/index.html"} {
		resp, _ := doHTTP(t, eng, http.MethodGet, bad, nil, nil)
		if resp.StatusCode != http.StatusNotFound {
			t.Fatalf("GET %s status=%d want 404", bad, resp.StatusCode)
		}
	}
}

// assertPlaygroundAsset verifies a static Playground asset responds 200 with expected Content-Type.
func assertPlaygroundAsset(t *testing.T, eng *engine.Engine, path, wantType string) {
	t.Helper()
	resp, raw := doHTTP(t, eng, http.MethodGet, path, nil, nil)
	// Require non-empty body and matching MIME substring.
	if resp.StatusCode != http.StatusOK || !strings.Contains(resp.Header.Get("Content-Type"), wantType) || len(raw) == 0 {
		t.Fatalf("GET %s status=%d ct=%q len=%d want 200 %s non-empty", path, resp.StatusCode, resp.Header.Get("Content-Type"), len(raw), wantType)
	}
}

// TestWIRE030_PlaygroundGenerationAndTraces verifies generation token matching and trace capture (v0.5.1 playground_trace.py).
func TestWIRE030_PlaygroundGenerationAndTraces(t *testing.T) {
	eng, _ := core(t, fakellm.Text("traced reply"))
	_, rootRaw := doHTTP(t, eng, http.MethodGet, "/", nil, nil)
	genResp, genRaw := doHTTP(t, eng, http.MethodGet, "/_harnest/generation", nil, nil)
	gen := strings.TrimSpace(string(genRaw))
	if genResp.StatusCode != http.StatusOK || !strings.Contains(genResp.Header.Get("Content-Type"), "text/plain") {
		t.Fatalf("GET /_harnest/generation status=%d ct=%q body=%q", genResp.StatusCode, genResp.Header.Get("Content-Type"), gen)
	}
	// Reload builds inject data-reload-generation matching the plain-text endpoint; static builds omit both.
	if gen != "" && !strings.Contains(string(rootRaw), `data-reload-generation="`+gen+`"`) {
		t.Fatalf("index.html data-reload-generation did not match /_harnest/generation=%q", gen)
	}
	res := postResponse(t, eng, map[string]any{"input": "trace-me", "stream": false})
	sid, _ := res["sessionId"].(string)
	traces := doJSON(t, eng, http.MethodGet, "/_harnest/traces?sessionId="+sid, nil, http.StatusOK)
	list, _ := traces["traces"].([]any)
	if len(list) == 0 {
		t.Fatalf("expected >=1 trace for session %s, got %+v", sid, traces)
	}
	first, _ := list[0].(map[string]any)
	traceID, _ := first["id"].(string)
	// v0.5.1 playground_trace.py returns trace items keyed by "id".
	if traceID == "" {
		t.Fatalf("trace entry missing id: %+v", first)
	}
	detail := doJSON(t, eng, http.MethodGet, "/_harnest/traces/"+traceID, nil, http.StatusOK)
	if detail["status"] == nil {
		t.Fatalf("GET /_harnest/traces/%s missing status: %+v", traceID, detail)
	}
}

// TestWIRE031_PlaygroundSurfaceEndpoints checks /_harnest/{evals,work,authoring,studio,mcp,connectors} (v0.5.1 playground_*.py).
func TestWIRE031_PlaygroundSurfaceEndpoints(t *testing.T) {
	eng, _ := core(t, fakellm.Text("ok"))
	paths := []string{
		"/_harnest/evals",
		"/_harnest/work",
		"/_harnest/authoring",
		"/_harnest/studio",
		"/_harnest/mcp",
		"/_harnest/connectors",
	}
	for _, path := range paths {
		t.Run(strings.TrimPrefix(path, "/_harnest/"), func(t *testing.T) {
			resp, raw := doHTTP(t, eng, http.MethodGet, path, nil, nil)
			if resp.StatusCode != http.StatusOK {
				t.Fatalf("GET %s status=%d want 200 body=%s", path, resp.StatusCode, string(raw))
			}
			var payload map[string]any
			if err := json.Unmarshal(raw, &payload); err != nil {
				t.Fatalf("GET %s invalid JSON: %v body=%q", path, err, string(raw))
			}
		})
	}
}
