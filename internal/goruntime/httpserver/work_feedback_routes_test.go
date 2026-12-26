// Package httpserver tests verify Engineer 5A-2 deliverables: principal forwarding, hook invariants,
// asset inspection, coordinator signals, live work scheduler CRUD, feedback inbox/stores, online eval counters,
// session guards/plugins, UI sink, custom routes, A2A streaming/subscribe/HTTP+JSON, and AG-UI guards.
package httpserver

import (
	"bytes"
	"context"
	"encoding/binary"
	"encoding/json"
	"hash/crc32"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"testing"
	"testing/fstest"
	"time"

	"harnest.dev/harnest/internal/agentir"
	"harnest.dev/harnest/internal/goruntime/contract"
	"harnest.dev/harnest/internal/goruntime/durability"
	"harnest.dev/harnest/internal/goruntime/evals"
	"harnest.dev/harnest/internal/goruntime/feedback"
	"harnest.dev/harnest/internal/goruntime/security"
	"harnest.dev/harnest/internal/goruntime/store"
	"harnest.dev/harnest/internal/goruntime/work"
)

// scriptedHookExecutor returns caller-supplied HookResponses per phase while recording received HookRequests.
type scriptedHookExecutor struct {
	mu      sync.Mutex
	calls   []contract.HookRequest
	handler func(req contract.HookRequest) (contract.HookResponse, error)
}

// RunPhase records req and delegates response selection to handler when provided.
func (h *scriptedHookExecutor) RunPhase(_ context.Context, req contract.HookRequest) (contract.HookResponse, error) {
	h.mu.Lock()
	h.calls = append(h.calls, req)
	fn := h.handler
	h.mu.Unlock()
	if fn != nil {
		return fn(req)
	}
	return contract.HookResponse{}, nil
}

// TestAgentPrincipalForwardingAndHookInvariants checks principal forwarding, user_id immutability,
// fail-closed empty auth, after_http status overrides on errors, and on_http_error principal attribution.
func TestAgentPrincipalForwardingAndHookInvariants(t *testing.T) {
	verifyAgentPrincipalForwardedAndAfterOverride(t)
	verifyAuthHookImmutabilityAndFailClosed(t)
	verifySecurityBuiltInModes(t)
}

// newPrincipalTestHooks builds a scripted HookExecutor for principal forwarding and error status override checks.
func newPrincipalTestHooks(sawErrPrincipal *string) *scriptedHookExecutor {
	return &scriptedHookExecutor{handler: func(req contract.HookRequest) (contract.HookResponse, error) {
		switch req.Phase {
		case contract.PhaseHTTPAgentPrincipal:
			return contract.HookResponse{AgentPrincipal: &contract.AgentRuntimePrincipal{Subject: "agent:svc", Permissions: []string{"tools:read"}}}, nil
		case contract.PhaseAfterHTTP:
			// Override 404 responses to 418 to prove after_http runs on 4xx/5xx and can override status.
			if code, _ := req.Payload["status_code"].(int); code == http.StatusNotFound {
				return contract.HookResponse{StatusCode: http.StatusTeapot, Headers: map[string]string{"X-After-Err": "yes"}}, nil
			}
		case contract.PhaseOnHTTPError:
			*sawErrPrincipal = req.Principal.UserID
		}
		return contract.HookResponse{}, nil
	}}
}

// verifyAgentPrincipalForwardedAndAfterOverride proves PhaseHTTPAgentPrincipal propagates into r.Context()
// and after_http / on_http_error run with the authenticated principal on 4xx/5xx responses.
func verifyAgentPrincipalForwardedAndAfterOverride(t *testing.T) {
	t.Helper()
	var sawAP *contract.AgentRuntimePrincipal
	var sawErrPrincipal string
	doc := newTestDoc(false, false, false)
	reqMode := "required"
	doc.Runtime.Server.AgentPrincipal = &reqMode
	srv, err := New(Config{
		Document: doc,
		Hooks:    newPrincipalTestHooks(&sawErrPrincipal),
		Auth:     func(*http.Request) (contract.Principal, error) { return contract.Principal{UserID: "alice"}, nil },
		CustomRoutes: []CustomRoute{{Pattern: "GET /custom/ap", Handler: http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			sawAP = contract.AgentPrincipalFromContext(r.Context())
			writeJSON(w, http.StatusOK, map[string]string{"ok": "1"})
		})}},
		Runnable: &fakeRunnable{},
	})
	if err != nil {
		t.Fatalf("New server: %v", err)
	}
	ts := httptest.NewServer(srv.Handler())
	defer ts.Close()
	assertAgentPrincipalAndErrorHooks(t, ts.Client(), ts.URL, &sawAP, &sawErrPrincipal)
}

