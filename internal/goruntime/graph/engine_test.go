// Package graph implements a deterministic DAG execution engine implementing contract.Runnable.
package graph

import (
	"context"
	"sync"
	"sync/atomic"
	"testing"

	"harnest.dev/harnest/internal/agentir"
	"harnest.dev/harnest/internal/goruntime/contract"
	"harnest.dev/harnest/internal/goruntime/store"
)

// stubRunnable implements contract.Runnable for DAG routing, fan-out, join, and suspend tests.
type stubRunnable struct {
	runFn    func(ctx context.Context, req contract.RunRequest, emit contract.EmitFunc) (contract.RunResult, error)
	resumeFn func(ctx context.Context, req contract.ResumeRequest, emit contract.EmitFunc) (contract.RunResult, error)
}

// Run delegates to runFn.
func (s *stubRunnable) Run(ctx context.Context, req contract.RunRequest, emit contract.EmitFunc) (contract.RunResult, error) {
	return s.runFn(ctx, req, emit)
}

// Resume delegates to resumeFn.
func (s *stubRunnable) Resume(ctx context.Context, req contract.ResumeRequest, emit contract.EmitFunc) (contract.RunResult, error) {
	return s.resumeFn(ctx, req, emit)
}

// TestFanOutJoinAndRouting verifies parallel fan-out, join convergence, route matching, and deterministic state_delta merging.
func TestFanOutJoinAndRouting(t *testing.T) {
	routeApprove := "approve"
	routeReject := "reject"
	maxConc := 2
	var joinSeen atomic.Int32

	eng, err := NewEngine(Config{
		Spec: agentir.GraphSpec{
			Name:           "triage_dag",
			MaxConcurrency: &maxConc,
			Nodes: map[string]agentir.GraphNodeSpec{
				"router":   {Kind: "unit"},
				"branch_a": {Kind: "agent"},
				"branch_b": {Kind: "external_loop"},
				"barrier":  {Kind: "join"},
				"rejected": {Kind: "unit"},
			},
			Edges: []agentir.GraphEdgeSpec{
				{Source: "START", Target: "router"},
				{Source: "router", Target: "branch_a", Route: &routeApprove},
				{Source: "router", Target: "branch_b", Route: &routeApprove},
				{Source: "router", Target: "rejected", Route: &routeReject},
				{Source: "branch_a", Target: "barrier"},
				{Source: "branch_b", Target: "barrier"},
				{Source: "barrier", Target: "END"},
			},
		},
		Nodes: map[string]contract.Runnable{
			"router": &stubRunnable{runFn: func(_ context.Context, _ contract.RunRequest, _ contract.EmitFunc) (contract.RunResult, error) {
				return contract.RunResult{Status: contract.StatusDone, StateDelta: map[string]any{"route": "approve"}}, nil
			}},
			"branch_a": &stubRunnable{runFn: func(_ context.Context, _ contract.RunRequest, _ contract.EmitFunc) (contract.RunResult, error) {
				return contract.RunResult{Status: contract.StatusDone, StateDelta: map[string]any{"a": 1, "shared": "from_a"}}, nil
			}},
			"branch_b": &stubRunnable{runFn: func(_ context.Context, _ contract.RunRequest, _ contract.EmitFunc) (contract.RunResult, error) {
				joinSeen.Add(1)
				return contract.RunResult{Status: contract.StatusDone, Text: "done-b", StateDelta: map[string]any{"b": 2, "shared": "from_b"}}, nil
			}},
			"rejected": &stubRunnable{runFn: func(_ context.Context, _ contract.RunRequest, _ contract.EmitFunc) (contract.RunResult, error) {
				t.Fatalf("rejected branch should not execute")
				return contract.RunResult{}, nil
			}},
		},
	})
	if err != nil {
		t.Fatalf("NewEngine: %v", err)
	}

	res, err := eng.Run(context.Background(), contract.RunRequest{RunID: "g1", Input: "go"}, nil)
	if err != nil || res.Status != contract.StatusDone {
		t.Fatalf("graph Run failed: %+v err=%v", res, err)
	}
	// Deterministic sorted merge puts branch_b after branch_a so "shared" equals "from_b".
	if res.StateDelta["a"] != 1 || res.StateDelta["b"] != 2 || res.StateDelta["shared"] != "from_b" || joinSeen.Load() != 1 {
		t.Fatalf("unexpected merged state delta: %+v", res.StateDelta)
	}
}

