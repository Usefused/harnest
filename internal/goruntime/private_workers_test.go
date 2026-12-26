// Verifies worker ownership across runtime, process, timeout and public unit boundaries.
package goruntime

import (
	"context"
	"testing"

	"harnest.dev/harnest/internal/agentir"
	"harnest.dev/harnest/internal/goruntime/contract"
)

// testPrivateWorker numbers fake processes so reuse can be observed without starting a worker.
type testPrivateWorker int

// Execute returns the process number for an unshared public or one-shot unit.
func (w testPrivateWorker) Execute(_ context.Context, call contract.ToolCallRequest) (contract.ToolCallResult, error) {
	return contract.ToolCallResult{Output: w}, nil
}

// InvokeRaw verifies that shared calls use the individual callback's symbol.
func (w testPrivateWorker) InvokeRaw(ctx context.Context, name string, _ map[string]any, call contract.ToolCallRequest) (contract.ToolCallResult, error) {
	return contract.ToolCallResult{Output: w, IsErr: name != call.Name}, nil
}

// TestSDKParityWorkerIsolation checks both resource visibility and worker separation.
func TestSDKParityWorkerIsolation(t *testing.T) {
	doc := &agentir.Document{Runtime: agentir.RuntimeSpec{Bindings: map[string]agentir.BindingSpec{"start": {}, "model": {}}}}
	var count testPrivateWorker
	// Assign a unique identifier to every newly built process.
	build := func(context.Context, string, agentir.ToolSpec, string) (contract.ToolExecutor, error) {
		count++
		return count, nil
	}
	factory := sharedPrivateWorkers(doc, build)
	// Exercise symbol routing as well as worker allocation for every pair of calls.
	check := func(id, mode, program string, timeout int, want testPrivateWorker) {
		t.Helper()
		rt := agentir.ToolRuntimeSpec{Kind: "process_unit", Symbol: &id, Entrypoint: &mode, Command: []string{program}}
		unit, err := factory(t.Context(), id, syntheticToolSpec(id, nil, rt, &timeout), ".")
		// No worker should fail initialization in this synthetic fixture.
		if err != nil {
			t.Fatal(err)
		}
		result, err := unit.Execute(t.Context(), contract.ToolCallRequest{Name: id})
		// An incorrect callback name would dispatch to the first binding on the shared worker.
		if err != nil || result.IsErr || result.Output != want {
			t.Fatalf("%s on %s (%s, %d): want worker %d, got %+v, %v", id, program, mode, timeout, want, result, err)
		}
	}
	check("start", "serve", "app", 10, 1)
	check("model", "serve", "app", 10, 1)
	check("tool", "serve", "app", 10, 2)
	check("model", "serve", "app", 20, 3)
	check("model", "serve", "other", 10, 4)
	check("start", "exec", "app", 10, 5)
	check("model", "exec", "app", 10, 6)
	// Rebuilding the same document starts a separate application.
	factory = sharedPrivateWorkers(doc, build)
	check("model", "serve", "app", 10, 7)
}
