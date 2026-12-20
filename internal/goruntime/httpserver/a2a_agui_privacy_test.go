// Package httpserver tests W12-B A2A discovery/privacy/v1.0, AG-UI, CORS, reserved routes, online evals, and feedback privacy defaults.
package httpserver

import (
	"context"
	"encoding/json"
	"errors"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"testing"

	"harnest.dev/harnest/internal/agentir"
	"harnest.dev/harnest/internal/goruntime/contract"
	"harnest.dev/harnest/internal/goruntime/durability"
	"harnest.dev/harnest/internal/goruntime/evals"
	"harnest.dev/harnest/internal/goruntime/store"
)

// recordingEvalExporter captures EvaluationExporter events delivered during online eval turns.
type recordingEvalExporter struct {
	mu     sync.Mutex
	events []evals.ExportEvent
}

// Export appends ev to the in-memory slice under lock.
func (e *recordingEvalExporter) Export(_ context.Context, ev evals.ExportEvent) error {
	e.mu.Lock()
	e.events = append(e.events, ev)
	e.mu.Unlock()
	return nil
}

// count returns the number of exported events recorded so far.
func (e *recordingEvalExporter) count() int {
	e.mu.Lock()
	defer e.mu.Unlock()
	return len(e.events)
}

// boolPtrW12B returns a pointer to v for optional IR policy specs.
func boolPtrW12B(v bool) *bool { return &v }

// intPtrW12B returns a pointer to v for optional IR integer fields.
func intPtrW12B(v int) *int { return &v }

// TestW12B_PublicAgentCardAndA2APrivacy verifies public Agent Card access with auth enabled and A2A SSE privacy/policy gating.
func TestW12B_PublicAgentCardAndA2APrivacy(t *testing.T) {
	doc := newTestDoc(true, false, false)
	srv, err := New(Config{
		Document: doc,
		Auth: func(*http.Request) (contract.Principal, error) {
			return contract.Principal{}, errors.New("missing bearer")
		},
		Hooks:    &recordingHookExecutor{},
		Runnable: &fakeRunnable{},
	})
	if err != nil {
		t.Fatalf("New server: %v", err)
	}
	ts := httptest.NewServer(srv.Handler())
	defer ts.Close()
	// Agent Card must remain publicly discoverable even when auth and hooks reject unauthenticated calls.
	resp, err := ts.Client().Get(ts.URL + "/.well-known/agent-card.json")
	if err != nil || resp.StatusCode != http.StatusOK {
		t.Fatalf("GET agent-card status=%v err=%v want 200", resp, err)
	}
	_ = resp.Body.Close()

	verifyA2ASSEPrivacyAndOutputPolicy(t)
}

// verifyA2ASSEPrivacyAndOutputPolicy asserts raw tool args/results never leak and OutputPolicy gates optional intermediate frames.
func verifyA2ASSEPrivacyAndOutputPolicy(t *testing.T) {
	t.Helper()
	seq := 0
	events := []contract.StreamEvent{
		{Type: "tool.call", Data: map[string]any{"name": "secret_tool", "input": map[string]any{"token": "sk-secret"}}},
		{Type: "tool_result", Data: map[string]any{"name": "secret_tool", "output": "top-secret"}},
		{Type: "thinking", Data: map[string]any{"text": "hidden thought"}},
		{Type: "decision.result", Data: map[string]any{"value": "approve"}},
		{Type: "agent_activity", Data: map[string]any{"label": "searching", "input": "raw-arg"}},
	}
	for _, ev := range events {
		if frame := buildA2AStreamFrameWithPolicy("t1", "c1", ev, &seq, nil); frame != nil {
			t.Fatalf("expected nil A2A frame without OutputPolicy for %s, got %+v", ev.Type, frame)
		}
	}
	pol := &agentir.OutputPolicySpec{
		Thinking:        boolPtrW12B(true),
		DecisionResults: boolPtrW12B(true),
		ToolActivity:    boolPtrW12B(true),
	}
	// Raw tool call/result frames must remain blocked even when every OutputPolicy flag is enabled.
	if frame := buildA2AStreamFrameWithPolicy("t1", "c1", events[0], &seq, pol); frame != nil {
		t.Fatalf("expected tool.call suppressed even with OutputPolicy on: %+v", frame)
	}
	if frame := buildA2AStreamFrameWithPolicy("t1", "c1", events[1], &seq, pol); frame != nil {
		t.Fatalf("expected tool_result suppressed even with OutputPolicy on: %+v", frame)
	}
	if frame := buildA2AStreamFrameWithPolicy("t1", "c1", events[2], &seq, pol); frame == nil {
		t.Fatalf("expected thinking frame emitted when OutputPolicy.Thinking=true")
	}
	if frame := buildA2AStreamFrameWithPolicy("t1", "c1", events[3], &seq, pol); frame == nil {
		t.Fatalf("expected decision.result frame emitted when OutputPolicy.DecisionResults=true")
	}
	actFrame := buildA2AStreamFrameWithPolicy("t1", "c1", events[4], &seq, pol)
	rawAct, _ := json.Marshal(actFrame)
	if actFrame == nil || strings.Contains(string(rawAct), "raw-arg") {
		t.Fatalf("expected normalized agent_activity without raw args, got %s", string(rawAct))
	}
}

