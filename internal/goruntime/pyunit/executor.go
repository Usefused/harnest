// Package pyunit owns the supervised Python unit worker executor for Fused tools.
package pyunit

import (
	"bufio"
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"os"
	"os/exec"
	"path/filepath"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"harnest.dev/harnest/internal/agentir"
	"harnest.dev/harnest/internal/goruntime/contract"
)

const (
	// defaultTimeout bounds single-call Python unit execution when no timeout is configured.
	defaultTimeout = 30 * time.Second
	// maxStderrBytes retains the tail of worker stderr for crash diagnostics.
	maxStderrBytes = 64 * 1024
	// shutdownGracePeriod bounds how long Close waits for stdin-EOF exit before killing.
	shutdownGracePeriod = 2 * time.Second
)

// Config configures a supervised Python unit worker executor.
type Config struct {
	Tool       agentir.ToolSpec
	PythonSpec agentir.PythonRuntimeSpec
	BaseDir    string
	SDKDir     string
	PythonPath []string
	Callbacks  contract.HarnessCallbacks
	Env        map[string]string
	Timeout    time.Duration
}

// Executor supervises a persistent `serve` mode Python unit worker and dispatches ToolCallRequests.
type Executor struct {
	cfg       Config
	pythonBin string
	sdkDir    string
	timeout   time.Duration
	seq       atomic.Int64
	mu        sync.Mutex
	worker    *workerProcess
	closed    bool
}

type workerProcess struct {
	cmd     *exec.Cmd
	stdin   io.WriteCloser
	writeMu sync.Mutex
	pendMu  sync.Mutex
	pending map[string]pendingCall
	done    chan struct{}
	dead    bool
	stderr  *tailBuffer
}

type pendingCall struct {
	ctx  context.Context
	resp chan protocolFrame
}

type protocolFrame struct {
	V       int             `json:"v"`
	ID      string          `json:"id"`
	Done    json.RawMessage `json:"done,omitempty"`
	HasDone bool            `json:"-"`
	Suspend *struct {
		Reason  string `json:"reason"`
		Message string `json:"message"`
		State   any    `json:"state"`
	} `json:"suspend,omitempty"`
	Failed *struct {
		Message   string `json:"message"`
		Retryable bool   `json:"retryable"`
	} `json:"failed,omitempty"`
	Call *struct {
		Seq  int64          `json:"seq"`
		Op   string         `json:"op"`
		Args map[string]any `json:"args"`
	} `json:"call,omitempty"`
}

// NewExecutor validates tool configuration, resolves the Python interpreter, and prepares supervision.
func NewExecutor(cfg Config) (*Executor, error) {
	// Require a valid module or entrypoint target before starting any worker.
	if err := validateToolRuntime(cfg.Tool.Runtime); err != nil {
		return nil, err
	}
	pythonBin, err := ResolvePython(cfg.PythonSpec, cfg.BaseDir)
	// Surface missing Python interpreter immediately rather than failing on the first tool call.
	if err != nil {
		return nil, err
	}
	return &Executor{
		cfg:       cfg,
		pythonBin: pythonBin,
		sdkDir:    resolveSDKDir(cfg.BaseDir, cfg.SDKDir),
		timeout:   resolveCallTimeout(cfg.Timeout, cfg.Tool.Options),
	}, nil
}

// validateToolRuntime verifies that the ToolSpec specifies a Python module or entrypoint.
func validateToolRuntime(rt agentir.ToolRuntimeSpec) error {
	hasModule := rt.Module != nil && *rt.Module != ""
	hasEntry := rt.Entrypoint != nil && *rt.Entrypoint != ""
	// Require at least one Python target reference.
	if !hasModule && !hasEntry {
		return fmt.Errorf("pyunit tool requires runtime.module or runtime.entrypoint")
	}
	return nil
}

// resolveCallTimeout selects the per-call timeout from Config, ToolOptionsSpec, or default.
func resolveCallTimeout(explicit time.Duration, opts *agentir.ToolOptionsSpec) time.Duration {
	if explicit > 0 {
		return explicit
	}
	if opts != nil && opts.TimeoutSeconds != nil && *opts.TimeoutSeconds > 0 {
		return time.Duration(*opts.TimeoutSeconds) * time.Second
	}
	return defaultTimeout
}

