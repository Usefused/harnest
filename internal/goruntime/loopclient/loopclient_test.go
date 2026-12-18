// Package loopclient implements LoopProtocol v1 client transports for stdio, Unix socket, and HTTP SSE external loops.
package loopclient

import (
	"bufio"
	"context"
	"encoding/json"
	"fmt"
	"net"
	"net/http"
	"net/http/httptest"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"

	"harnest.dev/harnest/internal/agentir"
	"harnest.dev/harnest/internal/goruntime/contract"
)

// fakeCallbacks implements contract.HarnessCallbacks for testing reverse LoopProtocol calls.
type fakeCallbacks struct {
	mu          sync.Mutex
	state       map[string]any
	journal     map[string]any
	approve     bool
	toolCalls   []contract.ToolCallRequest
	clientCalls []contract.ClientToolRequest
}

// newFakeCallbacks creates an isolated in-memory HarnessCallbacks fixture.
func newFakeCallbacks(approve bool) *fakeCallbacks {
	return &fakeCallbacks{
		state:   map[string]any{"tier": "enterprise", "limit": 500},
		journal: make(map[string]any),
		approve: approve,
	}
}

// CallTool records the tool invocation and returns a deterministic response or error.
func (f *fakeCallbacks) CallTool(_ context.Context, req contract.ToolCallRequest) (contract.ToolCallResult, error) {
	f.mu.Lock()
	f.toolCalls = append(f.toolCalls, req)
	f.mu.Unlock()
	// Return a structured tool error for the "broken_tool" test fixture.
	if req.Name == "broken_tool" {
		return contract.ToolCallResult{IsErr: true, Error: "downstream failed"}, nil
	}
	return contract.ToolCallResult{Output: map[string]any{"status": "paid", "tool": req.Name, "input": req.Input}}, nil
}

// RequestApproval returns the configured approval decision.
func (f *fakeCallbacks) RequestApproval(_ context.Context, req contract.ApprovalRequest) (contract.ApprovalDecision, error) {
	// Reject explicitly when configured to deny approvals.
	if !f.approve {
		return contract.ApprovalDecision{Approved: false, Reason: "denied_by_policy"}, nil
	}
	return contract.ApprovalDecision{Approved: true, Reason: "approved:" + req.ToolName}, nil
}

// RequestClientTool records client tool requests and returns a synthetic browser output.
func (f *fakeCallbacks) RequestClientTool(_ context.Context, req contract.ClientToolRequest) (contract.ToolCallResult, error) {
	f.mu.Lock()
	f.clientCalls = append(f.clientCalls, req)
	f.mu.Unlock()
	return contract.ToolCallResult{Output: map[string]any{"rendered": true, "name": req.Name}}, nil
}

// GetState returns a snapshot copy of the fake session state.
func (f *fakeCallbacks) GetState(_ context.Context, _ string) (map[string]any, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	out := make(map[string]any, len(f.state))
	for k, v := range f.state {
		out[k] = v
	}
	return out, nil
}

// GetJournal retrieves a stored journal key when present.
func (f *fakeCallbacks) GetJournal(_ context.Context, sessionID string, key string) (any, bool, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	val, ok := f.journal[sessionID+":"+key]
	return val, ok, nil
}

// PutJournal stores a durable journal value under sessionID and key.
func (f *fakeCallbacks) PutJournal(_ context.Context, sessionID string, key string, value any) error {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.journal[sessionID+":"+key] = value
	return nil
}

// TestHelperProcess serves LoopProtocol v1 NDJSON over os.Stdin/os.Stdout when invoked as a test subprocess.
func TestHelperProcess(t *testing.T) {
	// Skip normal execution unless spawned by NewStdioClient via GO_WANT_HELPER_PROCESS=1.
	if os.Getenv("GO_WANT_HELPER_PROCESS") != "1" {
		return
	}
	serveNDJSONLoop(os.Stdin, os.Stdout)
	os.Exit(0)
}

// serveNDJSONLoop runs a lightweight in-process LoopProtocol v1 server over any scanner/writer pair.
func serveNDJSONLoop(r *os.File, w *os.File) {
	scanner := bufio.NewScanner(r)
	scanner.Buffer(make([]byte, 64*1024), maxFrameBytes)
	var writeMu sync.Mutex
	var replyMu sync.Mutex
	replies := make(map[string]chan ReplyPayload)
	var cancelMu sync.Mutex
	cancels := make(map[string]chan struct{})

	send := func(env Envelope) {
		raw, _ := json.Marshal(env)
		writeMu.Lock()
		_, _ = w.Write(append(raw, '\n'))
		writeMu.Unlock()
	}

	for scanner.Scan() {
		var env Envelope
		// Ignore unparseable lines in the test helper loop.
		if err := json.Unmarshal(scanner.Bytes(), &env); err != nil {
			continue
		}
		// Deliver reply frames to waiting reverse-callback goroutines.
		if env.Reply != nil {
			key := fmt.Sprintf("%s:%d", env.ID, env.Seq)
			replyMu.Lock()
			ch := replies[key]
			replyMu.Unlock()
			if ch != nil {
				ch <- *env.Reply
			}
			continue
		}
		if dispatchHelperOp(env, send, &replyMu, replies, &cancelMu, cancels) {
			return
		}
	}
}