// assertAgentPrincipalAndErrorHooks executes the custom route and missing route assertions.
func assertAgentPrincipalAndErrorHooks(t *testing.T, hc *http.Client, baseURL string, sawAP **contract.AgentRuntimePrincipal, sawErrPrincipal *string) {
	t.Helper()
	if resp, _ := rawDo(t, hc, http.MethodGet, baseURL+"/custom/ap", nil, nil); resp.StatusCode != http.StatusOK {
		t.Fatalf("GET /custom/ap status=%d", resp.StatusCode)
	}
	if *sawAP == nil || (*sawAP).Subject != "agent:svc" {
		t.Fatalf("expected forwarded AgentRuntimePrincipal agent:svc, got %+v", *sawAP)
	}
	errResp, _ := rawDo(t, hc, http.MethodGet, baseURL+"/missing-route", nil, nil)
	if errResp.StatusCode != http.StatusTeapot || errResp.Header.Get("X-After-Err") != "yes" || *sawErrPrincipal != "alice" {
		t.Fatalf("unexpected error hook outcome: status=%d hdr=%q errPrincipal=%q", errResp.StatusCode, errResp.Header.Get("X-After-Err"), *sawErrPrincipal)
	}
}

// verifyAuthHookImmutabilityAndFailClosed proves authenticate hooks cannot mutate user_id or return empty auth.
func verifyAuthHookImmutabilityAndFailClosed(t *testing.T) {
	t.Helper()
	// Attempt to mutate an already-authenticated user ID -> must fail closed with 401.
	hooksMutate := &scriptedHookExecutor{handler: func(req contract.HookRequest) (contract.HookResponse, error) {
		if req.Phase == contract.PhaseAuthenticate {
			return contract.HookResponse{Principal: &contract.HookPrincipal{UserID: "mallory"}}, nil
		}
		return contract.HookResponse{}, nil
	}}
	srv1, _ := New(Config{
		Document: newTestDoc(false, false, false),
		Hooks:    hooksMutate,
		Auth:     func(*http.Request) (contract.Principal, error) { return contract.Principal{UserID: "alice"}, nil },
		Runnable: &fakeRunnable{},
	})
	ts1 := httptest.NewServer(srv1.Handler())
	defer ts1.Close()
	if resp, _ := rawDo(t, ts1.Client(), http.MethodGet, ts1.URL+"/agent", nil, nil); resp.StatusCode != http.StatusUnauthorized {
		t.Fatalf("expected user_id mutation rejected with 401, got %d", resp.StatusCode)
	}
	// Empty authenticate result under non-anonymous IR auth mode -> must fail closed with 401.
	doc := newTestDoc(false, false, false)
	doc.Runtime.Auth = &agentir.AuthRuntimeSpec{Mode: "bearer_env"}
	srv2, _ := New(Config{Document: doc, Hooks: &scriptedHookExecutor{}, Runnable: &fakeRunnable{}})
	ts2 := httptest.NewServer(srv2.Handler())
	defer ts2.Close()
	if resp, _ := rawDo(t, ts2.Client(), http.MethodGet, ts2.URL+"/agent", nil, nil); resp.StatusCode != http.StatusUnauthorized {
		t.Fatalf("expected empty authenticate result rejected with 401, got %d", resp.StatusCode)
	}
}

// verifySecurityBuiltInModes smoke-checks anonymous, bearer_env, and header authenticators wired via Server.Auth.
func verifySecurityBuiltInModes(t *testing.T) {
	t.Helper()
	env := "TEST_5A2_BEARER"
	hdr := "X-Api-Key"
	t.Setenv(env, "tok-5a2")
	for _, spec := range []*agentir.AuthRuntimeSpec{
		nil,
		{Mode: "bearer_env", TokenEnv: &env},
		{Mode: "header", HeaderName: &hdr, TokenEnv: &env},
	} {
		auth, err := security.NewAuthenticator(spec)
		if err != nil {
			t.Fatalf("NewAuthenticator(%+v): %v", spec, err)
		}
		srv, _ := New(Config{Document: newTestDoc(false, false, false), Auth: auth.Authenticate, Runnable: &fakeRunnable{}})
		ts := httptest.NewServer(srv.Handler())
		req, _ := http.NewRequest(http.MethodGet, ts.URL+"/agent", nil)
		if spec != nil && spec.Mode == "bearer_env" {
			req.Header.Set("Authorization", "Bearer tok-5a2")
		}
		if spec != nil && spec.Mode == "header" {
			req.Header.Set(hdr, "tok-5a2")
		}
		resp, err := ts.Client().Do(req)
		ts.Close()
		if err != nil || resp.StatusCode != http.StatusOK {
			t.Fatalf("mode %+v expected 200, got resp=%v err=%v", spec, resp, err)
		}
	}
}

