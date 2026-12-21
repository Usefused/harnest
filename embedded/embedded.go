// Package embedded boots Go-authored Harnest Loop applications directly in-process with zero subprocesses or TCP ports.
package embedded

import (
	"context"
	"encoding/json"
	"errors"
	"io"
	"log/slog"
	"net/http"
	"os"
	"slices"
	"sort"
	"strings"
	"sync"
	"time"

	"github.com/usefused/harnest/sdk/go/harnest"
	"harnest.dev/harnest/cmd/harnest-agent/goappbridge"
	"harnest.dev/harnest/internal/agentir"
	"harnest.dev/harnest/internal/goruntime"
	"harnest.dev/harnest/internal/goruntime/contract"
	"harnest.dev/harnest/internal/governance"
)

const (
	defaultMaxConcurrency = 8
	defaultMaxBodyBytes   = int64(1 << 20)
	defaultRequestTimeout = 30 * time.Minute
	defaultAgentName      = "embedded-agent"
)

// Options configures an in-process embedded Harnest Loop runtime.
type Options struct {
	Registry               *harnest.Registry
	Name                   string
	BaseDir                string
	MaxConcurrency         int
	MaxBodyBytes           int64
	RequestTimeout         time.Duration
	ProtectedStatePrefixes []string
	Packs                  []string
	Logger                 *slog.Logger
	HTTPClient             *http.Client
}

// RunRequest describes one direct in-process invocation against the embedded entrypoint.
type RunRequest struct {
	RunID     string
	SessionID string
	UserID    string
	Input     string
	State     map[string]any
	Metadata  map[string]any
}

// ResumeRequest describes one continuation against a suspended in-process turn.
type ResumeRequest struct {
	RunID          string
	SessionID      string
	UserID         string
	ContinuationID string
	ToolOutput     any
	Approved       *bool
}

// RunResult holds the terminal outcome returned by direct Run or Resume calls.
type RunResult struct {
	RunID        string
	SessionID    string
	Status       string
	OutputText   string
	Output       any
	ErrorCode    string
	ErrorMessage string
}

// StreamEvent carries incremental streaming events emitted during Run or Resume.
type StreamEvent struct {
	Type string
	Data map[string]any
}

// Runtime owns a single in-process Harnest Loop runtime and its wrapped HTTP/SSE handler.
type Runtime struct {
	wired        *goruntime.WiredRuntime
	handler      http.Handler
	packStageDir string
	closeOnce    sync.Once
	closeErr     error
}

// NewHandlerRoundTripper wraps an http.Handler as an in-memory http.RoundTripper requiring zero TCP sockets.
func NewHandlerRoundTripper(h http.Handler) http.RoundTripper {
	return goappbridge.NewHandlerRoundTripper(h)
}

// Start initializes root inside an isolated or default harnest.Registry and returns a live in-process Runtime.
func Start(ctx context.Context, root any, opts Options) (*Runtime, error) {
	// Refuse nil root agents or graphs before starting managed resources.
	if root == nil {
		return nil, errors.New("embedded agent root must not be nil")
	}
	norm := normalizeOptions(opts)
	composed, artifactDir, packStageDir, err := prepareEmbeddedPacks(norm)
	// Fail fast on invalid or conflicting governance packs before starting user resources.
	if err != nil {
		return nil, err
	}
	reg := norm.Registry
	// Default to Harnest's package registry when callers do not supply an isolated registry.
	if reg == nil {
		reg = harnest.DefaultRegistry()
	}
	starter := func(startCtx context.Context, cbTransport http.RoundTripper) (http.Handler, json.RawMessage, json.RawMessage, func(context.Context) error, error) {
		handler, manifest, cleanup, err := reg.StartInProcess(startCtx, root, cbTransport)
		// Surface registry startup or manifest validation errors directly.
		if err != nil {
			return nil, nil, nil, nil, err
		}
		rawIR, err := json.Marshal(manifest.IR)
		if err != nil {
			_ = cleanup(context.Background())
			return nil, nil, nil, nil, err
		}
		rawCaps, err := json.Marshal(manifest.Capabilities)
		if err != nil {
			_ = cleanup(context.Background())
			return nil, nil, nil, nil, err
		}
		return handler, rawIR, rawCaps, cleanup, nil
	}
	wired, err := goappbridge.BuildInProcessApp(
		ctx,
		artifactDir,
		starter,
		func(doc *agentir.Document, caps goappbridge.Capabilities) error {
			customizeEmbeddedDoc(doc, caps, norm)
			// Enforce composed Fused Packs non-relaxably ahead of agent tools, models, and hooks.
			if composed != nil {
				return governance.ApplyToDocument(ctx, doc, composed, artifactDir)
			}
			return nil
		},
		goruntime.BuildOptions{
			MaxConcurrency: norm.MaxConcurrency,
			MaxBodyBytes:   norm.MaxBodyBytes,
			RequestTimeout: norm.RequestTimeout,
			Logger:         norm.Logger,
			HTTPClient:     norm.HTTPClient,
		},
	)
	// Abort cleanly and discard any temporary pack staging directory when runtime assembly fails.
	if err != nil {
		if packStageDir != "" {
			_ = os.RemoveAll(packStageDir)
		}
		return nil, err
	}
	return &Runtime{
		wired:        wired,
		handler:      wrapEmbeddedHandler(wired.Handler, norm.RequestTimeout, norm.MaxBodyBytes),
		packStageDir: packStageDir,
	}, nil
}

