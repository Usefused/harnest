// Package goruntime assembles the native Go runtime (store, MCP, skills, tools, loops, graphs, and HTTP server) from agent-ir.
package goruntime

import (
	"context"
	"fmt"
	"io"
	"net/http"

	"harnest.dev/harnest/internal/agentir"
	"harnest.dev/harnest/internal/goruntime/contract"
	"harnest.dev/harnest/internal/goruntime/loopclient"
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

// buildBuiltinToolExecutor constructs a wazero WASM, pyunit Python, or HTTP executor for compiled IR tools.
func buildBuiltinToolExecutor(
	ctx context.Context,
	doc *agentir.Document,
	spec agentir.ToolSpec,
	baseDir string,
	cb contract.HarnessCallbacks,
	hc *http.Client,
	closers *[]io.Closer,
) (contract.ToolExecutor, error) {
	// Dispatch by IR runtime.kind into pure-Go wazero, supervised Python unit, or HTTP execution.
	switch spec.Runtime.Kind {
	case "wasm":
		exec, err := wasm.NewExecutorFromToolSpec(ctx, spec, baseDir, cb, 0)
		if err != nil {
			return nil, err
		}
		*closers = append(*closers, wasmCloser{ctx: ctx, exec: exec})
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
		// Handle HTTP tools inline since ToolFactory short-circuits resolveToolExecutor.
		if spec.Runtime.URL != nil && *spec.Runtime.URL != "" {
			return &httpToolExecutor{url: *spec.Runtime.URL, hc: hc}, nil
		}
		return nil, nil
	default:
		return nil, fmt.Errorf("unsupported tool runtime.kind %q for tool %q", spec.Runtime.Kind, spec.Name)
	}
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
		// Advertise declared IR tools to external loops whenever exposeHarnessTools is enabled.
		if spec.ExposeHarnessTools && len(doc.Tools) > 0 {
			return &exposedToolsRunnable{inner: loopRunnable, tools: toolSchemasFromIR(doc.Tools)}, nil
		}
		return loopRunnable, nil
	}
}

type exposedToolsRunnable struct {
	inner contract.Runnable
	tools []contract.ToolSchema
}

// Run forwards RunRequest with declared Fused tools attached when callers did not pre-populate Tools.
func (e *exposedToolsRunnable) Run(ctx context.Context, req contract.RunRequest, emit contract.EmitFunc) (contract.RunResult, error) {
	if len(req.Tools) == 0 {
		req.Tools = e.tools
	}
	return e.inner.Run(ctx, req, emit)
}

// Resume delegates continuation directly to the wrapped external loop runnable.
func (e *exposedToolsRunnable) Resume(ctx context.Context, req contract.ResumeRequest, emit contract.EmitFunc) (contract.RunResult, error) {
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
	ctx  context.Context
	exec *wasm.Executor
}

// Close implements io.Closer by shutting down the compiled wazero runtime.
func (w wasmCloser) Close() error {
	if w.exec == nil {
		return nil
	}
	return w.exec.Close(w.ctx)
}

type wiredCallbacks struct {
	rt     **Runtime
	custom contract.HarnessCallbacks
}

// CallTool routes reverse callbacks to a custom override first or the assembled runtime tool catalog.
func (w *wiredCallbacks) CallTool(ctx context.Context, req contract.ToolCallRequest) (contract.ToolCallResult, error) {
	if w.custom != nil {
		return w.custom.CallTool(ctx, req)
	}
	// Ensure runtime pointer initialization completed before dispatching reverse tool invocations.
	if w.rt == nil || *w.rt == nil {
		return contract.ToolCallResult{}, fmt.Errorf("runtime not initialized")
	}
	exec, ok := (*w.rt).Tools[req.Name]
	if !ok {
		return contract.ToolCallResult{IsErr: true, Error: fmt.Sprintf("unknown tool %q", req.Name)}, nil
	}
	return exec.Execute(ctx, req)
}

// RequestApproval delegates approval requests to an explicit callback handler or approves synchronously when none is configured.
func (w *wiredCallbacks) RequestApproval(ctx context.Context, req contract.ApprovalRequest) (contract.ApprovalDecision, error) {
	if w.custom != nil {
		return w.custom.RequestApproval(ctx, req)
	}
	return contract.ApprovalDecision{}, fmt.Errorf("interactive approval callback requires a configured approval handler")
}

// RequestClientTool delegates browser/client tool calls to an explicit callback handler.
func (w *wiredCallbacks) RequestClientTool(ctx context.Context, req contract.ClientToolRequest) (contract.ToolCallResult, error) {
	if w.custom != nil {
		return w.custom.RequestClientTool(ctx, req)
	}
	return contract.ToolCallResult{}, fmt.Errorf("client tool %q requires a connected client session", req.Name)
}

// GetState reads session state from the assembled session store when no custom callback overrides it.
func (w *wiredCallbacks) GetState(ctx context.Context, sessionID string) (map[string]any, error) {
	if w.custom != nil {
		return w.custom.GetState(ctx, sessionID)
	}
	if w.rt == nil || *w.rt == nil {
		return nil, fmt.Errorf("runtime not initialized")
	}
	rec, err := (*w.rt).Store.GetSession(ctx, sessionID)
	if err != nil {
		return nil, err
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
