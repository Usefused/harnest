// Package httpserver route tests verify durability rebuilds, telemetry privacy, card-declared A2A,
// OpenAPI, Playground security, session assets, live WebSockets, TLS config, and legacy alias removal.
package httpserver

import (
	"bytes"
	"context"
	"crypto/ecdsa"
	"crypto/elliptic"
	"crypto/rand"
	"crypto/tls"
	"crypto/x509"
	"crypto/x509/pkix"
	"encoding/json"
	"encoding/pem"
	"fmt"
	"math/big"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"testing/fstest"
	"time"

	"github.com/gorilla/websocket"
	"harnest.dev/harnest/internal/agentir"
	"harnest.dev/harnest/internal/goruntime/contract"
	"harnest.dev/harnest/internal/goruntime/durability"
	"harnest.dev/harnest/internal/goruntime/store"
)

// memAssetStore is an in-memory contract.AssetStore for HTTP asset route tests.
type memAssetStore struct {
	mu   sync.Mutex
	data map[string]*contract.AssetRecord
}

// Put stores an asset record with a generated ID when omitted.
func (m *memAssetStore) Put(_ context.Context, req contract.AssetPutRequest) (*contract.AssetRecord, error) {
	m.mu.Lock()
	defer m.mu.Unlock()
	// Allocate backing map lazily on first write.
	if m.data == nil {
		m.data = map[string]*contract.AssetRecord{}
	}
	id := firstNonEmptyStr(req.ID, newRandomID("asset_"))
	rec := &contract.AssetRecord{
		ID:        id,
		SessionID: req.SessionID,
		UserID:    req.UserID,
		Filename:  req.Filename,
		MimeType:  req.MimeType,
		SizeBytes: int64(len(req.Data)),
		Data:      append([]byte(nil), req.Data...),
		CreatedAt: time.Now().UTC(),
	}
	m.data[id] = rec
	return rec, nil
}

// Get retrieves an asset record by ID.
func (m *memAssetStore) Get(_ context.Context, assetID string) (*contract.AssetRecord, error) {
	m.mu.Lock()
	defer m.mu.Unlock()
	return m.data[assetID], nil
}

// Delete removes an asset record by ID.
func (m *memAssetStore) Delete(_ context.Context, assetID string) error {
	m.mu.Lock()
	defer m.mu.Unlock()
	delete(m.data, assetID)
	return nil
}

// memFeedbackStore is an in-memory contract.FeedbackStore for feedback endpoint tests.
type memFeedbackStore struct {
	mu    sync.Mutex
	items []contract.FeedbackRecord
}

// Save appends a feedback record and returns a pointer copy.
func (m *memFeedbackStore) Save(_ context.Context, rec contract.FeedbackRecord) (*contract.FeedbackRecord, error) {
	m.mu.Lock()
	defer m.mu.Unlock()
	m.items = append(m.items, rec)
	cp := rec
	return &cp, nil
}

// Query filters stored feedback records by user, response, and session.
func (m *memFeedbackStore) Query(_ context.Context, q contract.FeedbackQuery) ([]contract.FeedbackRecord, error) {
	m.mu.Lock()
	defer m.mu.Unlock()
	var out []contract.FeedbackRecord
	for _, item := range m.items {
		// Filter by user ID when requested.
		if q.UserID != "" && item.UserID != q.UserID {
			continue
		}
		// Filter by response ID when requested.
		if q.ResponseID != "" && item.ResponseID != q.ResponseID {
			continue
		}
		out = append(out, item)
	}
	return out, nil
}

// memEvalStore is an in-memory contract.EvalCaptureStore for online eval route tests.
type memEvalStore struct {
	items []contract.EvalCaptureRecord
}

// Save appends an eval capture record.
func (m *memEvalStore) Save(_ context.Context, rec contract.EvalCaptureRecord) error {
	m.items = append(m.items, rec)
	return nil
}

// Get returns a capture by ID when present.
func (m *memEvalStore) Get(_ context.Context, id string) (*contract.EvalCaptureRecord, error) {
	for i := range m.items {
		// Return a copy of the matching capture record.
		if m.items[i].ID == id {
			cp := m.items[i]
			return &cp, nil
		}
	}
	return nil, nil
}

// List returns up to limit captures.
func (m *memEvalStore) List(_ context.Context, limit int) ([]contract.EvalCaptureRecord, error) {
	// Cap slice length when limit is positive and smaller than stored items.
	if limit > 0 && len(m.items) > limit {
		return m.items[:limit], nil
	}
	return m.items, nil
}

// fakeTaskDispatcher implements contract.TaskDispatcher for Playground Work route tests.
type fakeTaskDispatcher struct {
	tasks []contract.TaskResult
	crons []string
}

// Enqueue returns a deterministic fake task ID.
func (f *fakeTaskDispatcher) Enqueue(_ context.Context, _ contract.DeferTaskEffect) (string, error) {
	return "task_1", nil
}

// ListTasks returns configured fake tasks.
func (f *fakeTaskDispatcher) ListTasks(_ context.Context) []contract.TaskResult {
	return f.tasks
}

// ListCrons returns configured fake cron names.
func (f *fakeTaskDispatcher) ListCrons(_ context.Context) []string {
	return f.crons
}

// recordingSpan captures span attributes for privacy verification.
type recordingSpan struct {
	mu    sync.Mutex
	attrs map[string]any
	ended bool
	err   error
}

// SetAttribute records a single span attribute.
func (s *recordingSpan) SetAttribute(key string, value any) {
	s.mu.Lock()
	s.attrs[key] = value
	s.mu.Unlock()
}

