// Package httpserver exposes the native Go HTTP, SSE, A2A, and AG-UI runtime endpoints.
package httpserver

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"harnest.dev/harnest/internal/agentir"
	"harnest.dev/harnest/internal/goruntime/contract"
	"harnest.dev/harnest/internal/goruntime/store"
)

// fakeRunnable implements contract.Runnable for HTTP server route tests.
type fakeRunnable struct {
	runFn    func(ctx context.Context, req contract.RunRequest, emit contract.EmitFunc) (contract.RunResult, error)
	resumeFn func(ctx context.Context, req contract.ResumeRequest, emit contract.EmitFunc) (contract.RunResult, error)
}

// Run delegates to runFn.
func (f *fakeRunnable) Run(ctx context.Context, req contract.RunRequest, emit contract.EmitFunc) (contract.RunResult, error) {
	return f.runFn(ctx, req, emit)
}

// Resume delegates to resumeFn.
func (f *fakeRunnable) Resume(ctx context.Context, req contract.ResumeRequest, emit contract.EmitFunc) (contract.RunResult, error) {
	return f.resumeFn(ctx, req, emit)
}

// newTestDoc builds a minimal validated IR Document with configurable server and telemetry flags.
func newTestDoc(a2a, agui, telemetry bool) *agentir.Document {
	desc := "Test Fused Agent"
	return &agentir.Document{
		APIVersion: agentir.APIVersion,
		Metadata:   agentir.Metadata{Name: "test_agent", Description: &desc},
		Entrypoint: agentir.Entrypoint{Kind: "agent", ID: "main"},
		Runtime: agentir.RuntimeSpec{
			Server:    agentir.ServerRuntimeSpec{A2A: a2a, AGUI: agui},
			Telemetry: agentir.TelemetryRuntimeSpec{Enabled: telemetry},
			Python:    agentir.PythonRuntimeSpec{Packaging: "none"},
		},
	}
}

// TestCoreRoutesAndDisabledProtocols verifies /healthz, /agent, /sessions CRUD, and 404 for disabled A2A/AG-UI.
func TestCoreRoutesAndDisabledProtocols(t *testing.T) {
	srv, err := New(Config{
		Document: newTestDoc(false, false, false),
		Store:    store.NewMemoryStore(),
		Runnable: &fakeRunnable{runFn: func(_ context.Context, _ contract.RunRequest, _ contract.EmitFunc) (contract.RunResult, error) {
			return contract.RunResult{Status: contract.StatusDone, Text: "ok"}, nil
		}},
	})
	if err != nil {
		t.Fatalf("New server: %v", err)
	}
	ts := httptest.NewServer(srv.Handler())
	defer ts.Close()

	assertStatusAndBody(t, ts.Client(), http.MethodGet, ts.URL+"/healthz", nil, http.StatusOK, "ok")
	assertStatusAndBody(t, ts.Client(), http.MethodGet, ts.URL+"/.well-known/agent-card.json", nil, http.StatusNotFound, "")
	assertStatusAndBody(t, ts.Client(), http.MethodPost, ts.URL+"/ag-ui", map[string]any{"input": "hi"}, http.StatusNotFound, "")
	assertSessionCRUD(t, ts.Client(), ts.URL)
}

// assertSessionCRUD exercises POST, GET, PATCH, and DELETE on /sessions.
func assertSessionCRUD(t *testing.T, hc *http.Client, baseURL string) {
	t.Helper()
	assertStatusAndBody(t, hc, http.MethodPost, baseURL+"/sessions", map[string]any{"id": "s1", "state": map[string]any{"a": 1}}, http.StatusCreated, "s1")
	assertStatusAndBody(t, hc, http.MethodGet, baseURL+"/sessions/s1", nil, http.StatusOK, "s1")
	assertStatusAndBody(t, hc, http.MethodPatch, baseURL+"/sessions/s1", map[string]any{"stateDelta": map[string]any{"b": 2}}, http.StatusOK, "s1")
	assertStatusAndBody(t, hc, http.MethodDelete, baseURL+"/sessions/s1", nil, http.StatusNoContent, "")
	assertStatusAndBody(t, hc, http.MethodGet, baseURL+"/sessions/s1", nil, http.StatusNotFound, "")
}