// makeMinimalPNG builds a valid PNG signature + IHDR chunk for the requested dimensions.
func makeMinimalPNG(width, height uint32) []byte {
	var buf bytes.Buffer
	buf.Write([]byte{0x89, 'P', 'N', 'G', '\r', '\n', 0x1a, '\n'})
	var ihdr [13]byte
	binary.BigEndian.PutUint32(ihdr[0:4], width)
	binary.BigEndian.PutUint32(ihdr[4:8], height)
	ihdr[8] = 8
	ihdr[9] = 2
	_ = binary.Write(&buf, binary.BigEndian, uint32(len(ihdr)))
	buf.WriteString("IHDR")
	buf.Write(ihdr[:])
	crc := crc32.ChecksumIEEE(append([]byte("IHDR"), ihdr[:]...))
	_ = binary.Write(&buf, binary.BigEndian, crc)
	return buf.Bytes()
}

// TestAssetsInspectSpoofingCapsAndPDFPages verifies sniffing, MIME spoof rejection, pixel cap, and PDF page count.
func TestAssetsInspectSpoofingCapsAndPDFPages(t *testing.T) {
	srv, _ := New(Config{Document: newTestDoc(false, false, false), Store: store.NewMemoryStore(), Assets: &memAssetStore{}, Runnable: &fakeRunnable{}})
	ts := httptest.NewServer(srv.Handler())
	defer ts.Close()
	rawDo(t, ts.Client(), http.MethodPost, ts.URL+"/sessions", map[string]any{"id": "s_asset"}, nil)

	// Spoofed PNG upload must fail with 415.
	if resp := postRawAsset(t, ts.Client(), ts.URL+"/sessions/s_asset/assets", "image/png", []byte("not-a-png")); resp.StatusCode != http.StatusUnsupportedMediaType {
		t.Fatalf("spoofed PNG status=%d want 415", resp.StatusCode)
	}
	// Oversized 16M+ pixel PNG must fail with 415.
	if resp := postRawAsset(t, ts.Client(), ts.URL+"/sessions/s_asset/assets", "image/png", makeMinimalPNG(5000, 5000)); resp.StatusCode != http.StatusUnsupportedMediaType {
		t.Fatalf("oversized PNG status=%d want 415", resp.StatusCode)
	}
	// Unlabelled octet-stream PNG bytes sniff to image/png with metadata dimensions.
	sniffed := readAssetJSON(t, postRawAsset(t, ts.Client(), ts.URL+"/sessions/s_asset/assets", "application/octet-stream", makeMinimalPNG(32, 16)))
	if sniffed["mediaType"] != "image/png" {
		t.Fatalf("expected sniffed image/png, got %+v", sniffed)
	}
	// Minimal PDF counts 2 page leaves in metadata.pageCount.
	pdf := []byte("%PDF-1.4\n1 0 obj << /Type /Pages /Count 2 >> endobj\n2 0 obj << /Type /Page >> endobj\n3 0 obj << /Type /Page >> endobj\n%%EOF\n")
	pdfMeta := readAssetJSON(t, postRawAsset(t, ts.Client(), ts.URL+"/sessions/s_asset/assets", "application/pdf", pdf))["metadata"].(map[string]any)
	if pdfMeta["pageCount"] != float64(2) {
		t.Fatalf("expected PDF pageCount=2, got %+v", pdfMeta)
	}
}

// postRawAsset sends raw bytes with an explicit Content-Type to the session asset upload endpoint.
func postRawAsset(t *testing.T, hc *http.Client, url, contentType string, data []byte) *http.Response {
	t.Helper()
	req, _ := http.NewRequest(http.MethodPost, url, bytes.NewReader(data))
	req.Header.Set("Content-Type", contentType)
	resp, err := hc.Do(req)
	if err != nil {
		t.Fatalf("POST asset %s: %v", contentType, err)
	}
	return resp
}

// readAssetJSON decodes an HTTP response body into a JSON map and asserts 201 Created.
func readAssetJSON(t *testing.T, resp *http.Response) map[string]any {
	t.Helper()
	defer resp.Body.Close()
	raw, _ := io.ReadAll(resp.Body)
	if resp.StatusCode != http.StatusCreated {
		t.Fatalf("expected 201 Created, got %d body=%s", resp.StatusCode, string(raw))
	}
	var out map[string]any
	_ = json.Unmarshal(raw, &out)
	return out
}

