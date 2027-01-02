// Package mcp implements a native Go MCP JSON-RPC 2.0 client across streamable HTTP, SSE, and stdio transports.
package mcp

import (
	"bufio"
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"os"
	"os/exec"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"time"
)

// HTTPStatusError captures a non-2xx HTTP status and optional WWW-Authenticate challenge from a remote MCP server.
type HTTPStatusError struct {
	StatusCode      int
	WWWAuthenticate string
	Snippet         string
}

// Error formats the upstream HTTP failure cleanly without exposing any request credentials.
func (e *HTTPStatusError) Error() string {
	// Include a trimmed diagnostic snippet when the server returned an error body.
	if e != nil && strings.TrimSpace(e.Snippet) != "" {
		return fmt.Sprintf("mcp http %d: %s", e.StatusCode, strings.TrimSpace(e.Snippet))
	}
	if e == nil {
		return "mcp http error"
	}
	return fmt.Sprintf("mcp http %d", e.StatusCode)
}

// IsUnauthorizedError reports whether err or any wrapped cause represents an HTTP 401 challenge from an MCP server.
func IsUnauthorizedError(err error) bool {
	var httpErr *HTTPStatusError
	return errors.As(err, &httpErr) && httpErr.StatusCode == http.StatusUnauthorized
}

// ExtractWWWAuthenticate extracts the WWW-Authenticate header carried on an HTTPStatusError, if present.
func ExtractWWWAuthenticate(err error) string {
	var httpErr *HTTPStatusError
	// Return the raw challenge header only when an HTTPStatusError is present in the chain.
	if errors.As(err, &httpErr) {
		return strings.TrimSpace(httpErr.WWWAuthenticate)
	}
	return ""
}

// oauthUserContextKey isolates per-user MCP sessions and OAuth credentials on outbound transport contexts.
type oauthUserContextKey struct{}

// WithOAuthUser attaches an authenticated user identifier onto ctx for per-user MCP OAuth execution and session isolation.
func WithOAuthUser(ctx context.Context, userID string) context.Context {
	trimmed := strings.TrimSpace(userID)
	// Leave context unchanged when no user identifier was provided.
	if trimmed == "" {
		return ctx
	}
	return context.WithValue(ctx, oauthUserContextKey{}, trimmed)
}

// oauthUserFromContext reads the user identifier attached via WithOAuthUser, or "" when absent.
func oauthUserFromContext(ctx context.Context) string {
	// Guard against nil contexts passed by tests or background tasks.
	if ctx == nil {
		return ""
	}
	val, _ := ctx.Value(oauthUserContextKey{}).(string)
	return strings.TrimSpace(val)
}

// requestHeadersContextKey attaches per-call HTTP headers injected by before_mcp hooks onto transport requests.
type requestHeadersContextKey struct{}

// WithRequestHeaders returns a context carrying merged per-call HTTP headers for MCP HTTP/SSE transports.
func WithRequestHeaders(ctx context.Context, headers map[string]string) context.Context {
	// Leave context unchanged when no extra headers were supplied.
	if len(headers) == 0 {
		return ctx
	}
	merged := make(map[string]string, len(headers))
	for k, v := range requestHeadersFromContext(ctx) {
		merged[k] = v
	}
	for k, v := range headers {
		if trimmed := strings.TrimSpace(k); trimmed != "" {
			merged[trimmed] = v
		}
	}
	return context.WithValue(ctx, requestHeadersContextKey{}, merged)
}

// requestHeadersFromContext extracts per-call HTTP headers attached via WithRequestHeaders.
func requestHeadersFromContext(ctx context.Context) map[string]string {
	if ctx == nil {
		return nil
	}
	hdrs, _ := ctx.Value(requestHeadersContextKey{}).(map[string]string)
	return hdrs
}

// streamableHTTPTransport speaks MCP Streamable HTTP JSON-RPC over POST requests.
type streamableHTTPTransport struct {
	endpoint     string
	headers      map[string]string
	httpClient   *http.Client
	nextID       atomic.Int64
	mu           sync.Mutex
	sessionID    string
	userSessions map[string]string
}