// TestResponsesStreamingAndResume verifies sync JSON, SSE streaming, and approval resume.
func TestResponsesStreamingAndResume(t *testing.T) {
	srv, _ := New(Config{
		Document: newTestDoc(false, false, true),
		Store:    store.NewMemoryStore(),
		Runnable: &fakeRunnable{
			runFn: func(_ context.Context, req contract.RunRequest, emit contract.EmitFunc) (contract.RunResult, error) {
				if req.Input == "need_approval" {
					return contract.RunResult{
						Status: contract.StatusSuspended,
						Suspend: &contract.SuspendInfo{
							Reason:         "approval",
							ContinuationID: "apr_1",
							Message:        "Confirm?",
						},
					}, nil
				}
				if emit != nil {
					emit(contract.StreamEvent{Type: "text.delta", Data: map[string]any{"text": "hi "}})
					emit(contract.StreamEvent{Type: "text.delta", Data: map[string]any{"text": "there"}})
				}
				return contract.RunResult{Status: contract.StatusDone, Text: "hi there"}, nil
			},
			resumeFn: func(_ context.Context, req contract.ResumeRequest, _ contract.EmitFunc) (contract.RunResult, error) {
				return contract.RunResult{Status: contract.StatusDone, Text: "resumed:" + req.ContinuationID}, nil
			},
		},
	})
	ts := httptest.NewServer(srv.Handler())
	defer ts.Close()

	// Check telemetry traceparent header propagation + SSE stream.
	sseResp := postRaw(t, ts.Client(), ts.URL+"/responses", map[string]any{"input": "hello", "stream": true})
	defer sseResp.Body.Close()
	if sseResp.Header.Get("traceparent") == "" {
		t.Fatalf("expected traceparent response header")
	}
	rawSSE, _ := io.ReadAll(sseResp.Body)
	if !strings.Contains(string(rawSSE), "response.text.delta") || !strings.Contains(string(rawSSE), "response.completed") {
		t.Fatalf("unexpected SSE output: %s", rawSSE)
	}

	// Check suspend + approval resume flow.
	susBody := assertStatusAndBody(t, ts.Client(), http.MethodPost, ts.URL+"/responses", map[string]any{"input": "need_approval"}, http.StatusOK, "requires_action")
	if !strings.Contains(susBody, "apr_1") {
		t.Fatalf("expected continuation ID in suspend response: %s", susBody)
	}
	assertStatusAndBody(t, ts.Client(), http.MethodPost, ts.URL+"/approvals/apr_1", map[string]any{"approved": true}, http.StatusOK, "resumed:apr_1")
}

