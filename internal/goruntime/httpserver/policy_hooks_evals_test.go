// Package httpserver tests verify wave 7A-2 closure across policy prefix stripping, HTTP/WS hook
// lifecycle and error sanitization, online eval runtime wiring, durable feedback reads/inbox/cookies,
// privateInput requiredAction metadata, and live work scheduler error propagation.
package httpserver

import (
	"context"
	"encoding/json"
	"errors"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"harnest.dev/harnest/internal/agentir"
	"harnest.dev/harnest/internal/goruntime/contract"
	"harnest.dev/harnest/internal/goruntime/evals"
	"harnest.dev/harnest/internal/goruntime/feedback"
	"harnest.dev/harnest/internal/goruntime/work"
)

// TestStripClientStateStripsProtectedPrefixes verifies D3-044 prefix stripping alongside exact and _harnest* keys.
func TestStripClientStateStripsProtectedPrefixes(t *testing.T) {
	doc := newTestDoc(false, false, false)
	srv, err := New(Config{
		Document:               doc,
		Runnable:               &fakeRunnable{},
		ProtectedStateKeys:     []string{"secret_exact"},
		ProtectedStatePrefixes: []string{"priv_", "internal."},
	})
	// Fail immediately if server initialization returns an error.
	if err != nil {
		t.Fatalf("New: %v", err)
	}
	got := srv.stripClientState(map[string]any{
		"ok_key":       "visible",
		"secret_exact": "nope",
		"_harnest_tok": "nope",
		"priv_ssn":     "nope",
		"internal.id":  "nope",
	})
	// Expect only ok_key to survive stripping of exact, mandatory, and configured prefixes.
	if len(got) != 1 || got["ok_key"] != "visible" {
		t.Fatalf("unexpected stripped state: %+v", got)
	}
}

// TestHTTPHooksAfterOnPreShortCircuitWSAuthAndSanitization verifies D4-002, D4-011, D4-052, and D4-055.
func TestHTTPHooksAfterOnPreShortCircuitWSAuthAndSanitization(t *testing.T) {
	verifyAfterHTTPHookOnShortCircuit(t)
	verifyBeforeHTTPPathRewriteAnd200Finish(t)
	verifyWebSocketUpgradeRunsAuthenticateHook(t)
	verifyAuthAndFeedbackErrorSanitization(t)
}

// verifyBeforeHTTPPathRewriteAnd200Finish confirms before_http can rewrite request paths or short-circuit with 200 OK.
func verifyBeforeHTTPPathRewriteAnd200Finish(t *testing.T) {
	t.Helper()
	hooks := &scriptedHookExecutor{handler: func(req contract.HookRequest) (contract.HookResponse, error) {
		// Rewrite /legacy-agent -> /agent and short-circuit /custom-ping with a 200 JSON payload.
		if req.Phase == contract.PhaseBeforeHTTP {
			if req.Path == "/legacy-agent" {
				return contract.HookResponse{Payload: map[string]any{"rewritten_path": "/agent"}}, nil
			}
			if req.Path == "/custom-ping" {
				return contract.HookResponse{
					StatusCode:   http.StatusOK,
					FinishResult: map[string]any{"ok": true},
					Payload:      map[string]any{"http_finished": true},
				}, nil
			}
		}
		return contract.HookResponse{}, nil
	}}
	srv, _ := New(Config{Document: newTestDoc(false, false, false), Runnable: &fakeRunnable{}, Hooks: hooks})
	ts := httptest.NewServer(srv.Handler())
	defer ts.Close()

	rwResp, rwBody := rawDo(t, ts.Client(), http.MethodGet, ts.URL+"/legacy-agent", nil, nil)
	// Confirm rewritten path reached GET /agent and returned HTTP 200.
	if rwResp.StatusCode != http.StatusOK || !strings.Contains(string(rwBody), `"name"`) {
		t.Fatalf("expected /legacy-agent rewrite to serve /agent, got %d %s", rwResp.StatusCode, string(rwBody))
	}
	finResp, finBody := rawDo(t, ts.Client(), http.MethodGet, ts.URL+"/custom-ping", nil, nil)
	// Confirm 200 early Finish returned JSON payload without invoking downstream 404.
	if finResp.StatusCode != http.StatusOK || !strings.Contains(string(finBody), `"ok":true`) {
		t.Fatalf("expected /custom-ping early 200 finish, got %d %s", finResp.StatusCode, string(finBody))
	}
}

