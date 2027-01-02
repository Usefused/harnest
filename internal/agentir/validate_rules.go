// Checks the rules in a compiled agent and the hooks that run around every turn.
package agentir

import (
	"fmt"
	"path"
	"strings"
)

// validateRuntimeRules checks spec.rules and the references to app-wide hooks.
func validateRuntimeRules(d *Document) error {
	if err := validateRuntimeHooks(d.Hooks, d.Runtime.Hooks); err != nil {
		return err
	}
	return d.Runtime.Rules.Validate()
}

// Validate reports rules that could never match or cannot be applied.
func (r *RulesSpec) Validate() error {
	if r == nil {
		return nil
	}
	if err := validateToolRules(r.Tools); err != nil {
		return err
	}
	return validateModelRules(r.Models)
}

// validateToolRules checks tool names, and what happens after a refusal.
func validateToolRules(spec *ToolRulesSpec) error {
	if spec == nil {
		return nil
	}
	if err := validateNames("rules.tools.allow", spec.Allow); err != nil {
		return err
	}
	for label, list := range map[string][]ToolRule{"deny": spec.Deny, "requireApproval": spec.RequireApproval} {
		for i, rule := range list {
			if err := validateToolRule(fmt.Sprintf("rules.tools.%s[%d]", label, i), rule); err != nil {
				return err
			}
		}
	}
	return nil
}

// validateToolRule requires at least one tool and a known refusal behavior.
func validateToolRule(label string, rule ToolRule) error {
	if len(rule.Tools) == 0 {
		return fmt.Errorf("%s needs at least one tool", label)
	}
	switch rule.OnDeny {
	case "", "tell_model", "end_run":
		return validateNames(label+".tools", rule.Tools)
	default:
		return fmt.Errorf("%s.onDeny is %q, but must be tell_model or end_run", label, rule.OnDeny)
	}
}

// validateModelRules checks names and requires a positive token budget.
func validateModelRules(spec *ModelRulesSpec) error {
	if spec == nil {
		return nil
	}
	if err := validateNames("rules.models.allowedProviders", spec.AllowedProviders); err != nil {
		return err
	}
	if err := validateNames("rules.models.allowedModels", spec.AllowedModels); err != nil {
		return err
	}
	if spec.TokenBudget == nil {
		return nil
	}
	budget := *spec.TokenBudget
	for name, limit := range map[string]*int{"maxInputTokens": budget.MaxInputTokens, "maxOutputTokens": budget.MaxOutputTokens, "maxTotalTokens": budget.MaxTotalTokens} {
		if limit != nil && *limit <= 0 {
			return fmt.Errorf("rules.models.tokenBudget.%s must be more than 0", name)
		}
	}
	return nil
}

// validateNames rejects empty names and broken patterns.
func validateNames(label string, patterns []string) error {
	for i, pattern := range patterns {
		if strings.TrimSpace(pattern) == "" {
			return fmt.Errorf("%s[%d] is empty", label, i)
		}
		if _, err := path.Match(pattern, "tool"); err != nil {
			return fmt.Errorf("%s[%d]: %q is not a valid pattern", label, i, pattern)
		}
	}
	return nil
}

// validateRuntimeHooks checks that every app-wide hook exists.
func validateRuntimeHooks(units map[string]HookUnitSpec, hooks map[string]HookList) error {
	for phase, refs := range hooks {
		if strings.TrimSpace(phase) == "" {
			return fmt.Errorf("runtime.hooks: phase name must be non-empty")
		}
		for _, ref := range refs {
			if _, ok := units[ref.Unit]; !ok {
				return fmt.Errorf("runtime.hooks.%s references unknown hook unit %q", phase, ref.Unit)
			}
		}
	}
	return nil
}