// RecordError stores the recorded error.
func (s *recordingSpan) RecordError(err error) {
	s.mu.Lock()
	s.err = err
	s.mu.Unlock()
}

// End marks the span completed.
func (s *recordingSpan) End() {
	s.mu.Lock()
	s.ended = true
	s.mu.Unlock()
}

// recordingTelemetry implements contract.TelemetryRecorder for middleware and audit tests.
type recordingTelemetry struct {
	mu     sync.Mutex
	spans  []*recordingSpan
	audits []contract.AuditEvent
}

// StartSpan creates and records a new recordingSpan.
func (r *recordingTelemetry) StartSpan(ctx context.Context, _ string, attrs map[string]any) (context.Context, contract.TelemetrySpan) {
	sp := &recordingSpan{attrs: map[string]any{}}
	for k, v := range attrs {
		sp.attrs[k] = v
	}
	r.mu.Lock()
	r.spans = append(r.spans, sp)
	r.mu.Unlock()
	return ctx, sp
}

// RecordAudit appends an AuditEvent for verification in Work and control tests.
func (r *recordingTelemetry) RecordAudit(ev contract.AuditEvent) {
	r.mu.Lock()
	r.audits = append(r.audits, ev)
	r.mu.Unlock()
}

// headerAuth returns an AuthFunc that trusts X-User (plus optional X-Eval-Reviewer) and rejects requests missing X-User.
func headerAuth(r *http.Request) (contract.Principal, error) {
	user := r.Header.Get("X-User")
	// Reject unauthenticated requests lacking X-User.
	if user == "" {
		return contract.Principal{}, fmt.Errorf("missing X-User")
	}
	claims := map[string]any{}
	// Grant online evaluation reviewer access when X-Eval-Reviewer is true.
	if r.Header.Get("X-Eval-Reviewer") == "true" {
		claims["harnest:evals:review"] = true
	}
	// Grant Work automation administration access when X-Work-Admin is true.
	if r.Header.Get("X-Work-Admin") == "true" {
		claims["harnest:work:automation"] = true
	}
	return contract.Principal{UserID: user, Claims: claims}, nil
}

// TestDurabilityPersistenceAcrossServerRebuild verifies responses, approvals, and A2A tasks survive Server rebuilds.
func TestDurabilityPersistenceAcrossServerRebuild(t *testing.T) {
	dur := durability.NewMemoryStore(nil)
	sess := store.NewMemoryStore()
	runnable := &fakeRunnable{
		runFn: func(_ context.Context, req contract.RunRequest, _ contract.EmitFunc) (contract.RunResult, error) {
			// Suspend on "pause" input so approval survival across Server rebuilds can be verified.
			if req.Input == "pause" {
				return contract.RunResult{
					Status:  contract.StatusSuspended,
					Suspend: &contract.SuspendInfo{Reason: "approval", ContinuationID: "apr_persist", Message: "ok?"},
				}, nil
			}
			return contract.RunResult{Status: contract.StatusDone, Text: "done"}, nil
		},
		resumeFn: func(_ context.Context, req contract.ResumeRequest, _ contract.EmitFunc) (contract.RunResult, error) {
			return contract.RunResult{Status: contract.StatusDone, Text: "resumed:" + req.ContinuationID}, nil
		},
	}
	doc := newTestDoc(true, true, false)
	srv1, _ := New(Config{Document: doc, Runnable: runnable, Store: sess, Durability: dur, Auth: headerAuth})
	ts1 := httptest.NewServer(srv1.Handler())
	pausedRaw := doAuthedUser(t, ts1.Client(), http.MethodPost, ts1.URL+"/responses", "alice", map[string]any{"sessionId": "s1", "input": "pause"})
	var paused map[string]any
	_ = json.Unmarshal([]byte(pausedRaw), &paused)
	runID, _ := paused["id"].(string)
	doAuthedUser(t, ts1.Client(), http.MethodPost, ts1.URL+"/a2a", "alice", map[string]any{
		"jsonrpc": "2.0", "id": 1, "method": "tasks/send",
		"params": map[string]any{"id": "t1", "message": map[string]any{"parts": []map[string]any{{"text": "hi"}}}},
	})
	ts1.Close()

	// Rebuild a brand new Server instance pointing at the shared DurabilityStore.
	srv2, _ := New(Config{Document: doc, Runnable: runnable, Store: sess, Durability: dur, Auth: headerAuth})
	ts2 := httptest.NewServer(srv2.Handler())
	defer ts2.Close()

	assertUserStatus(t, ts2.Client(), http.MethodGet, ts2.URL+"/responses/"+runID+"?sessionId=s1", "alice", nil, http.StatusOK)
	assertUserStatus(t, ts2.Client(), http.MethodGet, ts2.URL+"/responses/"+runID+"?sessionId=s1", "bob", nil, http.StatusNotFound)
	taskBody := doAuthedUser(t, ts2.Client(), http.MethodPost, ts2.URL+"/a2a", "alice", map[string]any{
		"jsonrpc": "2.0", "id": 2, "method": "tasks/get", "params": map[string]any{"id": "t1"},
	})
	// Confirm persisted A2A task t1 survives Server rebuild.
	if !strings.Contains(taskBody, `"id":"t1"`) {
		t.Fatalf("expected persisted A2A task t1, got %s", taskBody)
	}
	resumed := doAuthedUser(t, ts2.Client(), http.MethodPost, ts2.URL+"/approvals/apr_persist", "alice", map[string]any{"decision": "approve"})
	// Confirm persisted approval wait can be redeemed after Server rebuild.
	if !strings.Contains(resumed, "resumed:apr_persist") {
		t.Fatalf("expected resumed output, got %s", resumed)
	}
	// Replaying the consumed approval must return 404 Approval not found.
	assertUserStatus(t, ts2.Client(), http.MethodPost, ts2.URL+"/approvals/apr_persist", "alice", map[string]any{"decision": "approve"}, http.StatusNotFound)
}

