// Package work implements live dynamic cron management with max_runs and max_consecutive_failures enforcement.
package work

import (
	"encoding/json"
	"errors"
	"fmt"
	"sort"
	"strings"
	"time"

	"harnest.dev/harnest/internal/goruntime/contract"
)

// ErrCronNotFound is returned when updating, pausing, resuming, or deleting an unknown dynamic cron ID.
var ErrCronNotFound = errors.New("dynamic cron not found")

// Dynamic cron lifecycle status values.
const (
	CronStatusActive    = "active"
	CronStatusPaused    = "paused"
	CronStatusExhausted = "exhausted"
	CronStatusFailed    = "failed"
)

// DynamicCronSpec defines a runtime-mutable UTC cron job registered on a live Scheduler.
type DynamicCronSpec struct {
	// Handles are valid only while their original worker lives.
	callback               *contract.CronCallback
	TaskID                 string         `json:"task_id,omitempty"`
	ID                     string         `json:"id"`
	Name                   string         `json:"name"`
	Schedule               string         `json:"schedule"`
	Task                   string         `json:"task,omitempty"`
	Queue                  string         `json:"queue,omitempty"`
	Input                  map[string]any `json:"input,omitempty"`
	Paused                 bool           `json:"paused,omitempty"`
	MaxRuns                int            `json:"max_runs,omitempty"`
	MaxConsecutiveFailures int            `json:"max_consecutive_failures,omitempty"`
}

// DynamicCronState reports a dynamic cron's specification alongside runtime execution counters and status.
type DynamicCronState struct {
	DynamicCronSpec
	PendingRunID        string              `json:"pending_run_id,omitempty"`
	Ephemeral           bool                `json:"ephemeral,omitempty"`
	Owner               *contract.CronOwner `json:"owner,omitempty"`
	Runs                int                 `json:"runs"`
	ConsecutiveFailures int                 `json:"consecutive_failures"`
	LastRunAt           *time.Time          `json:"last_run_at,omitempty"`
	LastError           string              `json:"last_error,omitempty"`
	Status              string              `json:"status"`
}

// dynamicCronEntry holds mutable runtime state and the compiled schedule for one dynamic cron.
type dynamicCronEntry struct {
	state      DynamicCronState
	schedule   *CronSchedule
	running    bool
	lastMinute int64
}

// AddDynamicCron registers a schedule for the existing host administration API.
func (s *Scheduler) AddDynamicCron(spec DynamicCronSpec) (DynamicCronState, error) {
	return s.addCron(spec, nil)
}

