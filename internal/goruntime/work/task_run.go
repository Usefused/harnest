// Package work dispatches bound tasks for manual runs and scheduled ticks through the same workers.
package work

import (
	"context"
	"errors"

	"harnest.dev/harnest/internal/goruntime/contract"
)

// taskCompletion returns a private result only to the tool waiting for an explicit run.
type taskCompletion struct {
	output any
	err    error
}

// RunTask executes one bound invocation and waits without changing any cron counters.
func (s *Scheduler) RunTask(ctx context.Context, owner contract.CronOwner, id string) (any, error) {
	task, err := s.resolveTask(&owner, id)
	// Only the owning session may run a task, even with a valid handle.
	if err != nil {
		return nil, err
	}
	runID := "cron_" + newTaskID()
	// Record manual work before sending it to an executor.
	if task.Durable {
		if err := s.markManualRun(task.ID, runID, true); err != nil {
			return nil, err
		}
	}
	done := make(chan taskCompletion, 1)
	// A rejected queue admission must not be replayed by a future worker.
	if err := s.enqueueTask(ctx, task, runID, "", done); err != nil {
		if task.Durable {
			_ = s.markManualRun(task.ID, runID, false)
		}
		return nil, err
	}
	// Caller cancellation stops waiting. An admitted job has its own lifetime.
	select {
	case result := <-done:
		return result.output, result.err
	case <-ctx.Done():
		return nil, ctx.Err()
	}
}

// enqueueTask resolves arguments, queue and retries identically for explicit and scheduled runs.
func (s *Scheduler) enqueueTask(ctx context.Context, task DynamicTask, runID, cronID string, done chan taskCompletion) error {
	// Each fresh tick gets its own ID. Recovered runs keep the original one.
	if runID == "" {
		runID = "cron_" + newTaskID()
	}
	effect := contract.DeferTaskEffect{Task: task.Target, Queue: task.Queue, CronOwner: &task.Owner, CronCallback: task.Callback, RunID: runID, CallID: task.ID, ReturnOutput: done != nil, TaskRetries: task.MaxRetries,
		Input: map[string]any{"arguments": cloneWorkMap(task.Arguments), "direct_task": true}}
	job := s.buildQueuedJob(effect)
	job.dynamicCronID, job.done = cronID, done
	// A manual run has no schedule to own its pending marker.
	if task.Durable && cronID == "" {
		job.manualTaskID = task.ID
	}
	return s.pushToQueue(ctx, job)
}

// markManualRun retains a stable ID for recovery until the handler reaches a terminal outcome.
func (s *Scheduler) markManualRun(taskID, runID string, start bool) error {
	s.mu.Lock()
	defer s.mu.Unlock()
	task, ok := s.dynamicTasks[taskID]
	// A deleted task's private payload cannot be restored by a late completion.
	if !ok {
		return ErrCronOwnerGone
	}
	// An execution marker belongs solely to its task.
	if start {
		task.Pending = append(task.Pending, runID)
	} else {
		for i, id := range task.Pending {
			// Retire just this execution, preserving simultaneous explicit runs.
			if id == runID {
				task.Pending = append(task.Pending[:i], task.Pending[i+1:]...)
				break
			}
		}
	}
	s.dynamicTasks[taskID] = task
	// Reject a failed admission without leaving phantom work in a later snapshot.
	if err := s.persistLocked(); err != nil {
		if start {
			task.Pending = task.Pending[:len(task.Pending)-1]
			s.dynamicTasks[taskID] = task
		}
		return err
	}
	return nil
}

// resumeTaskRuns restores only runs that had been explicitly requested before restart.
func (s *Scheduler) resumeTaskRuns(ctx context.Context) {
	for _, task := range s.restoredRuns {
		for _, id := range task.Pending {
			// A closed scheduler leaves the uncompleted marker for the next startup.
			if err := s.enqueueTask(ctx, task, id, "", nil); err != nil {
				return
			}
		}
	}
	s.restoredRuns = nil
}

// completeTask releases manual recovery state before replying to the waiting tool.
func (s *Scheduler) completeTask(job queuedJob, output any, err error) {
	// Cron executions are finalized against their own schedules.
	if job.manualTaskID != "" {
		if saveErr := s.markManualRun(job.manualTaskID, job.effect.RunID, false); saveErr != nil {
			err = saveErr
		}
	}
	// Never send a raw worker failure to a caller or the public work log.
	if job.done != nil {
		if err != nil {
			err = errors.New("task execution failed")
			output = nil
		}
		job.done <- taskCompletion{output: output, err: err}
	}
}
