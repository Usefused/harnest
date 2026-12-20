// Package remotea2a implements a pure-Go A2A JSON-RPC client satisfying contract.Runnable.
package remotea2a

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/url"
	"os"
	"strings"
	"sync/atomic"
	"time"

	"harnest.dev/harnest/internal/agentir"
	"harnest.dev/harnest/internal/goruntime/contract"
)

// ClientOptions configures TLS enforcement, host pinning, URL policy checking, binding selection, and polling behavior for Client.
type ClientOptions struct {
	AllowInsecure bool
	AllowedHosts  []string
	URLChecker    func(rawURL string) error
	Binding       string
	PollInterval  time.Duration
}

// Client calls a remote A2A agent endpoint over JSON-RPC 2.0 or HTTP+JSON.
type Client struct {
	spec         agentir.RemoteAgentSpec
	opts         ClientOptions
	baseURL      string
	baseHost     string
	headers      map[string]string
	httpClient   *http.Client
	timeout      time.Duration
	card         map[string]any
	nextID       atomic.Int64
}

// NewClient validates spec, resolves env-backed headers, and constructs an A2A Runnable client.
func NewClient(spec agentir.RemoteAgentSpec, hc *http.Client) (*Client, error) {
	return NewClientWithOptions(spec, hc, ClientOptions{})
}

// NewClientWithOptions constructs an A2A client with explicit security, binding, and polling options.
func NewClientWithOptions(spec agentir.RemoteAgentSpec, hc *http.Client, opts ClientOptions) (*Client, error) {
	rawURL := strings.TrimSpace(spec.URL)
	// Require a non-empty remote endpoint URL.
	if rawURL == "" {
		return nil, fmt.Errorf("remote agent %q requires url", spec.Name)
	}
	parsed, err := validateEndpointURL(rawURL, opts.AllowInsecure, opts.AllowedHosts, "")
	// Fail closed on insecure schemes, userinfo, fragments, or disallowed hosts.
	if err != nil {
		return nil, fmt.Errorf("remote agent %q invalid url: %w", spec.Name, err)
	}
	// Enforce runtime outbound URL policy before storing or dialing the remote endpoint.
	if opts.URLChecker != nil {
		if err := opts.URLChecker(rawURL); err != nil {
			return nil, fmt.Errorf("remote agent %q url denied: %w", spec.Name, err)
		}
	}
	headers, err := resolveHeaders(spec.HeadersEnv)
	if err != nil {
		return nil, err
	}
	hc, opts, timeout := normalizeClientConfig(spec, hc, opts)
	return &Client{
		spec:       spec,
		opts:       opts,
		baseURL:    rawURL,
		baseHost:   strings.ToLower(parsed.Host),
		headers:    headers,
		httpClient: hc,
		timeout:    timeout,
	}, nil
}

// normalizeClientConfig fills default HTTP client, timeout, poll interval, and binding values.
func normalizeClientConfig(spec agentir.RemoteAgentSpec, hc *http.Client, opts ClientOptions) (*http.Client, ClientOptions, time.Duration) {
	if hc == nil {
		hc = &http.Client{}
	}
	var timeout time.Duration
	if spec.TimeoutSeconds != nil && *spec.TimeoutSeconds > 0 {
		timeout = time.Duration(*spec.TimeoutSeconds) * time.Second
	}
	if opts.PollInterval <= 0 {
		opts.PollInterval = 50 * time.Millisecond
	}
	if opts.Binding == "" {
		opts.Binding = "JSONRPC"
	}
	return hc, opts, timeout
}

// validateEndpointURL enforces HTTPS (loopback exempt unless AllowInsecure), no userinfo/fragments, and host allowlist/pinning.
func validateEndpointURL(raw string, allowInsecure bool, allowedHosts []string, pinHost string) (*url.URL, error) {
	u, err := parseStrictHTTPURL(raw)
	if err != nil {
		return nil, err
	}
	// Enforce HTTPS by default for non-loopback targets unless explicitly opted into AllowInsecure.
	if strings.EqualFold(u.Scheme, "http") && !allowInsecure && !isLoopbackHost(u.Hostname()) {
		return nil, fmt.Errorf("https is required for non-loopback host %q", u.Hostname())
	}
	if err := checkHostPolicy(u, allowedHosts, pinHost); err != nil {
		return nil, err
	}
	return u, nil
}