// TestStructuredInputPollingAndTelemetryPrivacy checks schema-typed input on /responses, polling, and safe span attrs.
func TestStructuredInputPollingAndTelemetryPrivacy(t *testing.T) {
	tel := &recordingTelemetry{}
	maxReq := int64(1 << 20)
	timeoutSec := 5.0
	doc := newTestDoc(false, false, true)
	doc.Runtime.Server.MaxRequestBytes = &maxReq
	doc.Runtime.Server.RequestTimeoutSeconds = &timeoutSec
	doc.Agents = map[string]agentir.AgentSpec{
		"main": {Name: "main", Model: "default", InputSchema: map[string]any{"type": "array"}},
	}

	srv, err := New(Config{
		Document:  doc,
		Store:     store.NewMemoryStore(),
		Telemetry: tel,
		Runnable: &fakeRunnable{
			runFn: func(_ context.Context, req contract.RunRequest, _ contract.EmitFunc) (contract.RunResult, error) {
				// Report array part count when structured array input is passed.
				if parts, ok := req.Input.([]any); ok && len(parts) > 0 {
					return contract.RunResult{Status: contract.StatusDone, Text: fmt.Sprintf("parts:%d", len(parts))}, nil
				}
				return contract.RunResult{Status: contract.StatusDone, Text: "done"}, nil
			},
		},
	})
	// Fail immediately if Server construction fails.
	if err != nil {
		t.Fatalf("New: %v", err)
	}
	ts := httptest.NewServer(srv.Handler())
	defer ts.Close()

	// Structured array input on POST /responses for an entrypoint with InputSchema.
	mmBody := assertStatusAndBody(t, ts.Client(), http.MethodPost, ts.URL+"/responses", map[string]any{
		"sessionId": "s_priv",
		"input":     []map[string]any{{"type": "text", "text": "secret-prompt"}},
	}, http.StatusOK, "parts:1")
	var receipt map[string]any
	_ = json.Unmarshal([]byte(mmBody), &receipt)
	respID, _ := receipt["id"].(string)
	assertStatusAndBody(t, ts.Client(), http.MethodGet, ts.URL+"/responses/"+respID+"?sessionId=s_priv", nil, http.StatusOK, "parts:1")

	// Verify span attributes never contain prompt content.
	tel.mu.Lock()
	defer tel.mu.Unlock()
	// Require at least one ended HTTP request span.
	if len(tel.spans) == 0 || !tel.spans[0].ended {
		t.Fatalf("expected ended telemetry span")
	}
	rawAttrs, _ := json.Marshal(tel.spans[0].attrs)
	// Confirm prompt text never leaked into span attributes.
	if strings.Contains(string(rawAttrs), "secret-prompt") {
		t.Fatalf("prompt leaked into span attributes: %s", rawAttrs)
	}
}

// TestAgentCardOpenAPIPlaygroundAndCustomRoutes verifies IR agentCard loading, OpenAPI, Playground assets, and CustomRoutes.
func TestAgentCardOpenAPIPlaygroundAndCustomRoutes(t *testing.T) {
	doc := newTestDoc(true, true, false)
	doc.Runtime.Server.OpenAPI = true
	doc.Runtime.Server.Playground = true
	doc.Runtime.Server.Live = true
	doc.Runtime.AgentCard = map[string]any{
		"version":  "2.4.1",
		"provider": map[string]any{"organization": "Fused"},
		"supportedInterfaces": []map[string]any{{
			"url":             "https://fused.example/v1/rpc",
			"protocolBinding": "JSONRPC",
			"protocolVersion": "1.0",
		}},
	}
	srv := buildFullSurfaceServer(t, doc)
	ts := httptest.NewServer(srv.Handler())
	defer ts.Close()

	verifyDiscoveryAndOpenAPIPurity(t, ts.Client(), ts.URL)
	verifyPlaygroundAndCustomRoutes(t, ts.Client(), ts.URL)
}

// buildFullSurfaceServer constructs a Server with PlaygroundFS, optional stores, and CustomRoutes (including studio/connectors).
func buildFullSurfaceServer(t *testing.T, doc *agentir.Document) *Server {
	t.Helper()
	pgFS := fstest.MapFS{
		"index.html": {Data: []byte("<html><body>playground</body></html>")},
		"app.js":     {Data: []byte("console.log('ok')")},
		".secret":    {Data: []byte("nope")},
	}
	okHandler := http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		writeJSON(w, http.StatusOK, map[string]string{"pong": "yes"})
	})
	srv, err := New(Config{
		Document:     doc,
		PlaygroundFS: pgFS,
		Assets:       &memAssetStore{},
		Feedback:     &memFeedbackStore{},
		Evals:        &memEvalStore{},
		Work:         &fakeTaskDispatcher{},
		CustomRoutes: []CustomRoute{
			{Pattern: "GET /custom/ping", Handler: okHandler},
			{Pattern: "GET /_harnest/authoring", Handler: okHandler},
			{Pattern: "GET /_harnest/studio", Handler: okHandler},
			{Pattern: "GET /_harnest/connectors", Handler: okHandler},
		},
		Runnable: &fakeRunnable{runFn: func(_ context.Context, _ contract.RunRequest, _ contract.EmitFunc) (contract.RunResult, error) {
			return contract.RunResult{Status: contract.StatusDone, Text: "rpc-ok"}, nil
		}},
	})
	// Fail immediately if Server construction panics or returns an error.
	if err != nil {
		t.Fatalf("New full surface server: %v", err)
	}
	return srv
}

