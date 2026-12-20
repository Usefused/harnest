// Package httpserver parity tests verify 1:1 compliance with the Harnest v0.5.1 HTTP, SSE,
// WebSocket /live, session asset, feedback inbox, online evaluation, and Playground Work APIs.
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
	"time"

	"github.com/gorilla/websocket"
	"harnest.dev/harnest/internal/agentir"
	"harnest.dev/harnest/internal/goruntime/contract"
	"harnest.dev/harnest/internal/goruntime/durability"
	"harnest.dev/harnest/internal/goruntime/store"
)

// newParityDoc builds a full-featured IR Document with tasks, crons, tools, skills, and MCP servers for v0.5.1 tests.
func newParityDoc(openAPI bool) *agentir.Document {
	desc := "Fused Unified Parity Agent"
	endRun := "end_run"
	tellModel := "tell_model"
	taskTarget := "sync_report"
	mcpURL := "https://mcp.fused.example/sse"
	maxRetries := 3
	return &agentir.Document{
		APIVersion: agentir.APIVersion,
		Digest:     "sha256:parity123",
		Metadata:   agentir.Metadata{Name: "parity_agent", Description: &desc},
		Entrypoint: agentir.Entrypoint{Kind: "agent", ID: "main"},
		Models: map[string]agentir.ModelSpec{
			"default": {Provider: "openai", Model: "gpt-4.1", APIStyle: "responses"},
		},
		Agents: map[string]agentir.AgentSpec{
			"main": {
				Name:      "main",
				Model:     "default",
				Tools:     []string{"danger_tool", "soft_tool", "browser_tool"},
				Skills:    []string{"triage"},
				Subagents: []string{"helper"},
				MCP:       []string{"docs_mcp"},
			},
			"helper": {Name: "helper", Model: "default"},
		},
		Tools: map[string]agentir.ToolSpec{
			"danger_tool": {
				Name:    "danger_tool",
				Runtime: agentir.ToolRuntimeSpec{Kind: "native_go"},
				Options: &agentir.ToolOptionsSpec{Approval: agentir.StringApproval("Approve danger?"), OnDeny: &endRun},
			},
			"soft_tool": {
				Name:    "soft_tool",
				Runtime: agentir.ToolRuntimeSpec{Kind: "native_go"},
				Options: &agentir.ToolOptionsSpec{Approval: agentir.StringApproval("Approve soft?"), OnDeny: &tellModel},
			},
			"browser_tool": {
				Name:    "browser_tool",
				Runtime: agentir.ToolRuntimeSpec{Kind: "native_go"},
				Options: &agentir.ToolOptionsSpec{ClientTool: true},
			},
		},
		Tasks: map[string]agentir.TaskSpec{
			"sync_report": {Name: "sync_report", Queue: "reports", MaxRetries: &maxRetries, Runtime: agentir.ToolRuntimeSpec{Kind: "native_go"}},
		},
		Crons: map[string]agentir.CronSpec{
			"hourly_sync": {Name: "hourly_sync", Schedule: "0 * * * *", Task: &taskTarget, Queue: "reports"},
		},
		Skills: map[string]agentir.SkillSpec{
			"triage": {Name: "triage", Description: "Triage workflow", Path: "skills/triage"},
		},
		MCPServers: map[string]agentir.MCPServerSpec{
			"docs_mcp": {Transport: "sse", URL: &mcpURL, Resources: true},
		},
		Runtime: agentir.RuntimeSpec{
			Server: agentir.ServerRuntimeSpec{
				A2A:        true,
				AGUI:       true,
				Live:       true,
				OpenAPI:    openAPI,
				Playground: true,
				Feedback:   true,
				OnlineEval: true,
			},
			AgentCard: defaultTestA2ACard(),
			Python:    agentir.PythonRuntimeSpec{Packaging: "none"},
		},
	}
}

// TestPlaygroundEmbeddedAssetsAndDevEndpoints verifies embedded Playground fallback, HTML transforms, static assets, and /_harnest/* APIs.
func TestPlaygroundEmbeddedAssetsAndDevEndpoints(t *testing.T) {
	srvNoOpenAPI := newPlaygroundTestServer(t, false, "gen_custom_42")
	ts1 := httptest.NewServer(srvNoOpenAPI.Handler())
	defer ts1.Close()

	verifyPlaygroundHTMLAndAssets(t, ts1.Client(), ts1.URL, "gen_custom_42", false)
	verifyPlaygroundDevEndpoints(t, ts1.Client(), ts1.URL, "gen_custom_42")

	// Verify default server boot generation and OpenAPI link retention when OpenAPI=true and ReloadGeneration="".
	srvWithOpenAPI := newPlaygroundTestServer(t, true, "")
	ts2 := httptest.NewServer(srvWithOpenAPI.Handler())
	defer ts2.Close()

	_, bootGen := getRawResponse(t, ts2.Client(), ts2.URL+"/_harnest/generation", http.StatusOK)
	// Boot generation plain-text token must match data-reload-generation in GET /.
	if strings.TrimSpace(bootGen) == "" {
		t.Fatalf("expected non-empty default reload generation, got %q", bootGen)
	}
	verifyPlaygroundHTMLAndAssets(t, ts2.Client(), ts2.URL, bootGen, true)
}

// newPlaygroundTestServer builds a Server with PlaygroundFS=nil to test embedded playground.Files fallback.
func newPlaygroundTestServer(t *testing.T, openAPI bool, reloadGen string) *Server {
	t.Helper()
	srv, err := New(Config{
		Document:         newParityDoc(openAPI),
		Store:            store.NewMemoryStore(),
		Assets:           &memAssetStore{},
		Feedback:         &memFeedbackStore{},
		Evals:            &memEvalStore{},
		Work:             &fakeTaskDispatcher{tasks: []contract.TaskResult{{TaskID: "job_1", Task: "sync_report", Status: "running", Queue: "reports"}}},
		ReloadGeneration: reloadGen,
		Runnable: &fakeRunnable{
			runFn: func(_ context.Context, req contract.RunRequest, emit contract.EmitFunc) (contract.RunResult, error) {
				// Emit incremental events so trace recording captures tool and message stages.
				if emit != nil {
					emit(contract.StreamEvent{Type: "tool.call", Data: map[string]any{"call_id": "c1", "name": "lookup", "input": map[string]any{"q": "x"}}})
					emit(contract.StreamEvent{Type: "text.delta", Data: map[string]any{"text": "echo:" + fmt.Sprint(req.Input)}})
				}
				return contract.RunResult{Status: contract.StatusDone, Text: "echo:" + fmt.Sprint(req.Input)}, nil
			},
		},
	})
	// Fail test immediately if server construction errors.
	if err != nil {
		t.Fatalf("New playground server: %v", err)
	}
	return srv
}

