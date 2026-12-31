// Package goruntime assembles the native Go runtime (store, MCP, skills, tools, loops, graphs, and HTTP server) from agent-ir.
package goruntime

import (
	"context"
	"errors"
	"fmt"
	"io"
	"maps"
	"slices"

	"harnest.dev/harnest/internal/agentir"
	"harnest.dev/harnest/internal/goruntime/assets"
	"harnest.dev/harnest/internal/goruntime/contract"
)

// WiredRuntime bundles a built Runtime with cleanup tracking for WASM, Python unit, and external loop handles.
type WiredRuntime struct {
	*Runtime
	closers  []io.Closer
	listener embeddedListener
}

// Close drains the runtime while its provider workers can still receive callbacks.
func (w *WiredRuntime) Close() error {
	// Guard against closing a nil wrapper during initialization cleanup.
	if w == nil {
		return nil
	}
	// Resource shutdown and final telemetry can still call providers owned by workers.
	firstErr := w.listener.close()
	// Shutdown still releases resources if draining the listener timed out.
	if w.Runtime != nil {
		firstErr = errors.Join(firstErr, w.Runtime.Close())
	}
	for _, closer := range w.closers {
		if closer == nil {
			continue
		}
		if err := closer.Close(); err != nil && firstErr == nil {
			firstErr = err
		}
	}
	return firstErr
}

// InteractionProvider answers inline unit requests in applications with a live responder.
type InteractionProvider interface {
	RequestApproval(context.Context, contract.ApprovalRequest) (contract.ApprovalDecision, error)
	RequestClientTool(context.Context, contract.ClientToolRequest) (contract.ToolCallResult, error)
}

// BuildFull constructs a complete Runtime wired with WASM (wazero), process/Python units, and LoopProtocol support.
func BuildFull(ctx context.Context, doc *agentir.Document, baseDir string, opts BuildOptions) (*WiredRuntime, error) {
	// Reject nil IR documents upfront before creating tool factories or sidecar processes.
	if doc == nil {
		return nil, fmt.Errorf("agent-ir document is nil")
	}
	var rtPtr *Runtime
	cb := &wiredCallbacks{rt: &rtPtr, custom: opts.Callbacks}
	closers := append([]io.Closer(nil), opts.Closers...)
	merged := applyDefaultFactories(doc, cb, opts, &closers)
	// Provider hooks share the same worker factories and cleanup as all other units.
	if err := bindProviders(ctx, doc, baseDir, &merged); err != nil {
		closeAll(closers)
		return nil, err
	}
	rt, err := Build(ctx, doc, baseDir, merged)
	// Clean up any executors or external loops that started before Build failed.
	if err != nil {
		closeAll(closers)
		return nil, err
	}
	rtPtr = rt
	return &WiredRuntime{Runtime: rt, closers: closers}, nil
}

// bindProviders resolves each private implementation once, keeping state per runtime.
func bindProviders(ctx context.Context, doc *agentir.Document, baseDir string, opts *BuildOptions) error {
	// Do not require an app bridge for a project without extra services.
	if len(doc.Runtime.Bindings) == 0 {
		return nil
	}
	if opts.BindProvider == nil {
		return fmt.Errorf("runtime bindings require a provider adapter")
	}
	// Validate the complete set before any callback can open a resource.
	if err := doc.ValidateDeep(); err != nil {
		return err
	}
	for _, id := range slices.Sorted(maps.Keys(doc.Runtime.Bindings)) {
		spec := doc.Hooks[id]
		tool := syntheticToolSpec(spec.Name, spec.Description, spec.Runtime, spec.TimeoutSeconds)
		exec, err := resolveToolExecutor(ctx, id, tool, baseDir, *opts)
		// A missing implementation cannot degrade to a builtin provider.
		if err != nil {
			return fmt.Errorf("resolve provider %q: %w", id, err)
		}
		// Do not create a proxy that would panic on its first operation.
		if exec == nil {
			return fmt.Errorf("provider %q has no executor", id)
		}
		if err := opts.BindProvider(opts, doc.Runtime.Bindings[id], id, exec); err != nil {
			return fmt.Errorf("bind provider %q: %w", id, err)
		}
	}
	return nil
}

// bindTokenPolicy preserves IR limits while adding per-agent host callbacks.
func bindTokenPolicy(spec *agentir.TokenPolicySpec, callbacks *contract.TokenPolicy) *contract.TokenPolicy {
	p := convertTokenPolicy(spec)
	// An agent may have only static controls or no policy at all.
	if callbacks == nil {
		return p
	}
	if p == nil {
		p = &contract.TokenPolicy{}
	}
	p.ToolSelector, p.RequestTransform = callbacks.ToolSelector, callbacks.RequestTransform
	p.CountTokens, p.Observer = callbacks.CountTokens, callbacks.Observer
	return p
}