// verifyDiscoveryAndOpenAPIPurity checks canonical /agent endpoints, OpenAPI paths, and custom card-declared A2A mounting.
func verifyDiscoveryAndOpenAPIPurity(t *testing.T, hc *http.Client, baseURL string) {
	t.Helper()
	agentBody := assertStatusAndBody(t, hc, http.MethodGet, baseURL+"/agent", nil, http.StatusOK, "2.4.1")
	for _, key := range []string{"openapi", "playground", "live", "assets", "asset", "approvals", "clientTools", "feedback", "feedbackInbox", "onlineEvaluations", "agentCard", "agui"} {
		// Require every canonical v0.5.1 endpoint key when all optional features are enabled.
		if !strings.Contains(agentBody, `"`+key+`"`) {
			t.Fatalf("expected endpoint %q in /agent: %s", key, agentBody)
		}
	}
	for _, removed := range []string{`"continuations"`, `"durability"`, `"evals"`, `"a2aTasks"`} {
		// Ensure removed pre-release endpoint keys never appear on /agent.
		if strings.Contains(agentBody, removed) {
			t.Fatalf("unexpected legacy endpoint %s in /agent: %s", removed, agentBody)
		}
	}
	specBody := assertStatusAndBody(t, hc, http.MethodGet, baseURL+"/openapi.json", nil, http.StatusOK, "/v1/rpc")
	// Ensure removed alias paths are absent from /openapi.json.
	if strings.Contains(specBody, "/ag-ui") || strings.Contains(specBody, "/continuations") || strings.Contains(specBody, "/durability/") {
		t.Fatalf("unexpected legacy paths in /openapi.json: %s", specBody)
	}
	assertStatusAndBody(t, hc, http.MethodGet, baseURL+"/docs", nil, http.StatusOK, "openapi.json")

	// Card declared /v1/rpc, so POST /v1/rpc succeeds while undeclared POST /a2a returns 404.
	assertStatusAndBody(t, hc, http.MethodPost, baseURL+"/v1/rpc", map[string]any{
		"jsonrpc": "2.0", "id": 1, "method": "message/send",
		"params": map[string]any{"message": map[string]any{"parts": []map[string]any{{"text": "hi"}}}},
	}, http.StatusOK, "rpc-ok")
	assertStatusAndBody(t, hc, http.MethodPost, baseURL+"/a2a", map[string]any{"jsonrpc": "2.0", "id": 1, "method": "tasks/list"}, http.StatusNotFound, "")
}

// verifyPlaygroundAndCustomRoutes verifies root Playground HTML, /_harnest/* security, removed /playground 404, and CustomRoutes.
func verifyPlaygroundAndCustomRoutes(t *testing.T, hc *http.Client, baseURL string) {
	t.Helper()
	assertStatusAndBody(t, hc, http.MethodGet, baseURL+"/", nil, http.StatusOK, "playground")
	assertStatusAndBody(t, hc, http.MethodGet, baseURL+"/_harnest/app.js", nil, http.StatusOK, "console.log")
	assertStatusAndBody(t, hc, http.MethodGet, baseURL+"/_harnest/.secret", nil, http.StatusNotFound, "")
	assertStatusAndBody(t, hc, http.MethodGet, baseURL+"/_harnest/../index.html", nil, http.StatusNotFound, "")
	assertStatusAndBody(t, hc, http.MethodGet, baseURL+"/playground", nil, http.StatusNotFound, "")
	assertStatusAndBody(t, hc, http.MethodGet, baseURL+"/playground/app.js", nil, http.StatusNotFound, "")
	assertStatusAndBody(t, hc, http.MethodGet, baseURL+"/custom/ping", nil, http.StatusOK, "yes")
	assertStatusAndBody(t, hc, http.MethodGet, baseURL+"/_harnest/authoring", nil, http.StatusOK, "yes")
	assertStatusAndBody(t, hc, http.MethodGet, baseURL+"/_harnest/studio", nil, http.StatusOK, "yes")
	assertStatusAndBody(t, hc, http.MethodGet, baseURL+"/_harnest/connectors", nil, http.StatusOK, "yes")
}

