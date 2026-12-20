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

// init registers the executor and call metadata attacher only in launchers that include this worker.
func init() {
	unitBuilders["python_unit"] = buildPythonUnitExecutor
	unitCallMetaAttachers = append(unitCallMetaAttachers, attachPyUnitCallMeta)
}

// attachPyUnitCallMeta forwards runtime agent call metadata into pyunit wire ctx encoding.
func attachPyUnitCallMeta(ctx context.Context, meta unitCallMeta) context.Context {
	isRoot := meta.isRoot
	return pyunit.WithCallMetadata(ctx, pyunit.CallMetadata{
		Framework:       meta.framework,
		AgentName:       meta.agentName,
		ParentAgentName: meta.parentAgentName,
		Depth:           meta.depth,
		IsRoot:          &isRoot,
		IdempotencyKey:  meta.idempotencyKey,
		Metadata:        meta.metadata,
	})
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