// addCron creates a schedule without admitting the partially elapsed startup minute.
func (s *Scheduler) addCron(spec DynamicCronSpec, owner *contract.CronOwner) (DynamicCronState, error) {
	id, sched, err := validateDynamicCronSpec(&spec)
	// Validate before reserving a key or changing persistent state.
	if err != nil {
		return DynamicCronState{}, err
	}
	s.lifecycleMu.Lock()
	defer s.lifecycleMu.Unlock()
	// Never confirm work after the ticker has stopped.
	if s.closed {
		return DynamicCronState{}, errors.New("scheduler is closed")
	}
	entry := &dynamicCronEntry{state: DynamicCronState{DynamicCronSpec: cloneDynamicCronSpec(spec), Owner: owner, Status: CronStatusActive}, schedule: sched, lastMinute: -1}
	entry.setPaused(spec.Paused)
	// A newly registered job starts with the next matching minute.
	if s.started {
		entry.lastMinute = s.cfg.Now().UTC().Unix() / 60
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	// A task handle and its schedules share the same storage lifetime.
	entry.state.Ephemeral = spec.localOnly(s)
	// Host-supplied IDs cannot replace existing private schedules.
	if _, exists := s.dynamicCrons[id]; exists {
		return DynamicCronState{}, fmt.Errorf("dynamic cron %q already exists", id)
	}
	// Agent retries use the same named job within this session.
	if owner != nil {
		if prior, err := s.existingCronLocked(owner, spec); prior != nil || err != nil {
			return prior.snapshot(), err
		}
	}
	return s.commitCronLocked(id, entry)
}

// localOnly prevents worker references from appearing in durable scheduler snapshots.
func (spec DynamicCronSpec) localOnly(s *Scheduler) bool {
	return spec.callback != nil || (spec.TaskID != "" && !s.dynamicTasks[spec.TaskID].Durable)
}

// snapshot returns a detached state, including for a deleted or absent job.
func (entry *dynamicCronEntry) snapshot() DynamicCronState {
	// Deleted jobs have no spec to return.
	if entry == nil {
		return DynamicCronState{}
	}
	return cloneDynamicCronState(entry.state)
}

// commitCronLocked rolls back the in-memory mutation if the configured durable write fails.
func (s *Scheduler) commitCronLocked(id string, next *dynamicCronEntry) (DynamicCronState, error) {
	old := s.dynamicCrons[id]
	s.setCronLocked(id, next)
	// A live callback exists solely in memory and must not depend on the snapshot store.
	if next != nil && next.state.Ephemeral {
		return next.snapshot(), nil
	}
	// Persist before acknowledging an edit to callers.
	if err := s.persistLocked(); err != nil {
		s.setCronLocked(id, old)
		return DynamicCronState{}, fmt.Errorf("save dynamic schedule: %w", err)
	}
	return next.snapshot(), nil
}

// setCronLocked applies one insertion, replacement or removal under the scheduler lock.
func (s *Scheduler) setCronLocked(id string, entry *dynamicCronEntry) {
	// Nil denotes deletion, including rollback of a failed creation.
	if entry == nil {
		delete(s.dynamicCrons, id)
		return
	}
	s.dynamicCrons[id] = entry
}

// matchesOwner keeps the unscoped host API separate from each private session and control mode.
func (entry *dynamicCronEntry) matchesOwner(owner *contract.CronOwner) bool {
	// Never allow absent jobs or mixed host/user access.
	if entry == nil || entry.state.Owner == nil || owner == nil {
		return entry != nil && entry.state.Owner == owner
	}
	a, b := *entry.state.Owner, *owner
	// Normalize persisted timestamps so monotonic clock readings cannot affect ownership.
	a.CreatedAt, b.CreatedAt = a.CreatedAt.UTC(), b.CreatedAt.UTC()
	return a == b
}

// editCron authorizes and commits under one lock so concurrent deletion cannot redirect an edit.
func (s *Scheduler) editCron(id string, owner *contract.CronOwner, edit func(*DynamicCronSpec) error) (DynamicCronState, error) {
	id = strings.TrimSpace(id)
	s.mu.Lock()
	defer s.mu.Unlock()
	current := s.dynamicCrons[id]
	// An unowned ID must be indistinguishable from an unknown one.
	if !current.matchesOwner(owner) {
		return DynamicCronState{}, ErrCronNotFound
	}
	// A nil edit requests removal rather than a state transition.
	if edit == nil {
		return s.commitCronLocked(id, nil)
	}
	next := *current
	spec := cloneDynamicCronSpec(current.state.DynamicCronSpec)
	// Edits work on a private copy to keep rejected changes out of the live state.
	if err := edit(&spec); err != nil {
		return DynamicCronState{}, err
	}
	spec.ID = id
	_, schedule, err := validateDynamicCronSpec(&spec)
	// Never replace a good schedule with an invalid expression.
	if err != nil {
		return DynamicCronState{}, err
	}
	next.state.DynamicCronSpec = cloneDynamicCronSpec(spec)
	next.schedule = schedule
	next.setPaused(spec.Paused)
	return s.commitCronLocked(id, &next)
}

// setPaused preserves terminal states when a caller adjusts a schedule.
func (entry *dynamicCronEntry) setPaused(paused bool) {
	entry.state.Paused = paused
	// Explicit pause and resume only affect live schedules.
	if paused && entry.state.Status == CronStatusActive {
		entry.state.Status = CronStatusPaused
	} else if !paused && entry.state.Status == CronStatusPaused {
		entry.state.Status = CronStatusActive
	}
}

// UpdateDynamicCron replaces an administrator's schedule and preserves execution counters.
func (s *Scheduler) UpdateDynamicCron(id string, spec DynamicCronSpec) (DynamicCronState, error) {
	return s.editCron(id, nil, func(next *DynamicCronSpec) error { *next = spec; return nil })
}

// PauseDynamicCron stops future ticks for a host schedule.
func (s *Scheduler) PauseDynamicCron(id string) (DynamicCronState, error) {
	return s.editCron(id, nil, func(next *DynamicCronSpec) error { next.Paused = true; return nil })
}

// ResumeDynamicCron resumes a paused host schedule.
func (s *Scheduler) ResumeDynamicCron(id string) (DynamicCronState, error) {
	return s.editCron(id, nil, func(next *DynamicCronSpec) error { next.Paused = false; return nil })
}

// DeleteDynamicCron removes a host schedule.
func (s *Scheduler) DeleteDynamicCron(id string) error {
	_, err := s.editCron(id, nil, nil)
	return err
}

// GetDynamicCron returns a detached snapshot of one host schedule.
func (s *Scheduler) GetDynamicCron(id string) (DynamicCronState, bool) {
	return s.getCron(id, nil)
}

// getCron reads a schedule only within its original scope.
func (s *Scheduler) getCron(id string, owner *contract.CronOwner) (DynamicCronState, bool) {
	s.mu.RLock()
	defer s.mu.RUnlock()
	entry := s.dynamicCrons[strings.TrimSpace(id)]
	// Conceal existence from other owners.
	if !entry.matchesOwner(owner) {
		return DynamicCronState{}, false
	}
	return entry.snapshot(), true
}

// ListDynamicCrons lists only host schedules for administrative routes.
func (s *Scheduler) ListDynamicCrons() []DynamicCronState {
	return s.listCrons(nil)
}

// listCrons returns deterministic snapshots without leaking schedules from other conversations.
func (s *Scheduler) listCrons(owner *contract.CronOwner) []DynamicCronState {
	s.mu.RLock()
	defer s.mu.RUnlock()
	out := []DynamicCronState{}
	for _, entry := range s.dynamicCrons {
		// Filter before cloning any potentially sensitive arguments.
		if entry.matchesOwner(owner) {
			out = append(out, entry.snapshot())
		}
	}
	sort.Slice(out, func(i, j int) bool { return out[i].ID < out[j].ID })
	return out
}

// exhausted tests the cumulative run limit, where zero means unlimited.
func (entry *dynamicCronEntry) exhausted() bool {
	return entry.state.MaxRuns > 0 && entry.state.Runs >= entry.state.MaxRuns
}

// collectDueDynamicCronsLocked advances due active dynamic crons and enforces max_runs before firing.
func (s *Scheduler) collectDueDynamicCronsLocked(utc time.Time, minuteBucket int64) []DynamicCronState {
	var due []DynamicCronState
	for _, entry := range s.dynamicCrons {
		// A restored, unfinished tick retains its original ID even after the final run was admitted.
		if entry.running || entry.state.Paused {
			continue
		}
		if entry.state.PendingRunID != "" {
			entry.running = true
			due = append(due, entry.snapshot())
			continue
		}
		previous := *entry
		// A normal occurrence needs both a match and an available run slot.
		if !entry.admit(utc, minuteBucket) {
			continue
		}
		// Persist an execution ID before dispatching a durable bound task.
		if entry.state.PendingRunID != "" {
			// A failed claim must leave the occurrence eligible for the next poll.
			if err := s.persistLocked(); err != nil {
				*entry = previous
				continue
			}
		}
		due = append(due, entry.snapshot())
	}
	return due
}

// admit reserves one matching minute and one run slot for a fresh occurrence.
func (entry *dynamicCronEntry) admit(utc time.Time, minuteBucket int64) bool {
	// A paused or terminal schedule may not acquire another occurrence.
	if entry.state.Status != CronStatusActive {
		return false
	}
	// A limit lowered after creation applies before admitting any further work.
	if entry.exhausted() {
		entry.state.Status = CronStatusExhausted
		return false
	}
	// Only the first poll in a matching minute may enqueue work.
	if entry.lastMinute == minuteBucket || !entry.schedule.Matches(utc) {
		return false
	}
	entry.lastMinute = minuteBucket
	entry.running = entry.state.callback != nil || entry.state.TaskID != ""
	entry.state.Runs++
	entry.state.LastRunAt = &utc
	// Serialize bound task occurrences and retain a stable invocation ID through recovery.
	if entry.state.TaskID != "" && !entry.state.Ephemeral {
		entry.state.PendingRunID = "cron_" + newTaskID()
	}
	// Close admission immediately on the last permitted run.
	if entry.exhausted() {
		entry.state.Status = CronStatusExhausted
	}
	return true
}

// retryPending reopens a durable occurrence that never entered the worker queue.
func (s *Scheduler) retryPending(id string) {
	s.mu.Lock()
	defer s.mu.Unlock()
	// Deleted schedules cannot be resurrected by a late enqueue failure.
	if entry := s.dynamicCrons[id]; entry != nil {
		entry.running = false
	}
}

// recordDynamicCronOutcome updates consecutive failure counters and trips CronStatusFailed at the limit.
func (s *Scheduler) recordDynamicCronOutcome(id string, err error) {
	if id == "" {
		return
	}
	s.mu.Lock()
	entry, exists := s.dynamicCrons[id]
	// A session may have been deleted while its job was running.
	if !exists {
		s.mu.Unlock()
		return
	}
	gone := errors.Is(err, ErrCronOwnerGone)
	entry.recordOutcome(err)
	// Terminal callbacks have no persistent payload or resumable state.
	release := entry.state.callback != nil && (gone || entry.state.Status != CronStatusActive)
	if gone || release {
		delete(s.dynamicCrons, id)
	}
	// Only named schedules belong to the durable work snapshot.
	if !entry.state.Ephemeral {
		s.persistLocked()
	}
	s.mu.Unlock()
	// Drop captured values outside the lock, once the last invocation has completed.
	if release {
		releaseCronCallbacks(map[string]*dynamicCronEntry{id: entry}, nil)
	}
}

// recordOutcome advances failure counters and opens the next callback slot under the scheduler lock.
func (entry *dynamicCronEntry) recordOutcome(err error) {
	entry.running = false
	entry.state.PendingRunID = ""
	// A successful run resets the failure streak.
	if err == nil {
		entry.state.ConsecutiveFailures = 0
		entry.state.LastError = ""
		return
	}
	entry.state.ConsecutiveFailures++
	entry.state.LastError = err.Error()
	// The configured limit stops further attempts even if the run budget has room.
	if entry.state.MaxConsecutiveFailures > 0 && entry.state.ConsecutiveFailures >= entry.state.MaxConsecutiveFailures {
		entry.state.Status = CronStatusFailed
	}
}

// validateDynamicCronSpec normalizes defaults and parses the cron expression.
func validateDynamicCronSpec(spec *DynamicCronSpec) (string, *CronSchedule, error) {
	id := strings.TrimSpace(spec.ID)
	if id == "" {
		id = newTaskID()
	}
	spec.ID = id
	if strings.TrimSpace(spec.Name) == "" {
		spec.Name = id
	}
	if spec.MaxRuns < 0 || spec.MaxConsecutiveFailures < 0 {
		return "", nil, fmt.Errorf("cron limits must be non-negative")
	}
	sched, err := ParseCron(spec.Schedule)
	if err != nil {
		return "", nil, fmt.Errorf("dynamic cron %q: %w", id, err)
	}
	return id, sched, nil
}

// cloneDynamicCronSpec deep-copies spec.Input.
func cloneDynamicCronSpec(spec DynamicCronSpec) DynamicCronSpec {
	spec.Input = cloneWorkMap(spec.Input)
	return spec
}

// cloneDynamicCronState deep-copies state including Input and LastRunAt pointer.
func cloneDynamicCronState(st DynamicCronState) DynamicCronState {
	st.DynamicCronSpec = cloneDynamicCronSpec(st.DynamicCronSpec)
	// Detached snapshots cannot mutate the original owner.
	if st.Owner != nil {
		owner := *st.Owner
		st.Owner = &owner
	}
	if st.LastRunAt != nil {
		ts := *st.LastRunAt
		st.LastRunAt = &ts
	}
	return st
}

// cloneWorkMap deep-copies a JSON-serializable input map.
func cloneWorkMap(in map[string]any) map[string]any {
	if in == nil {
		return map[string]any{}
	}
	raw, err := json.Marshal(in)
	if err != nil {
		return map[string]any{}
	}
	var out map[string]any
	if err := json.Unmarshal(raw, &out); err != nil || out == nil {
		return map[string]any{}
	}
	return out
}