// TestW12B_A2AV1WireShapeDataAndReturnImmediately verifies ROLE_AGENT, mediaType, structured inputData, and returnImmediately.
func TestW12B_A2AV1WireShapeDataAndReturnImmediately(t *testing.T) {
	task := buildA2ATask("t_v1", "c_v1", contract.RunResult{Status: contract.StatusDone, Text: "ok"})
	msg := task["status"].(map[string]any)["message"].(map[string]any)
	part := msg["parts"].([]map[string]any)[0]
	if msg["role"] != "ROLE_AGENT" || part["mediaType"] != "text/plain" {
		t.Fatalf("unexpected A2A v1.0 wire shape: msg=%+v", msg)
	}
	var seenInput any
	dur := durability.NewMemoryStore(nil)
	srv, _ := New(Config{
		Document:   newTestDoc(true, false, false),
		Durability: dur,
		Runnable: &fakeRunnable{runFn: func(_ context.Context, req contract.RunRequest, _ contract.EmitFunc) (contract.RunResult, error) {
			seenInput = req.Input
			return contract.RunResult{Status: contract.StatusDone, Text: "done"}, nil
		}},
	})
	ts := httptest.NewServer(srv.Handler())
	defer ts.Close()
	_ = postJSONMap(t, ts.Client(), ts.URL+"/a2a/message:send", map[string]any{
		"message": map[string]any{"parts": []map[string]any{{"data": map[string]any{"sku": "A1"}}}},
	}, http.StatusOK)
	if m, ok := seenInput.(map[string]any); !ok || m["sku"] != "A1" {
		t.Fatalf("expected structured inputData preserved, got %#v", seenInput)
	}
	submitted := postJSONMap(t, ts.Client(), ts.URL+"/a2a/message:send", map[string]any{
		"id":            "t_async_1",
		"configuration": map[string]any{"returnImmediately": true},
		"message":       map[string]any{"parts": []map[string]any{{"text": "later"}}},
	}, http.StatusOK)
	if submitted["status"].(map[string]any)["state"] != "submitted" {
		t.Fatalf("expected submitted state for returnImmediately, got %+v", submitted)
	}
}