// parseStrictHTTPURL parses raw as an absolute http/https URL without userinfo or fragments.
func parseStrictHTTPURL(raw string) (*url.URL, error) {
	// Reject raw fragment markers even when empty (e.g. trailing '#').
	if strings.Contains(raw, "#") {
		return nil, fmt.Errorf("url fragments are not permitted")
	}
	u, err := url.Parse(raw)
	if err != nil || u.Scheme == "" || u.Hostname() == "" {
		return nil, fmt.Errorf("must be an absolute http(s) url")
	}
	// Reject embedded credentials so secrets never travel inside URLs.
	if u.User != nil {
		return nil, fmt.Errorf("url userinfo is not permitted")
	}
	scheme := strings.ToLower(u.Scheme)
	if scheme != "https" && scheme != "http" {
		return nil, fmt.Errorf("unsupported url scheme %q", u.Scheme)
	}
	return u, nil
}

// checkHostPolicy verifies u against AllowedHosts when set, or pins it to pinHost when provided.
func checkHostPolicy(u *url.URL, allowedHosts []string, pinHost string) error {
	host := strings.ToLower(u.Hostname())
	hostPort := strings.ToLower(u.Host)
	// Enforce explicit host allowlist when configured.
	if len(allowedHosts) > 0 {
		for _, allowed := range allowedHosts {
			candidate := strings.ToLower(strings.TrimSpace(allowed))
			if candidate != "" && (candidate == host || candidate == hostPort) {
				return nil
			}
		}
		return fmt.Errorf("host %q is not in allowed_hosts", u.Host)
	}
	// Pin derived interface/card URLs to the configured endpoint host by default.
	if pinHost != "" && hostPort != strings.ToLower(pinHost) {
		return fmt.Errorf("host %q does not match pinned host %q", u.Host, pinHost)
	}
	return nil
}

// isLoopbackHost reports whether host resolves syntactically to localhost or a loopback IP literal.
func isLoopbackHost(host string) bool {
	lower := strings.ToLower(strings.TrimSpace(host))
	if lower == "localhost" {
		return true
	}
	ip := net.ParseIP(lower)
	return ip != nil && ip.IsLoopback()
}

// Run sends req.Input to the remote A2A agent using JSON-RPC message/send.
func (c *Client) Run(ctx context.Context, req contract.RunRequest, emit contract.EmitFunc) (contract.RunResult, error) {
	params := map[string]any{
		"message": map[string]any{
			"role":      "user",
			"messageId": firstNonEmpty(req.RunID, fmt.Sprintf("msg_%d", c.nextID.Load()+1)),
			"contextId": req.SessionID,
			"parts":     inputToA2AParts(req.Input),
		},
	}
	if len(req.Metadata) > 0 {
		params["metadata"] = req.Metadata
	}
	res, err := c.sendRPC(ctx, "message/send", params)
	if err != nil {
		return contract.RunResult{Status: contract.StatusFailed, ErrorCode: "remote_a2a_error", ErrorMessage: err.Error()}, err
	}
	if emit != nil && res.Text != "" {
		emit(contract.StreamEvent{Type: "text.delta", Data: map[string]any{"text": res.Text}})
	}
	return res, nil
}

// Resume continues a previously suspended remote A2A task using contextId and taskId.
func (c *Client) Resume(ctx context.Context, req contract.ResumeRequest, emit contract.EmitFunc) (contract.RunResult, error) {
	params := map[string]any{
		"message": map[string]any{
			"role":      "user",
			"messageId": firstNonEmpty(req.RunID, fmt.Sprintf("res_%d", c.nextID.Load()+1)),
			"contextId": req.SessionID,
			"taskId":    req.ContinuationID,
			"parts":     inputToA2AParts(req.Payload),
		},
	}
	res, err := c.sendRPC(ctx, "message/send", params)
	if err != nil {
		return contract.RunResult{Status: contract.StatusFailed, ErrorCode: "remote_a2a_error", ErrorMessage: err.Error()}, err
	}
	if emit != nil && res.Text != "" {
		emit(contract.StreamEvent{Type: "text.delta", Data: map[string]any{"text": res.Text}})
	}
	return res, nil
}

