// File capabilities_tools.go exposes MCP resources/prompts as model-callable tools and manages background resource subscriptions.
package mcp

import (
	"context"
	"encoding/json"
	"fmt"
	"strings"
	"sync"
	"time"

	"harnest.dev/harnest/internal/goruntime/contract"
)

// ResourceTemplate describes one parameterized URI template returned by MCP resources/templates/list.
type ResourceTemplate struct {
	URITemplate string `json:"uriTemplate"`
	Name        string `json:"name,omitempty"`
	Description string `json:"description,omitempty"`
	MimeType    string `json:"mimeType,omitempty"`
}

// ListResourceTemplates fetches parameterized resource URI templates via resources/templates/list.
func (c *Client) ListResourceTemplates(ctx context.Context) ([]ResourceTemplate, error) {
	raw, err := c.callRPC(ctx, "resources/templates/list", map[string]any{})
	if err != nil {
		return nil, err
	}
	var out struct {
		ResourceTemplates []ResourceTemplate `json:"resourceTemplates"`
	}
	if err := json.Unmarshal(raw, &out); err != nil {
		return nil, fmt.Errorf("decode resources/templates/list: %w", err)
	}
	return out.ResourceTemplates, nil
}

// CapabilityTools returns model-callable ToolSchemas for enabled MCP resource and prompt operations.
func (c *Client) CapabilityTools() []contract.ToolSchema {
	if c == nil {
		return nil
	}
	pfx := c.capabilityPrefix()
	var tools []contract.ToolSchema
	if c.resourcesEnabled {
		tools = append(tools, resourceToolSchemas(pfx)...)
	}
	if c.promptsEnabled {
		tools = append(tools, promptToolSchemas(pfx)...)
	}
	return tools
}

// capabilityPrefix computes a deterministic namespace prefix for resource and prompt tools.
func (c *Client) capabilityPrefix() string {
	if trimmed := strings.TrimRight(c.prefix, "_"); trimmed != "" {
		return trimmed + "_"
	}
	if trimmed := strings.TrimRight(strings.TrimSpace(c.name), "_"); trimmed != "" {
		return trimmed + "_"
	}
	return ""
}

// resourceToolSchemas defines list_resources, list_resource_templates, and read_resource tool schemas.
func resourceToolSchemas(pfx string) []contract.ToolSchema {
	return []contract.ToolSchema{
		{Name: pfx + "list_resources", Description: "List available MCP resources.", InputSchema: map[string]any{"type": "object"}},
		{Name: pfx + "list_resource_templates", Description: "List available MCP resource URI templates.", InputSchema: map[string]any{"type": "object"}},
		{
			Name:        pfx + "read_resource",
			Description: "Read an MCP resource by URI.",
			InputSchema: map[string]any{
				"type":       "object",
				"properties": map[string]any{"uri": map[string]any{"type": "string"}},
				"required":   []string{"uri"},
			},
		},
	}
}

// promptToolSchemas defines list_prompts and get_prompt tool schemas.
func promptToolSchemas(pfx string) []contract.ToolSchema {
	return []contract.ToolSchema{
		{Name: pfx + "list_prompts", Description: "List available MCP prompt templates.", InputSchema: map[string]any{"type": "object"}},
		{
			Name:        pfx + "get_prompt",
			Description: "Fetch and render an MCP prompt template by name.",
			InputSchema: map[string]any{
				"type": "object",
				"properties": map[string]any{
					"name":      map[string]any{"type": "string"},
					"arguments": map[string]any{"type": "object"},
				},
				"required": []string{"name"},
			},
		},
	}
}

// CallCapabilityTool executes a model-invoked MCP resource or prompt tool when enabled and allowlisted.
func (c *Client) CallCapabilityTool(ctx context.Context, name string, args map[string]any) (contract.ToolCallResult, bool, error) {
	if c == nil {
		return contract.ToolCallResult{}, false, fmt.Errorf("mcp client is nil")
	}
	pfx := c.capabilityPrefix()
	if !strings.HasPrefix(name, pfx) {
		return contract.ToolCallResult{}, false, nil
	}
	action := strings.TrimPrefix(name, pfx)
	if c.resourcesEnabled {
		if res, handled, err := c.callResourceAction(ctx, action, args); handled {
			return res, true, err
		}
	}
	if c.promptsEnabled {
		if res, handled, err := c.callPromptAction(ctx, action, args); handled {
			return res, true, err
		}
	}
	return contract.ToolCallResult{}, false, nil
}

