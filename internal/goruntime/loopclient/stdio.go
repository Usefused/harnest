// Package loopclient implements the stdio NDJSON transport for LoopProtocol v1.1 external loops.
package loopclient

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
	"sync"
	"sync/atomic"
	"time"

	"harnest.dev/harnest/internal/goruntime/contract"
)

const (
	// maxFrameBytes bounds a single NDJSON line to 4 MiB to match protocol limits.
	maxFrameBytes = 4 * 1024 * 1024
	// shutdownGrace bounds how long Close waits for graceful shutdown before force-killing.
	shutdownGrace = 2 * time.Second
	// cancelGrace bounds how long an active run waits for a cancel terminal frame after ctx cancellation.
	cancelGrace = 500 * time.Millisecond
)

// inFlight tracks one pending control or streaming request correlated by envelope id.
type inFlight struct {
	ctx    context.Context
	meta   runMeta
	mu     sync.Mutex
	queue  []Envelope
	closed bool
	ready  chan struct{}
}

// newInFlight allocates an in-flight entry with a non-blocking notification channel.
func newInFlight(ctx context.Context, meta runMeta) *inFlight {
	return &inFlight{
		ctx:   ctx,
		meta:  meta,
		ready: make(chan struct{}, 1),
	}
}

// push appends env to the unbounded per-request queue and wakes the consumer without blocking.
func (f *inFlight) push(env Envelope) {
	f.mu.Lock()
	if f.closed {
		f.mu.Unlock()
		return
	}
	f.queue = append(f.queue, env)
	f.mu.Unlock()
	f.signal()
}

// pop removes the oldest queued envelope and re-signals ready when more items remain.
func (f *inFlight) pop() (Envelope, bool) {
	f.mu.Lock()
	defer f.mu.Unlock()
	if len(f.queue) == 0 {
		return Envelope{}, false
	}
	env := f.queue[0]
	f.queue[0] = Envelope{}
	f.queue = f.queue[1:]
	if len(f.queue) == 0 {
		f.queue = nil
	} else {
		f.signal()
	}
	return env, true
}

// close marks the queue closed so future inbound frames are discarded immediately.
func (f *inFlight) close() {
	f.mu.Lock()
	f.closed = true
	f.queue = nil
	f.mu.Unlock()
	f.signal()
}

// signal sends a non-blocking wakeup notification on the buffered ready channel.
func (f *inFlight) signal() {
	select {
	case f.ready <- struct{}{}:
	default:
	}
}

// StdioClient communicates with a LoopProtocol v1.1 subprocess over stdin/stdout NDJSON.
type StdioClient struct {
	callbacks contract.HarnessCallbacks
	writer    io.WriteCloser
	reader    io.ReadCloser
	cmd       *exec.Cmd
	stderrBuf *boundedBuffer

	writeMu   sync.Mutex
	mu        sync.Mutex
	pending   map[string]*inFlight
	closed    bool
	readErr   error
	closedCh  chan struct{}
	readDone  chan struct{}
	closeOnce sync.Once
	nextID    atomic.Int64
	info      *InitializedInfo
}

// boundedBuffer retains up to max bytes of subprocess stderr for diagnostics without unbounded growth.
type boundedBuffer struct {
	mu  sync.Mutex
	buf bytes.Buffer
	max int
}

// Write appends p up to the buffer cap so noisy sidecars cannot exhaust memory.
func (b *boundedBuffer) Write(p []byte) (int, error) {
	b.mu.Lock()
	defer b.mu.Unlock()
	remaining := b.max - b.buf.Len()
	if remaining <= 0 {
		return len(p), nil
	}
	if len(p) > remaining {
		b.buf.Write(p[:remaining])
		return len(p), nil
	}
	b.buf.Write(p)
	return len(p), nil
}

// String returns the captured stderr text safely.
func (b *boundedBuffer) String() string {
	b.mu.Lock()
	defer b.mu.Unlock()
	return b.buf.String()
}

