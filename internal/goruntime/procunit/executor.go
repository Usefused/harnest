// Package procunit owns compiled-unit process execution over the Fused unit protocol (v1 NDJSON) for any language.
package procunit

import (
	"bufio"
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"os/exec"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"harnest.dev/harnest/internal/agentir"
	"harnest.dev/harnest/internal/goruntime/contract"
)

const (
	// defaultCallTimeout bounds single-call process_unit invocations when timeoutSeconds is omitted.
	defaultCallTimeout = 30 * time.Second
	// shutdownGrace bounds how long Close waits for stdin-EOF exit before killing a serve worker.
	shutdownGrace = 2 * time.Second
)

// Config configures a polyglot compiled-unit process executor.
type Config struct {
	Tool      agentir.ToolSpec
	BaseDir   string
	Callbacks contract.HarnessCallbacks
	Env       map[string]string
	Timeout   time.Duration
}

// Executor runs a compiled unit program in exec or persistent serve mode over protocol v1 NDJSON.
type Executor struct {
	cfg      Config
	command  []string
	unitName string
	mode     string
	timeout  time.Duration
	seq      atomic.Int64
	mu       sync.Mutex
	worker   *serveWorker
	closed   bool
}

type serveWorker struct {
	cmd     *exec.Cmd
	stdin   io.WriteCloser
	writeMu sync.Mutex
	pendMu  sync.Mutex
	pending map[string]pendingInvoke
	done    chan struct{}
	dead    bool
	fatal   error
	stderr  *bytes.Buffer
	stderrM sync.Mutex
}

type pendingInvoke struct {
	ctx  context.Context
	call contract.ToolCallRequest
	resp chan wireFrame
}