// TestA2ACardWithoutBindingsAndRootBinding verifies empty supportedInterfaces mounts no RPC route and "/" mounts exact root POST.
func TestA2ACardWithoutBindingsAndRootBinding(t *testing.T) {
	noBindDoc := newTestDoc(true, false, false)
	noBindDoc.Runtime.AgentCard = map[string]any{"version": "1.0.0"}
	noBindSrv, _ := New(Config{
		Document: noBindDoc,
		Runnable: &fakeRunnable{runFn: func(_ context.Context, _ contract.RunRequest, _ contract.EmitFunc) (contract.RunResult, error) {
			return contract.RunResult{Status: contract.StatusDone, Text: "unused"}, nil
		}},
	})
	ts1 := httptest.NewServer(noBindSrv.Handler())
	defer ts1.Close()
	assertStatusAndBody(t, ts1.Client(), http.MethodGet, ts1.URL+"/.well-known/agent-card.json", nil, http.StatusOK, "1.0.0")
	assertStatusAndBody(t, ts1.Client(), http.MethodPost, ts1.URL+"/a2a", map[string]any{"jsonrpc": "2.0", "id": 1, "method": "tasks/list"}, http.StatusNotFound, "")

	rootDoc := newTestDoc(true, false, false)
	rootDoc.Runtime.AgentCard = map[string]any{
		"version": "1.0.0",
		"supportedInterfaces": []map[string]any{{
			"url":             "http://127.0.0.1:1907/",
			"protocolBinding": "JSONRPC",
			"protocolVersion": "1.0",
		}},
	}
	rootSrv, _ := New(Config{
		Document: rootDoc,
		Runnable: &fakeRunnable{runFn: func(_ context.Context, _ contract.RunRequest, _ contract.EmitFunc) (contract.RunResult, error) {
			return contract.RunResult{Status: contract.StatusDone, Text: "root-a2a"}, nil
		}},
	})
	ts2 := httptest.NewServer(rootSrv.Handler())
	defer ts2.Close()
	assertStatusAndBody(t, ts2.Client(), http.MethodPost, ts2.URL+"/", map[string]any{
		"jsonrpc": "2.0", "id": 1, "method": "message/send",
		"params": map[string]any{"message": map[string]any{"parts": []map[string]any{{"text": "hi"}}}},
	}, http.StatusOK, "root-a2a")
	assertStatusAndBody(t, ts2.Client(), http.MethodPost, ts2.URL+"/unmounted", map[string]any{}, http.StatusNotFound, "")
}

// TestCanonicalAssetsResponseControlsFeedbackEvalsAndRemovedAliases exercises v0.5.1 store routes and confirms removed aliases 404.
func TestCanonicalAssetsResponseControlsFeedbackEvalsAndRemovedAliases(t *testing.T) {
	dur := durability.NewMemoryStore(nil)
	_ = dur.SaveWait(context.Background(), contract.WaitRecord{ContinuationID: "w1", RunID: "r1", SessionID: "s1", UserID: "alice", Reason: "approval", Status: "pending", CreatedAt: time.Now().UTC()})
	_ = dur.SaveRunStatus(context.Background(), contract.RunStatusRecord{RunID: "r1", SessionID: "s1", UserID: "alice", Status: "requires_action", Response: map[string]any{"id": "r1", "sessionId": "s1", "status": "requires_action"}})
	evals := &memEvalStore{items: []contract.EvalCaptureRecord{{ID: "ev1", ResponseID: "r1", UserID: "alice", Outcome: "completed"}}}

	srv, _ := New(Config{
		Document:   newTestDoc(false, false, false),
		Store:      store.NewMemoryStore(),
		Durability: dur,
		Assets:     &memAssetStore{},
		Feedback:   &memFeedbackStore{},
		Evals:      evals,
		Auth:       headerAuth,
		Runnable: &fakeRunnable{runFn: func(_ context.Context, _ contract.RunRequest, _ contract.EmitFunc) (contract.RunResult, error) {
			return contract.RunResult{Status: contract.StatusDone, Text: "ok"}, nil
		}},
	})
	ts := httptest.NewServer(srv.Handler())
	defer ts.Close()

	verifySessionAssetsAndCancelFlow(t, ts.Client(), ts.URL)
	verifyFeedbackOnlineEvalAndRemovedRoutes(t, ts.Client(), ts.URL)
}

// verifySessionAssetsAndCancelFlow exercises /sessions/{sessionId}/assets and /responses/{id}/cancel revoking pending approvals.
func verifySessionAssetsAndCancelFlow(t *testing.T, hc *http.Client, baseURL string) {
	t.Helper()
	assertUserStatus(t, hc, http.MethodPost, baseURL+"/sessions", "alice", map[string]any{"id": "s1"}, http.StatusCreated)
	aid := uploadRawSessionAsset(t, hc, baseURL+"/sessions/s1/assets", "alice", "text/plain", []byte("hello-asset"))
	// Verify owner download succeeds with exact binary content.
	if got := doAuthedUser(t, hc, http.MethodGet, baseURL+"/sessions/s1/assets/"+aid, "alice", nil); got != "hello-asset" {
		t.Fatalf("unexpected asset body: %q", got)
	}
	assertUserStatus(t, hc, http.MethodGet, baseURL+"/sessions/s1/assets/"+aid, "bob", nil, http.StatusNotFound)
	assertUserStatus(t, hc, http.MethodDelete, baseURL+"/sessions/s1/assets/"+aid, "alice", nil, http.StatusNoContent)

	// Cancelling r1 via POST /responses/r1/cancel?sessionId=s1 revokes pending approval w1 (409 on resume).
	assertUserStatus(t, hc, http.MethodPost, baseURL+"/responses/r1/cancel?sessionId=s1", "bob", nil, http.StatusNotFound)
	assertUserStatus(t, hc, http.MethodPost, baseURL+"/responses/r1/cancel?sessionId=s1", "alice", nil, http.StatusOK)
	assertUserStatus(t, hc, http.MethodPost, baseURL+"/approvals/w1", "alice", map[string]any{"decision": "approve"}, http.StatusConflict)
}

