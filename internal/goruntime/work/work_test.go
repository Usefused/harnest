// Package work tests UTC cron parsing, named queues, retry backoff, graceful drain, and cron triggering.
package work

import (
	"context"
	"errors"
	"sync/atomic"
	"testing"
	"time"

	"harnest.dev/harnest/internal/agentir"
	"harnest.dev/harnest/internal/goruntime/contract"
)

// Compile-time assertion that Scheduler satisfies contract.TaskDispatcher.
var _ contract.TaskDispatcher = (*Scheduler)(nil)

// TestParseCronAndMatches verifies wildcards, exact values, ranges, steps, lists, and Sunday alias 7.
func TestParseCronAndMatches(t *testing.T) {
	sched, err := ParseCron("0,30 */2 1-5 * 1-5")
	if err != nil {
		t.Fatalf("ParseCron valid: %v", err)
	}
	// 2026-06-01 is a Monday.
	match := time.Date(2026, 6, 1, 4, 30, 0, 0, time.UTC)
	if !sched.Matches(match) {
		t.Fatalf("expected %s to match %s", match, sched)
	}
	miss := time.Date(2026, 6, 1, 5, 30, 0, 0, time.UTC)
	if sched.Matches(miss) {
		t.Fatalf("expected %s not to match %s", miss, sched)
	}
	sunday, err := ParseCron("0 9 * * 7")
	if err != nil {
		t.Fatalf("ParseCron sunday alias: %v", err)
	}
	if !sunday.Matches(time.Date(2026, 6, 7, 9, 0, 0, 0, time.UTC)) {
		t.Fatalf("expected day-of-week 7 to match Sunday")
	}
	for _, bad := range []string{"* * *", "60 * * * *", "*/0 * * * *", "5-1 * * * *"} {
		if _, err := ParseCron(bad); err == nil {
			t.Fatalf("expected error for invalid cron %q", bad)
		}
	}
}

// TestSchedulerRetriesAndDrain verifies named queues, exponential retry attempts, and graceful Close drain.
func TestSchedulerRetriesAndDrain(t *testing.T) {
	var attempts int32
	s := NewScheduler(Config{
		Workers:     2,
		QueueSize:   16,
		BaseBackoff: time.Millisecond,
		Handler: func(_ context.Context, effect contract.DeferTaskEffect) (any, error) {
			n := atomic.AddInt32(&attempts, 1)
			if effect.Task == "flaky" && n < 3 {
				return nil, errors.New("transient error")
			}
			return map[string]any{"queue": effect.Queue, "ok": true}, nil
		},
	})
	maxRetries := 2
	if err := s.RegisterTask(agentir.TaskSpec{Name: "flaky", Queue: "emails", MaxRetries: &maxRetries}); err != nil {
		t.Fatalf("RegisterTask: %v", err)
	}
	if err := s.Start(context.Background()); err != nil {
		t.Fatalf("Start: %v", err)
	}
	id, err := s.Enqueue(context.Background(), contract.DeferTaskEffect{Task: "flaky"})
	if err != nil {
		t.Fatalf("Enqueue: %v", err)
	}
	if err := s.Close(); err != nil {
		t.Fatalf("Close: %v", err)
	}
	assertTaskSucceeded(t, s.ListTasks(context.Background()), id, "emails", 3)
}

// assertTaskSucceeded verifies a single task result completed on the expected queue and attempt count.
func assertTaskSucceeded(t *testing.T, tasks []contract.TaskResult, id, queue string, attempts int) {
	t.Helper()
	if len(tasks) != 1 || tasks[0].TaskID != id || tasks[0].Status != "done" || tasks[0].Attempts != attempts || tasks[0].Queue != queue {
		t.Fatalf("unexpected task result: %+v", tasks)
	}
}

// TestSchedulerCronTriggerOncePerMinute verifies UTC cron deduplication within the same minute bucket.
func TestSchedulerCronTriggerOncePerMinute(t *testing.T) {
	fired := make(chan string, 4)
	s := NewScheduler(Config{
		Workers: 1,
		Handler: func(_ context.Context, effect contract.DeferTaskEffect) (any, error) {
			fired <- effect.Task
			return "ok", nil
		},
	})
	target := "digest"
	if err := s.RegisterCron(agentir.CronSpec{Name: "hourly", Schedule: "*/15 * * * *", Task: &target}); err != nil {
		t.Fatalf("RegisterCron: %v", err)
	}
	if crons := s.ListCrons(context.Background()); len(crons) != 1 || crons[0] != "hourly" {
		t.Fatalf("unexpected ListCrons: %v", crons)
	}
	tick := time.Date(2026, 6, 1, 10, 30, 5, 0, time.UTC)
	if names := s.TriggerDueCrons(context.Background(), tick); len(names) != 1 || names[0] != "hourly" {
		t.Fatalf("expected hourly cron to fire, got %v", names)
	}
	if names := s.TriggerDueCrons(context.Background(), tick.Add(20*time.Second)); len(names) != 0 {
		t.Fatalf("expected cron suppressed inside same minute bucket, got %v", names)
	}
	if err := s.Close(); err != nil {
		t.Fatalf("Close: %v", err)
	}
	if got := <-fired; got != "digest" {
		t.Fatalf("expected task digest, got %q", got)
	}
}

// TestSchedulerSkipsStartupMinuteForCrons verifies live Start and live AddDynamicCron wait for the next UTC minute boundary.
func TestSchedulerSkipsStartupMinuteForCrons(t *testing.T) {
	startTime := time.Date(2026, 6, 1, 10, 30, 35, 0, time.UTC)
	s := NewScheduler(Config{
		Workers:  1,
		CronTick: time.Hour,
		Now:      func() time.Time { return startTime },
		Handler:  func(_ context.Context, _ contract.DeferTaskEffect) (any, error) { return "ok", nil },
	})
	// Register a static every-minute cron before Start so it should skip 10:30.
	if err := s.RegisterCron(agentir.CronSpec{Name: "heartbeat", Schedule: "* * * * *"}); err != nil {
		t.Fatalf("RegisterCron: %v", err)
	}
	if err := s.Start(context.Background()); err != nil {
		t.Fatalf("Start: %v", err)
	}
	defer s.Close()
	// Register a dynamic every-minute cron while started so it should also skip 10:30.
	if _, err := s.AddDynamicCron(DynamicCronSpec{ID: "dyn-hb", Schedule: "* * * * *", Task: "heartbeat"}); err != nil {
		t.Fatalf("AddDynamicCron: %v", err)
	}
	if fired := s.TriggerDueCrons(context.Background(), startTime.Add(10*time.Second)); len(fired) != 0 {
		t.Fatalf("expected no cron fire during startup minute, got %v", fired)
	}
	nextMinute := time.Date(2026, 6, 1, 10, 31, 0, 0, time.UTC)
	// Both static and dynamic crons must fire once the clock advances to 10:31.
	if fired := s.TriggerDueCrons(context.Background(), nextMinute); len(fired) != 2 {
		t.Fatalf("expected both crons to fire at next minute boundary, got %v", fired)
	}
}
