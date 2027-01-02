// Core discovery, /responses, tool execution, and /sessions wire contract tests (WIRE-001..WIRE-009).
package wire

import (
	"net/http"
	"strings"
	"testing"

	"harnest.dev/harnest/contracts/fakellm"
)

// TestWIRE001_Healthz verifies GET /healthz returns HTTP 200 {"status": "ok"} (v0.5.1 _http/routes_meta.py).
func TestWIRE001_Healthz(t *testing.T) {
	eng, _ := core(t, fakellm.Text("ok"))
	body := doJSON(t, eng, http.MethodGet, "/healthz", nil, http.StatusOK)
	// Liveness probe must report status "ok" with no extra failure fields.
	if body["status"] != "ok" {
		t.Fatalf("GET /healthz status=%v want ok", body["status"])
	}
}

// TestWIRE002_AgentDiscovery verifies GET /agent shape and required keys (v0.5.1 _http/routes_meta.py).
func TestWIRE002_AgentDiscovery(t *testing.T) {
	eng, _ := core(t, fakellm.Text("ok"))
	body := doJSON(t, eng, http.MethodGet, "/agent", nil, http.StatusOK)
	for _, key := range []string{"id", "name", "card", "endpoints", "resources"} {
		// Every engine must expose the core discovery fields on /agent.
		if _, ok := body[key]; !ok {
			t.Fatalf("GET /agent missing %q: %+v", key, body)
		}
	}
	endpoints, ok := body["endpoints"].(map[string]any)
	// endpoints must be a JSON object mapping capability names to paths.
	if !ok {
		t.Fatalf("GET /agent endpoints is not an object: %T", body["endpoints"])
	}
	for _, ep := range []string{"responses", "sessions", "sessionMessages"} {
		if _, exists := endpoints[ep]; !exists {
			t.Fatalf("GET /agent endpoints missing %q: %+v", ep, endpoints)
		}
	}
}

// TestWIRE003_ResponsesSync verifies synchronous POST /responses envelope (v0.5.1 _http/routes_responses.py).
func TestWIRE003_ResponsesSync(t *testing.T) {
	eng, fake := core(t, fakellm.Text("hello contract"))
	body := postResponse(t, eng, map[string]any{"input": "ping"})
	// Verify server assigned response id, sessionId, and completed status.
	if id, _ := body["id"].(string); id == "" {
		t.Fatalf("POST /responses missing id: %+v", body)
	}
	if sid, _ := body["sessionId"].(string); sid == "" {
		t.Fatalf("POST /responses missing sessionId: %+v", body)
	}
	if body["status"] != "completed" {
		t.Fatalf("POST /responses status=%v want completed, body=%+v", body["status"], body)
	}
	// Confirm the scripted model output reached the client unmodified.
	if got := responseText(body); !strings.Contains(got, "hello contract") {
		t.Fatalf("POST /responses text=%q want substring %q, body=%+v", got, "hello contract", body)
	}
	// Ensure the engine actually invoked the configured fake LLM endpoint.
	if len(fake.Requests()) == 0 {
		t.Fatalf("expected fake LLM to receive at least 1 request")
	}
}

// TestWIRE004_ResponsesStreamSSE verifies streaming POST /responses SSE frames (v0.5.1 runtime_sse.py).
func TestWIRE004_ResponsesStreamSSE(t *testing.T) {
	eng, _ := core(t, fakellm.Text("streamed hello"))
	resp, events := postSSE(t, eng, "/responses", map[string]any{
		"input":  "stream please",
		"stream": true,
	})
	// Require HTTP 200 and an SSE content type header.
	if resp.StatusCode != http.StatusOK {
		t.Fatalf("POST /responses stream status=%d want 200", resp.StatusCode)
	}
	if ct := resp.Header.Get("Content-Type"); !strings.Contains(ct, "text/event-stream") {
		t.Fatalf("POST /responses stream Content-Type=%q want text/event-stream", ct)
	}
	// Verify non-empty stream and terminal completion event.
	if len(events) == 0 {
		t.Fatalf("expected SSE events, got none")
	}
	if !hasSSEEvent(events, "response.completed") {
		t.Fatalf("SSE stream missing response.completed; saw events=%v", sseEventNames(events))
	}
	joined := collectSSEData(events)
	if !strings.Contains(joined, "streamed") {
		t.Fatalf("SSE stream missing scripted text; data=%s", joined)
	}
}

