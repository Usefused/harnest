// Package httpserver tests cover wire contract fixes, server limits, auth ordering, A2A v1.0/HTTP+JSON,
// AG-UI parity, session plugin ZIP validation, per-tool wait timeouts, and traceparent propagation.
package httpserver

import (
	"archive/zip"
	"bytes"
	"context"
	"encoding/base64"
	"encoding/json"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"testing"
	"time"

	"harnest.dev/harnest/internal/agentir"
	"harnest.dev/harnest/internal/goruntime/contract"
	"harnest.dev/harnest/internal/goruntime/security"
	"harnest.dev/harnest/internal/goruntime/store"
	"harnest.dev/harnest/internal/goruntime/telemetry"
)

// recordingHookExecutor captures hook requests and lets tests script per-phase HookResponse values.
type recordingHookExecutor struct {
	mu      sync.Mutex
	calls   []contract.HookRequest
	respond func(req contract.HookRequest) (contract.HookResponse, error)
}

// RunPhase records req and delegates to respond when provided.
func (h *recordingHookExecutor) RunPhase(_ context.Context, req contract.HookRequest) (contract.HookResponse, error) {
	h.mu.Lock()
	h.calls = append(h.calls, req)
	fn := h.respond
	h.mu.Unlock()
	if fn != nil {
		return fn(req)
	}
	return contract.HookResponse{}, nil
}

// TestWire002AndWire026AndWire028 verifies /agent discovery, public OpenAPI YAML/ReDoc, and 413 MaxBytesError.
func TestWire002AndWire026AndWire028(t *testing.T) {
	doc := newTestDoc(true, true, true)
	doc.Runtime.Server.OpenAPI = true
	doc.Agents = map[string]agentir.AgentSpec{
		"main": {Name: "main", InputSchema: map[string]any{"type": "string"}, OutputSchema: map[string]any{"type": "object"}},
	}
	srv, err := New(Config{
		Document: doc,
		Store:    store.NewMemoryStore(),
		Auth: func(r *http.Request) (contract.Principal, error) {
			if r.Header.Get("X-Key") != "ok" {
				return contract.Principal{}, errInvalidRequest
			}
			return contract.Principal{UserID: "alice"}, nil
		},
		Runnable: &fakeRunnable{runFn: func(_ context.Context, _ contract.RunRequest, _ contract.EmitFunc) (contract.RunResult, error) {
			return contract.RunResult{Status: contract.StatusDone, Text: "ok"}, nil
		}},
	})
	if err != nil {
		t.Fatalf("New server: %v", err)
	}
	ts := httptest.NewServer(srv.Handler())
	defer ts.Close()

	// OpenAPI discovery routes must be reachable without authentication.
	for _, path := range []string{"/openapi.json", "/openapi.yaml", "/docs", "/redoc"} {
		resp, raw := rawDo(t, ts.Client(), http.MethodGet, ts.URL+path, nil, nil)
		if resp.StatusCode != http.StatusOK || len(raw) == 0 {
			t.Fatalf("GET %s status=%d len=%d want 200 non-empty", path, resp.StatusCode, len(raw))
		}
	}
	verifyAgentDiscoveryAndMaxBytes(t, srv, ts.Client(), ts.URL)
}

// verifyAgentDiscoveryAndMaxBytes checks /agent discovery fields and 413 MaxBytesError handling.
func verifyAgentDiscoveryAndMaxBytes(t *testing.T, srv *Server, hc *http.Client, baseURL string) {
	t.Helper()
	agentResp, agentRaw := rawDo(t, hc, http.MethodGet, baseURL+"/agent", nil, map[string]string{"X-Key": "ok"})
	if agentResp.StatusCode != http.StatusOK {
		t.Fatalf("GET /agent status=%d body=%s", agentResp.StatusCode, agentRaw)
	}
	var agent map[string]any
	_ = json.Unmarshal(agentRaw, &agent)
	for _, key := range []string{"resources", "inputSchema", "outputSchema", "lifecycleCoverage"} {
		if _, exists := agent[key]; !exists {
			t.Fatalf("GET /agent missing %q: %+v", key, agent)
		}
	}
	eps, _ := agent["endpoints"].(map[string]any)
	if eps["openapiYaml"] != "/openapi.yaml" || eps["redoc"] != "/redoc" {
		t.Fatalf("unexpected OpenAPI endpoints: %+v", eps)
	}
	req := httptest.NewRequest(http.MethodPost, "/responses", strings.NewReader(`{"input":"`+strings.Repeat("a", 200)+`"}`))
	req.Header.Set("Content-Type", "application/json")
	rec := httptest.NewRecorder()
	req.Body = http.MaxBytesReader(rec, req.Body, 32)
	_, ok := srv.readJSONObject(rec, req)
	if ok || rec.Code != http.StatusRequestEntityTooLarge || !strings.Contains(rec.Body.String(), "Request body too large") {
		t.Fatalf("expected 413 Request body too large, got ok=%v code=%d body=%s", ok, rec.Code, rec.Body.String())
	}
}

