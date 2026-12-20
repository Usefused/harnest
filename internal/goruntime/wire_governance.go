// Package goruntime wires pack governance evaluation, external loop startup, outer invocation middleware, and policy.* reverse RPCs.
package goruntime

import (
	"context"
	"errors"
	"fmt"
	"strings"

	"harnest.dev/harnest/internal/agentir"
	"harnest.dev/harnest/internal/goruntime/contract"
	"harnest.dev/harnest/internal/goruntime/loop"
	"harnest.dev/harnest/internal/goruntime/loopclient"
	"harnest.dev/harnest/internal/governance"
)

// ExternalLoopFactory constructs an initialized ExternalLoop runnable from an IR spec (used by tests and hosts).
type ExternalLoopFactory func(ctx context.Context, id string, spec agentir.ExternalLoopSpec, cb contract.HarnessCallbacks) (loopclient.ExternalLoop, error)

// initGovernance initializes the declarative governance evaluator and default coverage label.
func (r *Runtime) initGovernance() {
	r.Governance = governance.NewEvaluator(r.Document.Runtime.Governance)
	r.GovernanceCoverage = governance.CoverageFull
}

// packPriorityHooks chains declarative governance, pack hook units, and global hooks ahead of agent hooks.
func (r *Runtime) packPriorityHooks(globalHooks contract.HookExecutor) contract.HookExecutor {
	var packUnitHooks contract.HookExecutor
	if r.Document.Runtime.Governance != nil {
		packUnitHooks = r.buildAgentHookExecutor(r.Document.Runtime.Governance.Hooks)
	}
	var govEvalHooks contract.HookExecutor
	if r.Governance != nil {
		govEvalHooks = r.Governance.AsHookExecutor()
	}
	return chainHookExecutors(govEvalHooks, packUnitHooks, globalHooks)
}

// initExternalLoops starts all declared stdio external loops and verifies required governance hook coverage.
func (r *Runtime) initExternalLoops(ctx context.Context, opts BuildOptions) error {
	if len(r.Document.ExternalLoops) == 0 {
		return nil
	}
	factory := opts.ExternalLoopFactory
	if factory == nil {
		factory = defaultExternalLoopFactory
	}
	for id, spec := range r.Document.ExternalLoops {
		client, err := factory(ctx, id, spec, r.Callbacks)
		if err != nil {
			return fmt.Errorf("init external loop %q: %w", id, err)
		}
		r.extraClosers = append(r.extraClosers, client)
		if err := r.verifyExternalLoopCoverage(id, spec, client); err != nil {
			return err
		}
		r.ExternalLoops[id] = r.wrapExternalLoop(id, spec, client)
	}
	return nil
}

// defaultExternalLoopFactory spawns a real stdio LoopProtocol v1.1 external loop process.
func defaultExternalLoopFactory(
	ctx context.Context,
	_ string,
	spec agentir.ExternalLoopSpec,
	cb contract.HarnessCallbacks,
) (loopclient.ExternalLoop, error) {
	return loopclient.NewExternalLoop(ctx, spec, cb)
}

// verifyExternalLoopCoverage checks advertised governance_hooks and fails closed under strict enforcement.
func (r *Runtime) verifyExternalLoopCoverage(id string, spec agentir.ExternalLoopSpec, client loopclient.ExternalLoop) error {
	var advertised []string
	if info := client.Info(); info != nil {
		advertised = info.Capabilities.GovernanceHooks
	}
	report := r.Governance.CheckCoverage(advertised)
	if r.Document.Entrypoint.Kind == "external_loop" && r.Document.Entrypoint.ID == id {
		r.GovernanceCoverage = report.Level
	}
	// Fail startup in strict mode whenever required inner hooks are not supported by the wrapper.
	if report.Err != nil {
		return fmt.Errorf("external loop %q (%s): %w", id, spec.Framework, report.Err)
	}
	return nil
}