// dispatchHelperOp handles one inbound control or run envelope in the test helper loop.
func dispatchHelperOp(
	env Envelope,
	send func(Envelope),
	replyMu *sync.Mutex,
	replies map[string]chan ReplyPayload,
	cancelMu *sync.Mutex,
	cancels map[string]chan struct{},
) bool {
	ok := true
	switch env.Op {
	case "initialize":
		send(Envelope{V: 1, ID: env.ID, Initialized: &InitializedInfo{
			Name: "helper_loop", Framework: "custom",
			Capabilities: LoopCapabilities{Streaming: true, Resume: true, Cancel: true, ExternalTools: true},
		}})
	case "health":
		send(Envelope{V: 1, ID: env.ID, OK: &ok})
	case "shutdown":
		send(Envelope{V: 1, ID: env.ID, OK: &ok})
		return true
	case "cancel":
		cancelMu.Lock()
		ch := cancels[env.RunID]
		cancelMu.Unlock()
		if ch != nil {
			close(ch)
		}
		send(Envelope{V: 1, ID: env.ID, OK: &ok})
	case "run":
		go runHelperTurn(env, send, replyMu, replies, cancelMu, cancels)
	case "resume":
		go resumeHelperTurn(env, send)
	}
	return false
}

// runHelperTurn executes test scenarios based on RunPayload.Input text.
func runHelperTurn(
	env Envelope,
	send func(Envelope),
	replyMu *sync.Mutex,
	replies map[string]chan ReplyPayload,
	cancelMu *sync.Mutex,
	cancels map[string]chan struct{},
) {
	text := extractHelperInputText(env.Run)
	switch text {
	case "suspend":
		send(Envelope{V: 1, ID: env.ID, Suspend: &SuspendPayload{
			Reason: "approval", ContinuationID: "cont-1", Message: "Approve refund?",
			Payload: map[string]any{"amount": 250}, State: map[string]any{"step": 2},
		}})
	case "fail":
		send(Envelope{V: 1, ID: env.ID, Failed: &FailedPayload{
			Code: "model_error", Message: "upstream 503", Retryable: true,
		}})
	case "slow":
		runHelperSlowTurn(env, send, cancelMu, cancels)
	default:
		runHelperFullTurn(env, send, replyMu, replies)
	}
}

// runHelperSlowTurn waits for cancellation and emits a cancelled failed frame.
func runHelperSlowTurn(
	env Envelope,
	send func(Envelope),
	cancelMu *sync.Mutex,
	cancels map[string]chan struct{},
) {
	ch := make(chan struct{})
	cancelMu.Lock()
	cancels[env.Run.RunID] = ch
	cancelMu.Unlock()
	select {
	case <-ch:
		send(Envelope{V: 1, ID: env.ID, Failed: &FailedPayload{Code: "cancelled", Message: "run cancelled"}})
	case <-time.After(3 * time.Second):
		send(Envelope{V: 1, ID: env.ID, Done: &DonePayload{Text: "timed out waiting for cancel"}})
	}
}

// runHelperFullTurn exercises streaming events and all reverse callback types before done.
func runHelperFullTurn(
	env Envelope,
	send func(Envelope),
	replyMu *sync.Mutex,
	replies map[string]chan ReplyPayload,
) {
	callHost := func(seq int64, call map[string]any) ReplyPayload {
		key := fmt.Sprintf("%s:%d", env.ID, seq)
		ch := make(chan ReplyPayload, 1)
		replyMu.Lock()
		replies[key] = ch
		replyMu.Unlock()
		send(Envelope{V: 1, ID: env.ID, Seq: seq, Call: call})
		reply := <-ch
		replyMu.Lock()
		delete(replies, key)
		replyMu.Unlock()
		return reply
	}

	send(Envelope{V: 1, ID: env.ID, Event: map[string]any{"type": "step.started", "step": 1}})
	send(Envelope{V: 1, ID: env.ID, Event: map[string]any{"type": "reasoning.delta", "text": "Checking..."}})
	stReply := callHost(1, map[string]any{"op": "state.get"})
	aprReply := callHost(2, map[string]any{"op": "approval.request", "tool_name": "lookup_order", "message": "ok?"})
	toolReply := callHost(3, map[string]any{"op": "tool.call", "name": "lookup_order", "input": map[string]any{"order_id": "123"}})
	clientReply := callHost(4, map[string]any{"op": "client_tool.request", "name": "ui_toast", "input": map[string]any{"msg": "hi"}})
	_ = callHost(5, map[string]any{"op": "journal.put", "key": "k1", "value": "v1"})
	jGet := callHost(6, map[string]any{"op": "journal.get", "key": "k1"})

	send(Envelope{V: 1, ID: env.ID, Event: map[string]any{"type": "tool.call", "call_id": "tc-1", "name": "lookup_order", "input": map[string]any{"order_id": "123"}}})
	send(Envelope{V: 1, ID: env.ID, Event: map[string]any{"type": "tool.result", "call_id": "tc-1", "name": "lookup_order", "output": toolReply.Output}})
	send(Envelope{V: 1, ID: env.ID, Event: map[string]any{"type": "state.delta", "delta": map[string]any{"last_order_id": "123"}}})
	send(Envelope{V: 1, ID: env.ID, Event: map[string]any{"type": "text.delta", "text": "Order paid."}})
	send(Envelope{V: 1, ID: env.ID, Event: map[string]any{"type": "usage", "input_tokens": 10, "output_tokens": 5}})
	send(Envelope{V: 1, ID: env.ID, Done: &DonePayload{
		Text: "Order paid.",
		Result: map[string]any{
			"state":    stReply.Output,
			"approval": aprReply.Output,
			"client":   clientReply.Output,
			"journal":  jGet.Output,
		},
	}})
}

