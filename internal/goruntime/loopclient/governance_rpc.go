// Package loopclient defines LoopProtocol v1.1 reverse governance RPC types and dispatch helpers.
package loopclient

import (
	"context"

	"harnest.dev/harnest/internal/goruntime/contract"
)

// GovernanceCallbacks handles LoopProtocol v1.1 policy.* reverse RPCs for native external tool and model calls.
type GovernanceCallbacks interface {
	PolicyBeforeTool(ctx context.Context, req PolicyBeforeToolRequest) (PolicyBeforeToolReply, error)
	PolicyAfterTool(ctx context.Context, req PolicyAfterToolRequest) (PolicyAfterToolReply, error)
	PolicyBeforeModel(ctx context.Context, req PolicyBeforeModelRequest) (PolicyBeforeModelReply, error)
	PolicyAfterModel(ctx context.Context, req PolicyAfterModelRequest) (PolicyAfterModelReply, error)
}

// PolicyBeforeToolRequest carries metadata for an external tool call before execution.
type PolicyBeforeToolRequest struct {
	RunID     string             `json:"run_id"`
	SessionID string             `json:"session_id"`
	CallID    string             `json:"call_id,omitempty"`
	Framework string             `json:"framework,omitempty"`
	AgentName string             `json:"agent_name,omitempty"`
	Tool      string             `json:"tool"`
	Args      map[string]any     `json:"args,omitempty"`
	Principal contract.Principal `json:"principal,omitempty"`
}

// PolicyBeforeToolReply encodes allow, deny, or require_approval plus optional modified arguments.
type PolicyBeforeToolReply struct {
	Decision       string         `json:"decision"`
	Reason         string         `json:"reason,omitempty"`
	OnDeny         string         `json:"on_deny,omitempty"`
	ApprovalPrompt string         `json:"approval_prompt,omitempty"`
	ModifiedArgs   map[string]any `json:"modified_args,omitempty"`
}

// PolicyAfterToolRequest carries tool execution outputs for audit or redaction hooks.
type PolicyAfterToolRequest struct {
	RunID     string             `json:"run_id"`
	SessionID string             `json:"session_id"`
	CallID    string             `json:"call_id,omitempty"`
	Framework string             `json:"framework,omitempty"`
	AgentName string             `json:"agent_name,omitempty"`
	Tool      string             `json:"tool"`
	Args      map[string]any     `json:"args,omitempty"`
	Result    any                `json:"result,omitempty"`
	Error     string             `json:"error,omitempty"`
	Principal contract.Principal `json:"principal,omitempty"`
}

// PolicyAfterToolReply carries an optional rewritten result or drop directive.
type PolicyAfterToolReply struct {
	RewrittenResult any  `json:"rewritten_result,omitempty"`
	Drop            bool `json:"drop,omitempty"`
}

// PolicyBeforeModelRequest carries provider, model, and tool declarations before a model call.
type PolicyBeforeModelRequest struct {
	RunID     string             `json:"run_id"`
	SessionID string             `json:"session_id"`
	Framework string             `json:"framework,omitempty"`
	AgentName string             `json:"agent_name,omitempty"`
	Provider  string             `json:"provider,omitempty"`
	Model     string             `json:"model,omitempty"`
	Tools     []string           `json:"tools,omitempty"`
	Principal contract.Principal `json:"principal,omitempty"`
}

// PolicyBeforeModelReply returns allow or deny plus optional model override, hidden tools, and directives.
type PolicyBeforeModelReply struct {
	Decision         string   `json:"decision"`
	Reason           string   `json:"reason,omitempty"`
	ModelOverride    string   `json:"model_override,omitempty"`
	HideTools        []string `json:"hide_tools,omitempty"`
	SystemDirectives []string `json:"system_directives,omitempty"`
}

// PolicyAfterModelRequest carries reported token counts and model output text after a model call.
type PolicyAfterModelRequest struct {
	RunID        string             `json:"run_id"`
	SessionID    string             `json:"session_id"`
	Framework    string             `json:"framework,omitempty"`
	AgentName    string             `json:"agent_name,omitempty"`
	Provider     string             `json:"provider,omitempty"`
	Model        string             `json:"model,omitempty"`
	InputTokens  int                `json:"input_tokens,omitempty"`
	OutputTokens int                `json:"output_tokens,omitempty"`
	Text         string             `json:"text,omitempty"`
	Principal    contract.Principal `json:"principal,omitempty"`
}

// PolicyAfterModelReply returns allow or deny plus optional rewritten output text.
type PolicyAfterModelReply struct {
	Decision        string `json:"decision"`
	Reason          string `json:"reason,omitempty"`
	RewrittenOutput string `json:"rewritten_output,omitempty"`
}

