// Package work verifies manual and scheduled task execution across restarts and owner changes.
package work

import (
	"context"
	"errors"
	"os"
	"path/filepath"
	"testing"
	"time"

	"harnest.dev/harnest/internal/goruntime/contract"
)

// bindingFixture creates an isolated, restartable task and session for each test.
func bindingFixture(t *testing.T) (*JSONFileTaskStore, DynamicTask) {
	t.Helper()
	store, err := NewJSONFileTaskStore(filepath.Join(t.TempDir(), "work.json"))
	// Exercise the actual snapshot encoding and atomic file replacement.
	if err != nil {
		t.Fatal(err)
	}
	owner := contract.CronOwner{UserID: "alice", SessionID: "one", AgentID: "main", CreatedAt: time.Now().UTC()}
	task := DynamicTask{Owner: owner, Queue: "email", TaskBinding: TaskBinding{Name: "reminder", Target: "notify", Durable: true, IdempotencyKey: "unique", Arguments: map[string]any{"subject": "private"}}}
	return store, task
}

// bindForTest verifies creation and makes the returned handle available for execution.
func bindForTest(t *testing.T, s *Scheduler, task DynamicTask) TaskHandle {
	t.Helper()
	handle, err := s.CreateTask(task)
	// Missing IDs would invalidate all downstream ownership checks.
	if err != nil || handle.ID == "" {
		t.Fatalf("create task: %+v, %v", handle, err)
	}
	return handle
}

// TestDynamicTaskOwnership enforces private, immutable arguments and explicit idempotency.
func TestDynamicTaskOwnership(t *testing.T) {
	store, task := bindingFixture(t)
	s := NewScheduler(Config{Store: store})
	defer s.Close()
	handle := bindForTest(t, s, task)
	// A repeated registration with the same key must not create a second handle.
	if bindForTest(t, s, task) != handle {
		t.Fatal("duplicate task")
	}
	task.Arguments["subject"] = "changed"
	// Mutating the caller's copy must not replace already bound arguments.
	if _, err := s.CreateTask(task); err == nil {
		t.Fatal("replaced private arguments")
	}
	foreign := task.Owner
	foreign.SessionID = "other"
	// Foreign task handles do not grant manual or scheduled access.
	if _, err := s.RunTask(context.Background(), foreign, handle.ID); err == nil {
		t.Fatal("ran foreign task")
	}
	req := CronRequest{Action: "create", TaskID: handle.ID, Name: "once", Schedule: "* * * * *"}
	if _, err := s.ManageCron(foreign, req, ""); err == nil {
		t.Fatal("scheduled foreign task")
	}
	job := ownedJob(t, s, task.Owner, req)
	// No task data should reach the administrative list, even after attachment.
	if job.Ephemeral || len(s.ListDynamicCrons()) != 0 {
		t.Fatal("leaked scheduled task")
	}
	rec := &contract.SessionRecord{ID: "one", UserID: "alice", CreatedAt: task.Owner.CreatedAt}
	// Session deletion must remove both definitions and schedules in one write.
	if err := s.DeleteSessionCrons(rec); err != nil {
		t.Fatal(err)
	}
	snap, err := store.Load()
	if err != nil || len(snap.DynamicTasks)+len(snap.DynamicCrons) != 0 {
		t.Fatalf("orphaned tasks: %v", err)
	}
}

// TestDynamicTaskStorageFailure rejects a missing or broken store and live durable callbacks.
func TestDynamicTaskStorageFailure(t *testing.T) {
	store, task := bindingFixture(t)
	memory := NewScheduler(Config{})
	defer memory.Close()
	// A durability request must never degrade to process-local execution.
	if _, err := memory.CreateTask(task); err == nil {
		t.Fatal("accepted durable task in memory")
	}
	s := NewScheduler(Config{Store: store})
	defer s.Close()
	task.Callback = &contract.CronCallback{ID: "local"}
	// Closures have no meaning after worker replacement.
	if _, err := s.CreateTask(task); err == nil {
		t.Fatal("accepted a durable closure")
	}
	task.Callback = nil
	// Block the sibling temp file to force a failed atomic commit.
	if err := os.Mkdir(store.path+".tmp", 0700); err != nil {
		t.Fatal(err)
	}
	if _, err := s.CreateTask(task); err == nil || len(s.dynamicTasks) != 0 {
		t.Fatal("acknowledged or retained unsaved task")
	}
}