// Execute sends one invoke request to the supervised serve worker and awaits its outcome.
func (e *Executor) Execute(ctx context.Context, call contract.ToolCallRequest) (contract.ToolCallResult, error) {
	// Reject calls on nil or already closed executors.
	if e == nil {
		return contract.ToolCallResult{}, fmt.Errorf("pyunit executor is nil")
	}
	callCtx, cancel := withEffectiveTimeout(ctx, e.timeout)
	defer cancel()

	w, err := e.ensureWorker()
	if err != nil {
		return contract.ToolCallResult{}, err
	}
	reqID := "req-" + strconv.FormatInt(e.seq.Add(1), 10)
	respCh := make(chan protocolFrame, 1)
	w.registerPending(reqID, callCtx, respCh)

	reqBytes, err := e.encodeInvokeRequest(reqID, callCtx, call)
	if err != nil {
		w.removePending(reqID)
		return contract.ToolCallResult{}, err
	}
	// Clean up pending entry and surface write failure if the worker died mid-write.
	if err := w.writeLine(reqBytes); err != nil {
		w.removePending(reqID)
		return contract.ToolCallResult{}, fmt.Errorf("write request to python worker: %w", err)
	}
	return awaitResponse(callCtx, w, reqID, respCh)
}

// withEffectiveTimeout ensures callCtx has a deadline bounded by timeout.
func withEffectiveTimeout(ctx context.Context, timeout time.Duration) (context.Context, context.CancelFunc) {
	if timeout <= 0 {
		return context.WithCancel(ctx)
	}
	// Keep existing shorter deadline if caller already bounded ctx more tightly.
	if dl, ok := ctx.Deadline(); ok && time.Until(dl) <= timeout {
		return context.WithCancel(ctx)
	}
	return context.WithTimeout(ctx, timeout)
}

// awaitResponse waits for either the worker's response frame, worker exit, or context cancellation.
func awaitResponse(
	ctx context.Context,
	w *workerProcess,
	reqID string,
	respCh <-chan protocolFrame,
) (contract.ToolCallResult, error) {
	select {
	case frame, ok := <-respCh:
		if !ok {
			return contract.ToolCallResult{}, w.exitError()
		}
		return frameToResult(frame)
	case <-ctx.Done():
		w.removePending(reqID)
		return contract.ToolCallResult{}, fmt.Errorf("python unit call aborted: %w", ctx.Err())
	}
}

// frameToResult converts a decoded protocol outcome frame into contract.ToolCallResult.
func frameToResult(frame protocolFrame) (contract.ToolCallResult, error) {
	if frame.Failed != nil {
		return contract.ToolCallResult{IsErr: true, Error: frame.Failed.Message}, nil
	}
	if frame.Suspend != nil {
		return contract.ToolCallResult{
			IsErr: true,
			Error: fmt.Sprintf("approval required: %s", frame.Suspend.Message),
		}, nil
	}
	var output any
	// Decode JSON done payload (including literal null) into Go any.
	if len(frame.Done) > 0 && string(frame.Done) != "null" {
		if err := json.Unmarshal(frame.Done, &output); err != nil {
			return contract.ToolCallResult{}, fmt.Errorf("decode python unit done output: %w", err)
		}
	}
	return contract.ToolCallResult{Output: output}, nil
}

// encodeInvokeRequest builds the NDJSON invoke request for the Python unit worker.
func (e *Executor) encodeInvokeRequest(reqID string, ctx context.Context, call contract.ToolCallRequest) ([]byte, error) {
	input := call.Input
	if input == nil {
		input = map[string]any{}
	}
	unitName := e.resolveUnitName(call.Name)
	ctxObj := map[string]any{
		"invocation_id": call.InvocationID,
		"call_id":       call.CallID,
		"principal":     nonEmptyOrNil(call.Principal.UserID),
	}
	// Propagate remaining context budget in milliseconds for cooperative guest deadline enforcement.
	if dl, ok := ctx.Deadline(); ok {
		ms := time.Until(dl).Milliseconds()
		if ms < 1 {
			ms = 1
		}
		ctxObj["deadline_ms"] = ms
	}
	payload := map[string]any{
		"v":     1,
		"id":    reqID,
		"op":    "invoke",
		"unit":  unitName,
		"input": input,
		"ctx":   ctxObj,
	}
	return json.Marshal(payload)
}

// resolveUnitName determines the unit name registered in the Python worker.
func (e *Executor) resolveUnitName(callName string) string {
	if e.cfg.Tool.Name != "" {
		return e.cfg.Tool.Name
	}
	if e.cfg.Tool.Runtime.Symbol != nil && *e.cfg.Tool.Runtime.Symbol != "" {
		return *e.cfg.Tool.Runtime.Symbol
	}
	return callName
}