// TestDurabilitySignalsWithRunCoordinator verifies 409 on unawaited signals and live wakeup via RunCoordinator.
func TestDurabilitySignalsWithRunCoordinator(t *testing.T) {
	coord := durability.NewRunCoordinator()
	dur := durability.NewMemoryStore(nil)
	_ = dur.SaveRunStatus(context.Background(), contract.RunStatusRecord{RunID: "run_sig", SessionID: "s_sig", UserID: security.AnonymousUserID, Status: "in_progress"})
	srv, _ := New(Config{Document: newTestDoc(false, false, false), Durability: dur, RunCoordinator: coord, Runnable: &fakeRunnable{}})
	ts := httptest.NewServer(srv.Handler())
	defer ts.Close()

	// Unawaited signal must return 409 Conflict.
	if resp, _ := rawDo(t, ts.Client(), http.MethodPost, ts.URL+"/responses/run_sig/signals/resume?sessionId=s_sig", map[string]any{"payload": map[string]any{"go": true}}, nil); resp.StatusCode != http.StatusConflict {
		t.Fatalf("unawaited signal status=%d want 409", resp.StatusCode)
	}
	gotCh := make(chan map[string]any, 1)
	go func() {
		p, err := coord.WaitForSignal(context.Background(), "run_sig", "resume", 2*time.Second)
		if err == nil {
			gotCh <- p
		}
	}()
	// Wait briefly for the waiter goroutine to register on RunCoordinator.
	for i := 0; i < 50 && !coord.HasSignalWaiter("run_sig", "resume"); i++ {
		time.Sleep(5 * time.Millisecond)
	}
	if resp, _ := rawDo(t, ts.Client(), http.MethodPost, ts.URL+"/responses/run_sig/signals/resume?sessionId=s_sig", map[string]any{"payload": map[string]any{"go": true}}, nil); resp.StatusCode != http.StatusOK {
		t.Fatalf("awaited signal status=%d want 200", resp.StatusCode)
	}
	select {
	case got := <-gotCh:
		if got["go"] != true {
			t.Fatalf("unexpected signal payload: %+v", got)
		}
	case <-time.After(time.Second):
		t.Fatalf("timed out waiting for RunCoordinator signal wakeup")
	}
}

// TestWorkCancelAndDynamicCronLiveScheduler verifies Playground Work cancels live tasks and manages live dynamic crons.
func TestWorkCancelAndDynamicCronLiveScheduler(t *testing.T) {
	sched := work.NewScheduler(work.Config{
		Handler: func(ctx context.Context, _ contract.DeferTaskEffect) (any, error) {
			<-ctx.Done()
			return nil, ctx.Err()
		},
	})
	doc := newTestDoc(false, false, false)
	doc.Runtime.Server.Playground = true
	doc.Tasks = map[string]agentir.TaskSpec{"job": {Name: "job"}}
	pgFS := fstest.MapFS{"index.html": {Data: []byte("<html></html>")}}
	srv, _ := New(Config{Document: doc, Work: sched, PlaygroundFS: pgFS, Runnable: &fakeRunnable{}})
	ts := httptest.NewServer(srv.Handler())
	defer ts.Close()

	taskID, err := sched.Enqueue(context.Background(), contract.DeferTaskEffect{Task: "job"})
	if err != nil {
		t.Fatalf("Enqueue: %v", err)
	}
	if resp, _ := rawDo(t, ts.Client(), http.MethodPost, ts.URL+"/_harnest/work/tasks/"+taskID+"/cancel", map[string]any{}, nil); resp.StatusCode != http.StatusOK {
		t.Fatalf("cancel task status=%d want 200", resp.StatusCode)
	}
	verifyDynamicCronLifecycleOnScheduler(t, ts.Client(), ts.URL, sched)
}

// verifyDynamicCronLifecycleOnScheduler exercises create/edit/pause/resume/delete through HTTP onto work.Scheduler.
func verifyDynamicCronLifecycleOnScheduler(t *testing.T, hc *http.Client, baseURL string, sched *work.Scheduler) {
	t.Helper()
	created := postJSONMap(t, hc, baseURL+"/_harnest/work/crons", map[string]any{"key": "nightly", "task": "job", "expression": "0 1 * * *"}, http.StatusOK)
	id, _ := created["id"].(string)
	if len(sched.ListDynamicCrons()) != 1 || sched.ListDynamicCrons()[0].ID != id {
		t.Fatalf("expected dynamic cron %q registered on live Scheduler, got %+v", id, sched.ListDynamicCrons())
	}
	mustStatus(t, hc, http.MethodPatch, baseURL+"/_harnest/work/crons/"+id, map[string]any{"expression": "0 2 * * *", "revision": 0}, http.StatusOK)
	mustStatus(t, hc, http.MethodPost, baseURL+"/_harnest/work/crons/"+id+"/status", map[string]any{"status": "paused"}, http.StatusOK)
	if st, ok := sched.GetDynamicCron(id); !ok || st.Status != work.CronStatusPaused || st.Schedule != "0 2 * * *" {
		t.Fatalf("unexpected paused Scheduler state: %+v ok=%v", st, ok)
	}
	mustStatus(t, hc, http.MethodPost, baseURL+"/_harnest/work/crons/"+id+"/status", map[string]any{"status": "active"}, http.StatusOK)
	if st, ok := sched.GetDynamicCron(id); !ok || st.Status != work.CronStatusActive {
		t.Fatalf("unexpected resumed Scheduler state: %+v ok=%v", st, ok)
	}
	mustStatus(t, hc, http.MethodDelete, baseURL+"/_harnest/work/crons/"+id, nil, http.StatusOK)
	if len(sched.ListDynamicCrons()) != 0 {
		t.Fatalf("expected dynamic cron removed from Scheduler")
	}
}

