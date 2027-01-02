// Regression tests verifying Pass 2 HTTP feedback, continuation replay, client-tool outputSchema, and inputSchema status codes.
package httpserver

import (
	"bytes"
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"harnest.dev/harnest/internal/agentir"
	"harnest.dev/harnest/internal/goruntime/contract"
	"harnest.dev/harnest/internal/goruntime/security"
	"harnest.dev/harnest/internal/goruntime/store"
)

// newAnonymousFeedbackTestServer builds an unauthenticated feedback-enabled server with one recorded neutral response.
func newAnonymousFeedbackTestServer(t *testing.T) *Server {
	t.Helper()
	anonAuth, err := security.NewAuthenticator(nil)
	if err != nil {
		t.Fatalf("NewAuthenticator(nil): %v", err)
	}
	// Mirror runtime.go which installs an anonymous authenticator yielding security.AnonymousUserID when no auth is configured.
	doc := newTestDoc(false, false, false)
	doc.Runtime.Server.Feedback = true
	srv, err := New(Config{
		Document: doc,
		Store:    store.NewMemoryStore(),
		Auth:     anonAuth.Authenticate,
		Runnable: &fakeRunnable{runFn: func(_ context.Context, _ contract.RunRequest, _ contract.EmitFunc) (contract.RunResult, error) {
			return contract.RunResult{Status: contract.StatusDone, Text: "ok"}, nil
		}},
	})
	if err != nil {
		t.Fatalf("New server: %v", err)
	}
	srv.recordResponse(context.Background(), "resp_anon_1", security.AnonymousUserID, "sess_anon_1", "completed", map[string]any{"id": "resp_anon_1", "status": "completed"}, "")
	return srv
}

// serveFeedbackTestReq dispatches one synthetic HTTP request with optional JSON body and cookie against handler.
func serveFeedbackTestReq(handler http.Handler, method, path, body string, cookie *http.Cookie) *httptest.ResponseRecorder {
	var reader *strings.Reader
	if body != "" {
		reader = strings.NewReader(body)
	}
	var req *http.Request
	if reader != nil {
		req = httptest.NewRequest(method, path, reader)
		req.Header.Set("Content-Type", "application/json")
	} else {
		req = httptest.NewRequest(method, path, nil)
	}
	// Attach browser ownership cookie when exercising follow-up scoped requests.
	if cookie != nil {
		req.AddCookie(cookie)
	}
	rec := httptest.NewRecorder()
	handler.ServeHTTP(rec, req)
	return rec
}

// mustFindResponseCookie finds the named cookie in rec or fails the test if missing or blank.
func mustFindResponseCookie(t *testing.T, rec *httptest.ResponseRecorder, name string) *http.Cookie {
	t.Helper()
	for _, c := range rec.Result().Cookies() {
		// Capture the minted anonymous ownership cookie for follow-up reads and inbox calls.
		if c.Name == name && strings.TrimSpace(c.Value) != "" {
			return c
		}
	}
	t.Fatalf("expected non-empty %s Set-Cookie header, got %+v", name, rec.Result().Cookies())
	return nil
}

// TestAnonymousFeedbackClaimAndInboxWithoutAuth verifies unauthenticated anonymous callers can vote, read back, and query their scoped inbox.
func TestAnonymousFeedbackClaimAndInboxWithoutAuth(t *testing.T) {
	srv := newAnonymousFeedbackTestServer(t)
	h := srv.Handler()

	// First PUT without a cookie should claim the unvoted neutral response and mint _harnest_fb_anon.
	putRec := serveFeedbackTestReq(h, http.MethodPut, "/responses/resp_anon_1/feedback?sessionId=sess_anon_1", `{"rating":"positive"}`, nil)
	if putRec.Code != http.StatusOK {
		t.Fatalf("expected 200 on anonymous PUT feedback, got %d: %s", putRec.Code, putRec.Body.String())
	}
	anonCookie := mustFindResponseCookie(t, putRec, feedbackAnonCookieName)

	// Follow-up GET with the same cookie should succeed and return the submitted vote.
	getRec := serveFeedbackTestReq(h, http.MethodGet, "/responses/resp_anon_1/feedback?sessionId=sess_anon_1", "", anonCookie)
	if getRec.Code != http.StatusOK || !strings.Contains(getRec.Body.String(), `"positive"`) {
		t.Fatalf("expected 200 with positive vote, got %d: %s", getRec.Code, getRec.Body.String())
	}

	// Anonymous local Playground HEAD/GET /feedback/inbox must return 204/200 scoped to the cookie rather than 403.
	if headRec := serveFeedbackTestReq(h, http.MethodHead, "/feedback/inbox", "", anonCookie); headRec.Code != http.StatusNoContent {
		t.Fatalf("expected 204 on anonymous HEAD /feedback/inbox, got %d", headRec.Code)
	}
	inboxRec := serveFeedbackTestReq(h, http.MethodGet, "/feedback/inbox", "", anonCookie)
	if inboxRec.Code != http.StatusOK || !strings.Contains(inboxRec.Body.String(), "resp_anon_1") {
		t.Fatalf("expected 200 inbox containing resp_anon_1, got %d: %s", inboxRec.Code, inboxRec.Body.String())
	}

	// A different anonymous browser cookie must be blocked from reading the claimed response.
	foreignCookie := &http.Cookie{Name: feedbackAnonCookieName, Value: "different-browser-token"}
	if otherRec := serveFeedbackTestReq(h, http.MethodGet, "/responses/resp_anon_1/feedback?sessionId=sess_anon_1", "", foreignCookie); otherRec.Code != http.StatusNotFound {
		t.Fatalf("expected 404 for foreign anonymous cookie, got %d: %s", otherRec.Code, otherRec.Body.String())
	}
}

