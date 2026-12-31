// Pure-stdlib A2A client, result/update projections, and RemoteAgent tool/graph-node helpers for Harnest by Fused.
package harnest

import (
	"bufio"
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/url"
	"strings"
	"time"

	"github.com/usefused/harnest/sdk/go/internal/unit"
)

const defaultA2ATimeout = 300 * time.Second

// A2AResult is the portable projection of a direct A2A message or tracked remote task.
type A2AResult struct {
	Text      string `json:"text"`
	Data      any    `json:"data,omitempty"`
	ContextID string `json:"contextId,omitempty"`
	TaskID    string `json:"taskId,omitempty"`
	State     string `json:"state"`
}

// Terminal reports whether the remote A2A interaction reached a final state.
func (r A2AResult) Terminal() bool {
	switch r.State {
	case "completed", "failed", "canceled", "rejected":
		return true
	default:
		return false
	}
}

// AsMap returns the portable JSON-friendly projection matching Python's A2AResult.as_dict().
func (r A2AResult) AsMap() map[string]any {
	return map[string]any{
		"text":      r.Text,
		"data":      r.Data,
		"contextId": r.ContextID,
		"taskId":    r.TaskID,
		"state":     r.State,
	}
}

// A2AUpdate represents one normalized streaming status or output update from an A2A endpoint.
type A2AUpdate struct {
	Kind      string `json:"kind"`
	TaskID    string `json:"taskId,omitempty"`
	ContextID string `json:"contextId,omitempty"`
	State     string `json:"state,omitempty"`
	Text      string `json:"text,omitempty"`
	Data      any    `json:"data,omitempty"`
}

// A2AClientOption configures optional transport, timeout, and host-allowlist rules on A2AClient.
type A2AClientOption func(*A2AClient)

// WithA2AHTTPClient overrides the default stdlib HTTP client used by A2AClient.
func WithA2AHTTPClient(hc *http.Client) A2AClientOption {
	return func(c *A2AClient) {
		// Retain default client when caller passes nil defensively.
		if hc != nil {
			c.httpClient = hc
		}
	}
}

// WithA2ATimeout sets the request timeout on A2AClient.
func WithA2ATimeout(timeout time.Duration) A2AClientOption {
	return func(c *A2AClient) {
		// Apply positive timeout bounds only.
		if timeout > 0 {
			c.timeout = timeout
		}
	}
}

// WithA2AHeaders attaches static outbound HTTP headers to every A2A request.
func WithA2AHeaders(headers map[string]string) A2AClientOption {
	return func(c *A2AClient) {
		c.headers = cloneStringMap(headers)
	}
}

// WithA2AAllowedHosts restricts outbound A2A calls to the specified hostnames.
func WithA2AAllowedHosts(hosts ...string) A2AClientOption {
	return func(c *A2AClient) {
		c.allowedHosts = appendUniqueNonEmpty(nil, hosts...)
	}
}

// WithA2AAllowInsecure permits plain HTTP URLs for non-loopback development endpoints.
func WithA2AAllowInsecure(allow bool) A2AClientOption {
	return func(c *A2AClient) {
		c.allowInsecure = allow
	}
}

// A2ASendRequest carries message content and optional correlation IDs for A2AClient.Send or SendStream.
type A2ASendRequest struct {
	Input     any            `json:"input"`
	ContextID string         `json:"context_id,omitempty"`
	TaskID    string         `json:"task_id,omitempty"`
	Metadata  map[string]any `json:"metadata,omitempty"`
	Token     string         `json:"-"`
}

// A2AClient speaks JSON-RPC 2.0 / SSE over HTTP to remote A2A agents using pure Go stdlib.
type A2AClient struct {
	endpoint      string
	httpClient    *http.Client
	timeout       time.Duration
	headers       map[string]string
	allowedHosts  []string
	allowInsecure bool
}