// TestFeedbackOriginHooksFormAndCookieIsolation covers WIRE021, form validation, redacted after hooks, and anonymous cookies.
func TestFeedbackOriginHooksFormAndCookieIsolation(t *testing.T) {
	hooks := &recordingHookExecutor{}
	doc := newTestDoc(false, false, false)
	doc.Runtime.Server.Feedback = true
	srv, err := New(Config{
		Document: doc,
		Store:    store.NewMemoryStore(),
		Feedback: &memFeedbackStore{},
		Hooks:    hooks,
		FeedbackConfig: &contract.FeedbackConfig{
			Enabled: true,
			Form: map[string]any{
				"positive":         map[string]any{"requireReason": true, "reasons": []map[string]any{{"code": "accurate"}}},
				"maxCommentLength": float64(10),
			},
		},
		Runnable: &fakeRunnable{runFn: func(_ context.Context, _ contract.RunRequest, _ contract.EmitFunc) (contract.RunResult, error) {
			return contract.RunResult{Status: contract.StatusDone, Text: "ok"}, nil
		}},
	})
	if err != nil {
		t.Fatalf("New server: %v", err)
	}
	ts := httptest.NewServer(srv.Handler())
	defer ts.Close()

	// Cross-origin PUT/DELETE/batch/inbox must fail with 403.
	for _, tc := range []struct{ method, path string }{
		{http.MethodPut, "/responses/r1/feedback"},
		{http.MethodDelete, "/responses/r1/feedback"},
		{http.MethodGet, "/sessions/s1/feedback?responseId=r1"},
		{http.MethodGet, "/feedback/inbox"},
	} {
		resp, _ := rawDo(t, ts.Client(), tc.method, ts.URL+tc.path, map[string]any{"rating": "positive", "reason": "accurate"}, map[string]string{"Origin": "https://evil.example"})
		if resp.StatusCode != http.StatusForbidden {
			t.Fatalf("cross-origin %s %s status=%d want 403", tc.method, tc.path, resp.StatusCode)
		}
	}

	// Custom form rules: requireReason and maxCommentLength must be enforced.
	if resp, _ := rawDo(t, ts.Client(), http.MethodPut, ts.URL+"/responses/r1/feedback", map[string]any{"rating": "positive"}, nil); resp.StatusCode != http.StatusUnprocessableEntity {
		t.Fatalf("missing required reason status=%d want 422", resp.StatusCode)
	}
	if resp, _ := rawDo(t, ts.Client(), http.MethodPut, ts.URL+"/responses/r1/feedback", map[string]any{"rating": "positive", "reason": "accurate", "comment": "12345678901"}, nil); resp.StatusCode != http.StatusUnprocessableEntity {
		t.Fatalf("overlong comment status=%d want 422", resp.StatusCode)
	}
	// Batch endpoint must enforce 1..50 responseId count.
	if resp, _ := rawDo(t, ts.Client(), http.MethodGet, ts.URL+"/sessions/s1/feedback", nil, nil); resp.StatusCode != http.StatusUnprocessableEntity {
		t.Fatalf("empty batch responseId status=%d want 422", resp.StatusCode)
	}

	// Valid PUT with cookie A isolates from cookie B, and after-hook redacts comment/correction.
	verifyFeedbackCookieIsolationAndHooks(t, ts.Client(), ts.URL, hooks)
}