// TestClientToolOutputSchemaValidationAndReplayTerminal verifies non-private client-tool outputSchema rejection and SSE replay closure after resume.
func TestClientToolOutputSchemaValidationAndReplayTerminal(t *testing.T) {
	anonAuth, err := security.NewAuthenticator(nil)
	if err != nil {
		t.Fatalf("NewAuthenticator(nil): %v", err)
	}
	doc := newTestDoc(false, false, false)
	doc.Tools = map[string]agentir.ToolSpec{
		"current_page": {
			Name:    "current_page",
			Runtime: agentir.ToolRuntimeSpec{Kind: "client"},
			Options: &agentir.ToolOptionsSpec{ClientTool: true},
			OutputSchema: map[string]any{
				"type":     "object",
				"required": []any{"title", "url"},
				"properties": map[string]any{
					"title": map[string]any{"type": "string"},
					"url":   map[string]any{"type": "string"},
				},
			},
		},
	}
	srv, err := New(Config{
		Document: doc,
		Store:    store.NewMemoryStore(),
		Auth:     anonAuth.Authenticate,
		Runnable: &fakeRunnable{
			runFn: func(_ context.Context, _ contract.RunRequest, _ contract.EmitFunc) (contract.RunResult, error) {
				return contract.RunResult{Status: contract.StatusDone, Text: "ok"}, nil
			},
			resumeFn: func(_ context.Context, _ contract.ResumeRequest, emit contract.EmitFunc) (contract.RunResult, error) {
				// Emit an intermediate delta frame so replay exercises terminal frame appending on non-empty logs.
				if emit != nil {
					emit(contract.StreamEvent{Type: "output.delta", Data: map[string]any{"delta": "Page received."}})
				}
				return contract.RunResult{Status: contract.StatusDone, Text: "Page received."}, nil
			},
		},
	})
	if err != nil {
		t.Fatalf("New server: %v", err)
	}
	_ = srv.durability.SaveWait(context.Background(), contract.WaitRecord{
		ContinuationID: "ct_1",
		RunID:          "resp_ct_1",
		SessionID:      "sess_ct_1",
		UserID:         security.AnonymousUserID,
		Reason:         suspendReasonClientTool,
		Payload:        map[string]any{"tool": "current_page"},
	})

	// Invalid output violating declared OutputSchema must be rejected with HTTP 400.
	badReq := httptest.NewRequest(http.MethodPost, "/client-tools/ct_1", bytes.NewBufferString(`{"output":{"wrong":123}}`))
	badReq.Header.Set("Content-Type", "application/json")
	badRec := httptest.NewRecorder()
	srv.Handler().ServeHTTP(badRec, badReq)
	if badRec.Code != http.StatusBadRequest {
		t.Fatalf("expected 400 on invalid client-tool outputSchema, got %d: %s", badRec.Code, badRec.Body.String())
	}

	// Valid output resumes the turn and appends a terminal response.completed replay frame so /events finishes immediately.
	goodReq := httptest.NewRequest(http.MethodPost, "/client-tools/ct_1", bytes.NewBufferString(`{"output":{"title":"Docs","url":"https://example.com"}}`))
	goodReq.Header.Set("Content-Type", "application/json")
	goodRec := httptest.NewRecorder()
	srv.Handler().ServeHTTP(goodRec, goodReq)
	if goodRec.Code != http.StatusOK {
		t.Fatalf("expected 200 on valid client-tool output, got %d: %s", goodRec.Code, goodRec.Body.String())
	}
	// Replay endpoint must immediately return the buffered frames and terminate on response.completed without hanging.
	evReq := httptest.NewRequest(http.MethodGet, "/responses/resp_ct_1/events?sessionId=sess_ct_1", nil)
	evReq.Header.Set("Accept", "text/event-stream")
	evRec := httptest.NewRecorder()
	srv.Handler().ServeHTTP(evRec, evReq)
	if evRec.Code != http.StatusOK || !strings.Contains(evRec.Body.String(), "event: response.completed") {
		t.Fatalf("expected immediate 200 SSE replay ending in response.completed, got %d: %s", evRec.Code, evRec.Body.String())
	}
}

// TestClassifyTurnFailureInvalidInputReturns400 verifies agent inputSchema violations map to HTTP 400 Bad Request.
func TestClassifyTurnFailureInvalidInputReturns400(t *testing.T) {
	failure := classifyTurnFailure(contract.RunResult{
		Status:       contract.StatusFailed,
		ErrorCode:    "invalid_input",
		ErrorMessage: "$.body: required field missing",
	}, nil)
	if failure == nil || failure.status != http.StatusBadRequest {
		t.Fatalf("expected HTTP 400 turnFailure for invalid_input, got %+v", failure)
	}
	var payload map[string]any
	rec := httptest.NewRecorder()
	failure.write(rec)
	if err := json.Unmarshal(rec.Body.Bytes(), &payload); err != nil || payload["detail"] != "$.body: required field missing" {
		t.Fatalf("unexpected error JSON body: %s (err=%v)", rec.Body.String(), err)
	}
}
