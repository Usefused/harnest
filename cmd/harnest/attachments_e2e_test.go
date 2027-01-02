// Package main verifies that a compiled Python tool can read native HTTP file attachments by ID.
package main

import (
	"bytes"
	"encoding/base64"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"path/filepath"
	"strings"
	"testing"

	"harnest.dev/harnest/contracts/fakellm"
)

// TestNativeToolAttachments drives a real worker through upload, chat, asset.get, and tool result delivery.
func TestNativeToolAttachments(t *testing.T) {
	t.Setenv("HARNEST_PYTHON", findTestPython(t))
	t.Setenv("PYTHONDONTWRITEBYTECODE", "1")
	model := fakellm.Start(fakellm.Script{Func: requestAttachedFile})
	t.Cleanup(model.Close)
	dir := t.TempDir()
	writePolyglotAgentCardAndConfig(t, dir, "attachments", model.URL(), "")
	writeE2EFile(t, filepath.Join(dir, "instructions.md"), "Read a CSV with the provided tool.", 0644)
	writeE2EFile(t, filepath.Join(dir, "tools", "inspect_csv.py"), `"""Inspect CSV attachments through the active unit context."""
import base64
from harnest.sdk import UnitContext, tool

@tool
async def inspect_csv(ctx: UnitContext, asset_id: str) -> str:
    """Return the filename and last CSV cell only."""
    record = await ctx.assets.get(asset_id)
    data = base64.b64decode(record["data_base64"]).decode()
    return record["filename"] + "=" + data.strip().split(",")[-1]
`, 0644)
	rt := compileAndStartPolyglotRuntime(t, dir)
	handler := rt.Server.Handler()
	// Exercise both an ordinary session asset and a turn-local file without persistent storage.
	for _, sid := range []string{"uploaded", "inline"} {
		model.Reset()
		checkCSVTurn(t, handler, model, sid)
	}
}

// requestAttachedFile derives the tool argument solely from what the provider actually received.
func requestAttachedFile(req fakellm.Request) (fakellm.Turn, bool) {
	// Return a terminal reply after the real worker has produced a result.
	if len(req.ToolResults()) > 0 {
		return fakellm.Reply("read"), true
	}
	_, tail, ok := strings.Cut(req.LastUser(), "[asset_ref id=")
	// Never supply a file ID from the test harness when the agent failed to send one.
	if !ok {
		return fakellm.Reply("no attachment"), true
	}
	id, _, _ := strings.Cut(tail, " ")
	args, _ := json.Marshal(map[string]string{"asset_id": id})
	return fakellm.Call("read_csv", "inspect_csv", string(args)), true
}

// checkCSVTurn ensures only metadata and an intentional tool result reach the provider.
func checkCSVTurn(t *testing.T, handler http.Handler, model *fakellm.Server, sid string) {
	t.Helper()
	data := []byte("fruit,count\nclementines,37\n")
	encoded := base64.StdEncoding.EncodeToString(data)
	postAttachmentRequest(t, handler, "/sessions", "application/json", []byte(`{"id":"`+sid+`"}`), http.StatusCreated)
	part := map[string]any{"type": "file", "filename": "orders.csv", "mediaType": "text/csv"}
	// The upload supplies a persistent ID. Inline input must be accessible only during this invocation.
	if sid == "uploaded" {
		upload := postAttachmentRequest(t, handler, "/sessions/"+sid+"/assets", "text/csv", data, http.StatusCreated)
		part["assetId"] = upload["assetId"]
	} else {
		part["data"] = encoded
	}
	body, _ := json.Marshal(map[string]any{"input": []any{part}, "sessionId": sid})
	postAttachmentRequest(t, handler, "/responses", "application/json", body, http.StatusOK)
	calls := model.Requests()
	// The model sees a trusted filename and the one cell the tool decided to return.
	if len(calls) != 2 || !strings.Contains(strings.Join(calls[1].ToolResults(), " "), "orders.csv=37") {
		t.Fatalf("%s file did not reach the worker and return a result (%d calls)", sid, len(calls))
	}
	// Neither the CSV nor its transport encoding is model input.
	for _, call := range calls {
		// Check the first prompt and the tool follow-up separately.
		if bytes.Contains(call.Raw, []byte("clementines")) || bytes.Contains(call.Raw, []byte(encoded)) {
			t.Fatalf("%s file bytes leaked to the provider", sid)
		}
	}
	_, tail, _ := strings.Cut(calls[0].LastUser(), "[asset_ref id=")
	id, _, _ := strings.Cut(tail, " ")
	rec := httptest.NewRecorder()
	handler.ServeHTTP(rec, httptest.NewRequest(http.MethodGet, "/sessions/"+sid+"/assets/"+id, nil))
	// An inline callback reference must never become a persistent HTTP download.
	if rec.Code != map[string]int{"inline": http.StatusNotFound, "uploaded": http.StatusOK}[sid] {
		t.Fatalf("%s asset download status %d", sid, rec.Code)
	}
}

// postAttachmentRequest submits a raw upload or JSON body through the real native server handler.
func postAttachmentRequest(t *testing.T, handler http.Handler, path, media string, data []byte, want int) map[string]any {
	t.Helper()
	req := httptest.NewRequest(http.MethodPost, path, bytes.NewReader(data))
	req.Header.Set("Content-Type", media)
	// Supply the API client's filename header only on the raw upload.
	if media == "text/csv" {
		req.Header.Set("X-Asset-Filename", "orders.csv")
	}
	rec := httptest.NewRecorder()
	handler.ServeHTTP(rec, req)
	var body map[string]any
	// Avoid dumping raw attachment data into test output on a failure.
	if rec.Code != want || json.Unmarshal(rec.Body.Bytes(), &body) != nil {
		t.Fatalf("POST %s status=%d expected JSON with status %d", path, rec.Code, want)
	}
	return body
}