// TestGraphSuspendAndResume verifies child suspend propagation and graph continuation on Resume.
func TestGraphSuspendAndResume(t *testing.T) {
	eng := buildSuspendTestGraph(t)
	r1, err := eng.Run(context.Background(), contract.RunRequest{RunID: "gr1", SessionID: "gs1", Input: "start"}, nil)
	if err != nil || r1.Status != contract.StatusSuspended || r1.Suspend.ContinuationID != "apr_1" {
		t.Fatalf("expected graph suspend, got %+v err=%v", r1, err)
	}
	r2, err := eng.Resume(context.Background(), contract.ResumeRequest{
		RunID:          "gr1",
		SessionID:      "gs1",
		ContinuationID: "apr_1",
		Reason:         "approval",
		Payload:        map[string]any{"approved": true},
	}, nil)
	if err != nil || r2.Status != contract.StatusDone || r2.Text != "final-ok" || r2.StateDelta["finished"] != true {
		t.Fatalf("expected graph done on resume, got %+v err=%v", r2, err)
	}
}

// buildSuspendTestGraph constructs a two-node graph whose first node suspends for approval.
func buildSuspendTestGraph(t *testing.T) *Engine {
	t.Helper()
	mem := store.NewMemoryStore()
	eng, err := NewEngine(Config{
		Store: mem,
		Spec: agentir.GraphSpec{
			Name: "suspend_dag",
			Nodes: map[string]agentir.GraphNodeSpec{
				"first":  {Kind: "agent"},
				"second": {Kind: "unit"},
			},
			Edges: []agentir.GraphEdgeSpec{
				{Source: "START", Target: "first"},
				{Source: "first", Target: "second"},
			},
		},
		Nodes: map[string]contract.Runnable{
			"first": &stubRunnable{
				runFn: func(_ context.Context, _ contract.RunRequest, _ contract.EmitFunc) (contract.RunResult, error) {
					return contract.RunResult{
						Status: contract.StatusSuspended,
						Suspend: &contract.SuspendInfo{
							Reason:         "approval",
							ContinuationID: "apr_1",
							State:          map[string]any{"step": 1},
						},
					}, nil
				},
				resumeFn: func(_ context.Context, req contract.ResumeRequest, _ contract.EmitFunc) (contract.RunResult, error) {
					if req.ContinuationID != "apr_1" || req.Payload["approved"] != true {
						t.Fatalf("unexpected child resume req: %+v", req)
					}
					return contract.RunResult{Status: contract.StatusDone, Text: "approved", StateDelta: map[string]any{"approved": true}}, nil
				},
			},
			"second": &stubRunnable{
				runFn: func(_ context.Context, req contract.RunRequest, _ contract.EmitFunc) (contract.RunResult, error) {
					if req.State["approved"] != true {
						t.Fatalf("expected state propagated to second node, got %+v", req.State)
					}
					return contract.RunResult{Status: contract.StatusDone, Text: "final-ok", StateDelta: map[string]any{"finished": true}}, nil
				},
			},
		},
	})
	if err != nil {
		t.Fatalf("NewEngine: %v", err)
	}
	return eng
}

// TestCycleRejection verifies cyclic graph specifications are rejected upfront.
func TestCycleRejection(t *testing.T) {
	_, err := NewEngine(Config{
		Spec: agentir.GraphSpec{
			Name: "bad_cycle",
			Nodes: map[string]agentir.GraphNodeSpec{
				"a": {Kind: "unit"},
				"b": {Kind: "unit"},
			},
			Edges: []agentir.GraphEdgeSpec{
				{Source: "START", Target: "a"},
				{Source: "a", Target: "b"},
				{Source: "b", Target: "a"},
			},
		},
		Nodes: map[string]contract.Runnable{
			"a": &stubRunnable{},
			"b": &stubRunnable{},
		},
	})
	if err == nil {
		t.Fatalf("expected cycle validation error")
	}
}

