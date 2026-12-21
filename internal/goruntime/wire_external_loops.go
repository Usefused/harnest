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

// PolicyBeforeTool evaluates declarative governance and pack Go/WASM/Python before_tool hooks for external loops.
func (w *wiredCallbacks) PolicyBeforeTool(ctx context.Context, req loopclient.PolicyBeforeToolRequest) (loopclient.PolicyBeforeToolReply, error) {
	rt, err := w.runtime()
	if err != nil {
		return loopclient.PolicyBeforeToolReply{}, err
	}
	if rt.Hooks == nil {
		return loopclient.PolicyBeforeToolReply{Decision: governance.DecisionAllow}, nil
	}
	resp, err := rt.Hooks.RunPhase(ctx, contract.HookRequest{
		Phase:        contract.PhaseBeforeTool,
		Framework:    req.Framework,
		AgentName:    req.AgentName,
		InvocationID: req.RunID,
		SessionID:    req.SessionID,
		CallID:       req.CallID,
		Principal:    req.Principal,
		Payload:      map[string]any{"tool": req.Tool, "name": req.Tool, "args": req.Args},
	})
	if err != nil {
		return loopclient.PolicyBeforeToolReply{Decision: governance.DecisionDeny, Reason: err.Error(), OnDeny: "tell_model"}, nil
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
	var modified map[string]any
	if m, ok := resp.Payload["modified_args"].(map[string]any); ok {
		modified = m
	}
	return loopclient.PolicyBeforeToolReply{Decision: governance.DecisionAllow, ModifiedArgs: modified}
}

// PolicyAfterTool runs pack Go/WASM/Python after_tool hooks for external tool audit and redaction.
func (w *wiredCallbacks) PolicyAfterTool(ctx context.Context, req loopclient.PolicyAfterToolRequest) (loopclient.PolicyAfterToolReply, error) {
	rt, err := w.runtime()
	if err != nil {
		return loopclient.PolicyAfterToolReply{}, err
	}
	if rt.Hooks == nil {
		return loopclient.PolicyAfterToolReply{}, nil
	}
	resp, err := rt.Hooks.RunPhase(ctx, contract.HookRequest{
		Phase:        contract.PhaseAfterTool,
		Framework:    req.Framework,
		AgentName:    req.AgentName,
		InvocationID: req.RunID,
		SessionID:    req.SessionID,
		CallID:       req.CallID,
		Principal:    req.Principal,
		Payload:      map[string]any{"tool": req.Tool, "name": req.Tool, "args": req.Args, "result": req.Result, "error": req.Error},
	})
	if err != nil {
		return loopclient.PolicyAfterToolReply{}, err
	}
	out := loopclient.PolicyAfterToolReply{Drop: resp.DropEvent}
	if resp.RewrittenOutput != nil {
		out.RewrittenResult = resp.RewrittenOutput
	} else if v, ok := resp.Payload["rewritten_result"]; ok {
		out.RewrittenResult = v
	}
	return out, nil
}

// PolicyBeforeModel evaluates model allowlists, token budgets, hidden tools, and pack before_model hooks.
func (w *wiredCallbacks) PolicyBeforeModel(ctx context.Context, req loopclient.PolicyBeforeModelRequest) (loopclient.PolicyBeforeModelReply, error) {
	rt, err := w.runtime()
	if err != nil {
		return loopclient.PolicyBeforeModelReply{}, err
	}
	if rt.Hooks == nil {
		return loopclient.PolicyBeforeModelReply{Decision: governance.DecisionAllow}, nil
	}
	resp, err := rt.Hooks.RunPhase(ctx, contract.HookRequest{
		Phase:        contract.PhaseBeforeModel,
		Framework:    req.Framework,
		AgentName:    req.AgentName,
		InvocationID: req.RunID,
		SessionID:    req.SessionID,
		Principal:    req.Principal,
		Payload:      map[string]any{"provider": req.Provider, "model": req.Model, "tools": req.Tools},
	})
	if err != nil {
		return loopclient.PolicyBeforeModelReply{Decision: governance.DecisionDeny, Reason: err.Error()}, nil
	}
	if resp.Error != "" {
		return loopclient.PolicyBeforeModelReply{Decision: governance.DecisionDeny, Reason: resp.Error}, nil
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
	rt, err := w.runtime()
	if err != nil {
		return loopclient.PolicyAfterModelReply{}, err
	}
	if rt.Hooks == nil {
		return loopclient.PolicyAfterModelReply{Decision: governance.DecisionAllow}, nil
	}
	resp, err := rt.Hooks.RunPhase(ctx, contract.HookRequest{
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
	if err != nil {
		return loopclient.PolicyAfterModelReply{Decision: governance.DecisionDeny, Reason: err.Error()}, nil
	}
	if resp.Error != "" {
		return loopclient.PolicyAfterModelReply{Decision: governance.DecisionDeny, Reason: resp.Error}, nil
	}
	out := loopclient.PolicyAfterModelReply{Decision: governance.DecisionAllow}
	if s, ok := resp.RewrittenOutput.(string); ok {
		out.RewrittenOutput = s
	}
	return out, nil
}