// nonEmptyOrNil returns nil for empty strings so principal serializes as JSON null when absent.
func nonEmptyOrNil(val string) any {
	if val == "" {
		return nil
	}
	return val
}

// Close gracefully closes stdin on any active Python worker and waits for termination.
func (e *Executor) Close() error {
	e.mu.Lock()
	e.closed = true
	w := e.worker
	e.worker = nil
	e.mu.Unlock()
	if w == nil {
		return nil
	}
	return w.shutdown()
}

// ensureWorker returns the active serve worker or spawns a fresh one if absent or crashed.
func (e *Executor) ensureWorker() (*workerProcess, error) {
	e.mu.Lock()
	defer e.mu.Unlock()
	if e.closed {
		return nil, fmt.Errorf("pyunit executor is closed")
	}
	// Reuse the existing worker while its stdout loop is still alive.
	if e.worker != nil && !e.worker.isDead() {
		return e.worker, nil
	}
	w, err := e.spawnWorker()
	if err != nil {
		return nil, err
	}
	e.worker = w
	return w, nil
}

// spawnWorker starts a `python -m unit` serve process and launches its stdout reader goroutine.
func (e *Executor) spawnWorker() (*workerProcess, error) {
	args := e.workerArgs()
	cmd := exec.Command(e.pythonBin, args...)
	if e.cfg.BaseDir != "" {
		cmd.Dir = e.cfg.BaseDir
	}
	cmd.Env = e.workerEnv()

	stdin, err := cmd.StdinPipe()
	if err != nil {
		return nil, fmt.Errorf("open python worker stdin: %w", err)
	}
	stdout, err := cmd.StdoutPipe()
	if err != nil {
		return nil, fmt.Errorf("open python worker stdout: %w", err)
	}
	stderrBuf := &tailBuffer{max: maxStderrBytes}
	cmd.Stderr = stderrBuf

	if err := cmd.Start(); err != nil {
		return nil, fmt.Errorf("start python worker (%s): %w", e.pythonBin, err)
	}
	w := &workerProcess{
		cmd:     cmd,
		stdin:   stdin,
		pending: map[string]pendingCall{},
		done:    make(chan struct{}),
		stderr:  stderrBuf,
	}
	go e.readWorkerLoop(w, stdout)
	return w, nil
}

// workerArgs constructs the CLI arguments for `python -m unit`.
func (e *Executor) workerArgs() []string {
	args := []string{"-m", "unit", "--mode", "serve"}
	rt := e.cfg.Tool.Runtime
	if rt.Module != nil && *rt.Module != "" {
		args = append(args, "--module", *rt.Module)
	}
	if rt.Symbol != nil && *rt.Symbol != "" {
		args = append(args, "--symbol", *rt.Symbol)
	}
	if rt.Entrypoint != nil && *rt.Entrypoint != "" {
		args = append(args, "--entrypoint", *rt.Entrypoint)
	}
	if e.cfg.Tool.Name != "" {
		args = append(args, "--name", e.cfg.Tool.Name)
	}
	return args
}

// workerEnv builds the isolated subprocess environment with HARNEST_UNIT_MODE=serve and PYTHONPATH.
func (e *Executor) workerEnv() []string {
	envMap := map[string]string{}
	for _, key := range []string{"PATH", "HOME", "TMPDIR", "TEMP", "TMP", "LANG", "LC_ALL", "TZ"} {
		if val, ok := os.LookupEnv(key); ok {
			envMap[key] = val
		}
	}
	for k, v := range e.cfg.Env {
		envMap[k] = v
	}
	envMap["HARNEST_UNIT_MODE"] = "serve"
	if pyPath := e.buildPythonPath(envMap["PYTHONPATH"]); pyPath != "" {
		envMap["PYTHONPATH"] = pyPath
	}
	out := make([]string, 0, len(envMap))
	for k, v := range envMap {
		out = append(out, k+"="+v)
	}
	return out
}

// buildPythonPath combines SDKDir, BaseDir, configured PythonPath entries, and any existing PYTHONPATH.
func (e *Executor) buildPythonPath(existing string) string {
	var parts []string
	if e.sdkDir != "" {
		parts = append(parts, e.sdkDir)
	}
	if e.cfg.BaseDir != "" {
		parts = append(parts, e.cfg.BaseDir)
	}
	parts = append(parts, e.cfg.PythonPath...)
	if existing != "" {
		parts = append(parts, existing)
	}
	return strings.Join(parts, string(filepath.ListSeparator))
}