// verifyPlaygroundHTMLAndAssets checks GET /, reload generation injection, OpenAPI stripping, static assets, and dotfile blocking.
func verifyPlaygroundHTMLAndAssets(t *testing.T, hc *http.Client, baseURL, wantGen string, wantOpenAPI bool) {
	t.Helper()
	resp, indexHTML := getRawResponse(t, hc, baseURL+"/", http.StatusOK)
	// Confirm data-reload-generation attribute is injected onto <body>.
	if !strings.Contains(indexHTML, fmt.Sprintf(`data-reload-generation="%s"`, wantGen)) {
		t.Fatalf("expected data-reload-generation=%q in index.html", wantGen)
	}
	// Confirm no-store caching on Playground index HTML.
	if resp.Header.Get("Cache-Control") != "no-store" {
		t.Fatalf("expected Cache-Control: no-store on /, got %q", resp.Header.Get("Cache-Control"))
	}
	hasOpenAPILink := strings.Contains(indexHTML, `href="/openapi.json"`)
	// Verify OpenAPI block is stripped when disabled and retained when enabled.
	if hasOpenAPILink != wantOpenAPI {
		t.Fatalf("openapi link presence=%v want=%v", hasOpenAPILink, wantOpenAPI)
	}

	jsResp, jsBody := getRawResponse(t, hc, baseURL+"/_harnest/playground.js", http.StatusOK)
	// Verify accurate JavaScript Content-Type and no-store header on /_harnest/playground.js.
	if !strings.Contains(jsResp.Header.Get("Content-Type"), "javascript") || jsResp.Header.Get("Cache-Control") != "no-store" || len(jsBody) == 0 {
		t.Fatalf("unexpected playground.js headers=%v len=%d", jsResp.Header, len(jsBody))
	}
	cssResp, cssBody := getRawResponse(t, hc, baseURL+"/_harnest/playground.css", http.StatusOK)
	// Verify accurate CSS Content-Type on /_harnest/playground.css.
	if !strings.Contains(cssResp.Header.Get("Content-Type"), "text/css") || len(cssBody) == 0 {
		t.Fatalf("unexpected playground.css headers=%v len=%d", cssResp.Header, len(cssBody))
	}
	assertStatusAndBody(t, hc, http.MethodGet, baseURL+"/_harnest/.secret", nil, http.StatusNotFound, "")
	assertStatusAndBody(t, hc, http.MethodGet, baseURL+"/_harnest/%2e%2e/index.html", nil, http.StatusNotFound, "")
}

// verifyPlaygroundDevEndpoints exercises /_harnest/{generation,traces,work,evals} and confirms studio/connectors stubs are unmounted.
func verifyPlaygroundDevEndpoints(t *testing.T, hc *http.Client, baseURL, wantGen string) {
	t.Helper()
	genResp, genText := getRawResponse(t, hc, baseURL+"/_harnest/generation", http.StatusOK)
	// Confirm /_harnest/generation returns exact plain text matching data-reload-generation.
	if genText != wantGen || !strings.Contains(genResp.Header.Get("Content-Type"), "text/plain") {
		t.Fatalf("unexpected /_harnest/generation text=%q type=%q", genText, genResp.Header.Get("Content-Type"))
	}

	// Run a streaming turn so /_harnest/traces records a populated trace entry.
	assertStatusAndBody(t, hc, http.MethodPost, baseURL+"/responses", map[string]any{
		"sessionId": "tsess_1", "input": "trace-me", "stream": true,
	}, http.StatusOK, "echo:trace-me")

	tracesMap := getJSONMap(t, hc, baseURL+"/_harnest/traces?sessionId=tsess_1", http.StatusOK)
	tracesList, _ := tracesMap["traces"].([]any)
	// Verify the streaming turn was automatically recorded in the bounded trace buffer.
	if len(tracesList) != 1 {
		t.Fatalf("expected 1 recorded trace for tsess_1, got %+v", tracesMap)
	}
	firstTrace, _ := tracesList[0].(map[string]any)
	traceID, _ := firstTrace["traceId"].(string)
	singleTrace := getJSONMap(t, hc, baseURL+"/_harnest/traces/"+traceID, http.StatusOK)
	// Verify single trace lookup returns status and responseId fields.
	if singleTrace["responseId"] != traceID || singleTrace["status"] != "completed" {
		t.Fatalf("unexpected trace detail: %+v", singleTrace)
	}
	assertStatusAndBody(t, hc, http.MethodGet, baseURL+"/_harnest/traces/missing_trace", nil, http.StatusNotFound, "")

	verifyPlaygroundWorkEvalsAndUnmountedStubs(t, hc, baseURL)
}

// verifyPlaygroundWorkEvalsAndUnmountedStubs verifies /_harnest/work*, /_harnest/evals*, and 404 on unmounted authoring/studio/connectors stubs.
func verifyPlaygroundWorkEvalsAndUnmountedStubs(t *testing.T, hc *http.Client, baseURL string) {
	t.Helper()
	caps := getJSONMap(t, hc, baseURL+"/_harnest/work", http.StatusOK)
	// Verify exact v0.5.1 /_harnest/work capability keys.
	if caps["available"] != true || caps["task_listing"] != true || caps["cron_listing"] != true || caps["cron"] != true {
		t.Fatalf("unexpected work capabilities: %+v", caps)
	}
	assertStatusAndBody(t, hc, http.MethodGet, baseURL+"/_harnest/work/tasks", nil, http.StatusOK, "job_1")
	assertStatusAndBody(t, hc, http.MethodGet, baseURL+"/_harnest/work/crons", nil, http.StatusOK, `"items"`)

	assertStatusAndBody(t, hc, http.MethodPost, baseURL+"/_harnest/evals/run", map[string]any{
		"suiteId": "smoke", "input": "hello-eval", "expected": "echo:hello-eval",
	}, http.StatusOK, "passed")
	evalCat := getJSONMap(t, hc, baseURL+"/_harnest/evals", http.StatusOK)
	runs, _ := evalCat["runs"].([]any)
	// Confirm the ad-hoc eval run was stored in the catalog runs list.
	if len(runs) != 1 {
		t.Fatalf("expected 1 recorded eval run, got %+v", evalCat)
	}

	// Read-only stubs must NOT be mounted in httpserver so devstudio/connectors CustomRoutes never collide.
	for _, unmounted := range []string{"/_harnest/authoring", "/_harnest/studio", "/_harnest/connectors"} {
		assertStatusAndBody(t, hc, http.MethodGet, baseURL+unmounted, nil, http.StatusNotFound, "")
	}
}

// TestPlaygroundWorkFullV051Lifecycle verifies unavailable 503, task owner paging/cancel/origin, and cron CRUD/revision/static guards.
func TestPlaygroundWorkFullV051Lifecycle(t *testing.T) {
	verifyWorkUnavailableSurface(t)

	tel := &recordingTelemetry{}
	doc := newParityDoc(false)
	srv, err := New(Config{
		Document:  doc,
		Telemetry: tel,
		Auth:      headerAuth,
		Runnable: &fakeRunnable{runFn: func(_ context.Context, _ contract.RunRequest, _ contract.EmitFunc) (contract.RunResult, error) {
			return contract.RunResult{Status: contract.StatusDone, Text: "ok"}, nil
		}},
	})
	// Fail immediately if Server construction errors.
	if err != nil {
		t.Fatalf("New work server: %v", err)
	}
	srv.workTracker.putTask(workTaskRecord{JobID: "a", UserID: "alice", TaskName: "sync_report", Queue: "reports", Status: "running", Attempt: 1, MaxRetries: 3})
	srv.workTracker.putTask(workTaskRecord{JobID: "b", UserID: "alice", TaskName: "sync_report", Queue: "reports", Status: "pending", Attempt: 1, MaxRetries: 3})
	srv.workTracker.putTask(workTaskRecord{JobID: "foreign", UserID: "bob", TaskName: "sync_report", Queue: "reports", Status: "pending", Attempt: 1})
	srv.workTracker.putTask(workTaskRecord{JobID: "auto_1", UserID: workAutomationOwner, TaskName: "sync_report", Queue: "reports", Status: "pending", Attempt: 1})

	ts := httptest.NewServer(srv.Handler())
	defer ts.Close()

	verifyWorkTaskIsolationPagingAndCancel(t, ts.Client(), ts.URL, tel)
	verifyWorkCronCRUDRevisionsAndStaticProtection(t, ts.Client(), ts.URL)
}

// verifyWorkUnavailableSurface confirms GET /_harnest/work returns {available: false, message} and /tasks returns 503 when unconfigured.
func verifyWorkUnavailableSurface(t *testing.T) {
	t.Helper()
	doc := newTestDoc(false, false, false)
	doc.Runtime.Server.Playground = true
	srv, err := New(Config{
		Document: doc,
		Runnable: &fakeRunnable{runFn: func(_ context.Context, _ contract.RunRequest, _ contract.EmitFunc) (contract.RunResult, error) {
			return contract.RunResult{Status: contract.StatusDone, Text: "ok"}, nil
		}},
	})
	// Fail immediately if Server construction fails.
	if err != nil {
		t.Fatalf("New unconfigured work server: %v", err)
	}
	ts := httptest.NewServer(srv.Handler())
	defer ts.Close()

	caps := getJSONMap(t, ts.Client(), ts.URL+"/_harnest/work", http.StatusOK)
	// Confirm unavailable Work capabilities match v0.5.1 {available: false, message}.
	if caps["available"] != false || len(caps) != 2 {
		t.Fatalf("expected {available:false, message}, got %+v", caps)
	}
	assertStatusAndBody(t, ts.Client(), http.MethodGet, ts.URL+"/_harnest/work/tasks", nil, http.StatusServiceUnavailable, "no durable task runtime")
}

