// Binds portable private units to the same runtime interfaces used by native Go applications.
package goappbridge

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"strings"
	"sync/atomic"

	"harnest.dev/harnest/internal/agentir"
	"harnest.dev/harnest/internal/goruntime"
	"harnest.dev/harnest/internal/goruntime/contract"
	"harnest.dev/harnest/internal/goruntime/evals"
	"harnest.dev/harnest/internal/goruntime/httpserver"
)

// unitProvider scopes calls and mutable worker state to one binding on one runtime.
type unitProvider struct {
	agentir.BindingSpec
	id       string
	executor contract.ToolExecutor
	sequence atomic.Uint64
}

// invoke serializes requests identically for in-memory callbacks and external units.
func (p *unitProvider) invoke(ctx context.Context, path string, body, target any, emit contract.EmitFunc) error {
	data, err := json.Marshal(body)
	// Reject non-wire values before dispatch so transports cannot diverge.
	if err != nil {
		return err
	}
	var input map[string]any
	if err = json.Unmarshal(data, &input); err != nil {
		return err
	}
	key := fmt.Sprintf("%s_%d", p.id, p.sequence.Add(1))
	req := contract.ToolCallRequest{
		Name: p.id, CallID: key, InvocationID: key, SessionID: contract.SessionIDFromContext(ctx),
		Principal: contract.Principal{UserID: contract.RunUserFromContext(ctx)}, ModelEmit: emit,
		Input: map[string]any{"name": p.Name, "operation": strings.ReplaceAll(strings.TrimPrefix(path, "/"), "/", "."), "input": nonNilMap(input)},
	}
	result, err := p.executor.Execute(ctx, req)
	// A provider cannot defer work or suspend an internal service operation.
	if err != nil {
		return err
	}
	if result.IsErr {
		return errors.New(result.Error)
	}
	if result.Suspend != nil || result.Effects != nil {
		return fmt.Errorf("%s requires a direct result", p.Kind)
	}
	// Commands such as put and delete only acknowledge success.
	if target == nil {
		return nil
	}
	out, err := json.Marshal(result.Output)
	if err != nil {
		return err
	}
	return json.Unmarshal(out, target)
}

// BindProvider attaches one validated SDK registration without modifying process-global registries.
func BindProvider(opts *goruntime.BuildOptions, b agentir.BindingSpec, id string, exec contract.ToolExecutor) error {
	p := &unitProvider{BindingSpec: b, id: id, executor: exec}
	bridge := &Bridge{provider: p}
	switch b.Kind {
	// Reuse the existing typed store and capability proxies for both protocols.
	case "sessionStore", "assetStore", "memoryStore", "durabilityStore", "durabilityCodec", "mcpOAuthStore", "customStore":
		return bridge.bindStore(opts)
	case "skillSource", "sandboxProvider", "credentialProvider", "spanExporter":
		return bridge.bindService(opts)
	// Model requests and token policies also need per-call context and streaming.
	case "modelProvider", "modelLifecycle":
		return p.bindModel(opts)
	// Online scoring and delivery can be enabled independently.
	case "onlineEvaluator":
		opts.OnlineEvaluator = p.score
	case "evalExporter":
		opts.EvalExporter = p
	case "interaction":
		opts.Interaction = p
	case "tokenCounter", "tokenObserver", "toolSelector", "requestTransform", "tokenScope":
		p.bindTokens(opts)
	// The runtime owns start, dispatch and reverse-order cleanup.
	case "resource":
		opts.Resources = append(opts.Resources, p)
	case "httpRoute":
		return p.bindRoute(opts)
	default:
		return fmt.Errorf("unsupported application binding %q", b.Kind)
	}
	return nil
}

// bindStore refuses to shadow an existing backend, including a native Go registration.
func (b *Bridge) bindStore(o *goruntime.BuildOptions) error {
	p := b.provider
	taken := map[string]bool{"sessionStore": o.SessionStore != nil, "assetStore": o.AssetStore != nil,
		"memoryStore": o.MemoryStore != nil, "durabilityStore": o.DurabilityStore != nil,
		"durabilityCodec": o.DurabilityCodec != nil, "mcpOAuthStore": o.MCPOAuthTokenStore != nil,
		"customStore": o.CustomStores[p.Name] != nil}
	// Selecting a second owner could silently route data into a different store.
	if taken[p.Kind] {
		return fmt.Errorf("%s %q already configured", p.Kind, p.Name)
	}
	// Bind portable MCP OAuth stores directly without legacy Go-only HTTP bridge capabilities.
	if p.Kind == "mcpOAuthStore" {
		o.MCPOAuthTokenStore = newMCPOAuthStoreProxy(p)
		return nil
	}
	caps := Capabilities{SessionStore: p.Kind == "sessionStore", AssetStore: p.Kind == "assetStore",
		MemoryStore: p.Kind == "memoryStore", DurabilityStore: p.Kind == "durabilityStore", DurabilityCodec: p.Kind == "durabilityCodec"}
	// Only custom stores use names.
	if p.Kind == "customStore" {
		caps.CustomStores = []string{p.Name}
	}
	b.wireStorageProxies(caps, o)
	return nil
}