// readWorkerLoop consumes NDJSON lines from worker stdout and routes responses or reverse calls.
func (e *Executor) readWorkerLoop(w *workerProcess, stdout io.ReadCloser) {
	defer func() {
		_ = w.cmd.Wait()
		w.markDeadAndFailPending()
		close(w.done)
	}()
	reader := bufio.NewReaderSize(stdout, 64*1024)
	for {
		line, err := reader.ReadBytes('\n')
		trimmed := bytes.TrimSpace(line)
		if len(trimmed) > 0 {
			e.handleWorkerLine(w, trimmed)
		}
		if err != nil {
			return
		}
	}
}

// handleWorkerLine decodes one NDJSON protocol frame and routes calls vs final outcomes.
func (e *Executor) handleWorkerLine(w *workerProcess, raw []byte) {
	var frame protocolFrame
	if err := json.Unmarshal(raw, &frame); err != nil {
		return
	}
	// Dispatch mid-call reverse requests asynchronously so stdout reading never stalls.
	if frame.Call != nil {
		callCtx := w.lookupContext(frame.ID)
		go e.handleReverseCall(callCtx, w, frame)
		return
	}
	w.deliverResponse(frame)
}

// handleReverseCall executes a unit's reverse call via HarnessCallbacks and writes the reply frame.
func (e *Executor) handleReverseCall(ctx context.Context, w *workerProcess, frame protocolFrame) {
	reply := e.dispatchReverseCall(ctx, frame)
	envelope := map[string]any{
		"v":     1,
		"id":    frame.ID,
		"reply": reply,
	}
	encoded, err := json.Marshal(envelope)
	if err != nil {
		return
	}
	_ = w.writeLine(encoded)
}

// dispatchReverseCall routes `tool.call`, `storage.call`, and direct state/journal ops to HarnessCallbacks.
func (e *Executor) dispatchReverseCall(ctx context.Context, frame protocolFrame) map[string]any {
	seq := frame.Call.Seq
	if e.cfg.Callbacks == nil {
		return reverseError(seq, "harness callbacks unavailable", "unavailable")
	}
	op := frame.Call.Op
	args := frame.Call.Args
	switch op {
	case "tool.call":
		return e.handleToolCall(ctx, seq, args)
	case "storage.call":
		return e.handleStorageCall(ctx, seq, args)
	default:
		return reverseError(seq, fmt.Sprintf("unsupported reverse op %q", op), "not_found")
	}
}

// handleToolCall invokes a nested tool via HarnessCallbacks.CallTool.
func (e *Executor) handleToolCall(ctx context.Context, seq int64, args map[string]any) map[string]any {
	name, _ := args["name"].(string)
	if name == "" {
		return reverseError(seq, "tool.call requires args.name", "error")
	}
	input, _ := args["input"].(map[string]any)
	if input == nil {
		input = map[string]any{}
	}
	res, err := e.cfg.Callbacks.CallTool(ctx, contract.ToolCallRequest{
		Name:  name,
		Input: input,
	})
	if err != nil {
		return reverseError(seq, err.Error(), "error")
	}
	if res.IsErr {
		return reverseError(seq, res.Error, "error")
	}
	return map[string]any{"seq": seq, "ok": res.Output}
}

// handleStorageCall maps `storage.call` methods onto HarnessCallbacks state and journal operations.
func (e *Executor) handleStorageCall(ctx context.Context, seq int64, args map[string]any) map[string]any {
	method, _ := args["method"].(string)
	callArgs, _ := args["args"].(map[string]any)
	sessionID, _ := callArgs["session_id"].(string)
	switch method {
	case "get_state", "state.get":
		state, err := e.cfg.Callbacks.GetState(ctx, sessionID)
		// Propagate state backend errors back to the unit as structured host errors.
		if err != nil {
			return reverseError(seq, err.Error(), "error")
		}
		return map[string]any{"seq": seq, "ok": state}
	case "get", "journal.get":
		key, _ := callArgs["key"].(string)
		val, found, err := e.cfg.Callbacks.GetJournal(ctx, sessionID, key)
		// Propagate journal read failures as structured host errors.
		if err != nil {
			return reverseError(seq, err.Error(), "error")
		}
		return map[string]any{"seq": seq, "ok": map[string]any{"found": found, "value": val}}
	case "put", "set", "journal.put":
		key, _ := callArgs["key"].(string)
		// Propagate journal write failures as structured host errors.
		if err := e.cfg.Callbacks.PutJournal(ctx, sessionID, key, callArgs["value"]); err != nil {
			return reverseError(seq, err.Error(), "error")
		}
		return map[string]any{"seq": seq, "ok": map[string]any{"saved": true}}
	default:
		return reverseError(seq, fmt.Sprintf("unsupported storage method %q", method), "not_found")
	}
}

