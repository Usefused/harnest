// Package sidecar implements the bidirectional SidecarProtocol v1 NDJSON multiplexer.
package sidecar

import (
	"bufio"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"strings"
	"sync"
	"sync/atomic"

	"harnest.dev/harnest/internal/goruntime/contract"
)

const (
	// maxFrameBytes bounds single NDJSON lines at 16 MiB so large IR manifests or tool payloads fit safely.
	maxFrameBytes = 16 * 1024 * 1024
)

// RequestHandler processes one inbound SidecarProtocol request concurrently without blocking the reader loop.
type RequestHandler func(ctx context.Context, req Envelope) (any, *RPCError, bool)

// Mux multiplexes inbound host requests, live stream events, and outbound reverse calls over one NDJSON stream pair.
type Mux struct {
	out     io.Writer
	writeMu sync.Mutex
	pendMu  sync.Mutex
	pending map[string]chan ReverseReply
	seq     atomic.Int64
	closed  atomic.Bool
	wg      sync.WaitGroup
}

// NewMux constructs a bidirectional NDJSON multiplexer writing frames to out.
func NewMux(out io.Writer) *Mux {
	return &Mux{
		out:     out,
		pending: make(map[string]chan ReverseReply),
	}
}

// Serve reads NDJSON frames from in until EOF, shutdown, or ctx cancellation, dispatching each request concurrently.
func (m *Mux) Serve(ctx context.Context, in io.Reader, handler RequestHandler) error {
	runCtx, cancel := context.WithCancel(ctx)
	defer func() {
		cancel()
		m.failAllPending("sidecar stream closed")
		m.wg.Wait()
	}()
	// Stop blocking reads promptly when caller cancels ctx directly.
	go func() {
		<-runCtx.Done()
		m.failAllPending("sidecar context cancelled")
	}()
	return m.readLoop(runCtx, cancel, in, handler)
}

// readLoop scans newline-delimited JSON frames and routes replies synchronously while spawning request handlers.
func (m *Mux) readLoop(ctx context.Context, cancel context.CancelFunc, in io.Reader, handler RequestHandler) error {
	reader := bufio.NewReaderSize(in, 64*1024)
	for {
		line, err := readLineBounded(reader, maxFrameBytes)
		// Exit cleanly on EOF so parent process teardown closes the sidecar automatically.
		if errors.Is(err, io.EOF) && len(strings.TrimSpace(line)) == 0 {
			return nil
		}
		if err != nil && !errors.Is(err, io.EOF) {
			return err
		}
		trimmed := strings.TrimSpace(line)
		// Skip blank lines defensively between NDJSON frames.
		if trimmed != "" {
			if m.handleRawLine(ctx, cancel, trimmed, handler) {
				return nil
			}
		}
		if errors.Is(err, io.EOF) {
			return nil
		}
	}
}

// readLineBounded reads one line up to limit bytes, preventing unbounded memory growth on malformed streams.
func readLineBounded(reader *bufio.Reader, limit int) (string, error) {
	var buf strings.Builder
	for {
		chunk, err := reader.ReadSlice('\n')
		// Enforce maximum single-frame size before allocating more memory.
		if buf.Len()+len(chunk) > limit {
			return "", fmt.Errorf("sidecar NDJSON frame exceeds %d bytes", limit)
		}
		buf.Write(chunk)
		if err == nil || errors.Is(err, io.EOF) {
			return buf.String(), err
		}
		if !errors.Is(err, bufio.ErrBufferFull) {
			return "", err
		}
	}
}

// handleRawLine decodes one frame and routes reverse replies immediately so active handlers never deadlock.
func (m *Mux) handleRawLine(ctx context.Context, cancel context.CancelFunc, raw string, handler RequestHandler) bool {
	var env Envelope
	// Return a structured protocol error without tearing down the stream on malformed JSON.
	if err := json.Unmarshal([]byte(raw), &env); err != nil {
		_ = m.WriteError("", "invalid_json", err.Error())
		return false
	}
	// Resolve pending reverse-call futures synchronously on the reader goroutine.
	if env.Reply != nil {
		m.resolveReply(env.ID, *env.Reply)
		return false
	}
	// Ignore frames that carry neither a reverse reply nor an inbound operation.
	if strings.TrimSpace(env.Op) == "" {
		return false
	}
	m.dispatchRequest(ctx, cancel, env, handler)
	return env.Op == "sidecar.shutdown"
}

