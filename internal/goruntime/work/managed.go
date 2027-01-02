// Package work applies owner-scoped schedule mutations from tools and the Loop agent.
package work

import (
	"context"
	"errors"
	"fmt"
	"maps"
	"reflect"
	"strings"
	"time"

	"harnest.dev/harnest/internal/goruntime/contract"
)

// ErrCronOwnerGone retires a schedule if its session or deployment target is gone.
var ErrCronOwnerGone = errors.New("schedule owner or target no longer exists")

// CronRequest contains only schedule fields a caller may supply. Scope and queues come from the host.
type CronRequest struct {
	TaskID     string                 `json:"task_id,omitempty"`
	CallbackID string                 `json:"callback_id,omitempty"`
	Callback   *contract.CronCallback `json:"-"`
	// Only the host may identify a direct task rather than a separately granted alias.
	DirectTask             bool           `json:"-"`
	Action                 string         `json:"action"`
	ID                     string         `json:"id"`
	Name                   string         `json:"name"`
	Target                 string         `json:"target"`
	Schedule               string         `json:"schedule"`
	Arguments              map[string]any `json:"arguments"`
	Prompt                 string         `json:"prompt"`
	MaxRuns                *int           `json:"max_runs"`
	MaxConsecutiveFailures *int           `json:"max_consecutive_failures"`
}

// ValidateTaskReference rejects model-supplied handles and attempts to replace bound arguments.
func (req CronRequest) ValidateTaskReference(managed bool) error {
	// A task handle is an exclusive, application-only creation target.
	if managed || req.Action != "create" || req.Target != "" || req.CallbackID != "" || req.Arguments != nil || req.Prompt != "" {
		return errors.New("task_id requires a private creation without another target or arguments")
	}
	return nil
}

// HasPayload identifies immutable fields that are only valid on initial creation.
func (req CronRequest) HasPayload() bool {
	return req.Name != "" || req.Target != "" || req.Prompt != "" || req.Arguments != nil || req.TaskID != ""
}

// existingCronLocked makes creation idempotent for identical named jobs and rejects silent replacements.
func (s *Scheduler) existingCronLocked(owner *contract.CronOwner, spec DynamicCronSpec) (*dynamicCronEntry, error) {
	for _, entry := range s.dynamicCrons {
		// Names are local to a conversation, not a global scheduling namespace.
		if !entry.matchesOwner(owner) || entry.state.Name != spec.Name {
			continue
		}
		spec.ID = entry.state.ID
		spec.Paused = entry.state.Paused
		spec.Input = cloneWorkMap(spec.Input)
		// A retry must not reset counters or revive a stopped job.
		if reflect.DeepEqual(entry.state.DynamicCronSpec, spec) {
			return entry, nil
		}
		return nil, errors.New("schedule name already exists with different settings")
	}
	return nil, nil
}

// DeleteSessionCrons removes every private payload for a deleted conversation, including paused jobs.
func (s *Scheduler) DeleteSessionCrons(rec *contract.SessionRecord) error {
	// Never use a missing session as a request to discard every local task.
	if rec == nil {
		return nil
	}
	removed := make(map[string]*dynamicCronEntry)
	var tasks map[string]DynamicTask
	// Release only committed removals and never call a worker under the scheduler mutex.
	defer func() { releaseCronCallbacks(removed, tasks) }()
	s.mu.Lock()
	defer s.mu.Unlock()
	tasks, needsSave := s.detachTasksLocked(rec)
	for id, entry := range s.dynamicCrons {
		// Host schedules and sessions with a reused ID must remain untouched.
		if entry.state.Owner != nil && entry.state.Owner.Matches(rec) {
			removed[id] = entry
			needsSave = needsSave || !entry.state.Ephemeral
			delete(s.dynamicCrons, id)
		}
	}
	// Deleting only worker-local jobs leaves the snapshot unchanged.
	if !needsSave {
		return nil
	}
	// Restore every job when a durable cleanup needs to be retried.
	if err := s.persistLocked(); err != nil {
		maps.Copy(s.dynamicCrons, removed)
		maps.Copy(s.dynamicTasks, tasks)
		removed, tasks = nil, nil
		return err
	}
	return nil
}

// releaseCronCallbacks bounds cleanup to a single deadline when a worker is unavailable.
func releaseCronCallbacks(entries map[string]*dynamicCronEntry, tasks map[string]DynamicTask) {
	ctx, cancel := context.WithTimeout(context.Background(), 3*time.Second)
	defer cancel()
	for _, entry := range entries {
		releaseCallback(ctx, entry.state.ID, entry.state.Owner, entry.state.callback)
	}
	for _, task := range tasks {
		releaseCallback(ctx, task.ID, &task.Owner, task.Callback)
	}
}

