// Package work implements a bounded worker pool, named task queues, retries, and UTC cron scheduling.
package work

import (
	"context"
	"crypto/rand"
	"encoding/hex"
	"errors"
	"fmt"
	"sort"
	"strings"
	"sync"
	"time"

	"harnest.dev/harnest/internal/agentir"
	"harnest.dev/harnest/internal/goruntime/contract"
)

// TaskHandler executes a queued background task or cron job.
type TaskHandler func(ctx context.Context, effect contract.DeferTaskEffect) (any, error)

// Config tunes worker concurrency, queue capacity, retry backoff, and cron tick interval.
type Config struct {
	Workers     int
	QueueSize   int
	BaseBackoff time.Duration
	CronTick    time.Duration
	Handler     TaskHandler
	Now         func() time.Time
	Store       TaskStore
}

// queuedJob wraps a deferred task effect with retry metadata, dynamic cron ownership, and assigned task ID.
type queuedJob struct {
	id            string
	effect        contract.DeferTaskEffect
	maxRetries    int
	timeout       time.Duration
	dynamicCronID string
	manualTaskID  string
	done          chan taskCompletion
}

// registeredCron pairs an IR CronSpec with its parsed UTC CronSchedule and last fired minute bucket.
type registeredCron struct {
	spec       agentir.CronSpec
	schedule   *CronSchedule
	lastMinute int64
}

// Scheduler implements contract.TaskDispatcher with bounded workers, retries, live dynamic crons, and task cancellation.
type Scheduler struct {
	mu           sync.RWMutex
	cfg          Config
	tasks        map[string]agentir.TaskSpec
	targets      map[string]agentir.TaskSpec
	crons        map[string]*registeredCron
	restoredRuns []DynamicTask
	dynamicTasks map[string]DynamicTask
	dynamicCrons map[string]*dynamicCronEntry
	results      map[string]contract.TaskResult
	jobCancels   map[string]context.CancelFunc
	canceledJobs map[string]bool
	delayedJobs  map[string]PersistedDelayedJob
	order        []string
	queues       map[string]chan queuedJob
	started      bool
	closed       bool
	stopCron     context.CancelFunc
	wg           sync.WaitGroup
	drainWG      sync.WaitGroup
	admissionWG  sync.WaitGroup
	delayedWG    sync.WaitGroup
	lifecycleMu  sync.Mutex
}

// NewScheduler constructs a task and cron Scheduler using sensible defaults for omitted fields.
func NewScheduler(cfg Config) *Scheduler {
	cfg = normalizeWorkConfig(cfg)
	return &Scheduler{
		cfg:          cfg,
		tasks:        make(map[string]agentir.TaskSpec),
		targets:      make(map[string]agentir.TaskSpec),
		crons:        make(map[string]*registeredCron),
		dynamicTasks: make(map[string]DynamicTask),
		dynamicCrons: make(map[string]*dynamicCronEntry),
		results:      make(map[string]contract.TaskResult),
		jobCancels:   make(map[string]context.CancelFunc),
		canceledJobs: make(map[string]bool),
		delayedJobs:  make(map[string]PersistedDelayedJob),
		queues:       make(map[string]chan queuedJob),
	}
}

// normalizeWorkConfig fills default concurrency, queue capacity, backoff, clock, and handler values.
func normalizeWorkConfig(cfg Config) Config {
	// Default to 4 concurrent workers when unspecified.
	if cfg.Workers <= 0 {
		cfg.Workers = 4
	}
	// Bound queued tasks so producers feel backpressure instead of unbounded memory growth.
	if cfg.QueueSize <= 0 {
		cfg.QueueSize = 128
	}
	// Default exponential backoff base delay for transient task failures.
	if cfg.BaseBackoff <= 0 {
		cfg.BaseBackoff = 10 * time.Millisecond
	}
	// Poll cron expressions regularly enough to catch minute transitions promptly.
	if cfg.CronTick <= 0 {
		cfg.CronTick = 500 * time.Millisecond
	}
	if cfg.Now == nil {
		cfg.Now = func() time.Time { return time.Now().UTC() }
	}
	return cfg
}

