// In-process zero-TCP, zero-subprocess Go App runtime attachment for single-binary Harnest executables.
package goappbridge

import (
	"context"
	"encoding/json"
	"io"
	"net/http"
	"sync"
	"sync/atomic"

	"harnest.dev/harnest/internal/agentir"
	"harnest.dev/harnest/internal/goruntime"
	"harnest.dev/harnest/internal/goruntime/contract"
)

// InProcessStarter boots a linked Go App in memory, returning its bridge handler, capabilities JSON, and teardown hook.
type InProcessStarter func(ctx context.Context, cbTransport http.RoundTripper) (http.Handler, json.RawMessage, func(context.Context) error, error)

var (
	inprocStarterMu sync.RWMutex
	inprocStarter   InProcessStarter
)

// RegisterInProcessApp registers a compiled-in Go App starter so Attach runs single-process with zero child binaries or TCP ports.
func RegisterInProcessApp(fn InProcessStarter) {
	inprocStarterMu.Lock()
	inprocStarter = fn
	inprocStarterMu.Unlock()
}

// HasInProcessApp reports whether an in-process Go App starter is linked into this binary.
func HasInProcessApp() bool {
	inprocStarterMu.RLock()
	ok := inprocStarter != nil
	inprocStarterMu.RUnlock()
	return ok
}

// attachInProcess initializes the linked Go App in memory without spawning agent-app or opening TCP sockets.
func attachInProcess(
	ctx context.Context,
	starter InProcessStarter,
	doc *agentir.Document,
	opts *goruntime.BuildOptions,
	callbacksFn func() contract.HarnessCallbacks,
) (*Bridge, error) {
	b := &Bridge{
		baseURL:   "http://inproc",
		callbacks: callbacksFn,
		inproc:    true,
	}
	cbTransport := newHandlerRoundTripper(http.HandlerFunc(b.handleReverseCallbackRequest))
	handler, rawCaps, cleanup, err := starter(ctx, cbTransport)
	// Surface in-process app initialization errors before assembling goruntime.
	if err != nil {
		return nil, err
	}
	var caps Capabilities
	// Decode capabilities JSON emitted by sdk/go/harnest into goappbridge.Capabilities.
	if len(rawCaps) > 0 {
		if err := json.Unmarshal(rawCaps, &caps); err != nil {
			if cleanup != nil {
				_ = cleanup(context.Background())
			}
			return nil, err
		}
	}
	rt := newHandlerRoundTripper(handler)
	b.httpClient = &http.Client{Transport: rt, Timeout: defaultRPCRequestTimout}
	b.streamClient = &http.Client{Transport: rt}
	b.inprocClose = cleanup
	b.cbServerURL = "http://inproc-cb/callback"
	b.populateBuildOptions(doc, caps, opts)
	return b, nil
}

// handlerRoundTripper dispatches *http.Request directly to an in-memory http.Handler with live streaming support.
type handlerRoundTripper struct {
	handler http.Handler
}

// newHandlerRoundTripper wraps h as an in-memory http.RoundTripper requiring zero network sockets.
func newHandlerRoundTripper(h http.Handler) http.RoundTripper {
	return &handlerRoundTripper{handler: h}
}

// RoundTrip executes req against r.handler on a background goroutine connected via an in-memory io.Pipe.
func (r *handlerRoundTripper) RoundTrip(req *http.Request) (*http.Response, error) {
	pr, pw := io.Pipe()
	rw := newPipeResponseWriter(pw)
	go func() {
		defer rw.finish()
		r.handler.ServeHTTP(rw, req)
	}()
	// Wait until the handler writes headers (or returns) or the caller context cancels.
	select {
	case <-rw.headerReady:
		status := rw.statusCode()
		return &http.Response{
			StatusCode: status,
			Status:     http.StatusText(status),
			Header:     rw.snapshotHeader(),
			Body:       pr,
			Request:    req,
		}, nil
	case <-req.Context().Done():
		_ = pr.CloseWithError(req.Context().Err())
		return nil, req.Context().Err()
	}
}

// pipeResponseWriter implements http.ResponseWriter and http.Flusher over an in-memory io.PipeWriter.
type pipeResponseWriter struct {
	pw           *io.PipeWriter
	header       http.Header
	frozenHeader http.Header
	headerOnce   sync.Once
	headerReady  chan struct{}
	code         atomic.Int32
}

// newPipeResponseWriter constructs a streaming in-memory ResponseWriter defaulting to HTTP 200 OK.
func newPipeResponseWriter(pw *io.PipeWriter) *pipeResponseWriter {
	rw := &pipeResponseWriter{
		pw:          pw,
		header:      make(http.Header),
		headerReady: make(chan struct{}),
	}
	rw.code.Store(http.StatusOK)
	return rw
}

// Header returns the mutable response header map prior to WriteHeader.
func (w *pipeResponseWriter) Header() http.Header {
	return w.header
}

// WriteHeader snapshots headers, records statusCode once, and unblocks RoundTrip immediately.
func (w *pipeResponseWriter) WriteHeader(statusCode int) {
	w.headerOnce.Do(func() {
		w.frozenHeader = w.header.Clone()
		w.code.Store(int32(statusCode))
		close(w.headerReady)
	})
}

// Write commits HTTP 200 headers if needed and streams p directly into the pipe reader.
func (w *pipeResponseWriter) Write(p []byte) (int, error) {
	w.WriteHeader(http.StatusOK)
	return w.pw.Write(p)
}

// Flush satisfies http.Flusher so NDJSON/SSE handlers release headers immediately even before writing bytes.
func (w *pipeResponseWriter) Flush() {
	w.WriteHeader(http.StatusOK)
}

// finish ensures headers are committed and closes the pipe writer with EOF when ServeHTTP returns.
func (w *pipeResponseWriter) finish() {
	w.WriteHeader(http.StatusOK)
	_ = w.pw.Close()
}

// statusCode returns the committed HTTP status code.
func (w *pipeResponseWriter) statusCode() int {
	return int(w.code.Load())
}

// snapshotHeader returns the immutable header clone captured before headerReady closed.
func (w *pipeResponseWriter) snapshotHeader() http.Header {
	return w.frozenHeader.Clone()
}