// sendRPC posts a JSON-RPC 2.0 request to c.baseURL and decodes the A2A result into contract.RunResult.
func (c *Client) sendRPC(ctx context.Context, method string, params map[string]any) (contract.RunResult, error) {
	env, err := c.doRPC(ctx, method, params)
	if err != nil {
		return contract.RunResult{}, err
	}
	return decodeA2AEnvelope(env)
}

// buildRPCRequest constructs the JSON-RPC POST request after checking outbound URL policy.
func (c *Client) buildRPCRequest(ctx context.Context, id int64, method string, params map[string]any) (*http.Request, error) {
	body, err := json.Marshal(map[string]any{
		"jsonrpc": "2.0",
		"id":      id,
		"method":  method,
		"params":  params,
	})
	if err != nil {
		return nil, err
	}
	// Re-check outbound URL policy before dispatching each RPC request.
	if c.opts.URLChecker != nil {
		if err := c.opts.URLChecker(c.baseURL); err != nil {
			return nil, fmt.Errorf("remote a2a %q url denied: %w", c.spec.Name, err)
		}
	}
	httpReq, err := http.NewRequestWithContext(ctx, http.MethodPost, c.baseURL, bytes.NewReader(body))
	if err != nil {
		return nil, err
	}
	c.applyHeaders(httpReq, "application/json")
	return httpReq, nil
}

// doRPC posts a JSON-RPC 2.0 envelope and returns the decoded response envelope.
func (c *Client) doRPC(ctx context.Context, method string, params map[string]any) (a2aEnvelope, error) {
	callCtx := ctx
	cancel := func() {}
	if c.timeout > 0 {
		callCtx, cancel = context.WithTimeout(ctx, c.timeout)
	}
	defer cancel()
	httpReq, err := c.buildRPCRequest(callCtx, c.nextID.Add(1), method, params)
	if err != nil {
		return a2aEnvelope{}, err
	}
	resp, err := c.httpClient.Do(httpReq)
	if err != nil {
		// Best-effort CancelTask when a timed-out send/RPC already carried a task identifier.
		if errors.Is(err, context.DeadlineExceeded) && method != "tasks/cancel" {
			c.cancelOnTimeout(ctx, extractParamTaskID(params))
		}
		return a2aEnvelope{}, err
	}
	defer resp.Body.Close()
	return readA2AResponse(c.spec.Name, resp)
}

// extractParamTaskID reads an explicit task identifier from RPC params if present.
func extractParamTaskID(params map[string]any) string {
	if id := asString(params["id"]); id != "" {
		return id
	}
	if id := asString(params["taskId"]); id != "" {
		return id
	}
	if msg, ok := params["message"].(map[string]any); ok {
		return asString(msg["taskId"])
	}
	return ""
}

// cancelOnTimeout sends a detached best-effort CancelTask request when a remote task times out.
func (c *Client) cancelOnTimeout(parentCtx context.Context, taskID string) {
	if strings.TrimSpace(taskID) == "" {
		return
	}
	cancelCtx, cancel := context.WithTimeout(context.WithoutCancel(parentCtx), 2*time.Second)
	defer cancel()
	_, _ = c.CancelTask(cancelCtx, taskID)
}