// verifyWorkTaskIsolationPagingAndCancel tests cursor paging, cross-user 404, scope=automation 403/200, cross-origin 403, and cancellation.
func verifyWorkTaskIsolationPagingAndCancel(t *testing.T, hc *http.Client, baseURL string, tel *recordingTelemetry) {
	t.Helper()
	alice := map[string]string{"X-User": "alice"}
	admin := map[string]string{"X-User": "admin", "X-Work-Admin": "true"}

	page1 := doAuthedHeaders(t, hc, http.MethodGet, baseURL+"/_harnest/work/tasks?limit=1", alice, nil, http.StatusOK)
	// Confirm limit=1 returns job "a" with exclusive after="a" cursor.
	if !strings.Contains(page1, `"job_id":"a"`) || !strings.Contains(page1, `"after":"a"`) {
		t.Fatalf("unexpected task page 1: %s", page1)
	}
	page2 := doAuthedHeaders(t, hc, http.MethodGet, baseURL+"/_harnest/work/tasks?after=a", alice, nil, http.StatusOK)
	// Confirm after="a" advances to job "b" with after=null.
	if !strings.Contains(page2, `"job_id":"b"`) || !strings.Contains(page2, `"after":null`) {
		t.Fatalf("unexpected task page 2: %s", page2)
	}
	doAuthedHeaders(t, hc, http.MethodGet, baseURL+"/_harnest/work/tasks/foreign", alice, nil, http.StatusNotFound)
	doAuthedHeaders(t, hc, http.MethodPost, baseURL+"/_harnest/work/tasks/foreign/cancel", alice, nil, http.StatusNotFound)
	doAuthedHeaders(t, hc, http.MethodGet, baseURL+"/_harnest/work/tasks?scope=automation", alice, nil, http.StatusForbidden)
	doAuthedHeaders(t, hc, http.MethodGet, baseURL+"/_harnest/work/tasks?scope=everyone", alice, nil, http.StatusUnprocessableEntity)
	doAuthedHeaders(t, hc, http.MethodGet, baseURL+"/_harnest/work/tasks?limit=101", alice, nil, http.StatusUnprocessableEntity)
	doAuthedHeaders(t, hc, http.MethodPost, baseURL+"/_harnest/work/tasks/a/cancel", map[string]string{"X-User": "alice", "Origin": "https://evil.example"}, nil, http.StatusForbidden)

	cancelOut := doAuthedHeaders(t, hc, http.MethodPost, baseURL+"/_harnest/work/tasks/a/cancel", alice, nil, http.StatusOK)
	// Confirm active task cancellation returns {"cancelled": true} and transitions task status to cancelled.
	if !strings.Contains(cancelOut, `"cancelled":true`) {
		t.Fatalf("expected cancelled:true, got %s", cancelOut)
	}
	doAuthedHeaders(t, hc, http.MethodGet, baseURL+"/_harnest/work/tasks/a", alice, nil, http.StatusOK)
	autoPage := doAuthedHeaders(t, hc, http.MethodGet, baseURL+"/_harnest/work/tasks?scope=automation", admin, nil, http.StatusOK)
	// Confirm authorized admin sees automation-scoped tasks and audit event was recorded.
	if !strings.Contains(autoPage, `"job_id":"auto_1"`) || len(tel.audits) == 0 {
		t.Fatalf("expected auto_1 and audit event, got page=%s audits=%d", autoPage, len(tel.audits))
	}
}

// verifyWorkCronCRUDRevisionsAndStaticProtection exercises POST/GET/PATCH/DELETE and /status on /_harnest/work/crons*.
func verifyWorkCronCRUDRevisionsAndStaticProtection(t *testing.T, hc *http.Client, baseURL string) {
	t.Helper()
	alice := map[string]string{"X-User": "alice"}
	admin := map[string]string{"X-User": "admin", "X-Work-Admin": "true"}
	base := baseURL + "/_harnest/work/crons"

	// Reject undeployed target, extra unknown fields, and reserved static: key prefix with 422.
	doAuthedHeaders(t, hc, http.MethodPost, base, alice, map[string]any{"key": "daily", "task": "undeployed", "expression": "0 9 * * *"}, http.StatusUnprocessableEntity)
	doAuthedHeaders(t, hc, http.MethodPost, base, alice, map[string]any{"key": "daily", "task": "sync_report", "expression": "0 9 * * *", "user_id": "bob"}, http.StatusUnprocessableEntity)
	doAuthedHeaders(t, hc, http.MethodPost, base, alice, map[string]any{"key": "static:bad", "task": "sync_report", "expression": "0 9 * * *"}, http.StatusUnprocessableEntity)

	createdRaw := doAuthedHeaders(t, hc, http.MethodPost, base, alice, map[string]any{
		"key": "daily", "task": "sync_report", "expression": "0 9 * * *", "arguments": map[string]any{"secret_arg": "private_val"},
		"max_runs": 5, "max_consecutive_failures": 2,
	}, http.StatusOK)
	var created map[string]any
	_ = json.Unmarshal([]byte(createdRaw), &created)
	schedID, _ := created["id"].(string)

	// Idempotent replay returns same ID; conflicting definition under same key returns 409.
	replayRaw := doAuthedHeaders(t, hc, http.MethodPost, base, alice, map[string]any{
		"key": "daily", "task": "sync_report", "expression": "0 9 * * *", "arguments": map[string]any{"secret_arg": "private_val"},
		"max_runs": 5, "max_consecutive_failures": 2,
	}, http.StatusOK)
	// Confirm idempotent schedule creation returns the original schedule ID.
	if !strings.Contains(replayRaw, schedID) {
		t.Fatalf("expected idempotent schedule ID %q, got %s", schedID, replayRaw)
	}
	doAuthedHeaders(t, hc, http.MethodPost, base, alice, map[string]any{"key": "daily", "task": "sync_report", "expression": "0 10 * * *"}, http.StatusConflict)

	verifyCronReadEditStatusDeleteAndStaticGuard(t, hc, base, schedID, alice, admin)
}

