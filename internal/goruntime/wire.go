// Package goruntime assembles the native Go runtime (store, MCP, skills, tools, loops, graphs, and HTTP server) from agent-ir.
package goruntime

import (
	"context"
	"fmt"
	"io"
	"net/http"
	"os"
	"strings"
	"time"

	"harnest.dev/harnest/internal/agentir"
	"harnest.dev/harnest/internal/goruntime/contract"
	"harnest.dev/harnest/internal/goruntime/loopclient"
	"harnest.dev/harnest/internal/goruntime/mcp"
	"harnest.dev/harnest/internal/goruntime/procunit"
	"harnest.dev/harnest/internal/goruntime/pyunit"
	"harnest.dev/harnest/internal/goruntime/wasm"
)

// WiredRuntime bundles a built Runtime with cleanup tracking for WASM, Python unit, and external loop handles.
type WiredRuntime struct {
	*Runtime
	closers []io.Closer
}

// Close releases all tool and external loop sidecars before shutting down core runtime resources.
func (w *WiredRuntime) Close() error {
	// Guard against closing a nil wrapper during initialization cleanup.
	if w == nil {
		return nil
	}
	var firstErr error
	for _, closer := range w.closers {
		if closer == nil {
			continue
		}
		if err := closer.Close(); err != nil && firstErr == nil {
			firstErr = err
		}
	}
	// Release core MCP and session store resources after sidecars have stopped.
	if w.Runtime != nil {
		if err := w.Runtime.Close(); err != nil && firstErr == nil {
			firstErr = err
		}
	}
	return firstErr
}

// BuildFull constructs a complete Runtime wired with WASM (wazero), Python unit (pyunit), and LoopProtocol (loopclient) support.
func BuildFull(ctx context.Context, doc *agentir.Document, baseDir string, opts BuildOptions) (*WiredRuntime, error) {
	// Reject nil IR documents upfront before creating tool factories or sidecar processes.
	if doc == nil {
		return nil, fmt.Errorf("agent-ir document is nil")
	}
	var rtPtr *Runtime
	cb := &wiredCallbacks{rt: &rtPtr, custom: opts.Callbacks}
	var closers []io.Closer
	merged := applyDefaultFactories(doc, cb, opts, &closers)
	rt, err := Build(ctx, doc, baseDir, merged)
	// Clean up any executors or external loops that started before Build failed.
	if err != nil {
		closeAll(closers)
		return nil, err
	}
	rtPtr = rt
	return &WiredRuntime{Runtime: rt, closers: closers}, nil
}

// applyDefaultFactories injects WASM, Python unit, and LoopProtocol factories while preserving caller overrides.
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
	return BuildOptions{
		ToolFactory:         defaultToolFactory(doc, cb, opts.ToolFactory, opts.HTTPClient, closers),
		ExternalLoopFactory: defaultLoopFactory(doc, cb, opts.ExternalLoopFactory, closers),
		NativeGoTools:       merged.NativeGoTools,
		Callbacks:           merged.Callbacks,
		Logger:              merged.Logger,
		HTTPClient:          merged.HTTPClient,
		LLMClient:           merged.LLMClient,
		Auth:                merged.Auth,
		MaxConcurrency:      merged.MaxConcurrency,
	}
}

// defaultToolFactory resolves wasm and python_unit tools and falls back to caller overrides when registered.
func defaultToolFactory(
	doc *agentir.Document,
	cb contract.HarnessCallbacks,
	custom ToolFactory,
	hc *http.Client,
	closers *[]io.Closer,
) ToolFactory {
	return func(ctx context.Context, id string, spec agentir.ToolSpec, baseDir string) (contract.ToolExecutor, error) {
		// Defer to an explicit caller factory first so tests or plugins can override specific tools.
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
		return buildBuiltinToolExecutor(ctx, doc, spec, baseDir, cb, hc, closers)
	}
}

