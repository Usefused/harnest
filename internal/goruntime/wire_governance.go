// Package goruntime wires pack governance evaluation and native tool governance rules.
package goruntime

import (
	"harnest.dev/harnest/internal/agentir"
	"harnest.dev/harnest/internal/goruntime/contract"
	"harnest.dev/harnest/internal/goruntime/loop"
	"harnest.dev/harnest/internal/governance"
)

// initGovernance initializes the declarative governance evaluator and default coverage label.
func (r *Runtime) initGovernance() {
	r.Governance = governance.NewEvaluator(r.Document.Runtime.Governance)
	r.GovernanceCoverage = governance.CoverageFull
}

// packPriorityHooks chains declarative governance, pack hook units, runtime-wide lifecycle hooks, and global hooks ahead of agent hooks.
func (r *Runtime) packPriorityHooks(globalHooks contract.HookExecutor) contract.HookExecutor {
	var packUnitHooks contract.HookExecutor
	// Bind non-relaxable pack hook units when governance metadata is attached.
	if r.Document.Runtime.Governance != nil {
		packUnitHooks = r.buildAgentHookExecutor(r.Document.Runtime.Governance.Hooks)
	}
	var govEvalHooks contract.HookExecutor
	// Run declarative governance checks before pack, runtime, or agent hooks.
	if r.Governance != nil {
		govEvalHooks = r.Governance.AsHookExecutor()
	}
	// Run app-wide runtime.hooks (authored in Python, TS/JS, Java, or YAML) after non-relaxable pack hooks and ahead of per-agent hooks.
	runtimeHooks := r.buildAgentHookExecutor(r.Document.Runtime.Hooks)
	return chainHookExecutors(govEvalHooks, packUnitHooks, runtimeHooks, globalHooks)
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

// governanceFrameworkLabel reports the active runtime framework for /agent discovery metadata.
func (r *Runtime) governanceFrameworkLabel() string {
	return "harnest"
}
