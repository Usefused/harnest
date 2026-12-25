// Package goruntime binds approved schedule targets to Loop and unit callbacks.
package goruntime

import (
	"bytes"
	"context"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"sort"
	"strings"

	"harnest.dev/harnest/internal/agentir"
	"harnest.dev/harnest/internal/goruntime/contract"
	"harnest.dev/harnest/internal/goruntime/graph"
	"harnest.dev/harnest/internal/goruntime/loop"
	"harnest.dev/harnest/internal/goruntime/work"
	features "harnest.dev/harnest/internal/nativefeatures"
)

// hasDynamicCrons reserves a first-turn session for tools that schedule tasks or cron aliases.
func (r *Runtime) hasDynamicCrons() bool {
	// Registered tasks may be scheduled directly by trusted application code.
	if len(r.Document.Tasks) > 0 || r.Document.HasCronWorkers() {
		return true
	}
	for _, spec := range r.Document.Crons {
		// A static job alone never changes session creation behavior.
		if spec.Dynamic {
			return true
		}
	}
	return false
}

// agentBindings exposes only explicitly managed targets on the root agent.
func (r *Runtime) agentBindings(id string, spec agentir.AgentSpec, hooks contract.HookExecutor) map[string]loop.ToolBinding {
	bindings := r.collectAgentTools(spec, hooks)
	// Leave ordinary agents, child agents and existing user tools unchanged.
	if !features.Work || r.Document.Entrypoint.Kind != "agent" || id != r.Document.Entrypoint.ID {
		return bindings
	}
	// Never shadow a custom tool registered under the same name.
	if _, exists := bindings[contract.CronToolName]; exists {
		return bindings
	}
	var ids []string
	for key, target := range r.Document.Crons {
		// Private declarations authorize only the host operation.
		if target.Dynamic && target.AgentManaged {
			ids = append(ids, key)
		}
	}
	// An empty allowlist disables the entire model API.
	if len(ids) == 0 {
		return bindings
	}
	sort.Strings(ids)
	added := map[string]loop.ToolBinding{contract.CronToolName: {Schema: r.cronSchema(ids), Executor: cronTool{r}, Authorizer: authorizeCron}}
	r.applyToolGovernanceToBindings(added)
	for name, binding := range added {
		bindings[name] = binding
	}
	return bindings
}

// authorizeCron requires an explicit grant when an agent runtime principal is active.
func authorizeCron(_ context.Context, principal contract.AgentRuntimePrincipal) error {
	// Unattended execution needs its own permission under grant enforcement.
	if !principal.HasPermission("cron.manage") {
		return errors.New("permission denied for cron.manage")
	}
	return nil
}

// cronTargetDescription includes the task's input schema so the model can construct valid arguments.
func (r *Runtime) cronTargetDescription(id string) string {
	spec := r.Document.Crons[id]
	description := derefStr(spec.Description)
	// Future turns need instructions instead of structured task input.
	if spec.AgentTurn {
		return strings.TrimSpace(id + " (prompt) " + description)
	}
	policy := r.cronTaskPolicy(spec)
	description = firstNonEmptyStr(description, derefStr(policy.Description))
	// Inline cron handlers can omit an argument schema.
	if len(policy.InputSchema) != 0 {
		schema, _ := json.Marshal(policy.InputSchema)
		description += " " + string(schema)
	}
	return strings.TrimSpace(id + " (arguments) " + description)
}