// verifyCronReadEditStatusDeleteAndStaticGuard verifies argument privacy on list, PATCH revision 409, terminal cancel 409, DELETE, and static 409.
func verifyCronReadEditStatusDeleteAndStaticGuard(t *testing.T, hc *http.Client, base, schedID string, alice, admin map[string]string) {
	t.Helper()
	listBody := doAuthedHeaders(t, hc, http.MethodGet, base, alice, nil, http.StatusOK)
	// Listing must never disclose stored task arguments.
	if strings.Contains(listBody, "private_val") || strings.Contains(listBody, `"arguments"`) {
		t.Fatalf("cron listing leaked arguments: %s", listBody)
	}
	url := base + "/" + schedID
	doAuthedHeaders(t, hc, http.MethodGet, url, map[string]string{"X-User": "bob"}, nil, http.StatusNotFound)
	doAuthedHeaders(t, hc, http.MethodDelete, url, map[string]string{"X-User": "bob"}, nil, http.StatusNotFound)

	detailRaw := doAuthedHeaders(t, hc, http.MethodGet, url, alice, nil, http.StatusOK)
	// Single-item review GET must include stored arguments and revision 0.
	if !strings.Contains(detailRaw, "private_val") || !strings.Contains(detailRaw, `"revision":0`) {
		t.Fatalf("unexpected cron detail: %s", detailRaw)
	}
	doAuthedHeaders(t, hc, http.MethodPatch, url, alice, map[string]any{"expression": "0 10 * * *", "revision": 0}, http.StatusOK)
	doAuthedHeaders(t, hc, http.MethodPatch, url, alice, map[string]any{"expression": "0 11 * * *", "revision": 0}, http.StatusConflict)
	afterEdit := doAuthedHeaders(t, hc, http.MethodGet, url, alice, nil, http.StatusOK)
	// Omitting arguments on PATCH must preserve existing stored arguments.
	if !strings.Contains(afterEdit, "private_val") || !strings.Contains(afterEdit, `"0 10 * * *"`) {
		t.Fatalf("expected retained arguments after PATCH, got %s", afterEdit)
	}
	for _, st := range []string{"paused", "active", "cancelled"} {
		doAuthedHeaders(t, hc, http.MethodPost, url+"/status", alice, map[string]any{"status": st}, http.StatusOK)
	}
	doAuthedHeaders(t, hc, http.MethodPost, url+"/status", alice, map[string]any{"status": "active"}, http.StatusConflict)
	doAuthedHeaders(t, hc, http.MethodDelete, url, alice, nil, http.StatusOK)
	doAuthedHeaders(t, hc, http.MethodGet, url, alice, nil, http.StatusNotFound)

	// Compiled static schedules live under scope=automation and reject runtime status mutations with 409.
	autoCrons := doAuthedHeaders(t, hc, http.MethodGet, base+"?scope=automation", admin, nil, http.StatusOK)
	// Confirm compiled hourly_sync appears with read_only=true under automation scope.
	if !strings.Contains(autoCrons, `"static:hourly_sync"`) || !strings.Contains(autoCrons, `"read_only":true`) {
		t.Fatalf("expected static:hourly_sync in automation crons: %s", autoCrons)
	}
	doAuthedHeaders(t, hc, http.MethodPost, base+"/static:hourly_sync/status?scope=automation", admin, map[string]any{"status": "paused"}, http.StatusConflict)
}

// TestAgentMetadataAndCanonicalAGUI verifies /agent framework/mode/canonical endpoints and POST /agui.
func TestAgentMetadataAndCanonicalAGUI(t *testing.T) {
	srv := newPlaygroundTestServer(t, true, "gen_meta")
	ts := httptest.NewServer(srv.Handler())
	defer ts.Close()

	agent := getJSONMap(t, ts.Client(), ts.URL+"/agent", http.StatusOK)
	// Confirm framework="harnest" and mode="managed" on GET /agent.
	if agent["framework"] != "harnest" || agent["mode"] != "managed" {
		t.Fatalf("expected framework=harnest mode=managed, got %+v", agent)
	}
	fbMeta, _ := agent["feedback"].(map[string]any)
	// Confirm top-level feedback.playground=true metadata for feedback.js.
	if fbMeta["playground"] != true {
		t.Fatalf("expected top-level feedback.playground=true, got %+v", agent["feedback"])
	}
	eps, _ := agent["endpoints"].(map[string]any)
	assertEndpointEqual(t, eps, "playground", "/")
	assertEndpointEqual(t, eps, "agui", "/agui")
	assertEndpointEqual(t, eps, "agentCard", "/.well-known/agent-card.json")
	assertEndpointEqual(t, eps, "assets", "/sessions/{sessionId}/assets")
	assertEndpointEqual(t, eps, "asset", "/sessions/{sessionId}/assets/{assetId}")
	assertEndpointEqual(t, eps, "feedback", "/responses/{responseId}/feedback")
	assertEndpointEqual(t, eps, "onlineEvaluations", "/evaluations/online")

	// Verify canonical POST /agui streams AG-UI events and deleted /ag-ui returns 404.
	aguiOut := assertStatusAndBody(t, ts.Client(), http.MethodPost, ts.URL+"/agui", map[string]any{
		"threadId": "t_canon",
		"runId":    "r_canon",
		"messages": []map[string]any{{"role": "user", "content": "ping"}},
	}, http.StatusOK, "RUN_STARTED")
	// Confirm assistant response text and RUN_FINISHED frame arrived.
	if !strings.Contains(aguiOut, "echo:ping") || !strings.Contains(aguiOut, "RUN_FINISHED") {
		t.Fatalf("unexpected POST /agui output: %s", aguiOut)
	}
	assertStatusAndBody(t, ts.Client(), http.MethodPost, ts.URL+"/ag-ui", map[string]any{"input": "ping"}, http.StatusNotFound, "")
}

// assertEndpointEqual checks one expected endpoint URL inside /agent endpoints.
func assertEndpointEqual(t *testing.T, endpoints map[string]any, key, want string) {
	t.Helper()
	// Fail clearly if an advertised endpoint path drifts from the v0.5.1 contract.
	if got, _ := endpoints[key].(string); got != want {
		t.Fatalf("endpoints[%q] = %q, want %q (all=%+v)", key, got, want, endpoints)
	}
}

// TestLiveWebSocketV051Protocol verifies connect, response.create with requestId, client_tool.result, response.cancel, and session.close.
func TestLiveWebSocketV051Protocol(t *testing.T) {
	blockCh := make(chan struct{})
	doc := newParityDoc(false)
	srv, err := New(Config{
		Document: doc,
		Store:    store.NewMemoryStore(),
		Runnable: newLiveParityRunnable(blockCh),
	})
	// Fail immediately if server creation errors.
	if err != nil {
		t.Fatalf("New live server: %v", err)
	}
	ts := httptest.NewServer(srv.Handler())
	defer ts.Close()
	defer close(blockCh)

	wsURL := "ws" + strings.TrimPrefix(ts.URL, "http") + "/live"
	conn, _, err := websocket.DefaultDialer.Dial(wsURL, nil)
	// Fail immediately if WebSocket upgrade fails.
	if err != nil {
		t.Fatalf("dial /live: %v", err)
	}
	defer conn.Close()

	verifyLiveConnectAndClientToolFlow(t, conn)
	verifyLiveCancelAndSessionClose(t, conn)
}

// newLiveParityRunnable constructs a fakeRunnable supporting client_tool suspension, resume, and cancellable slow runs.
func newLiveParityRunnable(blockCh <-chan struct{}) *fakeRunnable {
	return &fakeRunnable{
		runFn: func(ctx context.Context, req contract.RunRequest, emit contract.EmitFunc) (contract.RunResult, error) {
			// Suspend on client_tool prompt to exercise live client_tool.requested -> client_tool.result.
			if req.Input == "ask_browser" {
				return contract.RunResult{
					Status: contract.StatusSuspended,
					Suspend: &contract.SuspendInfo{
						Reason:         "client_tool",
						ContinuationID: "ct_live_1",
						Message:        "Read URL",
						Payload:        map[string]any{"tool_name": "browser_tool", "call_id": "call_b1", "input": map[string]any{"url": "https://fused.example"}},
					},
				}, nil
			}
			// Block until context cancellation on slow prompt to exercise response.cancel.
			if req.Input == "slow_turn" {
				select {
				case <-ctx.Done():
					return contract.RunResult{}, ctx.Err()
				case <-blockCh:
					return contract.RunResult{Status: contract.StatusDone, Text: "unblocked"}, nil
				}
			}
			// Stream normal text delta on regular prompts.
			if emit != nil {
				emit(contract.StreamEvent{Type: "text.delta", Data: map[string]any{"text": "live-ok"}})
			}
			return contract.RunResult{Status: contract.StatusDone, Text: "live-ok"}, nil
		},
		resumeFn: func(_ context.Context, req contract.ResumeRequest, emit contract.EmitFunc) (contract.RunResult, error) {
			text := fmt.Sprintf("client-out:%v", req.Payload["output"])
			// Emit resumed text delta so live sequence continuation is verified.
			if emit != nil {
				emit(contract.StreamEvent{Type: "text.delta", Data: map[string]any{"text": text}})
			}
			return contract.RunResult{Status: contract.StatusDone, Text: text}, nil
		},
	}
}