// bindService attaches a named service or singleton to the current runtime.
func (b *Bridge) bindService(o *goruntime.BuildOptions) error {
	p := b.provider
	caps := Capabilities{}
	switch p.Kind {
	// Existing native registrations retain exclusive ownership of their keys.
	case "credentialProvider":
		if o.CredentialProvider != nil {
			return errors.New("credential provider already configured")
		}
		caps.CredentialProvider = true
	case "skillSource":
		if o.SkillSources[p.Name] != nil {
			return fmt.Errorf("skill source %q already configured", p.Name)
		}
		caps.SkillSources = []string{p.Name}
	case "sandboxProvider":
		if o.SandboxProviders[p.Name] != nil {
			return fmt.Errorf("sandbox provider %q already configured", p.Name)
		}
		caps.SandboxProviders = []string{p.Name}
	// Multiple exporters receive the same completed spans.
	case "spanExporter":
		caps.TelemetryExporter = true
	}
	b.populateStoresAndProviders(caps, o)
	return nil
}

// score evaluates one leased event on a persistent private worker.
func (p *unitProvider) score(ctx context.Context, lease evals.EvaluationLease) (map[string]any, error) {
	var scores map[string]any
	err := p.invoke(ctx, "eval.score", lease, &scores, nil)
	return scores, err
}

// Export delivers a redacted capture to the application sink.
func (p *unitProvider) Export(ctx context.Context, event evals.ExportEvent) error {
	event.Payload = evals.RedactMap(event.Payload)
	return p.invoke(ctx, "eval.export", event, nil, nil)
}

// RequestApproval sends a live request only to the application's trusted responder.
func (p *unitProvider) RequestApproval(ctx context.Context, req contract.ApprovalRequest) (contract.ApprovalDecision, error) {
	var answer contract.ApprovalDecision
	err := p.invoke(ctx, "approval.request", req, &answer, nil)
	return answer, err
}

// RequestClientTool returns the application's client result or a typed error.
func (p *unitProvider) RequestClientTool(ctx context.Context, req contract.ClientToolRequest) (contract.ToolCallResult, error) {
	var result contract.ToolCallResult
	err := p.invoke(ctx, "client_tool.request", req, &result, nil)
	return result, err
}

// ResourceName identifies the public projection independently of the private worker ID.
func (p *unitProvider) ResourceName() string { return p.Name }

// ReadResource asks the owner for a serializable value without exposing its private state.
func (p *unitProvider) ReadResource(ctx context.Context) (any, error) {
	var value any
	err := p.invoke(ctx, "resource.get", nil, &value, nil)
	return value, err
}

// Start opens a managed application resource on its persistent worker.
func (p *unitProvider) Start(ctx context.Context) error {
	return p.invoke(ctx, "resource.start", nil, nil, nil)
}

// Close releases a managed resource before the owning worker is terminated.
func (p *unitProvider) Close(ctx context.Context) error {
	return p.invoke(ctx, "resource.close", nil, nil, nil)
}

// bindRoute checks patterns before HTTP server construction, including conflicting registrations.
func (p *unitProvider) bindRoute(opts *goruntime.BuildOptions) (err error) {
	defer func() {
		// ServeMux reports invalid patterns and conflicts by panicking.
		if recover() != nil {
			err = fmt.Errorf("invalid or conflicting route %q", p.Name)
		}
	}()
	mux := http.NewServeMux()
	for _, r := range opts.CustomRoutes {
		mux.Handle(r.Pattern, r.Handler)
	}
	mux.Handle(p.Name, p)
	opts.CustomRoutes = append(opts.CustomRoutes, httpserver.CustomRoute{Pattern: p.Name, Handler: p})
	return nil
}

// ServeHTTP transports binary bodies as base64 and leaves request authentication to the shared server.
func (p *unitProvider) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	data, err := io.ReadAll(http.MaxBytesReader(w, r.Body, maxBridgeResponseBytes))
	// Never dispatch a truncated body.
	if err != nil {
		http.Error(w, "invalid request body", http.StatusBadRequest)
		return
	}
	headers := r.Header.Clone()
	headers.Del("Authorization")
	headers.Del("Cookie")
	req := map[string]any{"method": r.Method, "url": r.URL.RequestURI(), "headers": headers, "body": data}
	var resp struct {
		Status  int
		Headers http.Header
		Body    []byte
	}
	err = p.invoke(r.Context(), "http.request", req, &resp, nil)
	// Provider errors may contain private details and cannot be returned verbatim.
	if err != nil || resp.Status < 200 || resp.Status > 599 {
		http.Error(w, "invalid route response", http.StatusBadGateway)
		return
	}
	copyProxyResponseHeaders(w.Header(), resp.Headers)
	w.WriteHeader(resp.Status)
	_, _ = w.Write(resp.Body)
}
