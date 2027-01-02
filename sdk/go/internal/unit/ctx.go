// Ctx carries one call's identity, deadline, and requested effects.
package unit

import (
	"context"
	"encoding/json"
	"fmt"
	"io"
	"strings"
	"sync"
)

// Ctx is passed to every unit call. It is a context.Context, so it can be
// handed to HTTP clients and database drivers to honour Harnest's deadline.
type Ctx struct {
	context.Context
	unit            string
	invocationID    string
	callID          string
	sessionID       string
	framework       string
	agentName       string
	parentAgentName string
	depth           int
	isRoot          bool
	idempotencyKey  string
	metadata        map[string]any
	principal       string
	requestID       string
	host            *hostClient
	dispatcher      *dispatcher
	deadline        *deadline
	logs            io.Writer
	logMu           *sync.Mutex
	effects         []effect
}

// InvocationID identifies the Harnest agent run this call belongs to. Every
// call in one run shares it.
func (c *Ctx) InvocationID() string { return c.invocationID }

// CallID is unique to this call. Use it as an idempotency key when calling
// other services.
func (c *Ctx) CallID() string { return c.callID }

// SessionID identifies the conversation session owning this call.
func (c *Ctx) SessionID() string { return c.sessionID }

// Framework returns the executing framework name when supplied by the host.
func (c *Ctx) Framework() string { return c.framework }

// AgentName returns the name of the agent currently executing this unit.
func (c *Ctx) AgentName() string { return c.agentName }

// ParentAgentName returns the delegating parent agent name for subagent calls.
func (c *Ctx) ParentAgentName() string { return c.parentAgentName }

// Depth returns the nested subagent call depth (0 for the root agent).
func (c *Ctx) Depth() int { return c.depth }

// IsRoot reports whether this call executes in the top-level root agent.
func (c *Ctx) IsRoot() bool { return c.isRoot }

// IdempotencyKey returns the replay-stable key for this call, deriving one from
// InvocationID and CallID when the host did not supply an explicit override.
func (c *Ctx) IdempotencyKey() string {
	// Prefer the host-provided idempotency key whenever present.
	if c.idempotencyKey != "" {
		return c.idempotencyKey
	}
	// Derive a deterministic composite key when both invocation and call identifiers are known.
	if c.invocationID != "" && c.callID != "" {
		return c.invocationID + ":" + c.callID
	}
	// Fall back to whichever identifier is available for replay correlation.
	if c.callID != "" {
		return c.callID
	}
	return c.invocationID
}

// Metadata returns a shallow copy of invocation metadata provided by the host.
func (c *Ctx) Metadata() map[string]any {
	// Return nil when no invocation metadata was supplied.
	if len(c.metadata) == 0 {
		return nil
	}
	cp := make(map[string]any, len(c.metadata))
	for k, v := range c.metadata {
		cp[k] = v
	}
	return cp
}

// Principal identifies the user or system the call runs for, when known.
func (c *Ctx) Principal() string { return c.principal }

// Log writes one line to the unit's log. Harnest collects it with the call.
func (c *Ctx) Log(level, message string) {
	line := strings.ReplaceAll(message, "\n", " ")
	c.logMu.Lock()
	defer c.logMu.Unlock()
	fmt.Fprintf(c.logs, "[%s] %s %s: %s\n", c.callID, strings.ToUpper(level), c.unit, line)
}

// DeferTask asks Harnest to queue a task after this call succeeds. task is a
// task unit's name or a Python task in tasks/. Harnest ignores the request if
// the call fails or suspends.
func (c *Ctx) DeferTask(task string, input any) {
	c.effects = append(c.effects, effect{DeferTask: &deferTask{Task: task, Input: input}})
}

// RequestApproval pauses the tool until a human decides. Return its result
// straight from the handler. The decision reaches the OnResume handler with
// state, which must be JSON-serialisable.
func (c *Ctx) RequestApproval(message string, state any) (any, error) {
	return nil, &suspension{message: message, state: state}
}

// Resumption is the human decision delivered to an OnResume handler.
type Resumption struct {
	// Approved reports whether the human approved the request.
	Approved bool
	// Reason carries any optional explanation supplied by the approver or host policy.
	Reason string
	state  json.RawMessage
}

// State decodes the state passed to RequestApproval into target.
func (r Resumption) State(target any) error {
	if len(r.state) == 0 {
		return fmt.Errorf("no approval state was stored")
	}
	return json.Unmarshal(r.state, target)
}

// suspension is the sentinel error RequestApproval returns.
type suspension struct {
	message string
	state   any
}

func (s *suspension) Error() string { return "approval requested: " + s.message }

type effect struct {
	DeferTask *deferTask `json:"defer_task,omitempty"`
}

type deferTask struct {
	Task  string `json:"task"`
	Input any    `json:"input"`
}
