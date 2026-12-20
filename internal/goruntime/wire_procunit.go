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

// init registers the executor and call metadata attacher only in launchers that include this worker.
func init() {
	unitBuilders["process_unit"] = buildProcessUnitExecutor
	unitCallMetaAttachers = append(unitCallMetaAttachers, attachProcUnitCallMeta)
}

// attachProcUnitCallMeta forwards runtime agent call metadata into procunit wire ctx encoding.
func attachProcUnitCallMeta(ctx context.Context, meta unitCallMeta) context.Context {
	isRoot := meta.isRoot
	return procunit.WithCallMetadata(ctx, procunit.CallMetadata{
		Framework:       meta.framework,
		AgentName:       meta.agentName,
		ParentAgentName: meta.parentAgentName,
		Depth:           meta.depth,
		IsRoot:          &isRoot,
		IdempotencyKey:  meta.idempotencyKey,
		Metadata:        meta.metadata,
	})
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
