// Package governance implements deterministic non-relaxable composition across ordered packs.
package governance

import (
	"fmt"
	"slices"
	"sort"
	"strings"

	"harnest.dev/harnest/internal/agentir"
)

// Compose merges one or more loaded packs so stricter rules always win and no pack can relax an earlier pack.
func Compose(packs []*LoadedPack) (*ComposedPolicy, error) {
	if len(packs) == 0 {
		return nil, nil
	}
	out := &ComposedPolicy{Enforcement: "warn"}
	hasExplicitEnforcement := false
	for _, p := range packs {
		if p == nil {
			continue
		}
		out.Packs = append(out.Packs, agentir.GovernancePackRef{
			Name:    p.Manifest.Name,
			Version: p.Manifest.Version,
			Digest:  p.Digest,
		})
		if p.Manifest.Governance == nil {
			continue
		}
		hasExplicitEnforcement = true
		if err := mergePackGovernance(out, p); err != nil {
			return nil, fmt.Errorf("pack %q: %w", p.Manifest.Name, err)
		}
	}
	// Default composed enforcement to strict when any pack declares governance rules without choosing warn.
	if hasExplicitEnforcement && out.Enforcement == "" {
		out.Enforcement = "strict"
	}
	return out, nil
}

// mergePackGovernance folds one pack's governance section into dst using non-relaxable precedence.
func mergePackGovernance(dst *ComposedPolicy, p *LoadedPack) error {
	g := p.Manifest.Governance
	dst.Enforcement = stricterEnforcement(dst.Enforcement, g.Enforcement)
	var err error
	if dst.Auth, err = mergeAuthFloor(dst.Auth, g.Auth); err != nil {
		return err
	}
	dst.Tools = mergeToolGovernance(dst.Tools, g.Tools)
	dst.Models = mergeModelGovernance(dst.Models, g.Models)
	dst.Output = mergeOutputPolicyFloor(dst.Output, g.Output)
	dst.Data = mergeDataGovernance(dst.Data, g.Data)
	dst.Observability = mergeObservabilityGovernance(dst.Observability, g.Observability)
	dst.Hooks = appendPackHooks(dst.Hooks, p.Manifest.Name, p.Dir, g.Hooks)
	return nil
}

// stricterEnforcement ensures strict overrides warn across composed packs.
func stricterEnforcement(current, next string) string {
	// Default omitted enforcement to strict so governance fails closed unless explicitly relaxed.
	if strings.TrimSpace(next) == "" || strings.EqualFold(strings.TrimSpace(next), "strict") {
		return "strict"
	}
	if strings.EqualFold(current, "strict") {
		return "strict"
	}
	return "warn"
}

// mergeAuthFloor combines auth requirements, rejecting incompatible non-anonymous auth modes.
func mergeAuthFloor(dst, src *agentir.AuthRuntimeSpec) (*agentir.AuthRuntimeSpec, error) {
	if src == nil || strings.TrimSpace(src.Mode) == "" || strings.EqualFold(src.Mode, "anonymous") {
		return dst, nil
	}
	if dst == nil || strings.TrimSpace(dst.Mode) == "" || strings.EqualFold(dst.Mode, "anonymous") {
		return cloneAuthSpec(src), nil
	}
	// Fail fast when two packs require incompatible authentication schemes.
	if !strings.EqualFold(dst.Mode, src.Mode) {
		return nil, fmt.Errorf("conflicting auth modes %q and %q", dst.Mode, src.Mode)
	}
	merged := cloneAuthSpec(dst)
	merged.RequirePQ = merged.RequirePQ || src.RequirePQ
	merged.RequiredClaims = mergeClaims(merged.RequiredClaims, src.RequiredClaims)
	return merged, nil
}