// verifyFeedbackCookieIsolationAndHooks checks cookie scoping and hook privacy invariants on PUT/DELETE.
func verifyFeedbackCookieIsolationAndHooks(t *testing.T, hc *http.Client, baseURL string, hooks *recordingHookExecutor) {
	t.Helper()
	if resp, _ := rawDo(t, hc, http.MethodPut, baseURL+"/responses/r1/feedback", map[string]any{"rating": "positive", "reason": "accurate", "comment": "secret"}, map[string]string{"Cookie": feedbackAnonCookieName + "=cookieA"}); resp.StatusCode != http.StatusOK {
		t.Fatalf("cookieA PUT failed: %d", resp.StatusCode)
	}
	if resp, _ := rawDo(t, hc, http.MethodGet, baseURL+"/responses/r1/feedback", nil, map[string]string{"Cookie": feedbackAnonCookieName + "=cookieB"}); resp.StatusCode != http.StatusNotFound {
		t.Fatalf("cookieB GET status=%d want 404", resp.StatusCode)
	}
	if resp, _ := rawDo(t, hc, http.MethodDelete, baseURL+"/responses/r1/feedback", nil, map[string]string{"Cookie": feedbackAnonCookieName + "=cookieA"}); resp.StatusCode != http.StatusNoContent {
		t.Fatalf("cookieA DELETE status=%d want 204", resp.StatusCode)
	}
	assertFeedbackHookInvariants(t, hooks)
}

// assertFeedbackHookInvariants verifies DELETE skips PhaseFeedbackBefore and PhaseFeedbackAfter redacts prose.
func assertFeedbackHookInvariants(t *testing.T, hooks *recordingHookExecutor) {
	t.Helper()
	hooks.mu.Lock()
	defer hooks.mu.Unlock()
	for _, call := range hooks.calls {
		if call.Phase == contract.PhaseFeedbackBefore && call.Payload["action"] == "delete" {
			t.Fatalf("PhaseFeedbackBefore must not run on DELETE")
		}
		if call.Phase == contract.PhaseFeedbackAfter {
			if _, hasComment := call.Payload["comment"]; hasComment {
				t.Fatalf("PhaseFeedbackAfter leaked comment: %+v", call.Payload)
			}
			if _, hasCorr := call.Payload["correction"]; hasCorr {
				t.Fatalf("PhaseFeedbackAfter leaked correction: %+v", call.Payload)
			}
		}
	}
}

// TestOnlineEvalUnmountedAndPagination covers WIRE022 404-when-nil, HEAD 200, filtering, and next_cursor pagination.
func TestOnlineEvalUnmountedAndPagination(t *testing.T) {
	// Without Evals store, /evaluations/online must return 404 even if IR flag is set.
	doc := newTestDoc(false, false, false)
	doc.Runtime.Server.OnlineEval = true
	srvNil, _ := New(Config{
		Document: doc,
		Runnable: &fakeRunnable{runFn: func(_ context.Context, _ contract.RunRequest, _ contract.EmitFunc) (contract.RunResult, error) {
			return contract.RunResult{Status: contract.StatusDone, Text: "ok"}, nil
		}},
	})
	tsNil := httptest.NewServer(srvNil.Handler())
	defer tsNil.Close()
	if resp, _ := rawDo(t, tsNil.Client(), http.MethodHead, tsNil.URL+"/evaluations/online", nil, nil); resp.StatusCode != http.StatusNotFound {
		t.Fatalf("HEAD /evaluations/online with nil store status=%d want 404", resp.StatusCode)
	}

	// With Evals store, HEAD returns 200 and GET supports configuration, policy_version, and next_cursor.
	evals := &memEvalStore{items: []contract.EvalCaptureRecord{
		{ID: "e1", ResponseID: "r1", Metadata: map[string]any{"configuration": "cfg_a", "policy_version": "v2"}},
		{ID: "e2", ResponseID: "r2", Metadata: map[string]any{"configuration": "cfg_a", "policy_version": "v2"}},
		{ID: "e3", ResponseID: "r3", Metadata: map[string]any{"configuration": "cfg_b", "policy_version": "v1"}},
	}}
	srv, _ := New(Config{
		Document: doc,
		Evals:    evals,
		Auth: func(*http.Request) (contract.Principal, error) {
			return contract.Principal{UserID: "rev", Claims: map[string]any{"harnest:evals:review": true}}, nil
		},
		Runnable: &fakeRunnable{runFn: func(_ context.Context, _ contract.RunRequest, _ contract.EmitFunc) (contract.RunResult, error) {
			return contract.RunResult{Status: contract.StatusDone, Text: "ok"}, nil
		}},
	})
	ts := httptest.NewServer(srv.Handler())
	defer ts.Close()
	if resp, _ := rawDo(t, ts.Client(), http.MethodHead, ts.URL+"/evaluations/online", nil, nil); resp.StatusCode != http.StatusOK {
		t.Fatalf("HEAD /evaluations/online authorized status=%d want 200", resp.StatusCode)
	}
	page1 := getJSONMap(t, ts.Client(), ts.URL+"/evaluations/online?configuration=cfg_a&policy_version=v2&limit=1", http.StatusOK)
	if page1["next_cursor"] != "1" {
		t.Fatalf("expected next_cursor=1, got %+v", page1)
	}
	page2 := getJSONMap(t, ts.Client(), ts.URL+"/evaluations/online?configuration=cfg_a&policy_version=v2&limit=1&cursor=1", http.StatusOK)
	if page2["next_cursor"] != nil || len(page2["items"].([]any)) != 1 {
		t.Fatalf("unexpected page2: %+v", page2)
	}
}

