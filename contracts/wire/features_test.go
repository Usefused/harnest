// Assets, feedback ETag/If-Match, online evals, /live WS, /agui, A2A, OpenAPI, and limits tests (WIRE-020..WIRE-028).
package wire

import (
	"bytes"
	"encoding/json"
	"io"
	"net/http"
	"net/url"
	"strings"
	"testing"
	"time"

	"harnest.dev/harnest/contracts/engine"
	"harnest.dev/harnest/contracts/fakellm"
)

// jsonUnmarshal wraps json.Unmarshal for reuse across test helpers.
func jsonUnmarshal(raw []byte, out any) error {
	return json.Unmarshal(raw, out)
}

// TestWIRE020_SessionAssets verifies upload, HEAD, GET, Range, and DELETE on session assets (v0.5.1 _http/routes_assets.py).
func TestWIRE020_SessionAssets(t *testing.T) {
	eng, _ := core(t, fakellm.Text("ok"))
	sid := newSession(t, eng)
	payload := []byte("0123456789abcdef")
	assetID := uploadAsset(t, eng, sid, payload)
	assetPath := "/sessions/" + sid + "/assets/" + assetID
	verifyAssetRoundTrip(t, eng, assetPath, payload)
}

// uploadAsset posts raw bytes to POST /sessions/{sid}/assets and returns the assigned asset ID.
func uploadAsset(t *testing.T, eng *engine.Engine, sid string, payload []byte) string {
	t.Helper()
	req, _ := http.NewRequest(http.MethodPost, eng.URL("/sessions/"+sid+"/assets"), bytes.NewReader(payload))
	req.Header.Set("Content-Type", "application/octet-stream")
	req.Header.Set("X-Asset-Filename", "sample.bin")
	resp, err := eng.Client.Do(req)
	// Surface transport failures directly.
	if err != nil {
		t.Fatalf("POST asset failed: %v", err)
	}
	raw, _ := io.ReadAll(resp.Body)
	_ = resp.Body.Close()
	// Upload must return HTTP 201 Created with an asset identifier.
	if resp.StatusCode != http.StatusCreated {
		t.Fatalf("POST /sessions/%s/assets status=%d want 201 body=%s", sid, resp.StatusCode, string(raw))
	}
	var created map[string]any
	_ = json.Unmarshal(raw, &created)
	assetID, _ := created["id"].(string)
	if assetID == "" {
		assetID, _ = created["assetId"].(string)
	}
	if assetID == "" {
		t.Fatalf("POST asset missing id: %+v", created)
	}
	return assetID
}

// verifyAssetRoundTrip checks HEAD, full GET, byte-range 206, DELETE 204, and post-delete 404.
func verifyAssetRoundTrip(t *testing.T, eng *engine.Engine, assetPath string, payload []byte) {
	t.Helper()
	headResp, _ := doHTTP(t, eng, http.MethodHead, assetPath, nil, nil)
	if headResp.StatusCode != http.StatusOK {
		t.Fatalf("HEAD %s status=%d want 200", assetPath, headResp.StatusCode)
	}
	getResp, getRaw := doHTTP(t, eng, http.MethodGet, assetPath, nil, nil)
	if getResp.StatusCode != http.StatusOK || !bytes.Equal(getRaw, payload) {
		t.Fatalf("GET %s status=%d body=%q want %q", assetPath, getResp.StatusCode, getRaw, payload)
	}
	rangeResp, rangeRaw := doHTTP(t, eng, http.MethodGet, assetPath, nil, map[string]string{"Range": "bytes=2-5"})
	if rangeResp.StatusCode != http.StatusPartialContent || string(rangeRaw) != "2345" {
		t.Fatalf("Range GET %s status=%d body=%q want 206 '2345'", assetPath, rangeResp.StatusCode, rangeRaw)
	}
	delResp, _ := doHTTP(t, eng, http.MethodDelete, assetPath, nil, nil)
	if delResp.StatusCode != http.StatusNoContent {
		t.Fatalf("DELETE %s status=%d want 204", assetPath, delResp.StatusCode)
	}
	afterResp, _ := doHTTP(t, eng, http.MethodGet, assetPath, nil, nil)
	if afterResp.StatusCode != http.StatusNotFound {
		t.Fatalf("GET deleted asset status=%d want 404", afterResp.StatusCode)
	}
}