// newStreamableHTTPTransport creates a streamable HTTP MCP transport.
func newStreamableHTTPTransport(endpoint string, headers map[string]string, hc *http.Client) *streamableHTTPTransport {
	// Fall back to default HTTP client when caller did not provide one.
	if hc == nil {
		hc = &http.Client{}
	}
	return &streamableHTTPTransport{
		endpoint:     endpoint,
		headers:      headers,
		httpClient:   hc,
		userSessions: make(map[string]string),
	}
}

// Call sends a JSON-RPC request via POST and parses either JSON or SSE response frames.
func (t *streamableHTTPTransport) Call(ctx context.Context, method string, params any) (json.RawMessage, error) {
	id := t.nextID.Add(1)
	resp, err := t.sendEnvelope(ctx, rpcRequest{
		JSONRPC: "2.0",
		ID:      id,
		Method:  method,
		Params:  params,
	}, "application/json, text/event-stream")
	// Propagate transport-level errors cleanly.
	if err != nil {
		return nil, err
	}
	defer resp.Body.Close()

	// Route SSE responses to the streaming reader when upstream replies with event-stream.
	if strings.Contains(resp.Header.Get("Content-Type"), "text/event-stream") {
		return readStreamableSSEResponse(resp.Body, id)
	}
	raw, err := io.ReadAll(resp.Body)
	if err != nil {
		return nil, fmt.Errorf("read mcp http response: %w", err)
	}
	return decodeRPCResult(raw)
}

// Notify sends a JSON-RPC notification without expecting a result payload.
func (t *streamableHTTPTransport) Notify(ctx context.Context, method string, params any) error {
	resp, err := t.sendEnvelope(ctx, rpcRequest{
		JSONRPC: "2.0",
		Method:  method,
		Params:  params,
	}, "application/json, text/event-stream")
	if err != nil {
		return err
	}
	_ = resp.Body.Close()
	return nil
}

// Close is a no-op for stateless/session-header streamable HTTP transports.
func (t *streamableHTTPTransport) Close() error {
	return nil
}

// sendEnvelope serializes and POSTs one JSON-RPC envelope while tracking Mcp-Session-Id.
func (t *streamableHTTPTransport) sendEnvelope(ctx context.Context, env rpcRequest, accept string) (*http.Response, error) {
	body, err := json.Marshal(env)
	if err != nil {
		return nil, err
	}
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, t.endpoint, bytes.NewReader(body))
	if err != nil {
		return nil, err
	}
	t.applyHeaders(ctx, req, accept)
	// Overlay per-call headers injected by before_mcp hooks or OAuth onto this outbound MCP request.
	for k, v := range requestHeadersFromContext(ctx) {
		req.Header.Set(k, v)
	}
	resp, err := t.httpClient.Do(req)
	if err != nil {
		return nil, err
	}
	// Reject non-2xx responses with structured status and WWW-Authenticate metadata for OAuth handling.
	if resp.StatusCode < 200 || resp.StatusCode >= 300 {
		snippet, _ := io.ReadAll(io.LimitReader(resp.Body, 1024))
		_ = resp.Body.Close()
		return nil, &HTTPStatusError{
			StatusCode:      resp.StatusCode,
			WWWAuthenticate: resp.Header.Get("WWW-Authenticate"),
			Snippet:         strings.TrimSpace(string(snippet)),
		}
	}
	if sid := resp.Header.Get("Mcp-Session-Id"); sid != "" {
		t.storeSessionID(ctx, sid)
	}
	return resp, nil
}

// storeSessionID persists Mcp-Session-Id per OAuth user when user-scoped, preventing cross-user session leakage.
func (t *streamableHTTPTransport) storeSessionID(ctx context.Context, sid string) {
	t.mu.Lock()
	defer t.mu.Unlock()
	// Key server sessions strictly by userID when executing an OAuth-scoped request.
	if userID := oauthUserFromContext(ctx); userID != "" {
		t.userSessions[userID] = sid
		return
	}
	t.sessionID = sid
}