// dispatchGovernanceCallback routes LoopProtocol v1.1 policy.* ops when cb implements GovernanceCallbacks.
func dispatchGovernanceCallback(ctx context.Context, cb contract.HarnessCallbacks, meta runMeta, op string, call map[string]any) (ReplyPayload, bool) {
	defOut, ok := defaultGovernanceOutput(op)
	if !ok {
		return ReplyPayload{}, false
	}
	gov, ok := cb.(GovernanceCallbacks)
	// Return permissive allow defaults cleanly when a standalone caller omits GovernanceCallbacks.
	if !ok || gov == nil {
		return ReplyPayload{OK: true, Output: defOut}, true
	}
	sessionID, err := effectiveSessionID(call, meta)
	if err != nil {
		return errorReply("forbidden", err.Error()), true
	}
	return invokeGovernanceOp(ctx, gov, meta, sessionID, op, call), true
}

// defaultGovernanceOutput returns the permissive reply payload for a policy.* op, or false for non-policy ops.
func defaultGovernanceOutput(op string) (any, bool) {
	switch op {
	case OpPolicyBeforeTool:
		return PolicyBeforeToolReply{Decision: "allow"}, true
	case OpPolicyAfterTool:
		return PolicyAfterToolReply{}, true
	case OpPolicyBeforeModel:
		return PolicyBeforeModelReply{Decision: "allow"}, true
	case OpPolicyAfterModel:
		return PolicyAfterModelReply{Decision: "allow"}, true
	default:
		return nil, false
	}
}

// invokeGovernanceOp decodes the dynamic call map and calls the corresponding GovernanceCallbacks method.
func invokeGovernanceOp(ctx context.Context, gov GovernanceCallbacks, meta runMeta, sessionID, op string, call map[string]any) ReplyPayload {
	var (
		out any
		err error
	)
	switch op {
	case OpPolicyBeforeTool:
		out, err = gov.PolicyBeforeTool(ctx, PolicyBeforeToolRequest{
			RunID: meta.RunID, SessionID: sessionID, CallID: stringField(call, "call_id"),
			Framework: stringField(call, "framework"), AgentName: stringField(call, "agent_name"),
			Tool: stringField(call, "tool"), Args: mapField(call, "args"), Principal: meta.Principal,
		})
	case OpPolicyAfterTool:
		out, err = gov.PolicyAfterTool(ctx, PolicyAfterToolRequest{
			RunID: meta.RunID, SessionID: sessionID, CallID: stringField(call, "call_id"),
			Framework: stringField(call, "framework"), AgentName: stringField(call, "agent_name"),
			Tool: stringField(call, "tool"), Args: mapField(call, "args"), Result: call["result"],
			Error: stringField(call, "error"), Principal: meta.Principal,
		})
	case OpPolicyBeforeModel:
		out, err = gov.PolicyBeforeModel(ctx, PolicyBeforeModelRequest{
			RunID: meta.RunID, SessionID: sessionID, Framework: stringField(call, "framework"),
			AgentName: stringField(call, "agent_name"), Provider: stringField(call, "provider"),
			Model: stringField(call, "model"), Tools: stringSliceField(call, "tools"), Principal: meta.Principal,
		})
	case OpPolicyAfterModel:
		out, err = gov.PolicyAfterModel(ctx, PolicyAfterModelRequest{
			RunID: meta.RunID, SessionID: sessionID, Framework: stringField(call, "framework"),
			AgentName: stringField(call, "agent_name"), Provider: stringField(call, "provider"),
			Model: stringField(call, "model"), InputTokens: intField(call, "input_tokens"),
			OutputTokens: intField(call, "output_tokens"), Text: stringField(call, "text"), Principal: meta.Principal,
		})
	}
	if err != nil {
		return errorReply("policy_error", err.Error())
	}
	return ReplyPayload{OK: true, Output: out}
}

// stringSliceField extracts string entries from a JSON array field.
func stringSliceField(m map[string]any, key string) []string {
	if typed, ok := m[key].([]string); ok {
		return typed
	}
	raw, ok := m[key].([]any)
	if !ok {
		return nil
	}
	out := make([]string, 0, len(raw))
	for _, item := range raw {
		if s, ok := item.(string); ok {
			out = append(out, s)
		}
	}
	return out
}

// intField extracts an integer count from a decoded JSON numeric field.
func intField(m map[string]any, key string) int {
	switch v := m[key].(type) {
	case int:
		return v
	case int64:
		return int(v)
	case float64:
		return int(v)
	default:
		return 0
	}
}