// reverseError constructs a protocol v1 error reply payload for a reverse call.
func reverseError(seq int64, message, kind string) map[string]any {
	return map[string]any{
		"seq":   seq,
		"error": map[string]any{"message": message, "kind": kind},
	}
}

// registerPending records an in-flight request channel and context by correlation ID.
func (w *workerProcess) registerPending(id string, ctx context.Context, ch chan protocolFrame) {
	w.pendMu.Lock()
	w.pending[id] = pendingCall{ctx: ctx, resp: ch}
	w.pendMu.Unlock()
}

// removePending clears an outstanding request entry after cancellation or timeout.
func (w *workerProcess) removePending(id string) {
	w.pendMu.Lock()
	delete(w.pending, id)
	w.pendMu.Unlock()
}

// lookupContext retrieves the active call context for a request ID, defaulting to Background.
func (w *workerProcess) lookupContext(id string) context.Context {
	w.pendMu.Lock()
	entry, ok := w.pending[id]
	w.pendMu.Unlock()
	// Bind reverse calls to the originating request context while still in flight.
	if ok && entry.ctx != nil {
		return entry.ctx
	}
	return context.Background()
}

// deliverResponse resolves and closes the waiting channel for a matching request ID.
func (w *workerProcess) deliverResponse(frame protocolFrame) {
	w.pendMu.Lock()
	entry, ok := w.pending[frame.ID]
	// Remove matched request before releasing the lock so duplicates cannot resend.
	if ok {
		delete(w.pending, frame.ID)
	}
	w.pendMu.Unlock()
	// Ignore late frames for already-timed-out or canceled requests.
	if ok {
		entry.resp <- frame
		close(entry.resp)
	}
}

// markDeadAndFailPending marks the worker exited and closes all waiting response channels.
func (w *workerProcess) markDeadAndFailPending() {
	w.pendMu.Lock()
	w.dead = true
	for id, entry := range w.pending {
		delete(w.pending, id)
		close(entry.resp)
	}
	w.pendMu.Unlock()
}

// isDead reports whether the worker stdout reader loop has terminated.
func (w *workerProcess) isDead() bool {
	w.pendMu.Lock()
	defer w.pendMu.Unlock()
	return w.dead
}

// writeLine atomically writes one NDJSON frame terminated by a newline to worker stdin.
func (w *workerProcess) writeLine(raw []byte) error {
	w.writeMu.Lock()
	defer w.writeMu.Unlock()
	line := append(raw, '\n')
	_, err := w.stdin.Write(line)
	return err
}

// exitError builds an error summarizing an unexpected worker exit and captured stderr.
func (w *workerProcess) exitError() error {
	detail := strings.TrimSpace(w.stderr.String())
	// Include captured worker stderr tail when non-empty for crash diagnosis.
	if detail != "" {
		return fmt.Errorf("python unit worker exited unexpectedly: %s", detail)
	}
	return errors.New("python unit worker exited unexpectedly")
}

// shutdown closes worker stdin to request clean exit, killing the process after grace timeout.
func (w *workerProcess) shutdown() error {
	_ = w.stdin.Close()
	select {
	case <-w.done:
		return nil
	case <-time.After(shutdownGracePeriod):
		// Force-kill stubborn worker processes after the graceful stdin-EOF window expires.
		if w.cmd.Process != nil {
			_ = w.cmd.Process.Kill()
		}
		<-w.done
		return nil
	}
}

// tailBuffer retains the trailing max bytes written to stderr for crash diagnostics.
type tailBuffer struct {
	mu  sync.Mutex
	buf []byte
	max int
}

// Write appends p while keeping at most max trailing bytes.
func (t *tailBuffer) Write(p []byte) (int, error) {
	t.mu.Lock()
	defer t.mu.Unlock()
	t.buf = append(t.buf, p...)
	if len(t.buf) > t.max {
		t.buf = append([]byte(nil), t.buf[len(t.buf)-t.max:]...)
	}
	return len(p), nil
}

// String returns the captured stderr tail.
func (t *tailBuffer) String() string {
	t.mu.Lock()
	defer t.mu.Unlock()
	return string(t.buf)
}