// applyDefaultFactories injects WASM, process/Python unit, and LoopProtocol factories while preserving all caller options.
func applyDefaultFactories(
	doc *agentir.Document,
	cb contract.HarnessCallbacks,
	opts BuildOptions,
	closers *[]io.Closer,
) BuildOptions {
	merged := opts
	// Provide runtime-backed callbacks unless the caller supplied a complete custom implementation.
	if merged.Callbacks == nil {
		merged.Callbacks = cb
	}
	merged.ToolFactory = defaultToolFactory(doc, cb, opts.ToolFactory, closers)
	return merged
}

// defaultToolFactory resolves wasm, process_unit and python_unit units while honoring caller overrides.
func defaultToolFactory(
	doc *agentir.Document,
	cb contract.HarnessCallbacks,
	custom ToolFactory,
	closers *[]io.Closer,
) ToolFactory {
	builtin := sharedPrivateWorkers(doc, func(ctx context.Context, _ string, spec agentir.ToolSpec, baseDir string) (contract.ToolExecutor, error) {
		return buildBuiltinToolExecutor(ctx, doc, spec, baseDir, cb, closers)
	})
	return func(ctx context.Context, id string, spec agentir.ToolSpec, baseDir string) (contract.ToolExecutor, error) {
		// Defer to an explicit caller factory first so tests or plugins can override specific units.
		if custom != nil {
			exec, err := custom(ctx, id, spec, baseDir)
			if err == nil && exec != nil {
				return exec, nil
			}
			// Propagate explicit custom factory errors immediately.
			if err != nil {
				return nil, err
			}
		}
		return builtin(ctx, id, spec, baseDir)
	}
}

// buildBuiltinToolExecutor constructs a wazero WASM, process_unit or pyunit Python executor for IR tools, tasks, crons, and hooks.
func buildBuiltinToolExecutor(
	ctx context.Context,
	doc *agentir.Document,
	spec agentir.ToolSpec,
	baseDir string,
	cb contract.HarnessCallbacks,
	closers *[]io.Closer,
) (contract.ToolExecutor, error) {
	// Client tools execute in the caller session and never construct a server-side executor.
	if spec.Options != nil && spec.Options.ClientTool {
		return nil, nil
	}
	if build := unitBuilders[spec.Runtime.Kind]; build != nil {
		return build(ctx, doc, spec, baseDir, cb, closers)
	}
	return nil, fmt.Errorf("unsupported tool runtime.kind %q for tool %q", spec.Runtime.Kind, spec.Name)
}

// Each optional unit implementation registers its own factory so an unused
// worker cannot retain its transport or engine through a shared switch.
type unitBuilder func(context.Context, *agentir.Document, agentir.ToolSpec, string, contract.HarnessCallbacks, *[]io.Closer) (contract.ToolExecutor, error)

var unitBuilders = map[string]unitBuilder{}

type exposedToolsRunnable struct {
	inner contract.Runnable
	doc   *agentir.Document
	rt    **Runtime
}

// collectSchemas gathers declared IR tool schemas and connected MCP filtered tool schemas.
func (e *exposedToolsRunnable) collectSchemas() []contract.ToolSchema {
	out := toolSchemasFromIR(e.doc.Tools)
	// Include live MCP tool schemas once the runtime finishes assembling MCP clients.
	if e.rt == nil || *e.rt == nil {
		return out
	}
	for _, client := range (*e.rt).MCPClients {
		if client == nil {
			continue
		}
		out = append(out, client.Tools()...)
	}
	return out
}

// Run forwards RunRequest with declared Fused and MCP tools attached when callers did not pre-populate Tools.
func (e *exposedToolsRunnable) Run(ctx context.Context, req contract.RunRequest, emit contract.EmitFunc) (contract.RunResult, error) {
	// Populate exposed tools only when caller did not supply an explicit override list.
	if len(req.Tools) == 0 {
		req.Tools = e.collectSchemas()
	}
	return e.inner.Run(ctx, req, emit)
}

// Resume forwards ResumeRequest with declared Fused and MCP tools attached when callers did not pre-populate Tools.
func (e *exposedToolsRunnable) Resume(ctx context.Context, req contract.ResumeRequest, emit contract.EmitFunc) (contract.RunResult, error) {
	// Keep exposed tool definitions available across resumed external loop turns.
	if len(req.Tools) == 0 {
		req.Tools = e.collectSchemas()
	}
	return e.inner.Resume(ctx, req, emit)
}

