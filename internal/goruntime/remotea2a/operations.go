// Package remotea2a operations implement Agent Card discovery/validation, HTTP+JSON binding,
// task polling, streaming, listing, cancellation, and subscription.
package remotea2a

import (
	"bufio"
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"strconv"
	"strings"
	"time"

	"harnest.dev/harnest/internal/goruntime/contract"
)

// SendRequest configures a remote A2A send or stream invocation.
type SendRequest struct {
	TaskID            string
	ContextID         string
	Input             any
	Metadata          map[string]any
	Wait              bool
	ReturnImmediately bool
	PollInterval      time.Duration
}

// Connect fetches and validates the remote Agent Card, enforces securitySchemes, and pins the chosen binding URL.
func (c *Client) Connect(ctx context.Context) (map[string]any, error) {
	cardURL, err := c.agentCardURL()
	if err != nil {
		return nil, err
	}
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, cardURL, nil)
	if err != nil {
		return nil, err
	}
	c.applyHeaders(req, "")
	resp, err := c.httpClient.Do(req)
	if err != nil {
		return nil, fmt.Errorf("fetch agent card: %w", err)
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		return nil, fmt.Errorf("fetch agent card returned HTTP %d", resp.StatusCode)
	}
	var card map[string]any
	if err := json.NewDecoder(resp.Body).Decode(&card); err != nil {
		return nil, fmt.Errorf("decode agent card: %w", err)
	}
	if err := c.validateRemoteCard(card); err != nil {
		return nil, err
	}
	c.card = card
	return card, nil
}

// agentCardURL uses explicit spec.AgentCardURL when declared, otherwise derives /.well-known/agent-card.json.
func (c *Client) agentCardURL() (string, error) {
	if c.spec.AgentCardURL != nil && strings.TrimSpace(*c.spec.AgentCardURL) != "" {
		raw := strings.TrimSpace(*c.spec.AgentCardURL)
		if _, err := validateEndpointURL(raw, c.opts.AllowInsecure, c.opts.AllowedHosts, c.baseHost); err != nil {
			return "", fmt.Errorf("invalid agentCardUrl: %w", err)
		}
		// Enforce runtime outbound URL policy before fetching a custom agentCardUrl.
		if c.opts.URLChecker != nil {
			if err := c.opts.URLChecker(raw); err != nil {
				return "", fmt.Errorf("agentCardUrl denied: %w", err)
			}
		}
		return raw, nil
	}
	u, err := validateEndpointURL(c.baseURL, c.opts.AllowInsecure, c.opts.AllowedHosts, c.baseHost)
	if err != nil {
		return "", err
	}
	u.Path = "/.well-known/agent-card.json"
	u.RawQuery = ""
	return u.String(), nil
}

// validateRemoteCard rejects unsupported capabilities, checks auth requirements, and selects a pinned interface URL.
func (c *Client) validateRemoteCard(card map[string]any) error {
	if caps, ok := card["capabilities"].(map[string]any); ok {
		if enabled, _ := caps["pushNotifications"].(bool); enabled {
			return fmt.Errorf("remote card uses unsupported capability pushNotifications")
		}
		if enabled, _ := caps["extendedAgentCard"].(bool); enabled {
			return fmt.Errorf("remote card uses unsupported capability extendedAgentCard")
		}
		if exts, ok := caps["extensions"].([]any); ok && len(exts) > 0 {
			return fmt.Errorf("remote card uses unsupported capability extensions")
		}
	}
	if err := c.checkCardSecurity(card); err != nil {
		return err
	}
	return c.selectCardInterface(card)
}

