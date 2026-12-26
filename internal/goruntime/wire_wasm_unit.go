//go:build !harnest_slim || harnest_WASM

// Package goruntime binds the optional wasm executor to the native runtime.
package goruntime

import (
	"context"
	"io"
	"time"

	"harnest.dev/harnest/internal/agentir"
	"harnest.dev/harnest/internal/goruntime/contract"
	"harnest.dev/harnest/internal/goruntime/wasm"
)

// init registers the executor only in launchers that include this worker.
func init() {
	unitBuilders["wasm"] = buildWasmToolExecutor
}

// buildWasmToolExecutor compiles a wazero WASM unit executor and registers its closer.
func buildWasmToolExecutor(
	ctx context.Context, _ *agentir.Document,
	spec agentir.ToolSpec,
	baseDir string,
	cb contract.HarnessCallbacks,
	closers *[]io.Closer,
) (contract.ToolExecutor, error) {
	exec, err := wasm.NewExecutorFromToolSpec(ctx, spec, baseDir, cb, 0)
	if err != nil {
		return nil, err
	}
	*closers = append(*closers, wasmCloser{exec: exec})
	return exec, nil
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
