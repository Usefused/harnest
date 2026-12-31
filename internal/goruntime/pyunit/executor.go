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
	"harnest.dev/harnest/internal/goruntime/hostops"
)

const (
	// defaultTimeout bounds single-call Python unit execution when no timeout is configured.
	defaultTimeout = 30 * time.Second
	// maxStderrBytes retains the tail of worker stderr for crash diagnostics.
	maxStderrBytes = 64 * 1024
	// maxProtocolLineBytes caps NDJSON stdout frames at 4 MiB to match the unit protocol limit.
	maxProtocolLineBytes = 4 * 1024 * 1024
	// shutdownGracePeriod bounds how long Close waits for stdin-EOF exit before killing.
	shutdownGracePeriod = 2 * time.Second
)

// errLineTooLong signals that a worker stdout frame exceeded maxProtocolLineBytes.
var errLineTooLong = errors.New("python unit worker stdout frame exceeded 4 MiB limit")

// Config configures a supervised Python unit worker executor.
type Config struct {
	Tool        agentir.ToolSpec
	PythonSpec  agentir.PythonRuntimeSpec
	BaseDir     string
	SDKDir      string
	PythonPath  []string
	Callbacks   contract.HarnessCallbacks
	Env         map[string]string
	Timeout     time.Duration
	Permissions *Permissions
}

// Compile-time check ensuring Executor satisfies contract.ResumableToolExecutor.
var _ contract.ResumableToolExecutor = (*Executor)(nil)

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
	cmd      *exec.Cmd
	stdin    io.WriteCloser
	writeMu  sync.Mutex
	pendMu   sync.Mutex
	pending  map[string]pendingCall
	done     chan struct{}
	dead     bool
	fatalErr error
	stderr   *hostops.TailBuffer
}

type pendingCall struct {
	ctx  context.Context
	call contract.ToolCallRequest
	resp chan protocolFrame
}

