//go:build !harnest_slim || harnest_ExternalLoops

// Package goruntime binds the optional stdio LoopProtocol v1.1 external loop transport and reverse policy.* RPCs.
package goruntime

import (
	"context"

	"harnest.dev/harnest/internal/agentir"
	"harnest.dev/harnest/internal/goruntime/contract"
	"harnest.dev/harnest/internal/goruntime/loopclient"
	"harnest.dev/harnest/internal/governance"
)

// init registers the stdio external loop launcher only in builds that include ExternalLoops.
func init() {
	defaultExternalLoopStarter = func(
		ctx context.Context,
		_ string,
		spec agentir.ExternalLoopSpec,
		cb contract.HarnessCallbacks,
	) (contract.Runnable, error) {
		return loopclient.NewExternalLoop(ctx, spec, cb)
	}
}

// runPolicyPhase executes a runtime HookPhase when hooks are configured, returning active=false when none exist.
func (w *wiredCallbacks) runPolicyPhase(
	ctx context.Context,
	req contract.HookRequest,
) (resp contract.HookResponse, active bool, rtErr error, hookErr error) {
	rt, err := w.runtime()
	if err != nil {
		return contract.HookResponse{}, false, err, nil
	}
	// Short-circuit cleanly when neither pack nor global hooks are installed.
	if rt.Hooks == nil {
		return contract.HookResponse{}, false, nil, nil
	}
	out, err := rt.Hooks.RunPhase(ctx, req)
	return out, true, nil, err
}

// PolicyBeforeTool evaluates declarative governance and pack Go/WASM/Python before_tool hooks for external loops.
func (w *wiredCallbacks) PolicyBeforeTool(ctx context.Context, req loopclient.PolicyBeforeToolRequest) (loopclient.PolicyBeforeToolReply, error) {
	resp, active, rtErr, hookErr := w.runPolicyPhase(ctx, contract.HookRequest{
		Phase:        contract.PhaseBeforeTool,
		Framework:    req.Framework,
		AgentName:    req.AgentName,
		InvocationID: req.RunID,
		SessionID:    req.SessionID,
		CallID:       req.CallID,
		Principal:    req.Principal,
		Payload:      map[string]any{"tool": req.Tool, "name": req.Tool, "args": req.Args},
	})
	if rtErr != nil {
		return loopclient.PolicyBeforeToolReply{}, rtErr
	}
	if !active {
		return loopclient.PolicyBeforeToolReply{Decision: governance.DecisionAllow}, nil
	}
	// Convert hook execution failures into structured tell_model denials instead of transport errors.
	if hookErr != nil {
		return loopclient.PolicyBeforeToolReply{Decision: governance.DecisionDeny, Reason: hookErr.Error(), OnDeny: "tell_model"}, nil
	}
	return hookResponseToBeforeToolReply(resp), nil
}

// hookResponseToBeforeToolReply translates a chained HookResponse into a LoopProtocol policy.before_tool reply.
func hookResponseToBeforeToolReply(resp contract.HookResponse) loopclient.PolicyBeforeToolReply {
	onDeny := "tell_model"
	if v, ok := resp.Payload["on_deny"].(string); ok && v != "" {
		onDeny = v
	}
	// Any hook error denies the tool call immediately.
	if resp.Error != "" {
		return loopclient.PolicyBeforeToolReply{Decision: governance.DecisionDeny, Reason: resp.Error, OnDeny: onDeny}
	}
	if dec, ok := resp.Payload["governance_decision"].(string); ok && dec != "" && dec != governance.DecisionAllow {
		prompt, _ := resp.Payload["approval_prompt"].(string)
		return loopclient.PolicyBeforeToolReply{Decision: dec, ApprovalPrompt: prompt, OnDeny: onDeny}
	}
	modified, _ := resp.Payload["modified_args"].(map[string]any)
	return loopclient.PolicyBeforeToolReply{Decision: governance.DecisionAllow, ModifiedArgs: modified}
}