// cloneAuthSpec deep-copies an AuthRuntimeSpec to avoid mutating loaded pack manifests.
func cloneAuthSpec(src *agentir.AuthRuntimeSpec) *agentir.AuthRuntimeSpec {
	cp := *src
	cp.TokenEnv = cloneStrPtr(src.TokenEnv)
	cp.HeaderName = cloneStrPtr(src.HeaderName)
	cp.JWKSURLEnv = cloneStrPtr(src.JWKSURLEnv)
	if len(src.RequiredClaims) > 0 {
		cp.RequiredClaims = make(map[string]string, len(src.RequiredClaims))
		for k, v := range src.RequiredClaims {
			cp.RequiredClaims[k] = v
		}
	}
	return &cp
}

// mergeClaims unions required JWT/header claims, keeping existing entries on identical keys.
func mergeClaims(dst, src map[string]string) map[string]string {
	if len(src) == 0 {
		return dst
	}
	out := make(map[string]string, len(dst)+len(src))
	for k, v := range dst {
		out[k] = v
	}
	for k, v := range src {
		if _, exists := out[k]; !exists {
			out[k] = v
		}
	}
	return out
}

// mergeToolGovernance keeps every pack's allow constraint and combines denials and approvals.
func mergeToolGovernance(dst, src *agentir.ToolGovernanceSpec) *agentir.ToolGovernanceSpec {
	// A missing policy adds no restrictions.
	if src == nil {
		return dst
	}
	// Use a new value so composition never mutates the source manifests.
	if dst == nil {
		dst = &agentir.ToolGovernanceSpec{}
	}
	allow, groups := combinePatterns(dst.Allow, src.Allow, dst.AllowGroups, src.AllowGroups)
	return &agentir.ToolGovernanceSpec{
		Allow: allow, AllowGroups: groups,
		Deny:            uniqueSorted(append(slices.Clone(dst.Deny), src.Deny...)),
		DenyRules:       append(slices.Clone(dst.DenyRules), src.DenyRules...),
		RequireApproval: append(slices.Clone(dst.RequireApproval), src.RequireApproval...),
	}
}

// mergeModelGovernance intersects provider and model patterns independently and selects the strictest caps.
func mergeModelGovernance(dst, src *agentir.ModelGovernanceSpec) *agentir.ModelGovernanceSpec {
	// A missing policy adds no restrictions.
	if src == nil {
		return dst
	}
	// Seed the first constraint without special-casing each field.
	if dst == nil {
		dst = &agentir.ModelGovernanceSpec{}
	}
	providers, pg := combinePatterns(dst.AllowedProviders, src.AllowedProviders, dst.ProviderGroups, src.ProviderGroups)
	models, mg := combinePatterns(dst.AllowedModels, src.AllowedModels, dst.ModelGroups, src.ModelGroups)
	return &agentir.ModelGovernanceSpec{AllowedProviders: providers, ProviderGroups: pg, AllowedModels: models, ModelGroups: mg, TokenPolicy: mergeTokenPolicyFloor(dst.TokenPolicy, src.TokenPolicy)}
}

// combinePatterns keeps a conjunction of alternatives when two glob lists cannot be collapsed exactly.
func combinePatterns(a, b []string, left, right [][]string) ([]string, [][]string) {
	a, b = uniqueSorted(a), uniqueSorted(b)
	groups := append(slices.Clone(left), right...)
	// Prefer the smaller primary list. Empty means this pack placed no constraint.
	if len(a) == 0 || (len(b) > 0 && len(b) < len(a)) {
		a, b = b, a
	}
	// An exact subset already satisfies the larger set, including identical wildcard expressions.
	for _, pat := range a {
		// Otherwise retain both constraints for matching against each actual identifier.
		if len(b) > 0 && !slices.Contains(b, pat) {
			groups = append(groups, b)
			break
		}
	}
	return a, groups
}