// TestWIRE021_FeedbackETagAndIfMatch verifies feedback GET/PUT/If-Match/Origin/batch/DELETE (v0.5.1 feedback_http.py).
func TestWIRE021_FeedbackETagAndIfMatch(t *testing.T) {
	eng, _ := core(t, fakellm.Text("rate me"))
	res := postResponse(t, eng, map[string]any{"input": "please rate"})
	rid, _ := res["id"].(string)
	sid, _ := res["sessionId"].(string)
	path := "/responses/" + rid + "/feedback?sessionId=" + sid
	initResp, initRaw := doHTTP(t, eng, http.MethodGet, path, nil, nil)
	if initResp.StatusCode != http.StatusOK || initResp.Header.Get("ETag") != `"0"` {
		t.Fatalf("GET feedback status=%d ETag=%q want 200 \"0\" body=%s", initResp.StatusCode, initResp.Header.Get("ETag"), string(initRaw))
	}
	vote := map[string]any{"rating": "negative", "reason": "incomplete"}
	putResp, putRaw := doHTTP(t, eng, http.MethodPut, path, vote, map[string]string{"If-Match": `"0"`})
	if putResp.StatusCode != http.StatusOK || putResp.Header.Get("ETag") != `"1"` {
		t.Fatalf("PUT feedback status=%d ETag=%q want 200 \"1\" body=%s", putResp.StatusCode, putResp.Header.Get("ETag"), string(putRaw))
	}
	staleResp, _ := doHTTP(t, eng, http.MethodDelete, path, nil, map[string]string{"If-Match": `"0"`})
	if staleResp.StatusCode != http.StatusPreconditionFailed {
		t.Fatalf("stale If-Match DELETE status=%d want 412", staleResp.StatusCode)
	}
	originResp, _ := doHTTP(t, eng, http.MethodPut, path, vote, map[string]string{"Origin": "https://other.example"})
	if originResp.StatusCode != http.StatusForbidden {
		t.Fatalf("cross-origin PUT feedback status=%d want 403", originResp.StatusCode)
	}
	batch := doJSON(t, eng, http.MethodGet, "/sessions/"+sid+"/feedback?responseId="+rid, nil, http.StatusOK)
	if _, ok := batch[rid]; !ok {
		t.Fatalf("batch feedback missing %s: %+v", rid, batch)
	}
	delResp, _ := doHTTP(t, eng, http.MethodDelete, path, nil, nil)
	if delResp.StatusCode != http.StatusNoContent {
		t.Fatalf("DELETE feedback status=%d want 204", delResp.StatusCode)
	}
}

// TestWIRE022_OnlineEvaluations verifies HEAD|GET /evaluations/online contract (v0.5.1 _eval_online_http.py).
func TestWIRE022_OnlineEvaluations(t *testing.T) {
	eng, _ := core(t, fakellm.Text("ok"))
	headResp, _ := doHTTP(t, eng, http.MethodHead, "/evaluations/online", nil, nil)
	// Without an active online evaluation store, v0.5.1 unmounts the route (404); when mounted, it returns 200.
	if headResp.StatusCode != http.StatusOK && headResp.StatusCode != http.StatusNotFound {
		t.Fatalf("HEAD /evaluations/online status=%d want 200 or 404", headResp.StatusCode)
	}
	getResp, getRaw := doHTTP(t, eng, http.MethodGet, "/evaluations/online", nil, nil)
	if getResp.StatusCode != headResp.StatusCode {
		t.Fatalf("GET /evaluations/online status=%d mismatches HEAD status=%d body=%s", getResp.StatusCode, headResp.StatusCode, string(getRaw))
	}
}

