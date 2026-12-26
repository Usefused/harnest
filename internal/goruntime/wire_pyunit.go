//go:build !harnest_slim || harnest_PythonUnit

// Package goruntime binds the optional python_unit executor to the native runtime.
package goruntime

import (
	"context"
	"io"

	"harnest.dev/harnest/internal/agentir"
	"harnest.dev/harnest/internal/goruntime/contract"
	"harnest.dev/harnest/internal/goruntime/pyunit"
)

// init registers the executor only in launchers that include this worker.
func init() {
	unitBuilders["python_unit"] = buildPythonUnitExecutor
}

// buildPythonUnitExecutor constructs a supervised Python unit executor and registers its closer.
func buildPythonUnitExecutor(
	_ context.Context, doc *agentir.Document,
	spec agentir.ToolSpec,
	baseDir string,
	cb contract.HarnessCallbacks,
	closers *[]io.Closer,
) (contract.ToolExecutor, error) {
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
}