// NewA2AClient validates endpoint policy and constructs an A2AClient.
func NewA2AClient(endpoint string, opts ...A2AClientOption) (*A2AClient, error) {
	client := &A2AClient{
		endpoint: strings.TrimSpace(endpoint),
		timeout:  defaultA2ATimeout,
	}
	for _, opt := range opts {
		// Ignore nil functional options safely.
		if opt != nil {
			opt(client)
		}
	}
	// Reject invalid schemes or disallowed hosts before making network calls.
	if err := validateA2AURL(client.endpoint, client.allowInsecure, client.allowedHosts); err != nil {
		return nil, err
	}
	// Initialize a bounded stdlib HTTP client when no custom client was supplied.
	if client.httpClient == nil {
		client.httpClient = &http.Client{Timeout: client.timeout}
	}
	return client, nil
}

// Send dispatches a synchronous A2A message/send request and returns its portable A2AResult.
func (c *A2AClient) Send(ctx context.Context, req A2ASendRequest) (A2AResult, error) {
	// Reject nil client receivers explicitly.
	if c == nil {
		return A2AResult{}, errors.New("harnest: a2a client is nil")
	}
	payload := buildA2ARPC("message/send", req)
	resp, err := c.postJSON(ctx, payload, req.Token, "application/json")
	// Propagate transport or HTTP errors directly.
	if err != nil {
		return A2AResult{}, err
	}
	defer resp.Body.Close()
	return decodeA2AResponseBody(resp)
}

// SendStream dispatches a streaming A2A message/stream call, invoking onUpdate per SSE frame.
func (c *A2AClient) SendStream(ctx context.Context, req A2ASendRequest, onUpdate func(A2AUpdate)) (A2AResult, error) {
	// Reject nil client receivers explicitly.
	if c == nil {
		return A2AResult{}, errors.New("harnest: a2a client is nil")
	}
	payload := buildA2ARPC("message/stream", req)
	resp, err := c.postJSON(ctx, payload, req.Token, "text/event-stream")
	// Propagate transport or HTTP errors directly.
	if err != nil {
		return A2AResult{}, err
	}
	defer resp.Body.Close()
	// Fail immediately on non-2xx streaming responses.
	if resp.StatusCode >= 400 {
		raw, _ := io.ReadAll(io.LimitReader(resp.Body, 4096))
		return A2AResult{}, fmt.Errorf("harnest: a2a stream HTTP %d: %s", resp.StatusCode, strings.TrimSpace(string(raw)))
	}
	// Fall back to single JSON decoding when the endpoint answers with application/json instead of SSE.
	if strings.Contains(resp.Header.Get("Content-Type"), "application/json") {
		return decodeA2AResponseBody(resp)
	}
	return readA2ASSEStream(resp.Body, onUpdate)
}

// a2aWellKnownBases returns candidate base URLs for agent-card discovery, preferring origin root over sub-paths like /a2a.
func a2aWellKnownBases(endpoint string) []string {
	trimmed := strings.TrimRight(strings.TrimSpace(endpoint), "/")
	// Fall back directly when the endpoint cannot be parsed as an absolute HTTP(S) URL.
	parsed, err := url.Parse(trimmed)
	if err != nil || parsed.Scheme == "" || parsed.Host == "" {
		return []string{trimmed}
	}
	origin := parsed.Scheme + "://" + parsed.Host
	// Try the origin root first per RFC 8615 / A2A well-known discovery, then keep the full endpoint path as a fallback.
	if origin != trimmed {
		return []string{origin, trimmed}
	}
	return []string{trimmed}
}

// Connect fetches the remote A2A agent card from /.well-known/agent-card.json (falling back to /.well-known/agent.json).
func (c *A2AClient) Connect(ctx context.Context, token string) (map[string]any, error) {
	// Reject nil client receivers explicitly.
	if c == nil {
		return nil, errors.New("harnest: a2a client is nil")
	}
	var lastErr error
	for _, base := range a2aWellKnownBases(c.endpoint) {
		for _, suffix := range []string{"/.well-known/agent-card.json", "/.well-known/agent.json"} {
			card, err := c.fetchAgentCard(ctx, base+suffix, token)
			if err == nil {
				return card, nil
			}
			lastErr = err
		}
	}
	return nil, lastErr
}