// checkCardSecurity enforces spec.SecurityScheme and card securitySchemes/securityRequirements fail-closed.
func (c *Client) checkCardSecurity(card map[string]any) error {
	schemes, _ := card["securitySchemes"].(map[string]any)
	reqs, _ := card["securityRequirements"].([]any)
	// Honor an explicit SecurityScheme pin from RemoteAgentSpec before generic scheme matching.
	if c.spec.SecurityScheme != nil && strings.TrimSpace(*c.spec.SecurityScheme) != "" {
		return c.checkPinnedSecurityScheme(strings.TrimSpace(*c.spec.SecurityScheme), schemes)
	}
	// Skip auth checks when the card declares neither schemes nor requirements.
	if len(schemes) == 0 && len(reqs) == 0 {
		return nil
	}
	if len(c.headers) == 0 {
		return fmt.Errorf("remote card requires authentication credentials via securitySchemes")
	}
	if len(schemes) == 0 {
		return nil
	}
	// Honor explicit securityRequirements alternatives (OR across objects, AND within each object).
	if len(reqs) > 0 {
		return validateSecurityRequirements(reqs, schemes, c.headers)
	}
	// Without explicit requirements, at least one declared scheme must be satisfied by configured headers.
	for _, rawScheme := range schemes {
		if matchesSecurityScheme(rawScheme, c.headers) {
			return nil
		}
	}
	return fmt.Errorf("configured headers do not satisfy declared securitySchemes")
}

// checkPinnedSecurityScheme validates that the scheme named by spec.SecurityScheme exists and matches client headers.
func (c *Client) checkPinnedSecurityScheme(schemeName string, schemes map[string]any) error {
	rawScheme, exists := schemes[schemeName]
	if !exists {
		return fmt.Errorf("remote card missing configured securityScheme %q", schemeName)
	}
	if !matchesSecurityScheme(rawScheme, c.headers) {
		return fmt.Errorf("configured headers do not satisfy pinned securityScheme %q", schemeName)
	}
	return nil
}

// validateSecurityRequirements verifies at least one security requirement object has all its schemes satisfied.
func validateSecurityRequirements(reqs []any, schemes map[string]any, headers map[string]string) error {
	for _, rawReq := range reqs {
		reqMap, ok := rawReq.(map[string]any)
		if !ok {
			continue
		}
		if requirementSatisfied(reqMap, schemes, headers) {
			return nil
		}
	}
	return fmt.Errorf("configured headers do not satisfy remote card securitySchemes")
}

// requirementSatisfied reports whether every scheme named inside reqMap matches headers.
func requirementSatisfied(reqMap map[string]any, schemes map[string]any, headers map[string]string) bool {
	for schemeName := range reqMap {
		rawScheme, exists := schemes[schemeName]
		if !exists || !matchesSecurityScheme(rawScheme, headers) {
			return false
		}
	}
	return len(reqMap) > 0
}

// matchesSecurityScheme verifies OpenAPI-style and A2A v1.0 wrapped securitySchemes against client headers.
func matchesSecurityScheme(rawScheme any, headers map[string]string) bool {
	scheme, ok := rawScheme.(map[string]any)
	if !ok {
		return false
	}
	// Unwrap A2A v1.0 union envelopes when type is omitted.
	if httpObj, ok := scheme["httpAuthSecurityScheme"].(map[string]any); ok {
		return matchesHTTPScheme(asString(httpObj["scheme"]), headers)
	}
	if apiObj, ok := scheme["apiKeySecurityScheme"].(map[string]any); ok {
		return matchesA2AV1APIKeyScheme(apiObj, headers)
	}
	if _, ok := scheme["oauth2SecurityScheme"].(map[string]any); ok {
		return matchesHTTPScheme("bearer", headers)
	}
	switch strings.ToLower(strings.TrimSpace(asString(scheme["type"]))) {
	case "http":
		return matchesHTTPScheme(asString(scheme["scheme"]), headers)
	case "apikey":
		return matchesAPIKeyScheme(scheme, headers)
	case "oauth2":
		return matchesHTTPScheme("bearer", headers)
	default:
		return false
	}
}

// matchesA2AV1APIKeyScheme validates A2A v1.0 apiKeySecurityScheme using location ("header") and name.
func matchesA2AV1APIKeyScheme(scheme map[string]any, headers map[string]string) bool {
	loc := strings.ToLower(strings.TrimSpace(asString(scheme["location"])))
	if loc == "" {
		loc = strings.ToLower(strings.TrimSpace(asString(scheme["in"])))
	}
	name := strings.TrimSpace(asString(scheme["name"]))
	if loc != "header" || name == "" {
		return false
	}
	return strings.TrimSpace(lookupHeaderCI(headers, name)) != ""
}

