// Run cancellation, event replay, durability steps/signals, and strict envelope tests (WIRE-015..WIRE-019).
package wire

import (
	"net/http"
	"strings"
	"testing"
	"time"

	"harnest.dev/harnest/contracts/fakellm"
)

// TestWIRE015_ResponseCancel verifies POST /responses/{id}/cancel error/active contract (v0.5.1 _http/routes_responses.py).
func TestWIRE015_ResponseCancel(t *testing.T) {
	eng, _ := core(t, fakellm.Text("done"))
	sid := newSession(t, eng)
	// Cancelling a missing response must return 404 with a structured JSON error body.
	missResp, missRaw := doHTTP(t, eng, http.MethodPost, "/responses/resp_missing_cancel/cancel?sessionId="+sid, nil, nil)
	if missResp.StatusCode != http.StatusNotFound {
		t.Fatalf("cancel missing response status=%d want 404 body=%s", missResp.StatusCode, string(missRaw))
	}
	assertErrorBody(t, missRaw, "cancel missing response")
}

// TestWIRE016_ResponseEventsReplay verifies GET /responses/{id}/events replays recorded events or returns 404 when checkpointer is inactive (v0.5.1 runtime_event_log.py).
func TestWIRE016_ResponseEventsReplay(t *testing.T) {
	eng, _ := core(t, fakellm.Text("replay me"))
	res := postResponse(t, eng, map[string]any{"input": "record events"})
	rid, _ := res["id"].(string)
	sid, _ := res["sessionId"].(string)
	resp, raw := doHTTP(t, eng, http.MethodGet, "/responses/"+rid+"/events?sessionId="+sid, nil, nil)
	// Runtimes without a checkpointer (e.g. v0.5.1 managed ADK) unmount /events and return 404 with a JSON error body.
	if resp.StatusCode == http.StatusNotFound && eng.Capabilities.Framework == "adk" {
		assertErrorBody(t, raw, "response events unmounted")
		return
	}
	// Durable checkpointer runtimes must replay recorded SSE events (200) ending with response.completed.
	if resp.StatusCode != http.StatusOK {
		t.Fatalf("GET /responses/%s/events status=%d want 200 body=%s", rid, resp.StatusCode, string(raw))
	}
	if len(raw) == 0 || !strings.Contains(string(raw), "response.completed") {
		t.Fatalf("GET /responses/%s/events unexpected body=%q", rid, string(raw))
	}
}

// TestWIRE017_ResponseSteps verifies GET /responses/{id}/steps response contract (v0.5.1 _http/routes_durability.py).
func TestWIRE017_ResponseSteps(t *testing.T) {
	eng, _ := core(t, fakellm.Text("stepped"))
	res := postResponse(t, eng, map[string]any{"input": "check steps"})
	rid, _ := res["id"].(string)
	sid, _ := res["sessionId"].(string)
	resp, raw := doHTTP(t, eng, http.MethodGet, "/responses/"+rid+"/steps?sessionId="+sid, nil, nil)
	// Non-durable runs return 404/409; durable runs return 200 JSON.
	if resp.StatusCode != http.StatusOK && resp.StatusCode != http.StatusNotFound && resp.StatusCode != http.StatusConflict {
		t.Fatalf("GET /responses/%s/steps unexpected status=%d body=%s", rid, resp.StatusCode, string(raw))
	}
	if resp.StatusCode != http.StatusOK {
		assertErrorBody(t, raw, "response steps error")
	}
}

// TestWIRE018_ResponseSignals verifies POST /responses/{id}/signals/{name} error/validation contract (v0.5.1 _http/routes_durability.py).
func TestWIRE018_ResponseSignals(t *testing.T) {
	eng, _ := core(t, fakellm.Text("signaled"))
	res := postResponse(t, eng, map[string]any{"input": "check signals"})
	rid, _ := res["id"].(string)
	sid, _ := res["sessionId"].(string)
	resp, raw := doHTTP(t, eng, http.MethodPost, "/responses/"+rid+"/signals/resume?sessionId="+sid, map[string]any{"payload": map[string]any{"ok": true}}, nil)
	// Completed or non-durable runs reject unexpected signals with 404/409/422.
	if resp.StatusCode != http.StatusNotFound && resp.StatusCode != http.StatusConflict && resp.StatusCode != http.StatusUnprocessableEntity && resp.StatusCode != http.StatusOK {
		t.Fatalf("POST /responses/%s/signals/resume unexpected status=%d body=%s", rid, resp.StatusCode, string(raw))
	}
	if resp.StatusCode >= 400 {
		assertErrorBody(t, raw, "response signal error")
	}
}

// TestWIRE019_ResponseEnvelopeStrictAndStatusPoll verifies unknown POST /responses fields are rejected and GET /responses/{id} polls status (v0.5.1 runtime_contract.py).
func TestWIRE019_ResponseEnvelopeStrictAndStatusPoll(t *testing.T) {
	eng, _ := core(t, fakellm.Text("pollable complete"))
	// v0.5.1 ResponseRequest sets extra="forbid", rejecting undocumented fields like background with 400.
	badResp, badRaw := doHTTP(t, eng, http.MethodPost, "/responses", map[string]any{
		"input":      "reject unknown field",
		"background": true,
	}, nil)
	if badResp.StatusCode != http.StatusBadRequest {
		t.Fatalf("POST /responses with unknown 'background' status=%d want 400 body=%s", badResp.StatusCode, string(badRaw))
	}
	assertErrorBody(t, badRaw, "unknown response field")

	res := postResponse(t, eng, map[string]any{"input": "fetch status"})
	rid, _ := res["id"].(string)
	sid, _ := res["sessionId"].(string)
	var polled map[string]any
	ok := waitUntil(5*time.Second, func() bool {
		resp, raw := doHTTP(t, eng, http.MethodGet, "/responses/"+rid+"?sessionId="+sid, nil, nil)
		if resp.StatusCode != http.StatusOK {
			return false
		}
		polled = parseMapLoose(raw)
		return polled["status"] == "completed"
	})
	if !ok {
		t.Fatalf("GET /responses/%s?sessionId=%s never reported completed; last=%+v", rid, sid, polled)
	}
}

// parseMapLoose decodes JSON into a map, returning nil on invalid input.
func parseMapLoose(raw []byte) map[string]any {
	var out map[string]any
	// Used inside polling loops where transient non-JSON is tolerated until timeout.
	if err := jsonUnmarshal(raw, &out); err != nil {
		return nil
	}
	return out
}