// buildBuiltinToolExecutor constructs a wazero WASM, process_unit, pyunit Python, or HTTP executor for compiled IR tools.
func buildBuiltinToolExecutor(
	ctx context.Context,
	doc *agentir.Document,
	spec agentir.ToolSpec,
	baseDir string,
	cb contract.HarnessCallbacks,
	hc *http.Client,
	closers *[]io.Closer,
) (contract.ToolExecutor, error) {
	// Client tools execute in the caller session and never construct a server-side executor.
	if spec.Options != nil && spec.Options.ClientTool {
		return nil, nil
	}
	// Dispatch by IR runtime.kind into pure-Go wazero, compiled process_unit, Python unit, or HTTP execution.
	switch spec.Runtime.Kind {
	case "wasm":
		exec, err := wasm.NewExecutorFromToolSpec(ctx, spec, baseDir, cb, 0)
		if err != nil {
			return nil, err
		}
		*closers = append(*closers, wasmCloser{exec: exec})
		return exec, nil
	case "process_unit":
		exec, err := procunit.NewExecutor(procunit.Config{
			Tool:      spec,
			BaseDir:   baseDir,
			Callbacks: cb,
		})
		if err != nil {
			return nil, err
		}
		*closers = append(*closers, exec)
		return exec, nil
	case "python_unit":
		exec, err := pyunit.NewExecutor(pyunit.Config{
			Tool:       spec,
			PythonSpec: doc.Runtime.Python,
			BaseDir:    baseDir,
			Callbacks:  cb,
		})
		if err != nil {
			return nil, err
		}
		*closers = append(*closers, exec)
		return exec, nil
	case "http":
		return buildHTTPToolExecutor(spec, hc)
	default:
		return nil, fmt.Errorf("unsupported tool runtime.kind %q for tool %q", spec.Runtime.Kind, spec.Name)
	}
}

// buildHTTPToolExecutor resolves environment placeholders in an HTTP tool URL and constructs its executor.
func buildHTTPToolExecutor(spec agentir.ToolSpec, hc *http.Client) (contract.ToolExecutor, error) {
	// Reject HTTP tools without a declared URL since there is no target endpoint to call.
	if spec.Runtime.URL == nil || strings.TrimSpace(*spec.Runtime.URL) == "" {
		return nil, fmt.Errorf("http tool %q requires a non-empty url", spec.Name)
	}
	expanded := strings.TrimSpace(os.ExpandEnv(*spec.Runtime.URL))
	// Fail fast when env expansion produces an empty URL.
	if expanded == "" {
		return nil, fmt.Errorf("http tool %q url expanded to empty string", spec.Name)
	}
	return &httpToolExecutor{url: expanded, hc: hc}, nil
}

// defaultLoopFactory constructs LoopProtocol v1 clients for external_loop declarations.
func defaultLoopFactory(
	doc *agentir.Document,
	cb contract.HarnessCallbacks,
	custom ExternalLoopFactory,
	closers *[]io.Closer,
) ExternalLoopFactory {
	return func(ctx context.Context, id string, spec agentir.ExternalLoopSpec) (contract.Runnable, error) {
		// Allow caller overrides when custom transport mocking or instrumentation is needed.
		if custom != nil {
			return custom(ctx, id, spec)
		}
		loopRunnable, err := loopclient.NewExternalLoop(ctx, spec, cb)
		if err != nil {
			return nil, err
		}
		// Track closeable clients so shutting down the runtime tears down sidecar subprocesses cleanly.
		if closer, ok := loopRunnable.(io.Closer); ok {
			*closers = append(*closers, closer)
		}
		// Advertise declared IR and MCP tools to external loops whenever exposeHarnessTools is enabled.
		if spec.ExposeHarnessTools && (len(doc.Tools) > 0 || len(doc.MCPServers) > 0) {
			return &exposedToolsRunnable{inner: loopRunnable, doc: doc, rt: cb.(*wiredCallbacks).rt}, nil
		}
		return loopRunnable, nil
	}
}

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

type wasmCloser struct {
	exec *wasm.Executor
}

// Close implements io.Closer by shutting down the compiled wazero runtime with a fresh bounded context.
func (w wasmCloser) Close() error {
	// Skip shutdown when the executor handle is already nil.
	if w.exec == nil {
		return nil
	}
	closeCtx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	return w.exec.Close(closeCtx)
}

type wiredCallbacks struct {
	rt     **Runtime
	custom contract.HarnessCallbacks
}

