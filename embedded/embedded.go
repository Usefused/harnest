// Package embedded hosts live Go agents and compiled Harnest bundles with optional HTTP serving.
package embedded

import (
	"context"
	"crypto/rand"
	"encoding/json"
	"errors"
	"io"
	"log/slog"
	"net/http"
	"sort"
	"strings"
	"sync"
	"time"

	"github.com/usefused/harnest/sdk/go/harnest"
	"harnest.dev/harnest/cmd/harnest-agent/goappbridge"
	"harnest.dev/harnest/internal/agentir"
	"harnest.dev/harnest/internal/embeddedapp"
	"harnest.dev/harnest/internal/goruntime"
	"harnest.dev/harnest/internal/goruntime/contract"
	"harnest.dev/harnest/internal/goruntime/evals"
)

const (
	defaultMaxConcurrency = 8
	defaultMaxBodyBytes   = int64(1 << 20)
	defaultRequestTimeout = 30 * time.Minute
	defaultAgentName      = "embedded-agent"
)

// Workspace enables the local Playground, project authoring and connector tools.
type Workspace = embeddedapp.Workspace

// Options configures an in-process embedded Harnest Loop runtime.
type Options struct {
	Workspace              Workspace
	Registry               *harnest.Registry
	Name                   string
	Pack                   string
	BaseDir                string
	MaxConcurrency         int
	MaxBodyBytes           int64
	RequestTimeout         time.Duration
	ProtectedStatePrefixes []string
	Logger                 *slog.Logger
	HTTPClient             *http.Client
	MCPOAuthTokenStore     MCPOAuthTokenStore
}

// MCPOAuthToken aliases contract.MCPOAuthToken for custom Go MCP OAuth token store implementations.
type MCPOAuthToken = contract.MCPOAuthToken

// MCPOAuthPendingFlow aliases contract.MCPOAuthPendingFlow for multi-replica PKCE flow store implementations.
type MCPOAuthPendingFlow = contract.MCPOAuthPendingFlow

// MCPOAuthTokenStore persists per-user OAuth 2.1 tokens across restarts and replicas in embedded hosts.
type MCPOAuthTokenStore = contract.MCPOAuthTokenStore

// MCPOAuthFlowStore optionally persists single-use PKCE authorization states across replicas in embedded hosts.
type MCPOAuthFlowStore = contract.MCPOAuthFlowStore

// RunRequest describes one direct in-process invocation against the embedded entrypoint.
type RunRequest struct {
	Claims    map[string]any
	RunID     string
	SessionID string
	UserID    string
	Input     any
	State     map[string]any
	Metadata  map[string]any
}

// ResumeRequest describes one continuation against a suspended in-process turn.
type ResumeRequest struct {
	Claims         map[string]any
	State          map[string]any
	RunID          string
	SessionID      string
	UserID         string
	ContinuationID string
	ToolOutput     any
	Approved       *bool
}

// SuspendInfo describes the wait and continuation returned to a direct caller.
type SuspendInfo = contract.SuspendInfo

// ListenOptions configures an optional listener on an ephemeral loopback port by default.
type ListenOptions = goruntime.ListenOptions

// Serve starts the same handler used by Handler and returns its base URL.
func (r *Runtime) Serve(opts ListenOptions) (string, error) {
	// A failed startup cannot serve a partially constructed app.
	if r == nil || r.wired == nil {
		return "", errors.New("embedded agent runtime is not initialized")
	}
	return r.wired.Serve(opts, r.Handler())
}

// Evaluation contains EvalSet JSON, optional metric settings and the trusted user ID.
type Evaluation = goruntime.Evaluation

// EvaluationConfig configures business or strict matching and metric thresholds.
type EvaluationConfig = evals.TestConfig

// EvaluationResult is the same structured report produced by the project test runner.
type EvaluationResult = evals.EvalRunResult

// Evaluate replays an offline suite using the same models, tools and judges as this application.
func (r *Runtime) Evaluate(ctx context.Context, req Evaluation) (EvaluationResult, error) {
	// Refuse a partially initialized host.
	if r == nil || r.wired == nil {
		return EvaluationResult{}, errors.New("embedded agent runtime is not initialized")
	}
	return r.wired.Evaluate(ctx, req)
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
	Suspend      *SuspendInfo
	StateDelta   map[string]any
	Metadata     map[string]any
	Retryable    bool
}

// StreamEvent carries incremental streaming events emitted during Run or Resume.
type StreamEvent struct {
	Type string
	Data map[string]any
}