type protocolFrame struct {
	V       int             `json:"v"`
	ID      string          `json:"id"`
	Done    json.RawMessage `json:"done,omitempty"`
	HasDone bool            `json:"-"`
	Effects json.RawMessage `json:"effects,omitempty"`
	Suspend *wireSuspend    `json:"suspend,omitempty"`
	Failed  *struct {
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
	return e.InvokeRaw(ctx, e.resolveUnitName(call.Name), call.Input, call)
}

// Resume sends a protocol v1 resume request delivering an approval decision and saved state.
func (e *Executor) Resume(ctx context.Context, call contract.ToolCallRequest, approved bool, reason string, state map[string]any) (contract.ToolCallResult, error) {
	// Reject calls on nil executors immediately.
	if e == nil {
		return contract.ToolCallResult{}, fmt.Errorf("pyunit executor is nil")
	}
	callCtx, cancel := withEffectiveTimeout(ctx, e.timeout)
	defer cancel()
	reqID := "req-" + strconv.FormatInt(e.seq.Add(1), 10)
	reqBytes, err := e.encodeResumeRequest(reqID, callCtx, e.resolveUnitName(call.Name), call, approved, reason, state)
	if err != nil {
		return contract.ToolCallResult{}, err
	}
	return e.sendAndAwait(callCtx, reqID, call, reqBytes)
}

// InvokeRaw dispatches an invoke frame for unitName and input over the supervised Python worker.
func (e *Executor) InvokeRaw(ctx context.Context, unitName string, input map[string]any, call contract.ToolCallRequest) (contract.ToolCallResult, error) {
	// Reject calls on nil or already closed executors.
	if e == nil {
		return contract.ToolCallResult{}, fmt.Errorf("pyunit executor is nil")
	}
	if strings.TrimSpace(unitName) == "" {
		unitName = e.resolveUnitName(call.Name)
	}
	callCtx, cancel := withEffectiveTimeout(ctx, e.timeout)
	defer cancel()
	reqID := "req-" + strconv.FormatInt(e.seq.Add(1), 10)
	reqBytes, err := e.encodeInvokeRequest(reqID, callCtx, unitName, input, call)
	if err != nil {
		return contract.ToolCallResult{}, err
	}
	return e.sendAndAwait(callCtx, reqID, call, reqBytes)
}

// ExecuteHook invokes a lifecycle hook unit and maps its output into contract.HookResponse.
func (e *Executor) ExecuteHook(ctx context.Context, req contract.HookRequest) (contract.HookResponse, error) {
	unitName := e.resolveUnitName(req.Phase)
	call := contract.ToolCallRequest{
		InvocationID: req.InvocationID,
		CallID:       req.CallID,
		SessionID:    req.SessionID,
		Name:         unitName,
		Input:        req.Payload,
		Principal:    req.Principal,
	}
	ctx = WithCallMetadata(ctx, CallMetadata{
		Framework: req.Framework,
		AgentName: req.AgentName,
		Metadata:  req.Metadata,
	})
	res, err := e.InvokeRaw(ctx, unitName, req.Payload, call)
	return mapHookResult(res, err)
}

// ExecuteTask invokes a background task unit with taskName and input payload.
func (e *Executor) ExecuteTask(ctx context.Context, taskName string, input map[string]any, call contract.ToolCallRequest) (contract.ToolCallResult, error) {
	if strings.TrimSpace(taskName) == "" {
		taskName = e.resolveUnitName(call.Name)
	}
	call.Name = taskName
	return e.InvokeRaw(ctx, taskName, input, call)
}

// ExecuteCron invokes a scheduled cron unit with an empty input payload.
func (e *Executor) ExecuteCron(ctx context.Context, cronName string, call contract.ToolCallRequest) (contract.ToolCallResult, error) {
	if strings.TrimSpace(cronName) == "" {
		cronName = e.resolveUnitName(call.Name)
	}
	call.Name = cronName
	return e.InvokeRaw(ctx, cronName, map[string]any{}, call)
}

// sendAndAwait writes an encoded request frame to the worker and awaits its correlated reply.
func (e *Executor) sendAndAwait(callCtx context.Context, reqID string, call contract.ToolCallRequest, reqBytes []byte) (contract.ToolCallResult, error) {
	w, err := e.ensureWorker()
	if err != nil {
		return contract.ToolCallResult{}, err
	}
	respCh := make(chan protocolFrame, 1)
	// Reject immediately if the worker exited between ensureWorker and pending registration.
	if err := w.registerPending(reqID, callCtx, call, respCh); err != nil {
		return contract.ToolCallResult{}, err
	}
	// Clean up pending entry and surface write failure if the worker died mid-write.
	if err := w.writeLine(reqBytes); err != nil {
		w.removePending(reqID)
		return contract.ToolCallResult{}, fmt.Errorf("write request to python worker: %w", err)
	}
	return e.awaitResponse(callCtx, w, reqID, call.CallID, respCh)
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

// awaitResponse waits for the response frame, worker exit, or context cancellation.
func (e *Executor) awaitResponse(
	ctx context.Context,
	w *workerProcess,
	reqID string,
	callID string,
	respCh <-chan protocolFrame,
) (contract.ToolCallResult, error) {
	select {
	case frame, ok := <-respCh:
		if !ok {
			return contract.ToolCallResult{}, w.exitError()
		}
		return frameToResult(callID, frame)
	case <-w.done:
		w.removePending(reqID)
		return contract.ToolCallResult{}, w.exitError()
	case <-ctx.Done():
		w.removePending(reqID)
		// Recycle and kill stuck workers on timeout/cancellation so blocked Python threads cannot pile up.
		e.recycleWorker(w)
		w.forceKill()
		return contract.ToolCallResult{}, fmt.Errorf("python unit call aborted: %w", ctx.Err())
	}
}

// recycleWorker detaches w from the executor if it is still the active worker process.
func (e *Executor) recycleWorker(w *workerProcess) {
	e.mu.Lock()
	if e.worker == w {
		e.worker = nil
	}
	e.mu.Unlock()
}

// frameToResult converts a decoded protocol outcome frame into contract.ToolCallResult.
func frameToResult(callID string, frame protocolFrame) (contract.ToolCallResult, error) {
	if frame.Failed != nil {
		return contract.ToolCallResult{IsErr: true, Error: frame.Failed.Message}, nil
	}
	if frame.Suspend != nil {
		return contract.ToolCallResult{Suspend: parseProtocolSuspend(frame.Suspend, callID)}, nil
	}
	var output any
	// Decode JSON done payload (including literal null) into Go any.
	if len(frame.Done) > 0 && string(frame.Done) != "null" {
		if err := json.Unmarshal(frame.Done, &output); err != nil {
			return contract.ToolCallResult{}, fmt.Errorf("decode python unit done output: %w", err)
		}
	}
	return contract.ToolCallResult{Output: output, Effects: parseProtocolEffects(frame.Effects)}, nil
}

// buildCtxObject constructs the protocol v1 ctx metadata object with remaining deadline and extended fields.
func buildCtxObject(ctx context.Context, call contract.ToolCallRequest) map[string]any {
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
	populateExtendedWireCtx(ctx, call, ctxObj)
	return ctxObj
}

// encodeInvokeRequest builds the NDJSON invoke request for the Python unit worker.
func (e *Executor) encodeInvokeRequest(reqID string, ctx context.Context, unitName string, input map[string]any, call contract.ToolCallRequest) ([]byte, error) {
	if input == nil {
		input = map[string]any{}
	}
	payload := map[string]any{
		"v":     1,
		"id":    reqID,
		"op":    "invoke",
		"unit":  unitName,
		"input": input,
		"ctx":   buildCtxObject(ctx, call),
	}
	return json.Marshal(payload)
}

// encodeResumeRequest builds the NDJSON resume request delivering approval decision and saved state.
func (e *Executor) encodeResumeRequest(reqID string, ctx context.Context, unitName string, call contract.ToolCallRequest, approved bool, reason string, state map[string]any) ([]byte, error) {
	decision := map[string]any{"approved": approved}
	if reason != "" {
		decision["reason"] = reason
	}
	payload := map[string]any{
		"v":        1,
		"id":       reqID,
		"op":       "resume",
		"unit":     unitName,
		"decision": decision,
		"state":    state,
		"ctx":      buildCtxObject(ctx, call),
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

// spawnWorker starts a `python -m harnest.sdk` serve process and launches its stdout reader goroutine.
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
	stderrBuf := hostops.NewTailBuffer(maxStderrBytes)
	w := &workerProcess{
		cmd:     cmd,
		stdin:   stdin,
		pending: map[string]pendingCall{},
		done:    make(chan struct{}),
		stderr:  stderrBuf,
	}
	// Tee worker stderr into UnitLogWriter so ctx.log() lines export to OTLP /v1/logs with trace correlation.
	cmd.Stderr = hostops.NewUnitLogWriter(stderrBuf, func() contract.HarnessCallbacks { return e.cfg.Callbacks }, w.lookupCallContext)

	if err := cmd.Start(); err != nil {
		return nil, fmt.Errorf("start python worker (%s): %w", e.pythonBin, err)
	}
	go e.readWorkerLoop(w, stdout)
	return w, nil
}

// lookupCallContext returns the active invocation context matching callID for OTLP trace/span log correlation.
func (w *workerProcess) lookupCallContext(callID string) context.Context {
	w.pendMu.Lock()
	defer w.pendMu.Unlock()
	var fallback context.Context
	for _, p := range w.pending {
		// Prefer exact call_id match when multiple Python tool calls run concurrently on one worker.
		if callID != "" && p.call.CallID == callID {
			return p.ctx
		}
		if fallback == nil {
			fallback = p.ctx
		}
	}
	// Fall back to the sole in-flight context only when a single call is active.
	if len(w.pending) == 1 {
		return fallback
	}
	return nil
}

// workerArgs constructs the CLI arguments for `python -m harnest.sdk`.
func (e *Executor) workerArgs() []string {
	args := []string{"-m", WorkerModule, "--mode", "serve"}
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

// workerEnv inherits the host environment (unless restricted by Permissions) while letting explicit overrides, mode, and PYTHONPATH win.
func (e *Executor) workerEnv() []string {
	envMap := map[string]string{}
	// Inherit host environment variables unless denied or filtered by Permissions.
	if e.cfg.Permissions == nil || !e.cfg.Permissions.DenyAllEnv {
		allowed := hostops.BuildEnvAllowSet(e.cfg.Permissions)
		for _, entry := range os.Environ() {
			// Retain only well-formed KEY=VALUE pairs permitted by the env allowlist.
			if k, v, ok := strings.Cut(entry, "="); ok && (allowed == nil || allowed[k]) {
				envMap[k] = v
			}
		}
	}
	for k, v := range e.cfg.Env {
		envMap[k] = v
	}
	// Always force serve mode regardless of caller or host environment settings.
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
		// Embedded wheels live beside CPython in the private extracted runtime.
		if e.cfg.PythonSpec.Packaging == "embedded" {
			parts = append(parts, filepath.Join(e.cfg.BaseDir, "runtime", "site-packages"))
		}
	}
	parts = append(parts, e.cfg.PythonPath...)
	if existing != "" {
		parts = append(parts, existing)
	}
	return strings.Join(parts, string(filepath.ListSeparator))
}

// readWorkerLoop consumes bounded NDJSON lines from worker stdout and routes responses or reverse calls.
func (e *Executor) readWorkerLoop(w *workerProcess, stdout io.ReadCloser) {
	defer func() {
		_ = w.cmd.Wait()
		w.markDeadAndFailPending()
		close(w.done)
	}()
	reader := bufio.NewReaderSize(stdout, 64*1024)
	for {
		line, err := readBoundedLine(reader, maxProtocolLineBytes)
		// Abort and recycle immediately on oversize stdout frames.
		if errors.Is(err, errLineTooLong) {
			e.failWorkerProtocol(w, err)
			return
		}
		trimmed := bytes.TrimSpace(line)
		// Abort and recycle on corrupted/malformed frames instead of silently dropping them.
		if len(trimmed) > 0 {
			if lineErr := e.handleWorkerLine(w, trimmed); lineErr != nil {
				e.failWorkerProtocol(w, lineErr)
				return
			}
		}
		if err != nil {
			return
		}
	}
}

// readBoundedLine reads one newline-delimited frame while capping buffered size at maxBytes.
func readBoundedLine(reader *bufio.Reader, maxBytes int) ([]byte, error) {
	var buf []byte
	for {
		chunk, err := reader.ReadSlice('\n')
		// Reject lines that exceed the protocol cap before allocating unbounded memory.
		if len(buf)+len(chunk) > maxBytes {
			return nil, errLineTooLong
		}
		buf = append(buf, chunk...)
		// BufferFull means more bytes remain before the trailing newline.
		if errors.Is(err, bufio.ErrBufferFull) {
			continue
		}
		return buf, err
	}
}

// failWorkerProtocol records a fatal protocol error, detaches the worker, and kills it.
func (e *Executor) failWorkerProtocol(w *workerProcess, err error) {
	w.setFatalError(err)
	e.recycleWorker(w)
	w.killProcess()
}

// handleWorkerLine decodes and validates one NDJSON protocol frame and routes calls vs final outcomes.
func (e *Executor) handleWorkerLine(w *workerProcess, raw []byte) error {
	frame, err := decodeProtocolFrame(raw)
	if err != nil {
		return err
	}
	// Dispatch mid-call reverse requests asynchronously so stdout reading never stalls.
	if frame.Call != nil {
		entry, ok := w.lookupPending(frame.ID)
		// Reject reverse callbacks for unknown or already-expired request IDs.
		if !ok || entry.ctx == nil {
			go w.writeReverseError(frame.ID, frame.Call.Seq, "unknown or expired request id", "cancelled")
			return nil
		}
		go e.handleReverseCall(entry, w, frame)
		return nil
	}
	w.deliverResponse(frame)
	return nil
}

// decodeProtocolFrame parses raw JSON into a protocolFrame and validates required outcome/call fields.
func decodeProtocolFrame(raw []byte) (protocolFrame, error) {
	var rawMap map[string]json.RawMessage
	// Verify the frame is a valid JSON object so key presence (including done:null) is detectable.
	if err := json.Unmarshal(raw, &rawMap); err != nil || rawMap == nil {
		return protocolFrame{}, fmt.Errorf("python unit worker emitted invalid JSON frame: %s", truncateFrame(raw))
	}
	var frame protocolFrame
	if err := json.Unmarshal(raw, &frame); err != nil {
		return protocolFrame{}, fmt.Errorf("python unit worker emitted malformed protocol frame: %w", err)
	}
	_, frame.HasDone = rawMap["done"]
	// Reject empty or unrecognized frames that carry no terminal outcome or reverse call.
	if !frame.HasDone && frame.Suspend == nil && frame.Failed == nil && frame.Call == nil {
		return protocolFrame{}, fmt.Errorf("python unit worker emitted malformed frame missing done/suspend/failed/call")
	}
	return frame, nil
}

// truncateFrame shortens corrupted stdout lines for error diagnostics.
func truncateFrame(raw []byte) string {
	const limit = 256
	if len(raw) <= limit {
		return string(raw)
	}
	return string(raw[:limit]) + "..."
}

// handleReverseCall executes a unit's reverse call via HarnessCallbacks and writes the reply frame.
func (e *Executor) handleReverseCall(entry pendingCall, w *workerProcess, frame protocolFrame) {
	reply := e.dispatchReverseCall(entry, frame)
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

// writeReverseError emits a structured error reply for a rejected reverse call.
func (w *workerProcess) writeReverseError(reqID string, seq int64, message, kind string) {
	envelope := map[string]any{
		"v":     1,
		"id":    reqID,
		"reply": reverseError(seq, message, kind),
	}
	encoded, err := json.Marshal(envelope)
	if err != nil {
		return
	}
	_ = w.writeLine(encoded)
}

// registerPending records an in-flight request unless the worker has already exited.
func (w *workerProcess) registerPending(
	id string,
	ctx context.Context,
	call contract.ToolCallRequest,
	ch chan protocolFrame,
) error {
	w.pendMu.Lock()
	defer w.pendMu.Unlock()
	// Prevent registering new requests after readWorkerLoop has marked the worker dead.
	if w.dead {
		return w.exitErrorLocked()
	}
	w.pending[id] = pendingCall{ctx: ctx, call: call, resp: ch}
	return nil
}

// removePending clears an outstanding request entry after cancellation or timeout.
func (w *workerProcess) removePending(id string) {
	w.pendMu.Lock()
	delete(w.pending, id)
	w.pendMu.Unlock()
}

// lookupPending retrieves the active pending call metadata for a request ID.
func (w *workerProcess) lookupPending(id string) (pendingCall, bool) {
	w.pendMu.Lock()
	entry, ok := w.pending[id]
	w.pendMu.Unlock()
	return entry, ok
}

// setFatalError stores the first fatal protocol error reported by readWorkerLoop.
func (w *workerProcess) setFatalError(err error) {
	w.pendMu.Lock()
	if w.fatalErr == nil {
		w.fatalErr = err
	}
	w.pendMu.Unlock()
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

// exitError builds an error summarizing an unexpected worker exit, fatal protocol error, or stderr.
func (w *workerProcess) exitError() error {
	w.pendMu.Lock()
	defer w.pendMu.Unlock()
	return w.exitErrorLocked()
}

// exitErrorLocked builds the worker exit error while w.pendMu is already held.
func (w *workerProcess) exitErrorLocked() error {
	// Prefer fatal protocol framing errors over generic exit diagnostics.
	if w.fatalErr != nil {
		return w.fatalErr
	}
	detail := strings.TrimSpace(w.stderr.String())
	// Include captured worker stderr tail when non-empty for crash diagnosis.
	if detail != "" {
		return fmt.Errorf("python unit worker exited unexpectedly: %s", detail)
	}
	return errors.New("python unit worker exited unexpectedly")
}

// closeStdin safely closes worker stdin under writeMu to avoid racing with writeLine.
func (w *workerProcess) closeStdin() {
	w.writeMu.Lock()
	defer w.writeMu.Unlock()
	if w.stdin != nil {
		_ = w.stdin.Close()
	}
}

// killProcess terminates the underlying OS process if it has started.
func (w *workerProcess) killProcess() {
	if w.cmd != nil && w.cmd.Process != nil {
		_ = w.cmd.Process.Kill()
	}
}

// forceKill immediately closes stdin, kills the worker process, and waits for reader exit.
func (w *workerProcess) forceKill() {
	w.closeStdin()
	w.killProcess()
	<-w.done
}

// shutdown closes worker stdin to request clean exit, killing the process after grace timeout.
func (w *workerProcess) shutdown() error {
	w.closeStdin()
	select {
	case <-w.done:
		return nil
	case <-time.After(shutdownGracePeriod):
		// Force-kill stubborn worker processes after the graceful stdin-EOF window expires.
		w.killProcess()
		<-w.done
		return nil
	}
}