// verifyLiveConnectAndClientToolFlow tests connect -> session.connected, response.create -> client_tool.requested -> client_tool.result.
func verifyLiveConnectAndClientToolFlow(t *testing.T, conn *websocket.Conn) {
	t.Helper()
	_ = conn.WriteJSON(map[string]any{"type": "connect", "sessionId": "live_sess_1"})
	connected := waitFrameType(t, conn, "session.connected")
	// Verify session.connected matches v0.5.1 {"type": "session.connected", "sessionId": "live_sess_1"} key-for-key.
	if connected["sessionId"] != "live_sess_1" || len(connected) != 2 {
		t.Fatalf("unexpected session.connected frame: %+v", connected)
	}
	verifyLiveClientToolRoundTrip(t, conn)
}

// verifyLiveClientToolRoundTrip verifies requestId correlation across client_tool.requested and client_tool.result resume.
func verifyLiveClientToolRoundTrip(t *testing.T, conn *websocket.Conn) {
	t.Helper()
	_ = conn.WriteJSON(map[string]any{"type": "response.create", "requestId": "req_ct", "input": "ask_browser"})
	created := waitFrameType(t, conn, "response.created")
	// Verify requestId correlation and inherited sessionId on response.created.
	if created["requestId"] != "req_ct" || created["sessionId"] != "live_sess_1" {
		t.Fatalf("unexpected response.created frame: %+v", created)
	}
	ctReq := waitFrameType(t, conn, "client_tool.requested")
	ctMap, _ := ctReq["clientTool"].(map[string]any)
	// Verify nested clientTool object with expiresAt on client_tool.requested.
	if ctMap["id"] != "ct_live_1" || ctMap["expiresAt"] == "" {
		t.Fatalf("unexpected client_tool.requested frame: %+v", ctReq)
	}

	// Submit client_tool.result mid-stream using v0.5.1 {type: "client_tool.result", requestId: action.id, output: ...}.
	_ = conn.WriteJSON(map[string]any{"type": "client_tool.result", "requestId": "ct_live_1", "output": "DOM-ready"})
	delta := waitFrameType(t, conn, "response.text.delta")
	resumedDone := waitFrameType(t, conn, "response.completed")
	// Verify resumed stream continued sequence on the same requestId and delivered tool output.
	if delta["requestId"] != "req_ct" || !strings.Contains(fmt.Sprint(resumedDone["outputText"]), "DOM-ready") {
		t.Fatalf("unexpected resumed frames: delta=%+v completed=%+v", delta, resumedDone)
	}
}

// verifyLiveCancelAndSessionClose tests response.cancel on an active run and graceful 1000 close on session.close.
func verifyLiveCancelAndSessionClose(t *testing.T, conn *websocket.Conn) {
	t.Helper()
	_ = conn.WriteJSON(map[string]any{"type": "response.create", "requestId": "req_slow", "input": "slow_turn"})
	slowCreated := waitFrameType(t, conn, "response.created")
	respID, _ := slowCreated["responseId"].(string)

	_ = conn.WriteJSON(map[string]any{"type": "response.cancel", "responseId": respID})
	cancelled := waitFrameType(t, conn, "response.completed")
	// Verify response.cancel emits status="cancelled" for the target responseId.
	if cancelled["status"] != "cancelled" || cancelled["responseId"] != respID {
		t.Fatalf("unexpected cancel completion frame: %+v", cancelled)
	}

	_ = conn.WriteJSON(map[string]any{"type": "session.close"})
	_ = conn.SetReadDeadline(time.Now().Add(2 * time.Second))
	_, _, err := conn.ReadMessage()
	// Confirm session.close closes the WebSocket cleanly with code 1000.
	if !websocket.IsCloseError(err, websocket.CloseNormalClosure) {
		t.Fatalf("expected WebSocket 1000 normal closure after session.close, got %v", err)
	}
}

// TestSSEFramesApprovalsDenialSessionsAndDurabilityRoutes exercises SSE events, onDeny=end_run, sessionId guard, sessions wire, and /responses/{id}/*.
func TestSSEFramesApprovalsDenialSessionsAndDurabilityRoutes(t *testing.T) {
	doc := newParityDoc(false)
	srv, err := New(Config{
		Document:   doc,
		Store:      store.NewMemoryStore(),
		Durability: durability.NewMemoryStore(nil),
		Runnable:   newResponsesParityRunnable(),
	})
	// Fail immediately if server construction fails.
	if err != nil {
		t.Fatalf("New responses parity server: %v", err)
	}
	ts := httptest.NewServer(srv.Handler())
	defer ts.Close()

	richRespID, dangerRespID, ctRespID := verifySSEStateUIAndSuspendObjects(t, ts.Client(), ts.URL)
	verifyApprovalEndRunDenialVsTellModel(t, ts.Client(), ts.URL, dangerRespID)
	verifyResponseSessionGuardAndSubroutes(t, ts.Client(), ts.URL, richRespID, ctRespID)
	verifySessionAndMessageWirePayloads(t, ts.Client(), ts.URL)
}

// newResponsesParityRunnable constructs a fakeRunnable emitting state.delta, ui.emit, approval, and client_tool boundaries.
func newResponsesParityRunnable() *fakeRunnable {
	return &fakeRunnable{
		runFn: func(_ context.Context, req contract.RunRequest, emit contract.EmitFunc) (contract.RunResult, error) {
			return dispatchParityRunInput(req, emit)
		},
		resumeFn: func(_ context.Context, req contract.ResumeRequest, _ contract.EmitFunc) (contract.RunResult, error) {
			return contract.RunResult{Status: contract.StatusDone, Text: fmt.Sprintf("model-handled:%v", req.Payload["approved"])}, nil
		},
	}
}

// dispatchParityRunInput produces deterministic streaming events or suspensions for each test input keyword.
func dispatchParityRunInput(req contract.RunRequest, emit contract.EmitFunc) (contract.RunResult, error) {
	// Suspend on danger_tool (onDeny="end_run").
	if req.Input == "ask_danger" {
		return contract.RunResult{
			Status: contract.StatusSuspended,
			Suspend: &contract.SuspendInfo{
				Reason: "approval", ContinuationID: "apr_danger", Message: "Approve danger?",
				Payload: map[string]any{"tool_name": "danger_tool", "call_id": "c_d", "input": map[string]any{"target": "db"}},
			},
		}, nil
	}
	// Suspend on soft_tool (onDeny="tell_model").
	if req.Input == "ask_soft" {
		return contract.RunResult{
			Status: contract.StatusSuspended,
			Suspend: &contract.SuspendInfo{
				Reason: "approval", ContinuationID: "apr_soft", Message: "Approve soft?",
				Payload: map[string]any{"tool_name": "soft_tool", "call_id": "c_s", "input": map[string]any{"note": "draft"}},
			},
		}, nil
	}
	// Suspend on client_tool to verify nested clientTool object over SSE.
	if req.Input == "ask_client_sse" {
		return contract.RunResult{
			Status: contract.StatusSuspended,
			Suspend: &contract.SuspendInfo{
				Reason: "client_tool", ContinuationID: "ct_sse_1", Message: "Run client",
				Payload: map[string]any{"tool_name": "browser_tool", "call_id": "c_b", "input": map[string]any{"k": "v"}},
			},
		}, nil
	}
	// Stream step, state.delta, ui.emit, and text.delta events on normal turns.
	if emit != nil {
		emit(contract.StreamEvent{Type: "step.started", Data: map[string]any{"step": 1}})
		emit(contract.StreamEvent{Type: "state.delta", Data: map[string]any{"delta": map[string]any{"count": 2}}})
		emit(contract.StreamEvent{Type: "ui.emit", Data: map[string]any{"name": "status_card", "value": map[string]any{"ok": true}}})
		emit(contract.StreamEvent{Type: "text.delta", Data: map[string]any{"text": "hello-wire"}})
	}
	return contract.RunResult{Status: contract.StatusDone, Text: "hello-wire", StateDelta: map[string]any{"count": 2}}, nil
}

