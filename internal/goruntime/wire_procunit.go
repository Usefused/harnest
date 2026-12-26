//go:build !harnest_slim || harnest_ProcessUnit

// Package goruntime binds the optional process_unit executor to the native runtime.
package goruntime

import (
	"context"
	"io"

	"harnest.dev/harnest/internal/agentir"
	"harnest.dev/harnest/internal/goruntime/contract"
	"harnest.dev/harnest/internal/goruntime/procunit"
)

// init registers the executor only in launchers that include this worker.
func init() {
	unitBuilders["process_unit"] = buildProcessUnitExecutor
}

// buildProcessUnitExecutor constructs a compiled process_unit executor and registers its closer.
func buildProcessUnitExecutor(
	_ context.Context, _ *agentir.Document, spec agentir.ToolSpec,
	baseDir string,
	cb contract.HarnessCallbacks,
	closers *[]io.Closer,
) (contract.ToolExecutor, error) {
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
}
