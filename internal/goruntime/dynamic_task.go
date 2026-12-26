// Package goruntime binds dynamic task handles to validated Unit handlers and live sessions.
package goruntime

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"strings"

	"harnest.dev/harnest/internal/goruntime/contract"
	"harnest.dev/harnest/internal/goruntime/store"
	"harnest.dev/harnest/internal/goruntime/work"
	features "harnest.dev/harnest/internal/nativefeatures"
)

// CreateTask defines a reusable invocation for an application tool without running it.
func (w *wiredCallbacks) CreateTask(ctx context.Context, call contract.ToolCallRequest, args map[string]any) (any, error) {
	// Disallow recursive task creation from unattended executions.
	if !features.Work || !interactiveCronCall(call) {
		return nil, errors.New("task creation requires an interactive session")
	}
	r, err := w.runtime()
	// Scheduling needs the concrete host's session and work stores.
	if err != nil {
		return nil, err
	}
	sched, ok := r.Work.(*work.Scheduler)
	// A custom scheduler must explicitly support handle creation.
	if !ok {
		return nil, errors.New("task scheduler unavailable")
	}
	task, err := r.decodeTaskBinding(call, args)
	// Reject unknown handlers and invalid arguments before touching storage.
	if err != nil {
		return nil, err
	}
	task.Owner = r.workOwner(call, false)
	defer contract.LockSession(task.Owner.SessionID)()
	err = r.validateWorkOwner(ctx, &task.Owner)
	// Never recreate deleted owners from a delayed reverse call.
	if err != nil {
		return nil, err
	}
	handle, err := sched.CreateTask(task)
	// Exclude all task properties and arguments from the audit trail.
	if err == nil {
		r.Telemetry.RecordAudit(contract.AuditEvent{Operation: "task.create", Trigger: "agent", Outcome: "committed", Action: "work_task", RunID: call.InvocationID, SessionID: task.Owner.SessionID})
	}
	return handle, err
}

// RunTask starts exactly one manual invocation, independently of any schedules on the handle.
func (w *wiredCallbacks) RunTask(ctx context.Context, call contract.ToolCallRequest, id string) (any, error) {
	// A scheduled handler must not recursively consume the same worker pool.
	if !features.Work || !interactiveCronCall(call) {
		return nil, errors.New("task.run requires an interactive tool")
	}
	r, err := w.runtime()
	// A detached host cannot authenticate task ownership.
	if err != nil {
		return nil, err
	}
	sched, ok := r.Work.(*work.Scheduler)
	// Work-free builds cannot run a previously issued handle.
	if !ok {
		return nil, errors.New("task scheduler unavailable")
	}
	owner := r.workOwner(call, false)
	err = r.validateWorkOwner(ctx, &owner)
	// Resolve the current owner without holding a session lock during execution.
	if err != nil {
		return nil, err
	}
	out, err := sched.RunTask(ctx, owner, id)
	// Audit only successful execution metadata, never the task payload or result.
	if err == nil {
		r.Telemetry.RecordAudit(contract.AuditEvent{Operation: "task.run", Trigger: "agent", Outcome: "committed", Action: "work_task", RunID: call.InvocationID, SessionID: owner.SessionID})
	}
	return out, err
}

// decodeTaskBinding accepts only worker-supplied definition fields and validates the handler once up front.
func (r *Runtime) decodeTaskBinding(call contract.ToolCallRequest, args map[string]any) (work.DynamicTask, error) {
	var req struct {
		work.TaskBinding
		CallbackID string `json:"callback_id,omitempty"`
	}
	var task work.DynamicTask
	raw, err := json.Marshal(args)
	// The task payload must round-trip without any executable data.
	if err != nil {
		return task, errors.New("invalid task arguments")
	}
	decoder := json.NewDecoder(bytes.NewReader(raw))
	decoder.DisallowUnknownFields()
	// Reject forged IDs, owner fields and unsupported execution settings.
	if err := decoder.Decode(&req); err != nil {
		return task, err
	}
	task.TaskBinding = req.TaskBinding
	binding := work.CronRequest{Action: "create", Target: req.Target, Arguments: req.Arguments, CallbackID: req.CallbackID, DirectTask: true}
	// An in-process closure is tied to its worker and cannot be made durable.
	if req.CallbackID != "" {
		if req.Durable {
			return task, errors.New("a durable task needs a registered handler")
		}
		err := bindCronCallback(&binding, call, false)
		task.Callback, task.Target = binding.Callback, binding.Target
		return task, err
	}
	// Durable handles are unusable if their owning session disappears on restart.
	if req.Durable && r.volatileSessions() {
		return task, errors.New("durable tasks require persistent session storage")
	}
	spec, err := r.checkCronTarget(binding, false)
	// Only deployed task IDs are allowed here, never a tool, alias or future model turn.
	if err != nil {
		return task, err
	}
	task.Queue = r.cronTaskPolicy(spec).Queue
	return task, nil
}

// volatileSessions recognizes the built-in in-memory store and temporary SQLite sessions.
func (r *Runtime) volatileSessions() bool {
	_, memory := r.Store.(*store.MemoryStore)
	cfg := r.Document.Runtime.Storage.Sessions
	// Custom stores own their persistence contract.
	if memory || cfg == nil || cfg.Path == nil {
		return memory
	}
	path := strings.ToLower(*cfg.Path)
	return strings.Contains(path, ":memory:") || strings.Contains(path, "mode=memory")
}