// mustStatus executes an HTTP JSON request and fails the test when the status differs from want.
func mustStatus(t *testing.T, hc *http.Client, method, url string, body any, want int) {
	t.Helper()
	if resp, _ := rawDo(t, hc, method, url, body, nil); resp.StatusCode != want {
		t.Fatalf("%s %s status=%d want %d", method, url, resp.StatusCode, want)
	}
}

// TestFeedbackSameOriginInboxAuthPaginationAndDurableHooks verifies D6-036 through D6-040 feedback invariants.
func TestFeedbackSameOriginInboxAuthPaginationAndDurableHooks(t *testing.T) {
	durable := feedback.NewMemoryStateStore()
	outbox := feedback.NewMemoryOutbox()
	doc := newTestDoc(false, false, false)
	doc.Runtime.Server.Feedback = true
	srv, _ := New(Config{
		Document:             doc,
		DurableFeedbackStore: durable,
		FeedbackOutbox:       outbox,
		Auth:                 claimTestAuth,
		Runnable:             &fakeRunnable{},
	})
	ts := httptest.NewServer(srv.Handler())
	defer ts.Close()

	// Cross-origin GET must return 403.
	if resp, _ := rawDo(t, ts.Client(), http.MethodGet, ts.URL+"/responses/r1/feedback", nil, map[string]string{"X-User": "alice", "Origin": "https://evil.example"}); resp.StatusCode != http.StatusForbidden {
		t.Fatalf("cross-origin GET feedback status=%d want 403", resp.StatusCode)
	}
	// Authenticated caller without harnest:feedback:review must get 403 on inbox.
	if resp, _ := rawDo(t, ts.Client(), http.MethodGet, ts.URL+"/feedback/inbox", nil, map[string]string{"X-User": "alice"}); resp.StatusCode != http.StatusForbidden {
		t.Fatalf("unauthorized inbox status=%d want 403", resp.StatusCode)
	}
	verifyFeedbackPaginationAndReviewGuards(t, ts.Client(), ts.URL, outbox)
}

// verifyFeedbackPaginationAndReviewGuards checks keyset nextCursor, withdrawn exclusion, and review revision/vote guards.
func verifyFeedbackPaginationAndReviewGuards(t *testing.T, hc *http.Client, baseURL string, outbox *feedback.MemoryOutbox) {
	t.Helper()
	alice := map[string]string{"X-User": "alice"}
	rev := map[string]string{"X-User": "reviewer", "X-Reviewer": "true"}
	rawDo(t, hc, http.MethodPut, baseURL+"/responses/r1/feedback", map[string]any{"rating": "positive"}, alice)
	time.Sleep(2 * time.Millisecond)
	rawDo(t, hc, http.MethodPut, baseURL+"/responses/r2/feedback", map[string]any{"rating": "negative"}, alice)
	rawDo(t, hc, http.MethodPut, baseURL+"/responses/r3/feedback", map[string]any{"rating": "positive"}, alice)
	rawDo(t, hc, http.MethodDelete, baseURL+"/responses/r3/feedback", nil, alice)

	page1 := getJSONMapHeaders(t, hc, baseURL+"/feedback/inbox?limit=1", rev)
	if page1["eligible"] != float64(2) || page1["nextCursor"] == nil {
		t.Fatalf("expected eligible=2 (excluding withdrawn) and non-nil nextCursor, got %+v", page1)
	}
	cursor := page1["nextCursor"].(string)
	page2 := getJSONMapHeaders(t, hc, baseURL+"/feedback/inbox?limit=1&cursor="+cursor, rev)
	if len(page2["items"].([]any)) != 1 || page2["nextCursor"] != nil {
		t.Fatalf("unexpected page2: %+v", page2)
	}
	// Missing revision and vote mutation must both fail with 422.
	if resp, _ := rawDo(t, hc, http.MethodPut, baseURL+"/feedback/inbox/r1", map[string]any{"reviewed": true}, rev); resp.StatusCode != http.StatusUnprocessableEntity {
		t.Fatalf("review PUT without revision status=%d want 422", resp.StatusCode)
	}
	if resp, _ := rawDo(t, hc, http.MethodPut, baseURL+"/feedback/inbox/r1", map[string]any{"revision": 1, "vote": map[string]any{"rating": "negative"}}, rev); resp.StatusCode != http.StatusUnprocessableEntity {
		t.Fatalf("review PUT with vote mutation status=%d want 422", resp.StatusCode)
	}
	if due, _ := outbox.ClaimDue(context.Background(), time.Now().UTC(), 10); len(due) == 0 {
		t.Fatalf("expected FeedbackOutbox populated by vote writes")
	}
}