// matchesHTTPScheme validates Authorization header prefix for bearer and basic HTTP auth schemes.
func matchesHTTPScheme(rawScheme string, headers map[string]string) bool {
	authVal := lookupHeaderCI(headers, "Authorization")
	switch strings.ToLower(strings.TrimSpace(rawScheme)) {
	case "bearer":
		return strings.HasPrefix(authVal, "Bearer ") && strings.TrimSpace(strings.TrimPrefix(authVal, "Bearer ")) != ""
	case "basic":
		return strings.HasPrefix(authVal, "Basic ") && strings.TrimSpace(strings.TrimPrefix(authVal, "Basic ")) != ""
	default:
		return false
	}
}

// matchesAPIKeyScheme validates header-based apiKey schemes against their declared header name.
func matchesAPIKeyScheme(scheme map[string]any, headers map[string]string) bool {
	in := strings.ToLower(strings.TrimSpace(asString(scheme["in"])))
	name := strings.TrimSpace(asString(scheme["name"]))
	if in != "header" || name == "" {
		return false
	}
	return strings.TrimSpace(lookupHeaderCI(headers, name)) != ""
}

// lookupHeaderCI returns the trimmed value of name using case-insensitive header matching.
func lookupHeaderCI(headers map[string]string, name string) string {
	for k, v := range headers {
		if strings.EqualFold(strings.TrimSpace(k), name) {
			return strings.TrimSpace(v)
		}
	}
	return ""
}

// selectCardInterface validates declared supportedInterfaces against host policy and pins c.baseURL when matched.
func (c *Client) selectCardInterface(card map[string]any) error {
	ifaces, _ := card["supportedInterfaces"].([]any)
	if len(ifaces) == 0 {
		return nil
	}
	want := normalizeBinding(c.opts.Binding)
	for _, raw := range ifaces {
		iface, ok := raw.(map[string]any)
		if !ok {
			continue
		}
		binding := normalizeBinding(asString(iface["protocolBinding"]))
		if binding == "GRPC" {
			return fmt.Errorf("remote card declares unsupported GRPC binding")
		}
		rawURL := asString(iface["url"])
		if binding != want || rawURL == "" {
			continue
		}
		// Enforce host allowlist and same-host pinning on card-advertised endpoint URLs.
		if _, err := validateEndpointURL(rawURL, c.opts.AllowInsecure, c.opts.AllowedHosts, c.baseHost); err != nil {
			return fmt.Errorf("invalid card interface url: %w", err)
		}
		c.baseURL = rawURL
		return nil
	}
	return nil
}

// Send submits a message and optionally polls GetTask until completion when Wait && !ReturnImmediately.
func (c *Client) Send(ctx context.Context, req SendRequest) (map[string]any, error) {
	params := buildSendParams(req, c.nextID.Load()+1)
	var task map[string]any
	var err error
	if c.usesHTTPJSON() {
		task, err = c.doHTTPJSON(ctx, http.MethodPost, "/a2a/message:send", params)
	} else {
		var env a2aEnvelope
		env, err = c.doRPC(ctx, "message/send", params)
		task = env.Result
	}
	if err != nil {
		return nil, err
	}
	if req.Wait && !req.ReturnImmediately {
		return c.pollTaskUntilSettled(ctx, task, req.PollInterval)
	}
	return task, nil
}

// pollTaskUntilSettled polls GetTask while status.state is non-terminal (submitted/working).
func (c *Client) pollTaskUntilSettled(ctx context.Context, task map[string]any, interval time.Duration) (map[string]any, error) {
	taskID := asString(task["id"])
	if taskID == "" || isSettledState(extractTaskState(task)) {
		return task, nil
	}
	if interval <= 0 {
		interval = c.opts.PollInterval
	}
	for {
		select {
		case <-ctx.Done():
			// Issue a detached best-effort CancelTask when polling times out or is cancelled.
			c.cancelOnTimeout(ctx, taskID)
			return task, ctx.Err()
		case <-time.After(interval):
		}
		next, err := c.GetTask(ctx, taskID)
		if err != nil {
			return task, err
		}
		task = next
		if isSettledState(extractTaskState(task)) {
			return task, nil
		}
	}
}

