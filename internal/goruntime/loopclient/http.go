// Package loopclient implements LoopProtocol v1 client transports for stdio, Unix socket, and HTTP SSE external loops.
package loopclient

import (
	"bufio"
	"bytes"
	"context"
	"crypto/rand"
	"crypto/subtle"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"os"
	"strings"
	"sync/atomic"

	"harnest.dev/harnest/internal/goruntime/contract"
)

const (
	callbackPath        = "/harnest/loop/v1/callback"
	callbackBindEnv     = "HARNEST_LOOP_CALLBACK_BIND"
	callbackURLEnv      = "HARNEST_LOOP_CALLBACK_URL"
	defaultCallbackBind = "127.0.0.1:0"
)

// errSSEStop terminates SSE reading immediately once the first terminal frame arrives.
var errSSEStop = errors.New("sse terminal frame received")

// HTTPClient communicates with a remote LoopProtocol v1 service over HTTP + SSE.
type HTTPClient struct {
	baseURL    string
	headers    map[string]string
	callbacks  contract.HarnessCallbacks
	httpClient *http.Client
	nextID     atomic.Int64
}

// NewHTTPClient creates an HTTP+SSE LoopProtocol v1 client targeting baseURL.
func NewHTTPClient(baseURL string, headers map[string]string, callbacks contract.HarnessCallbacks) *HTTPClient {
	return &HTTPClient{
		baseURL:    strings.TrimRight(baseURL, "/"),
		headers:    headers,
		callbacks:  callbacks,
		httpClient: &http.Client{},
	}
}

// Describe queries GET /harnest/loop/v1/describe to inspect the remote loop's metadata and capabilities.
func (c *HTTPClient) Describe(ctx context.Context) (*InitializedInfo, error) {
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, c.baseURL+"/harnest/loop/v1/describe", nil)
	// Return request construction errors immediately.
	if err != nil {
		return nil, fmt.Errorf("build describe request: %w", err)
	}
	c.applyHeaders(req)
	resp, err := c.httpClient.Do(req)
	// Surface network failures directly to the caller.
	if err != nil {
		return nil, fmt.Errorf("loop describe request: %w", err)
	}
	defer resp.Body.Close()

	body, err := io.ReadAll(io.LimitReader(resp.Body, maxFrameBytes))
	// Abort if reading the describe body fails.
	if err != nil {
		return nil, fmt.Errorf("read describe response: %w", err)
	}
	// Reject non-2xx describe responses with body context.
	if resp.StatusCode < 200 || resp.StatusCode >= 300 {
		return nil, fmt.Errorf("loop describe returned HTTP %d: %s", resp.StatusCode, strings.TrimSpace(string(body)))
	}
	return parseDescribeBody(body)
}

// parseDescribeBody accepts either a bare InitializedInfo payload or an initialized Envelope.
func parseDescribeBody(body []byte) (*InitializedInfo, error) {
	var env Envelope
	// Check wrapped envelope form first when "initialized" key is present.
	if err := json.Unmarshal(body, &env); err == nil && env.Initialized != nil {
		return env.Initialized, nil
	}
	var info InitializedInfo
	// Fall back to direct InitializedInfo JSON per Section 2.2 of PROTOCOL.md.
	if err := json.Unmarshal(body, &info); err != nil {
		return nil, fmt.Errorf("decode describe response: %w", err)
	}
	if info.Name == "" && info.Framework == "" {
		return nil, fmt.Errorf("describe response missing loop identity")
	}
	return &info, nil
}

// Health verifies remote loop readiness via the describe endpoint.
func (c *HTTPClient) Health(ctx context.Context) error {
	_, err := c.Describe(ctx)
	return err
}

// Cancel sends POST /harnest/loop/v1/cancel to stop an active remote run.
func (c *HTTPClient) Cancel(ctx context.Context, runID string) error {
	reqID := c.allocID("cancel")
	payload, err := json.Marshal(Envelope{
		V:     ProtocolVersion,
		ID:    reqID,
		Op:    "cancel",
		RunID: runID,
	})
	// Fail early if cancel payload serialization fails.
	if err != nil {
		return fmt.Errorf("encode cancel request: %w", err)
	}
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, c.baseURL+"/harnest/loop/v1/cancel", bytes.NewReader(payload))
	// Return request construction errors immediately.
	if err != nil {
		return fmt.Errorf("build cancel request: %w", err)
	}
	req.Header.Set("Content-Type", "application/json")
	c.applyHeaders(req)

	resp, err := c.httpClient.Do(req)
	// Surface network failures during cancellation.
	if err != nil {
		return fmt.Errorf("loop cancel request: %w", err)
	}
	defer resp.Body.Close()
	// Accept 200 OK and 202 Accepted per Section 2.2 of PROTOCOL.md.
	if resp.StatusCode != http.StatusOK && resp.StatusCode != http.StatusAccepted {
		body, _ := io.ReadAll(io.LimitReader(resp.Body, 4096))
		return fmt.Errorf("loop cancel returned HTTP %d: %s", resp.StatusCode, strings.TrimSpace(string(body)))
	}
	return nil
}