// cronSchema advertises the payload kind and ID of each allowed target without private declarations.
func (r *Runtime) cronSchema(ids []string) contract.ToolSchema {
	var targets []string
	for _, id := range ids {
		targets = append(targets, r.cronTargetDescription(id))
	}
	props := map[string]any{
		"action":                   map[string]any{"type": "string", "enum": []string{"create", "list", "get", "pause", "resume", "update", "delete", "cancel"}},
		"id":                       map[string]any{"type": "string", "description": "Job ID returned by create or list. Required except on create and list."},
		"target":                   map[string]any{"type": "string", "enum": ids, "description": strings.Join(targets, ", ")},
		"name":                     map[string]any{"type": "string", "description": "Unique name in this session. Reuse for identical retries."},
		"schedule":                 map[string]any{"type": "string", "description": "Five-field UTC cron expression, starting next matching minute."},
		"arguments":                map[string]any{"type": "object", "description": "Input for the approved handler."},
		"prompt":                   map[string]any{"type": "string", "description": "Instructions for a future turn in this conversation."},
		"max_runs":                 map[string]any{"type": "integer", "minimum": 0, "description": "Use 1 for a single run. Zero or omitted means unlimited."},
		"max_consecutive_failures": map[string]any{"type": "integer", "minimum": 0},
	}
	return contract.ToolSchema{Name: contract.CronToolName, Description: "Manage schedules in this conversation. Create requires name, target, schedule and the target's payload. Update only changes timing or limits. Do not schedule secrets.", InputSchema: map[string]any{"type": "object", "properties": props, "required": []string{"action"}, "additionalProperties": false}}
}

type cronTool struct{ rt *Runtime }

// Execute handles a Loop tool call after normal permission, approval and governance checks.
func (t cronTool) Execute(ctx context.Context, call contract.ToolCallRequest) (contract.ToolCallResult, error) {
	result, err := t.rt.manageCron(ctx, call, call.Input, true)
	return contract.ToolCallResult{Output: result}, err
}

// CreateCron exposes creation only to a unit running with the host's invocation identity.
func (w *wiredCallbacks) CreateCron(ctx context.Context, call contract.ToolCallRequest, args map[string]any) (any, error) {
	// Keep scheduler methods out of work-free executables.
	if !features.Work {
		return nil, errors.New("cron creation unavailable")
	}
	r, err := w.runtime()
	// A callback must never fall back to an unscoped global scheduler.
	if err != nil {
		return nil, err
	}
	return r.manageCron(ctx, call, args, false)
}

// bindCronCallback permits only SDK-created handles on a persistent worker.
func bindCronCallback(req *work.CronRequest, call contract.ToolCallRequest, managed bool) error {
	// The model, stateless workers and named targets can never provide callback handles.
	if managed || call.CronWorker == nil || req.Action != "create" || req.Target != "" || req.Prompt != "" {
		return errors.New("inline cron callbacks require a persistent Unit worker and no other target")
	}
	// Constrain handles to opaque 128-bit identifiers generated by the worker.
	if _, err := hex.DecodeString(req.CallbackID); err != nil || len(req.CallbackID) != 32 {
		return errors.New("invalid cron callback handle")
	}
	req.Target = contract.CronCallbackUnit
	req.Callback = &contract.CronCallback{ID: req.CallbackID, Worker: call.CronWorker}
	return nil
}

// interactiveCronCall excludes worker invocations, including callbacks across the Go app bridge.
func interactiveCronCall(call contract.ToolCallRequest) bool {
	return call.SessionID != "" && !strings.HasPrefix(call.InvocationID, "cron_task_")
}

// manageCron derives ownership and authorizes the target independently of caller input.
func (r *Runtime) manageCron(ctx context.Context, call contract.ToolCallRequest, args map[string]any, managed bool) (any, error) {
	sched, ok := r.Work.(*work.Scheduler)
	// Background jobs may not recursively schedule more work through custom tools.
	if !ok || !interactiveCronCall(call) {
		return nil, errors.New("scheduling requires a live interactive session")
	}
	req, err := decodeCronRequest(args, managed)
	// Validate all caller-controlled fields before touching the scheduler.
	if err != nil {
		return nil, err
	}
	queue, err := r.prepareCron(&req, call, managed)
	// Reject unusable references before acquiring the session lock.
	if err != nil {
		return nil, err
	}
	// Serialize the ownership check and commit with HTTP session deletion.
	owner := r.workOwner(call, managed)
	defer contract.LockSession(owner.SessionID)()
	err = r.validateWorkOwner(ctx, &owner)
	// Reject any session mismatch before looking up a job ID.
	if err != nil {
		return nil, err
	}
	result, err := sched.ManageCron(owner, req, queue)
	// Audit committed mutations without payloads, names or handler output.
	if err == nil && req.Action != "get" && req.Action != "list" {
		r.Telemetry.RecordAudit(contract.AuditEvent{Operation: "cron." + req.Action, Trigger: "agent", Outcome: "committed", Action: "work_cron", RunID: call.InvocationID, SessionID: owner.SessionID})
	}
	return result, err
}