// resumeHelperTurn completes a suspended helper turn and emits a text.delta + done frame.
func resumeHelperTurn(env Envelope, send func(Envelope)) {
	send(Envelope{V: 1, ID: env.ID, Event: map[string]any{"type": "text.delta", "text": "Resumed ok."}})
	send(Envelope{V: 1, ID: env.ID, Done: &DonePayload{
		Text:   "Resumed ok.",
		Result: env.Resume.Payload,
	}})
}

// extractHelperInputText reads text from a RunPayload.Input string or map.
func extractHelperInputText(run *RunPayload) string {
	// Return empty string when no run payload is present.
	if run == nil {
		return ""
	}
	if s, ok := run.Input.(string); ok {
		return s
	}
	if m, ok := run.Input.(map[string]any); ok {
		if t, ok := m["text"].(string); ok {
			return t
		}
	}
	return ""
}

// newTestSubprocessClient creates a StdioClient connected to the TestHelperProcess subprocess.
func newTestSubprocessClient(t *testing.T, cb contract.HarnessCallbacks) *StdioClient {
	t.Helper()
	exe, err := os.Executable()
	if err != nil {
		t.Fatalf("resolve test executable: %v", err)
	}
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	runnable, err := NewExternalLoop(ctx, agentir.ExternalLoopSpec{
		Name:      "helper_loop",
		Framework: "custom",
		Transport: agentir.ExternalLoopTransportSpec{
			Kind:    "stdio",
			Command: []string{exe, "-test.run=TestHelperProcess"},
			Env:     map[string]string{"GO_WANT_HELPER_PROCESS": "1"},
		},
	}, cb)
	if err != nil {
		t.Fatalf("NewExternalLoop stdio failed: %v", err)
	}
	client, ok := runnable.(*StdioClient)
	if !ok {
		t.Fatalf("expected *StdioClient, got %T", runnable)
	}
	t.Cleanup(func() { _ = client.Close() })
	return client
}

func TestStdioClientLifecycleEventsAndCallbacks(t *testing.T) {
	cb := newFakeCallbacks(true)
	client := newTestSubprocessClient(t, cb)

	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()

	assertLoopReady(t, ctx, client, "helper_loop")

	var events []contract.StreamEvent
	res, err := client.Run(ctx, contract.RunRequest{
		RunID:     "run-1",
		SessionID: "sess-1",
		Input:     map[string]any{"type": "text", "text": "full"},
	}, func(ev contract.StreamEvent) {
		events = append(events, ev)
	})
	assertRunDone(t, res, err, "Order paid.")
	if res.StateDelta["last_order_id"] != "123" || len(events) != 7 {
		t.Fatalf("unexpected events (%d) or state delta (%#v)", len(events), res.StateDelta)
	}
	outMap, _ := res.Output.(map[string]any)
	if outMap["journal"] == nil || outMap["client"] == nil || outMap["approval"] == nil {
		t.Fatalf("expected callback outputs in result, got %#v", outMap)
	}
}

// assertLoopReady checks initialized info and health status on a StdioClient.
func assertLoopReady(t *testing.T, ctx context.Context, client *StdioClient, wantName string) {
	t.Helper()
	if info := client.Info(); info == nil || info.Name != wantName {
		t.Fatalf("unexpected initialized info: %#v", info)
	}
	if err := client.Health(ctx); err != nil {
		t.Fatalf("Health failed: %v", err)
	}
}

// assertRunDone asserts a terminal StatusDone RunResult with expected output text.
func assertRunDone(t *testing.T, res contract.RunResult, err error, wantText string) {
	t.Helper()
	if err != nil || res.Status != contract.StatusDone || res.Text != wantText {
		t.Fatalf("expected done(%q), got (%#v, %v)", wantText, res, err)
	}
}

func TestStdioClientSuspendResumeFailedAndCancel(t *testing.T) {
	client := newTestSubprocessClient(t, newFakeCallbacks(true))
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()

	assertSuspendResume(t, ctx, client, "run-susp", "sess-susp", "suspend", "Resumed ok.")
	assertFailedRun(t, ctx, client)
	assertCancelledRun(t, ctx, client)
}