// Run starts a remote loop turn over POST /harnest/loop/v1/run and consumes SSE frames.
func (c *HTTPClient) Run(ctx context.Context, req contract.RunRequest, emit contract.EmitFunc) (contract.RunResult, error) {
	reqID := c.allocID("run")
	meta := runMeta{RunID: defaultRunID(req.RunID, reqID), SessionID: req.SessionID, Principal: req.Principal}
	return c.executeSSE(ctx, "/harnest/loop/v1/run", meta, emit, func(cbURL string, cbToken string) Envelope {
		return buildRunEnvelope(reqID, req, cbURL, cbToken)
	})
}

// Resume continues a suspended remote turn over POST /harnest/loop/v1/resume and consumes SSE frames.
func (c *HTTPClient) Resume(ctx context.Context, req contract.ResumeRequest, emit contract.EmitFunc) (contract.RunResult, error) {
	reqID := c.allocID("resume")
	meta := runMeta{RunID: defaultRunID(req.RunID, reqID), SessionID: req.SessionID, Principal: req.Principal}
	return c.executeSSE(ctx, "/harnest/loop/v1/resume", meta, emit, func(cbURL string, cbToken string) Envelope {
		return buildResumeEnvelope(reqID, req, cbURL, cbToken)
	})
}

// Close satisfies io.Closer for uniform lifecycle management with StdioClient.
func (c *HTTPClient) Close() error {
	return nil
}

// executeSSE opens a streaming POST request, runs an ephemeral callback listener if needed, and reads SSE frames.
func (c *HTTPClient) executeSSE(
	ctx context.Context,
	path string,
	meta runMeta,
	emit contract.EmitFunc,
	makeBody func(cbURL string, cbToken string) Envelope,
) (contract.RunResult, error) {
	var cbURL, cbToken string
	// Expose an authenticated callback listener only when HarnessCallbacks are configured.
	if c.callbacks != nil {
		srv, err := startCallbackServer(ctx, c.callbacks, meta)
		if err != nil {
			return contract.RunResult{Status: contract.StatusFailed}, err
		}
		defer srv.close()
		cbURL = srv.url
		cbToken = srv.token
	}

	bodyBytes, err := json.Marshal(makeBody(cbURL, cbToken))
	// Reject invalid outbound payloads before making the HTTP call.
	if err != nil {
		return contract.RunResult{Status: contract.StatusFailed}, fmt.Errorf("encode SSE request: %w", err)
	}
	httpReq, err := http.NewRequestWithContext(ctx, http.MethodPost, c.baseURL+path, bytes.NewReader(bodyBytes))
	// Surface request construction failures.
	if err != nil {
		return contract.RunResult{Status: contract.StatusFailed}, fmt.Errorf("build SSE request: %w", err)
	}
	httpReq.Header.Set("Content-Type", "application/json")
	httpReq.Header.Set("Accept", "text/event-stream")
	c.applyHeaders(httpReq)

	resp, err := c.httpClient.Do(httpReq)
	// Trigger remote cancel best-effort if the caller canceled the context mid-request.
	if err != nil {
		c.cancelOnContextDone(ctx, meta.RunID)
		return failedHTTPResult(ctx, nil, err), fmt.Errorf("loop SSE request: %w", err)
	}
	defer resp.Body.Close()

	// Reject non-2xx HTTP status codes with response body details.
	if resp.StatusCode < 200 || resp.StatusCode >= 300 {
		errBody, _ := io.ReadAll(io.LimitReader(resp.Body, 4096))
		return contract.RunResult{Status: contract.StatusFailed}, fmt.Errorf("loop SSE returned HTTP %d: %s", resp.StatusCode, strings.TrimSpace(string(errBody)))
	}
	return c.consumeSSEStream(ctx, meta.RunID, resp.Body, emit)
}

