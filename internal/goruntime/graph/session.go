// Package graph owns session lifetimes and active unit scopes for graph jobs.
package graph

import (
	"context"
	"fmt"
	"sync"

	"harnest.dev/harnest/internal/goruntime/contract"
)

// unitCall identifies an active request across reverse callbacks, including out-of-process workers.
type unitCall struct {
	session, invocation string
}

// unitSessions binds worker identities to graph sessions without parsing user-supplied session IDs.
type unitSessions struct {
	mu     sync.Mutex
	active map[unitCall]map[*execState]struct{}
}

// bindUnit retains the owning run only while the node is executing or resuming.
func (e *Engine) bindUnit(st *execState, node, id, invocation string) func() {
	// Agents have their own sessions and stateless units cannot own jobs.
	if !e.bindCronSession || st.base == nil || e.spec.Nodes[node].Kind != "unit" {
		return func() {}
	}
	key := unitCall{id, invocation}
	u := &e.units
	u.mu.Lock()
	defer u.mu.Unlock()
	// Allocate only for graphs with live unit invocations.
	if u.active == nil {
		u.active = make(map[unitCall]map[*execState]struct{})
	}
	// Concurrent embedded calls may reuse a run ID, including the empty ID.
	if u.active[key] == nil {
		u.active[key] = make(map[*execState]struct{})
	}
	u.active[key][st] = struct{}{}
	// Release exactly this run so a sibling cannot lose its binding.
	return func() {
		u.mu.Lock()
		defer u.mu.Unlock()
		delete(u.active[key], st)
		// Expired bindings must never authorize late callbacks.
		if len(u.active[key]) == 0 {
			delete(u.active, key)
		}
	}
}

// ScopeUnitOwner binds a graph unit to its parent while leaving independent agent sessions intact.
func (e *Engine) ScopeUnitOwner(call contract.ToolCallRequest, owner contract.CronOwner) contract.CronOwner {
	u := &e.units
	u.mu.Lock()
	defer u.mu.Unlock()
	for st := range u.active[unitCall{call.SessionID, call.InvocationID}] {
		// Reject ambiguous lifetimes without falling back to a coincidentally named child session.
		if owner.UnitSessionID != "" && !owner.Matches(st.base) {
			return contract.CronOwner{}
		}
		owner.UnitSessionID = call.SessionID
		owner.SessionID = st.base.ID
		owner.CreatedAt = st.base.CreatedAt.UTC()
	}
	return owner
}

// saveCheckpoint commits state only while the session loaded at graph entry still exists.
func (e *Engine) saveCheckpoint(ctx context.Context, st *execState, info *contract.SuspendInfo) error {
	// Stateless runs keep their state entirely in the returned result.
	if e.store == nil || st.sessionID == "" {
		return nil
	}
	return contract.UpdateSession(ctx, e.store, st.sessionID, func(rec *contract.SessionRecord) (*contract.SessionRecord, error) {
		// A late completion must not recreate a deleted owner or overwrite a replacement.
		if !contract.SameSession(st.base, rec, st.principal.UserID) {
			return nil, fmt.Errorf("graph session changed during execution")
		}
		// A graph without scheduling may first persist on suspension or completion.
		if rec == nil {
			rec = &contract.SessionRecord{ID: st.sessionID, UserID: st.principal.UserID}
		}
		rec.State = st.state
		rec.Checkpoint = info
		return rec, nil
	})
}

// resumeSession restores a live graph owner without creating a replacement on resume.
func (e *Engine) resumeSession(ctx context.Context, st *execState, cp graphCheckpoint) error {
	// A supplied checkpoint cannot transfer work to another session or principal.
	if cp.SessionID != st.sessionID || cp.UserID != st.principal.UserID {
		return fmt.Errorf("graph checkpoint owner mismatch")
	}
	// Stateless continuations have no job owner to restore.
	if e.store == nil || st.sessionID == "" {
		return nil
	}
	rec, err := e.store.GetSession(ctx, st.sessionID)
	// Never revive a deleted graph or allow a new principal to inherit its jobs.
	if err != nil || rec == nil || rec.UserID != st.principal.UserID {
		return fmt.Errorf("graph session unavailable")
	}
	// Checkpoints issued before job support have no creation timestamp.
	if !cp.SessionCreatedAt.IsZero() && !rec.CreatedAt.Equal(cp.SessionCreatedAt) {
		return fmt.Errorf("graph session has been replaced")
	}
	st.base = rec
	return nil
}

// resumeNode limits the reverse callback scope to the resumed node, excluding downstream nodes.
func (e *Engine) resumeNode(ctx context.Context, st *execState, node string, child contract.Runnable, req contract.ResumeRequest) (contract.RunResult, error) {
	defer e.bindUnit(st, node, req.SessionID, req.RunID)()
	return child.Resume(ctx, req, st.emit)
}