// fetchAgentCard performs an authenticated GET for a single well-known A2A agent card URL.
func (c *A2AClient) fetchAgentCard(ctx context.Context, cardURL, token string) (map[string]any, error) {
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, cardURL, nil)
	if err != nil {
		return nil, err
	}
	req.Header.Set("Accept", "application/json")
	for k, v := range c.headers {
		req.Header.Set(k, v)
	}
	if trimmed := strings.TrimSpace(token); trimmed != "" {
		req.Header.Set("Authorization", "Bearer "+trimmed)
	}
	resp, err := c.httpClient.Do(req)
	if err != nil {
		return nil, err
	}
	defer resp.Body.Close()
	raw, err := io.ReadAll(io.LimitReader(resp.Body, 4<<20))
	if err != nil {
		return nil, err
	}
	if resp.StatusCode >= 400 {
		return nil, fmt.Errorf("harnest: a2a agent card HTTP %d: %s", resp.StatusCode, strings.TrimSpace(string(raw)))
	}
	var card map[string]any
	if err := json.Unmarshal(raw, &card); err != nil {
		return nil, fmt.Errorf("harnest: decode a2a agent card: %w", err)
	}
	return card, nil
}

// GetTask retrieves the current status and output of a remote A2A task by taskID.
func (c *A2AClient) GetTask(ctx context.Context, taskID, token string) (A2AResult, error) {
	trimmed := strings.TrimSpace(taskID)
	// Reject blank task IDs before sending network traffic.
	if c == nil || trimmed == "" {
		return A2AResult{}, errors.New("harnest: a2a get task requires a valid client and taskID")
	}
	payload := map[string]any{
		"jsonrpc": "2.0",
		"id":      "1",
		"method":  "tasks/get",
		"params":  map[string]any{"id": trimmed},
	}
	resp, err := c.postJSON(ctx, payload, token, "application/json")
	if err != nil {
		return A2AResult{}, err
	}
	defer resp.Body.Close()
	return decodeA2AResponseBody(resp)
}

// ListTasks retrieves remote A2A tasks filtered by optional contextID and limit.
func (c *A2AClient) ListTasks(ctx context.Context, contextID, token string, limit int) ([]A2AResult, error) {
	// Reject nil client receivers explicitly.
	if c == nil {
		return nil, errors.New("harnest: a2a client is nil")
	}
	params := map[string]any{}
	if strings.TrimSpace(contextID) != "" {
		params["contextId"] = strings.TrimSpace(contextID)
	}
	if limit > 0 {
		params["limit"] = limit
	}
	payload := map[string]any{"jsonrpc": "2.0", "id": "1", "method": "tasks/list", "params": params}
	resp, err := c.postJSON(ctx, payload, token, "application/json")
	if err != nil {
		return nil, err
	}
	defer resp.Body.Close()
	raw, err := io.ReadAll(io.LimitReader(resp.Body, 8<<20))
	if err != nil {
		return nil, err
	}
	if resp.StatusCode >= 400 {
		return nil, fmt.Errorf("harnest: a2a HTTP %d: %s", resp.StatusCode, strings.TrimSpace(string(raw)))
	}
	return parseA2ATaskList(raw)
}

// parseA2ATaskList extracts a slice of A2AResult items from a JSON-RPC tasks/list response.
func parseA2ATaskList(raw []byte) ([]A2AResult, error) {
	var env struct {
		Result any `json:"result"`
		Error  *struct {
			Message string `json:"message"`
		} `json:"error"`
	}
	if err := json.Unmarshal(raw, &env); err != nil {
		return nil, fmt.Errorf("harnest: decode a2a tasks/list: %w", err)
	}
	if env.Error != nil {
		return nil, fmt.Errorf("harnest: a2a error: %s", env.Error.Message)
	}
	items := extractTaskListSlice(env.Result)
	out := make([]A2AResult, 0, len(items))
	for _, item := range items {
		if m, ok := item.(map[string]any); ok {
			out = append(out, extractA2AResult(m))
		}
	}
	return out, nil
}