// PolicyAfterTool runs pack Go/WASM/Python after_tool hooks for external tool audit and redaction.
func (w *wiredCallbacks) PolicyAfterTool(ctx context.Context, req loopclient.PolicyAfterToolRequest) (loopclient.PolicyAfterToolReply, error) {
	resp, active, rtErr, hookErr := w.runPolicyPhase(ctx, contract.HookRequest{
		Phase:        contract.PhaseAfterTool,
		Framework:    req.Framework,
		AgentName:    req.AgentName,
		InvocationID: req.RunID,
		SessionID:    req.SessionID,
		CallID:       req.CallID,
		Principal:    req.Principal,
		Payload:      map[string]any{"tool": req.Tool, "name": req.Tool, "args": req.Args, "result": req.Result, "error": req.Error},
	})
	if rtErr != nil || !active || hookErr != nil {
		return loopclient.PolicyAfterToolReply{}, firstErr(rtErr, hookErr)
	}
	out := loopclient.PolicyAfterToolReply{Drop: resp.DropEvent, RewrittenResult: resp.RewrittenOutput}
	// Support legacy payload-level rewritten_result when RewrittenOutput was not set directly.
	if out.RewrittenResult == nil {
		out.RewrittenResult = resp.Payload["rewritten_result"]
	}
	return out, nil
}

// PolicyBeforeModel evaluates model allowlists, token budgets, hidden tools, and pack before_model hooks.
func (w *wiredCallbacks) PolicyBeforeModel(ctx context.Context, req loopclient.PolicyBeforeModelRequest) (loopclient.PolicyBeforeModelReply, error) {
	resp, active, rtErr, hookErr := w.runPolicyPhase(ctx, contract.HookRequest{
		Phase:        contract.PhaseBeforeModel,
		Framework:    req.Framework,
		AgentName:    req.AgentName,
		InvocationID: req.RunID,
		SessionID:    req.SessionID,
		Principal:    req.Principal,
		Payload:      map[string]any{"provider": req.Provider, "model": req.Model, "tools": req.Tools},
	})
	if rtErr != nil || !active {
		return loopclient.PolicyBeforeModelReply{Decision: governance.DecisionAllow}, rtErr
	}
	if reason := policyDenyReason(resp, hookErr); reason != "" {
		return loopclient.PolicyBeforeModelReply{Decision: governance.DecisionDeny, Reason: reason}, nil
	}
	return loopclient.PolicyBeforeModelReply{
		Decision:         governance.DecisionAllow,
		ModelOverride:    resp.ModelOverride,
		HideTools:        resp.HideTools,
		SystemDirectives: resp.SystemDirectives,
	}, nil
}

// PolicyAfterModel records token usage, checks hard token ceilings, and runs pack after_model hooks.
func (w *wiredCallbacks) PolicyAfterModel(ctx context.Context, req loopclient.PolicyAfterModelRequest) (loopclient.PolicyAfterModelReply, error) {
	resp, active, rtErr, hookErr := w.runPolicyPhase(ctx, contract.HookRequest{
		Phase:        contract.PhaseAfterModel,
		Framework:    req.Framework,
		AgentName:    req.AgentName,
		InvocationID: req.RunID,
		SessionID:    req.SessionID,
		Principal:    req.Principal,
		Payload: map[string]any{
			"provider":      req.Provider,
			"model":         req.Model,
			"input_tokens":  req.InputTokens,
			"output_tokens": req.OutputTokens,
			"text":          req.Text,
		},
	})
	if rtErr != nil || !active {
		return loopclient.PolicyAfterModelReply{Decision: governance.DecisionAllow}, rtErr
	}
	if reason := policyDenyReason(resp, hookErr); reason != "" {
		return loopclient.PolicyAfterModelReply{Decision: governance.DecisionDeny, Reason: reason}, nil
	}
	rewritten, _ := resp.RewrittenOutput.(string)
	return loopclient.PolicyAfterModelReply{Decision: governance.DecisionAllow, RewrittenOutput: rewritten}, nil
}

// policyDenyReason extracts a denial reason from either a hook execution error or HookResponse.Error.
func policyDenyReason(resp contract.HookResponse, err error) string {
	if err != nil {
		return err.Error()
	}
	return resp.Error
}

// firstErr returns the first non-nil error in errs.
func firstErr(errs ...error) error {
	for _, err := range errs {
		if err != nil {
			return err
		}
	}
	return nil
}
