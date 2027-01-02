// Package work owns reusable session-scoped tasks and the durable executions of their schedules.
package work

import (
	"errors"
	"fmt"
	"reflect"
	"strings"

	"harnest.dev/harnest/internal/goruntime/contract"
)

// TaskBinding defines a unit invocation independently of its eventual schedule.
type TaskBinding struct {
	Name           string         `json:"name"`
	Target         string         `json:"target"`
	Arguments      map[string]any `json:"arguments,omitempty"`
	Durable        bool           `json:"durable,omitempty"`
	MaxRetries     *int           `json:"max_retries,omitempty"`
	IdempotencyKey string         `json:"idempotency_key,omitempty"`
}

// DynamicTask binds a validated handler to one session lifetime. Only the host assigns the ID.
type DynamicTask struct {
	TaskBinding
	ID       string                 `json:"task_id"`
	Owner    contract.CronOwner     `json:"owner"`
	Queue    string                 `json:"queue,omitempty"`
	Pending  []string               `json:"pending,omitempty"`
	Callback *contract.CronCallback `json:"-"`
}

// TaskHandle is the only part of a dynamic task returned to a worker.
type TaskHandle struct {
	ID      string `json:"task_id"`
	Name    string `json:"name"`
	Durable bool   `json:"durable"`
}

// handle omits private inputs, idempotency keys and worker references.
func (task DynamicTask) handle() TaskHandle {
	return TaskHandle{ID: task.ID, Name: task.Name, Durable: task.Durable}
}

// validateTask checks storage prerequisites before accepting an invocation for later use.
func (s *Scheduler) validateTask(task DynamicTask) error {
	// Only an application tool with a live owner may define work.
	if task.Owner.Managed || task.Owner.SessionID == "" || task.Owner.AgentID == "" {
		return ErrCronOwnerGone
	}
	// Avoid anonymous definitions that cannot be distinguished on a retry.
	if task.Name == "" || len(task.Name) > 128 || task.Target == "" {
		return errors.New("task.create requires a name (1-128 bytes) and a target")
	}
	return s.validateTaskPolicy(task)
}

// validateTaskPolicy checks the retry budget and the storage contract.
func (s *Scheduler) validateTaskPolicy(task DynamicTask) error {
	// Apply the same bounds as declared task policies.
	if n := task.MaxRetries; n != nil && (*n < 0 || *n > 100) {
		return errors.New("max_retries must be between 0 and 100")
	}
	// A live callback cannot be reconstructed from the snapshot after a restart.
	if task.Durable && (s.cfg.Store == nil || task.Callback != nil) {
		return errors.New("durable tasks require persistent work storage and a registered task")
	}
	return nil
}

// CreateTask commits an immutable task without enqueueing its handler.
func (s *Scheduler) CreateTask(task DynamicTask) (TaskHandle, error) {
	task.Name = strings.TrimSpace(task.Name)
	// Reject invalid bindings before allocating an identifier.
	if err := s.validateTask(task); err != nil {
		return TaskHandle{}, err
	}
	task.Arguments = cloneWorkMap(task.Arguments)
	task.Owner.CreatedAt = task.Owner.CreatedAt.UTC()
	s.lifecycleMu.Lock()
	defer s.lifecycleMu.Unlock()
	// New handles would be unusable after shutdown.
	if s.closed {
		return TaskHandle{}, errors.New("scheduler is closed")
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	// A retried tool invocation may reuse a committed definition.
	if handle, err := s.existingTaskLocked(task); err != nil || handle.ID != "" {
		return handle, err
	}
	task.ID = newTaskID()
	s.dynamicTasks[task.ID] = task
	// A durable creation is acknowledged only after the snapshot commits.
	if task.Durable {
		// Roll back on failure so a retry cannot retrieve an unsaved handle.
		if err := s.persistLocked(); err != nil {
			delete(s.dynamicTasks, task.ID)
			return TaskHandle{}, fmt.Errorf("save dynamic task: %w", err)
		}
	}
	return task.handle(), nil
}

// existingTaskLocked enforces creation idempotency within a single owner.
func (s *Scheduler) existingTaskLocked(task DynamicTask) (TaskHandle, error) {
	// Without a key every creation is distinct.
	if task.IdempotencyKey == "" {
		return TaskHandle{}, nil
	}
	for _, old := range s.dynamicTasks {
		// Do not expose another session's matching key or task ID.
		if old.Owner != task.Owner || old.IdempotencyKey != task.IdempotencyKey {
			continue
		}
		// A retry can never replace the original execution target or its arguments.
		if !reflect.DeepEqual(old.TaskBinding, task.TaskBinding) || old.Callback != nil {
			return TaskHandle{}, errors.New("idempotency key already used for a different task")
		}
		return old.handle(), nil
	}
	return TaskHandle{}, nil
}

// detachTasksLocked takes a session's bindings out of service, or just local tasks during shutdown.
func (s *Scheduler) detachTasksLocked(rec *contract.SessionRecord) (map[string]DynamicTask, bool) {
	removed := make(map[string]DynamicTask)
	persist := false
	for id, task := range s.dynamicTasks {
		// Shutdown keeps durable records. Session deletion also erases durable task inputs.
		if (rec == nil && task.Durable) || (rec != nil && !task.Owner.Matches(rec)) {
			continue
		}
		removed[id] = task
		delete(s.dynamicTasks, id)
		persist = persist || task.Durable
	}
	return removed, persist
}

// resolveTask returns the original binding only within the same session lifetime.
func (s *Scheduler) resolveTask(owner *contract.CronOwner, id string) (DynamicTask, error) {
	s.mu.RLock()
	defer s.mu.RUnlock()
	task, ok := s.dynamicTasks[id]
	// Never distinguish a missing ID from another owner's handle.
	if !ok || owner == nil || owner.Managed || task.Owner != *owner {
		return DynamicTask{}, errors.New("dynamic task unavailable")
	}
	return task, nil
}

// taskSnapshotLocked excludes all worker-local data and detaches persisted arguments.
func (s *Scheduler) taskSnapshotLocked() []DynamicTask {
	var saved []DynamicTask
	for _, task := range s.dynamicTasks {
		// Memory-only definitions and their associated schedules expire together.
		if task.Durable {
			task.Arguments = cloneWorkMap(task.Arguments)
			task.Pending = append([]string(nil), task.Pending...)
			saved = append(saved, task)
		}
	}
	return saved
}