// callResourceAction dispatches list_resources, list_resource_templates, and read_resource with allowlist checks.
func (c *Client) callResourceAction(ctx context.Context, action string, args map[string]any) (contract.ToolCallResult, bool, error) {
	switch action {
	case "list_resources":
		items, err := c.ListResources(ctx)
		if err != nil {
			return contract.ToolCallResult{}, true, err
		}
		return contract.ToolCallResult{Output: filterAllowedResources(items, c.resourcesAllow)}, true, nil
	case "list_resource_templates":
		items, err := c.ListResourceTemplates(ctx)
		if err != nil {
			return contract.ToolCallResult{}, true, err
		}
		return contract.ToolCallResult{Output: items}, true, nil
	case "read_resource":
		uri := stringArg(args, "uri")
		if !isURIAllowed(uri, c.resourcesAllow) {
			return contract.ToolCallResult{IsErr: true, Error: fmt.Sprintf("resource %q is not allowlisted", uri)}, true, fmt.Errorf("resource %q is not allowlisted", uri)
		}
		contents, err := c.ReadResource(ctx, uri)
		if err != nil {
			return contract.ToolCallResult{}, true, err
		}
		return contract.ToolCallResult{Output: contents}, true, nil
	default:
		return contract.ToolCallResult{}, false, nil
	}
}

// callPromptAction dispatches list_prompts and get_prompt with allowlist checks.
func (c *Client) callPromptAction(ctx context.Context, action string, args map[string]any) (contract.ToolCallResult, bool, error) {
	switch action {
	case "list_prompts":
		items, err := c.ListPrompts(ctx)
		if err != nil {
			return contract.ToolCallResult{}, true, err
		}
		return contract.ToolCallResult{Output: filterAllowedPrompts(items, c.promptsAllow)}, true, nil
	case "get_prompt":
		promptName := stringArg(args, "name")
		if !isNameAllowed(promptName, c.promptsAllow) {
			return contract.ToolCallResult{IsErr: true, Error: fmt.Sprintf("prompt %q is not allowlisted", promptName)}, true, fmt.Errorf("prompt %q is not allowlisted", promptName)
		}
		promptArgs, _ := args["arguments"].(map[string]any)
		res, err := c.GetPrompt(ctx, promptName, promptArgs)
		if err != nil {
			return contract.ToolCallResult{}, true, err
		}
		return contract.ToolCallResult{Output: res}, true, nil
	default:
		return contract.ToolCallResult{}, false, nil
	}
}

// filterAllowedResources filters resource entries; nil allows all, non-nil empty denies all.
func filterAllowedResources(items []Resource, allow []string) []Resource {
	// Treat nil as unrestricted default; non-nil empty explicitly disables all resources.
	if allow == nil {
		return items
	}
	if len(allow) == 0 {
		return []Resource{}
	}
	var out []Resource
	for _, r := range items {
		if isURIAllowed(r.URI, allow) {
			out = append(out, r)
		}
	}
	return out
}

// filterAllowedPrompts filters prompt entries; nil allows all, non-nil empty denies all.
func filterAllowedPrompts(items []Prompt, allow []string) []Prompt {
	// Treat nil as unrestricted default; non-nil empty explicitly disables all prompts.
	if allow == nil {
		return items
	}
	if len(allow) == 0 {
		return []Prompt{}
	}
	var out []Prompt
	for _, p := range items {
		if isNameAllowed(p.Name, allow) {
			out = append(out, p)
		}
	}
	return out
}

// isURIAllowed checks exact match or trailing-wildcard prefix match; nil allows non-empty URIs, non-nil empty denies all.
func isURIAllowed(uri string, allow []string) bool {
	// Treat nil as unrestricted default; non-nil empty explicitly disables all resources.
	if allow == nil {
		return uri != ""
	}
	if len(allow) == 0 {
		return false
	}
	for _, pattern := range allow {
		if pattern == uri || (strings.HasSuffix(pattern, "*") && strings.HasPrefix(uri, strings.TrimSuffix(pattern, "*"))) {
			return true
		}
	}
	return false
}