// assertSuspendResume verifies a full suspend followed by resume completion.
func assertSuspendResume(
	t *testing.T,
	ctx context.Context,
	client contract.Runnable,
	runID string,
	sessID string,
	input any,
	wantSubstring string,
) {
	t.Helper()
	suspRes, err := client.Run(ctx, contract.RunRequest{
		RunID: runID, SessionID: sessID, Input: input,
	}, nil)
	if err != nil || suspRes.Status != contract.StatusSuspended || suspRes.Suspend == nil {
		t.Fatalf("expected suspended result, got (%#v, %v)", suspRes, err)
	}
	resumed, err := client.Resume(ctx, contract.ResumeRequest{
		RunID:          runID,
		SessionID:      sessID,
		ContinuationID: suspRes.Suspend.ContinuationID,
		Reason:         suspRes.Suspend.Reason,
		State:          suspRes.Suspend.State,
		Payload:        map[string]any{"approved": true},
	}, nil)
	if err != nil || resumed.Status != contract.StatusDone || !strings.Contains(resumed.Text, wantSubstring) {
		t.Fatalf("unexpected resume result: (%#v, %v)", resumed, err)
	}
}

// assertFailedRun verifies structured retryable error propagation.
func assertFailedRun(t *testing.T, ctx context.Context, client contract.Runnable) {
	t.Helper()
	failRes, err := client.Run(ctx, contract.RunRequest{
		RunID: "run-fail", SessionID: "sess-fail", Input: "fail",
	}, nil)
	if err != nil || failRes.Status != contract.StatusFailed || failRes.ErrorCode != "model_error" || !failRes.Retryable {
		t.Fatalf("unexpected failure result: (%#v, %v)", failRes, err)
	}
}

// assertCancelledRun verifies context cancellation propagates cancel and returns cancelled status.
func assertCancelledRun(t *testing.T, ctx context.Context, client contract.Runnable) {
	t.Helper()
	cancelCtx, cancelRun := context.WithTimeout(ctx, 100*time.Millisecond)
	defer cancelRun()
	cancelRes, _ := client.Run(cancelCtx, contract.RunRequest{
		RunID: "run-slow", SessionID: "sess-slow", Input: "slow",
	}, nil)
	if cancelRes.Status != contract.StatusFailed || cancelRes.ErrorCode != "cancelled" {
		t.Fatalf("expected cancelled result, got %#v", cancelRes)
	}
}

func TestUnixClientViaExternalLoopFactory(t *testing.T) {
	// Keep Unix socket path short so macOS sun_path (104-byte cap) never rejects bind.
	sockDir, err := os.MkdirTemp("", "hlp-")
	if err != nil {
		t.Fatalf("mkdtemp: %v", err)
	}
	defer os.RemoveAll(sockDir)
	sockPath := filepath.Join(sockDir, "loop.sock")
	ln, err := net.Listen("unix", sockPath)
	if err != nil {
		t.Fatalf("listen unix: %v", err)
	}
	defer ln.Close()

	// Accept one Unix connection and serve NDJSON envelopes.
	go func() {
		conn, acceptErr := ln.Accept()
		if acceptErr != nil {
			return
		}
		defer conn.Close()
		serveUnixConn(conn)
	}()

	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	runnable, err := NewExternalLoop(ctx, agentir.ExternalLoopSpec{
		Name:      "unix_loop",
		Framework: "custom",
		Transport: agentir.ExternalLoopTransportSpec{Kind: "unix", SocketPath: &sockPath},
	}, newFakeCallbacks(true))
	if err != nil {
		t.Fatalf("NewExternalLoop unix failed: %v", err)
	}
	defer runnable.(*StdioClient).Close()

	res, err := runnable.Run(ctx, contract.RunRequest{RunID: "u-1", SessionID: "s-1", Input: "hi"}, nil)
	if err != nil || res.Status != contract.StatusDone || res.Text != "unix ok" {
		t.Fatalf("unexpected unix result: (%#v, %v)", res, err)
	}
}

// serveUnixConn answers initialize, run, and shutdown over a Unix socket connection.
func serveUnixConn(conn net.Conn) {
	scanner := bufio.NewScanner(conn)
	ok := true
	for scanner.Scan() {
		var env Envelope
		if err := json.Unmarshal(scanner.Bytes(), &env); err != nil {
			return
		}
		switch env.Op {
		case "initialize":
			writeEnv(conn, Envelope{V: 1, ID: env.ID, Initialized: &InitializedInfo{Name: "unix_loop", Framework: "custom"}})
		case "run":
			writeEnv(conn, Envelope{V: 1, ID: env.ID, Done: &DonePayload{Text: "unix ok"}})
		case "shutdown":
			writeEnv(conn, Envelope{V: 1, ID: env.ID, OK: &ok})
			return
		}
	}
}

// writeEnv writes one NDJSON envelope to conn.
func writeEnv(conn net.Conn, env Envelope) {
	raw, _ := json.Marshal(env)
	_, _ = conn.Write(append(raw, '\n'))
}