// uploadRawSessionAsset uploads raw bytes to POST /sessions/{sessionId}/assets and returns the minted assetId.
func uploadRawSessionAsset(t *testing.T, hc *http.Client, url, user, mediaType string, data []byte) string {
	t.Helper()
	req, _ := http.NewRequest(http.MethodPost, url, bytes.NewReader(data))
	req.Header.Set("X-User", user)
	req.Header.Set("Content-Type", mediaType)
	resp, err := hc.Do(req)
	// Fail immediately if upload fails or does not return 201 Created.
	if err != nil || resp.StatusCode != http.StatusCreated {
		t.Fatalf("POST %s failed: resp=%v err=%v", url, resp, err)
	}
	defer resp.Body.Close()
	var meta map[string]any
	_ = json.NewDecoder(resp.Body).Decode(&meta)
	aid, _ := meta["assetId"].(string)
	return aid
}

// verifyFeedbackOnlineEvalAndRemovedRoutes verifies /responses/{id}/feedback, /evaluations/online, and 404 on deleted legacy routes.
func verifyFeedbackOnlineEvalAndRemovedRoutes(t *testing.T, hc *http.Client, baseURL string) {
	t.Helper()
	assertUserStatus(t, hc, http.MethodPut, baseURL+"/responses/r1/feedback?sessionId=s1", "alice", map[string]any{"rating": "positive"}, http.StatusOK)
	assertUserStatus(t, hc, http.MethodGet, baseURL+"/responses/r1/feedback?sessionId=s1", "bob", nil, http.StatusNotFound)

	assertUserStatus(t, hc, http.MethodGet, baseURL+"/evaluations/online", "alice", nil, http.StatusForbidden)
	revReq, _ := http.NewRequest(http.MethodGet, baseURL+"/evaluations/online", nil)
	revReq.Header.Set("X-User", "alice")
	revReq.Header.Set("X-Eval-Reviewer", "true")
	revResp, err := hc.Do(revReq)
	// Require 200 OK when harnest:evals:review == true.
	if err != nil || revResp.StatusCode != http.StatusOK {
		t.Fatalf("GET /evaluations/online failed: resp=%v err=%v", revResp, err)
	}
	_ = revResp.Body.Close()

	// Every deleted non-v0.5.1 alias route must answer 404 Not Found.
	for _, path := range []string{"/assets", "/continuations", "/durability/runs", "/durability/tasks", "/durability/crons", "/feedback", "/evals/captures", "/a2a/tasks", "/ag-ui", "/playground"} {
		assertUserStatus(t, hc, http.MethodGet, baseURL+path, "alice", nil, http.StatusNotFound)
	}
}

// TestA2APaginationAndAGUIResumeAndUIEmit checks JSON-RPC A2A task pagination plus canonical /agui resume, multimodal input, and ui.emit.
func TestA2APaginationAndAGUIResumeAndUIEmit(t *testing.T) {
	dur := durability.NewMemoryStore(nil)
	for i := 0; i < 3; i++ {
		_ = dur.SaveA2ATask(context.Background(), contract.A2ATaskRecord{
			ID: fmt.Sprintf("task_%d", i), UserID: "alice", State: "completed",
			Payload: map[string]any{"id": fmt.Sprintf("task_%d", i)}, UpdatedAt: time.Now().Add(time.Duration(i) * time.Second),
		})
	}
	_ = dur.SaveWait(context.Background(), contract.WaitRecord{ContinuationID: "ag_wait", RunID: "r_ag", SessionID: "t_ag", UserID: "alice", Reason: "approval", Status: "pending", CreatedAt: time.Now().UTC()})

	srv, _ := New(Config{
		Document:   newTestDoc(true, true, false),
		Durability: dur,
		Auth:       headerAuth,
		Runnable: &fakeRunnable{
			runFn: func(_ context.Context, req contract.RunRequest, emit contract.EmitFunc) (contract.RunResult, error) {
				emit(contract.StreamEvent{Type: "ui.emit", Data: map[string]any{"component": "card"}})
				// Return multimodal marker when array content parts were extracted from AG-UI messages.
				if parts, ok := req.Input.([]any); ok && len(parts) > 0 {
					return contract.RunResult{Status: contract.StatusDone, Text: "mm-ok"}, nil
				}
				return contract.RunResult{Status: contract.StatusDone, Text: "ok"}, nil
			},
			resumeFn: func(_ context.Context, req contract.ResumeRequest, emit contract.EmitFunc) (contract.RunResult, error) {
				emit(contract.StreamEvent{Type: "ui.emit", Data: map[string]any{"resumed": req.ContinuationID}})
				return contract.RunResult{Status: contract.StatusDone, Text: "resumed"}, nil
			},
		},
	})
	ts := httptest.NewServer(srv.Handler())
	defer ts.Close()

	// JSON-RPC tasks/list pagination on card-declared /a2a.
	page1 := doAuthedUser(t, ts.Client(), http.MethodPost, ts.URL+"/a2a", "alice", map[string]any{
		"jsonrpc": "2.0", "id": 8, "method": "tasks/list", "params": map[string]any{"limit": 2, "offset": 0},
	})
	// Confirm first page returns nextCursor="2".
	if !strings.Contains(page1, `"nextCursor":"2"`) {
		t.Fatalf("expected nextCursor=2, got %s", page1)
	}
	rpcPage := doAuthedUser(t, ts.Client(), http.MethodPost, ts.URL+"/a2a", "alice", map[string]any{
		"jsonrpc": "2.0", "id": 9, "method": "tasks/list", "params": map[string]any{"limit": 2, "cursor": "2"},
	})
	// Confirm final page returns nextCursor=null.
	if !strings.Contains(rpcPage, `"nextCursor":null`) {
		t.Fatalf("expected final page nextCursor=null, got %s", rpcPage)
	}

	// Canonical /agui multimodal message emits ui.emit CUSTOM event, and canonical resume consumes the wait.
	aguiMM := doAuthedUser(t, ts.Client(), http.MethodPost, ts.URL+"/agui", "alice", map[string]any{
		"threadId": "t_mm",
		"messages": []map[string]any{{"role": "user", "content": []map[string]any{{"type": "text", "text": "look"}}}},
	})
	// Confirm ui.emit CUSTOM frame was streamed over /agui.
	if !strings.Contains(aguiMM, `"name":"ui.emit"`) {
		t.Fatalf("expected ui.emit CUSTOM event, got %s", aguiMM)
	}
	aguiRes := doAuthedUser(t, ts.Client(), http.MethodPost, ts.URL+"/agui", "alice", map[string]any{
		"threadId": "t_ag",
		"resume":   []map[string]any{{"interruptId": "ag_wait", "status": "resolved", "payload": map[string]any{"approved": true}}},
	})
	// Confirm resumed turn emitted the continuation ID and consumed ag_wait.
	if !strings.Contains(aguiRes, `"resumed":"ag_wait"`) {
		t.Fatalf("expected AG-UI resume ui.emit, got %s", aguiRes)
	}
	assertUserStatus(t, ts.Client(), http.MethodPost, ts.URL+"/approvals/ag_wait", "alice", map[string]any{"decision": "approve"}, http.StatusNotFound)
}

