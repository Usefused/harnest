// Cross-agent invocation interfaces and context accessors (AgentInvoker, AgentResponse) for GoAppBridge.
package goappbridge

import "context"

// AgentResponse carries the output, state delta, and metadata returned by an AgentInvoker call.
type AgentResponse struct {
	AgentName  string         `json:"agent_name,omitempty"`
	SessionID  string         `json:"session_id,omitempty"`
	Text       string         `json:"text,omitempty"`
	Output     any            `json:"output,omitempty"`
	StateDelta map[string]any `json:"state_delta,omitempty"`
	Metadata   map[string]any `json:"metadata,omitempty"`
}

// AgentInvoker invokes a named peer or subagent inside the active runtime context.
type AgentInvoker interface {
	Invoke(ctx context.Context, agentName string, input any, state map[string]any) (AgentResponse, error)
}

// agentInvokerContextKey is the unexported context key carrying the active AgentInvoker.
type agentInvokerContextKey struct{}

// WithAgentInvoker returns a derived context carrying inv for downstream hooks or tools.
func WithAgentInvoker(ctx context.Context, inv AgentInvoker) context.Context {
	return context.WithValue(ctx, agentInvokerContextKey{}, inv)
}

// AgentInvokerFromContext retrieves the active AgentInvoker from ctx, or nil when absent.
func AgentInvokerFromContext(ctx context.Context) AgentInvoker {
	// Guard against nil contexts in unit tests or background tasks.
	if ctx == nil {
		return nil
	}
	inv, _ := ctx.Value(agentInvokerContextKey{}).(AgentInvoker)
	return inv
}