// TestW12B_AGUIPrivateInputCustomFrameExternalWaitAndState verifies AG-UI privacy isolation and state persistence.
func TestW12B_AGUIPrivateInputCustomFrameExternalWaitAndState(t *testing.T) {
	dur := durability.NewMemoryStore(nil)
	_ = dur.SaveWait(context.Background(), contract.WaitRecord{
		ContinuationID: "priv_1", RunID: "r1", SessionID: "th_1", UserID: "anonymous",
		Reason: "private_input", Status: "pending", Payload: map[string]any{"privateInput": true},
	})
	memStore := store.NewMemoryStore()
	srv, _ := New(Config{
		Document:   newTestDoc(false, true, false),
		Store:      memStore,
		Durability: dur,
		Runnable: &fakeRunnable{runFn: func(_ context.Context, _ contract.RunRequest, emit contract.EmitFunc) (contract.RunResult, error) {
			if emit != nil {
				emit(contract.StreamEvent{Type: "ui.emit", Data: map[string]any{"name": "chart.render", "x": 1}})
			}
			return contract.RunResult{Status: contract.StatusSuspended, Suspend: &contract.SuspendInfo{ContinuationID: "ext_2", Reason: "external_wait", Message: "waiting"}}, nil
		}},
	})
	ts := httptest.NewServer(srv.Handler())
	defer ts.Close()
	for _, body := range []map[string]any{
		{"threadId": "th_1", "resume": []map[string]any{{"interruptId": "priv_1", "payload": map[string]any{"secret": "x"}}}, "messages": []map[string]any{{"role": "user", "content": "hi"}}},
		{"threadId": "th_1", "resume": []map[string]any{{"interruptId": "priv_1", "payload": map[string]any{"secret": "x"}}}, "state": map[string]any{"k": "v"}},
	} {
		resp, _ := rawDo(t, ts.Client(), http.MethodPost, ts.URL+"/agui", body, nil)
		if resp.StatusCode != http.StatusBadRequest {
			t.Fatalf("expected 400 for co-sent private_input resume[], got %d", resp.StatusCode)
		}
	}
	_, raw := rawDo(t, ts.Client(), http.MethodPost, ts.URL+"/agui", map[string]any{
		"threadId": "th_state", "state": map[string]any{"theme": "dark"},
		"messages": []map[string]any{{"role": "user", "content": "hi"}},
	}, nil)
	text := string(raw)
	if !strings.Contains(text, `"name":"chart.render"`) || !strings.Contains(text, `"in_progress"`) {
		t.Fatalf("expected custom UI frame name and external_wait in_progress result, got %s", text)
	}
	rec, err := memStore.GetSession(context.Background(), "th_state")
	if err != nil || rec == nil || rec.State["theme"] != "dark" {
		t.Fatalf("expected browser req.State persisted on session, got rec=%+v err=%v", rec, err)
	}
}

// TestW12B_CORSAndReservedRoutes verifies ServerRuntimeSpec.CORS preflight/headers and expanded reserved route prefixes.
func TestW12B_CORSAndReservedRoutes(t *testing.T) {
	doc := newTestDoc(false, false, false)
	doc.Runtime.Server.CORS = &agentir.CORSSpec{
		AllowedOrigins:   []string{"https://app.fused.example"},
		AllowedMethods:   []string{"GET", "POST"},
		AllowedHeaders:   []string{"Authorization", "Content-Type"},
		AllowCredentials: true,
		MaxAgeSeconds:    intPtrW12B(600),
	}
	srv, err := New(Config{Document: doc, Runnable: &fakeRunnable{}})
	if err != nil {
		t.Fatalf("New CORS server: %v", err)
	}
	ts := httptest.NewServer(srv.Handler())
	defer ts.Close()
	optResp, _ := rawDo(t, ts.Client(), http.MethodOptions, ts.URL+"/healthz", nil, map[string]string{"Origin": "https://app.fused.example"})
	if optResp.StatusCode != http.StatusNoContent || optResp.Header.Get("Access-Control-Allow-Credentials") != "true" || optResp.Header.Get("Access-Control-Max-Age") != "600" {
		t.Fatalf("unexpected CORS preflight response: status=%d headers=%v", optResp.StatusCode, optResp.Header)
	}
	badOpt, _ := rawDo(t, ts.Client(), http.MethodOptions, ts.URL+"/healthz", nil, map[string]string{"Origin": "https://evil.example"})
	if badOpt.StatusCode != http.StatusForbidden {
		t.Fatalf("expected disallowed CORS origin preflight 403, got %d", badOpt.StatusCode)
	}
	for _, pat := range []string{"GET /openapi.json", "GET /docs", "GET /redoc", "POST /a2a/message:send", "GET /feedback/inbox", "GET /evaluations/online"} {
		if _, err := New(Config{Document: newTestDoc(false, false, false), CustomRoutes: []CustomRoute{{Pattern: pat, Handler: http.NotFoundHandler()}}, Runnable: &fakeRunnable{}}); err == nil {
			t.Fatalf("expected reserved custom route %q rejected", pat)
		}
	}
}