// NewStdioClient spawns a co-located LoopProtocol v1.1 sidecar process and attaches an NDJSON multiplexer.
func NewStdioClient(ctx context.Context, command []string, env map[string]string, cwd string, callbacks contract.HarnessCallbacks) (*StdioClient, error) {
	// Require a non-empty command vector before attempting process execution.
	if len(command) == 0 {
		return nil, fmt.Errorf("stdio transport requires a non-empty command")
	}
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	cmd := exec.Command(command[0], command[1:]...)
	cmd.Env = mergeProcessEnv(env)
	// Honor explicit working directory overrides so user venvs and relative modules resolve naturally.
	if cwd != "" {
		cmd.Dir = cwd
	}
	stdin, err := cmd.StdinPipe()
	if err != nil {
		return nil, fmt.Errorf("create stdin pipe: %w", err)
	}
	stdout, err := cmd.StdoutPipe()
	if err != nil {
		return nil, fmt.Errorf("create stdout pipe: %w", err)
	}
	stderr := &boundedBuffer{max: 1024 * 1024}
	cmd.Stderr = stderr
	// Start without a shell to preserve argument boundaries cleanly.
	if err := cmd.Start(); err != nil {
		return nil, fmt.Errorf("start loop process %q: %w", command[0], err)
	}
	client := newStreamClient(stdout, stdin, callbacks)
	client.cmd = cmd
	client.stderrBuf = stderr
	return client, nil
}

// newStreamClient starts a background NDJSON reader over a read/write stream pair.
func newStreamClient(r io.ReadCloser, w io.WriteCloser, callbacks contract.HarnessCallbacks) *StdioClient {
	c := &StdioClient{
		callbacks: callbacks,
		writer:    w,
		reader:    r,
		pending:   make(map[string]*inFlight),
		closedCh:  make(chan struct{}),
		readDone:  make(chan struct{}),
	}
	go c.readLoop()
	return c
}

// mergeProcessEnv layers explicit transport env overrides on top of the current process environment.
func mergeProcessEnv(overrides map[string]string) []string {
	if len(overrides) == 0 {
		return nil
	}
	base := os.Environ()
	out := make([]string, 0, len(base)+len(overrides))
	out = append(out, base...)
	for k, v := range overrides {
		out = append(out, k+"="+v)
	}
	return out
}

// Initialize performs the LoopProtocol v1.1 initialize handshake and caches the returned descriptor.
func (c *StdioClient) Initialize(ctx context.Context) (*InitializedInfo, error) {
	reqID := c.allocID("init")
	env := Envelope{
		V:       ProtocolVersion,
		ID:      reqID,
		Op:      "initialize",
		Harness: &HarnessInfo{Version: DefaultHarnessVersion, Capabilities: defaultHarnessCapabilities()},
	}
	resp, err := c.callControl(ctx, reqID, env)
	if err != nil {
		return nil, err
	}
	if resp.Failed != nil {
		return nil, fmt.Errorf("initialize failed (%s): %s", resp.Failed.Code, resp.Failed.Message)
	}
	if resp.Initialized == nil {
		return nil, fmt.Errorf("initialize response missing initialized payload")
	}
	c.mu.Lock()
	c.info = resp.Initialized
	c.mu.Unlock()
	return resp.Initialized, nil
}

// Info returns the cached InitializedInfo from initialize, if completed.
func (c *StdioClient) Info() *InitializedInfo {
	c.mu.Lock()
	defer c.mu.Unlock()
	return c.info
}

// GovernanceHooks returns the inner governance hook phases advertised during initialize.
func (c *StdioClient) GovernanceHooks() []string {
	info := c.Info()
	if info == nil {
		return nil
	}
	return append([]string(nil), info.Capabilities.GovernanceHooks...)
}

// Health verifies that the external loop sidecar is responsive.
func (c *StdioClient) Health(ctx context.Context) error {
	reqID := c.allocID("health")
	resp, err := c.callControl(ctx, reqID, Envelope{V: ProtocolVersion, ID: reqID, Op: "health"})
	if err != nil {
		return err
	}
	if resp.Failed != nil {
		return fmt.Errorf("health check failed: %s", resp.Failed.Message)
	}
	if resp.OK == nil || !*resp.OK {
		return fmt.Errorf("health check returned not ok")
	}
	return nil
}