// toolSchemasFromIR converts IR tool declarations into LoopProtocol ToolSchema descriptors.
func toolSchemasFromIR(tools map[string]agentir.ToolSpec) []contract.ToolSchema {
	out := make([]contract.ToolSchema, 0, len(tools))
	for id, spec := range tools {
		name := spec.Name
		if name == "" {
			name = id
		}
		desc := ""
		if spec.Description != nil {
			desc = *spec.Description
		}
		out = append(out, contract.ToolSchema{Name: name, Description: desc, InputSchema: spec.InputSchema})
	}
	return out
}

// closeAll releases any already-opened sidecar resources during error teardown.
func closeAll(closers []io.Closer) {
	for _, closer := range closers {
		if closer != nil {
			_ = closer.Close()
		}
	}
}

// wiredCallbacks implements all 13 contract.HarnessCallbacks methods backed by the assembled Runtime.
type wiredCallbacks struct {
	rt     **Runtime
	custom contract.HarnessCallbacks
}

// runtime returns the assembled Runtime pointer or an error if initialization has not finished.
func (w *wiredCallbacks) runtime() (*Runtime, error) {
	if w.rt == nil || *w.rt == nil {
		return nil, fmt.Errorf("runtime not initialized")
	}
	return *w.rt, nil
}

// CallTool routes reverse callbacks to a custom override first or the assembled runtime tool and MCP catalogs.
func (w *wiredCallbacks) CallTool(ctx context.Context, req contract.ToolCallRequest) (contract.ToolCallResult, error) {
	if w.custom != nil {
		return w.custom.CallTool(ctx, req)
	}
	rt, err := w.runtime()
	if err != nil {
		return contract.ToolCallResult{}, err
	}
	return dispatchWiredTool(ctx, rt, req)
}

// dispatchWiredTool resolves a tool call by IR tool ID, spec.Name, connected MCP tool catalog, or MCP capability tools.
func dispatchWiredTool(ctx context.Context, rt *Runtime, req contract.ToolCallRequest) (contract.ToolCallResult, error) {
	if exec := findIRToolExecutor(rt, req.Name); exec != nil {
		return exec.Execute(ctx, req)
	}
	if serverID, client, ok := findMCPToolClient(rt, req.Name); ok {
		res, err := executeMCPToolWithHooks(ctx, rt.Hooks, serverID, client, req.Name, req)
		// Surface OAuth-required errors as structured actionable tool results for external loops too.
		if err != nil && formatMCPOAuthRequired != nil {
			if formatted, isOAuth := formatMCPOAuthRequired(err); isOAuth {
				return formatted, nil
			}
		}
		return res, err
	}
	if serverID, client, ok := findMCPCapabilityClient(rt, req.Name); ok {
		res, err := executeMCPCapabilityWithHooks(ctx, rt.Hooks, serverID, client, req.Name, req)
		// Surface OAuth-required errors as structured actionable tool results for external capability calls too.
		if err != nil && formatMCPOAuthRequired != nil {
			if formatted, isOAuth := formatMCPOAuthRequired(err); isOAuth {
				return formatted, nil
			}
		}
		return res, err
	}
	return contract.ToolCallResult{IsErr: true, Error: fmt.Sprintf("unknown tool %q", req.Name)}, nil
}

// findMCPCapabilityClient locates a connected MCP client exposing a resource or prompt capability tool by name.
func findMCPCapabilityClient(rt *Runtime, name string) (string, mcpClient, bool) {
	if mcpCapabilityTools == nil {
		return "", nil, false
	}
	for serverID, client := range rt.MCPClients {
		if client == nil {
			continue
		}
		for _, schema := range mcpCapabilityTools(client) {
			if schema.Name == name {
				return serverID, client, true
			}
		}
	}
	return "", nil, false
}

// findIRToolExecutor looks up a tool executor by IR tool ID first, then by declared ToolSpec.Name.
func findIRToolExecutor(rt *Runtime, name string) contract.ToolExecutor {
	if exec, ok := rt.Tools[name]; ok && exec != nil {
		return exec
	}
	if rt.Document == nil {
		return nil
	}
	for id, spec := range rt.Document.Tools {
		if spec.Name == name && rt.Tools[id] != nil {
			return rt.Tools[id]
		}
	}
	return nil
}

// findMCPToolClient locates a connected MCP client and server ID exposing the requested policy-filtered tool name.
func findMCPToolClient(rt *Runtime, name string) (string, mcpClient, bool) {
	for serverID, client := range rt.MCPClients {
		if client == nil {
			continue
		}
		for _, schema := range client.Tools() {
			if schema.Name == name {
				return serverID, client, true
			}
		}
	}
	return "", nil, false
}