// RegisterTask records an IR TaskSpec so Enqueue can inherit queue, retry, and timeout defaults.
func (s *Scheduler) RegisterTask(spec agentir.TaskSpec) error {
	if strings.TrimSpace(spec.Name) == "" {
		return fmt.Errorf("task name must be non-empty")
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	s.tasks[spec.Name] = spec
	return nil
}

// RegisterTarget keeps dynamic retry and timeout policy separate from public task names.
func (s *Scheduler) RegisterTarget(id string, policy agentir.TaskSpec) {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.targets[id] = policy
}

// RegisterCron parses and registers an IR CronSpec for UTC scheduling.
func (s *Scheduler) RegisterCron(spec agentir.CronSpec) error {
	if strings.TrimSpace(spec.Name) == "" {
		return fmt.Errorf("cron name must be non-empty")
	}
	sched, err := ParseCron(spec.Schedule)
	if err != nil {
		return fmt.Errorf("register cron %q: %w", spec.Name, err)
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	s.crons[spec.Name] = &registeredCron{spec: spec, schedule: sched, lastMinute: -1}
	return nil
}

// Start launches the default worker pool and UTC cron ticker loop.
func (s *Scheduler) Start(ctx context.Context) error {
	s.lifecycleMu.Lock()
	defer s.lifecycleMu.Unlock()
	if s.closed {
		return fmt.Errorf("scheduler is closed")
	}
	if s.started {
		return nil
	}
	// A failed restore must not silently overwrite existing jobs with an empty snapshot.
	if err := s.restoreFromStore(ctx); err != nil {
		return err
	}
	s.started = true
	// Seed uninitialized crons to the current minute bucket so live startup waits for the next cron boundary.
	s.markStartupMinute(s.cfg.Now())
	cronCtx, cancel := context.WithCancel(ctx)
	s.stopCron = cancel
	s.ensureQueueLocked("default")
	s.wg.Add(1)
	go s.runCronLoop(cronCtx)
	return nil
}

// markStartupMinute marks uninitialized static and restored dynamic crons as already handled for the startup minute.
func (s *Scheduler) markStartupMinute(now time.Time) {
	minuteBucket := now.UTC().Unix() / 60
	s.mu.Lock()
	defer s.mu.Unlock()
	for _, entry := range s.crons {
		// Only seed entries that have never fired so explicit prior minute buckets stay intact.
		if entry.lastMinute < 0 {
			entry.lastMinute = minuteBucket
		}
	}
	for _, entry := range s.dynamicCrons {
		// Only seed restored entries that have never fired so live startup skips the partial current minute.
		if entry.lastMinute < 0 {
			entry.lastMinute = minuteBucket
		}
	}
}

// Close stops accepting new tasks and waits for delayed enqueues and queued jobs to drain cleanly.
func (s *Scheduler) Close() error {
	s.lifecycleMu.Lock()
	if s.closed {
		s.lifecycleMu.Unlock()
		return nil
	}
	s.closed = true
	cancel := s.stopCron
	s.lifecycleMu.Unlock()

	if cancel != nil {
		cancel()
	}
	s.delayedWG.Wait()
	// Wait for senders admitted before closure before closing their channels.
	s.admissionWG.Wait()
	s.mu.Lock()
	for _, ch := range s.queues {
		close(ch)
	}
	s.mu.Unlock()
	s.drainWG.Wait()
	s.wg.Wait()
	// Drop any outstanding closures before shutting down the owning Unit executors.
	s.releaseCallbacks()
	return nil
}

// releaseCallbacks detaches live callbacks without changing any persisted schedules.
func (s *Scheduler) releaseCallbacks() {
	removed := make(map[string]*dynamicCronEntry)
	s.mu.Lock()
	for id, entry := range s.dynamicCrons {
		// Only ephemeral jobs need worker cleanup.
		if entry.state.Ephemeral {
			removed[id] = entry
			delete(s.dynamicCrons, id)
		}
	}
	tasks, _ := s.detachTasksLocked(nil)
	s.mu.Unlock()
	releaseCronCallbacks(removed, tasks)
}

// CancelTask cancels a queued, delayed, or actively running job via context cancellation.
func (s *Scheduler) CancelTask(taskID string) bool {
	s.mu.Lock()
	rec, exists := s.results[taskID]
	if !exists || isTerminalTaskStatus(rec.Status) {
		s.mu.Unlock()
		return false
	}
	s.canceledJobs[taskID] = true
	cancel := s.jobCancels[taskID]
	rec.Status = "canceled"
	rec.Error = context.Canceled.Error()
	s.results[taskID] = rec
	s.persistLocked()
	s.mu.Unlock()
	if cancel != nil {
		cancel()
	}
	return true
}

// isTerminalTaskStatus reports whether status represents a finished task state.
func isTerminalTaskStatus(status string) bool {
	return status == "done" || status == "failed" || status == "canceled"
}

// Enqueue schedules a deferred background task on its resolved named queue.
func (s *Scheduler) Enqueue(ctx context.Context, effect contract.DeferTaskEffect) (string, error) {
	return s.enqueueWithCron(ctx, effect, "")
}

// enqueueWithCron enqueues a task optionally associated with a dynamic cron ID for run/failure accounting.
func (s *Scheduler) enqueueWithCron(ctx context.Context, effect contract.DeferTaskEffect, dynamicCronID string) (string, error) {
	if strings.TrimSpace(effect.Task) == "" {
		return "", fmt.Errorf("task name must be non-empty")
	}
	s.lifecycleMu.Lock()
	if s.closed {
		s.lifecycleMu.Unlock()
		return "", fmt.Errorf("scheduler is closed")
	}
	s.lifecycleMu.Unlock()

	job := s.buildQueuedJob(effect)
	job.dynamicCronID = dynamicCronID
	// Private invocations have an independent correlation ID for hooks and session commits.
	if effect.CronOwner != nil && effect.RunID == "" {
		job.effect.RunID = "cron_" + job.id
	}
	s.recordInitialResult(job)
	if effect.Delay > 0 {
		s.scheduleDelayed(ctx, job, effect.Delay)
		return job.id, nil
	}
	if err := s.pushToQueue(ctx, job); err != nil {
		return "", err
	}
	return job.id, nil
}

// buildQueuedJob resolves queue name, retry count, and timeout from any matching TaskSpec.
func (s *Scheduler) buildQueuedJob(effect contract.DeferTaskEffect) queuedJob {
	s.mu.RLock()
	spec := s.tasks[effect.Task]
	// Dynamic aliases must never inherit an unrelated task's execution policy.
	if effect.CronOwner != nil {
		spec = s.targets[effect.Task]
		// A bound task may explicitly override the handler's retry budget, including zero.
		if effect.TaskRetries != nil {
			spec.MaxRetries = effect.TaskRetries
		}
	}
	s.mu.RUnlock()

	queue := strings.TrimSpace(effect.Queue)
	// Use the declared task queue when callers omit it.
	if queue == "" {
		queue = strings.TrimSpace(spec.Queue)
	}
	if queue == "" {
		queue = "default"
	}
	effect.Queue = queue
	job := queuedJob{
		id:     newTaskID(),
		effect: effect,
	}
	// Missing registrations have the zero-value policy.
	if spec.MaxRetries != nil && *spec.MaxRetries > 0 {
		job.maxRetries = *spec.MaxRetries
	}
	// Apply a positive configured timeout only.
	if spec.TimeoutSeconds != nil && *spec.TimeoutSeconds > 0 {
		job.timeout = time.Duration(*spec.TimeoutSeconds) * time.Second
	}
	return job
}

// scheduleDelayed waits for delay before pushing job onto its queue, surviving caller request completion while honoring CancelTask.
func (s *Scheduler) scheduleDelayed(ctx context.Context, job queuedJob, delay time.Duration) {
	// Detach from caller HTTP request cancellation so delayed tasks survive turn completion while still honoring CancelTask.
	jobCtx, cancel := s.registerJobCancel(context.WithoutCancel(ctx), job.id)
	s.mu.Lock()
	s.delayedJobs[job.id] = PersistedDelayedJob{
		ID:            job.id,
		Effect:        job.effect,
		MaxRetries:    job.maxRetries,
		TimeoutNanos:  int64(job.timeout),
		DynamicCronID: job.dynamicCronID,
		RunAt:         s.cfg.Now().Add(delay),
	}
	s.persistLocked()
	s.mu.Unlock()
	s.delayedWG.Add(1)
	go func() {
		defer s.delayedWG.Done()
		defer s.clearJobCancel(job.id, cancel)
		timer := time.NewTimer(delay)
		defer timer.Stop()
		select {
		case <-jobCtx.Done():
			s.clearDelayedJob(job.id)
			s.updateResult(job.id, "canceled", nil, jobCtx.Err().Error(), 0)
		case <-timer.C:
			s.clearDelayedJob(job.id)
			if s.isJobCanceled(job.id) {
				return
			}
			if err := s.pushToQueue(context.Background(), job); err != nil {
				s.updateResult(job.id, "failed", nil, err.Error(), 0)
			}
		}
	}()
}

// clearDelayedJob removes a completed or canceled delayed job marker and persists state.
func (s *Scheduler) clearDelayedJob(taskID string) {
	s.mu.Lock()
	defer s.mu.Unlock()
	if _, ok := s.delayedJobs[taskID]; ok {
		delete(s.delayedJobs, taskID)
		s.persistLocked()
	}
}

// persistLocked writes a consistent SchedulerSnapshot when a TaskStore is configured. Caller must hold s.mu.
func (s *Scheduler) persistLocked() error {
	// A scheduler without a store commits only in memory.
	if s.cfg.Store == nil {
		return nil
	}
	return s.cfg.Store.Save(s.snapshotLocked())
}

// snapshotLocked clones order, results, delayed jobs, and dynamic crons for persistence. Caller must hold s.mu.
func (s *Scheduler) snapshotLocked() SchedulerSnapshot {
	results := make(map[string]contract.TaskResult, len(s.results))
	for k, v := range s.results {
		results[k] = v
	}
	delayed := make([]PersistedDelayedJob, 0, len(s.delayedJobs))
	for _, dj := range s.delayedJobs {
		delayed = append(delayed, dj)
	}
	dyn := make([]DynamicCronState, 0, len(s.dynamicCrons))
	for _, entry := range s.dynamicCrons {
		// Never save a live closure or a reference to a memory-only task.
		if entry.state.Ephemeral {
			continue
		}
		dyn = append(dyn, cloneDynamicCronState(entry.state))
	}
	return SchedulerSnapshot{
		Order:        append([]string(nil), s.order...),
		Results:      results,
		Delayed:      delayed,
		DynamicTasks: s.taskSnapshotLocked(),
		DynamicCrons: dyn,
	}
}

// restoreFromStore reloads persisted results, dynamic crons, and pending delayed jobs on Start.
func (s *Scheduler) restoreFromStore(ctx context.Context) error {
	// Memory-only schedulers have no state to restore.
	if s.cfg.Store == nil {
		return nil
	}
	snap, err := s.cfg.Store.Load()
	// Leave the scheduler stopped so the store can be repaired before retry.
	if err != nil {
		return fmt.Errorf("restore work scheduler: %w", err)
	}
	var toReschedule []PersistedDelayedJob
	s.mu.Lock()
	for _, id := range snap.Order {
		if _, seen := s.results[id]; !seen {
			s.order = append(s.order, id)
		}
	}
	for id, res := range snap.Results {
		s.results[id] = res
	}
	// Restore immutable definitions before their schedules can be dispatched.
	for _, task := range snap.DynamicTasks {
		task.Owner.CreatedAt = task.Owner.CreatedAt.UTC()
		s.dynamicTasks[task.ID] = task
		// Newly created handles have no pending work and must not run at startup.
		if len(task.Pending) > 0 {
			task.Pending = append([]string(nil), task.Pending...)
			s.restoredRuns = append(s.restoredRuns, task)
		}
	}
	for _, ds := range snap.DynamicCrons {
		if sched, parseErr := ParseCron(ds.Schedule); parseErr == nil {
			s.dynamicCrons[ds.ID] = &dynamicCronEntry{
				state:      cloneDynamicCronState(ds),
				schedule:   sched,
				lastMinute: -1,
			}
		}
	}
	toReschedule = append(toReschedule, snap.Delayed...)
	s.mu.Unlock()
	s.rescheduleRestoredDelayed(ctx, toReschedule)
	return nil
}

// rescheduleRestoredDelayed re-arms persisted delayed timers using their remaining wall-clock duration.
func (s *Scheduler) rescheduleRestoredDelayed(ctx context.Context, delayed []PersistedDelayedJob) {
	now := s.cfg.Now()
	for _, dj := range delayed {
		if s.isJobCanceled(dj.ID) {
			continue
		}
		remaining := dj.RunAt.Sub(now)
		if remaining < 0 {
			remaining = 0
		}
		s.scheduleDelayed(ctx, queuedJob{
			id:            dj.ID,
			effect:        dj.Effect,
			maxRetries:    dj.MaxRetries,
			timeout:       time.Duration(dj.TimeoutNanos),
			dynamicCronID: dj.DynamicCronID,
		}, remaining)
	}
}

// registerJobCancel attaches a per-job cancel handle unless the job was already canceled.
func (s *Scheduler) registerJobCancel(parent context.Context, taskID string) (context.Context, context.CancelFunc) {
	jobCtx, cancel := context.WithCancel(parent)
	s.mu.Lock()
	if s.canceledJobs[taskID] {
		s.mu.Unlock()
		cancel()
		return jobCtx, cancel
	}
	s.jobCancels[taskID] = cancel
	s.mu.Unlock()
	return jobCtx, cancel
}

// clearJobCancel releases the per-job cancel handle and context resources.
func (s *Scheduler) clearJobCancel(taskID string, cancel context.CancelFunc) {
	s.mu.Lock()
	delete(s.jobCancels, taskID)
	s.mu.Unlock()
	cancel()
}

// isJobCanceled reports whether CancelTask was requested for taskID.
func (s *Scheduler) isJobCanceled(taskID string) bool {
	s.mu.RLock()
	defer s.mu.RUnlock()
	return s.canceledJobs[taskID]
}

// pushToQueue enqueues job into its named worker queue, creating workers lazily if needed.
func (s *Scheduler) pushToQueue(ctx context.Context, job queuedJob) error {
	s.lifecycleMu.Lock()
	if s.closed {
		s.lifecycleMu.Unlock()
		return fmt.Errorf("scheduler is closed")
	}
	s.mu.Lock()
	ch := s.ensureQueueLocked(job.effect.Queue)
	// Reserve this send while the lifecycle lock still excludes shutdown.
	s.admissionWG.Add(1)
	defer s.admissionWG.Done()
	s.mu.Unlock()
	s.lifecycleMu.Unlock()

	select {
	case ch <- job:
		return nil
	case <-ctx.Done():
		return ctx.Err()
	}
}

// ensureQueueLocked returns the worker channel for queue, spawning bounded workers on first use.
func (s *Scheduler) ensureQueueLocked(queue string) chan queuedJob {
	if ch, ok := s.queues[queue]; ok {
		return ch
	}
	ch := make(chan queuedJob, s.cfg.QueueSize)
	s.queues[queue] = ch
	for i := 0; i < s.cfg.Workers; i++ {
		s.drainWG.Add(1)
		go s.runWorker(ch)
	}
	return ch
}

// runWorker drains jobs from one named queue channel until closed.
func (s *Scheduler) runWorker(ch <-chan queuedJob) {
	defer s.drainWG.Done()
	for job := range ch {
		s.executeWithRetry(job)
	}
}

// executeWithRetry invokes the configured TaskHandler with exponential backoff up to maxRetries, honoring CancelTask.
func (s *Scheduler) executeWithRetry(job queuedJob) {
	jobCtx, cancel := s.registerJobCancel(context.Background(), job.id)
	defer s.clearJobCancel(job.id, cancel)
	if jobCtx.Err() != nil {
		s.updateResult(job.id, "canceled", nil, jobCtx.Err().Error(), 0)
		return
	}
	s.markJobRunning(job.id)
	totalAttempts := job.maxRetries + 1
	var lastErr error
	for attempt := 1; attempt <= totalAttempts; attempt++ {
		out, err := s.invokeHandler(jobCtx, job)
		if err == nil {
			s.updateResult(job.id, "done", out, "", attempt)
			s.recordDynamicCronOutcome(job.dynamicCronID, nil)
			s.completeTask(job, out, nil)
			return
		}
		if s.isJobCanceled(job.id) || jobCtx.Err() != nil {
			s.updateResult(job.id, "canceled", nil, context.Canceled.Error(), attempt)
			return
		}
		lastErr = err
		// A retired session is permanent and cannot be fixed by retrying.
		if errors.Is(err, ErrCronOwnerGone) {
			break
		}
		if attempt < totalAttempts && !sleepWithCancel(jobCtx, s.cfg.BaseBackoff<<(attempt-1)) {
			s.updateResult(job.id, "canceled", nil, context.Canceled.Error(), attempt)
			return
		}
	}
	s.finishFailedJob(job, lastErr, totalAttempts)
}

// markJobRunning transitions a non-canceled queued task to running state.
func (s *Scheduler) markJobRunning(taskID string) {
	s.mu.Lock()
	defer s.mu.Unlock()
	rec, visible := s.results[taskID]
	// Private jobs publish counters on their owned schedule only.
	if !visible || s.canceledJobs[taskID] {
		return
	}
	rec.Status = "running"
	s.results[taskID] = rec
}

// finishFailedJob persists a terminal failure status and notifies any owning dynamic cron.
func (s *Scheduler) finishFailedJob(job queuedJob, lastErr error, attempts int) {
	errMsg := ""
	if lastErr != nil {
		errMsg = lastErr.Error()
	}
	s.updateResult(job.id, "failed", nil, errMsg, attempts)
	s.recordDynamicCronOutcome(job.dynamicCronID, lastErr)
	s.completeTask(job, nil, lastErr)
}

// sleepWithCancel sleeps for delay unless ctx cancels first, returning true if the full delay elapsed.
func sleepWithCancel(ctx context.Context, delay time.Duration) bool {
	timer := time.NewTimer(delay)
	defer timer.Stop()
	select {
	case <-ctx.Done():
		return false
	case <-timer.C:
		return true
	}
}

// invokeHandler runs cfg.Handler with the job's cancelable context and optional timeout.
func (s *Scheduler) invokeHandler(parent context.Context, job queuedJob) (any, error) {
	if s.cfg.Handler == nil {
		return nil, fmt.Errorf("no task handler configured")
	}
	ctx := parent
	var cancel context.CancelFunc
	if job.timeout > 0 {
		ctx, cancel = context.WithTimeout(ctx, job.timeout)
		defer cancel()
	}
	return s.cfg.Handler(ctx, job.effect)
}

// runCronLoop ticks periodically and fires matching UTC cron entries at most once per minute.
func (s *Scheduler) runCronLoop(ctx context.Context) {
	defer s.wg.Done()
	s.resumeTaskRuns(ctx)
	ticker := time.NewTicker(s.cfg.CronTick)
	defer ticker.Stop()
	for {
		select {
		case <-ctx.Done():
			return
		case <-ticker.C:
			s.TriggerDueCrons(ctx, s.cfg.Now())
		}
	}
}

// TriggerDueCrons checks all static and dynamic crons against now (UTC) and enqueues due entries once per minute.
func (s *Scheduler) TriggerDueCrons(ctx context.Context, now time.Time) []string {
	utc := now.UTC()
	minuteBucket := utc.Unix() / 60
	var due []agentir.CronSpec

	s.mu.Lock()
	for _, entry := range s.crons {
		// Prevent firing the same cron more than once within the same UTC minute.
		if entry.lastMinute == minuteBucket || !entry.schedule.Matches(utc) {
			continue
		}
		entry.lastMinute = minuteBucket
		due = append(due, entry.spec)
	}
	dueDyn := s.collectDueDynamicCronsLocked(utc, minuteBucket)
	s.mu.Unlock()

	var fired []string
	for _, spec := range due {
		if s.fireStaticCron(ctx, spec, utc) {
			fired = append(fired, spec.Name)
		}
	}
	for _, spec := range dueDyn {
		if s.fireDynamicCron(ctx, spec, utc) {
			fired = append(fired, spec.ID)
		}
	}
	return fired
}

// fireStaticCron enqueues a single static IR cron occurrence and reports success.
func (s *Scheduler) fireStaticCron(ctx context.Context, spec agentir.CronSpec, utc time.Time) bool {
	taskName := spec.Name
	if spec.Task != nil && strings.TrimSpace(*spec.Task) != "" {
		taskName = strings.TrimSpace(*spec.Task)
	}
	_, err := s.Enqueue(ctx, contract.DeferTaskEffect{
		Task:  taskName,
		Queue: spec.Queue,
		Input: map[string]any{"cron": spec.Name, "triggered_at": utc.Format(time.RFC3339)},
	})
	return err == nil
}

// fireDynamicCron enqueues a single dynamic cron occurrence linked to its run/failure tracker.
func (s *Scheduler) fireDynamicCron(ctx context.Context, spec DynamicCronState, utc time.Time) bool {
	taskName := spec.Task
	if strings.TrimSpace(taskName) == "" {
		taskName = spec.Name
	}
	input := cloneWorkMap(spec.Input)
	// Keep the administrative payload format separate from private job arguments.
	if spec.Owner == nil {
		input["cron"] = spec.ID
		input["triggered_at"] = utc.Format(time.RFC3339)
	}
	// A bound task uses the exact same execution path as handle.run().
	if spec.TaskID != "" {
		return s.fireBoundTask(ctx, spec)
	}
	_, err := s.enqueueWithCron(ctx, contract.DeferTaskEffect{Task: taskName, Queue: spec.Queue, Input: input, CronOwner: spec.Owner, CronCallback: spec.callback, CallID: spec.ID}, spec.ID)
	return err == nil
}

// fireBoundTask admits a cron occurrence only against its original task definition.
func (s *Scheduler) fireBoundTask(ctx context.Context, spec DynamicCronState) bool {
	task, err := s.resolveTask(spec.Owner, spec.TaskID)
	// Stale bindings must never fall through to an unrelated deployed unit.
	if err != nil || task.Target != spec.Task {
		s.recordDynamicCronOutcome(spec.ID, ErrCronOwnerGone)
		return false
	}
	// Preserve an unfinished durable occurrence when queue admission is interrupted.
	if err := s.enqueueTask(ctx, task, spec.PendingRunID, spec.ID, nil); err != nil {
		s.retryPending(spec.ID)
		return false
	}
	return true
}

// ListTasks returns a snapshot of queued and completed TaskResults in enqueue order.
func (s *Scheduler) ListTasks(_ context.Context) []contract.TaskResult {
	s.mu.RLock()
	defer s.mu.RUnlock()
	out := make([]contract.TaskResult, 0, len(s.order))
	for _, id := range s.order {
		out = append(out, s.results[id])
	}
	return out
}

// ListCrons returns sorted names of registered cron jobs.
func (s *Scheduler) ListCrons(_ context.Context) []string {
	s.mu.RLock()
	defer s.mu.RUnlock()
	out := make([]string, 0, len(s.crons))
	for name := range s.crons {
		out = append(out, name)
	}
	sort.Strings(out)
	return out
}

// recordInitialResult inserts a queued TaskResult record before worker execution.
func (s *Scheduler) recordInitialResult(job queuedJob) {
	s.mu.Lock()
	defer s.mu.Unlock()
	// Never publish private task or conversation results through the global work listing.
	if job.effect.CronOwner != nil {
		// Only named jobs have run counters in the durable snapshot.
		if job.effect.CronCallback == nil {
			s.persistLocked()
		}
		return
	}
	s.order = append(s.order, job.id)
	s.results[job.id] = contract.TaskResult{
		TaskID: job.id,
		Task:   job.effect.Task,
		Queue:  job.effect.Queue,
		Status: "queued",
	}
	s.persistLocked()
}

// updateResult records the terminal execution status, output, error, and attempt count.
func (s *Scheduler) updateResult(taskID, status string, output any, errMsg string, attempts int) {
	s.mu.Lock()
	defer s.mu.Unlock()
	rec, visible := s.results[taskID]
	// An owner-scoped run has no public result record.
	if !visible {
		return
	}
	rec.Status = status
	rec.Output = output
	rec.Error = errMsg
	rec.Attempts = attempts
	s.results[taskID] = rec
	s.persistLocked()
}

// newTaskID returns a unique random task identifier prefixed with "task_".
func newTaskID() string {
	var buf [8]byte
	_, _ = rand.Read(buf[:])
	return "task_" + hex.EncodeToString(buf[:])
}