// isNameAllowed checks exact match membership; nil allows non-empty names, non-nil empty denies all.
func isNameAllowed(name string, allow []string) bool {
	// Treat nil as unrestricted default; non-nil empty explicitly disables all prompts.
	if allow == nil {
		return name != ""
	}
	if len(allow) == 0 {
		return false
	}
	for _, item := range allow {
		if item == name {
			return true
		}
	}
	return false
}

// stringArg reads a trimmed string argument from a tool input map.
func stringArg(args map[string]any, key string) string {
	v, _ := args[key].(string)
	return strings.TrimSpace(v)
}

// MCPResourceEvent carries a lifecycle or update notification emitted by MCPSubscription.
type MCPResourceEvent struct {
	Server     string
	URI        string
	Event      string
	Contents   []ResourceContent
	Err        error
	ReceivedAt time.Time
}

// SubscriptionConfig configures background MCP resource subscriptions.
type SubscriptionConfig struct {
	URIs            []string
	ReadOnStart     bool
	ReadOnReconnect bool
	HandlerTimeout  time.Duration
	PollInterval    time.Duration
}

// SubscriptionHandler receives resource subscription events with a bounded timeout context.
type SubscriptionHandler func(ctx context.Context, ev MCPResourceEvent)

// MCPSubscription manages background resources/subscribe registrations and event delivery.
type MCPSubscription struct {
	client     *Client
	cfg        SubscriptionConfig
	handler    SubscriptionHandler
	mu         sync.Mutex
	cancel     context.CancelFunc
	updates    chan string
	reconnects chan struct{}
	wg         sync.WaitGroup
}

// NewMCPSubscription creates a background subscription manager for client and cfg.
func NewMCPSubscription(client *Client, cfg SubscriptionConfig, handler SubscriptionHandler) *MCPSubscription {
	return &MCPSubscription{
		client:     client,
		cfg:        cfg,
		handler:    handler,
		updates:    make(chan string, 32),
		reconnects: make(chan struct{}, 1),
	}
}

// Start subscribes to all configured URIs and launches the background dispatch loop.
func (s *MCPSubscription) Start(ctx context.Context) error {
	if s == nil || s.client == nil {
		return fmt.Errorf("subscription client is nil")
	}
	if len(s.cfg.URIs) == 0 {
		return fmt.Errorf("subscription requires at least one URI")
	}
	subCtx, cancel := context.WithCancel(ctx)
	s.mu.Lock()
	s.cancel = cancel
	s.mu.Unlock()
	// Bind incoming notifications/resources/updated frames from streaming transports onto NotifyUpdated.
	s.bindNotificationDispatch()
	for _, uri := range s.cfg.URIs {
		if err := s.client.Subscribe(subCtx, uri); err != nil {
			cancel()
			return fmt.Errorf("subscribe %q: %w", uri, err)
		}
		if s.cfg.ReadOnStart {
			s.emitRead(subCtx, uri, "start")
		}
	}
	s.wg.Add(1)
	go s.runLoop(subCtx)
	return nil
}

// bindNotificationDispatch routes server-pushed notifications/resources/updated events to NotifyUpdated.
func (s *MCPSubscription) bindNotificationDispatch() {
	type notificationSetter interface {
		SetNotificationHandler(func(method string, params json.RawMessage))
	}
	setter, ok := s.client.transport.(notificationSetter)
	// Skip binding cleanly for transports (like plain POST HTTP) that do not hold a server push channel.
	if !ok {
		return
	}
	setter.SetNotificationHandler(func(method string, params json.RawMessage) {
		if method != "notifications/resources/updated" {
			return
		}
		var payload struct {
			URI string `json:"uri"`
		}
		if err := json.Unmarshal(params, &payload); err == nil && strings.TrimSpace(payload.URI) != "" {
			s.NotifyUpdated(strings.TrimSpace(payload.URI))
		}
	})
}

// NotifyUpdated enqueues a server-pushed update notification for uri without blocking callers.
func (s *MCPSubscription) NotifyUpdated(uri string) {
	select {
	case s.updates <- uri:
	default:
	}
}

