// Applies the rules from config.yaml to the agent's tools and lifecycle.
package goruntime

import (
	"harnest.dev/harnest/internal/agentir"
	"harnest.dev/harnest/internal/goruntime/contract"
	"harnest.dev/harnest/internal/goruntime/loop"
	"harnest.dev/harnest/internal/rules"
)

// sharedHooks returns what runs around every agent's turn: the rules, attached pack hooks, app-wide hooks, then host hooks.
func (r *Runtime) sharedHooks(globalHooks contract.HookExecutor) contract.HookExecutor {
	return chainHookExecutors(r.Rules.AsHookExecutor(), r.packHooks, r.buildAgentHookExecutor(r.Document.Runtime.Hooks), globalHooks)
}

// applyToolRules removes blocked tools and adds the required approvals.
func (r *Runtime) applyToolRules(bindings map[string]loop.ToolBinding) {
	for name, b := range bindings {
		dec := r.Rules.CheckTool(name)
		// The model never sees a blocked tool.
		if dec.Decision == rules.DecisionDeny {
			delete(bindings, name)
			continue
		}
		if dec.Decision == rules.DecisionRequireApproval {
			opts := &agentir.ToolOptionsSpec{}
			if b.Options != nil {
				cp := *b.Options
				opts = &cp
			}
			opts.Approval = &agentir.ApprovalSpec{Required: true, Message: &dec.ApprovalPrompt, OnDeny: &dec.OnDeny}
			opts.OnDeny = &dec.OnDeny
			b.Options = opts
			bindings[name] = b
		}
	}
}