// TestW12B_OnlineEvalFailuresObsExporterAndHookPayload verifies failed turn capture, tool observations, exporter, and dual payload keys.
func TestW12B_OnlineEvalFailuresObsExporterAndHookPayload(t *testing.T) {
	t.Setenv("HARNEST_EVAL_ONLINE", "on")
	t.Setenv("HARNEST_EVAL_CAPTURE", "on")
	t.Setenv("HARNEST_EVAL_CAPTURE_SAMPLE_RATE", "0")
	capStore, err := evals.NewLocalCaptureStore(t.TempDir())
	if err != nil {
		t.Fatalf("NewLocalCaptureStore: %v", err)
	}
	reg := evals.NewPolicyRegistry(&evals.EnvConfig{OnlineEnabled: true, CaptureEnabled: true, CaptureSampleRate: 0})
	_ = reg.RegisterOnline(evals.OnlinePolicy{
		Name: "fail_cap", Mode: evals.PolicyModeCapture,
		Selector: evals.Selector{SampleRate: 0, AlwaysCaptureFail: true},
	})
	var toolPolicySeen bool
	_ = reg.RegisterToolCall(evals.ToolCallPolicy{
		Name: "tp1", ToolName: "lookup",
		Evaluate: func(_ context.Context, obs evals.ToolObservation) (map[string]any, error) {
			toolPolicySeen = !obs.Success
			return map[string]any{"ok": 0.0}, nil
		},
	})
	exp := &recordingEvalExporter{}
	var seenHook map[string]any
	hooks := &recordingHookExecutor{respond: func(req contract.HookRequest) (contract.HookResponse, error) {
		if req.Phase == contract.PhaseOnlineEval {
			seenHook = req.Payload
		}
		return contract.HookResponse{}, nil
	}}
	srv, _ := New(Config{
		Document: newTestDoc(false, false, false), PolicyRegistry: reg, LocalCaptureStore: capStore,
		EvalExporter: exp, Hooks: hooks, Runnable: &fakeRunnable{},
	})
	srv.maybeRunOnlineEvalWithObservations(context.Background(), contract.Principal{UserID: "u1"}, "r_fail", "s1", "q",
		contract.RunResult{Status: contract.StatusFailed, Text: "boom", ErrorMessage: "err"},
		[]evals.ToolObservation{{ToolName: "lookup", CallID: "c1", Success: false}},
	)
	if !toolPolicySeen || exp.count() != 1 {
		t.Fatalf("expected tool policy and exporter invoked on failed turn, toolSeen=%v exports=%d", toolPolicySeen, exp.count())
	}
	if seenHook["output_text"] != "boom" || seenHook["text"] != "boom" || seenHook["status"] != "failed" {
		t.Fatalf("unexpected online eval hook payload: %+v", seenHook)
	}
}

// TestW12B_FeedbackFormPrivacyDefaults verifies comments/corrections default OFF, explicit 0 disables, and empty reasons clear defaults.
func TestW12B_FeedbackFormPrivacyDefaults(t *testing.T) {
	def := defaultFeedbackForm()
	if def["maxCommentLength"] != 0 || def["maxCorrectionLength"] != 0 {
		t.Fatalf("expected comments/corrections off by default, got %+v", def)
	}
	w := httptest.NewRecorder()
	if _, ok := parseV051FeedbackVoteWithForm(w, map[string]any{"rating": "positive", "comment": "hi"}, def); ok || w.Code != http.StatusUnprocessableEntity {
		t.Fatalf("expected default form to reject comment with 422, got ok=%v code=%d", ok, w.Code)
	}
	custom := map[string]any{
		"positive":            map[string]any{"reasons": []any{}},
		"maxCommentLength":    float64(0),
		"maxCorrectionLength": float64(0),
	}
	w2 := httptest.NewRecorder()
	if _, ok := parseV051FeedbackVoteWithForm(w2, map[string]any{"rating": "positive", "reason": "helpful"}, custom); ok || w2.Code != http.StatusUnprocessableEntity {
		t.Fatalf("expected explicit empty reasons[] to reject 'helpful' with 422, got ok=%v code=%d", ok, w2.Code)
	}
	if formMaxLength(custom, "maxCommentLength", 2000) != 0 {
		t.Fatalf("expected explicit maxCommentLength=0 preserved as 0")
	}
}
