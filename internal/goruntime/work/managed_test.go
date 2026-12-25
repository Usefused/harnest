// Package work tests private job isolation, idempotency and durable schedule edits.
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

// ownedJob requires a successful metadata-only acknowledgement for a private request.
func ownedJob(t *testing.T, s *Scheduler, owner contract.CronOwner, req CronRequest) DynamicCronState {
	t.Helper()
	out, err := s.ManageCron(owner, req, "")
	// Reject any response that leaks stored job inputs, identity or raw worker errors.
	if err != nil {
		t.Fatalf("%s: %v", req.Action, err)
	}
	job := out.(DynamicCronState)
	if job.Input != nil || job.Owner != nil || job.LastError != "" {
		t.Fatalf("unredacted result: %+v", job)
	}
	return job
}

// TestPrivateCronScopes enforces all owner dimensions, including control mode.
func TestPrivateCronScopes(t *testing.T) {
	s := NewScheduler(Config{})
	defer s.Close()
	owner := contract.CronOwner{UserID: "alice", SessionID: "one", AgentID: "main", Managed: true, CreatedAt: time.Now().UTC()}
	req := CronRequest{Action: "create", Name: "daily", Target: "summary", Schedule: "0 9 * * *", Prompt: "private"}
	job := ownedJob(t, s, owner, req)
	// Identical requests are safe to retry, while changed inputs need a new name.
	if ownedJob(t, s, owner, req).ID != job.ID {
		t.Fatal("duplicate job")
	}
	req.Prompt = "different"
	if _, err := s.ManageCron(owner, req, ""); err == nil {
		t.Fatal("accepted a conflicting name")
	}
	// Host routes cannot manipulate or read the stored data by guessing an ID.
	if _, ok := s.GetDynamicCron(job.ID); ok {
		t.Fatal("public read")
	}
	if err := s.DeleteDynamicCron(job.ID); !errors.Is(err, ErrCronNotFound) {
		t.Fatalf("public delete: %v", err)
	}
	others := []contract.CronOwner{owner, owner, owner, owner, owner}
	others[0].UserID = "eve"
	others[1].SessionID = "two"
	others[2].AgentID = "child"
	others[3].Managed = false
	others[4].CreatedAt = owner.CreatedAt.Add(time.Second)
	for _, other := range others {
		// Neither discovery nor edits may reveal a schedule in another scope.
		out, err := s.ManageCron(other, CronRequest{Action: "list"}, "")
		if err != nil || len(out.([]DynamicCronState)) != 0 {
			t.Fatalf("foreign list: %+v %v", out, err)
		}
		if _, err := s.ManageCron(other, CronRequest{Action: "cancel", ID: job.ID}, ""); !errors.Is(err, ErrCronNotFound) {
			t.Fatalf("foreign cancellation: %v", err)
		}
	}
}

// TestPrivateCronRestart verifies stopped jobs, limits and payloads survive an actual JSON round trip.
func TestPrivateCronRestart(t *testing.T) {
	store, err := NewJSONFileTaskStore(filepath.Join(t.TempDir(), "work.json"))
	// Reuse the same store for two independent scheduler instances.
	if err != nil {
		t.Fatal(err)
	}
	ctx := context.Background()
	owner := contract.CronOwner{SessionID: "one", AgentID: "main", CreatedAt: time.Now().UTC()}
	s := NewScheduler(Config{Store: store})
	job := ownedJob(t, s, owner, CronRequest{Action: "create", Name: "daily", Target: "summary", Schedule: "0 9 * * *", Prompt: "private"})
	one := 1
	ownedJob(t, s, owner, CronRequest{Action: "update", ID: job.ID, Schedule: "* * * * *", MaxRuns: &one})
	ownedJob(t, s, owner, CronRequest{Action: "pause", ID: job.ID})
	_ = s.Close()
	calls := make(chan contract.DeferTaskEffect, 2)
	s = NewScheduler(Config{Store: store, Handler: func(_ context.Context, effect contract.DeferTaskEffect) (any, error) {
		calls <- effect
		return "private result", nil
	}})
	defer s.Close()
	// A restarted process must respect the latest acknowledged edit.
	if err := s.Start(ctx); err != nil {
		t.Fatal(err)
	}
	due := time.Now().UTC().Add(2 * time.Minute)
	if fired := s.TriggerDueCrons(ctx, due); len(fired) != 0 {
		t.Fatal("paused job fired")
	}
	ownedJob(t, s, owner, CronRequest{Action: "resume", ID: job.ID})
	s.TriggerDueCrons(ctx, due.Add(time.Minute))
	s.TriggerDueCrons(ctx, due.Add(2*time.Minute))
	_ = s.Close()
	// The worker receives the prompt once and the public task log receives nothing.
	if len(calls) != 1 || (<-calls).Input["prompt"] != "private" || len(s.ListTasks(ctx)) != 0 {
		t.Fatal("incorrect restored dispatch")
	}
	final := ownedJob(t, s, owner, CronRequest{Action: "get", ID: job.ID})
	if final.Status != CronStatusExhausted || final.Runs != 1 {
		t.Fatalf("limit: %+v", final)
	}
	if _, err := s.ManageCron(owner, CronRequest{Action: "delete", ID: job.ID}, ""); err != nil {
		t.Fatal(err)
	}
}