// mergeTokenPolicyFloor selects the stricter token policy: minimum positive caps,
// larger output reserve, strictest onExceed, and dst-else-src for optional controls.
// Every returned pointer is cloned so the merged spec never aliases either input.
func mergeTokenPolicyFloor(dst, src *agentir.TokenPolicySpec) *agentir.TokenPolicySpec {
	if src == nil {
		return dst
	}
	if dst == nil {
		cp := *src
		cp.MaxInputTokens = cloneIntPtr(src.MaxInputTokens)
		cp.MaxOutputTokens = cloneIntPtr(src.MaxOutputTokens)
		cp.MaxTotalTokens = cloneIntPtr(src.MaxTotalTokens)
		cp.MaxModelCalls = cloneIntPtr(src.MaxModelCalls)
		cp.ContextWindow = cloneIntPtr(src.ContextWindow)
		cp.ReserveOutputTokens = cloneIntPtr(src.ReserveOutputTokens)
		cp.KeepRecentTurns = cloneIntPtr(src.KeepRecentTurns)
		cp.MaxToolResultChars = cloneIntPtr(src.MaxToolResultChars)
		cp.OutputTokenParameter = cloneStrPtr(src.OutputTokenParameter)
		cp.OnExceed = cloneStrPtr(src.OnExceed)
		cp.Enabled = cloneTokenBoolPtr(src.Enabled)
		cp.Observe = cloneTokenBoolPtr(src.Observe)
		cp.Enforce = cloneTokenBoolPtr(src.Enforce)
		return &cp
	}
	return &agentir.TokenPolicySpec{
		MaxInputTokens:       minPositiveIntPtr(dst.MaxInputTokens, src.MaxInputTokens),
		MaxOutputTokens:      minPositiveIntPtr(dst.MaxOutputTokens, src.MaxOutputTokens),
		MaxTotalTokens:       minPositiveIntPtr(dst.MaxTotalTokens, src.MaxTotalTokens),
		MaxModelCalls:        minPositiveIntPtr(dst.MaxModelCalls, src.MaxModelCalls),
		ContextWindow:        minPositiveIntPtr(dst.ContextWindow, src.ContextWindow),
		ReserveOutputTokens:  maxNonNilIntPtr(dst.ReserveOutputTokens, src.ReserveOutputTokens),
		OutputTokenParameter: cloneStrPtr(firstNonNilString(dst.OutputTokenParameter, src.OutputTokenParameter)),
		OnExceed:             stricterOnExceed(dst.OnExceed, src.OnExceed),
		KeepRecentTurns:      minPositiveIntPtr(dst.KeepRecentTurns, src.KeepRecentTurns),
		MaxToolResultChars:   minPositiveIntPtr(dst.MaxToolResultChars, src.MaxToolResultChars),
		DryRun:               dst.DryRun && src.DryRun,
		Enabled:              mergeTokenBoolPtr(dst.Enabled, src.Enabled),
		Observe:              mergeTokenBoolPtr(dst.Observe, src.Observe),
		Enforce:              mergeTokenBoolPtr(dst.Enforce, src.Enforce),
	}
}

// mergeTokenBoolPtr keeps dst when set, otherwise falls back to src, cloning the result.
func mergeTokenBoolPtr(dst, src *bool) *bool {
	// An explicit agent value wins over the governance floor value.
	if dst != nil {
		return cloneTokenBoolPtr(dst)
	}
	// A floor-only control still applies when the agent left the field unset.
	return cloneTokenBoolPtr(src)
}

// maxNonNilIntPtr returns the larger optional int so a merged reserve never becomes laxer.
func maxNonNilIntPtr(a, b *int) *int {
	if a == nil {
		return cloneIntPtr(b)
	}
	if b == nil {
		return cloneIntPtr(a)
	}
	// Reserve more output tokens when both sides set a value: the stricter bound wins.
	if *b > *a {
		return cloneIntPtr(b)
	}
	return cloneIntPtr(a)
}

// cloneTokenBoolPtr copies an optional boolean for governance-compressed token policies.
func cloneTokenBoolPtr(v *bool) *bool {
	if v == nil {
		return nil
	}
	cp := *v
	return &cp
}

// firstNonNilString returns a when non-nil, otherwise b.
func firstNonNilString(a, b *string) *string {
	if a != nil {
		return a
	}
	return b
}