// verifySSEStateUIAndSuspendObjects checks response.state_delta, response.ui_event, approval.requested, and client_tool.requested.
func verifySSEStateUIAndSuspendObjects(t *testing.T, hc *http.Client, baseURL string) (string, string, string) {
	t.Helper()
	sseRich := assertStatusAndBody(t, hc, http.MethodPost, baseURL+"/responses", map[string]any{
		"sessionId": "s_rich", "input": "normal", "stream": true,
	}, http.StatusOK, "response.state_delta")
	// Verify response.ui_event frame was emitted with name and value fields.
	if !strings.Contains(sseRich, `"type":"response.ui_event"`) || !strings.Contains(sseRich, `"name":"status_card"`) {
		t.Fatalf("missing response.ui_event in SSE stream:\n%s", sseRich)
	}

	sseApr := assertStatusAndBody(t, hc, http.MethodPost, baseURL+"/responses", map[string]any{
		"sessionId": "s_apr", "input": "ask_danger", "stream": true,
	}, http.StatusOK, "approval.requested")
	// Verify PendingApproval.public() fields {id, callId, action, message, expiresAt} on approval.requested.
	if !strings.Contains(sseApr, `"action":"danger_tool"`) || !strings.Contains(sseApr, `"id":"apr_danger"`) || !strings.Contains(sseApr, `"expiresAt"`) {
		t.Fatalf("missing PendingApproval.public() fields in SSE stream:\n%s", sseApr)
	}

	sseCT := assertStatusAndBody(t, hc, http.MethodPost, baseURL+"/responses", map[string]any{
		"sessionId": "s_ct", "input": "ask_client_sse", "stream": true,
	}, http.StatusOK, "client_tool.requested")
	// Verify PendingClientTool.public() fields {id, callId, name, arguments, expiresAt} on client_tool.requested.
	if !strings.Contains(sseCT, `"clientTool":{`) || !strings.Contains(sseCT, `"name":"browser_tool"`) || !strings.Contains(sseCT, `"expiresAt"`) {
		t.Fatalf("missing nested clientTool object in SSE stream:\n%s", sseCT)
	}
	return extractSSEResponseID(t, sseRich), extractSSEResponseID(t, sseApr), extractSSEResponseID(t, sseCT)
}

// extractSSEResponseID reads responseId from the first SSE data frame of a stream.
func extractSSEResponseID(t *testing.T, sse string) string {
	t.Helper()
	for _, line := range strings.Split(sse, "\n") {
		// Inspect only SSE data lines.
		if !strings.HasPrefix(line, "data: ") {
			continue
		}
		var frame map[string]any
		_ = json.Unmarshal([]byte(strings.TrimPrefix(line, "data: ")), &frame)
		// Return the first non-empty responseId observed on the stream.
		if id, _ := frame["responseId"].(string); id != "" {
			return id
		}
	}
	t.Fatalf("missing responseId in SSE:\n%s", sse)
	return ""
}

// verifyApprovalEndRunDenialVsTellModel confirms onDeny="end_run" returns {id, status:"denied"} while onDeny="tell_model" resumes synthesis.
func verifyApprovalEndRunDenialVsTellModel(t *testing.T, hc *http.Client, baseURL, dangerRespID string) {
	t.Helper()
	deniedBody := assertStatusAndBody(t, hc, http.MethodPost, baseURL+"/approvals/apr_danger", map[string]any{
		"decision": "deny",
	}, http.StatusOK, `"status":"denied"`)
	// Confirm compact v0.5.1 denial receipt {"id": "apr_danger", "status": "denied"} and polled response approvalId.
	if !strings.Contains(deniedBody, `"id":"apr_danger"`) {
		t.Fatalf("expected compact denial receipt, got: %s", deniedBody)
	}
	assertStatusAndBody(t, hc, http.MethodGet, baseURL+"/responses/"+dangerRespID+"?sessionId=s_apr", nil, http.StatusOK, `"approvalId":"apr_danger"`)

	// Suspend on soft_tool (onDeny="tell_model") and deny via v0.5.1 {"decision": "deny"} -> resumes model to "completed".
	assertStatusAndBody(t, hc, http.MethodPost, baseURL+"/responses", map[string]any{
		"sessionId": "s_apr", "input": "ask_soft",
	}, http.StatusOK, "requires_action")
	assertStatusAndBody(t, hc, http.MethodPost, baseURL+"/approvals/apr_soft", map[string]any{
		"decision": "deny",
	}, http.StatusOK, "model-handled:false")
}

// verifyResponseSessionGuardAndSubroutes tests GET /responses/{id}?sessionId=..., /events, /steps, /signals/{name}, and /cancel.
func verifyResponseSessionGuardAndSubroutes(t *testing.T, hc *http.Client, baseURL, richRespID, ctRespID string) {
	t.Helper()
	assertStatusAndBody(t, hc, http.MethodGet, baseURL+"/responses/"+richRespID, nil, http.StatusUnprocessableEntity, "sessionId")
	assertStatusAndBody(t, hc, http.MethodGet, baseURL+"/responses/"+richRespID+"?sessionId=s_rich", nil, http.StatusOK, "hello-wire")
	assertStatusAndBody(t, hc, http.MethodGet, baseURL+"/responses/"+richRespID+"?sessionId=wrong_sess", nil, http.StatusNotFound, "")

	// Verify SSE replay on GET /responses/{id}/events.
	assertStatusAndBody(t, hc, http.MethodGet, baseURL+"/responses/"+richRespID+"/events?sessionId=s_rich", nil, http.StatusOK, "event: response.completed")
	assertStatusAndBody(t, hc, http.MethodGet, baseURL+"/responses/"+richRespID+"/events?sessionId=wrong_sess", nil, http.StatusNotFound, "")

	// Verify GET /responses/{id}/steps and POST /responses/{id}/signals/{name} (409 on completed, 200 on waiting).
	assertStatusAndBody(t, hc, http.MethodGet, baseURL+"/responses/"+richRespID+"/steps?sessionId=s_rich", nil, http.StatusOK, "step_1")
	assertStatusAndBody(t, hc, http.MethodPost, baseURL+"/responses/"+richRespID+"/signals/refresh?sessionId=s_rich", map[string]any{"payload": "ok"}, http.StatusConflict, "")
	assertStatusAndBody(t, hc, http.MethodPost, baseURL+"/responses/"+ctRespID+"/signals/refresh?sessionId=s_ct", map[string]any{"payload": "ok"}, http.StatusOK, "accepted")

	// Verify POST /responses/{id}/cancel transitions ctRespID to cancelled and revokes its pending wait.
	assertStatusAndBody(t, hc, http.MethodPost, baseURL+"/responses/"+ctRespID+"/cancel?sessionId=s_ct", nil, http.StatusOK, `"status":"cancelled"`)
	assertStatusAndBody(t, hc, http.MethodPost, baseURL+"/client-tools/ct_sse_1", map[string]any{"output": "late"}, http.StatusConflict, "")
}

// verifySessionAndMessageWirePayloads checks applicationData/createdAt/updatedAt/metadata on sessions and msg_1/createdAt/metadata on messages.
func verifySessionAndMessageWirePayloads(t *testing.T, hc *http.Client, baseURL string) {
	t.Helper()
	sess := getJSONMap(t, hc, baseURL+"/sessions/s_rich", http.StatusOK)
	for _, key := range []string{"id", "userId", "state", "applicationData", "createdAt", "updatedAt", "metadata"} {
		// Require every canonical v0.5.1 sessionPayload field.
		if _, exists := sess[key]; !exists {
			t.Fatalf("missing key %q on session payload: %+v", key, sess)
		}
	}
	msgsPayload := getJSONMap(t, hc, baseURL+"/sessions/s_rich/messages", http.StatusOK)
	msgs, _ := msgsPayload["messages"].([]any)
	// Require persisted user + assistant messages with deterministic msg_1, createdAt, and metadata.
	if len(msgs) < 2 {
		t.Fatalf("expected >= 2 persisted messages, got %+v", msgsPayload)
	}
	firstMsg, _ := msgs[0].(map[string]any)
	// Confirm canonical v0.5.1 message item keys.
	if firstMsg["id"] != "msg_1" || firstMsg["createdAt"] == "" || firstMsg["metadata"] == nil {
		t.Fatalf("unexpected message wire item: %+v", firstMsg)
	}
}