// verifyAfterHTTPHookOnShortCircuit checks after_http runs when before_http rejects a request.
func verifyAfterHTTPHookOnShortCircuit(t *testing.T) {
	t.Helper()
	var sawAfter bool
	hooks := &scriptedHookExecutor{handler: func(req contract.HookRequest) (contract.HookResponse, error) {
		// Reject before_http with 403 to force short-circuit.
		if req.Phase == contract.PhaseBeforeHTTP {
			return contract.HookResponse{StatusCode: http.StatusForbidden, Error: "blocked"}, nil
		}
		// Expect after_http to run and attach a header on the short-circuited response.
		if req.Phase == contract.PhaseAfterHTTP {
			sawAfter = true
			return contract.HookResponse{Headers: map[string]string{"X-After-Short": "yes"}}, nil
		}
		return contract.HookResponse{}, nil
	}}
	srv, _ := New(Config{Document: newTestDoc(false, false, false), Runnable: &fakeRunnable{}, Hooks: hooks})
	ts := httptest.NewServer(srv.Handler())
	defer ts.Close()
	resp, _ := rawDo(t, ts.Client(), http.MethodGet, ts.URL+"/agent", nil, nil)
	// Confirm after_http ran and enriched the short-circuited 403 response.
	if resp.StatusCode != http.StatusForbidden || !sawAfter || resp.Header.Get("X-After-Short") != "yes" {
		t.Fatalf("status=%d sawAfter=%v hdr=%q", resp.StatusCode, sawAfter, resp.Header.Get("X-After-Short"))
	}
}

// verifyWebSocketUpgradeRunsAuthenticateHook confirms Upgrade: websocket requests execute PhaseAuthenticate.
func verifyWebSocketUpgradeRunsAuthenticateHook(t *testing.T) {
	t.Helper()
	var authCalls int
	hooks := &scriptedHookExecutor{handler: func(req contract.HookRequest) (contract.HookResponse, error) {
		// Reject WebSocket upgrades when X-WS-Token is missing.
		if req.Phase == contract.PhaseAuthenticate {
			authCalls++
			if req.Headers["X-Ws-Token"] != "ok" {
				return contract.HookResponse{StatusCode: http.StatusUnauthorized, Error: "secret-db-err"}, nil
			}
		}
		return contract.HookResponse{}, nil
	}}
	srv, _ := New(Config{Document: newTestDoc(false, false, false), Runnable: &fakeRunnable{}, Hooks: hooks})
	req := httptest.NewRequest(http.MethodGet, "/live", nil)
	req.Header.Set("Upgrade", "websocket")
	req.Header.Set("Connection", "Upgrade")
	rec := httptest.NewRecorder()
	srv.Handler().ServeHTTP(rec, req)
	// Expect PhaseAuthenticate to run and reject the upgrade with sanitized 401.
	if authCalls != 1 || rec.Code != http.StatusUnauthorized || strings.Contains(rec.Body.String(), "secret-db-err") {
		t.Fatalf("authCalls=%d code=%d body=%s", authCalls, rec.Code, rec.Body.String())
	}
}