// RequestApproval delegates approval requests to an explicit callback handler or suspends when none is configured.
func (w *wiredCallbacks) RequestApproval(ctx context.Context, req contract.ApprovalRequest) (contract.ApprovalDecision, error) {
	if w.custom != nil {
		return w.custom.RequestApproval(ctx, req)
	}
	// A registered responder handles live requests. Ordinary suspensions retain the existing path.
	if rt, err := w.runtime(); err == nil && rt.interaction != nil {
		return rt.interaction.RequestApproval(ctx, req)
	}
	return contract.ApprovalDecision{}, fmt.Errorf("interactive approval for tool %q: %w", req.ToolName, contract.ErrSuspendPending)
}

// RequestClientTool delegates browser/client tool calls to an explicit callback handler or suspends when none is configured.
func (w *wiredCallbacks) RequestClientTool(ctx context.Context, req contract.ClientToolRequest) (contract.ToolCallResult, error) {
	if w.custom != nil {
		return w.custom.RequestClientTool(ctx, req)
	}
	// A registered responder handles live requests. Ordinary suspensions retain the existing path.
	if rt, err := w.runtime(); err == nil && rt.interaction != nil {
		return rt.interaction.RequestClientTool(ctx, req)
	}
	return contract.ToolCallResult{}, fmt.Errorf("client tool %q: %w", req.Name, contract.ErrSuspendPending)
}

// GetState reads session state from the assembled session store when no custom callback overrides it.
func (w *wiredCallbacks) GetState(ctx context.Context, sessionID string) (map[string]any, error) {
	if w.custom != nil {
		return w.custom.GetState(ctx, sessionID)
	}
	rt, err := w.runtime()
	if err != nil {
		return nil, err
	}
	if rt.Store == nil {
		return map[string]any{}, nil
	}
	rec, err := rt.Store.GetSession(ctx, sessionID)
	if err != nil {
		return nil, err
	}
	if rec == nil || rec.State == nil {
		return map[string]any{}, nil
	}
	return rec.State, nil
}

// GetJournal retrieves a durable step journal entry from the runtime session store.
func (w *wiredCallbacks) GetJournal(ctx context.Context, sessionID, key string) (any, bool, error) {
	if w.custom != nil {
		return w.custom.GetJournal(ctx, sessionID, key)
	}
	rt, err := w.runtime()
	if err != nil {
		return nil, false, err
	}
	// Report cache miss cleanly when no SessionStore backend is configured.
	if rt.Store == nil {
		return nil, false, nil
	}
	return rt.Store.GetJournal(ctx, sessionID, key)
}

// PutJournal stores a durable step journal entry in the runtime session store.
func (w *wiredCallbacks) PutJournal(ctx context.Context, sessionID, key string, value any) error {
	if w.custom != nil {
		return w.custom.PutJournal(ctx, sessionID, key, value)
	}
	rt, err := w.runtime()
	if err != nil {
		return err
	}
	// Ignore durable journal writes cleanly when no SessionStore backend is configured.
	if rt.Store == nil {
		return nil
	}
	return rt.Store.PutJournal(ctx, sessionID, key, value)
}

// GetAsset resolves invocation-local tool inputs before consulting persistent asset storage.
func (w *wiredCallbacks) GetAsset(ctx context.Context, assetID string) (*contract.AssetRecord, error) {
	// Temporary user files are available only on the current turn's callback context.
	if rec := assets.ToolFile(ctx, assetID); rec != nil {
		return rec, nil
	}
	if w.custom != nil {
		return w.custom.GetAsset(ctx, assetID)
	}
	rt, err := w.runtime()
	if err != nil {
		return nil, err
	}
	if rt.Assets == nil {
		return nil, fmt.Errorf("asset store unavailable")
	}
	return rt.Assets.Get(ctx, assetID)
}

// PutAsset writes a binary asset into the runtime AssetStore.
func (w *wiredCallbacks) PutAsset(ctx context.Context, req contract.AssetPutRequest) (*contract.AssetRecord, error) {
	if w.custom != nil {
		return w.custom.PutAsset(ctx, req)
	}
	rt, err := w.runtime()
	if err != nil {
		return nil, err
	}
	if rt.Assets == nil {
		return nil, fmt.Errorf("asset store unavailable")
	}
	return rt.Assets.Put(ctx, req)
}

