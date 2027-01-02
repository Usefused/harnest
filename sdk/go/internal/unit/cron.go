// Package unit schedules registered task references and worker-local functions through cron.create.
package unit

import (
	"context"
	"crypto/rand"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"reflect"
	"strings"
)

const cronCallbackUnit = "__harnest_cron_callback__"

// TaskRequest binds private arguments and optional retry settings to a reusable task.
type TaskRequest struct {
	Name           string         `json:"name"`
	Target         any            `json:"target,omitempty"`
	Arguments      map[string]any `json:"arguments,omitempty"`
	Durable        bool           `json:"durable,omitempty"`
	MaxRetries     *int           `json:"max_retries,omitempty"`
	IdempotencyKey string         `json:"idempotency_key,omitempty"`
}

// TaskHandle carries only metadata, never the target's private arguments.
type TaskHandle struct {
	ID      string `json:"task_id"`
	Name    string `json:"name"`
	Durable bool   `json:"durable"`
}

// Run executes the bound task once and returns its output to the current tool.
func (t TaskHandle) Run(ctx *Ctx) (any, error) {
	var reply struct {
		Output any `json:"output"`
	}
	// Handles are scoped to a worker invocation and checked again by the host.
	if ctx == nil || t.ID == "" {
		return nil, errors.New("task.run requires a live context and a task handle")
	}
	err := ctx.call("task.run", map[string]any{"task_id": t.ID}, &reply)
	return reply.Output, err
}

// Run invokes a declared local task with its existing handler and typed decoding.
func (d *Definition) Run(ctx *Ctx, input any) (any, error) {
	// Never allow direct task execution to turn an ordinary tool into a background task.
	if d == nil || d.kind != KindTask || d.handler == nil || ctx == nil {
		return nil, errors.New("task.run requires a valid task and context")
	}
	raw, err := json.Marshal(input)
	// Use the usual Unit decoding path to avoid bypassing typed inputs.
	if err != nil {
		return nil, err
	}
	return d.handler(ctx, raw)
}

// TaskCreate defines a task for later use by CronCreate without invoking it.
func (c *Ctx) TaskCreate(ctx context.Context, req TaskRequest) (TaskHandle, error) {
	name, key, err := c.bindTaskTarget(req.Target)
	// Reject invalid targets before sending a reverse operation.
	if err != nil {
		return TaskHandle{}, err
	}
	req.Target = name
	payload := struct {
		TaskRequest
		CallbackID string `json:"callback_id,omitempty"`
	}{req, key}
	var handle TaskHandle
	err = c.registerWork(ctx, "task.create", payload, key, &handle)
	return handle, err
}

// CronRequest takes a task handle, task ID, registered task definition or inline function in Target.
// Only named jobs can survive a restart. Use Task(fn) for typed inline arguments.
type CronRequest struct {
	Name                   string         `json:"name"`
	Target                 any            `json:"target,omitempty"`
	Schedule               string         `json:"schedule"`
	Arguments              map[string]any `json:"arguments,omitempty"`
	Prompt                 string         `json:"prompt,omitempty"`
	MaxRuns                int            `json:"max_runs,omitempty"`
	MaxConsecutiveFailures int            `json:"max_consecutive_failures,omitempty"`
}

// CronCreate schedules a task and returns its session-scoped ID. Function values stay in this worker.
func (c *Ctx) CronCreate(ctx context.Context, req CronRequest) (string, error) {
	var reply struct {
		ID string `json:"id"`
	}
	// Pass reusable task handles by ID so the host remains the only source of their inputs.
	if handle, ok := req.Target.(TaskHandle); ok {
		req.Target = nil
		payload := struct {
			CronRequest
			TaskID string `json:"task_id"`
		}{req, handle.ID}
		err := c.callWithContext(ctx, "cron.create", payload, &reply)
		return reply.ID, err
	}
	name, key, err := c.bindTaskTarget(req.Target)
	// Reject invalid targets before sending a reverse operation.
	if err != nil {
		return "", err
	}
	req.Target = name
	payload := struct {
		CronRequest
		CallbackID string `json:"callback_id,omitempty"`
	}{req, key}
	err = c.registerWork(ctx, "cron.create", payload, key, &reply)
	return reply.ID, err
}

// bindTaskTarget converts a local function into its private worker handle.
func (c *Ctx) bindTaskTarget(target any) (string, string, error) {
	name, fn, err := c.cronTarget(target)
	// Named handlers and validation failures never allocate worker state.
	if fn == nil || err != nil {
		return name, "", err
	}
	key, err := c.retainCronCallback(fn)
	return "", key, err
}

// registerWork drops worker-local captures when a reverse registration fails.
func (c *Ctx) registerWork(ctx context.Context, op string, payload any, key string, out any) error {
	err := c.callWithContext(ctx, op, payload, out)
	// Only successful registrations own the callback after this call.
	if err != nil && key != "" {
		c.dispatcher.cronCallbacks.Delete(key)
	}
	return err
}

