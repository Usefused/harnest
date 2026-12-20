// Shared test harness, HTTP helpers, and JSON utilities for the wire contract suite.
package wire

import (
	"bytes"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"os"
	"strings"
	"sync"
	"testing"
	"time"

	"harnest.dev/harnest/contracts/engine"
	"harnest.dev/harnest/contracts/fakellm"
)

var (
	sharedMu     sync.Mutex
	sharedEngine *engine.Engine
	sharedFake   *fakellm.Server
	sharedErr    error
)

// TestMain ensures the shared engine process and fake LLM server are shut down on exit.
func TestMain(m *testing.M) {
	code := m.Run()
	stopShared()
	os.Exit(code)
}

// stopShared tears down the lazily started shared engine and fake model server.
func stopShared() {
	sharedMu.Lock()
	eng := sharedEngine
	fake := sharedFake
	sharedEngine = nil
	sharedFake = nil
	sharedMu.Unlock()
	// Close the fake LLM first so any in-flight engine call unblocks quickly.
	if fake != nil {
		fake.Close()
	}
	// Terminate the spawned server cleanly via its recorded temp-dir handle if still alive.
	if eng != nil {
		cleanupShared(eng)
	}
}

// core returns the shared "core" engine instance, resetting the fake LLM to script.
func core(t *testing.T, script fakellm.Script) (*engine.Engine, *fakellm.Server) {
	t.Helper()
	eng, fake := ensureShared(t)
	fake.Reset()
	fake.SetScript(script)
	return eng, fake
}

// sharedCleanupHolder captures the fake testing.TB cleanups for the package-level server.
type sharedCleanupHolder struct {
	testing.TB
	mu       sync.Mutex
	cleanups []func()
	tmpDir   string
}

// Helper is a no-op stub satisfying testing.TB for package-level engine startup.
func (s *sharedCleanupHolder) Helper() {}

// Cleanup records teardown hooks so TestMain can invoke them when the suite finishes.
func (s *sharedCleanupHolder) Cleanup(fn func()) {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.cleanups = append(s.cleanups, fn)
}

// TempDir creates a dedicated temp directory removed when runCleanups runs.
func (s *sharedCleanupHolder) TempDir() string {
	dir, err := os.MkdirTemp("", "harnest-wire-*")
	// Panic because no real *testing.T exists during shared teardown allocation.
	if err != nil {
		panic(fmt.Sprintf("wire: create temp dir: %v", err))
	}
	s.mu.Lock()
	s.tmpDir = dir
	s.mu.Unlock()
	return dir
}

// Fatalf records the startup error and panics to abort ensureShared cleanly.
func (s *sharedCleanupHolder) Fatalf(format string, args ...any) {
	panic(fmt.Sprintf(format, args...))
}

// runCleanups executes recorded teardown hooks in reverse order and deletes temp files.
func (s *sharedCleanupHolder) runCleanups() {
	s.mu.Lock()
	fns := append([]func( ){}, s.cleanups...)
	dir := s.tmpDir
	s.cleanups = nil
	s.mu.Unlock()
	for i := len(fns) - 1; i >= 0; i-- {
		fns[i]()
	}
	// Remove the copied fixture directory after the engine process exits.
	if dir != "" {
		_ = os.RemoveAll(dir)
	}
}

var sharedHolder *sharedCleanupHolder

// cleanupShared invokes teardown hooks recorded for the package-level engine.
func cleanupShared(_ *engine.Engine) {
	// Only clean up when a shared holder was initialized by ensureShared.
	if sharedHolder != nil {
		sharedHolder.runCleanups()
		sharedHolder = nil
	}
}

// ensureShared lazily launches the shared core fixture once per test binary invocation.
func ensureShared(t *testing.T) (*engine.Engine, *fakellm.Server) {
	t.Helper()
	sharedMu.Lock()
	defer sharedMu.Unlock()
	// Replay a cached startup failure immediately instead of retrying on every test.
	if sharedErr != nil {
		t.Fatalf("shared engine unavailable: %v", sharedErr)
	}
	// Reuse the already-running server across tests for fast conformance execution.
	if sharedEngine != nil {
		return sharedEngine, sharedFake
	}
	fake := fakellm.Start(fakellm.Text("ok"))
	holder := &sharedCleanupHolder{}
	pg := true
	var eng *engine.Engine
	func() {
		defer func() {
			if r := recover(); r != nil {
				sharedErr = fmt.Errorf("%v", r)
			}
		}()
		eng = engine.Start(holder, engine.Spec{
			Fixture:    "core",
			FakeLLM:    fake,
			Playground: &pg,
		})
	}()
	// Abort this test and cache the error if startup panicked inside holder.Fatalf.
	if sharedErr != nil {
		holder.runCleanups()
		fake.Close()
		t.Fatalf("shared engine failed to start: %v", sharedErr)
	}
	sharedHolder = holder
	sharedEngine = eng
	sharedFake = fake
	return eng, fake
}