// extractTaskListSlice accepts either a JSON array or an object wrapping {"tasks": [...]}.
func extractTaskListSlice(raw any) []any {
	if arr, ok := raw.([]any); ok {
		return arr
	}
	if obj, ok := raw.(map[string]any); ok {
		if tasks, isArr := obj["tasks"].([]any); isArr {
			return tasks
		}
	}
	return nil
}

// Subscribe streams ongoing updates for an existing remote A2A task via tasks/resubscribe.
func (c *A2AClient) Subscribe(ctx context.Context, taskID, token string, onUpdate func(A2AUpdate)) (A2AResult, error) {
	trimmed := strings.TrimSpace(taskID)
	// Reject blank task IDs before opening an SSE stream.
	if c == nil || trimmed == "" {
		return A2AResult{}, errors.New("harnest: a2a subscribe requires a valid client and taskID")
	}
	payload := map[string]any{
		"jsonrpc": "2.0",
		"id":      "1",
		"method":  "tasks/resubscribe",
		"params":  map[string]any{"id": trimmed},
	}
	resp, err := c.postJSON(ctx, payload, token, "text/event-stream")
	if err != nil {
		return A2AResult{}, err
	}
	defer resp.Body.Close()
	if resp.StatusCode >= 400 {
		raw, _ := io.ReadAll(io.LimitReader(resp.Body, 4096))
		return A2AResult{}, fmt.Errorf("harnest: a2a subscribe HTTP %d: %s", resp.StatusCode, strings.TrimSpace(string(raw)))
	}
	if strings.Contains(resp.Header.Get("Content-Type"), "application/json") {
		return decodeA2AResponseBody(resp)
	}
	return readA2ASSEStream(resp.Body, onUpdate)
}

// Close releases idle HTTP connections held by A2AClient.
func (c *A2AClient) Close() error {
	// Guard against nil clients or custom nil transports.
	if c == nil || c.httpClient == nil {
		return nil
	}
	c.httpClient.CloseIdleConnections()
	return nil
}

// Cancel requests cancellation of an active remote A2A task by taskID.
func (c *A2AClient) Cancel(ctx context.Context, taskID, token string) error {
	trimmed := strings.TrimSpace(taskID)
	// Reject blank task IDs before sending network traffic.
	if c == nil || trimmed == "" {
		return errors.New("harnest: a2a cancel requires a valid client and taskID")
	}
	payload := map[string]any{
		"jsonrpc": "2.0",
		"id":      "1",
		"method":  "tasks/cancel",
		"params":  map[string]any{"id": trimmed},
	}
	resp, err := c.postJSON(ctx, payload, token, "application/json")
	if err != nil {
		return err
	}
	defer resp.Body.Close()
	_, err = decodeA2AResponseBody(resp)
	return err
}

// postJSON serializes payload as JSON-RPC 2.0 and sends an HTTP POST to c.endpoint.
func (c *A2AClient) postJSON(ctx context.Context, payload map[string]any, token, accept string) (*http.Response, error) {
	body, err := json.Marshal(payload)
	if err != nil {
		return nil, err
	}
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, c.endpoint, bytes.NewReader(body))
	if err != nil {
		return nil, err
	}
	req.Header.Set("Content-Type", "application/json")
	req.Header.Set("Accept", accept)
	for k, v := range c.headers {
		req.Header.Set(k, v)
	}
	// Attach scoped Bearer token when resolved from credentials or caller override.
	if strings.TrimSpace(token) != "" {
		req.Header.Set("Authorization", "Bearer "+strings.TrimSpace(token))
	}
	return c.httpClient.Do(req)
}