// loadSessionID retrieves the Mcp-Session-Id matching the active OAuth user or the shared anonymous slot.
func (t *streamableHTTPTransport) loadSessionID(ctx context.Context) string {
	t.mu.Lock()
	defer t.mu.Unlock()
	// Never return another user's or anonymous session ID when executing under an explicit OAuth user.
	if userID := oauthUserFromContext(ctx); userID != "" {
		return t.userSessions[userID]
	}
	return t.sessionID
}

// clearUserSession forgets any cached Mcp-Session-Id for userID when the user disconnects or rotates auth.
func (t *streamableHTTPTransport) clearUserSession(userID string) {
	// Skip blank user identifiers defensively.
	if strings.TrimSpace(userID) == "" {
		return
	}
	t.mu.Lock()
	delete(t.userSessions, strings.TrimSpace(userID))
	t.mu.Unlock()
}

// applyHeaders attaches Content-Type, Accept, custom headers, and active session ID.
func (t *streamableHTTPTransport) applyHeaders(ctx context.Context, req *http.Request, accept string) {
	req.Header.Set("Content-Type", "application/json")
	req.Header.Set("Accept", accept)
	for k, v := range t.headers {
		req.Header.Set(k, v)
	}
	// Propagate server-issued MCP session ID scoped to the current user across subsequent requests.
	if sid := t.loadSessionID(ctx); sid != "" {
		req.Header.Set("Mcp-Session-Id", sid)
	}
}

// readStreamableSSEResponse scans an SSE response stream for the JSON-RPC frame matching id.
func readStreamableSSEResponse(r io.Reader, id int64) (json.RawMessage, error) {
	targetID := strconv.FormatInt(id, 10)
	var result json.RawMessage
	var found bool
	err := scanSSEFrames(r, func(eventName, data string) error {
		// Ignore non-JSON or empty frames unless they carry a matching JSON-RPC envelope.
		var msg rpcResponse
		if err := json.Unmarshal([]byte(data), &msg); err != nil {
			return nil
		}
		// Ignore server-initiated JSON-RPC requests/notifications that share numeric IDs.
		if msg.Method != "" {
			return nil
		}
		if strings.Trim(string(msg.ID), `" `) != targetID {
			return nil
		}
		res, err := extractRPCResponse(&msg)
		if err != nil {
			return err
		}
		result = res
		found = true
		return errStopScan
	})
	if err != nil && err != errStopScan {
		return nil, err
	}
	if !found {
		return nil, fmt.Errorf("mcp sse stream ended without response for id %d", id)
	}
	return result, nil
}

// errStopScan signals early termination from scanSSEFrames when a target response arrives.
var errStopScan = fmt.Errorf("stop sse scan")

// scanSSEFrames parses SSE event/data lines and invokes handler per non-empty frame.
func scanSSEFrames(r io.Reader, handler func(eventName, data string) error) error {
	scanner := bufio.NewScanner(r)
	scanner.Buffer(make([]byte, 16*1024), 4*1024*1024)
	var eventName string
	var dataLines []string
	for scanner.Scan() {
		line := scanner.Text()
		if line == "" {
			if err := flushSSE(&eventName, &dataLines, handler); err != nil {
				return err
			}
			continue
		}
		collectSSELine(line, &eventName, &dataLines)
	}
	if err := scanner.Err(); err != nil {
		return err
	}
	return flushSSE(&eventName, &dataLines, handler)
}

// collectSSELine updates eventName or appends data lines from one SSE text line.
func collectSSELine(line string, eventName *string, dataLines *[]string) {
	if strings.HasPrefix(line, ":") {
		return
	}
	if strings.HasPrefix(line, "event:") {
		*eventName = strings.TrimSpace(strings.TrimPrefix(line, "event:"))
		return
	}
	if strings.HasPrefix(line, "data:") {
		val := strings.TrimPrefix(line, "data:")
		*dataLines = append(*dataLines, strings.TrimPrefix(val, " "))
	}
}