// verifyAuthAndFeedbackErrorSanitization checks raw err.Error() is masked on auth and feedback error hooks.
func verifyAuthAndFeedbackErrorSanitization(t *testing.T) {
	t.Helper()
	srv, _ := New(Config{
		Document: newTestDoc(false, false, false),
		Runnable: &fakeRunnable{},
		Auth: func(_ *http.Request) (contract.Principal, error) {
			return contract.Principal{}, errors.New("sql: sensitive password leak")
		},
	})
	ts := httptest.NewServer(srv.Handler())
	defer ts.Close()
	resp, raw := rawDo(t, ts.Client(), http.MethodGet, ts.URL+"/agent", nil, nil)
	// Auth failure must not expose raw Go error text.
	if resp.StatusCode != http.StatusUnauthorized || strings.Contains(string(raw), "sensitive password") {
		t.Fatalf("expected sanitized 401, got status=%d body=%s", resp.StatusCode, string(raw))
	}
	var gotErr string
	hooks := &scriptedHookExecutor{handler: func(req contract.HookRequest) (contract.HookResponse, error) {
		if req.Phase == contract.PhaseFeedbackOnError {
			gotErr, _ = req.Payload["error"].(string)
		}
		return contract.HookResponse{}, nil
	}}
	srv2, _ := New(Config{Document: newTestDoc(false, false, false), Runnable: &fakeRunnable{}, Hooks: hooks})
	req := httptest.NewRequest(http.MethodPut, "/responses/r1/feedback", nil)
	srv2.runFeedbackError(req, contract.Principal{UserID: "u1"}, "s1", map[string]any{"action": "put"}, http.StatusInternalServerError, "pg://user:secret@db")
	// Server-side feedback error text must be redacted before reaching on_error listeners.
	if strings.Contains(gotErr, "secret") || gotErr != "internal error" {
		t.Fatalf("expected sanitized internal error, got %q", gotErr)
	}
}

// TestMaybeRunOnlineEvalPoliciesDeferredCaptureAndKillSwitch verifies D6-022..030 runtime wiring.
func TestMaybeRunOnlineEvalPoliciesDeferredCaptureAndKillSwitch(t *testing.T) {
	captureDir := t.TempDir()
	capStore, err := evals.NewLocalCaptureStore(captureDir)
	// Fail immediately if temp capture store cannot initialize.
	if err != nil {
		t.Fatalf("NewLocalCaptureStore: %v", err)
	}
	reg := evals.NewPolicyRegistry(&evals.EnvConfig{OnlineEnabled: true, CaptureEnabled: true, CaptureSampleRate: 1.0})
	_ = reg.RegisterOnline(evals.OnlinePolicy{Name: "p_defer", Mode: evals.PolicyModeDefer, Selector: evals.Selector{SampleRate: 1.0}})
	_ = reg.RegisterOnline(evals.OnlinePolicy{Name: "p_cap", Mode: evals.PolicyModeCapture, Selector: evals.Selector{SampleRate: 1.0}})
	deferred := evals.NewDeferredQueue()
	srv, _ := New(Config{
		Document:          newTestDoc(false, false, false),
		Runnable:          &fakeRunnable{},
		PolicyRegistry:    reg,
		DeferredQueue:     deferred,
		LocalCaptureStore: capStore,
	})
	done := contract.RunResult{Status: contract.StatusDone, Text: "answer"}

	// Kill-switch HARNEST_EVAL_ONLINE=off must suppress policy evaluation, defer, and capture.
	t.Setenv("HARNEST_EVAL_ONLINE", "off")
	srv.maybeRunOnlineEval(context.Background(), contract.Principal{UserID: "alice"}, "r_off", "s1", "hi", done)
	if reg.Counters().Offered != 0 || len(deferred.Claim("w1", time.Minute, 10)) != 0 {
		t.Fatalf("expected HARNEST_EVAL_ONLINE=off to skip all online evals")
	}

	// Enabled run must invoke policies, enqueue deferred work, and append a local capture line.
	t.Setenv("HARNEST_EVAL_ONLINE", "on")
	t.Setenv("HARNEST_EVAL_CAPTURE", "on")
	t.Setenv("HARNEST_EVAL_CAPTURE_SAMPLE_RATE", "1.0")
	srv.maybeRunOnlineEval(context.Background(), contract.Principal{UserID: "alice"}, "r_on", "s1", "hi", done)
	assertOnlineEvalArtifacts(t, reg, deferred, capStore)
}

