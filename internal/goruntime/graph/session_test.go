// Package graph checks the lifetime of job owners across suspension and concurrent graph runs.
package graph

import (
	"context"
	"testing"
	"time"

	"harnest.dev/harnest/internal/agentir"
	"harnest.dev/harnest/internal/goruntime/contract"
)

// TestUnitOwnerLifetime verifies that a reused invocation ID cannot transfer work between sessions.
func TestUnitOwnerLifetime(t *testing.T) {
	eng := &Engine{bindCronSession: true, spec: agentir.GraphSpec{Nodes: map[string]agentir.GraphNodeSpec{"setup": {Kind: "unit"}}}}
	call := contract.ToolCallRequest{SessionID: "jobs::node:setup", InvocationID: "run_setup"}
	scope := contract.CronOwner{SessionID: call.SessionID, UserID: "alice"}
	// Give independent runs the same owner until the parent is explicitly replaced.
	run := func(at int64) *execState {
		return &execState{base: &contract.SessionRecord{ID: "jobs", UserID: "alice", CreatedAt: time.Unix(at, 0)}}
	}
	first := run(1)
	endFirst := eng.bindUnit(first, "setup", call.SessionID, call.InvocationID)
	endSecond := eng.bindUnit(run(1), "setup", call.SessionID, call.InvocationID)
	endSecond()
	// Completion of a concurrent run must leave the first owner's binding live.
	if owner := eng.ScopeUnitOwner(call, scope); !owner.Matches(first.base) || owner.WorkerSession() != call.SessionID {
		t.Fatalf("unexpected active scope: %+v", owner)
	}
	replacement := run(2)
	endReplacement := eng.bindUnit(replacement, "setup", call.SessionID, call.InvocationID)
	// Conflicting lifetimes cannot safely select either parent.
	if owner := eng.ScopeUnitOwner(call, scope); owner.SessionID != "" {
		t.Fatalf("ambiguous owner: %+v", owner)
	}
	endFirst()
	// Only the new run may retain ownership after the old run leaves.
	if owner := eng.ScopeUnitOwner(call, scope); !owner.Matches(replacement.base) {
		t.Fatalf("missing replacement owner: %+v", owner)
	}
	endReplacement()
	// A late callback must not resolve to a graph after its last unit finishes.
	if owner := eng.ScopeUnitOwner(call, scope); owner != scope {
		t.Fatalf("leaked graph scope: %+v", owner)
	}
}

// TestGraphResumeRejectsReusedSession prevents an old continuation from scheduling under a new owner.
func TestGraphResumeRejectsReusedSession(t *testing.T) {
	ctx := context.Background()
	eng := buildSuspendTestGraph(t)
	eng.bindCronSession = true
	suspended, err := eng.Run(ctx, contract.RunRequest{RunID: "run", SessionID: "jobs"}, nil)
	// Exercise the actual serialized graph checkpoint rather than a fabricated payload.
	if err != nil || suspended.Suspend == nil {
		t.Fatalf("suspend: %+v err=%v", suspended, err)
	}
	// Reuse both the session ID and principal to isolate the creation-time check.
	if err := eng.store.DeleteSession(ctx, "jobs"); err != nil {
		t.Fatal(err)
	}
	// Store an independent session that must not inherit the stale continuation.
	if err := eng.store.PutSession(ctx, &contract.SessionRecord{ID: "jobs"}); err != nil {
		t.Fatal(err)
	}
	res, err := eng.Resume(ctx, contract.ResumeRequest{SessionID: "jobs", State: suspended.Suspend.State, ContinuationID: "apr_1", Payload: map[string]any{"approved": true}}, nil)
	// The checkpoint must be rejected before the suspended node or its downstream unit executes.
	if err == nil || res.ErrorCode != "resume_invalid" {
		t.Fatalf("stale graph resumed: %+v err=%v", res, err)
	}
}