// TestLiveWebSocketApprovalResumeLegacyRejectionAndOriginCheck verifies /live connect, approval.decision, legacy rejection, and Origin check.
func TestLiveWebSocketApprovalResumeLegacyRejectionAndOriginCheck(t *testing.T) {
	doc := newTestDoc(false, false, false)
	doc.Runtime.Server.Live = true
	srv, _ := New(Config{
		Document: doc,
		Store:    store.NewMemoryStore(),
		Runnable: &fakeRunnable{
			runFn: func(_ context.Context, req contract.RunRequest, emit contract.EmitFunc) (contract.RunResult, error) {
				emit(contract.StreamEvent{Type: "text.delta", Data: map[string]any{"text": "ws-hi"}})
				// Suspend on approval boundary when input=="suspend".
				if req.Input == "suspend" {
					return contract.RunResult{Status: contract.StatusSuspended, Suspend: &contract.SuspendInfo{Reason: "approval", ContinuationID: "ws_apr", Message: "ok?"}}, nil
				}
				return contract.RunResult{Status: contract.StatusDone, Text: "ws-hi"}, nil
			},
			resumeFn: func(_ context.Context, req contract.ResumeRequest, _ contract.EmitFunc) (contract.RunResult, error) {
				return contract.RunResult{Status: contract.StatusDone, Text: "ws-resumed:" + req.ContinuationID}, nil
			},
		},
	})
	ts := httptest.NewServer(srv.Handler())
	defer ts.Close()
	wsURL := "ws" + strings.TrimPrefix(ts.URL, "http") + "/live"

	// Cross-origin upgrade must fail when AllowRemote is false.
	if _, resp, err := websocket.DefaultDialer.Dial(wsURL, http.Header{"Origin": []string{"https://evil.example"}}); err == nil || resp.StatusCode != http.StatusForbidden {
		t.Fatalf("expected 403 for cross-origin /live dial, err=%v", err)
	}
	verifyLiveFirstFrameMustBeConnect(t, wsURL)
	verifyLiveApprovalAndLegacyFrameRejection(t, wsURL)
}

// verifyLiveFirstFrameMustBeConnect confirms /live rejects a non-connect initial frame with error and 1008 close.
func verifyLiveFirstFrameMustBeConnect(t *testing.T, wsURL string) {
	t.Helper()
	conn, _, err := websocket.DefaultDialer.Dial(wsURL, nil)
	// Fail immediately if WebSocket handshake fails.
	if err != nil {
		t.Fatalf("dial /live: %v", err)
	}
	defer conn.Close()
	_ = conn.WriteJSON(map[string]any{"type": "response.create", "input": "hi"})
	errFrame := waitFrameType(t, conn, "error")
	// Confirm v0.5.1 mandatory connect error wording.
	if errFrame["error"] != "First frame must be a connect request" {
		t.Fatalf("unexpected first-frame error: %+v", errFrame)
	}
}

// verifyLiveApprovalAndLegacyFrameRejection tests connect, legacy frame rejection, and approval.requested -> approval.decision -> approval.resolved.
func verifyLiveApprovalAndLegacyFrameRejection(t *testing.T, wsURL string) {
	t.Helper()
	conn, _, err := websocket.DefaultDialer.Dial(wsURL, nil)
	// Fail immediately if WebSocket handshake fails.
	if err != nil {
		t.Fatalf("dial /live: %v", err)
	}
	defer conn.Close()

	_ = conn.WriteJSON(map[string]any{"type": "connect", "sessionId": "ws_s1"})
	_ = waitFrameType(t, conn, "session.connected")

	// Deleted legacy "run" alias must be rejected as an invalid live input frame.
	_ = conn.WriteJSON(map[string]any{"type": "run", "input": "legacy"})
	legacyErr := waitFrameType(t, conn, "error")
	// Confirm legacy frame alias is rejected without closing the session.
	if legacyErr["error"] != "Invalid live input frame" {
		t.Fatalf("expected legacy run rejection, got %+v", legacyErr)
	}

	_ = conn.WriteJSON(map[string]any{"type": "response.create", "input": "suspend"})
	asked := waitFrameType(t, conn, "approval.requested")
	requires := waitFrameType(t, conn, "response.completed")
	// Confirm approval pause emits requires_action before awaiting approval.decision.
	if requires["status"] != "requires_action" {
		t.Fatalf("expected requires_action frame, got %+v", requires)
	}
	_ = conn.WriteJSON(map[string]any{
		"type":       "approval.decision",
		"responseId": asked["responseId"],
		"approvalId": "ws_apr",
		"decision":   "approve",
	})
	resolved := waitFrameType(t, conn, "approval.resolved")
	done := waitFrameType(t, conn, "response.completed")
	// Confirm approval.resolved precedes the completed resumed response.
	if resolved["decision"] != "approve" || !strings.Contains(fmt.Sprint(done["outputText"]), "ws-resumed:ws_apr") {
		t.Fatalf("unexpected live approval resume: resolved=%v done=%v", resolved, done)
	}
}