// cursorEvalStore implements onlineEvalCursorStore to prove direct cursor pagination avoids over-fetching.
type cursorEvalStore struct {
	items     []contract.EvalCaptureRecord
	lastLimit int
}

// Save appends rec in memory.
func (c *cursorEvalStore) Save(_ context.Context, rec contract.EvalCaptureRecord) error {
	c.items = append(c.items, rec)
	return nil
}

// Get finds one record by ID.
func (c *cursorEvalStore) Get(_ context.Context, id string) (*contract.EvalCaptureRecord, error) {
	for i := range c.items {
		if c.items[i].ID == id {
			cp := c.items[i]
			return &cp, nil
		}
	}
	return nil, nil
}

// List implements contract.EvalCaptureStore with limit capping.
func (c *cursorEvalStore) List(_ context.Context, limit int) ([]contract.EvalCaptureRecord, error) {
	c.lastLimit = limit
	if limit > len(c.items) {
		limit = len(c.items)
	}
	return c.items[:limit], nil
}

// ListPage returns exactly limit records starting at offset cursor without over-fetching.
func (c *cursorEvalStore) ListPage(_ context.Context, cursor string, limit int) ([]contract.EvalCaptureRecord, string, error) {
	c.lastLimit = limit
	if cursor == "next" && len(c.items) > 1 {
		return c.items[1:], "", nil
	}
	if len(c.items) > 1 {
		return c.items[:1], "next", nil
	}
	return c.items, "", nil
}

// TestOnlineEvalCountersAndCursorPagination verifies real OnlineCounters headers and native cursor paging.
func TestOnlineEvalCountersAndCursorPagination(t *testing.T) {
	reg := evals.NewPolicyRegistry(&evals.EnvConfig{OnlineEnabled: true, CaptureEnabled: true, CaptureSampleRate: 1.0})
	_ = reg.RegisterOnline(evals.OnlinePolicy{
		Name: "p1", PolicyVersion: "v1", Selector: evals.Selector{SampleRate: 1.0},
		Evaluate: func(context.Context, evals.OnlineEvent) (map[string]any, error) {
			return map[string]any{"ok": 1.0}, nil
		},
	})
	_, _ = reg.Process(context.Background(), evals.OnlineEvent{ResponseID: "r1", Outcome: "completed"})
	reg.RecordPersisted()

	cs := &cursorEvalStore{items: []contract.EvalCaptureRecord{{ID: "e1", ResponseID: "r1"}, {ID: "e2", ResponseID: "r2"}}}
	srv, _ := New(Config{
		Document:       newTestDoc(false, false, false),
		Evals:          cs,
		PolicyRegistry: reg,
		Auth: func(*http.Request) (contract.Principal, error) {
			return contract.Principal{UserID: "rev", Claims: map[string]any{"harnest:evals:review": true}}, nil
		},
		Runnable: &fakeRunnable{},
	})
	ts := httptest.NewServer(srv.Handler())
	defer ts.Close()
	resp, _ := rawDo(t, ts.Client(), http.MethodGet, ts.URL+"/evaluations/online?limit=1", nil, nil)
	if resp.Header.Get("X-Harnest-Online-offered") != "1" || resp.Header.Get("X-Harnest-Online-persisted") != "1" || cs.lastLimit != 1 {
		t.Fatalf("unexpected online eval headers/limit: offered=%s persisted=%s limit=%d", resp.Header.Get("X-Harnest-Online-offered"), resp.Header.Get("X-Harnest-Online-persisted"), cs.lastLimit)
	}
}

// TestDiscoveryProtectedStatePluginsUISinkDecisionAndCustomRoutes covers D1-049, D5-006, D2-004, D2-045, D1-064, and D5-035.
func TestDiscoveryProtectedStatePluginsUISinkDecisionAndCustomRoutes(t *testing.T) {
	// Decision event translation accepts both underscore and dotted spellings.
	if name, frame, ok := translateStreamEvent(contract.StreamEvent{Type: "decision.result", Data: map[string]any{"value": "approve"}}, 1, "r", "s"); !ok || name != "response.decision_result" || frame["value"] != "approve" {
		t.Fatalf("expected decision.result translated, got ok=%v name=%s frame=%+v", ok, name, frame)
	}
	// Reserved path collision must fail server construction.
	for _, pat := range []string{"GET /healthz", "GET /_harnest/work", "POST /responses"} {
		if _, err := New(Config{Document: newTestDoc(false, false, false), CustomRoutes: []CustomRoute{{Pattern: pat, Handler: http.NotFoundHandler()}}, Runnable: &fakeRunnable{}}); err == nil {
			t.Fatalf("expected reserved custom route %q rejected", pat)
		}
	}
	verifySessionGuardsPluginsAndUISink(t)
}