// wrapExternalLoop wraps an external loop with outer lifecycle hooks, OutputPolicy filtering, and telemetry spans.
func (r *Runtime) wrapExternalLoop(id string, spec agentir.ExternalLoopSpec, inner loopclient.ExternalLoop) contract.Runnable {
	return &governedExternalRunnable{
		rt:        r,
		id:        id,
		framework: firstNonEmptyStr(spec.Framework, "custom"),
		inner:     inner,
	}
}

type governedExternalRunnable struct {
	rt        *Runtime
	id        string
	framework string
	inner     loopclient.ExternalLoop
}

// Run executes outer before_invoke/after_invoke/on_error hooks and OutputPolicy filtering around an external loop turn.
func (g *governedExternalRunnable) Run(ctx context.Context, req contract.RunRequest, emit contract.EmitFunc) (contract.RunResult, error) {
	req, shortCircuit, err := g.runBeforeInvoke(ctx, req)
	if err != nil {
		return contract.RunResult{Status: contract.StatusFailed, ErrorMessage: err.Error()}, err
	}
	if shortCircuit != nil {
		return *shortCircuit, nil
	}
	filteredEmit := g.wrapEmitter(ctx, req, emit)
	res, err := g.inner.Run(ctx, req, filteredEmit)
	return g.finishTurn(ctx, req, res, err)
}

// Resume forwards resume requests to the backing external loop while keeping OutputPolicy and hook filtering active.
func (g *governedExternalRunnable) Resume(ctx context.Context, req contract.ResumeRequest, emit contract.EmitFunc) (contract.RunResult, error) {
	runReq := contract.RunRequest{RunID: req.RunID, SessionID: req.SessionID, Principal: req.Principal}
	filteredEmit := g.wrapEmitter(ctx, runReq, emit)
	res, err := g.inner.Resume(ctx, req, filteredEmit)
	return g.finishTurn(ctx, runReq, res, err)
}

// runBeforeInvoke dispatches PhaseBeforeInvoke pack and global hooks before calling the external loop.
func (g *governedExternalRunnable) runBeforeInvoke(ctx context.Context, req contract.RunRequest) (contract.RunRequest, *contract.RunResult, error) {
	if g.rt.Hooks == nil {
		return req, nil, nil
	}
	resp, err := g.rt.Hooks.RunPhase(ctx, contract.HookRequest{
		Phase:        contract.PhaseBeforeInvoke,
		Framework:    g.framework,
		AgentName:    g.id,
		InvocationID: req.RunID,
		SessionID:    req.SessionID,
		Principal:    req.Principal,
		Payload:      map[string]any{"input": req.Input},
	})
	if err != nil {
		return req, nil, err
	}
	if resp.Error != "" {
		return req, nil, errors.New(resp.Error)
	}
	if resp.ShortCircuitText != nil {
		res := contract.RunResult{Status: contract.StatusDone, Text: *resp.ShortCircuitText}
		return req, &res, nil
	}
	if resp.RewrittenInput != nil {
		req.Input = resp.RewrittenInput
	}
	return req, nil, nil
}

// finishTurn dispatches PhaseOnError or PhaseAfterInvoke hooks after an external loop turn terminates.
func (g *governedExternalRunnable) finishTurn(ctx context.Context, req contract.RunRequest, res contract.RunResult, err error) (contract.RunResult, error) {
	if g.rt.Hooks == nil {
		return res, err
	}
	if err != nil || res.Status == contract.StatusFailed {
		msg := res.ErrorMessage
		if err != nil {
			msg = err.Error()
		}
		_, _ = g.rt.Hooks.RunPhase(ctx, contract.HookRequest{
			Phase:        contract.PhaseOnError,
			Framework:    g.framework,
			AgentName:    g.id,
			InvocationID: req.RunID,
			SessionID:    req.SessionID,
			Principal:    req.Principal,
			Payload:      map[string]any{"error": msg},
		})
		return res, err
	}
	resp, hookErr := g.rt.Hooks.RunPhase(ctx, contract.HookRequest{
		Phase:        contract.PhaseAfterInvoke,
		Framework:    g.framework,
		AgentName:    g.id,
		InvocationID: req.RunID,
		SessionID:    req.SessionID,
		Principal:    req.Principal,
		Payload:      map[string]any{"text": res.Text, "output": res.Output},
	})
	if hookErr != nil {
		return res, hookErr
	}
	if resp.Error != "" {
		return contract.RunResult{Status: contract.StatusFailed, ErrorMessage: resp.Error}, errors.New(resp.Error)
	}
	if resp.RewrittenOutput != nil {
		if s, ok := resp.RewrittenOutput.(string); ok {
			res.Text = s
		}
		res.Output = resp.RewrittenOutput
	}
	return res, nil
}

