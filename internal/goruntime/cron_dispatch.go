// Package goruntime dispatches owned cron jobs to declared handlers or future agent turns.
package goruntime

import (
	"context"
	"errors"
	"strings"

	"harnest.dev/harnest/internal/agentir"
	"harnest.dev/harnest/internal/goruntime/contract"
	"harnest.dev/harnest/internal/goruntime/loop"
	"harnest.dev/harnest/internal/goruntime/work"
	"harnest.dev/harnest/internal/governance"
)

// cronTaskPolicy inherits task settings unless the builder overrides them for this target.
func (r *Runtime) cronTaskPolicy(spec agentir.CronSpec) agentir.TaskSpec {
	var policy agentir.TaskSpec
	// Inline handlers have no associated task.
	if spec.Task != nil {
		policy = r.Document.Tasks[strings.TrimSpace(*spec.Task)]
	}
	// Respect per-target queue isolation and retry policy.
	if spec.Queue != "" {
		policy.Queue = spec.Queue
	}
	// Omitted retry limits inherit the referenced task policy.
	if spec.MaxRetries != nil {
		policy.MaxRetries = spec.MaxRetries
	}
	// Bound unattended turns even when no timeout was declared.
	if spec.TimeoutSeconds != nil {
		policy.TimeoutSeconds = spec.TimeoutSeconds
	} else if spec.AgentTurn {
		seconds := 300
		policy.TimeoutSeconds = &seconds
	}
	return policy
}

// modelCanSchedule rechecks builder opt-in and pack revocation even for jobs restored on restart.
func (r *Runtime) modelCanSchedule(spec agentir.CronSpec) bool {
	return spec.AgentManaged && r.Governance.CheckTool(contract.CronToolName).Decision != governance.DecisionDeny
}

// isDirectTask reserves dynamic aliases while leaving unrelated fixed schedules out of lookup.
func (r *Runtime) isDirectTask(id string) bool {
	_, registered := r.Document.Tasks[id]
	return registered && !r.Document.Crons[id].Dynamic
}

// resolveCronTarget keeps caller-authored task references separate from model opt-ins.
func (r *Runtime) resolveCronTarget(req work.CronRequest, managed bool) agentir.CronSpec {
	// Direct references cannot grant the model access or switch to an alias after a restart.
	if req.DirectTask {
		// A removed task retires the job even if a new alias has the same name.
		if managed || !r.isDirectTask(req.Target) {
			return agentir.CronSpec{}
		}
		return agentir.CronSpec{Name: req.Target, Dynamic: true, Task: &req.Target}
	}
	return r.Document.Crons[req.Target]
}

// checkCronTarget validates the deployed target both at creation and before each run.
func (r *Runtime) checkCronTarget(req work.CronRequest, managed bool) (agentir.CronSpec, error) {
	spec := r.resolveCronTarget(req, managed)
	// A task, static cron, or ordinary tool name is never implicit scheduling authority.
	if !spec.Dynamic || (managed && !r.modelCanSchedule(spec)) {
		return spec, errors.New("unavailable dynamic cron target")
	}
	// A prompt must match a specific approved turn target.
	if spec.AgentTurn {
		// A handler argument map cannot be interpreted as model instructions.
		if strings.TrimSpace(req.Prompt) == "" || req.Arguments != nil {
			return spec, errors.New("agent turn requires a prompt without arguments")
		}
		return spec, nil
	}
	// Handler jobs must have a resolvable target and a valid task payload.
	if req.Prompt != "" || r.cronHandler(req.Target, spec) == nil {
		return spec, errors.New("handler requires an available target and arguments without a prompt")
	}
	return spec, loop.ValidateToolInput(r.cronTaskPolicy(spec).InputSchema, req.Arguments)
}

// cronHandler deliberately excludes the generic task dispatcher's fallback to ordinary tools.
func (r *Runtime) cronHandler(id string, spec agentir.CronSpec) contract.ToolExecutor {
	// Named tasks and inline handlers use separate registries.
	if spec.Task != nil {
		return r.Tasks[strings.TrimSpace(*spec.Task)]
	}
	return r.Crons[id]
}