// Stream sends a streaming A2A message and invokes emit for each received SSE JSON object.
func (c *Client) Stream(ctx context.Context, req SendRequest, emit func(map[string]any)) error {
	params := buildSendParams(req, c.nextID.Load()+1)
	if c.usesHTTPJSON() {
		u, err := c.httpJSONURL("/a2a/message:stream")
		if err != nil {
			return err
		}
		return c.streamSSE(ctx, http.MethodPost, u, params, emit)
	}
	env := map[string]any{"jsonrpc": "2.0", "id": c.nextID.Add(1), "method": "message/stream", "params": params}
	return c.streamSSE(ctx, http.MethodPost, c.baseURL, env, emit)
}

// GetTask fetches one A2A task by ID using JSON-RPC tasks/get or HTTP+JSON GET /a2a/tasks/{id}.
func (c *Client) GetTask(ctx context.Context, taskID string) (map[string]any, error) {
	if c.usesHTTPJSON() {
		return c.doHTTPJSON(ctx, http.MethodGet, "/a2a/tasks/"+url.PathEscape(taskID), nil)
	}
	env, err := c.doRPC(ctx, "tasks/get", map[string]any{"id": taskID})
	return env.Result, err
}

// ListTasks retrieves a page of A2A tasks using JSON-RPC tasks/list or HTTP+JSON GET /a2a/tasks.
func (c *Client) ListTasks(ctx context.Context, limit int, cursor string) (map[string]any, error) {
	if c.usesHTTPJSON() {
		q := url.Values{}
		if limit > 0 {
			q.Set("limit", strconv.Itoa(limit))
		}
		if cursor != "" {
			q.Set("cursor", cursor)
		}
		path := "/a2a/tasks"
		if enc := q.Encode(); enc != "" {
			path += "?" + enc
		}
		return c.doHTTPJSON(ctx, http.MethodGet, path, nil)
	}
	params := map[string]any{}
	if limit > 0 {
		params["limit"] = limit
	}
	if cursor != "" {
		params["cursor"] = cursor
	}
	env, err := c.doRPC(ctx, "tasks/list", params)
	return env.Result, err
}

// CancelTask cancels an A2A task using JSON-RPC tasks/cancel or HTTP+JSON POST /a2a/tasks/{id}:cancel.
func (c *Client) CancelTask(ctx context.Context, taskID string) (map[string]any, error) {
	if c.usesHTTPJSON() {
		return c.doHTTPJSON(ctx, http.MethodPost, "/a2a/tasks/"+url.PathEscape(taskID)+":cancel", map[string]any{})
	}
	env, err := c.doRPC(ctx, "tasks/cancel", map[string]any{"id": taskID})
	return env.Result, err
}

// Subscribe streams updates for an existing A2A task via tasks/resubscribe or HTTP+JSON :subscribe.
func (c *Client) Subscribe(ctx context.Context, taskID string, emit func(map[string]any)) error {
	if c.usesHTTPJSON() {
		u, err := c.httpJSONURL("/a2a/tasks/" + url.PathEscape(taskID) + ":subscribe")
		if err != nil {
			return err
		}
		return c.streamSSE(ctx, http.MethodPost, u, map[string]any{}, emit)
	}
	env := map[string]any{"jsonrpc": "2.0", "id": c.nextID.Add(1), "method": "tasks/resubscribe", "params": map[string]any{"id": taskID}}
	return c.streamSSE(ctx, http.MethodPost, c.baseURL, env, emit)
}

// usesHTTPJSON reports whether the client is configured for HTTP+JSON binding.
func (c *Client) usesHTTPJSON() bool {
	return normalizeBinding(c.opts.Binding) == "HTTPJSON"
}

// httpJSONURL joins path onto the client's validated endpoint origin.
func (c *Client) httpJSONURL(path string) (string, error) {
	u, err := validateEndpointURL(c.baseURL, c.opts.AllowInsecure, c.opts.AllowedHosts, c.baseHost)
	if err != nil {
		return "", err
	}
	rel, err := url.Parse(path)
	if err != nil {
		return "", err
	}
	u.Path = rel.Path
	u.RawQuery = rel.RawQuery
	return u.String(), nil
}

