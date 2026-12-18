// Package loopclient implements LoopProtocol v1 client transports for stdio, Unix socket, and HTTP SSE external loops.
package loopclient

import (
	"bufio"
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net"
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
	// shutdownGrace bounds how long Close waits for graceful shutdown before force-closing.
	shutdownGrace = 2 * time.Second
	// cancelGrace bounds how long an active run waits for a cancel terminal frame after ctx cancellation.
	cancelGrace = 500 * time.Millisecond
)

// inFlight tracks one pending control or streaming request correlated by envelope id.
// An unbounded delivery queue prevents readLoop from head-of-line blocking when
// a single slow consumer temporarily falls behind incoming frames.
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
	// Drop frames arriving after the consumer unregistered or finished.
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
	// Return false when empty so callers wait on ready/closedCh/ctx.
	if len(f.queue) == 0 {
		return Envelope{}, false
	}
	env := f.queue[0]
	f.queue[0] = Envelope{}
	f.queue = f.queue[1:]
	// Compact backing array once empty so transient bursts do not retain memory.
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

// StdioClient communicates with a LoopProtocol v1 process or Unix domain socket over NDJSON.
type StdioClient struct {
	callbacks contract.HarnessCallbacks
	writer    io.WriteCloser
	reader    io.ReadCloser
	cmd       *exec.Cmd
	conn      net.Conn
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
	// Truncate writes once the diagnostic buffer cap is reached.
	if remaining <= 0 {
		return len(p), nil
	}
	// Clamp slice length to remaining capacity before copying.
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

// NewStdioClient spawns a co-located LoopProtocol v1 sidecar process and attaches an NDJSON multiplexer.
func NewStdioClient(ctx context.Context, command []string, env map[string]string, callbacks contract.HarnessCallbacks) (*StdioClient, error) {
	// Require a non-empty command vector before attempting process execution.
	if len(command) == 0 {
		return nil, fmt.Errorf("stdio transport requires a non-empty command")
	}
	// Reject already-cancelled caller contexts before spawning a child process.
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	cmd := exec.Command(command[0], command[1:]...)
	cmd.Env = mergeProcessEnv(env)
	stdin, err := cmd.StdinPipe()
	// Abort before starting if stdin pipe creation fails.
	if err != nil {
		return nil, fmt.Errorf("create stdin pipe: %w", err)
	}
	stdout, err := cmd.StdoutPipe()
	// Abort before starting if stdout pipe creation fails.
	if err != nil {
		return nil, fmt.Errorf("create stdout pipe: %w", err)
	}
	stderr := &boundedBuffer{max: 1024 * 1024}
	cmd.Stderr = stderr
	// Start the child process without a shell to preserve argument boundaries.
	if err := cmd.Start(); err != nil {
		return nil, fmt.Errorf("start loop process %q: %w", command[0], err)
	}
	client := newStreamClient(stdout, stdin, callbacks)
	client.cmd = cmd
	client.stderrBuf = stderr
	// Defer cmd.Wait() until readLoop closes readDone in waitProcess to avoid the
	// os/exec StdoutPipe data race and truncated trailing frames.
	return client, nil
}

// NewUnixClient connects to an existing LoopProtocol v1 Unix domain socket and attaches an NDJSON multiplexer.
func NewUnixClient(ctx context.Context, socketPath string, callbacks contract.HarnessCallbacks) (*StdioClient, error) {
	// Require a socket path before dialing.
	if socketPath == "" {
		return nil, fmt.Errorf("unix transport requires a non-empty socketPath")
	}
	var dialer net.Dialer
	conn, err := dialer.DialContext(ctx, "unix", socketPath)
	// Surface socket connection errors directly so callers can diagnose missing listeners.
	if err != nil {
		return nil, fmt.Errorf("dial unix socket %q: %w", socketPath, err)
	}
	client := newStreamClient(conn, conn, callbacks)
	client.conn = conn
	return client, nil
}

// newStreamClient starts a background NDJSON reader over an arbitrary read/write stream pair.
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
	// Inherit host environment directly when no overrides are declared.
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

// Initialize performs the LoopProtocol v1 initialize handshake and caches the returned descriptor.
func (c *StdioClient) Initialize(ctx context.Context) (*InitializedInfo, error) {
	reqID := c.allocID("init")
	env := Envelope{
		V:  ProtocolVersion,
		ID: reqID,
		Op: "initialize",
		Harness: &HarnessInfo{
			Version:      DefaultHarnessVersion,
			Capabilities: defaultHarnessCapabilities(),
		},
	}
	resp, err := c.callControl(ctx, reqID, env)
	// Surface transport or protocol failures during handshake.
	if err != nil {
		return nil, err
	}
	// Reject responses that omit the initialized payload or report failure.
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

// Info returns the cached InitializedInfo from the initialize handshake, if completed.
func (c *StdioClient) Info() *InitializedInfo {
	c.mu.Lock()
	defer c.mu.Unlock()
	return c.info
}

// Health verifies that the external loop sidecar is responsive.
func (c *StdioClient) Health(ctx context.Context) error {
	reqID := c.allocID("health")
	resp, err := c.callControl(ctx, reqID, Envelope{
		V:  ProtocolVersion,
		ID: reqID,
		Op: "health",
	})
	// Surface transport errors before inspecting health response body.
	if err != nil {
		return err
	}
	// Reject explicit failure envelopes or false ok flags.
	if resp.Failed != nil {
		return fmt.Errorf("health check failed: %s", resp.Failed.Message)
	}
	if resp.OK == nil || !*resp.OK {
		return fmt.Errorf("health check returned not ok")
	}
	return nil
}

// Cancel sends a LoopProtocol v1 cancel control frame for the given active run_id.
func (c *StdioClient) Cancel(ctx context.Context, runID string) error {
	reqID := c.allocID("cancel")
	resp, err := c.callControl(ctx, reqID, Envelope{
		V:     ProtocolVersion,
		ID:    reqID,
		Op:    "cancel",
		RunID: runID,
	})
	// Propagate transport or cancellation acknowledgement failures.
	if err != nil {
		return err
	}
	// Treat failed envelopes or missing ok=true as a failed cancel request.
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
	env := buildRunEnvelope(reqID, req, "", "")
	meta := runMeta{RunID: defaultRunID(req.RunID, reqID), SessionID: req.SessionID, Principal: req.Principal}
	return c.executeTurn(ctx, reqID, meta, env, emit)
}

// Resume continues a suspended external-loop turn and streams events until done, suspend, or failed.
func (c *StdioClient) Resume(ctx context.Context, req contract.ResumeRequest, emit contract.EmitFunc) (contract.RunResult, error) {
	reqID := c.allocID("resume")
	env := buildResumeEnvelope(reqID, req, "", "")
	meta := runMeta{RunID: defaultRunID(req.RunID, reqID), SessionID: req.SessionID, Principal: req.Principal}
	return c.executeTurn(ctx, reqID, meta, env, emit)
}

// Close sends shutdown when possible, closes the underlying stream/socket, and reaps any child process.
func (c *StdioClient) Close() error {
	var closeErr error
	c.closeOnce.Do(func() {
		closeErr = c.shutdownAndClose()
	})
	return closeErr
}

// shutdownAndClose coordinates graceful shutdown before forcing transport teardown.
func (c *StdioClient) shutdownAndClose() error {
	// Attempt a polite shutdown handshake only if the stream is still open.
	if !c.isClosed() {
		ctx, cancel := context.WithTimeout(context.Background(), shutdownGrace)
		reqID := c.allocID("stop")
		_, _ = c.callControl(ctx, reqID, Envelope{V: ProtocolVersion, ID: reqID, Op: "shutdown"})
		cancel()
	}
	c.markClosed(nil)
	var errs []error
	c.closeWriter(&errs)
	// Drain readLoop BEFORE calling cmd.Wait() so StdoutPipe never races or truncates frames.
	if err := c.waitReaderAndProcess(); err != nil {
		errs = append(errs, err)
	}
	return errors.Join(errs...)
}

// closeWriter closes only the outbound stream first so child processes observe EOF and flush stdout.
func (c *StdioClient) closeWriter(errs *[]error) {
	// Unix sockets share one net.Conn for read and write, so closing it unblocks readLoop directly.
	if c.conn != nil {
		if err := c.conn.Close(); err != nil && !errors.Is(err, net.ErrClosed) {
			*errs = append(*errs, err)
		}
		return
	}
	// Close stdin pipe before reader so stdio children exit cleanly after emitting final frames.
	if c.writer != nil {
		if err := c.writer.Close(); err != nil && !errors.Is(err, net.ErrClosed) && !errors.Is(err, os.ErrClosed) {
			*errs = append(*errs, err)
		}
	}
}

// waitReaderAndProcess waits for readLoop to finish reading all stdout bytes before reaping cmd.
func (c *StdioClient) waitReaderAndProcess() error {
	// For Unix socket or pipe-backed clients, wait directly for readLoop exit.
	if c.cmd == nil {
		if c.reader != nil && c.conn == nil {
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
		// Force-kill unresponsive sidecars (or children holding stdout open) so readLoop can finish.
		if c.cmd.Process != nil {
			_ = c.cmd.Process.Kill()
		}
		if c.reader != nil {
			_ = c.reader.Close()
		}
		<-c.readDone
	}
	// Reap the subprocess only after readDone is closed to satisfy os/exec StdoutPipe contracts.
	_ = c.cmd.Wait()
	return nil
}

// callControl sends a single-response control request and waits for its correlated reply.
func (c *StdioClient) callControl(ctx context.Context, reqID string, env Envelope) (Envelope, error) {
	entry, err := c.registerPending(ctx, reqID, runMeta{})
	// Fail immediately if the client is already closed.
	if err != nil {
		return Envelope{}, err
	}
	defer c.unregisterPending(reqID, entry)

	// Abort before waiting if writing the request fails.
	if err := c.sendEnvelope(env); err != nil {
		return Envelope{}, err
	}

	for {
		// Drain already-queued response before blocking in select.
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
func (c *StdioClient) executeTurn(
	ctx context.Context,
	reqID string,
	meta runMeta,
	env Envelope,
	emit contract.EmitFunc,
) (contract.RunResult, error) {
	entry, err := c.registerPending(ctx, reqID, meta)
	// Fail fast when the transport is already closed.
	if err != nil {
		return contract.RunResult{Status: contract.StatusFailed}, err
	}
	defer c.unregisterPending(reqID, entry)

	// Abort immediately if sending the initial run/resume frame fails.
	if err := c.sendEnvelope(env); err != nil {
		return contract.RunResult{Status: contract.StatusFailed}, err
	}
	return c.consumeTurnFrames(ctx, meta, entry, emit)
}

// consumeTurnFrames drains events for an active run until a terminal frame, transport close, or cancellation.
func (c *StdioClient) consumeTurnFrames(
	ctx context.Context,
	meta runMeta,
	entry *inFlight,
	emit contract.EmitFunc,
) (contract.RunResult, error) {
	stateDelta := make(map[string]any)
	ctxDone := ctx.Done()
	var graceCh <-chan time.Time
	var cancelTimer *time.Timer
	// Stop any active cancellation grace timer before returning.
	defer func() {
		if cancelTimer != nil {
			cancelTimer.Stop()
		}
	}()

	for {
		// Drain queued frames without blocking so bursts never stall readLoop.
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
			// Disable ctxDone once triggered so select waits on graceCh instead of busy-looping.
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
	// Skip cancel notification when the run did not supply a run_id.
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
	// Forward streaming events only while the caller context remains active.
	if frame.Event != nil && ctx.Err() == nil {
		emitStreamEvent(frame.Event, stateDelta, emit)
	}
	res, terminal := resultFromEnvelope(frame, stateDelta)
	// Continue waiting when the frame is purely an intermediate event.
	if !terminal {
		return contract.RunResult{}, false, nil
	}
	return res, true, nil
}

// readLoop reads NDJSON envelopes from stdout/socket and routes them to waiting requests or callback workers.
func (c *StdioClient) readLoop() {
	defer close(c.readDone)
	scanner := bufio.NewScanner(c.reader)
	scanner.Buffer(make([]byte, 64*1024), maxFrameBytes)
	for scanner.Scan() {
		line := bytes.TrimSpace(scanner.Bytes())
		// Ignore blank keepalive lines between JSON frames.
		if len(line) == 0 {
			continue
		}
		var env Envelope
		// Skip/fail cleanly if a loop emits invalid JSON on the protocol stream.
		if err := json.Unmarshal(line, &env); err != nil {
			c.markClosed(fmt.Errorf("decode LoopProtocol frame: %w", err))
			return
		}
		c.routeEnvelope(env)
	}
	// Preserve scanner error or report clean EOF to any remaining callers.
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
	// Drop frames whose request has already completed or timed out.
	if entry == nil {
		return
	}
	// Run reverse callbacks concurrently so streaming and parallel callbacks never stall readLoop.
	if env.Call != nil {
		go c.handleCallback(entry.ctx, entry.meta, env)
		return
	}
	entry.push(env)
}

// handleCallback invokes the configured HarnessCallbacks and writes the correlated reply frame.
func (c *StdioClient) handleCallback(ctx context.Context, meta runMeta, env Envelope) {
	reply := dispatchCallback(ctx, c.callbacks, meta, env.Call)
	_ = c.sendEnvelope(Envelope{
		V:     ProtocolVersion,
		ID:    env.ID,
		Seq:   env.Seq,
		Reply: &reply,
	})
}

// sendEnvelope serializes one Envelope as a single newline-delimited JSON line.
func (c *StdioClient) sendEnvelope(env Envelope) error {
	payload, err := json.Marshal(env)
	// Fail before locking if the outbound envelope cannot be encoded.
	if err != nil {
		return fmt.Errorf("encode LoopProtocol frame: %w", err)
	}
	payload = append(payload, '\n')
	c.writeMu.Lock()
	defer c.writeMu.Unlock()
	// Reject writes after transport teardown begins.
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
	// Prevent registering requests that can never receive a response.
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
	// Only remove the entry if it is still the registered instance for reqID.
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
	// Default to io.ErrClosedPipe when closed locally before a read error occurred.
	if err == nil {
		err = io.ErrClosedPipe
	}
	// Include bounded subprocess stderr when available to aid debugging sidecar crashes.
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