// CallTool routes reverse callbacks to a custom override first or the assembled runtime tool and MCP catalogs.
func (w *wiredCallbacks) CallTool(ctx context.Context, req contract.ToolCallRequest) (contract.ToolCallResult, error) {
	// Prefer caller-supplied callback hooks when configured.
	if w.custom != nil {
		return w.custom.CallTool(ctx, req)
	}
	// Ensure runtime pointer initialization completed before dispatching reverse tool invocations.
	if w.rt == nil || *w.rt == nil {
		return contract.ToolCallResult{}, fmt.Errorf("runtime not initialized")
	}
	return dispatchWiredTool(ctx, *w.rt, req)
}

// dispatchWiredTool resolves a tool call by IR tool ID, spec.Name, or connected MCP client catalog.
func dispatchWiredTool(ctx context.Context, rt *Runtime, req contract.ToolCallRequest) (contract.ToolCallResult, error) {
	// First check direct IR tool ID registration or matching spec.Name.
	if exec := findIRToolExecutor(rt, req.Name); exec != nil {
		return exec.Execute(ctx, req)
	}
	// Finally search connected MCP clients' policy-filtered tool lists.
	if client, ok := findMCPToolClient(rt, req.Name); ok {
		return client.CallTool(ctx, req.Name, req.Input)
	}
	return contract.ToolCallResult{IsErr: true, Error: fmt.Sprintf("unknown tool %q", req.Name)}, nil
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

// findMCPToolClient locates a connected MCP client exposing the requested policy-filtered tool name.
func findMCPToolClient(rt *Runtime, name string) (*mcp.Client, bool) {
	for _, client := range rt.MCPClients {
		if client == nil {
			continue
		}
		for _, schema := range client.Tools() {
			if schema.Name == name {
				return client, true
			}
		}
	}
	return nil, false
}

// RequestApproval delegates approval requests to an explicit callback handler or suspends when none is configured.
func (w *wiredCallbacks) RequestApproval(ctx context.Context, req contract.ApprovalRequest) (contract.ApprovalDecision, error) {
	// Delegate synchronously when a custom callback handler is installed.
	if w.custom != nil {
		return w.custom.RequestApproval(ctx, req)
	}
	return contract.ApprovalDecision{}, fmt.Errorf("interactive approval for tool %q: %w", req.ToolName, contract.ErrSuspendPending)
}

// RequestClientTool delegates browser/client tool calls to an explicit callback handler or suspends when none is configured.
func (w *wiredCallbacks) RequestClientTool(ctx context.Context, req contract.ClientToolRequest) (contract.ToolCallResult, error) {
	// Delegate synchronously when a custom callback handler is installed.
	if w.custom != nil {
		return w.custom.RequestClientTool(ctx, req)
	}
	return contract.ToolCallResult{}, fmt.Errorf("client tool %q: %w", req.Name, contract.ErrSuspendPending)
}

// GetState reads session state from the assembled session store when no custom callback overrides it.
func (w *wiredCallbacks) GetState(ctx context.Context, sessionID string) (map[string]any, error) {
	// Delegate to caller override when provided.
	if w.custom != nil {
		return w.custom.GetState(ctx, sessionID)
	}
	// Ensure runtime pointer initialization completed before reading state.
	if w.rt == nil || *w.rt == nil {
		return nil, fmt.Errorf("runtime not initialized")
	}
	// Return empty state map when no session store is configured.
	if (*w.rt).Store == nil {
		return map[string]any{}, nil
	}
	rec, err := (*w.rt).Store.GetSession(ctx, sessionID)
	if err != nil {
		return nil, err
	}
	// Treat missing sessions as having an empty state map rather than panicking on nil dereference.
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
	if w.rt == nil || *w.rt == nil {
		return nil, false, fmt.Errorf("runtime not initialized")
	}
	return (*w.rt).Store.GetJournal(ctx, sessionID, key)
}

// PutJournal stores a durable step journal entry in the runtime session store.
func (w *wiredCallbacks) PutJournal(ctx context.Context, sessionID, key string, value any) error {
	if w.custom != nil {
		return w.custom.PutJournal(ctx, sessionID, key, value)
	}
	if w.rt == nil || *w.rt == nil {
		return fmt.Errorf("runtime not initialized")
	}
	return (*w.rt).Store.PutJournal(ctx, sessionID, key, value)
}