// flushSSE delivers a completed SSE frame when data lines were accumulated.
func flushSSE(eventName *string, dataLines *[]string, handler func(string, string) error) error {
	if len(*dataLines) == 0 {
		*eventName = ""
		return nil
	}
	ev := *eventName
	data := strings.Join(*dataLines, "\n")
	*eventName = ""
	*dataLines = (*dataLines)[:0]
	return handler(ev, data)
}

// decodeRPCResult parses a standalone JSON-RPC response payload.
func decodeRPCResult(raw []byte) (json.RawMessage, error) {
	var msg rpcResponse
	if err := json.Unmarshal(raw, &msg); err != nil {
		return nil, fmt.Errorf("decode mcp rpc response: %w", err)
	}
	return extractRPCResponse(&msg)
}

// extractRPCResponse returns the Result field or converts rpcError into a Go error.
func extractRPCResponse(msg *rpcResponse) (json.RawMessage, error) {
	if msg.Error != nil {
		return nil, msg.Error
	}
	return msg.Result, nil
}

// sseTransport connects to legacy MCP HTTP+SSE servers (GET stream + POST message endpoint).
type sseTransport struct {
	sseURL     string
	postURL    string
	headers    map[string]string
	httpClient *http.Client
	nextID     atomic.Int64
	ready      chan struct{}
	readyOnce  sync.Once
	initErr    error
	cancel     context.CancelFunc
	respBody   io.ReadCloser

	mu       sync.Mutex
	waiters  map[string]chan rpcResponse
	onNotify func(method string, params json.RawMessage)
	closed   bool
}

// SetNotificationHandler registers a callback invoked on server-initiated JSON-RPC notifications over SSE.
func (t *sseTransport) SetNotificationHandler(fn func(method string, params json.RawMessage)) {
	t.mu.Lock()
	t.onNotify = fn
	t.mu.Unlock()
}

// isClosed reports whether the SSE stream read loop has exited or Close has been called.
func (t *sseTransport) isClosed() bool {
	t.mu.Lock()
	closed := t.closed
	t.mu.Unlock()
	return closed
}

// dialSSETransport opens the SSE event stream with optional read timeout and waits for the endpoint event.
func dialSSETransport(ctx context.Context, sseURL string, headers map[string]string, hc *http.Client, readTimeout time.Duration) (*sseTransport, error) {
	if hc == nil {
		hc = &http.Client{}
	}
	// Shallow-copy http.Client so SSE readTimeout overrides only the GET stream connection.
	streamClient := *hc
	streamClient.Timeout = readTimeout
	streamCtx, cancel := context.WithCancel(context.Background())
	req, err := http.NewRequestWithContext(streamCtx, http.MethodGet, sseURL, nil)
	if err != nil {
		cancel()
		return nil, err
	}
	req.Header.Set("Accept", "text/event-stream")
	for k, v := range headers {
		req.Header.Set(k, v)
	}
	// Overlay per-call headers (such as user OAuth Bearer tokens) onto the initial SSE stream GET.
	for k, v := range requestHeadersFromContext(ctx) {
		req.Header.Set(k, v)
	}
	resp, err := streamClient.Do(req)
	if err != nil {
		cancel()
		return nil, err
	}
	// Return structured HTTPStatusError so 401 challenges and WWW-Authenticate headers trigger OAuth discovery.
	if resp.StatusCode < 200 || resp.StatusCode >= 300 {
		snippet, _ := io.ReadAll(io.LimitReader(resp.Body, 1024))
		_ = resp.Body.Close()
		cancel()
		return nil, &HTTPStatusError{
			StatusCode:      resp.StatusCode,
			WWWAuthenticate: resp.Header.Get("WWW-Authenticate"),
			Snippet:         strings.TrimSpace(string(snippet)),
		}
	}
	tr := &sseTransport{
		sseURL:     sseURL,
		headers:    headers,
		httpClient: hc,
		ready:      make(chan struct{}),
		cancel:     cancel,
		respBody:   resp.Body,
		waiters:    make(map[string]chan rpcResponse),
	}
	go tr.readLoop(resp.Body)
	if err := tr.waitEndpoint(ctx); err != nil {
		_ = tr.Close()
		return nil, err
	}
	return tr, nil
}

