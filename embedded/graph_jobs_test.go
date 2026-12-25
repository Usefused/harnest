// Package embedded exercises model-free job execution through a native Harnest graph.
package embedded

import (
	"context"
	"fmt"
	"net/http"
	"sort"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/usefused/harnest/sdk/go/harnest"
	"harnest.dev/harnest/internal/goruntime/contract"
	"harnest.dev/harnest/internal/goruntime/security"
	"harnest.dev/harnest/internal/goruntime/work"
)

type blockedJobTransport struct{ requests atomic.Int32 }

// RoundTrip counts even failed attempts to contact a model provider.
func (b *blockedJobTransport) RoundTrip(*http.Request) (*http.Response, error) {
	b.requests.Add(1)
	return nil, fmt.Errorf("unexpected outbound request")
}

// TestGraphJobsWithoutModel runs declared, bound and inline jobs without an agent or model.
func TestGraphJobsWithoutModel(t *testing.T) {
	ctx := context.Background()
	transport := new(blockedJobTransport)
	calls := make(chan string, 12)
	due := time.Now().UTC().Add(3 * time.Minute)
	rt := startJobGraph(t, transport, calls, fmt.Sprintf("%d * * * *", due.Minute()))
	// A tool-only graph must boot without a placeholder agent or model.
	if len(rt.wired.Document.Agents)+len(rt.wired.Document.Models) != 0 {
		t.Fatal("expected no agent or model")
	}
	result, err := rt.Run(ctx, RunRequest{RunID: "manual", SessionID: "jobs", UserID: "alice"}, nil)
	// The first call must reserve its owner without requiring POST /sessions.
	if err != nil || result.Status != string(contract.StatusDone) {
		t.Fatalf("graph setup: %+v err=%v", result, err)
	}
	sched := rt.wired.Work.(*work.Scheduler)
	// An explicit handle run must leave both one-shot schedules intact.
	if jobs := sched.TriggerDueCrons(ctx, due); len(jobs) != 4 {
		t.Fatalf("expected a fixed job, two bound runs and an inline callback, got %v", jobs)
	}
	// Drain asynchronous ticks before counting actual handler executions.
	if err := sched.Close(); err != nil {
		t.Fatal(err)
	}
	close(calls)
	var got []string
	for item := range calls {
		got = append(got, item)
	}
	sort.Strings(got)
	// The inline callback must be able to authenticate its original node session.
	if strings.Join(got, ",") != "bound,bound,bound,declared,fixed,jobs::node:setup" || transport.requests.Load() != 0 {
		t.Fatalf("handlers=%v outbound requests=%d", got, transport.requests.Load())
	}
}

// startJobGraph builds a tool-only graph and registers a task shared by fixed and dynamic schedules.
func startJobGraph(t *testing.T, transport http.RoundTripper, calls chan string, schedule string) *Runtime {
	t.Helper()
	reg := harnest.NewRegistry()
	// Fixed schedules receive the cron envelope while explicit calls carry a topic.
	task := harnest.NewTask(func(_ *harnest.Ctx, input map[string]any) (any, error) {
		topic, _ := input["topic"].(string)
		// Distinguish the fixed cron invocation from the two handle schedules.
		if input["cron"] != nil {
			topic = "fixed"
		}
		calls <- topic
		return "private task result", nil
	})
	// Supply a reusable handler with no model dependency.
	if err := reg.BindFolderUnit("", "task", "report", "Prepare a report.", task); err != nil {
		t.Fatal(err)
	}
	// The fixed schedule is independent of any graph invocation.
	if err := reg.BindFolderUnit("", "cron", "fixed", "Run the report.", harnest.NewCronTask(schedule, "report")); err != nil {
		t.Fatal(err)
	}
	// Create a reusable binding, run it immediately and register a worker-local callback.
	setup := harnest.Tool("setup", "Schedule jobs.", func(c *harnest.Ctx, _ map[string]any) (any, error) {
		// Fail through the real bridge if any creation or explicit execution is rejected.
		if err := runBoundTask(c, task, schedule, calls); err != nil {
			return nil, err
		}
		// Record the fresh worker context used when the callback actually fires.
		inline := func(tick *harnest.Ctx) { calls <- tick.SessionID() }
		return c.CronCreate(c, harnest.CronRequest{Name: "inline", Target: inline, Schedule: schedule, MaxRuns: 1})
	})
	graph := harnest.NewGraph(harnest.GraphConfig{
		Name: "jobs", Nodes: map[string]any{"setup": setup},
		Edges: []harnest.GraphEdge{harnest.Edge(harnest.START, "setup"), harnest.Edge("setup", harnest.END)},
	})
	rt, err := Start(context.Background(), graph, Options{Registry: reg, HTTPClient: &http.Client{Transport: transport}})
	// Exercise registry lowering, the app bridge and the production scheduler together.
	if err != nil {
		t.Fatal(err)
	}
	// Shut the embedded workers down even after an assertion fails.
	t.Cleanup(func() { _ = rt.Close() })
	return rt
}

