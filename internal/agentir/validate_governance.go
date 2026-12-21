// Package agentir validates external_loop declarations and compiled pack governance policies.
package agentir

import (
	"fmt"
	"path"
	"strings"
)

// validateExternalLoopsDeep validates every declared external loop transport, framework, and identity field.
func validateExternalLoopsDeep(loops map[string]ExternalLoopSpec) error {
	for id, spec := range loops {
		if err := validateExternalLoopSpec(id, spec); err != nil {
			return err
		}
	}
	return nil
}

// validateExternalLoopSpec enforces stdio-only transport and valid framework identifiers on one external loop.
func validateExternalLoopSpec(id string, spec ExternalLoopSpec) error {
	// Require non-empty name for discovery, logging, and telemetry attribution.
	if strings.TrimSpace(spec.Name) == "" {
		return fmt.Errorf("externalLoop %q: name must be non-empty", id)
	}
	// Restrict framework identifiers to supported wrappers or explicit custom loops.
	switch strings.ToLower(strings.TrimSpace(spec.Framework)) {
	case "adk", "langgraph", "custom":
	default:
		return fmt.Errorf("externalLoop %q: unsupported framework %q", id, spec.Framework)
	}
	// Enforce stdio-only external loop transport in this runtime version.
	if strings.TrimSpace(spec.Transport.Kind) != "stdio" {
		return fmt.Errorf("externalLoop %q: unsupported transport.kind %q (expected %q)", id, spec.Transport.Kind, "stdio")
	}
	// Require a non-empty executable command for stdio spawning.
	if len(spec.Transport.Command) == 0 || strings.TrimSpace(spec.Transport.Command[0]) == "" {
		return fmt.Errorf("externalLoop %q: transport.command must be non-empty", id)
	}
	return nil
}

// validateGovernanceRuntime validates compiled pack governance rules and hook unit cross-references.
func validateGovernanceRuntime(d *Document) error {
	gov := d.Runtime.Governance
	// Validate app-wide runtime.hooks references even when no pack governance policy is attached.
	if err := validateGovernanceHookRefs(d.Hooks, d.Runtime.Hooks); err != nil {
		return err
	}
	// Skip governance validation when no pack governance policy is attached.
	if gov == nil {
		return nil
	}
	// Restrict enforcement modes to strict or warn.
	if err := validateEnforcementMode("runtime.governance.enforcement", gov.Enforcement); err != nil {
		return err
	}
	if err := validateToolGovernance(gov.Tools); err != nil {
		return err
	}
	if err := validateModelGovernance(gov.Models); err != nil {
		return err
	}
	if err := validateOutputPolicy("runtime.governance.outputPolicy", gov.OutputPolicy); err != nil {
		return err
	}
	return validateGovernanceHookRefs(d.Hooks, gov.Hooks)
}

// validateEnforcementMode checks that enforcement is empty, strict, or warn.
func validateEnforcementMode(label, mode string) error {
	switch strings.ToLower(strings.TrimSpace(mode)) {
	case "", "strict", "warn":
		return nil
	default:
		return fmt.Errorf("%s: unsupported enforcement %q (expected strict or warn)", label, mode)
	}
}

// validateToolGovernance checks glob syntax and approval rule constraints on tool governance rules.
func validateToolGovernance(spec *ToolGovernanceSpec) error {
	// Skip validation when no tool governance rules are declared.
	if spec == nil {
		return nil
	}
	if err := validateGlobList("runtime.governance.tools.allow", spec.Allow); err != nil {
		return err
	}
	if err := validateGlobList("runtime.governance.tools.deny", spec.Deny); err != nil {
		return err
	}
	for i, rule := range spec.RequireApproval {
		if err := validateApprovalRule(i, rule); err != nil {
			return err
		}
	}
	return nil
}

// validateApprovalRule verifies a tool approval rule has valid globs and supported onDeny policy.
func validateApprovalRule(idx int, rule GovernanceApprovalRule) error {
	label := fmt.Sprintf("runtime.governance.tools.requireApproval[%d]", idx)
	// Require at least one target tool pattern so rules never match silently by accident.
	if len(rule.Tools) == 0 {
		return fmt.Errorf("%s.tools must be non-empty", label)
	}
	if err := validateGlobList(label+".tools", rule.Tools); err != nil {
		return err
	}
	// Restrict onDeny to canonical tool-denial outcomes.
	switch strings.ToLower(strings.TrimSpace(rule.OnDeny)) {
	case "", "tell_model", "end_run":
		return nil
	default:
		return fmt.Errorf("%s.onDeny: unsupported value %q (expected tell_model or end_run)", label, rule.OnDeny)
	}
}

// validateGlobList ensures every pattern is non-empty and accepted by path.Match.
func validateGlobList(label string, patterns []string) error {
	for i, pat := range patterns {
		trimmed := strings.TrimSpace(pat)
		// Reject blank glob entries that would match nothing or cause confusing configs.
		if trimmed == "" {
			return fmt.Errorf("%s[%d] must be non-empty", label, i)
		}
		if _, err := path.Match(trimmed, "tool"); err != nil {
			return fmt.Errorf("%s[%d] invalid glob %q: %w", label, i, pat, err)
		}
	}
	return nil
}

// validateModelGovernance verifies provider/model glob patterns and optional token policy bounds.
func validateModelGovernance(spec *ModelGovernanceSpec) error {
	// Skip validation when no model governance rules are declared.
	if spec == nil {
		return nil
	}
	if err := validateGlobList("runtime.governance.models.allowedProviders", spec.AllowedProviders); err != nil {
		return err
	}
	if err := validateGlobList("runtime.governance.models.allowedModels", spec.AllowedModels); err != nil {
		return err
	}
	return validateTokenPolicy("runtime.governance.models.tokenPolicy", spec.TokenPolicy)
}

// validateGovernanceHookRefs ensures every governance hook phase references a declared HookUnitSpec.
func validateGovernanceHookRefs(units map[string]HookUnitSpec, hooks map[string]HookList) error {
	for phase, refs := range hooks {
		// Reject blank phase names before checking unit references.
		if strings.TrimSpace(phase) == "" {
			return fmt.Errorf("runtime.governance.hooks: phase name must be non-empty")
		}
		for _, ref := range refs {
			if _, ok := units[ref.Unit]; !ok {
				return fmt.Errorf("runtime.governance.hooks.%s references unknown hook unit %q", phase, ref.Unit)
			}
		}
	}
	return nil
}