// waitEndpoint blocks until the server emits the POST endpoint event or ctx expires.
func (t *sseTransport) waitEndpoint(ctx context.Context) error {
	select {
	case <-t.ready:
		return t.initErr
	case <-ctx.Done():
		return ctx.Err()
	}
}

// readLoop reads SSE events from the open GET stream and fails pending waiters on disconnect.
func (t *sseTransport) readLoop(r io.Reader) {
	err := scanSSEFrames(r, t.handleSSEEvent)
	// Signal readiness with error if the stream closed before sending an endpoint event.
	t.readyOnce.Do(func() {
		if err != nil {
			t.initErr = err
		} else {
			t.initErr = fmt.Errorf("mcp sse closed before endpoint event")
		}
		close(t.ready)
	})
	t.failAllWaiters()
}

// failAllWaiters marks the SSE transport closed and unblocks any pending RPC callers.
func (t *sseTransport) failAllWaiters() {
	t.mu.Lock()
	t.closed = true
	for key, ch := range t.waiters {
		ch <- rpcResponse{Error: &rpcError{Code: -32000, Message: "mcp sse stream closed"}}
		delete(t.waiters, key)
	}
	t.mu.Unlock()
}

// handleSSEEvent processes either endpoint discovery or incoming JSON-RPC response frames.
func (t *sseTransport) handleSSEEvent(eventName, data string) error {
	// Resolve relative or absolute POST endpoint announced by the server.
	if eventName == "endpoint" {
		resolved, err := resolveEndpointURL(t.sseURL, strings.TrimSpace(data))
		t.readyOnce.Do(func() {
			t.postURL = resolved
			t.initErr = err
			close(t.ready)
		})
		return nil
	}
	var msg rpcResponse
	if err := json.Unmarshal([]byte(data), &msg); err != nil {
		return nil
	}
	// Dispatch server-initiated notifications (e.g. notifications/resources/updated) without colliding with RPC IDs.
	if msg.Method != "" {
		t.mu.Lock()
		fn := t.onNotify
		t.mu.Unlock()
		if fn != nil {
			fn(msg.Method, msg.Params)
		}
		return nil
	}
	key := strings.Trim(string(msg.ID), `" `)
	t.mu.Lock()
	ch, ok := t.waiters[key]
	if ok {
		delete(t.waiters, key)
	}
	t.mu.Unlock()
	if ok {
		ch <- msg
	}
	return nil
}

// resolveEndpointURL resolves a possibly-relative MCP endpoint path against the SSE stream URL.
func resolveEndpointURL(baseRaw, relRaw string) (string, error) {
	base, err := url.Parse(baseRaw)
	if err != nil {
		return "", err
	}
	rel, err := url.Parse(relRaw)
	if err != nil {
		return "", err
	}
	return base.ResolveReference(rel).String(), nil
}

// Call posts a JSON-RPC request to the discovered endpoint and awaits the matching SSE response.
func (t *sseTransport) Call(ctx context.Context, method string, params any) (json.RawMessage, error) {
	id := t.nextID.Add(1)
	key := strconv.FormatInt(id, 10)
	ch := make(chan rpcResponse, 1)

	t.mu.Lock()
	if t.closed {
		t.mu.Unlock()
		return nil, fmt.Errorf("mcp sse transport is closed")
	}
	t.waiters[key] = ch
	t.mu.Unlock()

	if err := t.postJSON(ctx, rpcRequest{JSONRPC: "2.0", ID: id, Method: method, Params: params}); err != nil {
		t.mu.Lock()
		delete(t.waiters, key)
		t.mu.Unlock()
		return nil, err
	}
	select {
	case msg := <-ch:
		return extractRPCResponse(&msg)
	case <-ctx.Done():
		t.mu.Lock()
		delete(t.waiters, key)
		t.mu.Unlock()
		return nil, ctx.Err()
	}
}

