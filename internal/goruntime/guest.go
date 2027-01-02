// Opens the root agent for an app that runs its own turns, such as an ADK or LangGraph app.
package goruntime

import (
	"context"
	"fmt"

	"harnest.dev/harnest/internal/goruntime/contract"
	"harnest.dev/harnest/internal/goruntime/loop"
)

// Guest is the root agent without its turn loop.
type Guest struct {
	*loop.Agent
	scope *agentContextRunnable
}

// Guest returns the root agent, whose instructions and tools another app can use.
func (r *Runtime) Guest() (*Guest, error) {
	if r.Document.Entrypoint.Kind != "agent" {
		return nil, fmt.Errorf("its root is a workflow, and only an agent has instructions and tools that another app can use")
	}
	scope, ok := r.Agents[r.Document.Entrypoint.ID].(*agentContextRunnable)
	if !ok {
		return nil, fmt.Errorf("it has no root agent")
	}
	agent, ok := scope.inner.(*loop.Agent)
	if !ok {
		return nil, fmt.Errorf("its root agent runs somewhere else")
	}
	return &Guest{Agent: agent, scope: scope}, nil
}

// CallTool runs one tool with the access that the root agent has in Harnest.
func (g *Guest) CallTool(ctx context.Context, req contract.ToolCallRequest) (contract.ToolCallResult, error) {
	ctx, err := g.scope.scopedContext(ctx, req.InvocationID, req.SessionID, req.Principal.UserID)
	if err != nil {
		return contract.ToolCallResult{}, err
	}
	return g.CallGuestTool(g.scope.unitContext(ctx, nil), req)
}