// cronTarget resolves registered tasks without serializing code or other unit kinds.
func (c *Ctx) cronTarget(target any) (string, *Definition, error) {
	// Native Go TaskDef and standalone Unit definitions share the same task handlers.
	switch t := target.(type) {
	case string:
		return t, nil, nil
	case interface{ CronTask() (string, *Definition) }:
		name, fn := t.CronTask()
		// A named reference can point to a task implemented in another language.
		if name != "" {
			return name, nil, nil
		}
		return c.resolveTask(fn)
	case *Definition:
		return c.resolveTask(t)
	default:
		fn := inlineCronTask(target)
		// Validate supported function shapes before allocating an opaque handle.
		if fn == nil || len(fn.problems) > 0 {
			return "", nil, fmt.Errorf("unsupported cron target %T: use a task ID, task definition or callback", target)
		}
		return "", fn, nil
	}
}

// resolveTask prefers the registered name over a worker-local handler for the same definition.
func (c *Ctx) resolveTask(fn *Definition) (string, *Definition, error) {
	// Only validated task declarations may be used here.
	if fn == nil || fn.kind != KindTask || fn.handler == nil || len(fn.problems) > 0 {
		return "", nil, errors.New("cron target must be a valid task")
	}
	if c.dispatcher != nil {
		for name, reg := range c.dispatcher.units {
			// Match identity so unrelated functions with the same code never collide.
			if reg.definition == fn {
				return name, nil, nil
			}
		}
	}
	return "", fn, nil
}

// inlineCronTask adapts simple closures without declaring an additional schema in the IR.
func inlineCronTask(target any) *Definition {
	value := reflect.ValueOf(target)
	// Avoid retaining a typed nil or an arbitrary non-function value.
	if value.Kind() != reflect.Func || value.IsNil() {
		return nil
	}
	fn := cronFunction(target)
	// Unsupported typed inputs can use the standard Task(fn) adapter.
	if fn == nil {
		return nil
	}
	return &Definition{kind: KindTask, handler: func(ctx *Ctx, raw json.RawMessage) (any, error) {
		var input map[string]any
		// Decode the stored arguments afresh for each tick.
		if err := json.Unmarshal(raw, &input); err != nil {
			return nil, err
		}
		return fn(ctx, input)
	}}
}

// cronFunction preserves results for explicit runs while adapting simple callbacks.
func cronFunction(target any) func(*Ctx, map[string]any) (any, error) {
	// Adapt supported signatures without executing arbitrary methods through reflection.
	switch f := target.(type) {
	case func(*Ctx, map[string]any) (any, error):
		return f
	case func(*Ctx, map[string]any) error:
		return func(c *Ctx, m map[string]any) (any, error) { return nil, f(c, m) }
	case func(*Ctx, map[string]any):
		return func(c *Ctx, m map[string]any) (any, error) { f(c, m); return nil, nil }
	case func(*Ctx) (any, error):
		return func(c *Ctx, _ map[string]any) (any, error) { return f(c) }
	case func(*Ctx) error:
		return func(c *Ctx, _ map[string]any) (any, error) { return nil, f(c) }
	case func(*Ctx):
		return func(c *Ctx, _ map[string]any) (any, error) { f(c); return nil, nil }
	case func() error:
		return func(*Ctx, map[string]any) (any, error) { return nil, f() }
	case func():
		return func(*Ctx, map[string]any) (any, error) { f(); return nil, nil }
	default:
		return nil
	}
}

type cronCallback struct {
	session, user string
	task          *Definition
}

// retainCronCallback scopes a closure to its originating worker, session and principal.
func (c *Ctx) retainCronCallback(fn *Definition) (string, error) {
	// Creating a live handle requires a persistent dispatcher.
	if c.dispatcher == nil {
		return "", errors.New("cron callback requires a Unit dispatcher")
	}
	var key [16]byte
	// Never reuse an ID after worker replacement.
	if _, err := rand.Read(key[:]); err != nil {
		return "", err
	}
	id := hex.EncodeToString(key[:])
	c.dispatcher.cronCallbacks.Store(id, cronCallback{c.sessionID, c.principal, fn})
	return id, nil
}

// invokeCronCallback executes with a fresh context and returns output only for explicit runs.
func (d *dispatcher) invokeCronCallback(ctx *Ctx, raw json.RawMessage) (any, error) {
	var req struct {
		ID           string          `json:"callback_id"`
		Arguments    json.RawMessage `json:"arguments"`
		ReturnOutput bool            `json:"return_output"`
		Release      bool            `json:"release"`
	}
	// A guessed unit name must not reach a callback from an ordinary invocation.
	if !strings.HasPrefix(ctx.invocationID, "cron_task_") || json.Unmarshal(raw, &req) != nil {
		return false, nil
	}
	value, ok := d.cronCallbacks.Load(req.ID)
	// A restarted worker has no handles for the previous generation.
	if !ok {
		return false, nil
	}
	ref := value.(cronCallback)
	// Bind handles to both the caller and the original session.
	if ref.session != ctx.sessionID || ref.user != ctx.principal {
		return false, nil
	}
	// Drop captures without executing them when the schedule stops.
	if req.Release {
		d.cronCallbacks.Delete(req.ID)
		return true, nil
	}
	output, err := ref.task.handler(ctx, req.Arguments)
	// Keep scheduled results inside the worker.
	if req.ReturnOutput {
		return map[string]any{"output": output}, err
	}
	return true, err
}