// Cancel sends a cancel control frame for the given active run_id.
func (c *StdioClient) Cancel(ctx context.Context, runID string) error {
	reqID := c.allocID("cancel")
	resp, err := c.callControl(ctx, reqID, Envelope{V: ProtocolVersion, ID: reqID, Op: "cancel", RunID: runID})
	if err != nil {
		return err
	}
	if resp.Failed != nil {
		return fmt.Errorf("cancel failed: %s", resp.Failed.Message)
	}
	if resp.OK == nil || !*resp.OK {
		return fmt.Errorf("cancel was not acknowledged")
	}
	return nil
}

// Run executes a new external-loop turn and streams events until done, suspend, or failed.
func (c *StdioClient) Run(ctx context.Context, req contract.RunRequest, emit contract.EmitFunc) (contract.RunResult, error) {
	reqID := c.allocID("run")
	env := buildRunEnvelope(reqID, req)
	meta := runMeta{RunID: defaultRunID(req.RunID, reqID), SessionID: req.SessionID, Principal: req.Principal}
	return c.executeTurn(ctx, reqID, meta, env, emit)
}

// Resume continues a suspended external-loop turn and streams events until done, suspend, or failed.
func (c *StdioClient) Resume(ctx context.Context, req contract.ResumeRequest, emit contract.EmitFunc) (contract.RunResult, error) {
	reqID := c.allocID("resume")
	env := buildResumeEnvelope(reqID, req)
	meta := runMeta{RunID: defaultRunID(req.RunID, reqID), SessionID: req.SessionID, Principal: req.Principal}
	return c.executeTurn(ctx, reqID, meta, env, emit)
}

// Close sends shutdown when possible, closes pipes, and reaps any child process.
func (c *StdioClient) Close() error {
	var closeErr error
	c.closeOnce.Do(func() {
		closeErr = c.shutdownAndClose()
	})
	return closeErr
}

// shutdownAndClose coordinates graceful shutdown before forcing transport teardown.
func (c *StdioClient) shutdownAndClose() error {
	if !c.isClosed() {
		ctx, cancel := context.WithTimeout(context.Background(), shutdownGrace)
		reqID := c.allocID("stop")
		_, _ = c.callControl(ctx, reqID, Envelope{V: ProtocolVersion, ID: reqID, Op: "shutdown"})
		cancel()
	}
	c.markClosed(nil)
	var errs []error
	if c.writer != nil {
		if err := c.writer.Close(); err != nil && !errors.Is(err, os.ErrClosed) {
			errs = append(errs, err)
		}
	}
	// Drain readLoop before calling cmd.Wait() to avoid StdoutPipe races.
	if err := c.waitReaderAndProcess(); err != nil {
		errs = append(errs, err)
	}
	return errors.Join(errs...)
}

// waitReaderAndProcess waits for readLoop exit and force-kills unresponsive child processes.
func (c *StdioClient) waitReaderAndProcess() error {
	if c.cmd == nil {
		if c.reader != nil {
			_ = c.reader.Close()
		}
		<-c.readDone
		return nil
	}
	timer := time.NewTimer(shutdownGrace)
	defer timer.Stop()
	select {
	case <-c.readDone:
	case <-timer.C:
		if c.cmd.Process != nil {
			_ = c.cmd.Process.Kill()
		}
		if c.reader != nil {
			_ = c.reader.Close()
		}
		<-c.readDone
	}
	err := c.cmd.Wait()
	// Treat expected EOF/terminated exit statuses during intentional Close as clean.
	if err != nil {
		var exitErr *exec.ExitError
		if errors.As(err, &exitErr) && exitErr.ExitCode() == -1 {
			return nil
		}
	}
	return err
}