// assertOnlineEvalArtifacts verifies policy counters, deferred lease enqueue, and local capture persistence.
func assertOnlineEvalArtifacts(t *testing.T, reg *evals.PolicyRegistry, deferred *evals.DeferredQueue, capStore *evals.LocalCaptureStore) {
	t.Helper()
	if reg.Counters().Offered != 1 || reg.Counters().Persisted != 1 {
		t.Fatalf("unexpected counters: %+v", reg.Counters())
	}
	if leases := deferred.Claim("w1", time.Minute, 10); len(leases) != 1 || leases[0].Assignment.PolicyName != "p_defer" {
		t.Fatalf("unexpected deferred leases: %+v", leases)
	}
	today := time.Now().UTC().Format("2006-01-02")
	caps, err := capStore.ReadDay(today)
	// Confirm capture file contains the admitted capture record.
	if err != nil || len(caps) != 1 || caps[0].ResponseID != "r_on" {
		t.Fatalf("unexpected captures: caps=%+v err=%v", caps, err)
	}
}

// TestFeedbackDurableReadAnonCookieSinceUntilAnd204 verifies D6-036..042 feedback closure invariants.
func TestFeedbackDurableReadAnonCookieSinceUntilAnd204(t *testing.T) {
	durable := feedback.NewMemoryStateStore()
	doc := newTestDoc(false, false, false)
	doc.Runtime.Server.Feedback = true

	// Write anonymously on server 1 and verify Set-Cookie mints _harnest_fb_anon.
	srv1, _ := New(Config{Document: doc, DurableFeedbackStore: durable, Runnable: &fakeRunnable{}})
	ts1 := httptest.NewServer(srv1.Handler())
	defer ts1.Close()
	putResp, _ := rawDo(t, ts1.Client(), http.MethodPut, ts1.URL+"/responses/r_dur_1/feedback", map[string]any{"rating": "positive"}, nil)
	anonCookie := findCookie(putResp.Cookies(), feedbackAnonCookieName)
	// Expect 200 and a minted HttpOnly _harnest_fb_anon cookie.
	if putResp.StatusCode != http.StatusOK || anonCookie == nil || !anonCookie.HttpOnly {
		t.Fatalf("status=%d cookie=%+v", putResp.StatusCode, anonCookie)
	}

	// Instantiate a brand-new server sharing durable to simulate restart with empty in-memory cache.
	srv2, _ := New(Config{Document: doc, DurableFeedbackStore: durable, Runnable: &fakeRunnable{}})
	ts2 := httptest.NewServer(srv2.Handler())
	defer ts2.Close()
	cookieHdr := map[string]string{"Cookie": anonCookie.Name + "=" + anonCookie.Value}
	verifyRestartedDurableFeedbackReads(t, ts2.Client(), ts2.URL, cookieHdr)
}

// verifyRestartedDurableFeedbackReads checks GET, batch, inbox since/until, and 204 review PUT on a fresh server instance.
func verifyRestartedDurableFeedbackReads(t *testing.T, hc *http.Client, baseURL string, cookieHdr map[string]string) {
	t.Helper()
	got := getJSONMapHeaders(t, hc, baseURL+"/responses/r_dur_1/feedback", cookieHdr)
	// Expect revision=1 read directly from DurableFeedbackStore.
	if got["revision"] != float64(1) || got["vote"] == nil {
		t.Fatalf("expected durable feedback on restarted server, got %+v", got)
	}
	batch := getJSONMapHeaders(t, hc, baseURL+"/sessions/s1/feedback?responseId=r_dur_1", cookieHdr)
	if batch["r_dur_1"] == nil {
		t.Fatalf("expected r_dur_1 in batch durable read: %+v", batch)
	}
	// Inverted window must fail with 422; until=1 must filter out all current votes.
	if resp, _ := rawDo(t, hc, http.MethodGet, baseURL+"/feedback/inbox?since=2&until=1", nil, cookieHdr); resp.StatusCode != http.StatusUnprocessableEntity {
		t.Fatalf("expected 422 for inverted since/until, got %d", resp.StatusCode)
	}
	emptyWin := getJSONMapHeaders(t, hc, baseURL+"/feedback/inbox?until=1", cookieHdr)
	if emptyWin["eligible"] != float64(0) {
		t.Fatalf("expected eligible=0 for until=1, got %+v", emptyWin)
	}
	inbox := getJSONMapHeaders(t, hc, baseURL+"/feedback/inbox", cookieHdr)
	if inbox["eligible"] != float64(1) {
		t.Fatalf("expected durable inbox eligible=1, got %+v", inbox)
	}
	// Review PUT must return 204 No Content and persist reviewed=true.
	revResp, _ := rawDo(t, hc, http.MethodPut, baseURL+"/feedback/inbox/r_dur_1", map[string]any{"revision": 1, "reviewed": true}, cookieHdr)
	if revResp.StatusCode != http.StatusNoContent {
		t.Fatalf("expected 204 on inbox review PUT, got %d", revResp.StatusCode)
	}
	item := getJSONMapHeaders(t, hc, baseURL+"/feedback/inbox/r_dur_1", cookieHdr)
	if item["reviewed"] != true {
		t.Fatalf("expected reviewed=true after 204 PUT, got %+v", item)
	}
}