// assertCallbackReleased checks that the correct worker handle was released exactly once.
func assertCallbackReleased(t *testing.T, releases chan string, id string) {
	t.Helper()
	// Check the buffered count before reading so failures never block.
	if len(releases) != 1 || <-releases != id {
		t.Fatal("callback release count or identity mismatch")
	}
}

// TestWorkerCallbackLifecycle checks that captures stay local and are released on deletion or exhaustion.
func TestWorkerCallbackLifecycle(t *testing.T) {
	store, err := NewJSONFileTaskStore(filepath.Join(t.TempDir(), "work.json"))
	// Inspect the real snapshot so JSON tags alone cannot hide a private argument leak.
	if err != nil {
		t.Fatal(err)
	}
	releases := make(chan string, 4)
	// Observe release calls independently of the worker handler.
	worker := func(_ context.Context, call contract.ToolCallRequest) (contract.ToolCallResult, error) {
		if call.Input["release"] == true {
			releases <- call.CallID
		}
		return contract.ToolCallResult{Output: true}, nil
	}
	s := NewScheduler(Config{Store: store})
	defer s.Close()
	owner := contract.CronOwner{SessionID: "session", AgentID: "main"}
	req := CronRequest{Action: "create", Target: contract.CronCallbackUnit, Name: "local", Callback: &contract.CronCallback{ID: "handle", Worker: worker}, Arguments: map[string]any{"private": "never store"}, Schedule: "* * * * *"}
	job := ownedJob(t, s, owner, req)
	// Write a real snapshot while the closure is live and verify only the named job appears.
	named := ownedJob(t, s, owner, CronRequest{Action: "create", Target: "report", Name: "daily", Schedule: "0 9 * * *"})
	snap, err := store.Load()
	// Neither the arguments nor the internal handle should be persisted.
	if !job.Ephemeral || job.Task != "" || err != nil || len(snap.DynamicCrons) != 1 || snap.DynamicCrons[0].ID != named.ID {
		t.Fatalf("callback persisted: %+v %v", snap, err)
	}
	if err := s.DeleteSessionCrons(&contract.SessionRecord{ID: "session"}); err != nil {
		t.Fatal(err)
	}
	assertCallbackReleased(t, releases, job.ID)
	one := 1
	req.MaxRuns = &one
	job = ownedJob(t, s, owner, req)
	s.TriggerDueCrons(context.Background(), time.Now())
	_ = s.Close()
	// Terminal cleanup must not retain a closure or release it twice on shutdown.
	assertCallbackReleased(t, releases, job.ID)
}

// TestScheduleStoreFailures prevents failed writes and reads from losing a valid schedule.
func TestScheduleStoreFailures(t *testing.T) {
	dir := t.TempDir()
	path := filepath.Join(dir, "work.json")
	store, err := NewJSONFileTaskStore(path)
	// Use real filesystem failures instead of mocking the mutation logic.
	if err != nil {
		t.Fatal(err)
	}
	s := NewScheduler(Config{Store: store})
	defer s.Close()
	job, err := s.AddDynamicCron(DynamicCronSpec{Schedule: "0 9 * * *", Task: "job"})
	if err != nil {
		t.Fatal(err)
	}
	// A directory at the temp path makes every subsequent atomic save fail.
	if err := os.Mkdir(path+".tmp", 0700); err != nil {
		t.Fatal(err)
	}
	if _, err := s.UpdateDynamicCron(job.ID, DynamicCronSpec{Schedule: "0 10 * * *"}); err == nil {
		t.Fatal("acknowledged an unsaved edit")
	}
	if err := s.DeleteDynamicCron(job.ID); err == nil {
		t.Fatal("acknowledged an unsaved deletion")
	}
	got, ok := s.GetDynamicCron(job.ID)
	// In-memory state must agree with the last committed snapshot.
	if !ok || got.Schedule != job.Schedule {
		t.Fatalf("lost schedule: %+v", got)
	}
	if err := os.WriteFile(path, []byte("{"), 0600); err != nil {
		t.Fatal(err)
	}
	if err := s.Start(context.Background()); err == nil {
		t.Fatal("started with corrupt scheduler state")
	}
}