// dispatchRequest runs handler on a tracked goroutine so concurrent reverse calls resolve freely.
func (m *Mux) dispatchRequest(ctx context.Context, cancel context.CancelFunc, env Envelope, handler RequestHandler) {
	m.wg.Add(1)
	go func() {
		defer m.wg.Done()
		res, rpcErr, stop := handler(ctx, env)
		// Emit either an error or result terminal envelope for every inbound request.
		if rpcErr != nil {
			_ = m.WriteError(env.ID, rpcErr.Code, rpcErr.Message)
		} else {
			_ = m.WriteResult(env.ID, res)
		}
		if stop {
			cancel()
		}
	}()
}

// Call sends a reverse call to the host process and waits for the correlated ReverseReply.
func (m *Mux) Call(ctx context.Context, call ReverseCall) (ReverseReply, error) {
	// Reject new outbound reverse calls once the stream has begun shutting down.
	if m.closed.Load() {
		return ReverseReply{}, errors.New("sidecar multiplexer is closed")
	}
	id := fmt.Sprintf("cb_%d", m.seq.Add(1))
	ch := make(chan ReverseReply, 1)
	m.pendMu.Lock()
	m.pending[id] = ch
	m.pendMu.Unlock()
	defer m.removePending(id)

	if err := m.writeEnvelope(Envelope{V: ProtocolVersion, ID: id, Call: &call}); err != nil {
		return ReverseReply{}, err
	}
	select {
	case reply, ok := <-ch:
		if !ok {
			return ReverseReply{}, errors.New("sidecar stream closed waiting for reverse call reply")
		}
		return reply, nil
	case <-ctx.Done():
		return ReverseReply{}, ctx.Err()
	}
}

// WriteEvent emits one live streaming event correlated to request id.
func (m *Mux) WriteEvent(id string, ev contract.StreamEvent) error {
	return m.writeEnvelope(Envelope{
		V:     ProtocolVersion,
		ID:    id,
		Event: &EventFrame{Type: ev.Type, Data: ev.Data},
	})
}

// WriteResult emits a successful terminal response envelope for request id.
func (m *Mux) WriteResult(id string, result any) error {
	return m.writeEnvelope(Envelope{V: ProtocolVersion, ID: id, Result: result})
}

// WriteError emits an error terminal response envelope for request id.
func (m *Mux) WriteError(id, code, message string) error {
	return m.writeEnvelope(Envelope{
		V:     ProtocolVersion,
		ID:    id,
		Error: &RPCError{Code: code, Message: message},
	})
}

// writeEnvelope serializes and writes one JSONL frame under writeMu to avoid interleaved bytes.
func (m *Mux) writeEnvelope(env Envelope) error {
	raw, err := json.Marshal(env)
	if err != nil {
		return err
	}
	m.writeMu.Lock()
	defer m.writeMu.Unlock()
	_, err = m.out.Write(append(raw, '\n'))
	return err
}

// resolveReply delivers one incoming host reply to its waiting reverse-call channel.
func (m *Mux) resolveReply(id string, reply ReverseReply) {
	m.pendMu.Lock()
	ch, ok := m.pending[id]
	if ok {
		delete(m.pending, id)
	}
	m.pendMu.Unlock()
	if ok {
		ch <- reply
		close(ch)
	}
}

// removePending clears an unanswered reverse-call channel on error or cancellation.
func (m *Mux) removePending(id string) {
	m.pendMu.Lock()
	delete(m.pending, id)
	m.pendMu.Unlock()
}

// failAllPending unblocks all waiting reverse calls when the NDJSON stream terminates.
func (m *Mux) failAllPending(reason string) {
	m.closed.Store(true)
	m.pendMu.Lock()
	pending := m.pending
	m.pending = make(map[string]chan ReverseReply)
	m.pendMu.Unlock()
	for _, ch := range pending {
		ch <- ReverseReply{OK: false, Error: &ReverseError{Message: reason}}
		close(ch)
	}
}