// findCookie locates a cookie by name from a response cookie slice.
func findCookie(cookies []*http.Cookie, name string) *http.Cookie {
	for _, c := range cookies {
		if c.Name == name {
			return c
		}
	}
	return nil
}

// TestRequiredActionPrivateInputAndSchema verifies D1-052 and D5-009 wire contract fields on suspended client tools.
func TestRequiredActionPrivateInputAndSchema(t *testing.T) {
	doc := newTestDoc(false, false, false)
	doc.Tools = map[string]agentir.ToolSpec{
		"collect_secret": {
			Name:        "collect_secret",
			InputSchema: map[string]any{"type": "object", "properties": map[string]any{"pin": map[string]any{"type": "string"}}},
			Options:     &agentir.ToolOptionsSpec{ClientTool: true, PrivateInput: true},
		},
	}
	srv, _ := New(Config{Document: doc, Runnable: &fakeRunnable{}})
	action := srv.persistSuspendAction(context.Background(), "resp_1", "sess_1", "alice", &contract.SuspendInfo{
		ContinuationID: "ct_1",
		Reason:         suspendReasonClientTool,
		Payload:        map[string]any{"tool_name": "collect_secret", "private_input": true, "input": map[string]any{}},
	})
	// Require privateInput=true and inputSchema emitted on requiredAction.
	if action["privateInput"] != true {
		t.Fatalf("expected privateInput=true, got %+v", action)
	}
	schema, ok := action["inputSchema"].(map[string]any)
	if !ok || schema["type"] != "object" {
		t.Fatalf("expected inputSchema on requiredAction, got %+v", action)
	}
}

// failingDynamicCronDispatcher implements dynamicCronScheduler returning caller-selected errors on mutations.
type failingDynamicCronDispatcher struct {
	updateErr error
	pauseErr  error
	resumeErr error
	deleteErr error
}

// ListTasks satisfies contract.TaskDispatcher.
func (f *failingDynamicCronDispatcher) ListTasks(context.Context) []contract.TaskResult {
	return nil
}

// ListCrons satisfies contract.TaskDispatcher.
func (f *failingDynamicCronDispatcher) ListCrons(context.Context) []string {
	return nil
}

// Enqueue satisfies contract.TaskDispatcher.
func (f *failingDynamicCronDispatcher) Enqueue(context.Context, contract.DeferTaskEffect) (string, error) {
	return "t1", nil
}

// AddDynamicCron accepts cron creation so edit/status/delete can fail afterward.
func (f *failingDynamicCronDispatcher) AddDynamicCron(spec work.DynamicCronSpec) (work.DynamicCronState, error) {
	return work.DynamicCronState{DynamicCronSpec: spec, Status: work.CronStatusActive}, nil
}

// UpdateDynamicCron returns the configured update error.
func (f *failingDynamicCronDispatcher) UpdateDynamicCron(string, work.DynamicCronSpec) (work.DynamicCronState, error) {
	return work.DynamicCronState{}, f.updateErr
}