// RemoteAgentInput is the default tool/graph-node input schema for calling a RemoteAgent.
type RemoteAgentInput struct {
	Input     string `json:"input" desc:"Task or prompt forwarded to the remote agent"`
	ContextID string `json:"context_id,omitempty" desc:"Optional A2A conversation context ID"`
	TaskID    string `json:"task_id,omitempty" desc:"Optional A2A task ID to resume"`
}

// AsTool exposes the RemoteAgent as a callable *ToolDef matching Python's RemoteAgent.as_tool().
func (r *RemoteAgent) AsTool() *ToolDef {
	cfg := r.Config()
	desc := nonEmptyText(cfg.Description, fmt.Sprintf("Delegate work to the %s remote agent.", cfg.Name))
	return Tool(cfg.Name, desc, func(ctx *unit.Ctx, in RemoteAgentInput) (any, error) {
		res, err := r.invokeWithUnitCtx(ctx, in)
		if err != nil {
			return nil, err
		}
		return res.AsMap(), nil
	})
}

// AsNode exposes the RemoteAgent as a graph-node *ToolDef usable directly inside GraphConfig.Nodes.
func (r *RemoteAgent) AsNode() *ToolDef {
	return r.AsTool()
}

// invokeWithUnitCtx resolves optional Audience/Scopes credentials and calls the remote A2A endpoint.
func (r *RemoteAgent) invokeWithUnitCtx(ctx *unit.Ctx, in RemoteAgentInput) (A2AResult, error) {
	cfg := r.Config()
	opts := []A2AClientOption{
		WithA2AAllowInsecure(cfg.AllowInsecure),
		WithA2AAllowedHosts(cfg.AllowedHosts...),
		WithA2AHeaders(mergeResolvedHeaders(nil, cfg.HeadersEnv)),
	}
	// Apply configured per-remote timeout when positive.
	if cfg.TimeoutSecs > 0 {
		opts = append(opts, WithA2ATimeout(time.Duration(cfg.TimeoutSecs)*time.Second))
	}
	client, err := NewA2AClient(cfg.URL, opts...)
	if err != nil {
		return A2AResult{}, err
	}
	token, err := resolveRemoteToken(ctx, cfg.Audience, cfg.Scopes)
	if err != nil {
		return A2AResult{}, err
	}
	return client.Send(ctx, A2ASendRequest{
		Input:     in.Input,
		ContextID: in.ContextID,
		TaskID:    in.TaskID,
		Token:     token,
	})
}

// resolveRemoteToken fetches an ephemeral credential for audience and scopes via registered scoped provider or unit.Ctx.
func resolveRemoteToken(ctx *unit.Ctx, audience string, scopes []string) (string, error) {
	trimmed := strings.TrimSpace(audience)
	// Skip credential lookup when the remote agent declares no outbound audience.
	if trimmed == "" || ctx == nil {
		return "", nil
	}
	// Prefer a local scoped credential provider so OAuth scopes reach the resolver directly.
	if reg := DefaultRegistry(); reg != nil {
		reg.mu.RLock()
		scoped := reg.scopedCredentialProvider
		legacy := reg.credentialProvider
		reg.mu.RUnlock()
		if scoped != nil {
			cred, err := scoped(ctx, CredentialRequest{
				Name:      trimmed,
				Audience:  trimmed,
				Scopes:    append([]string(nil), scopes...),
				Principal: AuthPrincipal{UserID: ctx.Principal()},
			})
			if err != nil {
				return "", fmt.Errorf("harnest: remote agent credential %q unavailable: %w", trimmed, err)
			}
			return cred.Reveal(), nil
		}
		if legacy != nil && len(scopes) > 0 {
			val, err := legacy(ctx, trimmed, append([]string(nil), scopes...), AuthPrincipal{UserID: ctx.Principal()})
			if err != nil {
				return "", fmt.Errorf("harnest: remote agent credential %q unavailable: %w", trimmed, err)
			}
			return val, nil
		}
	}
	cred, err := ctx.Credentials().Resolve(ctx, trimmed)
	if err != nil {
		return "", fmt.Errorf("harnest: remote agent credential %q unavailable: %w", trimmed, err)
	}
	return cred.Reveal(), nil
}

