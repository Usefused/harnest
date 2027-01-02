// Shares persistent application workers across private provider and lifecycle calls.
package goruntime

import (
	"context"
	"encoding/json"
	"fmt"

	"harnest.dev/harnest/internal/agentir"
	"harnest.dev/harnest/internal/goruntime/contract"
)

// privateWorker is the multiplexed invocation surface of Python and process workers.
type privateWorker interface {
	InvokeRaw(context.Context, string, map[string]any, contract.ToolCallRequest) (contract.ToolCallResult, error)
}

// privateUnit leaves worker shutdown to WiredRuntime after all resources have closed.
type privateUnit struct {
	worker privateWorker
	name   string
}

// Execute selects the registered callback independently of the first unit in the worker.
func (u privateUnit) Execute(ctx context.Context, call contract.ToolCallRequest) (contract.ToolCallResult, error) {
	return u.worker.InvokeRaw(ctx, u.name, call.Input, call)
}

// sharedPrivateWorkers groups compatible callbacks during one runtime's sequential assembly.
func sharedPrivateWorkers(doc *agentir.Document, build ToolFactory) ToolFactory {
	workers := make(map[string]privateWorker)
	return func(ctx context.Context, id string, spec agentir.ToolSpec, dir string) (contract.ToolExecutor, error) {
		// Public tools, one-shot processes and independently aliased units keep their isolation.
		if !canSharePrivateWorker(doc, id, spec) {
			return build(ctx, id, spec, dir)
		}
		// Load the whole module once. The invoke frame selects each individual symbol.
		spec.Runtime.Symbol = nil
		key, err := json.Marshal([]any{dir, spec.Runtime, spec.Options})
		// Never reuse a worker if we cannot compare all its settings.
		if err != nil {
			return nil, err
		}
		// A bound resource and its consumers must observe the same module state.
		if worker := workers[string(key)]; worker != nil {
			return privateUnit{worker, spec.Name}, nil
		}
		exec, err := build(ctx, id, spec, dir)
		// Only cache fully initialized supervisors.
		if err != nil {
			return nil, err
		}
		worker, ok := exec.(privateWorker)
		// A non-multiplexed executor cannot dispatch a second binding safely.
		if !ok {
			return nil, fmt.Errorf("worker for %q cannot invoke private units", id)
		}
		workers[string(key)] = worker
		return privateUnit{worker, spec.Name}, nil
	}
}

// canSharePrivateWorker recognizes only SDK callbacks loaded from a persistent app.
func canSharePrivateWorker(doc *agentir.Document, id string, spec agentir.ToolSpec) bool {
	rt := spec.Runtime
	// A manual alias can have a different import target from its invocation name.
	if doc == nil || rt.Symbol == nil || *rt.Symbol != spec.Name || !doc.IsPrivateCallback(id) {
		return false
	}
	// Python module workers serve by default. External executables opt in explicitly.
	switch rt.Kind {
	case "python_unit":
		return rt.Module != nil && rt.Entrypoint == nil
	case "process_unit":
		return rt.Entrypoint != nil && *rt.Entrypoint == "serve"
	default:
		return false
	}
}