// TestA2ACardValidationV1MethodsResumeAndHTTPJSON exercises A2A v1.0, streaming, cancel, subscribe, resume, and HTTP+JSON.
func TestA2ACardValidationV1MethodsResumeAndHTTPJSON(t *testing.T) {
	assertA2ACardRejections(t)
	srv, err := New(Config{
		Document: newTestDoc(true, false, false),
		Store:    store.NewMemoryStore(),
		Runnable: newA2ATestRunnable(),
	})
	if err != nil {
		t.Fatalf("New A2A server: %v", err)
	}
	ts := httptest.NewServer(srv.Handler())
	defer ts.Close()
	verifyA2AResumeAndHTTPJSONFlows(t, ts.Client(), ts.URL)
}

// assertA2ACardRejections confirms unsupported capabilities and GRPC bindings fail server construction.
func assertA2ACardRejections(t *testing.T) {
	t.Helper()
	for _, bad := range []map[string]any{
		{"capabilities": map[string]any{"pushNotifications": true}},
		{"capabilities": map[string]any{"extendedAgentCard": true}},
		{"capabilities": map[string]any{"extensions": []any{map[string]any{"uri": "x"}}}},
		{"supportedInterfaces": []map[string]any{{"protocolBinding": "GRPC", "url": "http://localhost/grpc"}}},
	} {
		d := newTestDoc(true, false, false)
		d.Runtime.AgentCard = bad
		if _, err := New(Config{Document: d, Runnable: &fakeRunnable{}}); err == nil {
			t.Fatalf("expected card validation error for %+v", bad)
		}
	}
}

// newA2ATestRunnable returns a fakeRunnable supporting input-required suspension, streaming, and resume.
func newA2ATestRunnable() *fakeRunnable {
	return &fakeRunnable{
		runFn: func(_ context.Context, req contract.RunRequest, emit contract.EmitFunc) (contract.RunResult, error) {
			if req.Input == "ask" {
				return contract.RunResult{Status: contract.StatusSuspended, Suspend: &contract.SuspendInfo{Reason: "input_required", ContinuationID: req.RunID, Message: "Need city"}}, nil
			}
			if emit != nil {
				emit(contract.StreamEvent{Type: "text.delta", Data: map[string]any{"text": "streamed"}})
			}
			return contract.RunResult{Status: contract.StatusDone, Text: "done:" + req.Input.(string)}, nil
		},
		resumeFn: func(_ context.Context, req contract.ResumeRequest, _ contract.EmitFunc) (contract.RunResult, error) {
			return contract.RunResult{Status: contract.StatusDone, Text: "resumed:" + req.Payload["text"].(string)}, nil
		},
	}
}