// doHTTP performs an HTTP request with optional JSON body and headers, returning status, headers, and raw body.
func doHTTP(t *testing.T, eng *engine.Engine, method, path string, body any, headers map[string]string) (*http.Response, []byte) {
	t.Helper()
	var reader io.Reader
	// Marshal non-nil bodies as JSON unless callers already passed raw bytes or a string.
	if body != nil {
		switch v := body.(type) {
		case []byte:
			reader = bytes.NewReader(v)
		case string:
			reader = strings.NewReader(v)
		default:
			raw, err := json.Marshal(v)
			if err != nil {
				t.Fatalf("marshal request %s %s: %v", method, path, err)
			}
			reader = bytes.NewReader(raw)
		}
	}
	req, err := http.NewRequest(method, eng.URL(path), reader)
	// Fail immediately if the test supplied an invalid URL or method.
	if err != nil {
		t.Fatalf("new request %s %s: %v", method, path, err)
	}
	// Default Content-Type to JSON whenever a structured body is provided.
	if body != nil {
		req.Header.Set("Content-Type", "application/json")
	}
	for k, v := range headers {
		req.Header.Set(k, v)
	}
	resp, err := eng.Client.Do(req)
	// Include server logs on transport failure to speed up diagnosis.
	if err != nil {
		t.Fatalf("%s %s failed: %v\nlogs:\n%s", method, path, err, eng.Logs())
	}
	defer resp.Body.Close()
	raw, err := io.ReadAll(resp.Body)
	// Fail if reading the response body fails mid-stream.
	if err != nil {
		t.Fatalf("read %s %s body: %v", method, path, err)
	}
	return resp, raw
}

// doJSON performs an HTTP request, asserts wantStatus, and decodes the JSON object response.
func doJSON(t *testing.T, eng *engine.Engine, method, path string, body any, wantStatus int) map[string]any {
	t.Helper()
	resp, raw := doHTTP(t, eng, method, path, body, nil)
	// Check exact HTTP status before attempting JSON decoding.
	if resp.StatusCode != wantStatus {
		t.Fatalf("%s %s: got status %d want %d, body=%s", method, path, resp.StatusCode, wantStatus, string(raw))
	}
	var out map[string]any
	// Require a valid JSON object body on JSON endpoints.
	if err := json.Unmarshal(raw, &out); err != nil {
		t.Fatalf("%s %s: invalid JSON %q: %v", method, path, string(raw), err)
	}
	return out
}

// postResponse sends POST /responses and returns the decoded JSON envelope.
func postResponse(t *testing.T, eng *engine.Engine, payload map[string]any) map[string]any {
	t.Helper()
	return doJSON(t, eng, http.MethodPost, "/responses", payload, http.StatusOK)
}

// newSession creates a fresh session via POST /sessions and returns its id.
func newSession(t *testing.T, eng *engine.Engine) string {
	t.Helper()
	body := doJSON(t, eng, http.MethodPost, "/sessions", map[string]any{}, http.StatusCreated)
	id, _ := body["id"].(string)
	// Require a non-empty server-assigned session identifier.
	if id == "" {
		t.Fatalf("POST /sessions missing id: %+v", body)
	}
	return id
}

// responseText extracts assistant output text from any v0.5.1 response envelope variant.
func responseText(body map[string]any) string {
	// Direct outputText field is used on compact responses.
	if s, ok := body["outputText"].(string); ok && s != "" {
		return s
	}
	// Some envelopes place final text under output.text or output.
	if s, ok := body["output"].(string); ok && s != "" {
		return s
	}
	if m, ok := body["output"].(map[string]any); ok {
		if s, ok := m["text"].(string); ok {
			return s
		}
	}
	// Fall back to nested content/message text arrays if present.
	if msgs, ok := body["output"].([]any); ok {
		return extractNestedText(msgs)
	}
	return ""
}

// extractNestedText joins text fragments inside an output item slice.
func extractNestedText(items []any) string {
	var parts []string
	for _, item := range items {
		m, ok := item.(map[string]any)
		// Skip non-object output entries.
		if !ok {
			continue
		}
		if s, ok := m["text"].(string); ok && s != "" {
			parts = append(parts, s)
		}
	}
	return strings.Join(parts, "")
}

// extractPending extracts the pending approval or client tool action from a suspended response.
func extractPending(body map[string]any) (actionType, actionID string, ok bool) {
	// v0.5.1 surfaces pending waits under requiredAction or approval/clientTool fields.
	if req, exists := body["requiredAction"].(map[string]any); exists {
		actionType, _ = req["type"].(string)
		actionID, _ = req["id"].(string)
		if actionID != "" {
			return actionType, actionID, true
		}
	}
	if app, exists := body["approval"].(map[string]any); exists {
		if id, _ := app["id"].(string); id != "" {
			return "approval", id, true
		}
	}
	if ct, exists := body["clientTool"].(map[string]any); exists {
		if id, _ := ct["id"].(string); id != "" {
			return "client_tool", id, true
		}
	}
	return "", "", false
}

// assertErrorBody verifies that an error response carries a JSON error or detail field.
func assertErrorBody(t *testing.T, raw []byte, context string) {
	t.Helper()
	var payload map[string]any
	// Error bodies must be JSON objects so SDK clients can parse them consistently.
	if err := json.Unmarshal(raw, &payload); err != nil {
		t.Fatalf("%s: expected JSON error body, got %q: %v", context, string(raw), err)
	}
	_, hasError := payload["error"]
	_, hasDetail := payload["detail"]
	// Accept FastAPI's {"detail": ...} or structured {"error": ...} envelopes.
	if !hasError && !hasDetail {
		t.Fatalf("%s: error body missing 'error' or 'detail' field: %+v", context, payload)
	}
}

// waitUntil polls fn until it returns true or timeout elapses.
func waitUntil(timeout time.Duration, fn func() bool) bool {
	deadline := time.Now().Add(timeout)
	for time.Now().Before(deadline) {
		// Return as soon as the observed state matches the caller's condition.
		if fn() {
			return true
		}
		time.Sleep(50 * time.Millisecond)
	}
	return fn()
}
