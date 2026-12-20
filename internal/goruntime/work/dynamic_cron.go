// Package work implements live dynamic cron management with max_runs and max_consecutive_failures enforcement.
package work

import (
	"encoding/json"
	"errors"
	"fmt"
	"sort"
	"strings"
	"time"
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
	Runs                int        `json:"runs"`
	ConsecutiveFailures int        `json:"consecutive_failures"`
	LastRunAt           *time.Time `json:"last_run_at,omitempty"`
	LastError           string     `json:"last_error,omitempty"`
	Status              string     `json:"status"`
}

// dynamicCronEntry holds mutable runtime state and the compiled schedule for one dynamic cron.
type dynamicCronEntry struct {
	state      DynamicCronState
	schedule   *CronSchedule
	lastMinute int64
}

// AddDynamicCron validates and registers a new dynamic cron directly on the live Scheduler.
func (s *Scheduler) AddDynamicCron(spec DynamicCronSpec) (DynamicCronState, error) {
	id, sched, err := validateDynamicCronSpec(&spec)
	if err != nil {
		return DynamicCronState{}, err
	}
	status := CronStatusActive
	if spec.Paused {
		status = CronStatusPaused
	}
	// Read live started flag before taking s.mu to match Start()'s lifecycleMu -> mu lock ordering.
	s.lifecycleMu.Lock()
	live := s.started
	s.lifecycleMu.Unlock()
	lastMinute := int64(-1)
	// Skip the partial minute already in progress when registering onto a live running scheduler.
	if live {
		lastMinute = s.cfg.Now().UTC().Unix() / 60
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	if _, exists := s.dynamicCrons[id]; exists {
		return DynamicCronState{}, fmt.Errorf("dynamic cron %q already exists", id)
	}
	entry := &dynamicCronEntry{
		state:      DynamicCronState{DynamicCronSpec: cloneDynamicCronSpec(spec), Status: status},
		schedule:   sched,
		lastMinute: lastMinute,
	}
	s.dynamicCrons[id] = entry
	s.persistLocked()
	return cloneDynamicCronState(entry.state), nil
}

// UpdateDynamicCron replaces schedule/task/policy fields of an existing dynamic cron while preserving counters.
func (s *Scheduler) UpdateDynamicCron(id string, spec DynamicCronSpec) (DynamicCronState, error) {
	spec.ID = strings.TrimSpace(id)
	key, sched, err := validateDynamicCronSpec(&spec)
	if err != nil {
		return DynamicCronState{}, err
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	entry, exists := s.dynamicCrons[key]
	if !exists {
		return DynamicCronState{}, ErrCronNotFound
	}
	entry.state.DynamicCronSpec = cloneDynamicCronSpec(spec)
	entry.schedule = sched
	// Reflect paused flag transitions without clearing exhausted/failed terminal stops.
	if entry.state.Status == CronStatusActive || entry.state.Status == CronStatusPaused {
		if spec.Paused {
			entry.state.Status = CronStatusPaused
		} else {
			entry.state.Status = CronStatusActive
		}
	}
	return cloneDynamicCronState(entry.state), nil
}

// PauseDynamicCron pauses an active dynamic cron so future ticks skip it.
func (s *Scheduler) PauseDynamicCron(id string) (DynamicCronState, error) {
	return s.setDynamicCronPaused(id, true)
}

// ResumeDynamicCron resumes a paused dynamic cron (and clears paused flag) if not exhausted or failed.
func (s *Scheduler) ResumeDynamicCron(id string) (DynamicCronState, error) {
	return s.setDynamicCronPaused(id, false)
}

// setDynamicCronPaused updates pause state safely under lock.
func (s *Scheduler) setDynamicCronPaused(id string, paused bool) (DynamicCronState, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	entry, exists := s.dynamicCrons[strings.TrimSpace(id)]
	if !exists {
		return DynamicCronState{}, ErrCronNotFound
	}
	entry.state.Paused = paused
	if paused && entry.state.Status == CronStatusActive {
		entry.state.Status = CronStatusPaused
	} else if !paused && entry.state.Status == CronStatusPaused {
		entry.state.Status = CronStatusActive
	}
	s.persistLocked()
	return cloneDynamicCronState(entry.state), nil
}

// DeleteDynamicCron removes a dynamic cron so it will no longer fire.
func (s *Scheduler) DeleteDynamicCron(id string) error {
	s.mu.Lock()
	defer s.mu.Unlock()
	key := strings.TrimSpace(id)
	if _, exists := s.dynamicCrons[key]; !exists {
		return ErrCronNotFound
	}
	delete(s.dynamicCrons, key)
	s.persistLocked()
	return nil
}

// GetDynamicCron returns a cloned snapshot of one dynamic cron by ID.
func (s *Scheduler) GetDynamicCron(id string) (DynamicCronState, bool) {
	s.mu.RLock()
	defer s.mu.RUnlock()
	entry, exists := s.dynamicCrons[strings.TrimSpace(id)]
	if !exists {
		return DynamicCronState{}, false
	}
	return cloneDynamicCronState(entry.state), true
}

// ListDynamicCrons returns all dynamic crons sorted deterministically by ID.
func (s *Scheduler) ListDynamicCrons() []DynamicCronState {
	s.mu.RLock()
	defer s.mu.RUnlock()
	out := make([]DynamicCronState, 0, len(s.dynamicCrons))
	for _, entry := range s.dynamicCrons {
		out = append(out, cloneDynamicCronState(entry.state))
	}
	sort.Slice(out, func(i, j int) bool {
		return out[i].ID < out[j].ID
	})
	return out
}

// collectDueDynamicCronsLocked advances due active dynamic crons and enforces max_runs before firing.
func (s *Scheduler) collectDueDynamicCronsLocked(utc time.Time, minuteBucket int64) []DynamicCronSpec {
	var due []DynamicCronSpec
	for _, entry := range s.dynamicCrons {
		if entry.state.Status != CronStatusActive || entry.state.Paused {
			continue
		}
		if entry.state.MaxRuns > 0 && entry.state.Runs >= entry.state.MaxRuns {
			entry.state.Status = CronStatusExhausted
			continue
		}
		if entry.lastMinute == minuteBucket || !entry.schedule.Matches(utc) {
			continue
		}
		entry.lastMinute = minuteBucket
		entry.state.Runs++
		ts := utc
		entry.state.LastRunAt = &ts
		// Mark exhausted immediately after admitting the final allowed run.
		if entry.state.MaxRuns > 0 && entry.state.Runs >= entry.state.MaxRuns {
			entry.state.Status = CronStatusExhausted
		}
		due = append(due, cloneDynamicCronSpec(entry.state.DynamicCronSpec))
	}
	return due
}

// recordDynamicCronOutcome updates consecutive failure counters and trips CronStatusFailed at the limit.
func (s *Scheduler) recordDynamicCronOutcome(id string, err error) {
	if id == "" {
		return
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	entry, exists := s.dynamicCrons[id]
	if !exists {
		return
	}
	if err == nil {
		entry.state.ConsecutiveFailures = 0
		entry.state.LastError = ""
		return
	}
	entry.state.ConsecutiveFailures++
	entry.state.LastError = err.Error()
	// Stop scheduling further runs once max consecutive failures is reached.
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