// doHTTPJSON performs an HTTP+JSON A2A call and decodes its JSON object response.
func (c *Client) doHTTPJSON(ctx context.Context, method, path string, body any) (map[string]any, error) {
	target, err := c.httpJSONURL(path)
	if err != nil {
		return nil, err
	}
	var reader io.Reader
	if body != nil {
		raw, err := json.Marshal(body)
		if err != nil {
			return nil, err
		}
		reader = bytes.NewReader(raw)
	}
	req, err := http.NewRequestWithContext(ctx, method, target, reader)
	if err != nil {
		return nil, err
	}
	c.applyHeaders(req, "application/json")
	resp, err := c.httpClient.Do(req)
	if err != nil {
		return nil, err
	}
	defer resp.Body.Close()
	if resp.StatusCode < 200 || resp.StatusCode >= 300 {
		snippet, _ := io.ReadAll(io.LimitReader(resp.Body, 1024))
		return nil, fmt.Errorf("remote a2a %q HTTP %d: %s", c.spec.Name, resp.StatusCode, strings.TrimSpace(string(snippet)))
	}
	var out map[string]any
	if err := json.NewDecoder(resp.Body).Decode(&out); err != nil {
		return nil, err
	}
	return out, nil
}

// streamSSE posts payload and decodes each `data:` SSE frame as a JSON object passed to emit.
func (c *Client) streamSSE(ctx context.Context, method, target string, body any, emit func(map[string]any)) error {
	raw, err := json.Marshal(body)
	if err != nil {
		return err
	}
	req, err := http.NewRequestWithContext(ctx, method, target, bytes.NewReader(raw))
	if err != nil {
		return err
	}
	c.applyHeaders(req, "application/json")
	resp, err := c.httpClient.Do(req)
	if err != nil {
		return err
	}
	defer resp.Body.Close()
	if resp.StatusCode < 200 || resp.StatusCode >= 300 {
		return fmt.Errorf("remote a2a %q stream HTTP %d", c.spec.Name, resp.StatusCode)
	}
	return scanSSEObjects(resp.Body, emit)
}

// scanSSEObjects reads SSE lines from r and delivers decoded JSON data frames to emit.
func scanSSEObjects(r io.Reader, emit func(map[string]any)) error {
	scanner := bufio.NewScanner(r)
	for scanner.Scan() {
		line := strings.TrimSpace(scanner.Text())
		if !strings.HasPrefix(line, "data:") {
			continue
		}
		payload := strings.TrimSpace(strings.TrimPrefix(line, "data:"))
		if payload == "" || payload == "[DONE]" {
			continue
		}
		var obj map[string]any
		if err := json.Unmarshal([]byte(payload), &obj); err == nil && emit != nil {
			emit(obj)
		}
	}
	return scanner.Err()
}

// buildSendParams formats a SendRequest into canonical A2A message params.
func buildSendParams(req SendRequest, seq int64) map[string]any {
	params := map[string]any{
		"message": map[string]any{
			"role":      "user",
			"messageId": fmt.Sprintf("msg_%d", seq),
			"contextId": req.ContextID,
			"parts":     inputToA2AParts(req.Input),
		},
	}
	if req.TaskID != "" {
		params["id"] = req.TaskID
	}
	if len(req.Metadata) > 0 {
		params["metadata"] = req.Metadata
	}
	// Pass A2A v1.0 configuration.returnImmediately when caller requested non-blocking submission.
	if req.ReturnImmediately {
		params["configuration"] = map[string]any{"returnImmediately": true}
	}
	return params
}

// normalizeBinding canonicalizes an A2A binding name for comparisons.
func normalizeBinding(raw string) string {
	return strings.ToUpper(strings.NewReplacer("-", "", "_", "", "+", "").Replace(strings.TrimSpace(raw)))
}

// asString safely converts any value to string if it is one.
func asString(v any) string {
	s, _ := v.(string)
	return s
}

// extractTaskState returns lowercased status.state from an A2A task map.
func extractTaskState(task map[string]any) string {
	if status, ok := task["status"].(map[string]any); ok {
		return strings.ToLower(strings.TrimSpace(asString(status["state"])))
	}
	return ""
}

// isSettledState reports whether polling should stop for an A2A task state.
func isSettledState(state string) bool {
	switch state {
	case "completed", "failed", "canceled", "rejected", "input-required", "auth-required":
		return true
	default:
		return false
	}
}

// RunResultFromTask converts a raw A2A task map returned by Send into a canonical contract.RunResult.
func RunResultFromTask(task map[string]any) contract.RunResult {
	return decodeA2ATaskMap(task)
}