// TestGraphSessionOwnsJobs verifies session isolation and deletion through the embedded HTTP API.
func TestGraphSessionOwnsJobs(t *testing.T) {
	ctx := context.Background()
	calls := make(chan string, 12)
	due := time.Now().UTC().Add(3 * time.Minute)
	rt := startJobGraph(t, new(blockedJobTransport), calls, fmt.Sprintf("%d * * * *", due.Minute()))
	req := RunRequest{RunID: "first", SessionID: "graph::node:tenant", UserID: security.AnonymousUserID}
	// A session ID resembling a child must still identify the entire parent.
	if result, err := rt.Run(ctx, req, nil); err != nil || result.Status != string(contract.StatusDone) {
		t.Fatalf("initial graph: %+v err=%v", result, err)
	}
	// A second principal must not be able to enter a graph with an existing owner.
	req.UserID = "intruder"
	if result, _ := rt.Run(ctx, req, nil); result.ErrorCode != "session_load_failed" {
		t.Fatalf("foreign owner: %+v", result)
	}
	client := &http.Client{Transport: rt.RoundTripper()}
	del, err := http.NewRequestWithContext(ctx, http.MethodDelete, "http://harnest/sessions/"+req.SessionID, nil)
	// Keep request construction failures distinct from authorization failures.
	if err != nil {
		t.Fatal(err)
	}
	resp, err := client.Do(del)
	// Exercise the same route that removes persisted handles for a served application.
	if err != nil {
		t.Fatal(err)
	}
	defer resp.Body.Close()
	// A failed deletion cannot prove anything about the remaining jobs.
	if resp.StatusCode != http.StatusNoContent {
		t.Fatalf("deleting graph: %s", resp.Status)
	}
	sched := rt.wired.Work.(*work.Scheduler)
	// Only the independent, application-wide fixed schedule may remain.
	if jobs := sched.TriggerDueCrons(ctx, due); len(jobs) != 1 || jobs[0] != "fixed" {
		t.Fatalf("remaining jobs: %v", jobs)
	}
}

// TestGraphJobRejectsReplacedSession replaces the owner during a live tool invocation.
func TestGraphJobRejectsReplacedSession(t *testing.T) {
	ctx := context.Background()
	var rt *Runtime
	var rejected atomic.Bool
	// Simulate session deletion and immediate reuse by the same principal before scheduling.
	setup := harnest.Tool("setup", "Check session replacement.", func(c *harnest.Ctx, _ map[string]any) (any, error) {
		store := rt.wired.Store
		// A new session with the same ID must have a different lifetime.
		if err := store.DeleteSession(ctx, "jobs"); err != nil {
			return nil, err
		}
		replacement := &contract.SessionRecord{ID: "jobs", UserID: "alice", State: map[string]any{"new": true}}
		// Mark the replacement so a stale graph commit is observable.
		if err := store.PutSession(ctx, replacement); err != nil {
			return nil, err
		}
		// An inline job needs only a live worker and the original session.
		_, err := c.TaskCreate(c, harnest.TaskRequest{Name: "late", Target: func() {}})
		rejected.Store(err != nil && strings.Contains(err.Error(), work.ErrCronOwnerGone.Error()))
		return "finished", nil
	})
	graph := harnest.NewGraph(harnest.GraphConfig{
		Name: "jobs", Nodes: map[string]any{"setup": setup},
		Edges: []harnest.GraphEdge{harnest.Edge(harnest.START, "setup"), harnest.Edge("setup", harnest.END)},
	})
	var err error
	rt, err = Start(ctx, graph, Options{Registry: harnest.NewRegistry()})
	// Require a clean startup without any registered task or agent.
	if err != nil {
		t.Fatal(err)
	}
	defer rt.Close()
	_, err = rt.Run(ctx, RunRequest{SessionID: "jobs", UserID: "alice"}, nil)
	// Neither the reverse call nor the graph's final state may commit against the replacement.
	if !rejected.Load() || err == nil {
		t.Fatalf("rejected=%v err=%v", rejected.Load(), err)
	}
	rec, err := rt.wired.Store.GetSession(ctx, "jobs")
	// The replacement must retain its own state.
	if err != nil || rec == nil || rec.State["new"] != true {
		t.Fatalf("replacement was overwritten: %+v err=%v", rec, err)
	}
}