type wireFrame struct {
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

// NewExecutor validates tool runtime settings and prepares a polyglot process_unit executor.
func NewExecutor(cfg Config) (*Executor, error) {
	resolved, err := ResolveCommand(cfg.Tool.Runtime.Command, cfg.BaseDir)
	if err != nil {
		return nil, fmt.Errorf("process_unit %q: %w", cfg.Tool.Name, err)
	}
	unitName := cfg.Tool.Name
	// Prefer explicit runtime.symbol when unit name inside the binary differs from IR tool name.
	if cfg.Tool.Runtime.Symbol != nil && strings.TrimSpace(*cfg.Tool.Runtime.Symbol) != "" {
		unitName = strings.TrimSpace(*cfg.Tool.Runtime.Symbol)
	}
	mode := "exec"
	if cfg.Tool.Runtime.Entrypoint != nil && strings.EqualFold(strings.TrimSpace(*cfg.Tool.Runtime.Entrypoint), "serve") {
		mode = "serve"
	}
	return &Executor{
		cfg:      cfg,
		command:  resolved,
		unitName: unitName,
		mode:     mode,
		timeout:  resolveTimeout(cfg.Timeout, cfg.Tool.Options),
	}, nil
}

// resolveTimeout picks explicit config timeout, ToolOptionsSpec.TimeoutSeconds, or defaultCallTimeout.
func resolveTimeout(explicit time.Duration, opts *agentir.ToolOptionsSpec) time.Duration {
	if explicit > 0 {
		return explicit
	}
	if opts != nil && opts.TimeoutSeconds != nil && *opts.TimeoutSeconds > 0 {
		return time.Duration(*opts.TimeoutSeconds) * time.Second
	}
	return defaultCallTimeout
}

// Execute dispatches one ToolCallRequest to the compiled unit in exec or serve mode.
func (e *Executor) Execute(ctx context.Context, call contract.ToolCallRequest) (contract.ToolCallResult, error) {
	if e == nil {
		return contract.ToolCallResult{}, fmt.Errorf("procunit executor is nil")
	}
	callCtx, cancel := withBoundedDeadline(ctx, e.timeout)
	defer cancel()
	// Dispatch per-call exec mode or persistent serve worker supervision.
	if e.mode == "serve" {
		return e.executeServe(callCtx, call)
	}
	return e.executeExec(callCtx, call)
}

// Close shuts down any running persistent serve worker cleanly.
func (e *Executor) Close() error {
	if e == nil {
		return nil
	}
	e.mu.Lock()
	e.closed = true
	w := e.worker
	e.worker = nil
	e.mu.Unlock()
	if w != nil {
		w.shutdown()
	}
	return nil
}

// withBoundedDeadline attaches timeout unless parent ctx already carries an earlier deadline.
func withBoundedDeadline(ctx context.Context, timeout time.Duration) (context.Context, context.CancelFunc) {
	if dl, ok := ctx.Deadline(); ok && time.Until(dl) <= timeout {
		return ctx, func() {}
	}
	return context.WithTimeout(ctx, timeout)
}

// executeExec spawns a dedicated unit process for one invocation and answers reverse callbacks until done.
func (e *Executor) executeExec(ctx context.Context, call contract.ToolCallRequest) (contract.ToolCallResult, error) {
	w, err := e.spawnWorker("exec")
	if err != nil {
		return contract.ToolCallResult{}, err
	}
	defer w.shutdown()
	return e.invokeOnWorker(ctx, w, call, true)
}

// executeServe dispatches one call over the persistent serve worker, recycling on timeout or failure.
func (e *Executor) executeServe(ctx context.Context, call contract.ToolCallRequest) (contract.ToolCallResult, error) {
	w, err := e.ensureServeWorker()
	if err != nil {
		return contract.ToolCallResult{}, err
	}
	res, err := e.invokeOnWorker(ctx, w, call, false)
	if err != nil && (errors.Is(err, context.DeadlineExceeded) || errors.Is(err, context.Canceled)) {
		e.recycleWorker(w)
	}
	return res, err
}

// ensureServeWorker returns the active serve worker or spawns a fresh one when closed/dead.
func (e *Executor) ensureServeWorker() (*serveWorker, error) {
	e.mu.Lock()
	defer e.mu.Unlock()
	if e.closed {
		return nil, fmt.Errorf("procunit executor closed")
	}
	if e.worker != nil && !e.worker.isDead() {
		return e.worker, nil
	}
	w, err := e.spawnWorker("serve")
	if err != nil {
		return nil, err
	}
	e.worker = w
	return w, nil
}

// recycleWorker detaches and force-kills a stuck serve worker so subsequent calls start cleanly.
func (e *Executor) recycleWorker(target *serveWorker) {
	e.mu.Lock()
	if e.worker == target {
		e.worker = nil
	}
	e.mu.Unlock()
	target.forceKill()
}

// spawnWorker starts the compiled unit subprocess and its stdout NDJSON reader goroutine.
func (e *Executor) spawnWorker(mode string) (*serveWorker, error) {
	cmd := exec.Command(e.command[0], e.command[1:]...)
	if e.cfg.BaseDir != "" {
		cmd.Dir = e.cfg.BaseDir
	}
	cmd.Env = buildUnitEnv(mode, e.cfg.Env)
	stdin, err := cmd.StdinPipe()
	if err != nil {
		return nil, fmt.Errorf("procunit stdin pipe: %w", err)
	}
	stdout, err := cmd.StdoutPipe()
	if err != nil {
		_ = stdin.Close()
		return nil, fmt.Errorf("procunit stdout pipe: %w", err)
	}
	stderrBuf := &bytes.Buffer{}
	w := &serveWorker{
		cmd:     cmd,
		stdin:   stdin,
		pending: make(map[string]pendingInvoke),
		done:    make(chan struct{}),
		stderr:  stderrBuf,
	}
	cmd.Stderr = &lockedBuffer{mu: &w.stderrM, buf: stderrBuf}
	if err := cmd.Start(); err != nil {
		_ = stdin.Close()
		_ = stdout.Close()
		return nil, fmt.Errorf("start process_unit %q: %w", e.cfg.Tool.Name, err)
	}
	go e.readWorkerLoop(w, stdout)
	return w, nil
}

// invokeOnWorker sends an invoke frame on w and waits for a terminal response or context cancellation.
func (e *Executor) invokeOnWorker(ctx context.Context, w *serveWorker, call contract.ToolCallRequest, closeAfterWrite bool) (contract.ToolCallResult, error) {
	reqID := "req-" + strconv.FormatInt(e.seq.Add(1), 10)
	respCh := make(chan wireFrame, 1)
	if !w.registerPending(reqID, ctx, call, respCh) {
		return contract.ToolCallResult{}, fmt.Errorf("process_unit %q worker exited before dispatch", e.cfg.Tool.Name)
	}
	payload, err := e.encodeInvoke(reqID, ctx, call)
	if err != nil {
		w.removePending(reqID)
		return contract.ToolCallResult{}, err
	}
	if err := w.writeLine(payload); err != nil {
		w.removePending(reqID)
		return contract.ToolCallResult{}, fmt.Errorf("write invoke to %q: %w", e.cfg.Tool.Name, err)
	}
	// Keep stdin open during exec calls so reverse callbacks can send replies; close only after response.
	_ = closeAfterWrite
	return e.awaitInvoke(ctx, w, reqID, respCh)
}

// encodeInvoke serializes a protocol v1 invoke envelope including invocation context and remaining deadline.
func (e *Executor) encodeInvoke(reqID string, ctx context.Context, call contract.ToolCallRequest) ([]byte, error) {
	deadlineMs := int64(e.timeout / time.Millisecond)
	if dl, ok := ctx.Deadline(); ok {
		rem := time.Until(dl).Milliseconds()
		if rem > 0 {
			deadlineMs = rem
		}
	}
	input := call.Input
	if input == nil {
		input = map[string]any{}
	}
	var principal any
	// Encode principal as a string or JSON null per unit protocol v1.
	if uid := strings.TrimSpace(call.Principal.UserID); uid != "" {
		principal = uid
	}
	frame := map[string]any{
		"v":     1,
		"id":    reqID,
		"op":    "invoke",
		"unit":  e.unitName,
		"input": input,
		"ctx": map[string]any{
			"invocation_id": call.InvocationID,
			"call_id":       call.CallID,
			"principal":     principal,
			"deadline_ms":   deadlineMs,
		},
	}
	return json.Marshal(frame)
}

// awaitInvoke waits for the worker's response frame, worker death, or context cancellation.
func (e *Executor) awaitInvoke(ctx context.Context, w *serveWorker, reqID string, respCh <-chan wireFrame) (contract.ToolCallResult, error) {
	select {
	case frame, ok := <-respCh:
		if !ok {
			return contract.ToolCallResult{}, e.workerDeathError(w)
		}
		return interpretWireFrame(e.cfg.Tool.Name, frame)
	case <-w.done:
		w.removePending(reqID)
		return contract.ToolCallResult{}, e.workerDeathError(w)
	case <-ctx.Done():
		w.removePending(reqID)
		return contract.ToolCallResult{}, ctx.Err()
	}
}

// workerDeathError builds a diagnostic error including captured stderr tail when a worker dies.
func (e *Executor) workerDeathError(w *serveWorker) error {
	w.pendMu.Lock()
	fatal := w.fatal
	w.pendMu.Unlock()
	w.stderrM.Lock()
	errText := strings.TrimSpace(w.stderr.String())
	w.stderrM.Unlock()
	if fatal != nil {
		return fmt.Errorf("process_unit %q protocol error: %w", e.cfg.Tool.Name, fatal)
	}
	if errText != "" {
		return fmt.Errorf("process_unit %q exited unexpectedly: %s", e.cfg.Tool.Name, errText)
	}
	return fmt.Errorf("process_unit %q exited unexpectedly", e.cfg.Tool.Name)
}

// interpretWireFrame converts a decoded protocol v1 terminal envelope into contract.ToolCallResult.
func interpretWireFrame(name string, frame wireFrame) (contract.ToolCallResult, error) {
	if frame.Failed != nil {
		return contract.ToolCallResult{IsErr: true, Error: frame.Failed.Message}, nil
	}
	if frame.Suspend != nil {
		return contract.ToolCallResult{IsErr: true, Error: fmt.Sprintf("unit %q suspended: %s", name, frame.Suspend.Message)}, nil
	}
	if !frame.HasDone {
		return contract.ToolCallResult{}, fmt.Errorf("process_unit %q returned empty protocol frame", name)
	}
	var out any
	if err := json.Unmarshal(frame.Done, &out); err != nil {
		return contract.ToolCallResult{}, fmt.Errorf("decode done output from %q: %w", name, err)
	}
	return contract.ToolCallResult{Output: out}, nil
}

// readWorkerLoop reads stdout frames until EOF, routing reverse calls and terminal replies before calling cmd.Wait.
func (e *Executor) readWorkerLoop(w *serveWorker, stdout io.ReadCloser) {
	defer func() {
		_ = stdout.Close()
		_ = w.cmd.Wait()
		w.markDead(nil)
	}()
	reader := bufio.NewReaderSize(stdout, 64<<10)
	for {
		line, err := readBoundedLine(reader, maxProtocolLineBytes)
		if err != nil {
			if !errors.Is(err, io.EOF) {
				w.markDead(err)
			}
			return
		}
		if len(bytes.TrimSpace(line)) == 0 {
			continue
		}
		frame, decErr := decodeWireFrame(line)
		if decErr != nil {
			w.markDead(decErr)
			w.forceKill()
			return
		}
		if frame.Call != nil {
			go e.handleReverseCall(w, frame)
			continue
		}
		w.deliverResponse(frame)
	}
}

// decodeWireFrame parses one NDJSON line and records whether a done payload was explicitly present.
func decodeWireFrame(line []byte) (wireFrame, error) {
	var rawMap map[string]json.RawMessage
	if err := json.Unmarshal(line, &rawMap); err != nil {
		return wireFrame{}, fmt.Errorf("invalid unit JSON: %w", err)
	}
	var frame wireFrame
	if err := json.Unmarshal(line, &frame); err != nil {
		return wireFrame{}, err
	}
	if frame.V != 1 {
		return wireFrame{}, fmt.Errorf("unsupported unit protocol version %d", frame.V)
	}
	if _, ok := rawMap["done"]; ok {
		frame.HasDone = true
	}
	if !frame.HasDone && frame.Failed == nil && frame.Suspend == nil && frame.Call == nil {
		return wireFrame{}, fmt.Errorf("unit frame missing done, suspend, failed, or call")
	}
	return frame, nil
}

// handleReverseCall executes a unit's reverse tool.call or storage.call against HarnessCallbacks and replies.
func (e *Executor) handleReverseCall(w *serveWorker, frame wireFrame) {
	entry, ok := w.lookupPending(frame.ID)
	if !ok {
		e.sendCallError(w, frame.ID, frame.Call.Seq, "cancelled", "invocation is no longer active")
		return
	}
	if e.cfg.Callbacks == nil {
		e.sendCallError(w, frame.ID, frame.Call.Seq, "unavailable", "host callbacks are not configured")
		return
	}
	out, kind, msg := e.dispatchReverseOp(entry.ctx, entry.call, frame.Call.Op, frame.Call.Args)
	if kind != "" {
		e.sendCallError(w, frame.ID, frame.Call.Seq, kind, msg)
		return
	}
	// Encode the protocol v1 reply envelope with seq and ok inside the reply object.
	reply, _ := json.Marshal(map[string]any{
		"v": 1, "id": frame.ID,
		"reply": map[string]any{"seq": frame.Call.Seq, "ok": out},
	})
	_ = w.writeLine(reply)
}

// dispatchReverseOp handles tool.call and storage.call while enforcing active session isolation.
func (e *Executor) dispatchReverseOp(ctx context.Context, active contract.ToolCallRequest, op string, args map[string]any) (any, string, string) {
	switch op {
	case "tool.call":
		name, _ := args["name"].(string)
		input, _ := args["input"].(map[string]any)
		res, err := e.cfg.Callbacks.CallTool(ctx, contract.ToolCallRequest{
			InvocationID: active.InvocationID,
			CallID:       active.CallID,
			SessionID:    active.SessionID,
			Name:         name,
			Input:        input,
			Principal:    active.Principal,
		})
		if err != nil {
			return nil, "error", err.Error()
		}
		if res.IsErr {
			return nil, "error", res.Error
		}
		return res.Output, "", ""
	case "storage.call":
		return e.dispatchStorageCall(ctx, active.SessionID, args)
	default:
		return nil, "unavailable", fmt.Sprintf("unsupported host op %q", op)
	}
}

// dispatchStorageCall enforces session containment on state/journal storage callbacks.
func (e *Executor) dispatchStorageCall(ctx context.Context, activeSession string, args map[string]any) (any, string, string) {
	reqSess, _ := args["session_id"].(string)
	if activeSession != "" && reqSess != "" && reqSess != activeSession {
		return nil, "denied", "cross-session storage access denied"
	}
	sessID := activeSession
	if sessID == "" {
		sessID = reqSess
	}
	action, _ := args["action"].(string)
	if action == "get_state" || action == "state.get" {
		st, err := e.cfg.Callbacks.GetState(ctx, sessID)
		if err != nil {
			return nil, "error", err.Error()
		}
		return st, "", ""
	}
	return nil, "unavailable", fmt.Sprintf("unsupported storage action %q", action)
}

// sendCallError writes a structured protocol v1 error reply back to the unit.
func (e *Executor) sendCallError(w *serveWorker, id string, seq int64, kind, msg string) {
	raw, _ := json.Marshal(map[string]any{
		"v": 1, "id": id,
		"reply": map[string]any{"seq": seq, "error": map[string]any{"kind": kind, "message": msg}},
	})
	_ = w.writeLine(raw)
}

func (w *serveWorker) registerPending(id string, ctx context.Context, call contract.ToolCallRequest, ch chan wireFrame) bool {
	w.pendMu.Lock()
	defer w.pendMu.Unlock()
	if w.dead {
		return false
	}
	w.pending[id] = pendingInvoke{ctx: ctx, call: call, resp: ch}
	return true
}

func (w *serveWorker) removePending(id string) {
	w.pendMu.Lock()
	delete(w.pending, id)
	w.pendMu.Unlock()
}

func (w *serveWorker) lookupPending(id string) (pendingInvoke, bool) {
	w.pendMu.Lock()
	defer w.pendMu.Unlock()
	p, ok := w.pending[id]
	return p, ok
}

func (w *serveWorker) deliverResponse(frame wireFrame) {
	// Fail waiting calls if the worker reports an uncorrelatable protocol-level failure with an empty ID.
	if frame.ID == "" && frame.Failed != nil {
		w.markDead(fmt.Errorf("worker protocol failure: %s", frame.Failed.Message))
		return
	}
	w.pendMu.Lock()
	p, ok := w.pending[frame.ID]
	if ok {
		delete(w.pending, frame.ID)
	}
	w.pendMu.Unlock()
	if ok {
		p.resp <- frame
	}
}

func (w *serveWorker) writeLine(payload []byte) error {
	w.writeMu.Lock()
	defer w.writeMu.Unlock()
	_, err := w.stdin.Write(append(payload, '\n'))
	return err
}

func (w *serveWorker) closeStdin() {
	w.writeMu.Lock()
	_ = w.stdin.Close()
	w.writeMu.Unlock()
}

func (w *serveWorker) isDead() bool {
	w.pendMu.Lock()
	defer w.pendMu.Unlock()
	return w.dead
}

func (w *serveWorker) markDead(fatal error) {
	w.pendMu.Lock()
	if w.dead {
		w.pendMu.Unlock()
		return
	}
	w.dead = true
	if fatal != nil && w.fatal == nil {
		w.fatal = fatal
	}
	for id, p := range w.pending {
		close(p.resp)
		delete(w.pending, id)
	}
	close(w.done)
	w.pendMu.Unlock()
}

func (w *serveWorker) shutdown() {
	w.closeStdin()
	select {
	case <-w.done:
	case <-time.After(shutdownGrace):
		w.forceKill()
	}
}

func (w *serveWorker) forceKill() {
	w.closeStdin()
	if w.cmd != nil && w.cmd.Process != nil {
		_ = w.cmd.Process.Kill()
	}
	<-w.done
}

type lockedBuffer struct {
	mu  *sync.Mutex
	buf *bytes.Buffer
}

// Write appends stderr bytes under mu so worker diagnostics never race.
func (l *lockedBuffer) Write(p []byte) (int, error) {
	l.mu.Lock()
	defer l.mu.Unlock()
	return l.buf.Write(p)
}