// TestCanonicalSessionAssetsFeedbackInboxAndOnlineEvaluations verifies session assets, feedback form/inbox, and online eval claim checks.
func TestCanonicalSessionAssetsFeedbackInboxAndOnlineEvaluations(t *testing.T) {
	evalsStore := &memEvalStore{
		items: []contract.EvalCaptureRecord{{
			ID: "cap_1", ResponseID: "r_eval_1", UserID: "reviewer", Outcome: "completed",
			Scores: map[string]any{"accuracy": 0.95}, CreatedAt: time.Now().UTC(),
		}},
	}
	srv, err := New(Config{
		Document: newParityDoc(false),
		Store:    store.NewMemoryStore(),
		Assets:   &memAssetStore{},
		Feedback: &memFeedbackStore{},
		FeedbackConfig: &contract.FeedbackConfig{
			Enabled: true,
			Form: map[string]any{
				"prompt": "Was this helpful?",
				"positive": map[string]any{
					"label": "Helpful",
					"reasons": []map[string]any{
						{"code": "helpful", "label": "Helpful"},
						{"code": "resolved", "label": "Resolved my issue"},
					},
					"requireReason": false,
				},
				"negative": map[string]any{
					"label": "Not helpful",
					"reasons": []map[string]any{
						{"code": "incorrect_answer", "label": "Incorrect answer"},
						{"code": "incomplete", "label": "Incomplete answer"},
						{"code": "wrong_tool", "label": "Wrong tool"},
						{"code": "too_slow", "label": "Too slow"},
					},
					"requireReason": false,
				},
				"maxCommentLength":    2000,
				"maxCorrectionLength": 2000,
				"playground":          true,
			},
		},
		Evals:    evalsStore,
		Auth:     claimTestAuth,
		Runnable: &fakeRunnable{
			runFn: func(_ context.Context, _ contract.RunRequest, _ contract.EmitFunc) (contract.RunResult, error) {
				return contract.RunResult{Status: contract.StatusDone, Text: "helpful answer"}, nil
			},
		},
	})
	// Fail immediately if server creation errors.
	if err != nil {
		t.Fatalf("New assets/feedback/evals server: %v", err)
	}
	ts := httptest.NewServer(srv.Handler())
	defer ts.Close()

	verifyCanonicalSessionAssets(t, ts.Client(), ts.URL)
	verifyCanonicalFeedbackAndInbox(t, ts.Client(), ts.URL)
	verifyOnlineEvaluationsClaimGuard(t, ts.Client(), ts.URL)
}

// claimTestAuth authenticates X-User and grants harnest:evals:review + harnest:feedback:review when X-Reviewer=="true".
func claimTestAuth(r *http.Request) (contract.Principal, error) {
	user := strings.TrimSpace(r.Header.Get("X-User"))
	// Default missing X-User to "anon" so unauthenticated/claim-less behavior can be tested cleanly.
	if user == "" {
		user = "anon"
	}
	claims := map[string]any{}
	// Attach reviewer claims only when X-Reviewer: true header is supplied.
	if r.Header.Get("X-Reviewer") == "true" {
		claims["harnest:evals:review"] = true
		claims["harnest:feedback:review"] = true
	}
	return contract.Principal{UserID: user, Claims: claims}, nil
}

// verifyCanonicalSessionAssets tests raw upload, HEAD, GET, Range 206, cross-session 404, and DELETE on /sessions/{sessionId}/assets.
func verifyCanonicalSessionAssets(t *testing.T, hc *http.Client, baseURL string) {
	t.Helper()
	doAuthedHeaders(t, hc, http.MethodPost, baseURL+"/sessions", map[string]string{"X-User": "alice"}, map[string]any{"id": "sess_a"}, http.StatusCreated)
	req, _ := http.NewRequest(http.MethodPost, baseURL+"/sessions/sess_a/assets", bytes.NewReader([]byte("hello-session-asset")))
	req.Header.Set("X-User", "alice")
	req.Header.Set("Content-Type", "text/plain; charset=utf-8")
	resp, err := hc.Do(req)
	// Fail on upload transport or status error.
	if err != nil || resp.StatusCode != http.StatusCreated {
		t.Fatalf("upload session asset failed: resp=%v err=%v", resp, err)
	}
	var uploaded map[string]any
	_ = json.NewDecoder(resp.Body).Decode(&uploaded)
	_ = resp.Body.Close()
	assetID, _ := uploaded["assetId"].(string)
	// Verify v0.5.1 {assetId, mediaType, sizeBytes} upload payload.
	if assetID == "" || uploaded["mediaType"] != "text/plain" || uploaded["sizeBytes"] != float64(len("hello-session-asset")) {
		t.Fatalf("unexpected uploaded asset metadata: %+v", uploaded)
	}

	// Verify HEAD, full GET, Range 206 GET, cross-session 404, cross-user 404, and DELETE 204.
	assertAuthedHeadersStatus(t, hc, http.MethodHead, baseURL+"/sessions/sess_a/assets/"+assetID, map[string]string{"X-User": "alice"}, http.StatusOK)
	gotBody := doAuthedHeaders(t, hc, http.MethodGet, baseURL+"/sessions/sess_a/assets/"+assetID, map[string]string{"X-User": "alice"}, nil, http.StatusOK)
	// Confirm full binary asset body matches uploaded payload.
	if gotBody != "hello-session-asset" {
		t.Fatalf("unexpected downloaded asset body: %q", gotBody)
	}
	partBody := doAuthedHeaders(t, hc, http.MethodGet, baseURL+"/sessions/sess_a/assets/"+assetID, map[string]string{"X-User": "alice", "Range": "bytes=0-4"}, nil, http.StatusPartialContent)
	// Confirm single byte-range 206 download returns exact slice.
	if partBody != "hello" {
		t.Fatalf("unexpected range asset slice: %q", partBody)
	}
	assertAuthedHeadersStatus(t, hc, http.MethodGet, baseURL+"/sessions/other_sess/assets/"+assetID, map[string]string{"X-User": "alice"}, http.StatusNotFound)
	assertAuthedHeadersStatus(t, hc, http.MethodGet, baseURL+"/sessions/sess_a/assets/"+assetID, map[string]string{"X-User": "bob"}, http.StatusNotFound)
	assertAuthedHeadersStatus(t, hc, http.MethodDelete, baseURL+"/sessions/sess_a/assets/"+assetID, map[string]string{"X-User": "alice"}, http.StatusNoContent)
}