// verifyA2AResumeAndHTTPJSONFlows exercises SendMessage resume, cancel, stream, and subscribe bindings.
func verifyA2AResumeAndHTTPJSONFlows(t *testing.T, hc *http.Client, baseURL string) {
	t.Helper()
	send1 := postJSONMap(t, hc, baseURL+"/a2a", map[string]any{
		"jsonrpc": "2.0", "id": 1, "method": "SendMessage",
		"params": map[string]any{"id": "t_res", "message": map[string]any{"parts": []map[string]any{{"text": "ask"}}}},
	}, http.StatusOK)
	if send1["result"].(map[string]any)["status"].(map[string]any)["state"] != "input-required" {
		t.Fatalf("expected input-required, got %+v", send1)
	}
	send2 := postJSONMap(t, hc, baseURL+"/a2a", map[string]any{
		"jsonrpc": "2.0", "id": 2, "method": "SendMessage",
		"params": map[string]any{"id": "t_res", "message": map[string]any{"parts": []map[string]any{{"text": "SF"}}}},
	}, http.StatusOK)
	if !strings.Contains(send2["result"].(map[string]any)["artifacts"].([]any)[0].(map[string]any)["parts"].([]any)[0].(map[string]any)["text"].(string), "resumed:SF") {
		t.Fatalf("unexpected resumed A2A task: %+v", send2)
	}
	_ = postJSONMap(t, hc, baseURL+"/a2a/message:send", map[string]any{
		"id": "t_cancel", "message": map[string]any{"parts": []map[string]any{{"text": "ask"}}},
	}, http.StatusOK)
	canceled := postJSONMap(t, hc, baseURL+"/a2a/tasks/t_cancel:cancel", map[string]any{}, http.StatusOK)
	if canceled["status"].(map[string]any)["state"] != "canceled" {
		t.Fatalf("expected canceled task, got %+v", canceled)
	}
	streamResp, streamRaw := rawDo(t, hc, http.MethodPost, baseURL+"/a2a/message:stream", map[string]any{
		"id": "t_str", "message": map[string]any{"parts": []map[string]any{{"text": "hi"}}},
	}, nil)
	if streamResp.StatusCode != http.StatusOK || !strings.Contains(string(streamRaw), "streamed") {
		t.Fatalf("unexpected HTTP+JSON stream: status=%d body=%s", streamResp.StatusCode, streamRaw)
	}
	subResp, subRaw := rawDo(t, hc, http.MethodPost, baseURL+"/a2a/tasks/t_str:subscribe", map[string]any{}, nil)
	if subResp.StatusCode != http.StatusOK || !strings.Contains(string(subRaw), "t_str") {
		t.Fatalf("unexpected subscribe stream: status=%d body=%s", subResp.StatusCode, subRaw)
	}
}

// TestLimitsAuthOrderingAgentPrincipalAndPlugins verifies 1MiB/8/300s defaults, 503 saturation, auth ordering, agentPrincipal, and plugin ZIPs.
func TestLimitsAuthOrderingAgentPrincipalAndPlugins(t *testing.T) {
	if defaultMaxBody != 1<<20 || defaultMaxConc != 8 || defaultReqTimeout != 300*time.Second {
		t.Fatalf("unexpected defaults: body=%d conc=%d timeout=%v", defaultMaxBody, defaultMaxConc, defaultReqTimeout)
	}
	mode := "required"
	doc := newTestDoc(false, false, false)
	doc.Runtime.Server.AgentPrincipal = &mode
	grant := false
	hooks := &recordingHookExecutor{
		respond: func(req contract.HookRequest) (contract.HookResponse, error) {
			if req.Phase == contract.PhaseHTTPAgentPrincipal && grant {
				return contract.HookResponse{AgentPrincipal: &contract.AgentRuntimePrincipal{Subject: "agent-svc", Permissions: []string{"read"}}}, nil
			}
			if req.Phase == contract.PhaseAfterHTTP {
				return contract.HookResponse{Headers: map[string]string{"X-After": "1"}}, nil
			}
			return contract.HookResponse{}, nil
		},
	}
	srv, _ := New(Config{
		Document: doc,
		Store:    store.NewMemoryStore(),
		Hooks:    hooks,
		Auth:     func(*http.Request) (contract.Principal, error) { return contract.Principal{UserID: "alice"}, nil },
		Runnable: &fakeRunnable{runFn: func(_ context.Context, _ contract.RunRequest, _ contract.EmitFunc) (contract.RunResult, error) {
			return contract.RunResult{Status: contract.StatusDone, Text: "ok"}, nil
		}},
	})
	ts := httptest.NewServer(srv.Handler())
	defer ts.Close()

	// Missing AgentRuntimePrincipal must fail closed with 403.
	if resp, _ := rawDo(t, ts.Client(), http.MethodGet, ts.URL+"/agent", nil, nil); resp.StatusCode != http.StatusForbidden {
		t.Fatalf("expected 403 when agentPrincipal required and missing, got %d", resp.StatusCode)
	}
	grant = true
	resp, _ := rawDo(t, ts.Client(), http.MethodGet, ts.URL+"/agent", nil, nil)
	if resp.StatusCode != http.StatusOK || resp.Header.Get("X-After") != "1" {
		t.Fatalf("expected 200 with X-After header, got %d hdr=%v", resp.StatusCode, resp.Header)
	}
	assertBeforeHookSawPrincipal(t, hooks, "alice")
	verifySlotSaturationAndPlugins(t, srv, ts.Client(), ts.URL)
}

