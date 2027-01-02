// Approval and client-tool continuation wire contract tests (WIRE-010..WIRE-014).
package wire

import (
	"net/http"
	"strings"
	"testing"

	"harnest.dev/harnest/contracts/fakellm"
)

// TestWIRE010_ApprovalApprove verifies approval suspension and approve resumption (v0.5.1 _http/routes_continuations.py).
func TestWIRE010_ApprovalApprove(t *testing.T) {
	eng, fake := core(t, fakellm.Sequence(
		fakellm.Call("call_app_1", "needs_approval", `{"item":"widget"}`),
		fakellm.Reply("done after approval"),
	))
	initial := postResponse(t, eng, map[string]any{"input": "approve widget"})
	actionType, approvalID, ok := extractPending(initial)
	// Protected tool call must suspend awaiting human_approval instead of executing inline.
	if !ok || actionType != "human_approval" {
		t.Fatalf("expected pending human_approval, got type=%q id=%q body=%+v", actionType, approvalID, initial)
	}
	resumed := doJSON(t, eng, http.MethodPost, "/approvals/"+approvalID, map[string]any{
		"decision": "approve",
	}, http.StatusOK)
	// Approving must run the tool and resume the run to completion.
	if resumed["status"] != "completed" {
		t.Fatalf("POST /approvals/%s status=%v want completed, body=%+v", approvalID, resumed["status"], resumed)
	}
	reqs := fake.Requests()
	if len(reqs) < 2 || !strings.Contains(strings.Join(reqs[len(reqs)-1].ToolResults(), " "), "approved:widget") {
		t.Fatalf("expected approved:widget tool result sent to model; requests=%d", len(reqs))
	}
}

// TestWIRE011_ApprovalDenyTellModel verifies default onDeny tells the model (v0.5.1 runtime_continuation.py).
func TestWIRE011_ApprovalDenyTellModel(t *testing.T) {
	eng, fake := core(t, fakellm.Sequence(
		fakellm.Call("call_deny_1", "needs_approval", `{"item":"gadget"}`),
		fakellm.Reply("acknowledged denial"),
	))
	initial := postResponse(t, eng, map[string]any{"input": "try gadget"})
	_, approvalID, ok := extractPending(initial)
	if !ok {
		t.Fatalf("expected pending approval before deny, got %+v", initial)
	}
	resumed := doJSON(t, eng, http.MethodPost, "/approvals/"+approvalID, map[string]any{
		"decision": "deny",
	}, http.StatusOK)
	// Default onDeny=tell_model must continue the run back to the model and complete.
	if resumed["status"] != "completed" {
		t.Fatalf("deny tell_model status=%v want completed, body=%+v", resumed["status"], resumed)
	}
	if len(fake.Requests()) < 2 {
		t.Fatalf("expected model to be called again after tell_model denial, got %d requests", len(fake.Requests()))
	}
}

// TestWIRE012_ApprovalDenyEndRun verifies onDeny=end_run stops without calling the model (v0.5.1 runtime_continuation.py).
func TestWIRE012_ApprovalDenyEndRun(t *testing.T) {
	eng, fake := core(t, fakellm.Sequence(
		fakellm.Call("call_end_1", "end_run_denied", `{"item":"vault"}`),
		fakellm.Reply("should never be requested"),
	))
	initial := postResponse(t, eng, map[string]any{"input": "open vault"})
	_, approvalID, ok := extractPending(initial)
	if !ok {
		t.Fatalf("expected pending approval for end_run_denied, got %+v", initial)
	}
	before := len(fake.Requests())
	resp, raw := doHTTP(t, eng, http.MethodPost, "/approvals/"+approvalID, map[string]any{
		"decision": "deny",
	}, nil)
	// Denying an end_run tool returns 200 with terminal cancelled/failed/denied/completed status.
	if resp.StatusCode != http.StatusOK {
		t.Fatalf("end_run deny status=%d want 200 body=%s", resp.StatusCode, string(raw))
	}
	// Crucial invariant: the model must NOT receive a follow-up request on end_run denial.
	if after := len(fake.Requests()); after != before {
		t.Fatalf("end_run denial called model again (before=%d after=%d)", before, after)
	}
}

// TestWIRE013_ApprovalEdgeCases verifies unknown, foreign-session, and consumed approval errors (v0.5.1 _http/routes_continuations.py).
func TestWIRE013_ApprovalEdgeCases(t *testing.T) {
	eng, _ := core(t, fakellm.Sequence(
		fakellm.Call("call_edge_1", "needs_approval", `{"item":"once"}`),
		fakellm.Reply("finished"),
	))
	// Unknown approval id must return 404 with a structured JSON error body.
	missResp, missRaw := doHTTP(t, eng, http.MethodPost, "/approvals/nonexistent-approval-id", map[string]any{"decision": "approve"}, nil)
	if missResp.StatusCode != http.StatusNotFound {
		t.Fatalf("unknown approval status=%d want 404 body=%s", missResp.StatusCode, string(missRaw))
	}
	assertErrorBody(t, missRaw, "unknown approval")

	initial := postResponse(t, eng, map[string]any{"input": "once"})
	_, approvalID, ok := extractPending(initial)
	if !ok {
		t.Fatalf("expected pending approval, got %+v", initial)
	}
	// First approval consumes the continuation.
	doJSON(t, eng, http.MethodPost, "/approvals/"+approvalID, map[string]any{"decision": "approve"}, http.StatusOK)
	// Replaying an already-consumed approval must fail with 404 or 409.
	replayResp, replayRaw := doHTTP(t, eng, http.MethodPost, "/approvals/"+approvalID, map[string]any{"decision": "approve"}, nil)
	if replayResp.StatusCode != http.StatusNotFound && replayResp.StatusCode != http.StatusConflict {
		t.Fatalf("consumed approval replay status=%d want 404/409 body=%s", replayResp.StatusCode, string(replayRaw))
	}
	assertErrorBody(t, replayRaw, "consumed approval replay")
}

// TestWIRE014_ClientToolRoundTrip verifies client-hosted tool suspension and resumption (v0.5.1 _http/routes_continuations.py).
func TestWIRE014_ClientToolRoundTrip(t *testing.T) {
	eng, fake := core(t, fakellm.Sequence(
		fakellm.Call("call_ct_1", "pick_color", `{"palette":"cool"}`),
		fakellm.Reply("color selected"),
	))
	initial := postResponse(t, eng, map[string]any{"input": "pick a color"})
	actionType, requestID, ok := extractPending(initial)
	// Client-hosted tool must suspend with client_tool action rather than running on the server.
	if !ok || actionType != "client_tool" {
		t.Fatalf("expected pending client_tool, got type=%q id=%q body=%+v", actionType, requestID, initial)
	}
	resumed := doJSON(t, eng, http.MethodPost, "/client-tools/"+requestID, map[string]any{
		"output": "teal",
	}, http.StatusOK)
	if resumed["status"] != "completed" {
		t.Fatalf("POST /client-tools/%s status=%v want completed, body=%+v", requestID, resumed["status"], resumed)
	}
	reqs := fake.Requests()
	if len(reqs) < 2 || !strings.Contains(strings.Join(reqs[len(reqs)-1].ToolResults(), " "), "teal") {
		t.Fatalf("model did not receive client tool output 'teal'; requests=%d", len(reqs))
	}
}