// stricterOnExceed picks the most restrictive token overflow action (error > truncate > compact > warn).
func stricterOnExceed(a, b *string) *string {
	rank := func(s *string) int {
		if s == nil {
			return 0
		}
		switch strings.ToLower(strings.TrimSpace(*s)) {
		case "error":
			return 4
		case "truncate":
			return 3
		case "compact":
			return 2
		case "warn":
			return 1
		default:
			return 0
		}
	}
	if rank(b) > rank(a) {
		return cloneStrPtr(b)
	}
	return cloneStrPtr(a)
}

// mergeOutputPolicyFloor applies false-wins semantics on visibility booleans and strictest AgentMetadataMode.
func mergeOutputPolicyFloor(dst, src *agentir.OutputPolicySpec) *agentir.OutputPolicySpec {
	if src == nil {
		return dst
	}
	if dst == nil {
		cp := *src
		cp.AgentMetadataMode = cloneStrPtr(src.AgentMetadataMode)
		return &cp
	}
	return &agentir.OutputPolicySpec{
		ToolActivity:            andBoolPtr(dst.ToolActivity, src.ToolActivity),
		SubagentMessages:        andBoolPtr(dst.SubagentMessages, src.SubagentMessages),
		Thinking:                andBoolPtr(dst.Thinking, src.Thinking),
		DecisionResults:         andBoolPtr(dst.DecisionResults, src.DecisionResults),
		AgentMetadata:           andBoolPtr(dst.AgentMetadata, src.AgentMetadata),
		AgentMetadataMode:       stricterMetadataMode(dst.AgentMetadataMode, src.AgentMetadataMode),
		PersistRawAgentMetadata: andBoolPtr(dst.PersistRawAgentMetadata, src.PersistRawAgentMetadata),
	}
}

// stricterMetadataMode chooses suppress > normalized > raw so packs never leak metadata.
func stricterMetadataMode(a, b *string) *string {
	rank := func(s *string) int {
		if s == nil {
			return 0
		}
		switch strings.ToLower(strings.TrimSpace(*s)) {
		case "suppress":
			return 3
		case "normalized":
			return 2
		case "raw":
			return 1
		default:
			return 0
		}
	}
	if rank(b) > rank(a) {
		return cloneStrPtr(b)
	}
	return cloneStrPtr(a)
}

// mergeDataGovernance unions protected state prefixes and intersects network/filesystem permission lists.
func mergeDataGovernance(dst, src *DataGovernanceSpec) *DataGovernanceSpec {
	if src == nil {
		return dst
	}
	if dst == nil {
		return &DataGovernanceSpec{
			ProtectedStatePrefixes: uniqueSorted(src.ProtectedStatePrefixes),
			Permissions:            mergePermissionsFloor(nil, src.Permissions),
		}
	}
	return &DataGovernanceSpec{
		ProtectedStatePrefixes: uniqueSorted(append(append([]string(nil), dst.ProtectedStatePrefixes...), src.ProtectedStatePrefixes...)),
		Permissions:            mergePermissionsFloor(dst.Permissions, src.Permissions),
	}
}

// mergePermissionsFloor intersects non-empty network and filesystem allowlists.
func mergePermissionsFloor(dst, src *agentir.PermissionsSpec) *agentir.PermissionsSpec {
	if src == nil {
		return dst
	}
	if dst == nil {
		return &agentir.PermissionsSpec{
			NetworkOutbound:     uniqueSorted(src.NetworkOutbound),
			FilesystemReadOnly:  uniqueSorted(src.FilesystemReadOnly),
			FilesystemReadWrite: uniqueSorted(src.FilesystemReadWrite),
		}
	}
	return &agentir.PermissionsSpec{
		NetworkOutbound:     intersectAllowlist(dst.NetworkOutbound, src.NetworkOutbound),
		FilesystemReadOnly:  intersectAllowlist(dst.FilesystemReadOnly, src.FilesystemReadOnly),
		FilesystemReadWrite: intersectAllowlist(dst.FilesystemReadWrite, src.FilesystemReadWrite),
	}
}

