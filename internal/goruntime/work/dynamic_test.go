// Package work tests dynamic cron CRUD, pause/resume, max_runs, max_consecutive_failures, and live CancelTask.
package work

import (
	"context"
	"errors"
	"sync/atomic"
	"testing"
	"time"

	"harnest.dev/harnest/internal/goruntime/contract"
)

// TestDynamicCronCRUDLimitsAndPause verifies add, update, pause, resume, delete, max_runs, and max_consecutive_failures.
func TestDynamicCronCRUDLimitsAndPause(t *testing.T) {
	var failMode int32
	s := NewScheduler(Config{
		Workers: 1,
		Handler: func(_ context.Context, _ contract.DeferTaskEffect) (any, error) {
			if atomic.LoadInt32(&failMode) == 1 {
				return nil, errors.New("boom")
			}
			return "ok", nil
		},
	})
	defer s.Close()
	t0 := time.Date(2026, 12, 20, 4, 0, 0, 0, time.UTC)
	verifyDynamicCronMaxRunsAndPause(t, s, t0)
	atomic.StoreInt32(&failMode, 1)
	verifyDynamicCronFailureTripAndCRUD(t, s, t0)
}

// verifyDynamicCronMaxRunsAndPause tests pause, resume, and exhaustion at max_runs.
func verifyDynamicCronMaxRunsAndPause(t *testing.T, s *Scheduler, t0 time.Time) {
	t.Helper()
	st, err := s.AddDynamicCron(DynamicCronSpec{ID: "c-limit", Name: "Limited Job", Schedule: "* * * * *", Task: "job", MaxRuns: 2})
	if err != nil || st.Status != CronStatusActive {
		t.Fatalf("AddDynamicCron: %+v err=%v", st, err)
	}
	if fired := s.TriggerDueCrons(context.Background(), t0); len(fired) != 1 || fired[0] != "c-limit" {
		t.Fatalf("expected run 1 to fire, got %v", fired)
	}
	if _, err := s.PauseDynamicCron("c-limit"); err != nil {
		t.Fatalf("PauseDynamicCron: %v", err)
	}
	if fired := s.TriggerDueCrons(context.Background(), t0.Add(time.Minute)); len(fired) != 0 {
		t.Fatalf("expected paused cron suppressed, got %v", fired)
	}
	assertDynamicCronResumeAndExhaust(t, s, t0)
}

// assertDynamicCronResumeAndExhaust resumes c-limit, fires its final run, and confirms exhaustion.
func assertDynamicCronResumeAndExhaust(t *testing.T, s *Scheduler, t0 time.Time) {
	t.Helper()
	if _, err := s.ResumeDynamicCron("c-limit"); err != nil {
		t.Fatalf("ResumeDynamicCron: %v", err)
	}
	s.TriggerDueCrons(context.Background(), t0.Add(2*time.Minute))
	got, ok := s.GetDynamicCron("c-limit")
	if !ok || got.Status != CronStatusExhausted || got.Runs != 2 {
		t.Fatalf("expected exhausted after 2 runs, got %+v ok=%v", got, ok)
	}
}

// verifyDynamicCronFailureTripAndCRUD tests max_consecutive_failures, update, and delete.
func verifyDynamicCronFailureTripAndCRUD(t *testing.T, s *Scheduler, t0 time.Time) {
	t.Helper()
	if _, err := s.AddDynamicCron(DynamicCronSpec{ID: "c-fail", Schedule: "* * * * *", Task: "job", MaxConsecutiveFailures: 1}); err != nil {
		t.Fatalf("AddDynamicCron c-fail: %v", err)
	}
	s.TriggerDueCrons(context.Background(), t0.Add(4*time.Minute))
	waitForCronStatus(t, s, "c-fail", CronStatusFailed)
	if _, err := s.UpdateDynamicCron("c-limit", DynamicCronSpec{Schedule: "*/5 * * * *", Task: "job2"}); err != nil {
		t.Fatalf("UpdateDynamicCron: %v", err)
	}
	if err := s.DeleteDynamicCron("c-limit"); err != nil {
		t.Fatalf("DeleteDynamicCron: %v", err)
	}
	if _, ok := s.GetDynamicCron("c-limit"); ok {
		t.Fatalf("expected c-limit deleted")
	}
}

// waitForCronStatus polls GetDynamicCron briefly until status matches want.
func waitForCronStatus(t *testing.T, s *Scheduler, id, want string) {
	t.Helper()
	deadline := time.Now().Add(2 * time.Second)
	for time.Now().Before(deadline) {
		if st, ok := s.GetDynamicCron(id); ok && st.Status == want {
			return
		}
		time.Sleep(5 * time.Millisecond)
	}
	st, _ := s.GetDynamicCron(id)
	t.Fatalf("cron %s did not reach %q, got %+v", id, want, st)
}

// TestCancelTaskCancelsRunningAndDelayedJobs verifies CancelTask aborts active handlers and delayed tasks.
func TestCancelTaskCancelsRunningAndDelayedJobs(t *testing.T) {
	started := make(chan struct{})
	canceled := make(chan struct{})
	s := NewScheduler(Config{
		Workers: 2,
		Handler: func(ctx context.Context, effect contract.DeferTaskEffect) (any, error) {
			close(started)
			<-ctx.Done()
			close(canceled)
			return nil, ctx.Err()
		},
	})
	defer s.Close()

	runID, err := s.Enqueue(context.Background(), contract.DeferTaskEffect{Task: "slow"})
	if err != nil {
		t.Fatalf("Enqueue slow: %v", err)
	}
	<-started
	if !s.CancelTask(runID) {
		t.Fatalf("expected CancelTask to cancel running job")
	}
	<-canceled

	delayedID, err := s.Enqueue(context.Background(), contract.DeferTaskEffect{Task: "later", Delay: time.Hour})
	if err != nil {
		t.Fatalf("Enqueue delayed: %v", err)
	}
	if !s.CancelTask(delayedID) {
		t.Fatalf("expected CancelTask to cancel delayed job")
	}
	if s.CancelTask(delayedID) {
		t.Fatalf("expected duplicate CancelTask on terminal job to return false")
	}
}