// waitFrameType reads JSON frames from a WebSocket until one matches wantType.
func waitFrameType(t *testing.T, conn *websocket.Conn, wantType string) map[string]any {
	t.Helper()
	_ = conn.SetReadDeadline(time.Now().Add(2 * time.Second))
	for {
		var frame map[string]any
		// Fail if socket closes or times out before wantType arrives.
		if err := conn.ReadJSON(&frame); err != nil {
			t.Fatalf("read WS frame waiting for %q: %v", wantType, err)
		}
		// Return the first frame matching wantType.
		if frame["type"] == wantType {
			return frame
		}
	}
}

// TestBuildTLSConfigValidation verifies TLS 1.2+, paired cert/key checks, and mTLS CA enforcement.
func TestBuildTLSConfigValidation(t *testing.T) {
	// Nil TLS specs disable TLS without error.
	if cfg, err := BuildTLSConfig(nil); err != nil || cfg != nil {
		t.Fatalf("expected nil, nil for nil spec; got %v, %v", cfg, err)
	}
	dir := t.TempDir()
	certFile, keyFile := writeSelfSignedPair(t, dir)

	// Missing keyFile must fail validation.
	if _, err := BuildTLSConfig(&agentir.TLSRuntimeSpec{CertFile: certFile}); err == nil {
		t.Fatalf("expected error when keyFile is missing")
	}
	// clientAuth=required without caCerts must fail validation.
	if _, err := BuildTLSConfig(&agentir.TLSRuntimeSpec{CertFile: certFile, KeyFile: keyFile, ClientAuth: "required"}); err == nil {
		t.Fatalf("expected error when clientAuth=required without caCerts")
	}
	// Unknown clientAuth mode must fail validation.
	if _, err := BuildTLSConfig(&agentir.TLSRuntimeSpec{CertFile: certFile, KeyFile: keyFile, ClientAuth: "bogus"}); err == nil {
		t.Fatalf("expected error for unsupported clientAuth")
	}
	cfg, err := BuildTLSConfig(&agentir.TLSRuntimeSpec{CertFile: certFile, KeyFile: keyFile, CACerts: &certFile, ClientAuth: "required"})
	// Valid mTLS configuration must succeed.
	if err != nil {
		t.Fatalf("BuildTLSConfig valid mTLS: %v", err)
	}
	// Enforce TLS 1.2 minimum version and mandatory client cert verification.
	if cfg.MinVersion != tls.VersionTLS12 || cfg.ClientAuth != tls.RequireAndVerifyClientCert || cfg.ClientCAs == nil {
		t.Fatalf("unexpected TLS config: %+v", cfg)
	}
}

// writeSelfSignedPair generates a temporary ECDSA certificate and private key PEM pair in dir.
func writeSelfSignedPair(t *testing.T, dir string) (string, string) {
	t.Helper()
	priv, err := ecdsa.GenerateKey(elliptic.P256(), rand.Reader)
	// Fail immediately if ECDSA key generation fails.
	if err != nil {
		t.Fatalf("generate key: %v", err)
	}
	tmpl := x509.Certificate{
		SerialNumber:          big.NewInt(1),
		Subject:               pkix.Name{CommonName: "fused-test"},
		NotBefore:             time.Now().Add(-time.Hour),
		NotAfter:              time.Now().Add(time.Hour),
		IsCA:                  true,
		BasicConstraintsValid: true,
	}
	der, err := x509.CreateCertificate(rand.Reader, &tmpl, &tmpl, &priv.PublicKey, priv)
	// Fail immediately if self-signed certificate creation fails.
	if err != nil {
		t.Fatalf("create cert: %v", err)
	}
	keyDER, err := x509.MarshalECPrivateKey(priv)
	// Fail immediately if private key marshaling fails.
	if err != nil {
		t.Fatalf("marshal key: %v", err)
	}
	certPath := filepath.Join(dir, "cert.pem")
	keyPath := filepath.Join(dir, "key.pem")
	writePEM(t, certPath, "CERTIFICATE", der)
	writePEM(t, keyPath, "EC PRIVATE KEY", keyDER)
	return certPath, keyPath
}

// writePEM encodes DER bytes into a PEM file.
func writePEM(t *testing.T, path, blockType string, der []byte) {
	t.Helper()
	var buf bytes.Buffer
	_ = pem.Encode(&buf, &pem.Block{Type: blockType, Bytes: der})
	// Fail immediately if writing the PEM file fails.
	if err := os.WriteFile(path, buf.Bytes(), 0o600); err != nil {
		t.Fatalf("write %s: %v", path, err)
	}
}