// TestOptInA2AAGUIAndAuth verifies opt-in A2A/AG-UI routes and bearer AuthFunc enforcement.
func TestOptInA2AAGUIAndAuth(t *testing.T) {
	srv, _ := New(Config{
		Document: newTestDoc(true, true, false),
		Store:    store.NewMemoryStore(),
		Auth: func(r *http.Request) (contract.Principal, error) {
			if r.Header.Get("Authorization") != "Bearer secret" {
				return contract.Principal{}, fmt.Errorf("unauthorized")
			}
			return contract.Principal{UserID: "alice"}, nil
		},
		Runnable: &fakeRunnable{
			runFn: func(_ context.Context, _ contract.RunRequest, emit contract.EmitFunc) (contract.RunResult, error) {
				if emit != nil {
					emit(contract.StreamEvent{Type: "text.delta", Data: map[string]any{"text": "agui-ok"}})
				}
				return contract.RunResult{Status: contract.StatusDone, Text: "a2a-ok"}, nil
			},
		},
	})
	ts := httptest.NewServer(srv.Handler())
	defer ts.Close()

	// Unauthenticated request to /agent must return 401.
	assertStatusAndBody(t, ts.Client(), http.MethodGet, ts.URL+"/agent", nil, http.StatusUnauthorized, "")

	// Authenticated A2A card + RPC + AG-UI SSE.
	req, _ := http.NewRequest(http.MethodGet, ts.URL+"/.well-known/agent-card.json", nil)
	req.Header.Set("Authorization", "Bearer secret")
	resp, err := ts.Client().Do(req)
	if err != nil || resp.StatusCode != http.StatusOK {
		t.Fatalf("agent-card failed: %v", err)
	}
	_ = resp.Body.Close()

	a2aReq := map[string]any{
		"jsonrpc": "2.0",
		"id":      1,
		"method":  "message/send",
		"params":  map[string]any{"message": map[string]any{"parts": []map[string]any{{"text": "ping"}}}},
	}
	a2aBody := doAuthedJSON(t, ts.Client(), ts.URL+"/a2a", "Bearer secret", a2aReq)
	if !strings.Contains(a2aBody, "a2a-ok") {
		t.Fatalf("unexpected A2A response: %s", a2aBody)
	}
	aguiBody := doAuthedJSON(t, ts.Client(), ts.URL+"/ag-ui", "Bearer secret", map[string]any{
		"threadId": "t1",
		"runId":    "r1",
		"messages": []map[string]any{{"role": "user", "content": "hi"}},
	})
	if !strings.Contains(aguiBody, "RUN_STARTED") || !strings.Contains(aguiBody, "agui-ok") || !strings.Contains(aguiBody, "RUN_FINISHED") {
		t.Fatalf("unexpected AG-UI stream: %s", aguiBody)
	}
}

// assertStatusAndBody performs a JSON HTTP call and checks expected status code and substring.
func assertStatusAndBody(t *testing.T, hc *http.Client, method, url string, body any, wantStatus int, wantSubstr string) string {
	t.Helper()
	var rdr io.Reader
	if body != nil {
		raw, _ := json.Marshal(body)
		rdr = bytes.NewReader(raw)
	}
	req, _ := http.NewRequest(method, url, rdr)
	if body != nil {
		req.Header.Set("Content-Type", "application/json")
	}
	resp, err := hc.Do(req)
	if err != nil {
		t.Fatalf("%s %s error: %v", method, url, err)
	}
	defer resp.Body.Close()
	rawResp, _ := io.ReadAll(resp.Body)
	if resp.StatusCode != wantStatus {
		t.Fatalf("%s %s status=%d want=%d body=%s", method, url, resp.StatusCode, wantStatus, rawResp)
	}
	if wantSubstr != "" && !strings.Contains(string(rawResp), wantSubstr) {
		t.Fatalf("%s %s body=%s missing %q", method, url, rawResp, wantSubstr)
	}
	return string(rawResp)
}

// postRaw sends an authenticated or unauthenticated POST JSON request and returns the open response.
func postRaw(t *testing.T, hc *http.Client, url string, body any) *http.Response {
	t.Helper()
	raw, _ := json.Marshal(body)
	req, _ := http.NewRequest(http.MethodPost, url, bytes.NewReader(raw))
	req.Header.Set("Content-Type", "application/json")
	resp, err := hc.Do(req)
	if err != nil {
		t.Fatalf("POST %s: %v", url, err)
	}
	return resp
}

// doAuthedJSON sends an authenticated POST JSON request and returns the response body string.
func doAuthedJSON(t *testing.T, hc *http.Client, url, auth string, body any) string {
	t.Helper()
	raw, _ := json.Marshal(body)
	req, _ := http.NewRequest(http.MethodPost, url, bytes.NewReader(raw))
	req.Header.Set("Content-Type", "application/json")
	req.Header.Set("Authorization", auth)
	resp, err := hc.Do(req)
	if err != nil {
		t.Fatalf("POST %s: %v", url, err)
	}
	defer resp.Body.Close()
	b, _ := io.ReadAll(resp.Body)
	return string(b)
}