// Runtime owns a single in-process Harnest Loop runtime and its wrapped HTTP/SSE handler.
type Runtime struct {
	wired     *goruntime.WiredRuntime
	handler   http.Handler
	closeOnce sync.Once
	closeErr  error
}

// NewHandlerRoundTripper wraps an http.Handler as an in-memory http.RoundTripper requiring zero TCP sockets.
func NewHandlerRoundTripper(h http.Handler) http.RoundTripper {
	return goappbridge.NewHandlerRoundTripper(h)
}

// buildOptions applies the same request limits to live roots and compiled bundles.
func (o Options) buildOptions() (goruntime.BuildOptions, error) {
	opts := goruntime.BuildOptions{MaxConcurrency: o.MaxConcurrency, EmbeddedIdentity: true, MaxBodyBytes: o.MaxBodyBytes, RequestTimeout: o.RequestTimeout, Logger: o.Logger, HTTPClient: o.HTTPClient, StateDir: o.BaseDir, MCPOAuthTokenStore: o.MCPOAuthTokenStore}
	err := o.Workspace.Configure(&opts)
	return opts, err
}

// StartBundle embeds the trusted output of harnest compile with its own workers and rules.
func StartBundle(ctx context.Context, dir string, options Options) (*Runtime, error) {
	opts := normalizeOptions(options)
	// A bundle already owns its registry. Never silently replace it.
	if opts.Registry != nil {
		return nil, errors.New("compile registrations into the bundle")
	}
	// A compiled bundle already carries its Pack; reject conflicting live Pack attachment.
	if strings.TrimSpace(opts.Pack) != "" {
		return nil, errors.New("a compiled bundle already includes its pack; pass Pack only to embedded.Start")
	}
	build, err := opts.buildOptions()
	if err != nil {
		return nil, err
	}
	wired, err := embeddedapp.OpenBundle(ctx, dir, build)
	// Never publish an incomplete runtime to the caller.
	if err != nil {
		return nil, err
	}
	return &Runtime{wired: wired, handler: wrapEmbeddedHandler(wired.Handler, opts.RequestTimeout, opts.MaxBodyBytes)}, nil
}

// registry honors an explicitly isolated registry before consulting package defaults.
func (o Options) registry() *harnest.Registry {
	// A supplied registry must never inherit global registrations.
	if o.Registry != nil {
		return o.Registry
	}
	return harnest.DefaultRegistry()
}

// Start initializes root inside an isolated or default harnest.Registry and returns a live in-process Runtime.
func Start(ctx context.Context, root any, opts Options) (*Runtime, error) {
	// Refuse nil root agents or graphs before starting managed resources.
	if root == nil {
		return nil, errors.New("embedded agent root must not be nil")
	}
	norm := normalizeOptions(opts)
	build, err := norm.buildOptions()
	// Validate the workspace before creating workers.
	if err != nil {
		return nil, err
	}
	packAtt, err := openEmbeddedPack(ctx, norm, &build)
	if err != nil {
		return nil, err
	}
	reg := norm.registry()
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
		norm.BaseDir,
		starter,
		func(doc *agentir.Document, caps goappbridge.Capabilities) error {
			customizeEmbeddedDoc(doc, caps, norm)
			// Apply attached company Pack instructions, tools, and rules ahead of IR validation.
			if packAtt != nil {
				return packAtt.ApplyDoc(doc, build.NativeGoTools)
			}
			return nil
		},
		build,
	)
	if err != nil {
		// Release the company CLI sidecar when runtime assembly fails before ownership transfers.
		if packAtt != nil {
			_ = packAtt.Close()
		}
		return nil, err
	}
	return &Runtime{
		wired:   wired,
		handler: wrapEmbeddedHandler(wired.Handler, norm.RequestTimeout, norm.MaxBodyBytes),
	}, nil
}