// validateA2AURL enforces HTTPS (unless allowInsecure or loopback) and optional host allowlisting.
func validateA2AURL(raw string, allowInsecure bool, allowedHosts []string) error {
	parsed, err := url.Parse(strings.TrimSpace(raw))
	if err != nil || parsed.Host == "" {
		return fmt.Errorf("harnest: invalid remote agent URL %q", raw)
	}
	scheme := strings.ToLower(parsed.Scheme)
	// Permit plain HTTP only for loopback hosts or when explicitly opted in via AllowInsecure.
	if scheme == "http" && !allowInsecure && !isLoopbackHost(parsed.Hostname()) {
		return fmt.Errorf("harnest: remote agent URL %q must use https", raw)
	}
	if scheme != "http" && scheme != "https" {
		return fmt.Errorf("harnest: remote agent URL %q has unsupported scheme %q", raw, parsed.Scheme)
	}
	return checkA2AHostAllowlist(parsed.Hostname(), allowedHosts)
}

// checkA2AHostAllowlist verifies host matches allowedHosts when an allowlist is configured.
func checkA2AHostAllowlist(host string, allowedHosts []string) error {
	// Skip allowlist checks when caller configured no host restriction.
	if len(allowedHosts) == 0 {
		return nil
	}
	for _, allowed := range allowedHosts {
		if strings.EqualFold(strings.TrimSpace(allowed), host) {
			return nil
		}
	}
	return fmt.Errorf("harnest: remote agent host %q is not in allowed_hosts", host)
}

// isLoopbackHost reports whether host names the local loopback interface.
func isLoopbackHost(host string) bool {
	if strings.EqualFold(host, "localhost") {
		return true
	}
	ip := net.ParseIP(host)
	return ip != nil && ip.IsLoopback()
}

// buildA2ARPC builds a JSON-RPC 2.0 envelope for message/send or message/stream.
func buildA2ARPC(method string, req A2ASendRequest) map[string]any {
	part := map[string]any{"kind": "text", "text": fmt.Sprintf("%v", req.Input)}
	// Encode structured non-string values as data parts matching A2A semantics.
	if _, isStr := req.Input.(string); !isStr && req.Input != nil {
		part = map[string]any{"kind": "data", "data": req.Input}
	}
	msg := map[string]any{"role": "user", "parts": []any{part}}
	if req.ContextID != "" {
		msg["contextId"] = req.ContextID
	}
	if req.TaskID != "" {
		msg["taskId"] = req.TaskID
	}
	params := map[string]any{"message": msg}
	if len(req.Metadata) > 0 {
		params["metadata"] = req.Metadata
	}
	return map[string]any{"jsonrpc": "2.0", "id": "1", "method": method, "params": params}
}

// decodeA2AResponseBody parses a JSON-RPC 2.0 or plain JSON A2A response body into A2AResult.
func decodeA2AResponseBody(resp *http.Response) (A2AResult, error) {
	raw, err := io.ReadAll(io.LimitReader(resp.Body, 8<<20))
	if err != nil {
		return A2AResult{}, err
	}
	if resp.StatusCode >= 400 {
		return A2AResult{}, fmt.Errorf("harnest: a2a HTTP %d: %s", resp.StatusCode, strings.TrimSpace(string(raw)))
	}
	return parseA2AJSON(raw)
}