func TestHTTPClientSSEAndCallbacks(t *testing.T) {
	var cancelCalled bool
	var cancelMu sync.Mutex

	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		handleMockHTTPLoop(w, r, &cancelMu, &cancelCalled)
	}))
	defer srv.Close()

	t.Setenv("TEST_LOOP_TOKEN", "secret-hdr")
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()

	url := srv.URL
	runnable, err := NewExternalLoop(ctx, agentir.ExternalLoopSpec{
		Name:      "http_loop",
		Framework: "custom",
		Transport: agentir.ExternalLoopTransportSpec{
			Kind:       "http_sse",
			URL:        &url,
			HeadersEnv: map[string]string{"X-Test-Auth": "TEST_LOOP_TOKEN"},
		},
	}, newFakeCallbacks(true))
	if err != nil {
		t.Fatalf("NewExternalLoop http_sse failed: %v", err)
	}
	client := runnable.(*HTTPClient)

	var events []contract.StreamEvent
	res, err := client.Run(ctx, contract.RunRequest{
		RunID: "http-run-1", SessionID: "http-sess-1", Input: "callbacks",
	}, func(ev contract.StreamEvent) {
		events = append(events, ev)
	})
	assertRunDone(t, res, err, "sse done")
	if res.StateDelta["k"] != "v" || len(events) != 2 {
		t.Fatalf("unexpected SSE events or state delta: events=%#v delta=%#v", events, res.StateDelta)
	}

	// Verify HTTP resume endpoint.
	resumed, err := client.Resume(ctx, contract.ResumeRequest{
		RunID: "http-run-1", ContinuationID: "c-1", Reason: "approval", Payload: map[string]any{"approved": true},
	}, nil)
	assertRunDone(t, resumed, err, "sse resumed")

	// Verify explicit Cancel posts to /cancel.
	if err := client.Cancel(ctx, "http-run-1"); err != nil {
		t.Fatalf("HTTP Cancel failed: %v", err)
	}
	cancelMu.Lock()
	defer cancelMu.Unlock()
	if !cancelCalled {
		t.Fatalf("expected /cancel endpoint to be invoked")
	}
}

// handleMockHTTPLoop serves describe, run SSE, resume SSE, and cancel for TestHTTPClientSSEAndCallbacks.
func handleMockHTTPLoop(w http.ResponseWriter, r *http.Request, cancelMu *sync.Mutex, cancelCalled *bool) {
	// Verify resolved HeadersEnv header was forwarded on every request.
	if r.Header.Get("X-Test-Auth") != "secret-hdr" {
		http.Error(w, "missing header", http.StatusUnauthorized)
		return
	}
	switch r.URL.Path {
	case "/harnest/loop/v1/describe":
		w.Header().Set("Content-Type", "application/json")
		_ = json.NewEncoder(w).Encode(InitializedInfo{Name: "http_loop", Framework: "custom"})
	case "/harnest/loop/v1/run":
		serveMockSSERun(w, r)
	case "/harnest/loop/v1/resume":
		w.Header().Set("Content-Type", "text/event-stream")
		writeSSE(w, "done", Envelope{V: 1, ID: "res-1", Done: &DonePayload{Text: "sse resumed"}})
	case "/harnest/loop/v1/cancel":
		cancelMu.Lock()
		*cancelCalled = true
		cancelMu.Unlock()
		w.Header().Set("Content-Type", "application/json")
		_, _ = w.Write([]byte(`{"v":1,"ok":true}`))
	default:
		http.NotFound(w, r)
	}
}

// serveMockSSERun exercises the reverse callback_url and streams SSE event + done frames.
func serveMockSSERun(w http.ResponseWriter, r *http.Request) {
	var req Envelope
	_ = json.NewDecoder(r.Body).Decode(&req)
	cbOut := invokeHTTPCallback(req.Run.Ctx.CallbackURL, req.Run.Ctx.CallbackToken, req.ID)
	w.Header().Set("Content-Type", "text/event-stream")
	writeSSE(w, "event", Envelope{V: 1, ID: req.ID, Event: map[string]any{"type": "state.delta", "delta": map[string]any{"k": "v"}}})
	writeSSE(w, "event", Envelope{V: 1, ID: req.ID, Event: map[string]any{"type": "text.delta", "text": "sse done"}})
	writeSSE(w, "done", Envelope{V: 1, ID: req.ID, Done: &DonePayload{Text: "sse done", Result: cbOut}})
}

// invokeHTTPCallback sends a reverse tool.call POST to Fused's ephemeral callback listener.
func invokeHTTPCallback(cbURL string, token string, reqID string) any {
	body, _ := json.Marshal(Envelope{
		V: 1, ID: reqID, Seq: 1,
		Call: map[string]any{"op": "tool.call", "name": "lookup_order", "input": map[string]any{"id": "99"}},
	})
	req, _ := http.NewRequest(http.MethodPost, cbURL, strings.NewReader(string(body)))
	req.Header.Set("Authorization", "Bearer "+token)
	req.Header.Set("Content-Type", "application/json")
	resp, err := http.DefaultClient.Do(req)
	if err != nil {
		return map[string]any{"error": err.Error()}
	}
	defer resp.Body.Close()
	var reply Envelope
	_ = json.NewDecoder(resp.Body).Decode(&reply)
	return reply.Reply.Output
}

// writeSSE formats one SSE frame onto an http.ResponseWriter.
func writeSSE(w http.ResponseWriter, kind string, env Envelope) {
	raw, _ := json.Marshal(env)
	_, _ = fmt.Fprintf(w, "event: %s\ndata: %s\n\n", kind, raw)
}