// verifySessionGuardsPluginsAndUISink exercises protected state 400 rejection, plugin echo, discovery flag, and UIEventSink SSE.
func verifySessionGuardsPluginsAndUISink(t *testing.T) {
	t.Helper()
	type uiKey struct{}
	var invokerSeen bool
	srv, err := New(Config{
		Document:               newTestDoc(false, false, false),
		Store:                  store.NewMemoryStore(),
		ProtectedStatePrefixes: []string{"_sec_"},
		AttachUIEventSink: func(ctx context.Context, emit UIEventSinkCallback) context.Context {
			return context.WithValue(ctx, uiKey{}, emit)
		},
		CustomRoutes: []CustomRoute{{Pattern: "GET /custom/inv", Handler: http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			invokerSeen = AgentInvokerFromContext(r.Context()) != nil
			writeJSON(w, http.StatusOK, map[string]bool{"ok": invokerSeen})
		})}},
		Runnable: &fakeRunnable{runFn: func(ctx context.Context, _ contract.RunRequest, _ contract.EmitFunc) (contract.RunResult, error) {
			if sink, ok := ctx.Value(uiKey{}).(UIEventSinkCallback); ok {
				_ = sink(ctx, map[string]any{"name": "toast", "value": map[string]any{"msg": "hi"}})
			}
			return contract.RunResult{Status: contract.StatusDone, Text: "done"}, nil
		}},
	})
	if err != nil {
		t.Fatalf("New server: %v", err)
	}
	ts := httptest.NewServer(srv.Handler())
	defer ts.Close()

	agentInfo := getJSONMapHeaders(t, ts.Client(), ts.URL+"/agent", nil)
	if _, ok := agentInfo["agentPrincipalProjectionComplete"].(bool); !ok {
		t.Fatalf("expected agentPrincipalProjectionComplete in GET /agent: %+v", agentInfo)
	}
	mustStatus(t, ts.Client(), http.MethodPost, ts.URL+"/sessions", map[string]any{"state": map[string]any{"_harnest_x": 1}}, http.StatusBadRequest)
	created := postJSONMap(t, ts.Client(), ts.URL+"/sessions", map[string]any{"plugins": []any{"helper-plugin"}}, http.StatusCreated)
	sid := created["id"].(string)
	mustStatus(t, ts.Client(), http.MethodPatch, ts.URL+"/sessions/"+sid, map[string]any{"stateDelta": map[string]any{"_sec_tok": "x"}}, http.StatusBadRequest)
	if meta := created["metadata"].(map[string]any); len(meta["plugins"].([]any)) != 1 {
		t.Fatalf("expected metadata.plugins echoed, got %+v", meta)
	}
	mustStatus(t, ts.Client(), http.MethodGet, ts.URL+"/custom/inv", nil, http.StatusOK)
	if !invokerSeen {
		t.Fatalf("expected AgentInvoker bound on custom route")
	}
	assertUIEventInSSE(t, ts.Client(), ts.URL)
}

// assertUIEventInSSE verifies AttachUIEventSink delivers live response.ui_event SSE frames.
func assertUIEventInSSE(t *testing.T, hc *http.Client, baseURL string) {
	t.Helper()
	sseResp, err := hc.Post(baseURL+"/responses", "application/json", strings.NewReader(`{"input":"hi","stream":true}`))
	if err != nil {
		t.Fatalf("stream POST: %v", err)
	}
	raw, _ := io.ReadAll(sseResp.Body)
	_ = sseResp.Body.Close()
	if !strings.Contains(string(raw), "response.ui_event") {
		t.Fatalf("expected response.ui_event in SSE stream, got %s", string(raw))
	}
}

// TestA2AStreamingSubscribeCustomHTTPJSONAndAGUI covers D5-019, D5-021, D5-023, D5-032, and D5-034.
func TestA2AStreamingSubscribeCustomHTTPJSONAndAGUI(t *testing.T) {
	dur := durability.NewMemoryStore(nil)
	doc := newTestDoc(true, true, false)
	allowThinking := true
	doc.Agents = map[string]agentir.AgentSpec{
		"main": {Name: "main", OutputPolicy: &agentir.OutputPolicySpec{Thinking: &allowThinking}},
	}
	doc.Runtime.AgentCard = map[string]any{
		"supportedInterfaces": []map[string]any{
			{"protocolBinding": "HTTP+JSON", "url": "https://fused.example/custom-a2a"},
		},
	}
	srv, err := New(Config{
		Document:   doc,
		Durability: dur,
		Runnable: &fakeRunnable{runFn: func(_ context.Context, req contract.RunRequest, emit contract.EmitFunc) (contract.RunResult, error) {
			if req.Input == "deny" {
				return contract.RunResult{Status: contract.StatusFailed, ErrorCode: "approval_denied"}, nil
			}
			if emit != nil {
				emit(contract.StreamEvent{Type: "thinking", Data: map[string]any{"text": "plan"}})
			}
			return contract.RunResult{Status: contract.StatusSuspended, Suspend: &contract.SuspendInfo{ContinuationID: "ext_1", Reason: "external_wait", Message: "wait"}}, nil
		}},
	})
	if err != nil {
		t.Fatalf("New A2A/AG-UI server: %v", err)
	}
	ts := httptest.NewServer(srv.Handler())
	defer ts.Close()
	verifyA2AStreamCustomBaseAndSubscribe(t, ts.Client(), ts.URL, dur)
	verifyAGUIDenyAndPrivateInput(t, ts.Client(), ts.URL)
}