// TestGraphParallelSuspendsAndIsolatedSessions verifies both parallel suspensions resume before join and receive isolated child SessionIDs.
func TestGraphParallelSuspendsAndIsolatedSessions(t *testing.T) {
	eng, seenSessions, joinRan := buildParallelSuspendGraph(t)
	r1, err := eng.Run(context.Background(), contract.RunRequest{RunID: "gr", SessionID: "pg1", Input: "go"}, nil)
	if err != nil || r1.Status != contract.StatusSuspended || r1.Suspend.ContinuationID != "ca" {
		t.Fatalf("expected suspend on ca, got %+v err=%v", r1, err)
	}
	if seenSessions["a"] == seenSessions["b"] || seenSessions["a"] == "pg1" {
		t.Fatalf("expected isolated per-node session IDs, got %+v", seenSessions)
	}
	assertParallelSuspendResumes(t, eng, joinRan)
}

// assertParallelSuspendResumes resumes both suspended sibling nodes and checks merged state deltas.
func assertParallelSuspendResumes(t *testing.T, eng *Engine, joinRan *atomic.Int32) {
	t.Helper()
	r2, err := eng.Resume(context.Background(), contract.ResumeRequest{SessionID: "pg1", ContinuationID: "ca"}, nil)
	if err != nil || r2.Status != contract.StatusSuspended || r2.Suspend.ContinuationID != "cb" {
		t.Fatalf("expected second sibling suspend on cb, got %+v err=%v", r2, err)
	}
	r3, err := eng.Resume(context.Background(), contract.ResumeRequest{SessionID: "pg1", ContinuationID: "cb"}, nil)
	if err != nil || r3.Status != contract.StatusDone || r3.StateDelta["a_done"] != true || r3.StateDelta["b_done"] != true || joinRan.Load() != 1 {
		t.Fatalf("expected done after both resumes, got %+v err=%v", r3, err)
	}
}

// buildParallelSuspendGraph creates a diamond DAG where both sibling nodes suspend for approval.
func buildParallelSuspendGraph(t *testing.T) (*Engine, map[string]string, *atomic.Int32) {
	t.Helper()
	mem := store.NewMemoryStore()
	_ = mem.PutSession(context.Background(), &contract.SessionRecord{ID: "pg1", State: map[string]any{"initial": "kept"}})
	var mu sync.Mutex
	seenSessions := map[string]string{}
	var joinRan atomic.Int32
	record := func(node, sid string) {
		mu.Lock()
		seenSessions[node] = sid
		mu.Unlock()
	}
	eng, err := NewEngine(Config{
		Store: mem,
		Spec: agentir.GraphSpec{
			Name:  "parallel_suspend",
			Nodes: map[string]agentir.GraphNodeSpec{"a": {Kind: "agent"}, "b": {Kind: "agent"}, "join": {Kind: "join"}},
			Edges: []agentir.GraphEdgeSpec{
				{Source: "START", Target: "a"}, {Source: "START", Target: "b"},
				{Source: "a", Target: "join"}, {Source: "b", Target: "join"}, {Source: "join", Target: "END"},
			},
		},
		Nodes: map[string]contract.Runnable{
			"a": &stubRunnable{
				runFn: func(_ context.Context, req contract.RunRequest, _ contract.EmitFunc) (contract.RunResult, error) {
					record("a", req.SessionID)
					if req.State["initial"] != "kept" {
						t.Errorf("expected initial store state loaded into node a")
					}
					return contract.RunResult{Status: contract.StatusSuspended, Suspend: &contract.SuspendInfo{Reason: "approval", ContinuationID: "ca"}}, nil
				},
				resumeFn: func(_ context.Context, _ contract.ResumeRequest, _ contract.EmitFunc) (contract.RunResult, error) {
					return contract.RunResult{Status: contract.StatusDone, StateDelta: map[string]any{"a_done": true}}, nil
				},
			},
			"b": &stubRunnable{
				runFn: func(_ context.Context, req contract.RunRequest, _ contract.EmitFunc) (contract.RunResult, error) {
					record("b", req.SessionID)
					return contract.RunResult{Status: contract.StatusSuspended, Suspend: &contract.SuspendInfo{Reason: "approval", ContinuationID: "cb"}}, nil
				},
				resumeFn: func(_ context.Context, _ contract.ResumeRequest, _ contract.EmitFunc) (contract.RunResult, error) {
					joinRan.Add(1)
					return contract.RunResult{Status: contract.StatusDone, Text: "both-resumed", StateDelta: map[string]any{"b_done": true}}, nil
				},
			},
		},
	})
	if err != nil {
		t.Fatalf("NewEngine: %v", err)
	}
	return eng, seenSessions, &joinRan
}