// PauseDynamicCron returns the configured pause error.
func (f *failingDynamicCronDispatcher) PauseDynamicCron(string) (work.DynamicCronState, error) {
	return work.DynamicCronState{}, f.pauseErr
}

// ResumeDynamicCron returns the configured resume error.
func (f *failingDynamicCronDispatcher) ResumeDynamicCron(string) (work.DynamicCronState, error) {
	return work.DynamicCronState{}, f.resumeErr
}

// DeleteDynamicCron returns the configured delete error.
func (f *failingDynamicCronDispatcher) DeleteDynamicCron(string) error {
	return f.deleteErr
}

// ListDynamicCrons returns an empty slice.
func (f *failingDynamicCronDispatcher) ListDynamicCrons() []work.DynamicCronState {
	return nil
}

// TestWorkDynamicCronSchedulerErrorsPropagated verifies D3-010 returns HTTP errors and rolls back tracker state.
func TestWorkDynamicCronSchedulerErrorsPropagated(t *testing.T) {
	disp := &failingDynamicCronDispatcher{
		updateErr: errors.New("scheduler busy"),
		pauseErr:  work.ErrCronNotFound,
		deleteErr: errors.New("delete refused"),
	}
	doc := newTestDoc(false, false, false)
	doc.Runtime.Server.Playground = true
	doc.Tasks = map[string]agentir.TaskSpec{"job": {Name: "job"}}
	srv, _ := New(Config{Document: doc, Runnable: &fakeRunnable{}, Work: disp})
	ts := httptest.NewServer(srv.Handler())
	defer ts.Close()

	createResp, raw := rawDo(t, ts.Client(), http.MethodPost, ts.URL+"/_harnest/work/crons", map[string]any{
		"key": "daily_job", "task": "job", "expression": "0 9 * * *",
	}, nil)
	if createResp.StatusCode != http.StatusOK {
		t.Fatalf("create cron status=%d body=%s", createResp.StatusCode, string(raw))
	}
	var created map[string]any
	_ = json.Unmarshal(raw, &created)
	id := created["id"].(string)

	// Edit failure must return 409 and leave revision unchanged at 0.
	editResp, _ := rawDo(t, ts.Client(), http.MethodPatch, ts.URL+"/_harnest/work/crons/"+id, map[string]any{
		"expression": "0 10 * * *", "revision": 0,
	}, nil)
	if editResp.StatusCode != http.StatusConflict {
		t.Fatalf("expected 409 on edit failure, got %d", editResp.StatusCode)
	}
	// Pause failure with ErrCronNotFound must return 404.
	pauseResp, _ := rawDo(t, ts.Client(), http.MethodPost, ts.URL+"/_harnest/work/crons/"+id+"/status", map[string]any{
		"status": "paused",
	}, nil)
	if pauseResp.StatusCode != http.StatusNotFound {
		t.Fatalf("expected 404 on pause ErrCronNotFound, got %d", pauseResp.StatusCode)
	}
	// Delete failure must return 409 and keep the cron record present in workTracker.
	delResp, _ := doRawMethod(t, ts.Client(), http.MethodDelete, ts.URL+"/_harnest/work/crons/"+id)
	if delResp.StatusCode != http.StatusConflict {
		t.Fatalf("expected 409 on delete failure, got %d", delResp.StatusCode)
	}
	got := getJSONMapHeaders(t, ts.Client(), ts.URL+"/_harnest/work/crons/"+id, nil)
	if got["revision"] != float64(0) || got["status"] != "active" {
		t.Fatalf("expected rolled-back cron state rev=0 active, got %+v", got)
	}
}

// doRawMethod sends an empty-body HTTP request with the given method and URL.
func doRawMethod(t *testing.T, hc *http.Client, method, url string) (*http.Response, []byte) {
	t.Helper()
	req, err := http.NewRequest(method, url, nil)
	if err != nil {
		t.Fatalf("NewRequest: %v", err)
	}
	resp, err := hc.Do(req)
	if err != nil {
		t.Fatalf("Do: %v", err)
	}
	defer resp.Body.Close()
	b, _ := io.ReadAll(resp.Body)
	return resp, b
}