// consumeSSEStream parses Server-Sent Events into StreamEvents until a terminal LoopProtocol frame arrives.
func (c *HTTPClient) consumeSSEStream(
	ctx context.Context,
	runID string,
	body io.Reader,
	emit contract.EmitFunc,
) (contract.RunResult, error) {
	stateDelta := make(map[string]any)
	var finalResult contract.RunResult
	var hasTerminal bool

	err := readSSEFrames(body, func(data string) error {
		var env Envelope
		// Fail loudly if the server emits invalid JSON inside an SSE data frame.
		if err := json.Unmarshal([]byte(data), &env); err != nil {
			return fmt.Errorf("decode SSE frame JSON: %w", err)
		}
		// Stop emitting streaming events once the caller context is canceled.
		if env.Event != nil && ctx.Err() == nil {
			emitStreamEvent(env.Event, stateDelta, emit)
		}
		// Stop reading immediately on the first terminal frame so open SSE connections cannot hang.
		if res, done := resultFromEnvelope(env, stateDelta); done {
			finalResult = res
			hasTerminal = true
			return errSSEStop
		}
		return nil
	})
	// Treat the intentional early-stop sentinel as normal terminal completion.
	if errors.Is(err, errSSEStop) {
		err = nil
	}
	// Notify remote loop of cancellation if the SSE read aborted due to context cancellation.
	if err != nil {
		c.cancelOnContextDone(ctx, runID)
		return failedHTTPResult(ctx, stateDelta, err), err
	}
	// Require a terminal done, suspend, or failed frame before returning success.
	if !hasTerminal {
		return failedHTTPResult(ctx, stateDelta, fmt.Errorf("SSE stream ended without terminal frame")), fmt.Errorf("SSE stream ended without terminal frame")
	}
	return finalResult, nil
}

// failedHTTPResult builds a StatusFailed RunResult, tagging context cancellations with code "cancelled".
func failedHTTPResult(ctx context.Context, stateDelta map[string]any, err error) contract.RunResult {
	res := contract.RunResult{
		Status:     contract.StatusFailed,
		StateDelta: cloneStateDelta(stateDelta, nil),
	}
	// Map caller context cancellation or deadline expiry to canonical cancelled error code.
	if ctx.Err() != nil {
		res.ErrorCode = "cancelled"
		res.ErrorMessage = ctx.Err().Error()
		return res
	}
	if err != nil {
		res.ErrorMessage = err.Error()
	}
	return res
}

// cancelOnContextDone issues a best-effort remote cancel when the caller context was canceled.
func (c *HTTPClient) cancelOnContextDone(ctx context.Context, runID string) {
	// Only cancel remotely when the caller context ended and a run_id exists.
	if ctx.Err() == nil || runID == "" {
		return
	}
	cctx, cancel := context.WithTimeout(context.Background(), cancelGrace)
	defer cancel()
	_ = c.Cancel(cctx, runID)
}

// applyHeaders copies configured HTTP headers onto outbound requests.
func (c *HTTPClient) applyHeaders(req *http.Request) {
	for k, v := range c.headers {
		req.Header.Set(k, v)
	}
}

// allocID generates a unique correlation id per outbound HTTP control or turn request.
func (c *HTTPClient) allocID(prefix string) string {
	return fmt.Sprintf("%s-%d", prefix, c.nextID.Add(1))
}

// readSSEFrames reads SSE event blocks from r and calls handler with each non-empty data payload.
func readSSEFrames(r io.Reader, handler func(data string) error) error {
	scanner := bufio.NewScanner(r)
	scanner.Buffer(make([]byte, 64*1024), maxFrameBytes)
	var dataLines []string

	for scanner.Scan() {
		line := strings.TrimSuffix(scanner.Text(), "\r")
		// Dispatch accumulated data lines when a blank event separator line is read.
		if line == "" {
			if err := flushSSEData(&dataLines, handler); err != nil {
				return err
			}
			continue
		}
		// Ignore SSE comment heartbeats and capture data lines.
		if strings.HasPrefix(line, "data:") {
			val := strings.TrimPrefix(line, "data:")
			val = strings.TrimPrefix(val, " ")
			dataLines = append(dataLines, val)
		}
	}
	// Check scanner I/O errors before flushing a trailing event at EOF.
	if err := scanner.Err(); err != nil {
		return err
	}
	return flushSSEData(&dataLines, handler)
}

// flushSSEData joins buffered SSE data lines and invokes handler when non-empty.
func flushSSEData(dataLines *[]string, handler func(data string) error) error {
	// Skip empty heartbeats or event-only lines with no data payload.
	if len(*dataLines) == 0 {
		return nil
	}
	payload := strings.Join(*dataLines, "\n")
	*dataLines = (*dataLines)[:0]
	return handler(payload)
}

// callbackServer hosts an authenticated loopback HTTP endpoint for reverse LoopProtocol callbacks.
type callbackServer struct {
	url   string
	token string
	srv   *http.Server
}