func TestNewExternalLoopValidation(t *testing.T) {
	ctx := context.Background()
	_, err := NewExternalLoop(ctx, agentir.ExternalLoopSpec{
		Name:      "bad",
		Transport: agentir.ExternalLoopTransportSpec{Kind: "grpc"},
	}, nil)
	if err == nil {
		t.Fatalf("expected error for unsupported transport kind")
	}
	_, err = NewExternalLoop(ctx, agentir.ExternalLoopSpec{
		Name:      "bad_http",
		Transport: agentir.ExternalLoopTransportSpec{Kind: "http_sse"},
	}, nil)
	if err == nil {
		t.Fatalf("expected error for missing http_sse url")
	}
	// Missing env vars referenced by headersEnv must fail fast instead of dropping auth headers.
	url := "http://127.0.0.1:1"
	_, err = NewExternalLoop(ctx, agentir.ExternalLoopSpec{
		Name: "bad_hdr",
		Transport: agentir.ExternalLoopTransportSpec{
			Kind:       "http_sse",
			URL:        &url,
			HeadersEnv: map[string]string{"Authorization": "HARNEST_DEFINITELY_UNSET_LOOP_TOKEN"},
		},
	}, nil)
	if err == nil || !strings.Contains(err.Error(), "HARNEST_DEFINITELY_UNSET_LOOP_TOKEN") {
		t.Fatalf("expected unset headersEnv error, got %v", err)
	}
}

// TestEffectiveSessionIDAndResumeTools verifies cross-session blocking and ResumePayload.Tools serialization.
func TestEffectiveSessionIDAndResumeTools(t *testing.T) {
	meta := runMeta{RunID: "r1", SessionID: "sess-a"}
	if got, err := effectiveSessionID(map[string]any{}, meta); err != nil || got != "sess-a" {
		t.Fatalf("expected active session fallback, got (%q, %v)", got, err)
	}
	if _, err := effectiveSessionID(map[string]any{"session_id": "sess-b"}, meta); err == nil {
		t.Fatal("expected cross-session override to be rejected")
	}
	reply := dispatchCallback(context.Background(), newFakeCallbacks(true), meta, map[string]any{
		"op":         "state.get",
		"session_id": "sess-b",
	})
	if reply.OK || reply.Error == nil || reply.Error.Code != "forbidden" {
		t.Fatalf("expected forbidden callback reply, got %#v", reply)
	}
	env := buildResumeEnvelope("res-1", contract.ResumeRequest{
		RunID:          "r1",
		SessionID:      "sess-a",
		ContinuationID: "c1",
		Reason:         "approval",
		Tools:          []contract.ToolSchema{{Name: "lookup_order", Description: "Lookup"}},
	}, "", "")
	if env.Resume == nil || len(env.Resume.Tools) != 1 || env.Resume.Tools[0].Name != "lookup_order" {
		t.Fatalf("expected ResumePayload.Tools to carry tool schemas, got %#v", env.Resume)
	}
}

// TestConsumeSSEStreamStopsOnFirstTerminalFrame ensures open SSE bodies terminate immediately on done.
func TestConsumeSSEStreamStopsOnFirstTerminalFrame(t *testing.T) {
	client := NewHTTPClient("http://127.0.0.1:1", nil, nil)
	stream := strings.Join([]string{
		`data: {"v":1,"id":"r1","event":{"type":"text.delta","text":"hi"}}`,
		"",
		`data: {"v":1,"id":"r1","done":{"text":"hi"}}`,
		"",
		`data: {"v":1,"id":"r1","failed":{"code":"late","message":"must be ignored"}}`,
		"",
	}, "\n")
	res, err := client.consumeSSEStream(context.Background(), "r1", strings.NewReader(stream), nil)
	if err != nil || res.Status != contract.StatusDone || res.Text != "hi" {
		t.Fatalf("expected early stop on done frame, got (%#v, %v)", res, err)
	}
}

// TestDefaultRunIDAndCallbackURLOverride checks cancel id defaulting and env-based callback URL overrides.
func TestDefaultRunIDAndCallbackURLOverride(t *testing.T) {
	if got := defaultRunID("", "run-42"); got != "run-42" {
		t.Fatalf("expected reqID fallback, got %q", got)
	}
	t.Setenv(callbackURLEnv, "https://harness.internal:8443")
	if got := advertisedCallbackURL("0.0.0.0:9999"); got != "https://harness.internal:8443/harnest/loop/v1/callback" {
		t.Fatalf("unexpected advertised callback URL: %q", got)
	}
}

func TestPythonBridgeIntegration(t *testing.T) {
	repoRoot, pyBin := requireRepoPython(t)
	tmpDir := t.TempDir()
	adkTarget := filepath.Join(tmpDir, "adk_target.py")
	lgTarget := filepath.Join(tmpDir, "lg_target.py")
	writePythonIntegrationFixtures(t, adkTarget, lgTarget)

	adkPath := filepath.Join(repoRoot, "packages", "harnest-loop-adk", "src")
	lgPath := filepath.Join(repoRoot, "packages", "harnest-loop-langgraph", "src")

	verifyBridgeRoundTrip(t, pyBin, adkPath, "harnest_loop_adk", adkTarget+":app")
	verifyBridgeRoundTrip(t, pyBin, lgPath, "harnest_loop_langgraph", lgTarget+":graph")
}