// wrapEmitter applies OutputPolicy suppression and PhaseOnEvent hooks to external loop stream events.
func (g *governedExternalRunnable) wrapEmitter(ctx context.Context, req contract.RunRequest, emit contract.EmitFunc) contract.EmitFunc {
	if emit == nil {
		return nil
	}
	var outPolicy contract.OutputPolicy
	if g.rt.outputPolicy != nil {
		outPolicy = *g.rt.outputPolicy
	} else if resolved := resolveOutputPolicy(nil, g.rt.Document.Runtime.Governance.OutputPolicy); resolved != nil {
		// Apply compiled pack OutputPolicy floor directly when BuildOptions omitted an explicit override.
		outPolicy = *resolved
	} else {
		outPolicy = contract.DefaultOutputPolicy()
	}
	return func(ev contract.StreamEvent) {
		if isExternalEventSuppressed(ev.Type, outPolicy) {
			return
		}
		if g.rt.Hooks != nil {
			resp, err := g.rt.Hooks.RunPhase(ctx, contract.HookRequest{
				Phase:        contract.PhaseOnEvent,
				Framework:    g.framework,
				AgentName:    g.id,
				InvocationID: req.RunID,
				SessionID:    req.SessionID,
				Principal:    req.Principal,
				Payload:      map[string]any{"type": ev.Type, "data": ev.Data},
			})
			if errors.Is(err, contract.ErrDropEvent) || resp.DropEvent {
				return
			}
			if updated, ok := resp.Payload["data"].(map[string]any); ok {
				ev.Data = updated
			}
		}
		emit(ev)
	}
}

// isExternalEventSuppressed enforces pack OutputPolicy visibility rules on streamed external loop events.
func isExternalEventSuppressed(evType string, pol contract.OutputPolicy) bool {
	if evType == "reasoning.delta" && !pol.Thinking {
		return true
	}
	if (evType == "tool.call" || evType == "tool.result") && !pol.ToolActivity {
		return true
	}
	if strings.HasPrefix(evType, "subagent.") && !pol.SubagentMessages {
		return true
	}
	return false
}

// applyToolGovernanceToBindings enforces declarative pack deny/approval rules on native loop.Agent tool bindings.
func (r *Runtime) applyToolGovernanceToBindings(bindings map[string]loop.ToolBinding) {
	if r.Governance == nil {
		return
	}
	for name, b := range bindings {
		dec := r.Governance.CheckTool(name)
		// Remove statically denied tools so native agents never expose or invoke them.
		if dec.Decision == governance.DecisionDeny {
			delete(bindings, name)
			continue
		}
		if dec.Decision == governance.DecisionRequireApproval {
			opts := &agentir.ToolOptionsSpec{}
			if b.Options != nil {
				cp := *b.Options
				opts = &cp
			}
			prompt := dec.ApprovalPrompt
			onDeny := dec.OnDeny
			opts.Approval = &agentir.ApprovalSpec{Required: true, Message: &prompt, OnDeny: &onDeny}
			if onDeny != "" {
				opts.OnDeny = &onDeny
			}
			b.Options = opts
			bindings[name] = b
		}
	}
}

// governanceFrameworkLabel reports the active entrypoint framework for /agent discovery metadata.
func (r *Runtime) governanceFrameworkLabel() string {
	if r.Document.Entrypoint.Kind == "external_loop" {
		if spec, ok := r.Document.ExternalLoops[r.Document.Entrypoint.ID]; ok && spec.Framework != "" {
			return spec.Framework
		}
	}
	return "harnest"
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