// GetCredential resolves a credential via CredentialProvider ("audience" or "audience|scope1,scope2"), Principal.Credentials, or SecretResolver.
func (w *wiredCallbacks) GetCredential(ctx context.Context, name string, principal contract.Principal) (string, error) {
	if w.custom != nil {
		return w.custom.GetCredential(ctx, name, principal)
	}
	rt, err := w.runtime()
	if err != nil {
		return "", err
	}
	return resolveRuntimeCredential(ctx, rt, name, principal)
}

// ResolveCredentialWithScopes satisfies contract.ScopedCredentialCallbacks so explicit OAuth/provider scopes reach lifecycle.credentials.
func (w *wiredCallbacks) ResolveCredentialWithScopes(ctx context.Context, name string, scopes []string) (contract.Credential, error) {
	if scopedCustom, ok := w.custom.(contract.ScopedCredentialCallbacks); ok {
		return scopedCustom.ResolveCredentialWithScopes(ctx, name, scopes)
	}
	rt, err := w.runtime()
	if err != nil {
		return contract.Credential{}, err
	}
	// Preserve any inline "audience|scopes" notation when explicit scopes slice is empty.
	audience, parsedScopes := parseCredentialLookup(name)
	effectiveScopes := scopes
	if len(effectiveScopes) == 0 {
		effectiveScopes = parsedScopes
	}
	tok, err := resolveRuntimeCredentialWithScopes(ctx, rt, name, audience, effectiveScopes, contract.PrincipalFromContext(ctx))
	if err != nil {
		return contract.Credential{}, err
	}
	return contract.NewCredential(tok), nil
}

// RecordUnitLog satisfies contract.UnitLogCallbacks so worker ctx.Log/ctx.log lines export through Telemetry.RecordLog.
func (w *wiredCallbacks) RecordUnitLog(ctx context.Context, severity, body string, attrs map[string]any) {
	// Delegate to custom host callbacks first when an embedding host intercepts unit logs.
	if logCustom, ok := w.custom.(contract.UnitLogCallbacks); ok {
		logCustom.RecordUnitLog(ctx, severity, body, attrs)
		return
	}
	rt, err := w.runtime()
	// Skip silently when runtime or telemetry recorder is unavailable.
	if err != nil || rt == nil || rt.Telemetry == nil {
		return
	}
	rt.Telemetry.RecordLog(ctx, severity, body, attrs)
}

// RunSandbox executes code inside a declared sandbox profile, enforcing per-agent non-inheriting grants when agent context is set.
func (w *wiredCallbacks) RunSandbox(ctx context.Context, req contract.SandboxRunRequest) (contract.SandboxRunResult, error) {
	if w.custom != nil {
		return w.custom.RunSandbox(ctx, req)
	}
	rt, err := w.runtime()
	if err != nil {
		return contract.SandboxRunResult{}, err
	}
	// Enforce non-inheriting per-agent grants when executing on behalf of a named agent.
	if agentName := agentNameFromContext(ctx); agentName != "" && rt.SandboxRegistry != nil {
		return rt.SandboxRegistry.RunForAgent(ctx, agentName, req)
	}
	if rt.Sandboxes == nil {
		return contract.SandboxRunResult{}, fmt.Errorf("sandbox executor unavailable")
	}
	return rt.Sandboxes.Run(ctx, req)
}

// CallCustomStore dispatches a dynamic method call to a registered custom store.
func (w *wiredCallbacks) CallCustomStore(ctx context.Context, storeName, method string, args map[string]any) (any, error) {
	if w.custom != nil {
		return w.custom.CallCustomStore(ctx, storeName, method, args)
	}
	rt, err := w.runtime()
	if err != nil {
		return nil, err
	}
	if rt.CustomStores == nil {
		return nil, fmt.Errorf("custom store registry unavailable")
	}
	return rt.CustomStores.Call(ctx, storeName, method, args)
}

// DeferTask enqueues a deferred background task on the runtime work.Scheduler.
func (w *wiredCallbacks) DeferTask(ctx context.Context, effect contract.DeferTaskEffect) (string, error) {
	if w.custom != nil {
		return w.custom.DeferTask(ctx, effect)
	}
	rt, err := w.runtime()
	if err != nil {
		return "", err
	}
	if rt.Work == nil {
		return "", fmt.Errorf("task scheduler unavailable")
	}
	return rt.Work.Enqueue(ctx, effect)
}

// EmitUI validates the 64 KiB cap and forwards UI events to a custom sink or active SSE/WS turn channel.
func (w *wiredCallbacks) EmitUI(ctx context.Context, event map[string]any) error {
	if err := contract.ValidateUIEventSize(event); err != nil {
		return err
	}
	if w.custom != nil {
		return w.custom.EmitUI(ctx, event)
	}
	return emitUIToContextSink(ctx, event)
}