// verifyA2AStreamCustomBaseAndSubscribe checks custom HTTP+JSON route, intermediate frames, and live subscribe tailing.
func verifyA2AStreamCustomBaseAndSubscribe(t *testing.T, hc *http.Client, baseURL string, dur *durability.MemoryStore) {
	t.Helper()
	streamResp, err := hc.Post(baseURL+"/custom-a2a/message:stream", "application/json", strings.NewReader(`{"message":{"parts":[{"text":"hi"}]}}`))
	if err != nil {
		t.Fatalf("POST custom-a2a stream: %v", err)
	}
	raw, _ := io.ReadAll(streamResp.Body)
	_ = streamResp.Body.Close()
	if !strings.Contains(string(raw), `"type":"thinking"`) {
		t.Fatalf("expected metadata.harnest.type=thinking frame, got %s", string(raw))
	}
	_ = dur.SaveA2ATask(context.Background(), contract.A2ATaskRecord{ID: "tail_1", UserID: security.AnonymousUserID, State: "working", Payload: map[string]any{"id": "tail_1", "status": map[string]any{"state": "working"}}, UpdatedAt: time.Now().UTC()})
	go func() {
		time.Sleep(30 * time.Millisecond)
		_ = dur.SaveA2ATask(context.Background(), contract.A2ATaskRecord{ID: "tail_1", UserID: security.AnonymousUserID, State: "completed", Payload: map[string]any{"id": "tail_1", "status": map[string]any{"state": "completed"}}, UpdatedAt: time.Now().UTC()})
	}()
	subResp, err := hc.Get(baseURL + "/custom-a2a/tasks/tail_1:subscribe")
	if err != nil {
		t.Fatalf("GET subscribe: %v", err)
	}
	subRaw, _ := io.ReadAll(subResp.Body)
	_ = subResp.Body.Close()
	if !strings.Contains(string(subRaw), `"working"`) || !strings.Contains(string(subRaw), `"completed"`) {
		t.Fatalf("expected subscribe tail to emit working then completed, got %s", string(subRaw))
	}
}

// verifyAGUIDenyAndPrivateInput checks private_input co-send 400, RUN_ERROR on denial, and harnest.external_wait.
func verifyAGUIDenyAndPrivateInput(t *testing.T, hc *http.Client, baseURL string) {
	t.Helper()
	if resp, _ := rawDo(t, hc, http.MethodPost, baseURL+"/agui", map[string]any{"input": "x", "private_input": "y"}, nil); resp.StatusCode != http.StatusBadRequest {
		t.Fatalf("expected private_input co-send 400, got %d", resp.StatusCode)
	}
	denyResp, _ := hc.Post(baseURL+"/agui", "application/json", strings.NewReader(`{"input":"deny"}`))
	denyRaw, _ := io.ReadAll(denyResp.Body)
	_ = denyResp.Body.Close()
	if !strings.Contains(string(denyRaw), "RUN_ERROR") || !strings.Contains(string(denyRaw), "approval was denied") {
		t.Fatalf("expected RUN_ERROR approval was denied, got %s", string(denyRaw))
	}
	extResp, _ := hc.Post(baseURL+"/agui", "application/json", strings.NewReader(`{"input":"ext"}`))
	extRaw, _ := io.ReadAll(extResp.Body)
	_ = extResp.Body.Close()
	if !strings.Contains(string(extRaw), "harnest.external_wait") {
		t.Fatalf("expected harnest.external_wait custom frame, got %s", string(extRaw))
	}
}

// getJSONMapHeaders sends an authenticated GET and decodes its JSON object response.
func getJSONMapHeaders(t *testing.T, hc *http.Client, url string, headers map[string]string) map[string]any {
	t.Helper()
	resp, raw := rawDo(t, hc, http.MethodGet, url, nil, headers)
	if resp.StatusCode != http.StatusOK {
		t.Fatalf("GET %s status=%d body=%s", url, resp.StatusCode, string(raw))
	}
	var out map[string]any
	_ = json.Unmarshal(raw, &out)
	return out
}
