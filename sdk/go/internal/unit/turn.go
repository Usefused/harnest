// Exposes owner-scoped session leases and turn-local child agent calls.
package unit

// SessionSnapshot is a detached state view without private checkpoint data.
type SessionSnapshot struct {
	ID          string         `json:"id"`
	State       map[string]any `json:"state"`
	ServerState map[string]any `json:"server_state"`
}

// SessionLease binds state operations to the current unit call.
type SessionLease struct{ ctx *Ctx }

// Lease returns the active session's lease.
func (c *Ctx) Lease() SessionLease { return SessionLease{ctx: c} }

// apply asks the host to check ownership on every mutation.
func (l SessionLease) apply(action string, data map[string]any) (SessionSnapshot, error) {
	var out SessionSnapshot
	err := l.ctx.call("session.lease", map[string]any{"action": action, "data": data}, &out)
	return out, err
}

// Snapshot reads the active lease without mutating the session.
func (l SessionLease) Snapshot() (SessionSnapshot, error) { return l.apply("snapshot", nil) }

// PatchState merges public state while rejecting protected keys.
func (l SessionLease) PatchState(data map[string]any) (SessionSnapshot, error) {
	return l.apply("patch_state", data)
}

// ReplaceState replaces public state while preserving runtime keys.
func (l SessionLease) ReplaceState(data map[string]any) (SessionSnapshot, error) {
	return l.apply("replace_state", data)
}

// ReplaceApplicationData replaces the application data visible to the caller.
func (l SessionLease) ReplaceApplicationData(data map[string]any) (SessionSnapshot, error) {
	return l.apply("replace_application_data", data)
}

// PatchServerState merges server-side state under the active lease.
func (l SessionLease) PatchServerState(data map[string]any) (SessionSnapshot, error) {
	return l.apply("patch_server_state", data)
}

// ReplaceServerState replaces the trusted server-side state.
func (l SessionLease) ReplaceServerState(data map[string]any) (SessionSnapshot, error) {
	return l.apply("replace_server_state", data)
}

// ChildAgent identifies a child within the current turn.
type ChildAgent struct {
	ctx    *Ctx
	handle string
}

// StartSubagent starts a declared child under this principal.
func (c *Ctx) StartSubagent(name string) (*ChildAgent, error) {
	return c.StartSubagentWithTimeout(name, 0)
}

// StartSubagentWithTimeout bounds each child invocation independently in seconds.
func (c *Ctx) StartSubagentWithTimeout(name string, timeoutSeconds int) (*ChildAgent, error) {
	child := &ChildAgent{ctx: c}
	err := c.call("subagent.call", map[string]any{"action": "start", "name": name, "timeout_seconds": timeoutSeconds}, &child.handle)
	// Never return a usable handle on failed authorization.
	if err != nil {
		return nil, err
	}
	return child, nil
}

// Run starts an isolated child turn.
func (h *ChildAgent) Run(input any, state map[string]any) (map[string]any, error) {
	var out map[string]any
	err := h.ctx.call("subagent.call", map[string]any{"action": "run", "handle": h.handle, "input": input, "state": state}, &out)
	return out, err
}

// Resume continues this child's current wait without accepting a session ID.
func (h *ChildAgent) Resume(payload, state map[string]any) (map[string]any, error) {
	var out map[string]any
	err := h.ctx.call("subagent.call", map[string]any{"action": "resume", "handle": h.handle, "payload": payload, "state": state}, &out)
	return out, err
}

// Close releases the child before the parent turn ends.
func (h *ChildAgent) Close() error {
	return h.ctx.call("subagent.call", map[string]any{"action": "close", "handle": h.handle}, nil)
}