// prepareEmbeddedPacks loads and composes configured packs and allocates a temp staging directory when needed.
func prepareEmbeddedPacks(opts Options) (*governance.ComposedPolicy, string, string, error) {
	// Skip pack loading and temp staging when no pack directories were requested.
	if len(opts.Packs) == 0 {
		return nil, opts.BaseDir, "", nil
	}
	loaded, err := governance.LoadPacks(opts.Packs)
	if err != nil {
		return nil, "", "", err
	}
	composed, err := governance.Compose(loaded)
	if err != nil {
		return nil, "", "", err
	}
	// Allocate an isolated temp directory when BaseDir is empty or pack hooks must be staged without polluting BaseDir.
	if opts.BaseDir == "" || len(composed.Hooks) > 0 {
		stageDir, err := os.MkdirTemp("", "harnest-embedded-pack-*")
		if err != nil {
			return nil, "", "", err
		}
		return composed, stageDir, stageDir, nil
	}
	return composed, opts.BaseDir, "", nil
}

// normalizeOptions fills safe defaults for unset concurrency, body size, and timeout limits.
func normalizeOptions(opts Options) Options {
	out := opts
	// Bound concurrent requests to 8 when omitted.
	if out.MaxConcurrency <= 0 {
		out.MaxConcurrency = defaultMaxConcurrency
	}
	// Cap inbound JSON request payloads to 1 MiB when omitted.
	if out.MaxBodyBytes <= 0 {
		out.MaxBodyBytes = defaultMaxBodyBytes
	}
	// Allow long multi-step turns up to 30 minutes when omitted.
	if out.RequestTimeout <= 0 {
		out.RequestTimeout = defaultRequestTimeout
	}
	return out
}

// customizeEmbeddedDoc normalizes IR metadata, packaging flags, protected prefixes, and capability flags.
func customizeEmbeddedDoc(doc *agentir.Document, caps goappbridge.Capabilities, opts Options) {
	doc.APIVersion = agentir.APIVersion
	// Prefer explicit Options.Name, then existing IR name, then defaultAgentName.
	if strings.TrimSpace(opts.Name) != "" {
		doc.Metadata.Name = strings.TrimSpace(opts.Name)
	} else if strings.TrimSpace(doc.Metadata.Name) == "" {
		doc.Metadata.Name = defaultAgentName
	}
	// Mark Python packaging as none for pure-Go embedded agents.
	if doc.Runtime.Python.Packaging == "" && !doc.Runtime.Python.Required {
		doc.Runtime.Python.Packaging = "none"
	}
	// Apply host-specified protected state prefixes ahead of session route registration.
	if len(opts.ProtectedStatePrefixes) > 0 {
		doc.Runtime.Server.ProtectedStatePrefixes = append([]string(nil), opts.ProtectedStatePrefixes...)
	}
	applyCapabilityFlags(doc, caps)
}

