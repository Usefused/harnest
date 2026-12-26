// Owns authenticated session leases and ephemeral programmatic child-agent handles.
package goruntime

import (
	"context"
	"crypto/rand"
	"fmt"
	"slices"
	"sync"
	"time"

	"harnest.dev/harnest/internal/goruntime/contract"
	"harnest.dev/harnest/internal/goruntime/hostops"
	"harnest.dev/harnest/internal/goruntime/loop"
)

// TurnOperation dispatches only from a live reverse call carrying the original session identity.
func (w *wiredCallbacks) TurnOperation(ctx context.Context, call contract.ToolCallRequest, op string, args map[string]any) (any, error) {
	r, err := w.runtime()
	// The session and registered agents must belong to the assembled runtime.
	if err != nil {
		return nil, err
	}
	action, _ := args["action"].(string)
	// A lease cannot be used to create a session or to select an arbitrary session ID.
	if op == "session.lease" {
		return r.applySessionLease(ctx, call, action, args)
	}
	return r.callChild(ctx, call, action, args)
}

// applySessionLease returns detached state only, excluding messages, private checkpoints and credentials.
func (r *Runtime) applySessionLease(ctx context.Context, call contract.ToolCallRequest, action string, args map[string]any) (any, error) {
	lease, err := contract.AcquireSessionLease(ctx, r.Store, call.SessionID, call.Principal.UserID)
	// Require exact ownership even for anonymous callers.
	if err != nil {
		return nil, err
	}
	if lease.Record().UserID != call.Principal.UserID {
		return nil, fmt.Errorf("session owner mismatch")
	}
	lease.WithProtectedState(r.protectedKeys, r.Document.Runtime.Server.ProtectedStatePrefixes)
	rec := lease.Record()
	// Only mutations require a payload and a commit audit event.
	if action != "snapshot" {
		data, ok := args["data"].(map[string]any)
		// A missing object must never clear state by accident.
		if !ok {
			return nil, fmt.Errorf("session mutation requires an object")
		}
		rec, err = r.editLease(ctx, lease, action, data)
		if err != nil {
			return nil, err
		}
		// Do not include application data in telemetry.
		if r.Telemetry != nil {
			r.Telemetry.RecordAudit(contract.AuditEvent{Operation: "session." + action, Trigger: "agent", Outcome: "committed", Action: "session_state", SessionID: call.SessionID, RunID: call.InvocationID})
		}
	}
	return map[string]any{"id": rec.ID, "state": rec.State, "server_state": rec.ServerState}, nil
}

// editLease preserves protected application fields on both patches and full replacements.
func (r *Runtime) editLease(ctx context.Context, lease contract.SessionLease, action string, data map[string]any) (*contract.SessionRecord, error) {
	switch action {
	// Public state changes must not write control keys.
	case "patch_state":
		for key := range data {
			if isProtectedStateKeyForRuntime(r, key) {
				return nil, fmt.Errorf("protected state key")
			}
		}
		return lease.PatchState(ctx, data)
	case "replace_state", "replace_application_data":
		return lease.ReplaceApplicationData(ctx, data)
	// Server state is available only in the trusted unit callback protocol.
	case "patch_server_state":
		return lease.PatchServerState(ctx, data)
	case "replace_server_state":
		return lease.ReplaceServerState(ctx, data)
	default:
		return nil, fmt.Errorf("unknown session lease action")
	}
}

type childScopeKey struct{}
type childScope struct{ handles sync.Map }
type childHandle struct {
	mu      sync.Mutex
	runner  *loop.SubAgentRunner
	pending *contract.SuspendInfo
}

// callChild stores handles only on this parent turn so a stale token cannot cross runs.
func (r *Runtime) callChild(ctx context.Context, call contract.ToolCallRequest, action string, args map[string]any) (any, error) {
	scope, _ := ctx.Value(childScopeKey{}).(*childScope)
	// No external job or synthetic host request can create an unscoped runner.
	if scope == nil {
		return nil, fmt.Errorf("subagent requires an active agent turn")
	}
	id, _ := args["handle"].(string)
	// Start is the only path to allocate an opaque handle.
	if action == "start" {
		name, _ := args["name"].(string)
		timeout := hostops.IntArg(args, "timeout_seconds")
		// Validate before converting seconds to a duration.
		if timeout < 0 || timeout > int((1<<63-1)/time.Second) {
			return nil, fmt.Errorf("invalid subagent timeout")
		}
		return r.startChild(ctx, scope, call, name, time.Duration(timeout)*time.Second)
	}
	value, ok := scope.handles.Load(id)
	// Closed handles cannot be reopened.
	if !ok {
		return nil, fmt.Errorf("unknown subagent handle")
	}
	h := value.(*childHandle)
	// Refuse reentrancy instead of waiting on a nested worker callback.
	if !h.mu.TryLock() {
		return nil, fmt.Errorf("subagent busy")
	}
	defer h.mu.Unlock()
	// Release the registry entry before closing the runner.
	if action == "close" {
		scope.handles.Delete(id)
		return nil, h.runner.Close(ctx)
	}
	return h.invoke(ctx, action, args)
}

// startChild authorizes only direct configured children, including remote A2A targets.
func (r *Runtime) startChild(ctx context.Context, scope *childScope, call contract.ToolCallRequest, name string, timeout time.Duration) (any, error) {
	parent := r.Document.Agents[agentNameFromContext(ctx)]
	// The application cannot turn a sibling or parent into an implicit child.
	if !slices.Contains(parent.Subagents, name) {
		return nil, fmt.Errorf("undeclared subagent %q", name)
	}
	target := r.Agents[name]
	// Remote targets have their own transport rather than a local loop.
	if target == nil {
		target = r.RemoteAgents[name]
	}
	id := rand.Text()
	runner, err := loop.NewSubAgentRunner(loop.SubAgentOptions{
		RequestTimeout: timeout, Name: name, Runnable: target,
		ParentSessionID: call.SessionID + "_" + id, ParentRunID: call.InvocationID + "_" + id,
		Principal: call.Principal, AgentPrincipal: contract.AgentPrincipalFromContext(ctx), OutputPolicy: r.outputPolicy,
	})
	// Only publish handles after target and depth validation.
	if err != nil {
		return nil, err
	}
	if err = runner.Start(ctx); err != nil {
		return nil, err
	}
	scope.handles.Store(id, &childHandle{runner: runner})
	return id, nil
}

// invoke resumes only the latest pending continuation on this handle.
func (h *childHandle) invoke(ctx context.Context, action string, args map[string]any) (any, error) {
	var result contract.RunResult
	var err error
	state, _ := args["state"].(map[string]any)
	// A fresh run cannot overwrite a pending child checkpoint.
	switch {
	case action == "run" && h.pending == nil:
		result, err = h.runner.Run(ctx, args["input"], state)
	case action == "resume" && h.pending != nil:
		payload, _ := args["payload"].(map[string]any)
		result, err = h.runner.ResumeCurrent(ctx, h.pending, payload, state)
	default:
		return nil, fmt.Errorf("invalid subagent transition")
	}
	// A transient error preserves the current continuation for retry.
	if err != nil {
		return nil, err
	}
	h.pending = result.Suspend
	return result, nil
}
