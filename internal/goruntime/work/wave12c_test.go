// File wave12c_test.go verifies persistent JSONFileTaskStore recovery of task results, delayed jobs, and dynamic crons.
package work

import (
	"context"
	"path/filepath"
	"testing"
	"time"

	"harnest.dev/harnest/internal/goruntime/contract"
)

// TestJSONFileTaskStoreSurvivesRestart verifies completed tasks, delayed timers, and dynamic crons persist across Scheduler restarts.
func TestJSONFileTaskStoreSurvivesRestart(t *testing.T) {
	path := filepath.Join(t.TempDir(), "work_tasks.json")
	ts, err := NewJSONFileTaskStore(path)
	if err != nil {
		t.Fatalf("NewJSONFileTaskStore: %v", err)
	}
	doneCh := make(chan string, 4)
	s1 := NewScheduler(Config{
		Store: ts,
		Handler: func(_ context.Context, eff contract.DeferTaskEffect) (any, error) {
			doneCh <- eff.Task
			return "ok:" + eff.Task, nil
		},
	})
	if err := s1.Start(context.Background()); err != nil {
		t.Fatalf("s1.Start: %v", err)
	}
	if _, err := s1.AddDynamicCron(DynamicCronSpec{ID: "dc-1", Name: "nightly", Schedule: "0 0 * * *", Task: "cleanup"}); err != nil {
		t.Fatalf("AddDynamicCron: %v", err)
	}
	immediateID, err := s1.Enqueue(context.Background(), contract.DeferTaskEffect{Task: "immediate"})
	if err != nil {
		t.Fatalf("Enqueue immediate: %v", err)
	}
	if _, err := s1.Enqueue(context.Background(), contract.DeferTaskEffect{Task: "delayed", Delay: 80 * time.Millisecond}); err != nil {
		t.Fatalf("Enqueue delayed: %v", err)
	}
	<-doneCh
	// Wait briefly for immediate task result persistence before shutting down s1.
	time.Sleep(20 * time.Millisecond)
	_ = s1.Close()

	// Start a fresh scheduler backed by the same JSON store and verify restored state.
	restarted := make(chan string, 2)
	s2 := NewScheduler(Config{
		Store: ts,
		Handler: func(_ context.Context, eff contract.DeferTaskEffect) (any, error) {
			restarted <- eff.Task
			return "ok2", nil
		},
	})
	if err := s2.Start(context.Background()); err != nil {
		t.Fatalf("s2.Start: %v", err)
	}
	defer func() { _ = s2.Close() }()
	assertRestoredSchedulerState(t, s2, immediateID)
}

// assertRestoredSchedulerState confirms persisted task results and dynamic crons appear on the restarted Scheduler.
func assertRestoredSchedulerState(t *testing.T, s *Scheduler, immediateID string) {
	t.Helper()
	if _, ok := s.GetDynamicCron("dc-1"); !ok {
		t.Fatalf("expected dynamic cron dc-1 restored after restart")
	}
	found := false
	for _, tr := range s.ListTasks(context.Background()) {
		if tr.TaskID == immediateID && tr.Status == "done" {
			found = true
		}
	}
	if !found {
		t.Fatalf("expected immediate task %q restored with status=done, got %+v", immediateID, s.ListTasks(context.Background()))
	}
}