// TestWIRE005_ToolExecutionAndParallel verifies single and parallel tool calls (v0.5.1 _http/routes_responses.py).
func TestWIRE005_ToolExecutionAndParallel(t *testing.T) {
	eng, fake := core(t, fakellm.Sequence(
		fakellm.Turn{ToolCalls: []fakellm.ToolCall{
			{ID: "call_add_1", Name: "add_numbers", Arguments: `{"a":2,"b":3}`},
			{ID: "call_add_2", Name: "add_numbers", Arguments: `{"a":10,"b":7}`},
		}},
		fakellm.Reply("sum complete"),
	))
	body := postResponse(t, eng, map[string]any{"input": "add numbers"})
	// Verify turn completed after executing both parallel tool calls.
	if body["status"] != "completed" {
		t.Fatalf("tool run status=%v want completed, body=%+v", body["status"], body)
	}
	reqs := fake.Requests()
	// Expect at least two model requests: initial call plus post-tool continuation.
	if len(reqs) < 2 {
		t.Fatalf("expected >=2 fake LLM requests for tool round-trip, got %d", len(reqs))
	}
	results := strings.Join(reqs[len(reqs)-1].ToolResults(), " ")
	// Both computed sums must appear in tool results forwarded back to the model.
	if !strings.Contains(results, "5") || !strings.Contains(results, "17") {
		t.Fatalf("model did not receive expected parallel tool results (5 and 17): %q", results)
	}
}

// TestWIRE006_FailingTool verifies tool failure leaves server healthy and completes or errors cleanly (v0.5.1 _http/routes_responses.py).
func TestWIRE006_FailingTool(t *testing.T) {
	eng, _ := core(t, fakellm.Sequence(
		fakellm.Call("call_fail_1", "failing_tool", `{"reason":"bad-input"}`),
		fakellm.Reply("recovered after tool error"),
	))
	resp, raw := doHTTP(t, eng, http.MethodPost, "/responses", map[string]any{"input": "trigger failure"}, nil)
	// Accept either model-visible recovery (200) or structured failure (500/422), never a crash.
	if resp.StatusCode != http.StatusOK && resp.StatusCode != http.StatusInternalServerError && resp.StatusCode != http.StatusUnprocessableEntity {
		t.Fatalf("failing_tool unexpected status=%d body=%s", resp.StatusCode, string(raw))
	}
	// Server must stay healthy after handling a failing tool invocation.
	health := doJSON(t, eng, http.MethodGet, "/healthz", nil, http.StatusOK)
	if health["status"] != "ok" {
		t.Fatalf("server unhealthy after failing_tool: %+v", health)
	}
}

// TestWIRE007_DeferTask verifies a tool deferring a background task completes cleanly (v0.5.1 runtime_task.py).
func TestWIRE007_DeferTask(t *testing.T) {
	eng, _ := core(t, fakellm.Sequence(
		fakellm.Call("call_defer_1", "defer_task", `{"note":"hello-bg"}`),
		fakellm.Reply("task queued"),
	))
	resp, raw := doHTTP(t, eng, http.MethodPost, "/responses", map[string]any{"input": "queue task"}, nil)
	// Accept 200 completed (task runtime active) or fail clearly with body diagnostics.
	if resp.StatusCode != http.StatusOK {
		t.Fatalf("defer_task status=%d want 200, body=%s", resp.StatusCode, string(raw))
	}
	if !strings.Contains(string(raw), "queued") && !strings.Contains(string(raw), "completed") {
		t.Fatalf("defer_task unexpected body=%s", string(raw))
	}
}