// readA2AResponse validates HTTP status and decodes the JSON-RPC envelope from resp.
func readA2AResponse(agentName string, resp *http.Response) (a2aEnvelope, error) {
	if resp.StatusCode < 200 || resp.StatusCode >= 300 {
		snippet, _ := io.ReadAll(io.LimitReader(resp.Body, 1024))
		return a2aEnvelope{}, fmt.Errorf("remote a2a %q HTTP %d: %s", agentName, resp.StatusCode, strings.TrimSpace(string(snippet)))
	}
	raw, err := io.ReadAll(resp.Body)
	if err != nil {
		return a2aEnvelope{}, err
	}
	var env a2aEnvelope
	if err := json.Unmarshal(raw, &env); err != nil {
		return a2aEnvelope{}, fmt.Errorf("decode a2a response: %w", err)
	}
	if env.Error != nil {
		return a2aEnvelope{}, fmt.Errorf("a2a rpc error %d: %s", env.Error.Code, env.Error.Message)
	}
	return env, nil
}

// applyHeaders attaches Content-Type and resolved credential/custom headers onto req.
func (c *Client) applyHeaders(req *http.Request, contentType string) {
	if contentType != "" {
		req.Header.Set("Content-Type", contentType)
	}
	for k, v := range c.headers {
		req.Header.Set(k, v)
	}
}

// a2aEnvelope models a JSON-RPC 2.0 response envelope returned by an A2A server.
type a2aEnvelope struct {
	Result map[string]any `json:"result"`
	Error  *struct {
		Code    int    `json:"code"`
		Message string `json:"message"`
	} `json:"error"`
}

// decodeA2AResponse extracts text, structured output, state_delta, and suspend status from an A2A task/message response.
func decodeA2AResponse(raw []byte) (contract.RunResult, error) {
	var env a2aEnvelope
	if err := json.Unmarshal(raw, &env); err != nil {
		return contract.RunResult{}, fmt.Errorf("decode a2a response: %w", err)
	}
	if env.Error != nil {
		return contract.RunResult{}, fmt.Errorf("a2a rpc error %d: %s", env.Error.Code, env.Error.Message)
	}
	return decodeA2AEnvelope(env)
}

// decodeA2AEnvelope translates a decoded JSON-RPC envelope into contract.RunResult.
func decodeA2AEnvelope(env a2aEnvelope) (contract.RunResult, error) {
	return decodeA2ATaskMap(env.Result), nil
}

// decodeA2ATaskMap converts a raw A2A task or message object map into contract.RunResult.
func decodeA2ATaskMap(result map[string]any) contract.RunResult {
	text, data := extractA2AParts(result)
	stateDelta := extractMapField(result, "state_delta")
	if status, ok := result["status"].(map[string]any); ok {
		stateStr, _ := status["state"].(string)
		return mapA2AStatus(result, stateStr, status, text, data, stateDelta)
	}
	return contract.RunResult{
		Status:     contract.StatusDone,
		Text:       text,
		Output:     pickOutput(data, text),
		StateDelta: stateDelta,
	}
}

// mapA2AStatus translates A2A task lifecycle states into canonical contract.RunResult statuses.
func mapA2AStatus(result map[string]any, stateStr string, statusObj map[string]any, text string, data any, stateDelta map[string]any) contract.RunResult {
	lower := strings.ToLower(strings.TrimSpace(stateStr))
	switch lower {
	case "input-required", "auth-required", "suspended":
		taskID, _ := result["id"].(string)
		msg := extractStatusText(statusObj, text)
		return contract.RunResult{
			Status:     contract.StatusSuspended,
			StateDelta: stateDelta,
			Suspend: &contract.SuspendInfo{
				Reason:         lower,
				ContinuationID: firstNonEmpty(taskID, "a2a_suspend"),
				Message:        msg,
			},
		}
	case "failed", "canceled", "rejected":
		return contract.RunResult{
			Status:       contract.StatusFailed,
			ErrorCode:    "remote_a2a_" + lower,
			ErrorMessage: extractStatusText(statusObj, "remote agent failed"),
			StateDelta:   stateDelta,
		}
	default:
		return contract.RunResult{
			Status:     contract.StatusDone,
			Text:       text,
			Output:     pickOutput(data, text),
			StateDelta: stateDelta,
		}
	}
}