// Notify posts a JSON-RPC notification to the discovered SSE POST endpoint.
func (t *sseTransport) Notify(ctx context.Context, method string, params any) error {
	return t.postJSON(ctx, rpcRequest{JSONRPC: "2.0", Method: method, Params: params})
}

// postJSON sends a JSON-RPC payload to the SSE server's message endpoint.
func (t *sseTransport) postJSON(ctx context.Context, env rpcRequest) error {
	body, err := json.Marshal(env)
	if err != nil {
		return err
	}
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, t.postURL, bytes.NewReader(body))
	if err != nil {
		return err
	}
	req.Header.Set("Content-Type", "application/json")
	for k, v := range t.headers {
		req.Header.Set(k, v)
	}
	// Overlay per-call headers injected by before_mcp hooks onto SSE POST requests.
	for k, v := range requestHeadersFromContext(ctx) {
		req.Header.Set(k, v)
	}
	resp, err := t.httpClient.Do(req)
	if err != nil {
		return err
	}
	defer resp.Body.Close()
	// Return structured HTTPStatusError so 401 replies during SSE POST calls trigger token refresh/re-auth.
	if resp.StatusCode < 200 || resp.StatusCode >= 300 {
		snippet, _ := io.ReadAll(io.LimitReader(resp.Body, 1024))
		return &HTTPStatusError{
			StatusCode:      resp.StatusCode,
			WWWAuthenticate: resp.Header.Get("WWW-Authenticate"),
			Snippet:         strings.TrimSpace(string(snippet)),
		}
	}
	return nil
}

// Close shuts down the background SSE stream and unblocks any pending callers.
func (t *sseTransport) Close() error {
	t.failAllWaiters()
	if t.cancel != nil {
		t.cancel()
	}
	if t.respBody != nil {
		return t.respBody.Close()
	}
	return nil
}

// stdioTransport communicates with a local MCP subprocess using newline-delimited JSON-RPC over stdin/stdout.
type stdioTransport struct {
	cmd       *exec.Cmd
	stdin     io.WriteCloser
	writeMu   sync.Mutex
	nextID    atomic.Int64
	readDone  chan struct{}
	closeOnce sync.Once

	mu       sync.Mutex
	waiters  map[string]chan rpcResponse
	onNotify func(method string, params json.RawMessage)
	closed   bool
}

// SetNotificationHandler registers a callback invoked on server-initiated JSON-RPC notifications over stdio.
func (t *stdioTransport) SetNotificationHandler(fn func(method string, params json.RawMessage)) {
	t.mu.Lock()
	t.onNotify = fn
	t.mu.Unlock()
}

// startStdioTransport spawns the configured MCP server subprocess and begins reading stdout frames.
func startStdioTransport(command []string, cwd string, env map[string]string) (*stdioTransport, error) {
	cmd := exec.Command(command[0], command[1:]...)
	// Honor optional working directory declared in MCPServerSpec.Cwd.
	if cwd != "" {
		cmd.Dir = cwd
	}
	// Inherit host environment and layer explicit server-specific overrides on top.
	if len(env) > 0 {
		merged := os.Environ()
		for k, v := range env {
			merged = append(merged, k+"="+v)
		}
		cmd.Env = merged
	}
	stdin, err := cmd.StdinPipe()
	if err != nil {
		return nil, fmt.Errorf("mcp stdio stdin pipe: %w", err)
	}
	stdout, err := cmd.StdoutPipe()
	if err != nil {
		_ = stdin.Close()
		return nil, fmt.Errorf("mcp stdio stdout pipe: %w", err)
	}
	if err := cmd.Start(); err != nil {
		_ = stdin.Close()
		_ = stdout.Close()
		return nil, fmt.Errorf("start mcp stdio command %q: %w", command[0], err)
	}
	tr := &stdioTransport{
		cmd:      cmd,
		stdin:    stdin,
		readDone: make(chan struct{}),
		waiters:  make(map[string]chan rpcResponse),
	}
	go tr.readLoop(stdout)
	return tr, nil
}