// applyCapabilityFlags turns on feedback, onlineEval, and telemetry flags when advertised by the Go app.
func applyCapabilityFlags(doc *agentir.Document, caps goappbridge.Capabilities) {
	// Enable feedback routes when feedback config or hooks are registered.
	if (caps.FeedbackConfig != nil && caps.FeedbackConfig.Enabled) || hasFeedbackPhase(caps.Phases) {
		doc.Runtime.Server.Feedback = true
	}
	// Enable online evaluation capture when an OnlineEval hook is registered.
	if slices.Contains(caps.Phases, contract.PhaseOnlineEval) {
		doc.Runtime.Server.OnlineEval = true
	}
	// Enable telemetry recording when a custom SpanExporter is attached.
	if caps.TelemetryExporter {
		doc.Runtime.Telemetry.Enabled = true
	}
}

// hasFeedbackPhase reports whether phases includes any feedback lifecycle phase.
func hasFeedbackPhase(phases []string) bool {
	return slices.Contains(phases, contract.PhaseFeedbackConfigure) ||
		slices.Contains(phases, contract.PhaseFeedbackBefore) ||
		slices.Contains(phases, contract.PhaseFeedbackAfter) ||
		slices.Contains(phases, contract.PhaseFeedbackOnError)
}

// Handler returns the wrapped in-process HTTP/SSE handler for the embedded runtime.
func (r *Runtime) Handler() http.Handler {
	// Guard against nil Runtime receivers.
	if r == nil {
		return nil
	}
	return r.handler
}

// RoundTripper returns an in-memory http.RoundTripper targeting the embedded runtime handler.
func (r *Runtime) RoundTripper() http.RoundTripper {
	// Guard against nil Runtime receivers.
	if r == nil || r.handler == nil {
		return nil
	}
	return goappbridge.NewHandlerRoundTripper(r.handler)
}

// ToolNames returns a sorted snapshot of all registered tool names in the compiled IR.
func (r *Runtime) ToolNames() []string {
	// Return nil safely when runtime or document is uninitialized.
	if r == nil || r.wired == nil || r.wired.Document == nil {
		return nil
	}
	names := make([]string, 0, len(r.wired.Document.Tools))
	for name := range r.wired.Document.Tools {
		names = append(names, name)
	}
	sort.Strings(names)
	return names
}

// Run invokes the embedded runtime entrypoint directly in-process without HTTP framing.
func (r *Runtime) Run(ctx context.Context, req RunRequest, emit func(StreamEvent)) (RunResult, error) {
	// Reject calls against nil or uninitialized runtimes.
	if r == nil || r.wired == nil || r.wired.Entrypoint == nil {
		return RunResult{}, errors.New("embedded agent runtime is not initialized")
	}
	res, err := r.wired.Entrypoint.Run(ctx, contract.RunRequest{
		RunID:     req.RunID,
		SessionID: req.SessionID,
		Input:     req.Input,
		State:     req.State,
		Metadata:  req.Metadata,
		Principal: contract.Principal{UserID: req.UserID},
	}, wrapEmitter(emit))
	if err != nil {
		return RunResult{}, err
	}
	return RunResult{
		RunID:        req.RunID,
		SessionID:    req.SessionID,
		Status:       string(res.Status),
		OutputText:   res.Text,
		Output:       res.Output,
		ErrorCode:    res.ErrorCode,
		ErrorMessage: res.ErrorMessage,
	}, nil
}

// Resume continues a suspended embedded turn directly in-process.
func (r *Runtime) Resume(ctx context.Context, req ResumeRequest, emit func(StreamEvent)) (RunResult, error) {
	// Reject calls against nil or uninitialized runtimes.
	if r == nil || r.wired == nil || r.wired.Entrypoint == nil {
		return RunResult{}, errors.New("embedded agent runtime is not initialized")
	}
	payload := map[string]any{}
	reason := "client_tool"
	// Encode approval decisions distinctly from client-tool outputs.
	if req.Approved != nil {
		reason = "approval"
		payload["approved"] = *req.Approved
	} else if req.ToolOutput != nil {
		payload["output"] = req.ToolOutput
	}
	res, err := r.wired.Entrypoint.Resume(ctx, contract.ResumeRequest{
		RunID:          req.RunID,
		SessionID:      req.SessionID,
		ContinuationID: req.ContinuationID,
		Reason:         reason,
		Payload:        payload,
		Principal:      contract.Principal{UserID: req.UserID},
	}, wrapEmitter(emit))
	if err != nil {
		return RunResult{}, err
	}
	return RunResult{
		RunID:        req.RunID,
		SessionID:    req.SessionID,
		Status:       string(res.Status),
		OutputText:   res.Text,
		Output:       res.Output,
		ErrorCode:    res.ErrorCode,
		ErrorMessage: res.ErrorMessage,
	}, nil
}