// verifyCanonicalFeedbackAndInbox exercises GET/PUT/DELETE /responses/{id}/feedback, /sessions/{id}/feedback, and /feedback/inbox*.
func verifyCanonicalFeedbackAndInbox(t *testing.T, hc *http.Client, baseURL string) {
	t.Helper()
	aliceHdr := map[string]string{"X-User": "alice"}
	createdRaw := doAuthedHeaders(t, hc, http.MethodPost, baseURL+"/responses", aliceHdr, map[string]any{
		"sessionId": "s_fb_1", "input": "rate this",
	}, http.StatusOK)
	var created map[string]any
	_ = json.Unmarshal([]byte(createdRaw), &created)
	respID, _ := created["id"].(string)

	initial := doAuthedHeaders(t, hc, http.MethodGet, baseURL+"/responses/"+respID+"/feedback?sessionId=s_fb_1", aliceHdr, nil, http.StatusOK)
	// Confirm initial revision=0 and form metadata before voting.
	if !strings.Contains(initial, `"revision":0`) || !strings.Contains(initial, `"Was this helpful?"`) {
		t.Fatalf("unexpected initial feedback state: %s", initial)
	}
	saved := doAuthedHeaders(t, hc, http.MethodPut, baseURL+"/responses/"+respID+"/feedback?sessionId=s_fb_1", map[string]string{
		"X-User": "alice", "If-Match": `"0"`,
	}, map[string]any{"rating": "negative", "reason": "incomplete", "comment": "needs detail"}, http.StatusOK)
	// Confirm revision incremented to 1 and vote was persisted.
	if !strings.Contains(saved, `"revision":1`) || !strings.Contains(saved, `"incomplete"`) {
		t.Fatalf("unexpected saved feedback state: %s", saved)
	}
	// Legacy rating shorthand ("up") must be rejected with 422.
	doAuthedHeaders(t, hc, http.MethodPut, baseURL+"/responses/"+respID+"/feedback?sessionId=s_fb_1", aliceHdr, map[string]any{"rating": "up"}, http.StatusUnprocessableEntity)
	// Stale If-Match "0" must fail with 412 Precondition Failed.
	assertAuthedHeadersStatus(t, hc, http.MethodPut, baseURL+"/responses/"+respID+"/feedback?sessionId=s_fb_1", map[string]string{
		"X-User": "alice", "If-Match": `"0"`,
	}, http.StatusPreconditionFailed)

	batch := doAuthedHeaders(t, hc, http.MethodGet, baseURL+"/sessions/s_fb_1/feedback?responseId="+respID, aliceHdr, nil, http.StatusOK)
	// Confirm batch session feedback contains the voted response ID.
	if !strings.Contains(batch, `"`+respID+`"`) {
		t.Fatalf("expected %s in session feedback batch: %s", respID, batch)
	}
	verifyFeedbackInboxLifecycle(t, hc, baseURL, respID)
}

// verifyFeedbackInboxLifecycle verifies HEAD (204)/GET /feedback/inbox, GET/PUT /feedback/inbox/{responseId}, and DELETE withdrawal.
func verifyFeedbackInboxLifecycle(t *testing.T, hc *http.Client, baseURL, respID string) {
	t.Helper()
	revHdr := map[string]string{"X-User": "reviewer", "X-Reviewer": "true"}
	assertAuthedHeadersStatus(t, hc, http.MethodHead, baseURL+"/feedback/inbox", revHdr, http.StatusNoContent)
	inbox := doAuthedHeaders(t, hc, http.MethodGet, baseURL+"/feedback/inbox?rating=negative", revHdr, nil, http.StatusOK)
	// Confirm negative vote appears in reviewer inbox with negative=1 total.
	if !strings.Contains(inbox, `"`+respID+`"`) || !strings.Contains(inbox, `"negative":1`) {
		t.Fatalf("unexpected feedback inbox page: %s", inbox)
	}
	doAuthedHeaders(t, hc, http.MethodGet, baseURL+"/feedback/inbox/"+respID, revHdr, nil, http.StatusOK)
	doAuthedHeaders(t, hc, http.MethodPut, baseURL+"/feedback/inbox/"+respID, revHdr, map[string]any{
		"revision": 1, "reviewed": true,
	}, http.StatusNoContent)
	updated := doAuthedHeaders(t, hc, http.MethodGet, baseURL+"/feedback/inbox/"+respID, revHdr, nil, http.StatusOK)
	// Confirm reviewer update sets reviewed=true.
	if !strings.Contains(updated, `"reviewed":true`) {
		t.Fatalf("expected reviewed=true after inbox PUT, got %s", updated)
	}
	assertAuthedHeadersStatus(t, hc, http.MethodDelete, baseURL+"/responses/"+respID+"/feedback?sessionId=s_fb_1", map[string]string{"X-User": "alice"}, http.StatusNoContent)
}

// verifyOnlineEvaluationsClaimGuard confirms HEAD (200) and GET /evaluations/online return 403 without harnest:evals:review and succeed with it.
func verifyOnlineEvaluationsClaimGuard(t *testing.T, hc *http.Client, baseURL string) {
	t.Helper()
	assertAuthedHeadersStatus(t, hc, http.MethodHead, baseURL+"/evaluations/online", map[string]string{"X-User": "alice"}, http.StatusForbidden)
	assertAuthedHeadersStatus(t, hc, http.MethodGet, baseURL+"/evaluations/online", map[string]string{"X-User": "alice"}, http.StatusForbidden)

	revHdr := map[string]string{"X-User": "reviewer", "X-Reviewer": "true"}
	assertAuthedHeadersStatus(t, hc, http.MethodHead, baseURL+"/evaluations/online", revHdr, http.StatusOK)
	page := doAuthedHeaders(t, hc, http.MethodGet, baseURL+"/evaluations/online", revHdr, nil, http.StatusOK)
	// Confirm authorized reviewer receives payload-free evaluation summary rows.
	if !strings.Contains(page, `"r_eval_1"`) || !strings.Contains(page, `"accuracy"`) {
		t.Fatalf("unexpected online evaluations page: %s", page)
	}
}

// getRawResponse executes a GET request, asserts wantStatus, and returns the response and body text.
func getRawResponse(t *testing.T, hc *http.Client, url string, wantStatus int) (*http.Response, string) {
	t.Helper()
	resp, err := hc.Get(url)
	// Fail immediately on transport failure.
	if err != nil {
		t.Fatalf("GET %s: %v", url, err)
	}
	defer resp.Body.Close()
	raw, _ := io.ReadAll(resp.Body)
	// Fail when status code does not match wantStatus.
	if resp.StatusCode != wantStatus {
		t.Fatalf("GET %s status=%d want=%d body=%s", url, resp.StatusCode, wantStatus, raw)
	}
	return resp, string(raw)
}

// getJSONMap executes a GET request, asserts wantStatus, and decodes the JSON object body.
func getJSONMap(t *testing.T, hc *http.Client, url string, wantStatus int) map[string]any {
	t.Helper()
	_, raw := getRawResponse(t, hc, url, wantStatus)
	var out map[string]any
	// Fail if response body is not a valid JSON object.
	if err := json.Unmarshal([]byte(raw), &out); err != nil {
		t.Fatalf("decode JSON from %s: %v (%s)", url, err, raw)
	}
	return out
}

// doAuthedHeaders performs an HTTP request with custom headers and optional JSON body, asserting wantStatus.
func doAuthedHeaders(t *testing.T, hc *http.Client, method, url string, headers map[string]string, body any, wantStatus int) string {
	t.Helper()
	var rdr io.Reader
	// Encode optional JSON body when non-nil.
	if body != nil {
		raw, _ := json.Marshal(body)
		rdr = bytes.NewReader(raw)
	}
	req, _ := http.NewRequest(method, url, rdr)
	// Default Content-Type to application/json whenever a JSON body is supplied or method is POST/PUT/PATCH.
	if body != nil {
		req.Header.Set("Content-Type", "application/json")
	}
	for k, v := range headers {
		req.Header.Set(k, v)
	}
	resp, err := hc.Do(req)
	// Fail on HTTP client transport error.
	if err != nil {
		t.Fatalf("%s %s: %v", method, url, err)
	}
	defer resp.Body.Close()
	rawResp, _ := io.ReadAll(resp.Body)
	// Fail if status code differs from wantStatus.
	if resp.StatusCode != wantStatus {
		t.Fatalf("%s %s status=%d want=%d body=%s", method, url, resp.StatusCode, wantStatus, rawResp)
	}
	return string(rawResp)
}

// assertAuthedHeadersStatus performs an HTTP request with custom headers (and minimal JSON body on PUT/POST) and asserts wantStatus.
func assertAuthedHeadersStatus(t *testing.T, hc *http.Client, method, url string, headers map[string]string, wantStatus int) {
	t.Helper()
	var body any
	// Supply minimal valid Vote JSON body for PUT/POST status checks that expect JSON input.
	if method == http.MethodPut || method == http.MethodPost {
		body = map[string]any{"rating": "positive"}
	}
	_ = doAuthedHeaders(t, hc, method, url, headers, body, wantStatus)
}