// parseA2AJSON normalizes a JSON-RPC 2.0 response payload into A2AResult.
func parseA2AJSON(raw []byte) (A2AResult, error) {
	var env struct {
		Result map[string]any `json:"result"`
		Error  *struct {
			Message string `json:"message"`
		} `json:"error"`
	}
	if err := json.Unmarshal(raw, &env); err != nil {
		return A2AResult{}, fmt.Errorf("harnest: decode a2a response: %w", err)
	}
	// Surface JSON-RPC error objects immediately.
	if env.Error != nil {
		return A2AResult{}, fmt.Errorf("harnest: a2a error: %s", env.Error.Message)
	}
	if env.Result == nil {
		var plain map[string]any
		_ = json.Unmarshal(raw, &plain)
		return extractA2AResult(plain), nil
	}
	return extractA2AResult(env.Result), nil
}

// extractA2AResult projects a decoded A2A task, artifact, or message object onto A2AResult.
func extractA2AResult(m map[string]any) A2AResult {
	if m == nil {
		return A2AResult{State: "completed"}
	}
	res := A2AResult{
		Text:      stringFromMap(m, "text"),
		Data:      m["data"],
		ContextID: firstString(stringFromMap(m, "contextId"), stringFromMap(m, "context_id")),
		TaskID:    firstString(stringFromMap(m, "id"), stringFromMap(m, "taskId")),
		State:     firstString(stringFromMap(m, "state"), "completed"),
	}
	if status, ok := m["status"].(map[string]any); ok {
		res.State = firstString(stringFromMap(status, "state"), res.State)
	}
	// Read direct message parts first when the payload is a plain A2A message.
	extractA2AParts(m["parts"], &res)
	// Extract task artifacts before status.message so servers emitting both do not duplicate reply text.
	if artifacts, ok := m["artifacts"].([]any); ok {
		for _, item := range artifacts {
			if art, isObj := item.(map[string]any); isObj {
				extractA2AParts(art["parts"], &res)
			}
		}
	}
	// Handle single-artifact SSE update frames.
	if artifact, ok := m["artifact"].(map[string]any); ok {
		extractA2AParts(artifact["parts"], &res)
	}
	// Fall back to status.message.parts when neither top-level parts nor artifacts populated text/data.
	if status, ok := m["status"].(map[string]any); ok {
		if msg, hasMsg := status["message"].(map[string]any); hasMsg {
			extractA2AParts(msg["parts"], &res)
		}
	}
	return res
}

// extractA2AParts collects text and data segments from an A2A message parts slice.
func extractA2AParts(raw any, res *A2AResult) {
	parts, ok := raw.([]any)
	if !ok {
		return
	}
	var texts []string
	for _, item := range parts {
		part, isObj := item.(map[string]any)
		if !isObj {
			continue
		}
		if t := stringFromMap(part, "text"); t != "" {
			texts = append(texts, t)
		}
		if d, hasData := part["data"]; hasData && res.Data == nil {
			res.Data = d
		}
	}
	if res.Text == "" && len(texts) > 0 {
		res.Text = strings.Join(texts, "\n")
	}
}

// readA2ASSEStream consumes data: lines from an A2A SSE response and emits normalized A2AUpdates.
func readA2ASSEStream(body io.Reader, onUpdate func(A2AUpdate)) (A2AResult, error) {
	scanner := bufio.NewScanner(body)
	scanner.Buffer(make([]byte, 64<<10), 4<<20)
	final := A2AResult{State: "completed"}
	for scanner.Scan() {
		line := strings.TrimSpace(scanner.Text())
		// Ignore SSE comments, blank separators, and non-data fields.
		if !strings.HasPrefix(line, "data:") {
			continue
		}
		raw := strings.TrimSpace(strings.TrimPrefix(line, "data:"))
		if raw == "" || raw == "[DONE]" {
			continue
		}
		res, err := parseA2AJSON([]byte(raw))
		if err != nil {
			return A2AResult{}, err
		}
		final = res
		if onUpdate != nil {
			onUpdate(A2AUpdate{
				Kind:      "status",
				TaskID:    res.TaskID,
				ContextID: res.ContextID,
				State:     res.State,
				Text:      res.Text,
				Data:      res.Data,
			})
		}
	}
	return final, scanner.Err()
}