// startCallbackServer binds an authenticated HTTP listener for reverse call/reply frames.
func startCallbackServer(ctx context.Context, callbacks contract.HarnessCallbacks, meta runMeta) (*callbackServer, error) {
	token, err := randomHexToken(16)
	// Fail cleanly if cryptographic randomness is unavailable.
	if err != nil {
		return nil, err
	}
	bindAddr := strings.TrimSpace(os.Getenv(callbackBindEnv))
	// Default to an ephemeral loopback listener when no explicit bind address is configured.
	if bindAddr == "" {
		bindAddr = defaultCallbackBind
	}
	ln, err := net.Listen("tcp", bindAddr)
	// Surface bind errors immediately.
	if err != nil {
		return nil, fmt.Errorf("listen callback server: %w", err)
	}
	mux := http.NewServeMux()
	mux.HandleFunc(callbackPath, newCallbackHTTPHandler(ctx, callbacks, meta, token))
	srv := &http.Server{Handler: mux}
	go func() {
		_ = srv.Serve(ln)
	}()
	return &callbackServer{
		url:   advertisedCallbackURL(ln.Addr().String()),
		token: token,
		srv:   srv,
	}, nil
}

// advertisedCallbackURL returns the callback URL advertised to remote loops, honoring HARNEST_LOOP_CALLBACK_URL.
func advertisedCallbackURL(listenAddr string) string {
	override := strings.TrimRight(strings.TrimSpace(os.Getenv(callbackURLEnv)), "/")
	// Fall back to the bound listener address when no external callback URL override is configured.
	if override == "" {
		return "http://" + listenAddr + callbackPath
	}
	// Avoid duplicating the path suffix if the operator supplied the full endpoint URL.
	if strings.HasSuffix(override, callbackPath) {
		return override
	}
	return override + callbackPath
}

// close shuts down the ephemeral callback server cleanly and force-closes if shutdown times out.
func (s *callbackServer) close() {
	cctx, cancel := context.WithTimeout(context.Background(), shutdownGrace)
	defer cancel()
	// Force-close lingering callback sockets so callers never leak listeners after timeout.
	if err := s.srv.Shutdown(cctx); err != nil {
		_ = s.srv.Close()
	}
}

// newCallbackHTTPHandler returns an http.HandlerFunc that authenticates and dispatches reverse call frames.
func newCallbackHTTPHandler(
	ctx context.Context,
	callbacks contract.HarnessCallbacks,
	meta runMeta,
	token string,
) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		// Reject non-POST requests before parsing bodies.
		if r.Method != http.MethodPost {
			http.Error(w, "method not allowed", http.StatusMethodNotAllowed)
			return
		}
		// Require constant-time bearer token match to prevent unauthorized local calls.
		if !validBearerToken(r.Header.Get("Authorization"), token) {
			http.Error(w, "unauthorized", http.StatusUnauthorized)
			return
		}
		var env Envelope
		// Reject malformed callback frames with 400 Bad Request.
		if err := json.NewDecoder(io.LimitReader(r.Body, maxFrameBytes)).Decode(&env); err != nil || env.Call == nil {
			http.Error(w, "invalid callback frame", http.StatusBadRequest)
			return
		}
		// Combine the HTTP request context and the parent run context so either cancellation aborts callbacks.
		cbCtx, cancel := context.WithCancel(r.Context())
		defer cancel()
		stop := context.AfterFunc(ctx, cancel)
		defer stop()
		reply := dispatchCallback(cbCtx, callbacks, meta, env.Call)
		w.Header().Set("Content-Type", "application/json")
		_ = json.NewEncoder(w).Encode(Envelope{
			V:     ProtocolVersion,
			ID:    env.ID,
			Seq:   env.Seq,
			Reply: &reply,
		})
	}
}

// validBearerToken verifies an Authorization header against the expected bearer token in constant time.
func validBearerToken(header string, expected string) bool {
	const prefix = "Bearer "
	// Reject headers missing the Bearer scheme prefix.
	if !strings.HasPrefix(header, prefix) {
		return false
	}
	actual := strings.TrimPrefix(header, prefix)
	return subtle.ConstantTimeCompare([]byte(actual), []byte(expected)) == 1
}

// randomHexToken generates n random bytes encoded as lowercase hex.
func randomHexToken(n int) (string, error) {
	buf := make([]byte, n)
	// Abort if OS CSPRNG fails to fill the token buffer.
	if _, err := rand.Read(buf); err != nil {
		return "", fmt.Errorf("generate callback token: %w", err)
	}
	return hex.EncodeToString(buf), nil
}