// callControl sends a non-streaming control envelope and waits for its correlated response frame.
func (c *StdioClient) callControl(ctx context.Context, reqID string, env Envelope) (Envelope, error) {
	entry, err := c.registerPending(ctx, reqID, runMeta{})
	if err != nil {
		return Envelope{}, err
	}
	defer c.unregisterPending(reqID, entry)
	if err := c.sendEnvelope(env); err != nil {
		return Envelope{}, err
	}
	for {
		if resp, ok := entry.pop(); ok {
			return resp, nil
		}
		select {
		case <-entry.ready:
		case <-c.closedCh:
			return Envelope{}, c.closedError()
		case <-ctx.Done():
			return Envelope{}, ctx.Err()
		}
	}
}

// executeTurn sends a run or resume request, processes streamed events, and handles cancellation.
func (c *StdioClient) executeTurn(ctx context.Context, reqID string, meta runMeta, env Envelope, emit contract.EmitFunc) (contract.RunResult, error) {
	entry, err := c.registerPending(ctx, reqID, meta)
	if err != nil {
		return contract.RunResult{Status: contract.StatusFailed}, err
	}
	defer c.unregisterPending(reqID, entry)
	if err := c.sendEnvelope(env); err != nil {
		return contract.RunResult{Status: contract.StatusFailed}, err
	}
	return c.consumeTurnFrames(ctx, meta, entry, emit)
}

// consumeTurnFrames drains events for an active run until a terminal frame, transport close, or cancellation.
func (c *StdioClient) consumeTurnFrames(ctx context.Context, meta runMeta, entry *inFlight, emit contract.EmitFunc) (contract.RunResult, error) {
	stateDelta := make(map[string]any)
	ctxDone := ctx.Done()
	var graceCh <-chan time.Time
	var cancelTimer *time.Timer
	defer func() {
		if cancelTimer != nil {
			cancelTimer.Stop()
		}
	}()
	for {
		if frame, ok := entry.pop(); ok {
			if res, done, err := handleTurnFrame(ctx, frame, stateDelta, emit); err != nil {
				return res, err
			} else if done {
				return res, nil
			}
			continue
		}
		select {
		case <-entry.ready:
		case <-c.closedCh:
			return contract.RunResult{Status: contract.StatusFailed, StateDelta: cloneStateDelta(stateDelta, nil)}, c.closedError()
		case <-ctxDone:
			ctxDone = nil
			c.triggerAsyncCancel(meta.RunID)
			cancelTimer = time.NewTimer(cancelGrace)
			graceCh = cancelTimer.C
		case <-graceCh:
			return contract.RunResult{
				Status:       contract.StatusFailed,
				StateDelta:   cloneStateDelta(stateDelta, nil),
				ErrorCode:    "cancelled",
				ErrorMessage: ctx.Err().Error(),
			}, ctx.Err()
		}
	}
}

// triggerAsyncCancel sends a best-effort cancel request for runID on a background goroutine.
func (c *StdioClient) triggerAsyncCancel(runID string) {
	if runID == "" {
		return
	}
	go func() {
		cctx, ccancel := context.WithTimeout(context.Background(), cancelGrace)
		defer ccancel()
		_ = c.Cancel(cctx, runID)
	}()
}

// handleTurnFrame processes one non-callback envelope belonging to an active run or resume turn.
func handleTurnFrame(ctx context.Context, frame Envelope, stateDelta map[string]any, emit contract.EmitFunc) (contract.RunResult, bool, error) {
	if frame.Event != nil && ctx.Err() == nil {
		emitStreamEvent(frame.Event, stateDelta, emit)
	}
	res, terminal := resultFromEnvelope(frame, stateDelta)
	if !terminal {
		return contract.RunResult{}, false, nil
	}
	return res, true, nil
}