// TestWIRE023_LiveWebSocket verifies /live connect -> response.create -> response.completed (v0.5.1 runtime_live.py).
func TestWIRE023_LiveWebSocket(t *testing.T) {
	eng, _ := core(t, fakellm.Text("live hello"))
	ws, err := dialWS(eng.BaseURL, "/live")
	if err != nil {
		t.Fatalf("dial /live WebSocket failed: %v", err)
	}
	defer ws.close()
	if err := ws.writeJSON(map[string]any{"type": "connect"}); err != nil {
		t.Fatalf("send connect frame failed: %v", err)
	}
	connMsg, err := ws.readJSON(5 * time.Second)
	if err != nil || connMsg["type"] != "session.connected" {
		t.Fatalf("expected session.connected, got msg=%+v err=%v", connMsg, err)
	}
	if err := ws.writeJSON(map[string]any{"type": "response.create", "input": "ping live"}); err != nil {
		t.Fatalf("send response.create failed: %v", err)
	}
	sawCompleted := false
	for i := 0; i < 64; i++ {
		frame, err := ws.readJSON(10 * time.Second)
		if err != nil {
			t.Fatalf("read /live frame failed: %v", err)
		}
		if frame["type"] == "response.completed" {
			sawCompleted = true
			break
		}
	}
	if !sawCompleted {
		t.Fatalf("/live stream did not deliver response.completed")
	}
	_ = ws.writeJSON(map[string]any{"type": "session.close"})
}

// TestWIRE024_AGUI verifies POST /agui streams RUN_STARTED through RUN_FINISHED (v0.5.1 runtime_agui.py).
func TestWIRE024_AGUI(t *testing.T) {
	eng, _ := core(t, fakellm.Text("agui hello"))
	resp, events := postSSE(t, eng, "/agui", map[string]any{
		"threadId": "thread_contract_1",
		"runId":    "run_contract_1",
		"messages": []map[string]any{
			{"id": "msg_1", "role": "user", "content": "hello agui"},
		},
	})
	if resp.StatusCode != http.StatusOK {
		t.Fatalf("POST /agui status=%d want 200", resp.StatusCode)
	}
	if ct := resp.Header.Get("Content-Type"); !strings.Contains(ct, "text/event-stream") {
		t.Fatalf("POST /agui Content-Type=%q want text/event-stream", ct)
	}
	if !hasSSEEvent(events, "RUN_STARTED") || !hasSSEEvent(events, "RUN_FINISHED") {
		t.Fatalf("POST /agui missing RUN_STARTED/RUN_FINISHED; saw=%v", sseEventNames(events))
	}
}

// TestWIRE025_A2ACardAndJSONRPC discovers the JSON-RPC path from the agent card and invokes message/send (v0.5.1 runtime_a2a.py).
func TestWIRE025_A2ACardAndJSONRPC(t *testing.T) {
	eng, _ := core(t, fakellm.Text("a2a hello"))
	card := doJSON(t, eng, http.MethodGet, "/.well-known/agent-card.json", nil, http.StatusOK)
	rpcPath := findJSONRPCPath(card)
	if rpcPath == "" {
		t.Fatalf("agent card missing JSONRPC supportedInterfaces entry: %+v", card)
	}
	rpcRespRaw, rpcRaw := doHTTP(t, eng, http.MethodPost, rpcPath, map[string]any{
		"jsonrpc": "2.0",
		"id":      "rpc_1",
		"method":  "SendMessage",
		"params": map[string]any{
			"message": map[string]any{
				"messageId": "m_1",
				"role":      "ROLE_USER",
				"parts":     []map[string]any{{"text": "hello a2a"}},
			},
		},
	}, map[string]string{"A2A-Version": "1.0"})
	if rpcRespRaw.StatusCode != http.StatusOK {
		t.Fatalf("A2A %s status=%d want 200 body=%s", rpcPath, rpcRespRaw.StatusCode, string(rpcRaw))
	}
	var rpcResp map[string]any
	if err := json.Unmarshal(rpcRaw, &rpcResp); err != nil {
		t.Fatalf("A2A %s invalid JSON: %v body=%s", rpcPath, err, string(rpcRaw))
	}
	// Confirm JSON-RPC envelope carries a result object instead of a protocol error.
	if rpcResp["jsonrpc"] != "2.0" || rpcResp["result"] == nil {
		t.Fatalf("A2A %s unexpected JSON-RPC reply: %+v", rpcPath, rpcResp)
	}
}