// NotifyReconnected signals the subscription loop to re-subscribe and optionally re-read when ReadOnReconnect is enabled.
func (s *MCPSubscription) NotifyReconnected() {
	// Coalesce bursty reconnect signals so callers never block waiting for the loop goroutine.
	select {
	case s.reconnects <- struct{}{}:
	default:
	}
}

// Stop cancels the background subscription loop and waits for clean goroutine shutdown.
func (s *MCPSubscription) Stop() {
	s.mu.Lock()
	cancel := s.cancel
	s.cancel = nil
	s.mu.Unlock()
	if cancel != nil {
		cancel()
	}
	s.wg.Wait()
}

// ActiveURIs returns a copy of the URIs managed by this subscription.
func (s *MCPSubscription) ActiveURIs() []string {
	return append([]string(nil), s.cfg.URIs...)
}

// runLoop processes pushed URI updates, reconnect signals, and optional polling until cancelled.
func (s *MCPSubscription) runLoop(ctx context.Context) {
	defer s.wg.Done()
	var tick <-chan time.Time
	if s.cfg.PollInterval > 0 {
		ticker := time.NewTicker(s.cfg.PollInterval)
		defer ticker.Stop()
		tick = ticker.C
	}
	needsReconnect := false
	for {
		select {
		case <-ctx.Done():
			return
		case <-s.reconnects:
			needsReconnect = s.handleReconnect(ctx)
		case uri := <-s.updates:
			// Flag failed reads so the next poll or reconnect signal re-subscribes all URIs.
			if !s.emitRead(ctx, uri, "update") {
				needsReconnect = true
			}
		case <-tick:
			needsReconnect = s.handlePollTick(ctx, needsReconnect)
		}
	}
}

// handlePollTick recovers subscriptions after errors or emits regular poll update reads.
func (s *MCPSubscription) handlePollTick(ctx context.Context, needsReconnect bool) bool {
	// Re-subscribe when a prior read or subscribe failed so updates resume cleanly.
	if needsReconnect {
		return s.handleReconnect(ctx)
	}
	failed := false
	for _, uri := range s.cfg.URIs {
		if !s.emitRead(ctx, uri, "update") {
			failed = true
		}
	}
	return failed
}

// handleReconnect re-subscribes all managed URIs and emits reconnect reads when ReadOnReconnect is enabled.
func (s *MCPSubscription) handleReconnect(ctx context.Context) bool {
	failed := false
	for _, uri := range s.cfg.URIs {
		// Abort silently when the subscription is shutting down.
		if ctx.Err() != nil {
			return true
		}
		if err := s.client.Subscribe(ctx, uri); err != nil {
			s.deliverEvent(ctx, uri, "error", nil, err)
			failed = true
			continue
		}
		// Refresh state immediately after re-subscribing only when ReadOnReconnect is requested.
		if s.cfg.ReadOnReconnect && !s.emitRead(ctx, uri, "reconnect") {
			failed = true
		}
	}
	return failed
}

// emitRead fetches uri contents, delivers an MCPResourceEvent, and returns whether the read succeeded.
func (s *MCPSubscription) emitRead(ctx context.Context, uri, eventKind string) bool {
	if s.handler == nil {
		return true
	}
	contents, err := s.client.ReadResource(ctx, uri)
	if err != nil {
		s.deliverEvent(ctx, uri, "error", nil, err)
		return false
	}
	s.deliverEvent(ctx, uri, eventKind, contents, nil)
	return true
}

// deliverEvent invokes the configured handler under an optional timeout context.
func (s *MCPSubscription) deliverEvent(ctx context.Context, uri, eventKind string, contents []ResourceContent, err error) {
	if s.handler == nil {
		return
	}
	ev := MCPResourceEvent{
		Server:     s.client.name,
		URI:        uri,
		Event:      eventKind,
		Contents:   contents,
		Err:        err,
		ReceivedAt: time.Now().UTC(),
	}
	hCtx, cancel := withOptionalTimeout(ctx, s.cfg.HandlerTimeout)
	defer cancel()
	s.handler(hCtx, ev)
}