// extractA2AParts collects text and structured data from top-level parts, status.message.parts, or artifacts.
func extractA2AParts(result map[string]any) (string, any) {
	var texts []string
	var data any
	appendFromParts(&texts, &data, result["parts"])
	if status, ok := result["status"].(map[string]any); ok {
		appendFromMessage(&texts, &data, status["message"])
	}
	if artifacts, ok := result["artifacts"].([]any); ok {
		for _, art := range artifacts {
			if am, ok := art.(map[string]any); ok {
				appendFromParts(&texts, &data, am["parts"])
			}
		}
	}
	return strings.Join(texts, "\n"), data
}

// appendFromMessage reads A2A parts embedded in a message map when present.
func appendFromMessage(texts *[]string, data *any, rawMsg any) {
	if msg, ok := rawMsg.(map[string]any); ok {
		appendFromParts(texts, data, msg["parts"])
	}
}

// appendFromParts extracts text strings and structured data fields from a raw A2A parts slice.
func appendFromParts(texts *[]string, data *any, rawParts any) {
	parts, ok := rawParts.([]any)
	if !ok {
		return
	}
	for _, item := range parts {
		pm, ok := item.(map[string]any)
		if !ok {
			continue
		}
		if t, ok := pm["text"].(string); ok && t != "" {
			*texts = append(*texts, t)
		}
		if d, exists := pm["data"]; exists && d != nil {
			*data = d
		}
	}
}

// extractStatusText returns message text embedded in an A2A status object or fallback.
func extractStatusText(statusObj map[string]any, fallback string) string {
	if msg, ok := statusObj["message"].(map[string]any); ok {
		if parts, ok := msg["parts"].([]any); ok {
			for _, item := range parts {
				if pm, ok := item.(map[string]any); ok {
					if t, ok := pm["text"].(string); ok && t != "" {
						return t
					}
				}
			}
		}
	}
	return fallback
}

// extractMapField retrieves an optional map[string]any field from a JSON object.
func extractMapField(obj map[string]any, key string) map[string]any {
	if m, ok := obj[key].(map[string]any); ok {
		return m
	}
	return nil
}

// pickOutput prefers structured data when present, falling back to plain text.
func pickOutput(data any, text string) any {
	if data != nil {
		return data
	}
	if text != "" {
		return text
	}
	return nil
}

// inputToA2AParts encodes arbitrary RunRequest.Input into A2A message parts.
func inputToA2AParts(input any) []map[string]any {
	if input == nil {
		return []map[string]any{{"kind": "text", "text": ""}}
	}
	if s, ok := input.(string); ok {
		return []map[string]any{{"kind": "text", "text": s}}
	}
	if m, ok := input.(map[string]any); ok {
		return []map[string]any{{"kind": "data", "data": m}}
	}
	raw, _ := json.Marshal(input)
	return []map[string]any{{"kind": "text", "text": string(raw)}}
}

// resolveHeaders resolves headersEnv using ${VAR} template expansion or bare env var names.
func resolveHeaders(headersEnv map[string]string) (map[string]string, error) {
	if len(headersEnv) == 0 {
		return nil, nil
	}
	out := make(map[string]string, len(headersEnv))
	for name, spec := range headersEnv {
		val, err := expandEnvValue(name, spec)
		if err != nil {
			return nil, err
		}
		out[name] = val
	}
	return out, nil
}

// expandEnvValue expands ${VAR} templates or resolves bare env variable references.
func expandEnvValue(headerName, raw string) (string, error) {
	if strings.Contains(raw, "${") {
		var missing string
		expanded := os.Expand(raw, func(key string) string {
			val, ok := os.LookupEnv(key)
			if (!ok || strings.TrimSpace(val) == "") && missing == "" {
				missing = key
			}
			return val
		})
		if missing != "" {
			return "", fmt.Errorf("missing required remote A2A header env %q for %q", missing, headerName)
		}
		return strings.TrimSpace(expanded), nil
	}
	val := strings.TrimSpace(os.Getenv(raw))
	if val == "" {
		return "", fmt.Errorf("missing required remote A2A header env %q for %q", raw, headerName)
	}
	return val, nil
}

// firstNonEmpty returns primary when non-empty, otherwise fallback.
func firstNonEmpty(primary, fallback string) string {
	if primary != "" {
		return primary
	}
	return fallback
}