// assertBeforeHookSawPrincipal verifies PhaseBeforeHTTP received the expected authenticated user ID.
func assertBeforeHookSawPrincipal(t *testing.T, hooks *recordingHookExecutor, wantUser string) {
	t.Helper()
	hooks.mu.Lock()
	defer hooks.mu.Unlock()
	for _, c := range hooks.calls {
		if c.Phase == contract.PhaseBeforeHTTP && c.Principal.UserID == wantUser {
			return
		}
	}
	t.Fatalf("expected PhaseBeforeHTTP to receive authenticated principal %q", wantUser)
}

// verifySlotSaturationAndPlugins checks non-blocking 503 saturation and session plugins[] ZIP validation.
func verifySlotSaturationAndPlugins(t *testing.T, srv *Server, hc *http.Client, baseURL string) {
	t.Helper()
	for i := 0; i < cap(srv.sem); i++ {
		srv.sem <- struct{}{}
	}
	if _, acquired := srv.acquireSlot(context.Background()); acquired {
		t.Fatalf("expected acquireSlot to fail immediately when saturated")
	}
	for i := 0; i < cap(srv.sem); i++ {
		<-srv.sem
	}
	validZip := buildTestZipBase64(t, "hello.txt", "hi")
	if r, _ := rawDo(t, hc, http.MethodPost, baseURL+"/sessions", map[string]any{"id": "sp1", "plugins": []map[string]any{{"name": "p1", "zip": validZip}}}, nil); r.StatusCode != http.StatusCreated {
		t.Fatalf("expected valid plugin zip accepted, got %d", r.StatusCode)
	}
	badZip := buildTestZipBase64(t, "../evil.txt", "bad")
	if r, _ := rawDo(t, hc, http.MethodPost, baseURL+"/sessions", map[string]any{"id": "sp2", "plugins": []map[string]any{{"name": "p2", "zip": badZip}}}, nil); r.StatusCode != http.StatusBadRequest {
		t.Fatalf("expected traversal plugin zip rejected with 400, got %d", r.StatusCode)
	}
}