// findJSONRPCPath extracts the path portion of the first JSONRPC supportedInterface URL.
func findJSONRPCPath(card map[string]any) string {
	ifaces, ok := card["supportedInterfaces"].([]any)
	if !ok {
		return ""
	}
	for _, raw := range ifaces {
		m, ok := raw.(map[string]any)
		if !ok {
			continue
		}
		binding, _ := m["protocolBinding"].(string)
		if strings.ToUpper(binding) != "JSONRPC" {
			continue
		}
		rawURL, _ := m["url"].(string)
		if u, err := url.Parse(rawURL); err == nil && u.Path != "" {
			return u.Path
		}
	}
	return ""
}

// TestWIRE026_OpenAPIEnabled verifies /openapi.json, /openapi.yaml, and /docs when enabled (v0.5.1 runtime_openapi.py).
func TestWIRE026_OpenAPIEnabled(t *testing.T) {
	eng, _ := core(t, fakellm.Text("ok"))
	doc := doJSON(t, eng, http.MethodGet, "/openapi.json", nil, http.StatusOK)
	if doc["openapi"] == nil || doc["paths"] == nil {
		t.Fatalf("GET /openapi.json missing openapi/paths: %+v", doc)
	}
	for _, path := range []string{"/openapi.yaml", "/docs"} {
		resp, raw := doHTTP(t, eng, http.MethodGet, path, nil, nil)
		if resp.StatusCode != http.StatusOK || len(raw) == 0 {
			t.Fatalf("GET %s status=%d len=%d want 200 non-empty", path, resp.StatusCode, len(raw))
		}
	}
	if !eng.Capabilities.OpenAPI {
		t.Fatalf("expected /agent to advertise openapi endpoint when enabled")
	}
}

// TestWIRE027_OpenAPIDisabled verifies OpenAPI routes and /agent advertisement are suppressed when disabled (v0.5.1 _http/routes_meta.py).
func TestWIRE027_OpenAPIDisabled(t *testing.T) {
	fake := fakellm.Start(fakellm.Text("ok"))
	defer fake.Close()
	eng := engine.Start(t, engine.Spec{Fixture: "no-openapi", FakeLLM: fake})
	resp, _ := doHTTP(t, eng, http.MethodGet, "/openapi.json", nil, nil)
	if resp.StatusCode != http.StatusNotFound {
		t.Fatalf("GET /openapi.json with openapi:false status=%d want 404", resp.StatusCode)
	}
	if eng.Capabilities.OpenAPI {
		t.Fatalf("/agent advertised openapi despite server.openapi: false: %+v", eng.Capabilities.Endpoints)
	}
}

// TestWIRE028_LimitsAndErrors verifies maxRequestBytes 413, malformed JSON 400/422, and 404 error shapes (v0.5.1 _http/middleware.py).
func TestWIRE028_LimitsAndErrors(t *testing.T) {
	eng, _ := core(t, fakellm.Text("ok"))
	oversized := `{"input":"` + strings.Repeat("x", 70*1024) + `"}`
	bigResp, bigRaw := doHTTP(t, eng, http.MethodPost, "/responses", oversized, nil)
	if bigResp.StatusCode != http.StatusRequestEntityTooLarge {
		t.Fatalf("oversized body status=%d want 413 body=%s", bigResp.StatusCode, string(bigRaw))
	}
	assertErrorBody(t, bigRaw, "oversized body")
	badResp, badRaw := doHTTP(t, eng, http.MethodPost, "/responses", "{not-json", nil)
	if badResp.StatusCode != http.StatusBadRequest && badResp.StatusCode != http.StatusUnprocessableEntity {
		t.Fatalf("invalid JSON status=%d want 400/422 body=%s", badResp.StatusCode, string(badRaw))
	}
	assertErrorBody(t, badRaw, "invalid JSON")
	missResp, missRaw := doHTTP(t, eng, http.MethodGet, "/does-not-exist", nil, nil)
	if missResp.StatusCode != http.StatusNotFound {
		t.Fatalf("unknown route status=%d want 404 body=%s", missResp.StatusCode, string(missRaw))
	}
	assertErrorBody(t, missRaw, "unknown route")
}