// openEmbeddedPack starts an optional company CLI Pack and pre-wires its hooks, tools map, and closer onto build.
func openEmbeddedPack(ctx context.Context, opts Options, build *goruntime.BuildOptions) (*embeddedapp.PackAttachment, error) {
	// Skip Pack setup when the caller did not request a company CLI Pack.
	if strings.TrimSpace(opts.Pack) == "" {
		return nil, nil
	}
	packAtt, err := embeddedapp.OpenPack(ctx, opts.Pack, opts.BaseDir)
	if err != nil {
		return nil, err
	}
	if build.NativeGoTools == nil {
		build.NativeGoTools = make(map[string]contract.ToolExecutor)
	}
	build.PackHooks = packAtt.HookExecutor()
	build.Closers = append(build.Closers, packAtt)
	return packAtt, nil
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
	caps.EnableServices(doc)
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

// RunTo writes text, JSON or streamed NDJSON in the same format as harnest run.
func (r *Runtime) RunTo(ctx context.Context, req RunRequest, format string, out io.Writer) error {
	// Reject a missing output sink before executing any agent work.
	if r == nil || r.wired == nil || out == nil {
		return errors.New("RunTo requires an initialized agent and writer")
	}
	req.RunID = ensureDirectRunID(req.RunID)
	res, err := r.wired.RunFormatted(ctx, req.internal(), format, func(line string) error {
		_, err := io.WriteString(out, line)
		return err
	})
	// Register finished formatted runs so direct callers can attach feedback by RunID.
	if err == nil {
		r.wired.RecordDirectTurn(ctx, req.RunID, req.UserID, req.SessionID, res.Status)
	}
	return err
}

// ensureDirectRunID preserves a caller-supplied RunID or mints a unique response ID for direct turns.
func ensureDirectRunID(runID string) string {
	trimmed := strings.TrimSpace(runID)
	// Generate a stable response ID when direct callers omit RunID so feedback can address the turn.
	if trimmed == "" {
		return "resp_" + rand.Text()
	}
	return trimmed
}

// internal passes host identity and structured inputs verbatim to both run paths.
func (req RunRequest) internal() contract.RunRequest {
	return contract.RunRequest{RunID: req.RunID, SessionID: req.SessionID, Input: req.Input, State: req.State, Metadata: req.Metadata,
		Principal: contract.Principal{UserID: req.UserID, Claims: req.Claims}}
}

// Run invokes the embedded runtime entrypoint directly in-process without HTTP framing.
func (r *Runtime) Run(ctx context.Context, req RunRequest, emit func(StreamEvent)) (RunResult, error) {
	// Reject calls against nil or uninitialized runtimes.
	if r == nil || r.wired == nil || r.wired.Entrypoint == nil {
		return RunResult{}, errors.New("embedded agent runtime is not initialized")
	}
	req.RunID = ensureDirectRunID(req.RunID)
	stream := wrapEmitter(emit)
	ctx = goruntime.WithTurnEvents(ctx, stream)
	res, err := r.wired.Entrypoint.Run(ctx, req.internal(), stream)
	if err != nil {
		return RunResult{}, err
	}
	r.wired.RecordDirectTurn(ctx, req.RunID, req.UserID, req.SessionID, res.Status)
	return RunResult{
		RunID:        req.RunID,
		SessionID:    req.SessionID,
		Status:       string(res.Status),
		OutputText:   res.Text,
		Output:       res.Output,
		ErrorCode:    res.ErrorCode,
		ErrorMessage: res.ErrorMessage,
		Suspend:      res.Suspend, StateDelta: res.StateDelta, Metadata: res.Metadata, Retryable: res.Retryable,
	}, nil
}

// Resume continues a suspended embedded turn directly in-process.
func (r *Runtime) Resume(ctx context.Context, req ResumeRequest, emit func(StreamEvent)) (RunResult, error) {
	// Reject calls against nil or uninitialized runtimes.
	if r == nil || r.wired == nil || r.wired.Entrypoint == nil {
		return RunResult{}, errors.New("embedded agent runtime is not initialized")
	}
	req.RunID = ensureDirectRunID(req.RunID)
	payload := map[string]any{}
	reason := "client_tool"
	// Encode approval decisions distinctly from client-tool outputs.
	if req.Approved != nil {
		reason = "approval"
		payload["approved"] = *req.Approved
	} else if req.ToolOutput != nil {
		payload["output"] = req.ToolOutput
	}
	stream := wrapEmitter(emit)
	ctx = goruntime.WithTurnEvents(ctx, stream)
	res, err := r.wired.Entrypoint.Resume(ctx, contract.ResumeRequest{
		RunID:          req.RunID,
		SessionID:      req.SessionID,
		ContinuationID: req.ContinuationID,
		State:          req.State,
		Reason:         reason,
		Payload:        payload,
		Principal:      contract.Principal{UserID: req.UserID, Claims: req.Claims},
	}, stream)
	if err != nil {
		return RunResult{}, err
	}
	r.wired.RecordDirectTurn(ctx, req.RunID, req.UserID, req.SessionID, res.Status)
	return RunResult{
		RunID:        req.RunID,
		SessionID:    req.SessionID,
		Status:       string(res.Status),
		OutputText:   res.Text,
		Output:       res.Output,
		ErrorCode:    res.ErrorCode,
		ErrorMessage: res.ErrorMessage,
		Suspend:      res.Suspend, StateDelta: res.StateDelta, Metadata: res.Metadata, Retryable: res.Retryable,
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