// TestAGUIParityAndTraceparentAndCleanup checks AG-UI edge cases, traceparent span linkage, per-tool TTL, and session cleanup.
func TestAGUIParityAndTraceparentAndCleanup(t *testing.T) {
	// Per-tool waitExpiry overrides default TTL.
	created := time.Date(2026, 1, 1, 0, 0, 0, 0, time.UTC)
	customWait := &contract.WaitRecord{Reason: suspendReasonClientTool, CreatedAt: created, Payload: map[string]any{"timeout_seconds": 45}}
	if got := waitExpiry(customWait).Sub(created); got != 45*time.Second {
		t.Fatalf("expected 45s per-tool waitExpiry, got %v", got)
	}

	var spanMu sync.Mutex
	var rootTraceID string
	exp := &fnSpanExporter{fn: func(spans []contract.ExportedSpan) {
		spanMu.Lock()
		defer spanMu.Unlock()
		for _, sp := range spans {
			if sp.Name == "http.request" {
				rootTraceID = sp.TraceID
			}
		}
	}}
	rec := telemetry.NewRecorder(telemetry.Config{ServiceName: "http-tp", Exporters: []contract.SpanExporter{exp}})
	defer func() { _ = rec.Close() }()

	runs := 0
	var seenMeta map[string]any
	srv, _ := New(Config{
		Document:  newTestDoc(false, true, true),
		Store:     store.NewMemoryStore(),
		Assets:    &memAssetStore{},
		Telemetry: rec,
		Runnable: &fakeRunnable{
			runFn: func(_ context.Context, req contract.RunRequest, emit contract.EmitFunc) (contract.RunResult, error) {
				runs++
				seenMeta = req.Metadata
				if req.Input == "park" {
					return contract.RunResult{Status: contract.StatusSuspended, Suspend: &contract.SuspendInfo{Reason: "client_tool", ContinuationID: "ct_ag", Message: "run tool"}}, nil
				}
				if emit != nil {
					emit(contract.StreamEvent{Type: "state.delta", Data: map[string]any{"delta": map[string]any{"k": "v"}}})
				}
				return contract.RunResult{Status: contract.StatusDone, Text: "ok"}, nil
			},
			resumeFn: func(_ context.Context, req contract.ResumeRequest, _ contract.EmitFunc) (contract.RunResult, error) {
				return contract.RunResult{Status: contract.StatusDone, Text: "tool-done"}, nil
			},
		},
	})
	ts := httptest.NewServer(srv.Handler())
	defer ts.Close()

	// Empty messages[] creates thread without running the agent and propagates W3C traceparent.
	verifyEmptyAGUIAndTraceparent(t, ts.Client(), ts.URL, &runs, &spanMu, &rootTraceID)
	// Normal turn populates metadata.agui and emits STATE_DELTA.
	verifyAGUIPendingGuardToolResumeAndCleanup(t, srv, ts.Client(), ts.URL, &seenMeta)
}

// verifyEmptyAGUIAndTraceparent asserts empty messages[] skips execution, traceparent propagates, and reserved keys fail.
func verifyEmptyAGUIAndTraceparent(t *testing.T, hc *http.Client, baseURL string, runs *int, spanMu *sync.Mutex, rootTraceID *string) {
	t.Helper()
	tp := "00-aaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaa-bbbbbbbbbbbbbbbb-01"
	resp, raw := rawDo(t, hc, http.MethodPost, baseURL+"/agui", map[string]any{"threadId": "th1", "messages": []any{}, "context": []any{map[string]any{"description": "d"}}}, map[string]string{"traceparent": tp})
	if resp.StatusCode != http.StatusOK || *runs != 0 || !strings.Contains(string(raw), "RUN_FINISHED") {
		t.Fatalf("empty messages AG-UI unexpected: status=%d runs=%d body=%s", resp.StatusCode, *runs, raw)
	}
	spanMu.Lock()
	gotTrace := *rootTraceID
	spanMu.Unlock()
	if gotTrace != "aaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaa" {
		t.Fatalf("expected W3C traceparent propagated into root span, got %q", gotTrace)
	}
	if r, _ := rawDo(t, hc, http.MethodPost, baseURL+"/agui", map[string]any{"threadId": "th1", "state": map[string]any{"app:secret": 1}}, nil); r.StatusCode != http.StatusBadRequest {
		t.Fatalf("expected reserved state key rejected with 400, got %d", r.StatusCode)
	}
}