// readLoop reads newline-delimited JSON-RPC frames from subprocess stdout.
func (t *stdioTransport) readLoop(stdout io.Reader) {
	defer close(t.readDone)
	scanner := bufio.NewScanner(stdout)
	scanner.Buffer(make([]byte, 16*1024), 4*1024*1024)
	for scanner.Scan() {
		line := strings.TrimSpace(scanner.Text())
		if line == "" {
			continue
		}
		var msg rpcResponse
		if err := json.Unmarshal([]byte(line), &msg); err != nil {
			continue
		}
		// Dispatch server-initiated notifications without hijacking pending RPC waiters.
		if msg.Method != "" {
			t.mu.Lock()
			fn := t.onNotify
			t.mu.Unlock()
			if fn != nil {
				fn(msg.Method, msg.Params)
			}
			continue
		}
		key := strings.Trim(string(msg.ID), `" `)
		t.mu.Lock()
		ch, ok := t.waiters[key]
		if ok {
			delete(t.waiters, key)
		}
		t.mu.Unlock()
		if ok {
			ch <- msg
		}
	}
	t.failAllWaiters()
}

// failAllWaiters unblocks pending callers with an EOF error when the stdio process exits.
func (t *stdioTransport) failAllWaiters() {
	t.mu.Lock()
	t.closed = true
	for key, ch := range t.waiters {
		ch <- rpcResponse{Error: &rpcError{Code: -32000, Message: "mcp stdio process closed"}}
		delete(t.waiters, key)
	}
	t.mu.Unlock()
}

// Call writes a JSON-RPC request line to stdin and waits for the matching stdout response.
func (t *stdioTransport) Call(ctx context.Context, method string, params any) (json.RawMessage, error) {
	id := t.nextID.Add(1)
	key := strconv.FormatInt(id, 10)
	ch := make(chan rpcResponse, 1)

	if err := t.registerWaiter(key, ch); err != nil {
		return nil, err
	}
	if err := t.writeLine(rpcRequest{JSONRPC: "2.0", ID: id, Method: method, Params: params}); err != nil {
		t.removeWaiter(key)
		return nil, err
	}
	select {
	case msg := <-ch:
		return extractRPCResponse(&msg)
	case <-ctx.Done():
		t.removeWaiter(key)
		return nil, ctx.Err()
	}
}

// registerWaiter adds a response channel unless the stdio stream already closed.
func (t *stdioTransport) registerWaiter(key string, ch chan rpcResponse) error {
	t.mu.Lock()
	defer t.mu.Unlock()
	if t.closed {
		return fmt.Errorf("mcp stdio transport is closed")
	}
	t.waiters[key] = ch
	return nil
}

// removeWaiter cleans up a waiter channel when a call aborts early.
func (t *stdioTransport) removeWaiter(key string) {
	t.mu.Lock()
	delete(t.waiters, key)
	t.mu.Unlock()
}

// Notify writes a JSON-RPC notification line to subprocess stdin.
func (t *stdioTransport) Notify(_ context.Context, method string, params any) error {
	return t.writeLine(rpcRequest{JSONRPC: "2.0", Method: method, Params: params})
}

// writeLine serializes one JSON-RPC envelope followed by a newline under writeMu.
func (t *stdioTransport) writeLine(env rpcRequest) error {
	line, err := json.Marshal(env)
	if err != nil {
		return err
	}
	t.writeMu.Lock()
	defer t.writeMu.Unlock()
	if _, err := t.stdin.Write(append(line, '\n')); err != nil {
		return err
	}
	return nil
}

// Close closes stdin safely, drains stdout reader, and waits for the MCP child process to terminate once.
func (t *stdioTransport) Close() error {
	t.closeOnce.Do(func() {
		t.failAllWaiters()
		t.writeMu.Lock()
		_ = t.stdin.Close()
		t.writeMu.Unlock()
		if t.cmd.Process != nil {
			_ = t.cmd.Process.Kill()
		}
		// Wait for readLoop to finish reading stdout before cmd.Wait closes the pipe.
		if t.readDone != nil {
			<-t.readDone
		}
		_ = t.cmd.Wait()
	})
	return nil
}