// TestDynamicTaskRecovery snapshots interrupted manual and last scheduled runs before either finishes.
func TestDynamicTaskRecovery(t *testing.T) {
	store, task := bindingFixture(t)
	ctx := context.Background()
	started := make(chan string, 4)
	release := make(chan struct{})
	// Freeze admitted work while a second scheduler opens a copy of the crash-time snapshot.
	handler := func(_ context.Context, e contract.DeferTaskEffect) (any, error) {
		started <- e.RunID
		<-release
		return "private result", nil
	}
	s := NewScheduler(Config{Store: store, Handler: handler})
	defer s.Close()
	defer close(release)
	handle := bindForTest(t, s, task)
	one := 1
	ownedJob(t, s, task.Owner, CronRequest{Action: "create", TaskID: handle.ID, Name: "once", Schedule: "* * * * *", MaxRuns: &one})
	// Creating a task and attaching a schedule must leave the worker idle.
	if len(started) != 0 {
		t.Fatal("ran on registration")
	}
	go func() { _, _ = s.RunTask(ctx, task.Owner, handle.ID) }()
	manual := nextTaskID(t, started)
	s.TriggerDueCrons(ctx, time.Now().UTC())
	tick := nextTaskID(t, started)
	snapshot, err := store.Load()
	// Verify a real persisted one-shot schedule can be exhausted and still have pending work.
	if err != nil || len(snapshot.DynamicCrons) != 1 || snapshot.DynamicCrons[0].Status != CronStatusExhausted {
		t.Fatal("missing final occurrence", err)
	}
	verifyRecoveredExecutions(t, task, snapshot, manual, tick)
}

// nextTaskID bounds tests that wait for actual scheduler invocations.
func nextTaskID(t *testing.T, calls <-chan string) string {
	t.Helper()
	select {
	case id := <-calls:
		return id
	case <-time.After(3 * time.Second):
		t.Fatal("task did not run")
		return ""
	}
}

// verifyRecoveredExecutions verifies run identities, privacy and completion after an abrupt stop.
func verifyRecoveredExecutions(t *testing.T, task DynamicTask, snap SchedulerSnapshot, manual, tick string) {
	t.Helper()
	store, _ := bindingFixture(t)
	// Use an independent file so the original worker cannot finalize these records.
	if err := store.Save(snap); err != nil {
		t.Fatal(err)
	}
	calls := make(chan string, 8)
	handler := func(_ context.Context, e contract.DeferTaskEffect) (any, error) {
		// Restart must restore the same arguments, task registry and queue.
		if e.Task != "notify" || e.Queue != "email" || e.Input["arguments"].(map[string]any)["subject"] != "private" {
			return nil, errors.New("wrong binding")
		}
		calls <- e.RunID
		return nil, nil
	}
	s := NewScheduler(Config{Store: store, Handler: handler})
	ctx := context.Background()
	defer s.Close()
	// Re-arm unfinished runs and poll twice to catch accidental duplicate dispatch.
	if err := s.Start(ctx); err != nil {
		t.Fatal(err)
	}
	s.TriggerDueCrons(ctx, time.Now())
	s.TriggerDueCrons(ctx, time.Now().Add(time.Minute))
	got := map[string]bool{nextTaskID(t, calls): true, nextTaskID(t, calls): true}
	// A retry of task creation should return the original handle across a restart.
	if bindForTest(t, s, task).ID != snap.DynamicTasks[0].ID {
		t.Fatal("lost durable handle")
	}
	_ = s.Close()
	assertRecoveryComplete(t, store, got[manual], got[tick], len(calls)+len(s.ListTasks(ctx)))
}

// assertRecoveryComplete checks that workers released all markers without publishing a result.
func assertRecoveryComplete(t *testing.T, store *JSONFileTaskStore, manual, tick bool, extra int) {
	t.Helper()
	// Both executions must retain their original IDs without an extra or public result.
	if !manual || !tick || extra != 0 {
		t.Fatal("missing, duplicated or published run")
	}
	done, err := store.Load()
	// A clean completion must never be replayed on the next restart.
	if err != nil || len(done.DynamicTasks[0].Pending) != 0 || done.DynamicCrons[0].PendingRunID != "" {
		t.Fatal("uncleared execution marker")
	}
}