// verifyAGUIPendingGuardToolResumeAndCleanup checks STATE_DELTA, metadata.agui, 409 guard, role=tool resume, and cleanup.
func verifyAGUIPendingGuardToolResumeAndCleanup(t *testing.T, srv *Server, hc *http.Client, baseURL string, seenMeta *map[string]any) {
	t.Helper()
	_, deltaRaw := rawDo(t, hc, http.MethodPost, baseURL+"/agui", map[string]any{"threadId": "th2", "messages": []any{map[string]any{"role": "user", "content": "hi"}}, "forwardedProps": map[string]any{"p": 1}}, nil)
	if !strings.Contains(string(deltaRaw), `"type":"STATE_DELTA"`) || (*seenMeta)["agui"] == nil {
		t.Fatalf("expected STATE_DELTA and metadata.agui, got meta=%+v body=%s", *seenMeta, deltaRaw)
	}
	_, parkRaw := rawDo(t, hc, http.MethodPost, baseURL+"/agui", map[string]any{"threadId": "th3", "messages": []any{map[string]any{"role": "user", "content": "park"}}}, nil)
	if !strings.Contains(string(parkRaw), `"expiresAt"`) {
		t.Fatalf("expected expiresAt on AG-UI interrupt, got %s", parkRaw)
	}
	if r, _ := rawDo(t, hc, http.MethodPost, baseURL+"/agui", map[string]any{"threadId": "th3", "messages": []any{map[string]any{"role": "user", "content": "new"}}}, nil); r.StatusCode != http.StatusConflict {
		t.Fatalf("expected 409 on pending thread wait, got %d", r.StatusCode)
	}
	_, toolResRaw := rawDo(t, hc, http.MethodPost, baseURL+"/agui", map[string]any{"threadId": "th3", "messages": []any{map[string]any{"role": "tool", "toolCallId": "ct_ag", "content": "42"}}}, nil)
	if !strings.Contains(string(toolResRaw), "RUN_FINISHED") {
		t.Fatalf("expected browser role=tool resume to finish, got %s", toolResRaw)
	}
	srv.runEvents.bindSession("r_clean", "th3")
	srv.runEvents.appendFrame("r_clean", "response.text.delta", 0, map[string]any{"delta": "x"})
	srv.cleanupSessionEntries(context.Background(), "th3", security.AnonymousUserID)
	if len(srv.runEvents.framesAfter("r_clean", -1)) != 0 {
		t.Fatalf("expected session cleanup to purge responseEventStore frames")
	}
}

// fnSpanExporter adapts a callback function into contract.SpanExporter for tests.
type fnSpanExporter struct {
	fn func([]contract.ExportedSpan)
}

// ExportSpans invokes fn with the exported batch.
func (f *fnSpanExporter) ExportSpans(_ context.Context, spans []contract.ExportedSpan) error {
	f.fn(spans)
	return nil
}

// Shutdown is a no-op for fnSpanExporter.
func (f *fnSpanExporter) Shutdown(context.Context) error { return nil }

// rawDo sends an HTTP request with optional JSON body and headers, returning response and body bytes.
func rawDo(t *testing.T, hc *http.Client, method, url string, body any, headers map[string]string) (*http.Response, []byte) {
	t.Helper()
	var r io.Reader
	if body != nil {
		raw, _ := json.Marshal(body)
		r = bytes.NewReader(raw)
	}
	req, err := http.NewRequest(method, url, r)
	if err != nil {
		t.Fatalf("build request: %v", err)
	}
	if body != nil {
		req.Header.Set("Content-Type", "application/json")
	}
	for k, v := range headers {
		req.Header.Set(k, v)
	}
	resp, err := hc.Do(req)
	if err != nil {
		t.Fatalf("%s %s: %v", method, url, err)
	}
	defer resp.Body.Close()
	data, _ := io.ReadAll(resp.Body)
	return resp, data
}

// postJSONMap posts JSON, asserts wantStatus, and decodes the response JSON object.
func postJSONMap(t *testing.T, hc *http.Client, url string, body any, wantStatus int) map[string]any {
	t.Helper()
	resp, raw := rawDo(t, hc, http.MethodPost, url, body, nil)
	if resp.StatusCode != wantStatus {
		t.Fatalf("POST %s status=%d want %d body=%s", url, resp.StatusCode, wantStatus, raw)
	}
	var out map[string]any
	if err := json.Unmarshal(raw, &out); err != nil {
		t.Fatalf("decode JSON from %s: %v (%s)", url, err, raw)
	}
	return out
}

// buildTestZipBase64 encodes a single-file ZIP archive as standard base64.
func buildTestZipBase64(t *testing.T, name, content string) string {
	t.Helper()
	var buf bytes.Buffer
	zw := zip.NewWriter(&buf)
	fw, err := zw.Create(name)
	if err != nil {
		t.Fatalf("zip create: %v", err)
	}
	_, _ = fw.Write([]byte(content))
	if err := zw.Close(); err != nil {
		t.Fatalf("zip close: %v", err)
	}
	return base64.StdEncoding.EncodeToString(buf.Bytes())
}