// runOwnedCron checks deployment and session identity anew without persisting claims or credentials.
func (r *Runtime) runOwnedCron(ctx context.Context, effect contract.DeferTaskEffect) (any, error) {
	owner := effect.CronOwner
	rec, err := r.Store.GetSession(ctx, owner.SessionID)
	// A transient storage failure is distinct from a deleted session.
	if err != nil {
		return nil, err
	}
	// Deletion or recreation invalidates all jobs issued under the old owner.
	if owner.AgentID != r.Document.Entrypoint.ID || !owner.Matches(rec) {
		return nil, work.ErrCronOwnerGone
	}
	args, _ := effect.Input["arguments"].(map[string]any)
	// Handles are bound to the creating worker, independent of named task resolution.
	if effect.CronCallback != nil {
		return runInlineCron(ctx, effect, args)
	}
	prompt, _ := effect.Input["prompt"].(string)
	direct, _ := effect.Input["direct_task"].(bool)
	spec, err := r.checkCronTarget(work.CronRequest{Target: effect.Task, Prompt: prompt, Arguments: args, DirectTask: direct}, owner.Managed)
	// Retire stale jobs after a deployment revokes the selected target.
	if err != nil {
		return nil, work.ErrCronOwnerGone
	}
	principal := contract.Principal{UserID: owner.UserID}
	// Let Loop hydrate the original history and apply normal entry and tool policy.
	if spec.AgentTurn {
		// Features that learn from what users ask for must not mistake this run for a request.
		res, err := r.Entrypoint.Run(contract.WithScheduledRun(ctx), contract.RunRequest{RunID: effect.RunID, SessionID: owner.SessionID, Principal: principal, CronOwner: owner, Input: prompt}, nil)
		// Never surface sensitive model responses or pending interactive work in task listings.
		if err != nil || res.Status != contract.StatusDone {
			return nil, errors.New("scheduled agent turn did not complete")
		}
		return nil, nil
	}
	return r.runCronHandler(ctx, effect, spec, principal, args)
}

// runInlineCron dispatches only an opaque reference and JSON arguments to the original worker.
func runInlineCron(ctx context.Context, effect contract.DeferTaskEffect, args map[string]any) (any, error) {
	ref, owner := effect.CronCallback, effect.CronOwner
	// A model-owned job cannot hold a private application closure.
	if owner.Managed || ref.Worker == nil {
		return nil, work.ErrCronOwnerGone
	}
	result, err := ref.Worker(ctx, contract.ToolCallRequest{Name: contract.CronCallbackUnit, InvocationID: effect.RunID, CallID: effect.CallID, SessionID: owner.WorkerSession(), Principal: contract.Principal{UserID: owner.UserID}, Input: map[string]any{"callback_id": ref.ID, "arguments": args, "return_output": effect.ReturnOutput}})
	// Never retain callback results, debug traces or suspension payloads.
	if err != nil || result.IsErr || result.Suspend != nil {
		return nil, errors.New("scheduled callback failed")
	}
	// Only an explicit run may return a private value to its caller.
	if payload, ok := result.Output.(map[string]any); effect.ReturnOutput && ok {
		return payload["output"], nil
	}
	// The worker explicitly acknowledges a live handle. Restarted workers have no matching closure.
	if ok, _ := result.Output.(bool); !ok {
		return nil, work.ErrCronOwnerGone
	}
	return nil, nil
}

// runCronHandler invokes the registered worker with session identity and only its declared payload.
func (r *Runtime) runCronHandler(ctx context.Context, effect contract.DeferTaskEffect, spec agentir.CronSpec, principal contract.Principal, args map[string]any) (any, error) {
	owner := effect.CronOwner
	// A session-owned task can delegate only to its original agent's declared children.
	ctx = WithAgentName(ctx, owner.AgentID)
	ctx = context.WithValue(ctx, childScopeKey{}, &childScope{})
	ctx = attachUnitCallMetadata(ctx, unitCallMeta{framework: "harnest", agentName: owner.AgentID, isRoot: true})
	name := effect.Task
	// Forward the real task ID to runtimes with several registered handlers.
	if spec.Task != nil {
		name = strings.TrimSpace(*spec.Task)
	}
	result, err := r.cronHandler(effect.Task, spec).Execute(ctx, contract.ToolCallRequest{InvocationID: effect.RunID, CallID: effect.CallID, Name: name, SessionID: owner.WorkerSession(), Principal: principal, Input: args})
	// A background handler cannot wait on interactive approval.
	if err != nil || result.IsErr || result.Suspend != nil {
		return nil, errors.New("scheduled handler did not complete")
	}
	// A manual caller receives the result directly. Scheduled outputs are discarded.
	if effect.ReturnOutput {
		return result.Output, nil
	}
	return nil, nil
}