func TestPythonHTTPLoopE2E(t *testing.T) {
	repoRoot, pyBin := requireRepoPython(t)
	tmpDir := t.TempDir()
	adkTarget := filepath.Join(tmpDir, "adk_http_target.py")
	lgTarget := filepath.Join(tmpDir, "lg_unused.py")
	writePythonIntegrationFixtures(t, adkTarget, lgTarget)

	port := reserveLoopbackPort(t)
	adkPath := filepath.Join(repoRoot, "packages", "harnest-loop-adk", "src")
	cmdCtx, stopServer := context.WithCancel(context.Background())
	defer stopServer()

	cmd := exec.CommandContext(
		cmdCtx, pyBin, "-m", "harnest_loop_adk",
		"--entrypoint", adkTarget+":app",
		"--transport", "http",
		"--host", "127.0.0.1",
		"--port", fmt.Sprintf("%d", port),
	)
	cmd.Env = append(os.Environ(), "PYTHONPATH="+adkPath)
	if err := cmd.Start(); err != nil {
		t.Fatalf("start http bridge: %v", err)
	}
	defer func() {
		stopServer()
		_ = cmd.Wait()
	}()

	baseURL := fmt.Sprintf("http://127.0.0.1:%d", port)
	waitHTTPDescribe(t, baseURL)

	ctx, cancel := context.WithTimeout(context.Background(), 15*time.Second)
	defer cancel()
	cb := newFakeCallbacks(true)
	runnable, err := NewExternalLoop(ctx, agentir.ExternalLoopSpec{
		Name:      "adk_http_e2e",
		Framework: "adk",
		Transport: agentir.ExternalLoopTransportSpec{Kind: "http_sse", URL: &baseURL},
	}, cb)
	if err != nil {
		t.Fatalf("NewExternalLoop http_sse: %v", err)
	}
	assertFullBridgeBehavior(t, ctx, runnable, cb, "adk_http")
}

// requireRepoPython locates the repository root and .venv python binary or skips if absent.
func requireRepoPython(t *testing.T) (string, string) {
	t.Helper()
	repoRoot, err := filepath.Abs(filepath.Join("..", "..", ".."))
	if err != nil {
		t.Fatalf("resolve repo root: %v", err)
	}
	pyBin := filepath.Join(repoRoot, ".venv", "bin", "python")
	// Skip cross-language E2E tests only when the repo venv is unavailable.
	if _, err := os.Stat(pyBin); err != nil {
		t.Skip(".venv/bin/python not present")
	}
	return repoRoot, pyBin
}

// reserveLoopbackPort binds and releases an ephemeral TCP port on 127.0.0.1 for test servers.
func reserveLoopbackPort(t *testing.T) int {
	t.Helper()
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatalf("reserve port: %v", err)
	}
	defer ln.Close()
	return ln.Addr().(*net.TCPAddr).Port
}

// waitHTTPDescribe polls GET /harnest/loop/v1/describe until the Python HTTP server accepts traffic.
func waitHTTPDescribe(t *testing.T, baseURL string) {
	t.Helper()
	deadline := time.Now().Add(10 * time.Second)
	for time.Now().Before(deadline) {
		resp, err := http.Get(baseURL + "/harnest/loop/v1/describe")
		if err == nil {
			_ = resp.Body.Close()
			if resp.StatusCode == http.StatusOK {
				return
			}
		}
		time.Sleep(50 * time.Millisecond)
	}
	t.Fatalf("HTTP bridge at %s did not become ready in time", baseURL)
}

