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

// InProcessManifestStarter boots a linked Go App in memory, returning its bridge handler, IR JSON, capabilities JSON, and teardown hook.
type InProcessManifestStarter func(ctx context.Context, cbTransport http.RoundTripper) (http.Handler, json.RawMessage, json.RawMessage, func(context.Context) error, error)

// NewHandlerRoundTripper exports an in-memory http.RoundTripper that dispatches requests directly to h with zero TCP sockets.
func NewHandlerRoundTripper(h http.Handler) http.RoundTripper {
	return newHandlerRoundTripper(h)
}

// BuildInProcessApp starts a Go App via starter using a per-instance Bridge (never mutating global registration), builds goruntime, and cleans up on error.
func BuildInProcessApp(
	ctx context.Context,
	artifactDir string,
	starter InProcessManifestStarter,
	customizeDoc func(*agentir.Document, Capabilities) error,
	opts goruntime.BuildOptions,
) (*goruntime.WiredRuntime, error) {
	// Reject nil starter callbacks before allocating bridge state.
	if starter == nil {
		return nil, http.ErrNotSupported
	}
	var rtHolder *goruntime.WiredRuntime
	b := &Bridge{
		baseURL: "http://inproc",
		inproc:  true,
		callbacks: func() contract.HarnessCallbacks {
			// Return assembled runtime callbacks once BuildFull finishes wiring.
			if rtHolder != nil && rtHolder.Runtime != nil {
				return rtHolder.Callbacks
			}
			return nil
		},
	}
	cbTransport := newHandlerRoundTripper(http.HandlerFunc(b.handleReverseCallbackRequest))
	handler, rawIR, rawCaps, cleanup, err := starter(ctx, cbTransport)
	// Abort immediately when the Go app starter failed to initialize resources.
	if err != nil {
		return nil, err
	}
	doc, caps, err := decodeInProcessManifest(rawIR, rawCaps, customizeDoc)
	// Run starter cleanup if decoding or IR validation fails before runtime ownership transfers.
	if err != nil {
		closeInProcessCleanup(cleanup)
		return nil, err
	}
	rtTransport := newHandlerRoundTripper(handler)
	b.httpClient = &http.Client{Transport: rtTransport, Timeout: defaultRPCRequestTimout}
	b.streamClient = &http.Client{Transport: rtTransport}
	b.inprocClose = cleanup
	b.cbServerURL = "http://inproc-cb/callback"
	b.populateBuildOptions(doc, caps, &opts)
	opts.BindProvider = BindProvider
	rt, err := goruntime.BuildFull(ctx, doc, artifactDir, opts)
	// Close the bridge and started resources if goruntime assembly fails.
	if err != nil {
		_ = b.Close(context.Background())
		return nil, err
	}
	rtHolder = rt
	return rt, nil
}

// decodeInProcessManifest parses rawIR and rawCaps, applies optional host customization, and runs deep IR validation.
func decodeInProcessManifest(
	rawIR, rawCaps json.RawMessage,
	customizeDoc func(*agentir.Document, Capabilities) error,
) (*agentir.Document, Capabilities, error) {
	parsed, err := agentir.DecodeApp(rawIR, nil)
	// Only strictly decoded documents may receive host customization.
	if err != nil {
		return nil, Capabilities{}, err
	}
	doc := *parsed
	var caps Capabilities
	// Parse emitted capabilities JSON when non-empty.
	if len(rawCaps) > 0 {
		if err := json.Unmarshal(rawCaps, &caps); err != nil {
			return nil, Capabilities{}, err
		}
	}
	// Allow embedders to normalize metadata, apply non-relaxable packs, or fail closed before validation.
	if customizeDoc != nil {
		if err := customizeDoc(&doc, caps); err != nil {
			return nil, Capabilities{}, err
		}
	}
	// Validate IR graph and tool references before constructing runtime executors.
	if err := doc.ValidateDeep(); err != nil {
		return nil, Capabilities{}, err
	}
	return &doc, caps, nil
}

// closeInProcessCleanup invokes cleanup with a bounded background context when non-nil.
func closeInProcessCleanup(cleanup func(context.Context) error) {
	// Guard against nil teardown hooks during failed initialization.
	if cleanup == nil {
		return
	}
	shutCtx, cancel := context.WithTimeout(context.Background(), shutdownGraceTimeout)
	defer cancel()
	_ = cleanup(shutCtx)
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
	// Populate a loopback RemoteAddr on cloned requests so HTTP/Gin middlewares never see an empty address.
	if req.RemoteAddr == "" {
		req = req.Clone(req.Context())
		req.RemoteAddr = "127.0.0.1:0"
	}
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