// prepareCron resolves the execution kind and queue from the host's registered capabilities.
func (r *Runtime) prepareCron(req *work.CronRequest, call contract.ToolCallRequest, managed bool) (string, error) {
	// A bound task supplies all execution data. No second target or caller payload is allowed.
	if req.TaskID != "" {
		return "", req.ValidateTaskReference(managed)
	}
	// Only live workers can receive callbacks.
	if req.CallbackID != "" {
		return "", bindCronCallback(req, call, managed)
	}
	// Edits retain their original target.
	if req.Action != "create" {
		return "", nil
	}
	req.DirectTask = !managed && r.isDirectTask(req.Target)
	target, err := r.checkCronTarget(*req, managed)
	// Validate the named target and its schema before recording the schedule.
	if err != nil {
		return "", err
	}
	return r.cronTaskPolicy(target).Queue, nil
}

// decodeCronRequest applies a closed schema to model input and custom tool calls alike.
func decodeCronRequest(args map[string]any, managed bool) (work.CronRequest, error) {
	var req work.CronRequest
	raw, err := json.Marshal(args)
	// Reject values that cannot be persisted as JSON.
	if err != nil {
		return req, errors.New("invalid cron input")
	}
	dec := json.NewDecoder(bytes.NewReader(raw))
	dec.DisallowUnknownFields()
	// Reject extraneous fields such as caller-supplied scopes or queues.
	if err := dec.Decode(&req); err != nil {
		return req, fmt.Errorf("invalid cron input: %w", err)
	}
	// The SDK callback cannot be repurposed to edit an existing schedule.
	if !managed {
		// An explicit action must agree with the requested operation.
		if req.Action != "" && req.Action != "create" {
			return req, errors.New("cron.create only supports creation")
		}
		req.Action = "create"
	}
	// Reject edits that would silently discard a new target or payload.
	if req.Action != "create" && req.HasPayload() {
		return req, errors.New("target, name and payload are create-only")
	}
	return req, nil
}

// workOwner selects the session to lock from the host invocation, never the tool's arguments.
func (r *Runtime) workOwner(call contract.ToolCallRequest, managed bool) contract.CronOwner {
	entry := r.Document.Entrypoint
	owner := contract.CronOwner{Managed: managed, AgentID: entry.ID, SessionID: call.SessionID, UserID: call.Principal.UserID}
	// Graph units retain their own worker identity while the parent owns their jobs.
	if eng, ok := r.Graphs[entry.ID].(*graph.Engine); ok && entry.Kind == "graph" {
		return eng.ScopeUnitOwner(call, owner)
	}
	return owner
}

// validateWorkOwner binds ordinary calls to a live session and checks the original graph lifetime.
func (r *Runtime) validateWorkOwner(ctx context.Context, owner *contract.CronOwner) error {
	// Ambiguous graph invocations cannot acquire work under a different scope.
	if owner.SessionID == "" {
		return work.ErrCronOwnerGone
	}
	rec, err := r.Store.GetSession(ctx, owner.SessionID)
	// A late tool must not adopt a deleted session or act for a different principal.
	if err != nil || rec == nil || rec.UserID != owner.UserID {
		return work.ErrCronOwnerGone
	}
	// The parent may have been recreated under the same ID while the unit was running.
	if owner.UnitSessionID != "" && !owner.Matches(rec) {
		return work.ErrCronOwnerGone
	}
	owner.CreatedAt = rec.CreatedAt.UTC()
	return nil
}