// releaseCallback reclaims one live handle only when its owning definition has been retired.
func releaseCallback(ctx context.Context, id string, owner *contract.CronOwner, ref *contract.CronCallback) {
	// Named tasks and already-disconnected workers need no callback.
	if ref == nil || owner == nil || ctx.Err() != nil {
		return
	}
	_, _ = ref.Worker(ctx, contract.ToolCallRequest{Name: contract.CronCallbackUnit, InvocationID: "cron_task_release", CallID: id, SessionID: owner.WorkerSession(), Principal: contract.Principal{UserID: owner.UserID}, Input: map[string]any{"callback_id": ref.ID, "release": true}})
}

// ManageCron uses the same scheduler, counters, and durable snapshot as host-managed jobs.
func (s *Scheduler) ManageCron(owner contract.CronOwner, req CronRequest, queue string) (any, error) {
	// Never create unscoped jobs via the private API.
	if owner.SessionID == "" || owner.AgentID == "" {
		return nil, ErrCronOwnerGone
	}
	// Separate reads from mutations so listing cannot publish job arguments or raw handler errors.
	switch req.Action {
	case "list":
		jobs := s.listCrons(&owner)
		for i := range jobs {
			jobs[i] = publicCron(jobs[i])
		}
		return jobs, nil
	case "get":
		job, ok := s.getCron(req.ID, &owner)
		// Foreign and absent IDs have identical errors.
		if !ok {
			return nil, ErrCronNotFound
		}
		return publicCron(job), nil
	case "create":
		return s.createOwnedCron(&owner, req, queue)
	case "delete", "cancel":
		_, err := s.editCron(req.ID, &owner, nil)
		// Only acknowledge a committed removal.
		if err != nil {
			return nil, err
		}
		return map[string]any{"id": req.ID, "status": "deleted"}, nil
	default:
		state, err := s.editCron(req.ID, &owner, req.edit)
		return publicCron(state), err
	}
}

// publicCron projects metadata only. Prompts, task inputs and worker errors stay private.
func publicCron(state DynamicCronState) DynamicCronState {
	// The private dispatcher name is not a task that another tool can schedule.
	if state.callback != nil || state.TaskID != "" && state.Task == contract.CronCallbackUnit {
		state.Ephemeral = true
		state.Task = ""
		state.callback = nil
	}
	state.PendingRunID = ""
	state.Owner = nil
	state.Input = nil
	state.LastError = ""
	return state
}

// createOwnedCron derives opaque IDs and queues on the host and uses a stable name for retries.
func (s *Scheduler) createOwnedCron(owner *contract.CronOwner, req CronRequest, queue string) (DynamicCronState, error) {
	spec := DynamicCronSpec{Name: strings.TrimSpace(req.Name), Task: req.Target, Queue: queue, callback: req.Callback}
	// Bind only the immutable ID. Each tick resolves the original arguments from the task.
	if req.TaskID != "" {
		task, err := s.resolveTask(owner, req.TaskID)
		// Refuse missing, expired or foreign handles before reserving a schedule.
		if err != nil {
			return DynamicCronState{}, err
		}
		spec.TaskID, spec.Task, spec.Queue = task.ID, task.Target, task.Queue
	}
	// Agent-selected names cannot overwrite a host job or address another session.
	if spec.Name == "" || len(spec.Name) > 128 || spec.Task == "" || req.ID != "" {
		return DynamicCronState{}, fmt.Errorf("create requires a name (1-128 bytes), target and schedule, without an id")
	}
	// Preserve prompt text as input for the approved agent-turn target only.
	if req.Prompt != "" {
		spec.Input = map[string]any{"prompt": req.Prompt}
	} else {
		// Normalize omitted arguments to the same JSON object used by validation.
		spec.Input = map[string]any{"arguments": cloneWorkMap(req.Arguments)}
	}
	// Pin the executor kind across reloads so an alias cannot silently become a task.
	if req.DirectTask {
		spec.Input["direct_task"] = true
	}
	req.applyTiming(&spec)
	state, err := s.addCron(spec, owner)
	return publicCron(state), err
}

// edit changes timing or lifecycle only, preserving the job's original approved target and payload.
func (req CronRequest) edit(spec *DynamicCronSpec) error {
	// Restrict updates so a job cannot be repurposed without an explicit new creation.
	switch req.Action {
	case "pause":
		spec.Paused = true
	case "resume":
		spec.Paused = false
	case "update":
		// Reject empty patches instead of reporting a misleading success.
		if req.Schedule == "" && req.MaxRuns == nil && req.MaxConsecutiveFailures == nil {
			return errors.New("update requires a schedule or limit")
		}
		req.applyTiming(spec)
	default:
		return errors.New("unknown cron action")
	}
	return nil
}

// applyTiming preserves omitted limits on updates, including explicit zero for unlimited runs.
func (req CronRequest) applyTiming(spec *DynamicCronSpec) {
	// An omitted expression leaves the current schedule intact.
	if req.Schedule != "" {
		spec.Schedule = req.Schedule
	}
	// Pointers distinguish an explicit zero from an omitted limit.
	if req.MaxRuns != nil {
		spec.MaxRuns = *req.MaxRuns
	}
	// Failure limits are independent of total runs.
	if req.MaxConsecutiveFailures != nil {
		spec.MaxConsecutiveFailures = *req.MaxConsecutiveFailures
	}
}