// TestWIRE008_SessionsCRUDAndPatch verifies POST/GET/PATCH/messages/DELETE lifecycle (v0.5.1 _http/routes_sessions.py).
func TestWIRE008_SessionsCRUDAndPatch(t *testing.T) {
	eng, _ := core(t, fakellm.Text("remembered"))
	created := doJSON(t, eng, http.MethodPost, "/sessions", map[string]any{"state": map[string]any{"label": "Contract Session"}}, http.StatusCreated)
	sid, _ := created["id"].(string)
	// Creation must return a stable non-empty session identifier.
	if sid == "" {
		t.Fatalf("POST /sessions missing id: %+v", created)
	}
	fetched := doJSON(t, eng, http.MethodGet, "/sessions/"+sid, nil, http.StatusOK)
	if fetched["id"] != sid {
		t.Fatalf("GET /sessions/%s returned id=%v", sid, fetched["id"])
	}
	list := doJSON(t, eng, http.MethodGet, "/sessions", nil, http.StatusOK)
	if !containsSessionID(list, sid) {
		t.Fatalf("GET /sessions did not list %s: %+v", sid, list)
	}
	patched := doJSON(t, eng, http.MethodPatch, "/sessions/"+sid, map[string]any{"stateDelta": map[string]any{"label": "Renamed Session"}}, http.StatusOK)
	state, _ := patched["state"].(map[string]any)
	// PATCH applies stateDelta directly onto the session's state map.
	if state["label"] != "Renamed Session" {
		t.Fatalf("PATCH /sessions/%s state.label=%v want Renamed Session, body=%+v", sid, state["label"], patched)
	}
	postResponse(t, eng, map[string]any{"sessionId": sid, "input": "hello session"})
	msgs := doJSON(t, eng, http.MethodGet, "/sessions/"+sid+"/messages", nil, http.StatusOK)
	// Transcript must include at least the user turn we just executed.
	if !strings.Contains(mustMarshalString(msgs), "hello session") {
		t.Fatalf("GET /sessions/%s/messages missing turn: %+v", sid, msgs)
	}
	delResp, delRaw := doHTTP(t, eng, http.MethodDelete, "/sessions/"+sid, nil, nil)
	if delResp.StatusCode != http.StatusNoContent {
		t.Fatalf("DELETE /sessions/%s status=%d want 204 body=%s", sid, delResp.StatusCode, string(delRaw))
	}
	afterResp, afterRaw := doHTTP(t, eng, http.MethodGet, "/sessions/"+sid, nil, nil)
	if afterResp.StatusCode != http.StatusNotFound {
		t.Fatalf("GET deleted session status=%d want 404 body=%s", afterResp.StatusCode, string(afterRaw))
	}
}

// TestWIRE009_SessionIsolation verifies cross-session transcript and response isolation (v0.5.1 _http/routes_sessions.py).
func TestWIRE009_SessionIsolation(t *testing.T) {
	eng, _ := core(t, fakellm.Text("isolated answer"))
	sessA := newSession(t, eng)
	sessB := newSession(t, eng)
	resA := postResponse(t, eng, map[string]any{"sessionId": sessA, "input": "secret-alpha-token"})
	ridA, _ := resA["id"].(string)
	// Session B's transcript must never contain session A's user input.
	msgsB := doJSON(t, eng, http.MethodGet, "/sessions/"+sessB+"/messages", nil, http.StatusOK)
	if strings.Contains(mustMarshalString(msgsB), "secret-alpha-token") {
		t.Fatalf("session B leaked session A message: %+v", msgsB)
	}
	// Fetching session A's response under session B's id must return 404.
	crossResp, crossRaw := doHTTP(t, eng, http.MethodGet, "/responses/"+ridA+"?sessionId="+sessB, nil, nil)
	if crossResp.StatusCode != http.StatusNotFound {
		t.Fatalf("cross-session response lookup status=%d want 404 body=%s", crossResp.StatusCode, string(crossRaw))
	}
}

// collectSSEData concatenates all SSE frame data payloads for substring assertions.
func collectSSEData(events []sseEvent) string {
	var b strings.Builder
	for _, ev := range events {
		b.WriteString(ev.Data)
		b.WriteByte('\n')
	}
	return b.String()
}

// containsSessionID checks whether a GET /sessions payload includes id.
func containsSessionID(list map[string]any, id string) bool {
	for _, key := range []string{"sessions", "items", "data"} {
		items, ok := list[key].([]any)
		// Skip absent or non-array container keys.
		if !ok {
			continue
		}
		for _, item := range items {
			if m, ok := item.(map[string]any); ok && m["id"] == id {
				return true
			}
		}
	}
	return false
}

// mustMarshalString encodes a decoded JSON map back into a compact string for content searches.
func mustMarshalString(v map[string]any) string {
	var b strings.Builder
	for k, val := range v {
		b.WriteString(k)
		b.WriteByte(':')
		b.WriteString(stringify(val))
		b.WriteByte(' ')
	}
	return b.String()
}

// stringify recursively converts JSON values into searchable plain text.
func stringify(v any) string {
	switch x := v.(type) {
	case string:
		return x
	case []any:
		var parts []string
		for _, item := range x {
			parts = append(parts, stringify(item))
		}
		return strings.Join(parts, " ")
	case map[string]any:
		return mustMarshalString(x)
	default:
		return ""
	}
}
