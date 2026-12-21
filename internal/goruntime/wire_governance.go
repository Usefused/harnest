// Package goruntime wires pack governance evaluation, external loop outer middleware, and native tool governance.
package goruntime

import (
	"context"
	"errors"
	"fmt"
	"io"
	"strings"

	"harnest.dev/harnest/internal/agentir"
	"harnest.dev/harnest/internal/goruntime/contract"
	"harnest.dev/harnest/internal/goruntime/loop"
	"harnest.dev/harnest/internal/governance"
	features "harnest.dev/harnest/internal/nativefeatures"
)

// ExternalLoopFactory constructs an external loop runnable from an IR spec (used by tests and hosts).
// Returned runnables may also implement io.Closer and GovernanceHookReporter.
type ExternalLoopFactory func(ctx context.Context, id string, spec agentir.ExternalLoopSpec, cb contract.HarnessCallbacks) (contract.Runnable, error)

// GovernanceHookReporter is optionally implemented by external loops to advertise inner governance hooks.
type GovernanceHookReporter interface {
	GovernanceHooks() []string
}

// defaultExternalLoopStarter is registered by wire_external_loops.go only in builds that include loopclient.
var defaultExternalLoopStarter ExternalLoopFactory

// initGovernance initializes the declarative governance evaluator and default coverage label.
func (r *Runtime) initGovernance() {
	r.Governance = governance.NewEvaluator(r.Document.Runtime.Governance)
	r.GovernanceCoverage = governance.CoverageFull
}

// packPriorityHooks chains declarative governance, pack hook units, runtime-wide lifecycle hooks, and global hooks ahead of agent hooks.
func (r *Runtime) packPriorityHooks(globalHooks contract.HookExecutor) contract.HookExecutor {
	var packUnitHooks contract.HookExecutor
	if r.Document.Runtime.Governance != nil {
		packUnitHooks = r.buildAgentHookExecutor(r.Document.Runtime.Governance.Hooks)
	}
	var govEvalHooks contract.HookExecutor
	if r.Governance != nil {
		govEvalHooks = r.Governance.AsHookExecutor()
	}
	// Run app-wide runtime.hooks (authored in Python, TS/JS, Java, or YAML) after non-relaxable pack hooks and ahead of per-agent hooks.
	runtimeHooks := r.buildAgentHookExecutor(r.Document.Runtime.Hooks)
	return chainHookExecutors(govEvalHooks, packUnitHooks, runtimeHooks, globalHooks)
}

// initExternalLoops starts all declared stdio external loops and verifies required governance hook coverage.
func (r *Runtime) initExternalLoops(ctx context.Context, opts BuildOptions) error {
	if len(r.Document.ExternalLoops) == 0 {
		return nil
	}
	// Fail closed when a slim binary without ExternalLoops tries to run an external_loop document.
	if !features.ExternalLoops && opts.ExternalLoopFactory == nil {
		return fmt.Errorf("external loops are not linked in this slim executable")
	}
	factory := opts.ExternalLoopFactory
	if factory == nil {
		factory = defaultExternalLoopStarter
	}
	if factory == nil {
		return fmt.Errorf("external loop transport is not registered in this build")
	}
	for id, spec := range r.Document.ExternalLoops {
		client, err := factory(ctx, id, spec, r.Callbacks)
		if err != nil {
			return fmt.Errorf("init external loop %q: %w", id, err)
		}
		if closer, ok := client.(io.Closer); ok {
			r.extraClosers = append(r.extraClosers, closer)
		}
		if err := r.verifyExternalLoopCoverage(id, spec, client); err != nil {
			return err
		}
		r.ExternalLoops[id] = r.wrapExternalLoop(id, spec, client)
	}
	return nil
}

// verifyExternalLoopCoverage checks advertised governance_hooks and fails closed under strict enforcement.
func (r *Runtime) verifyExternalLoopCoverage(id string, spec agentir.ExternalLoopSpec, client contract.Runnable) error {
	var advertised []string
	if reporter, ok := client.(GovernanceHookReporter); ok {
		advertised = reporter.GovernanceHooks()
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

// wrapExternalLoop wraps an external loop with outer lifecycle hooks and OutputPolicy filtering.
func (r *Runtime) wrapExternalLoop(id string, spec agentir.ExternalLoopSpec, inner contract.Runnable) contract.Runnable {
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
	inner     contract.Runnable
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

// runHook dispatches a lifecycle or stream HookPhase with common external loop metadata.
func (g *governedExternalRunnable) runHook(
	ctx context.Context,
	phase string,
	req contract.RunRequest,
	payload map[string]any,
) (contract.HookResponse, error) {
	return g.rt.Hooks.RunPhase(ctx, contract.HookRequest{
		Phase:        phase,
		Framework:    g.framework,
		AgentName:    g.id,
		InvocationID: req.RunID,
		SessionID:    req.SessionID,
		Principal:    req.Principal,
		Payload:      payload,
	})
}

// runBeforeInvoke dispatches PhaseBeforeInvoke pack and global hooks before calling the external loop.
func (g *governedExternalRunnable) runBeforeInvoke(ctx context.Context, req contract.RunRequest) (contract.RunRequest, *contract.RunResult, error) {
	// Skip hook dispatch when neither pack nor agent hooks are configured.
	if g.rt.Hooks == nil {
		return req, nil, nil
	}
	resp, err := g.runHook(ctx, contract.PhaseBeforeInvoke, req, map[string]any{"input": req.Input})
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
	// Route failed turns through PhaseOnError instead of PhaseAfterInvoke.
	if err != nil || res.Status == contract.StatusFailed {
		msg := res.ErrorMessage
		if err != nil {
			msg = err.Error()
		}
		_, _ = g.runHook(ctx, contract.PhaseOnError, req, map[string]any{"error": msg})
		return res, err
	}
	resp, hookErr := g.runHook(ctx, contract.PhaseAfterInvoke, req, map[string]any{"text": res.Text, "output": res.Output})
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

// resolveExternalOutputPolicy resolves the effective output visibility policy for an external loop.
func (g *governedExternalRunnable) resolveExternalOutputPolicy() contract.OutputPolicy {
	// Prefer an explicit runtime output policy override when configured.
	if g.rt.outputPolicy != nil {
		return *g.rt.outputPolicy
	}
	// Otherwise resolve the pack governance output policy from the IR document.
	if g.rt.Document.Runtime.Governance != nil && g.rt.Document.Runtime.Governance.OutputPolicy != nil {
		if resolved := resolveOutputPolicy(nil, g.rt.Document.Runtime.Governance.OutputPolicy); resolved != nil {
			return *resolved
		}
	}
	return contract.DefaultOutputPolicy()
}

// wrapEmitter applies OutputPolicy suppression and PhaseOnEvent hooks to external loop stream events.
func (g *governedExternalRunnable) wrapEmitter(ctx context.Context, req contract.RunRequest, emit contract.EmitFunc) contract.EmitFunc {
	// Skip wrapper allocation when the caller did not request streaming events.
	if emit == nil {
		return nil
	}
	outPolicy := g.resolveExternalOutputPolicy()
	return func(ev contract.StreamEvent) {
		// Suppress stream events hidden by pack output policy before hooks or delivery.
		if isExternalEventSuppressed(ev.Type, outPolicy) {
			return
		}
		if g.rt.Hooks != nil {
			resp, err := g.runHook(ctx, contract.PhaseOnEvent, req, map[string]any{"type": ev.Type, "data": ev.Data})
			// Honor explicit event drops from custom on_event hooks.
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