// readLoop reads NDJSON envelopes from stdout and routes them to waiting requests or callback workers.
func (c *StdioClient) readLoop() {
	defer close(c.readDone)
	scanner := bufio.NewScanner(c.reader)
	scanner.Buffer(make([]byte, 64*1024), maxFrameBytes)
	for scanner.Scan() {
		line := bytes.TrimSpace(scanner.Bytes())
		if len(line) == 0 {
			continue
		}
		var env Envelope
		if err := json.Unmarshal(line, &env); err != nil {
			c.markClosed(fmt.Errorf("decode LoopProtocol frame: %w", err))
			return
		}
		c.routeEnvelope(env)
	}
	if err := scanner.Err(); err != nil {
		c.markClosed(fmt.Errorf("read LoopProtocol stream: %w", err))
		return
	}
	c.markClosed(io.EOF)
}

// routeEnvelope dispatches an inbound frame either to a reverse-callback worker or the correlated request queue.
func (c *StdioClient) routeEnvelope(env Envelope) {
	c.mu.Lock()
	entry := c.pending[env.ID]
	c.mu.Unlock()
	if entry == nil {
		return
	}
	// Run reverse callbacks concurrently so parallel calls never deadlock readLoop.
	if env.Call != nil {
		go c.handleCallback(entry.ctx, entry.meta, env)
		return
	}
	entry.push(env)
}

// handleCallback invokes the configured callbacks and writes the correlated reply frame.
func (c *StdioClient) handleCallback(ctx context.Context, meta runMeta, env Envelope) {
	reply := dispatchCallback(ctx, c.callbacks, meta, env.Call)
	_ = c.sendEnvelope(Envelope{V: ProtocolVersion, ID: env.ID, Seq: env.Seq, Reply: &reply})
}

// sendEnvelope serializes one Envelope as a single newline-delimited JSON line.
func (c *StdioClient) sendEnvelope(env Envelope) error {
	payload, err := json.Marshal(env)
	if err != nil {
		return fmt.Errorf("encode LoopProtocol frame: %w", err)
	}
	payload = append(payload, '\n')
	c.writeMu.Lock()
	defer c.writeMu.Unlock()
	if c.isClosed() {
		return c.closedError()
	}
	_, err = c.writer.Write(payload)
	return err
}

// registerPending records a new in-flight request id unless the client has already closed.
func (c *StdioClient) registerPending(ctx context.Context, reqID string, meta runMeta) (*inFlight, error) {
	c.mu.Lock()
	defer c.mu.Unlock()
	if c.closed {
		return nil, c.closedErrorLocked()
	}
	entry := newInFlight(ctx, meta)
	c.pending[reqID] = entry
	return entry, nil
}

// unregisterPending removes an in-flight entry and closes its queue so late frames are dropped.
func (c *StdioClient) unregisterPending(reqID string, entry *inFlight) {
	entry.close()
	c.mu.Lock()
	if c.pending[reqID] == entry {
		delete(c.pending, reqID)
	}
	c.mu.Unlock()
}

// markClosed records transport closure, closes closedCh once, and wakes pending callers.
func (c *StdioClient) markClosed(err error) {
	c.mu.Lock()
	if !c.closed {
		c.closed = true
		c.readErr = err
		close(c.closedCh)
	}
	c.mu.Unlock()
}

// isClosed reports whether the transport has closed.
func (c *StdioClient) isClosed() bool {
	c.mu.Lock()
	defer c.mu.Unlock()
	return c.closed
}

// closedError returns a descriptive transport error including any captured sidecar stderr.
func (c *StdioClient) closedError() error {
	c.mu.Lock()
	defer c.mu.Unlock()
	return c.closedErrorLocked()
}

// closedErrorLocked formats the closed transport error while c.mu is held.
func (c *StdioClient) closedErrorLocked() error {
	err := c.readErr
	if err == nil {
		err = io.ErrClosedPipe
	}
	if c.stderrBuf != nil {
		if stderr := c.stderrBuf.String(); stderr != "" {
			return fmt.Errorf("loop transport closed (%w): %s", err, stderr)
		}
	}
	return fmt.Errorf("loop transport closed: %w", err)
}

// allocID generates a unique correlation id per outbound LoopProtocol request.
func (c *StdioClient) allocID(prefix string) string {
	return fmt.Sprintf("%s-%d", prefix, c.nextID.Add(1))
}