// writePythonIntegrationFixtures writes real google.adk App+BaseAgent and LangGraph StateGraph fixtures.
func writePythonIntegrationFixtures(t *testing.T, adkPath string, lgPath string) {
	t.Helper()
	adkCode := `import asyncio
from google.adk.agents import BaseAgent
from google.adk.apps import App
from google.adk.events import Event
from google.adk.events.event_actions import EventActions
from google.adk.tools.tool_confirmation import ToolConfirmation
from google.genai import types
from harnest_loop_adk import get_harness_client

class RealADKAgent(BaseAgent):
    tools: list = []

    async def _run_async_impl(self, ctx):
        parts = ctx.user_content.parts if ctx.user_content and ctx.user_content.parts else []
        text = parts[0].text or "" if parts else ""
        func_resp = parts[0].function_response if parts else None
        client = get_harness_client()
        if func_resp is not None and func_resp.name == "adk_request_confirmation":
            confirmed = bool((func_resp.response or {}).get("confirmed"))
            yield Event(author=self.name, invocation_id=ctx.invocation_id, content=types.Content(role="model", parts=[types.Part.from_text(text=f"adk_resumed:{confirmed}")]))
            return
        if text == "suspend":
            yield Event(
                author=self.name,
                invocation_id=ctx.invocation_id,
                actions=EventActions(requested_tool_confirmations={"apr-1": ToolConfirmation(hint="Approve?", payload={"amount": 42})}),
            )
            return
        if text == "slow":
            await asyncio.sleep(5)
            return
        state = await client.get_state()
        apr = await client.request_approval("lookup_order", "Approve lookup?")
        proxy_tool = next(t for t in self.tools if t.name == "lookup_order")
        out = await proxy_tool.run_async(args={"order_id": "GO-1"}, tool_context=None)
        yield Event(
            author=self.name,
            invocation_id=ctx.invocation_id,
            actions=EventActions(state_delta={"tier": state.get("tier"), "approved": apr.get("approved")}),
            content=types.Content(role="model", parts=[
                types.Part(text="thinking...", thought=True),
                types.Part.from_text(text=f"adk:{out['status']}"),
            ]),
            usage_metadata=types.GenerateContentResponseUsageMetadata(prompt_token_count=12, candidates_token_count=6),
        )

app = App(name="go_integ_adk", root_agent=RealADKAgent(name="real_adk"))
`
	lgCode := `import asyncio
from typing import TypedDict
from langgraph.graph import StateGraph, START, END
from langgraph.checkpoint.memory import InMemorySaver
from langgraph.types import interrupt
from harnest_loop_langgraph import get_harness_client, get_harness_tools

class State(TypedDict):
    text: str
    order_status: str
    approved: bool

async def node_work(state: State) -> dict:
    if state.get("text") == "suspend":
        ans = interrupt({"reason": "approval", "message": "Approve?", "amount": 42})
        return {"approved": bool(ans.get("approved", False)), "text": "lg_resumed:True"}
    if state.get("text") == "slow":
        await asyncio.sleep(5)
        return {"text": "lg_slow_done"}
    client = get_harness_client()
    st = await client.get_state()
    apr = await client.request_approval("lookup_order", "Approve lookup?")
    tools = get_harness_tools()
    out = await tools["lookup_order"](order_id="GO-2")
    return {"order_status": out["status"], "approved": bool(apr.get("approved")), "text": f"lg:{out['status']}:{st.get('tier')}"}

builder = StateGraph(State)
builder.add_node("work", node_work)
builder.add_edge(START, "work")
builder.add_edge("work", END)
graph = builder.compile(checkpointer=InMemorySaver())
`
	if err := os.WriteFile(adkPath, []byte(adkCode), 0o600); err != nil {
		t.Fatalf("write adk fixture: %v", err)
	}
	if err := os.WriteFile(lgPath, []byte(lgCode), 0o600); err != nil {
		t.Fatalf("write lg fixture: %v", err)
	}
}

// verifyBridgeRoundTrip drives one Python bridge over stdio using NewExternalLoop.
func verifyBridgeRoundTrip(t *testing.T, pyBin string, pythonPath string, module string, entrypoint string) {
	t.Helper()
	ctx, cancel := context.WithTimeout(context.Background(), 15*time.Second)
	defer cancel()

	cb := newFakeCallbacks(true)
	runnable, err := NewExternalLoop(ctx, agentir.ExternalLoopSpec{
		Name:      module,
		Framework: module,
		Transport: agentir.ExternalLoopTransportSpec{
			Kind:    "stdio",
			Command: []string{pyBin, "-m", module, "--entrypoint", entrypoint},
			Env:     map[string]string{"PYTHONPATH": pythonPath},
		},
	}, cb)
	if err != nil {
		t.Fatalf("start %s: %v", module, err)
	}
	client := runnable.(*StdioClient)
	defer client.Close()
	if info := client.Info(); info == nil || info.Name == "" {
		t.Fatalf("%s initialize info missing: %#v", module, info)
	}
	assertFullBridgeBehavior(t, ctx, client, cb, module)
}

// assertFullBridgeBehavior checks Run+callbacks, Suspend+Resume, and Cancel on any ExternalLoop.
func assertFullBridgeBehavior(t *testing.T, ctx context.Context, runnable contract.Runnable, cb *fakeCallbacks, label string) {
	t.Helper()
	var events []contract.StreamEvent
	res, err := runnable.Run(ctx, contract.RunRequest{
		RunID:     "go-py-1",
		SessionID: "go-py-sess-1",
		Input:     map[string]any{"type": "text", "text": "go"},
		Tools:     []contract.ToolSchema{{Name: "lookup_order", Description: "Lookup"}},
	}, func(ev contract.StreamEvent) {
		events = append(events, ev)
	})
	if err != nil || res.Status != contract.StatusDone || !strings.Contains(res.Text, "paid") {
		t.Fatalf("%s run failed: res=%#v err=%v events=%#v", label, res, err, events)
	}
	cb.mu.Lock()
	toolCount := len(cb.toolCalls)
	cb.mu.Unlock()
	if toolCount == 0 || len(events) == 0 {
		t.Fatalf("%s expected live tool callback and streamed events: tools=%d events=%#v", label, toolCount, events)
	}

	assertSuspendResume(t, ctx, runnable, "go-py-susp", "go-py-sess-2", map[string]any{"type": "text", "text": "suspend"}, "True")

	cancelCtx, cancelRun := context.WithTimeout(ctx, 150*time.Millisecond)
	defer cancelRun()
	cancelRes, _ := runnable.Run(cancelCtx, contract.RunRequest{
		RunID: "go-py-cancel", SessionID: "go-py-sess-3", Input: map[string]any{"type": "text", "text": "slow"},
	}, nil)
	if cancelRes.Status != contract.StatusFailed || cancelRes.ErrorCode != "cancelled" {
		t.Fatalf("%s expected cancelled result, got %#v", label, cancelRes)
	}
}