// wrapEmitter adapts a public StreamEvent callback into contract.EmitFunc.
func wrapEmitter(emit func(StreamEvent)) contract.EmitFunc {
	// Leave emitter nil when caller does not consume streaming events.
	if emit == nil {
		return nil
	}
	return func(ev contract.StreamEvent) {
		emit(StreamEvent{Type: ev.Type, Data: ev.Data})
	}
}

// Close idempotently releases all runtime resources, stores, and lifecycle handles.
func (r *Runtime) Close() error {
	// Guard against closing a nil Runtime pointer.
	if r == nil {
		return nil
	}
	r.closeOnce.Do(func() {
		if r.wired != nil {
			r.closeErr = r.wired.Close()
		}
		// Remove temporary pack hook staging directory created by Start once the runtime has stopped.
		if r.packStageDir != "" {
			_ = os.RemoveAll(r.packStageDir)
			r.packStageDir = ""
		}
	})
	return r.closeErr
}

// wrapEmbeddedHandler adds panic recovery, payload size ceilings, and non-streaming deadlines around next.
func wrapEmbeddedHandler(next http.Handler, requestTimeout time.Duration, maxRequestBytes int64) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		defer recoverEmbeddedPanic(w)
		// Reject known-length oversized request bodies before touching handler state.
		if maxRequestBytes > 0 && r.ContentLength > maxRequestBytes {
			writePayloadTooLarge(w)
			return
		}
		// Bound chunked or unknown-length bodies via MaxBytesReader.
		if maxRequestBytes > 0 && r.Body != nil {
			r.Body = http.MaxBytesReader(w, r.Body, maxRequestBytes)
		}
		// Apply deadline solely on non-streaming routes so SSE and WebSocket sessions stay open.
		if requestTimeout > 0 && !isStreamingRequest(r) {
			rctx, cancel := context.WithTimeout(r.Context(), requestTimeout)
			defer cancel()
			r = r.WithContext(rctx)
		}
		next.ServeHTTP(w, r)
	})
}

// recoverEmbeddedPanic converts unexpected handler panics into HTTP 500 JSON responses so host servers stay alive.
func recoverEmbeddedPanic(w http.ResponseWriter) {
	// Do nothing when execution completed without panicking.
	if recover() == nil {
		return
	}
	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(http.StatusInternalServerError)
	_, _ = io.WriteString(w, `{"detail":"Internal agent error"}`)
}

// writePayloadTooLarge emits a canonical HTTP 413 JSON response.
func writePayloadTooLarge(w http.ResponseWriter) {
	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(http.StatusRequestEntityTooLarge)
	_, _ = io.WriteString(w, `{"detail":"Request body too large"}`)
}

// isStreamingRequest identifies SSE, WebSocket, and live streaming endpoints exempt from request deadlines.
func isStreamingRequest(r *http.Request) bool {
	accept := strings.ToLower(r.Header.Get("Accept"))
	upgrade := strings.ToLower(r.Header.Get("Upgrade"))
	// Treat explicit SSE Accept headers and WebSocket upgrades as long-lived streams.
	if strings.Contains(accept, "text/event-stream") || strings.Contains(upgrade, "websocket") {
		return true
	}
	// Honor ?stream=true query parameter on response endpoints.
	if strings.EqualFold(r.URL.Query().Get("stream"), "true") {
		return true
	}
	return strings.HasPrefix(r.URL.Path, "/live") || strings.HasPrefix(r.URL.Path, "/agui")
}