// mergeObservabilityGovernance ORs mandatory telemetry, TLS, and remote-bind restrictions.
func mergeObservabilityGovernance(dst, src *ObservabilityGovernanceSpec) *ObservabilityGovernanceSpec {
	if src == nil {
		return dst
	}
	if dst == nil {
		cp := *src
		cp.EndpointEnv = cloneStrPtr(src.EndpointEnv)
		return &cp
	}
	ep := cloneStrPtr(dst.EndpointEnv)
	if ep == nil || strings.TrimSpace(*ep) == "" {
		ep = cloneStrPtr(src.EndpointEnv)
	}
	return &ObservabilityGovernanceSpec{
		RequireTelemetry:          dst.RequireTelemetry || src.RequireTelemetry,
		EndpointEnv:               ep,
		RequireTLS:                dst.RequireTLS || src.RequireTLS,
		DisallowRemoteWithoutAuth: dst.DisallowRemoteWithoutAuth || src.DisallowRemoteWithoutAuth,
	}
}

// appendPackHooks appends pack hooks in deterministic phase-sorted order.
func appendPackHooks(dst []BoundPackHook, packName, packDir string, hooks map[string][]PackHookSpec) []BoundPackHook {
	phases := make([]string, 0, len(hooks))
	for phase := range hooks {
		phases = append(phases, phase)
	}
	sort.Strings(phases)
	for _, phase := range phases {
		for _, spec := range hooks[phase] {
			dst = append(dst, BoundPackHook{
				PackName: packName,
				PackDir:  packDir,
				Phase:    phase,
				Spec:     spec,
			})
		}
	}
	return dst
}

// intersectAllowlist narrows two allowlists while treating an empty slice as unrestricted.
func intersectAllowlist(a, b []string) []string {
	if len(a) == 0 {
		return uniqueSorted(b)
	}
	if len(b) == 0 {
		return uniqueSorted(a)
	}
	setB := make(map[string]bool, len(b))
	for _, item := range b {
		setB[strings.TrimSpace(item)] = true
	}
	var out []string
	for _, item := range a {
		trimmed := strings.TrimSpace(item)
		if setB[trimmed] {
			out = append(out, trimmed)
		}
	}
	// Preserve a non-nil empty marker when two non-empty allowlists have zero overlap.
	if len(out) == 0 {
		return []string{"__none__"}
	}
	return uniqueSorted(out)
}

// uniqueSorted trims, deduplicates, and sorts string slices deterministically.
func uniqueSorted(items []string) []string {
	if len(items) == 0 {
		return nil
	}
	seen := make(map[string]bool, len(items))
	out := make([]string, 0, len(items))
	for _, item := range items {
		t := strings.TrimSpace(item)
		if t == "" || seen[t] {
			continue
		}
		seen[t] = true
		out = append(out, t)
	}
	sort.Strings(out)
	return out
}

// andBoolPtr returns false if either pointer is explicitly false, true if either is true, else nil.
func andBoolPtr(a, b *bool) *bool {
	if a == nil && b == nil {
		return nil
	}
	if (a != nil && !*a) || (b != nil && !*b) {
		f := false
		return &f
	}
	t := true
	return &t
}

// minPositiveIntPtr returns the smaller positive int pointer value when both are set.
func minPositiveIntPtr(a, b *int) *int {
	if a == nil {
		return cloneIntPtr(b)
	}
	if b == nil {
		return cloneIntPtr(a)
	}
	if *b < *a {
		return cloneIntPtr(b)
	}
	return cloneIntPtr(a)
}

// cloneIntPtr returns a shallow copy of an optional int pointer.
func cloneIntPtr(v *int) *int {
	if v == nil {
		return nil
	}
	cp := *v
	return &cp
}

// cloneStrPtr returns a shallow copy of an optional string pointer.
func cloneStrPtr(v *string) *string {
	if v == nil {
		return nil
	}
	cp := *v
	return &cp
}

// firstNonEmpty returns fallback when primary is blank.
func firstNonEmpty(primary, fallback string) string {
	if strings.TrimSpace(primary) != "" {
		return strings.TrimSpace(primary)
	}
	return fallback
}

// sortStrings sorts a string slice in place.
func sortStrings(items []string) {
	sort.Strings(items)
}
