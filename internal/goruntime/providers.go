// Package goruntime wires pluggable provider factories, managed resources, model lifecycles, and lifecycle hook chains.
package goruntime

import (
	"context"
	"encoding/json"
	"fmt"
	"sort"
	"strings"

	"harnest.dev/harnest/internal/goruntime/contract"
	"harnest.dev/harnest/internal/goruntime/llm"
)

// startManagedResources starts opts.Resources sequentially in forward order, recording started items for reverse teardown.
func (r *Runtime) startManagedResources(ctx context.Context, resources []contract.ManagedResource) error {
	for idx, res := range resources {
		// Skip nil resource slots defensively.
		if res == nil {
			continue
		}
		if err := res.Start(ctx); err != nil {
			return fmt.Errorf("start managed resource %d: %w", idx, err)
		}
		r.startedResources = append(r.startedResources, res)
	}
	return nil
}

// closeManagedResources shuts down started ManagedResources in reverse startup order, preserving the first error.
func (r *Runtime) closeManagedResources(firstErr error) error {
	resources := r.startedResources
	r.startedResources = nil
	for i := len(resources) - 1; i >= 0; i-- {
		// Stop each started resource in LIFO order even if an earlier close returned an error.
		if err := resources[i].Close(context.Background()); err != nil && firstErr == nil {
			firstErr = err
		}
	}
	return firstErr
}

// registerOptionCustomStores binds caller-supplied contract.CustomStore instances onto r.CustomStores in sorted order.
func (r *Runtime) registerOptionCustomStores(stores map[string]contract.CustomStore) error {
	// Fast-path return when no programmatic CustomStore providers were passed.
	if len(stores) == 0 {
		return nil
	}
	names := make([]string, 0, len(stores))
	for name := range stores {
		names = append(names, name)
	}
	sort.Strings(names)
	for _, name := range names {
		cs := stores[name]
		if err := r.CustomStores.RegisterCustomStore(name, cs); err != nil {
			return fmt.Errorf("register custom store %q: %w", name, err)
		}
		r.extraClosers = append(r.extraClosers, cs)
	}
	return nil
}

// registerOptionSkillSources attaches programmatic contract.SkillSource providers onto r.Skills in deterministic order.
func (r *Runtime) registerOptionSkillSources(sources map[string]contract.SkillSource) {
	// Skip registration when no SkillSources or loader exist.
	if r.Skills == nil || len(sources) == 0 {
		return
	}
	names := make([]string, 0, len(sources))
	for name := range sources {
		names = append(names, name)
	}
	sort.Strings(names)
	for _, name := range names {
		r.Skills.RegisterSource(name, sources[name])
	}
}

// modelLifecycleCloser adapts an llm.ModelLifecycle and its bound ModelConfig into a Close() error handle.
type modelLifecycleCloser struct {
	lifecycle llm.ModelLifecycle
	model     llm.ModelConfig
}

// Close invokes ModelLifecycle.Close with a background shutdown context.
func (m *modelLifecycleCloser) Close() error {
	// Guard against nil lifecycles defensively.
	if m == nil || m.lifecycle == nil {
		return nil
	}
	return m.lifecycle.Close(context.Background(), m.model)
}

// registerModelLifecycleClosers ensures every unique ModelLifecycle in opts.ModelLifecycles closes on Runtime.Close().
func (r *Runtime) registerModelLifecycleClosers(lifecycles map[string]llm.ModelLifecycle) {
	// Skip registration when no ModelLifecycles are configured.
	if len(lifecycles) == 0 {
		return
	}
	keys := make([]string, 0, len(lifecycles))
	for k := range lifecycles {
		keys = append(keys, k)
	}
	sort.Strings(keys)
	var seen []llm.ModelLifecycle
	for _, key := range keys {
		lc := lifecycles[key]
		// Ignore nil entries or duplicate references shared across multiple model IDs.
		if lc == nil || containsModelLifecycle(seen, lc) {
			continue
		}
		seen = append(seen, lc)
		cfg := r.resolveLifecycleCloseModel(key)
		r.extraClosers = append(r.extraClosers, &modelLifecycleCloser{lifecycle: lc, model: cfg})
	}
}

// containsModelLifecycle checks whether target was already scheduled for teardown, guarding non-comparable implementations.
func containsModelLifecycle(seen []llm.ModelLifecycle, target llm.ModelLifecycle) (dup bool) {
	defer func() {
		// Treat uncomparable concrete types (e.g. structs containing slices/maps/funcs) as distinct without panicking.
		if recover() != nil {
			dup = false
		}
	}()
	for _, item := range seen {
		if item == target {
			return true
		}
	}
	return false
}

// resolveLifecycleCloseModel finds the resolved ModelConfig matching key, or returns a zero ModelConfig for wildcards.
func (r *Runtime) resolveLifecycleCloseModel(key string) llm.ModelConfig {
	// Direct match against an IR model declaration ID.
	if spec, ok := r.Document.Models[key]; ok {
		return llm.ResolveModelConfig(spec)
	}
	for _, spec := range r.Document.Models {
		cfg := llm.ResolveModelConfig(spec)
		// Match against resolved upstream model string when keyed by model name.
		if cfg.Model == key {
			return cfg
		}
	}
	return llm.ModelConfig{Model: key}
}

// resolveAgentModelConfig resolves an agent's ModelConfig and attaches any matching or wildcard ModelLifecycle.
func (r *Runtime) resolveAgentModelConfig(modelID string, lifecycles map[string]llm.ModelLifecycle) llm.ModelConfig {
	cfg := llm.ResolveModelConfig(r.Document.Models[modelID])
	r.resolveModelFiles(&cfg)
	// Fast-path return when no custom ModelLifecycles were provided.
	if len(lifecycles) == 0 {
		return cfg
	}
	// Prefer exact IR model ID match, then resolved upstream model name, then "*" wildcard.
	if lc, ok := lifecycles[modelID]; ok && lc != nil {
		cfg.Lifecycle = lc
	} else if lc, ok := lifecycles[cfg.Model]; ok && lc != nil {
		cfg.Lifecycle = lc
	} else if lc, ok := lifecycles["*"]; ok && lc != nil {
		cfg.Lifecycle = lc
	}
	return cfg
}

// routingSandboxExecutor dispatches sandbox runs to named SandboxProviders overrides before falling back to Docker.
type routingSandboxExecutor struct {
	providers map[string]contract.SandboxExecutor
	fallback  contract.SandboxExecutor
}

// wrapSandboxProviders layers named SandboxProviders overrides ahead of the default fallback SandboxExecutor.
func wrapSandboxProviders(fallback contract.SandboxExecutor, providers map[string]contract.SandboxExecutor) contract.SandboxExecutor {
	// Keep the fallback executor directly when no custom SandboxProviders are configured.
	if len(providers) == 0 {
		return fallback
	}
	copied := make(map[string]contract.SandboxExecutor, len(providers))
	for k, v := range providers {
		if v != nil {
			copied[k] = v
		}
	}
	if len(copied) == 0 {
		return fallback
	}
	return &routingSandboxExecutor{providers: copied, fallback: fallback}
}

// Run executes req against a matching named provider, wildcard provider, or default fallback executor.
func (s *routingSandboxExecutor) Run(ctx context.Context, req contract.SandboxRunRequest) (contract.SandboxRunResult, error) {
	// Check exact sandbox profile name first.
	if exec, ok := s.providers[req.Name]; ok && exec != nil {
		return exec.Run(ctx, req)
	}
	// Fall back to "default" when request omitted a profile name, or "*" wildcard when registered.
	if req.Name == "" {
		if exec, ok := s.providers["default"]; ok && exec != nil {
			return exec.Run(ctx, req)
		}
	}
	if exec, ok := s.providers["*"]; ok && exec != nil {
		return exec.Run(ctx, req)
	}
	if s.fallback != nil {
		return s.fallback.Run(ctx, req)
	}
	return contract.SandboxRunResult{}, fmt.Errorf("no sandbox provider registered for profile %q", req.Name)
}

// parseCredentialLookup splits "audience" or "audience|scope1,scope2" into (audience, scopes).
func parseCredentialLookup(raw string) (string, []string) {
	trimmed := strings.TrimSpace(raw)
	idx := strings.Index(trimmed, "|")
	// Plain secret or audience names without "|" carry no explicit scopes slice.
	if idx < 0 {
		return trimmed, nil
	}
	audience := strings.TrimSpace(trimmed[:idx])
	var scopes []string
	for _, part := range strings.Split(trimmed[idx+1:], ",") {
		s := strings.TrimSpace(part)
		// Retain only non-empty scope tokens.
		if s != "" {
			scopes = append(scopes, s)
		}
	}
	return audience, scopes
}

// resolveRuntimeCredential resolves credentials via ScopedCredentialProvider, CredentialProvider, Principal.Credentials, and SecretResolver.
// resolveRuntimeCredential resolves a credential via CredentialProvider ("audience" or "audience|scope1,scope2"), Principal.Credentials, or SecretResolver.
func resolveRuntimeCredential(ctx context.Context, rt *Runtime, name string, principal contract.Principal) (string, error) {
	audience, scopes := parseCredentialLookup(name)
	return resolveRuntimeCredentialWithScopes(ctx, rt, name, audience, scopes, principal)
}

// resolveRuntimeCredentialWithScopes resolves a credential using explicit scopes before falling back to principal credentials or secrets.
func resolveRuntimeCredentialWithScopes(ctx context.Context, rt *Runtime, name, audience string, scopes []string, principal contract.Principal) (string, error) {
	tok, providerErr := queryCredentialProvider(ctx, rt.CredentialProvider, name, audience, scopes, principal)
	if providerErr == nil && tok != "" {
		return tok, nil
	}
	// Fall back to ephemeral per-request credentials populated by PhaseAuthenticate hooks.
	if tok := lookupPrincipalCredential(principal, name, audience); tok != "" {
		return tok, nil
	}
	// Fall back to declared environment/backend secrets when configured.
	if rt.Secrets != nil {
		if val, err := rt.Secrets.ResolveEnv(name); err == nil {
			return val, nil
		}
	}
	// Wrap provider failures in a sanitized typed error so raw secret material never leaks in error strings.
	if providerErr != nil {
		return "", &contract.CredentialProviderError{
			CredentialError: contract.CredentialError{
				Code:    "credential_provider_error",
				Message: fmt.Sprintf("credential provider failed for %q", audience),
				Cause:   providerErr,
			},
		}
	}
	return "", &contract.CredentialUnavailableError{
		CredentialError: contract.CredentialError{
			Code:    "credential_unavailable",
			Message: fmt.Sprintf("credential %q is unavailable", name),
		},
	}
}

// queryCredentialProvider prefers ScopedCredentialProvider with full runtime identity metadata before legacy CredentialProvider.
func queryCredentialProvider(ctx context.Context, provider contract.CredentialProvider, name, audience string, scopes []string, principal contract.Principal) (string, error) {
	// Skip provider lookup cleanly when none is registered.
	if provider == nil {
		return "", nil
	}
	// Prefer ScopedCredentialProvider so providers can enforce per-agent and per-invocation scoping.
	if scoped, ok := provider.(contract.ScopedCredentialProvider); ok {
		invID, _ := contract.ActiveRunTrackerFromContext(ctx).Snapshot()
		cred, err := scoped.ResolveScopedCredential(ctx, contract.CredentialRequest{
			Name:         name,
			Audience:     audience,
			Scopes:       scopes,
			Framework:    "harnest",
			AgentName:    agentNameFromContext(ctx),
			InvocationID: invID,
			SessionID:    contract.SessionIDFromContext(ctx),
			Principal:    principal,
		})
		if err != nil {
			return "", err
		}
		return cred.Reveal(), nil
	}
	return provider.ResolveCredential(ctx, audience, scopes, principal)
}

// lookupPrincipalCredential checks exact key match first and then parsed audience key on Principal.Credentials.
func lookupPrincipalCredential(principal contract.Principal, rawName, audience string) string {
	// Skip lookup when the principal carries no ephemeral credentials.
	if len(principal.Credentials) == 0 {
		return ""
	}
	if v := principal.Credentials[rawName]; v != "" {
		return v
	}
	return principal.Credentials[audience]
}

// chainHookExecutors combines global and agent-scoped HookExecutors in order, returning nil when both are nil.
func chainHookExecutors(executors ...contract.HookExecutor) contract.HookExecutor {
	var active []contract.HookExecutor
	for _, h := range executors {
		// Omit nil executors so single-executor and zero-executor cases avoid wrapper overhead.
		if h != nil {
			active = append(active, h)
		}
	}
	if len(active) == 0 {
		return nil
	}
	if len(active) == 1 {
		return active[0]
	}
	return &chainedHookExecutor{executors: active}
}

// chainedHookExecutor executes multiple phase-agnostic HookExecutors sequentially and merges their HookResponses.
type chainedHookExecutor struct {
	executors []contract.HookExecutor
}

// HookCount sums registered hooks for phase across all chained executors.
func (c *chainedHookExecutor) HookCount(phase string) int {
	// Return zero safely when the chained executor has no children.
	if c == nil {
		return 0
	}
	total := 0
	for _, h := range c.executors {
		total += hookExecutorPhaseCount(h, phase)
	}
	return total
}

// hookExecutorPhaseCount returns h's HookCount for phase when supported, defaulting to 1 for non-nil executors.
func hookExecutorPhaseCount(h contract.HookExecutor, phase string) int {
	// Skip nil executor slots defensively so counts stay accurate.
	if h == nil {
		return 0
	}
	if counter, ok := h.(contract.HookPhaseCounter); ok {
		return counter.HookCount(phase)
	}
	return 1
}

// RunPhase runs each wrapped HookExecutor in order, short-circuiting on error, DropEvent, or explicit >=400 rejection.
func (c *chainedHookExecutor) RunPhase(ctx context.Context, req contract.HookRequest) (contract.HookResponse, error) {
	return runHookSequence(ctx, c.executors, req)
}

// runHookSequence executes a slice of HookExecutors sequentially, threading request mutations and merging responses.
func runHookSequence(ctx context.Context, hooks []contract.HookExecutor, req contract.HookRequest) (contract.HookResponse, error) {
	var merged contract.HookResponse
	curReq := req
	for _, h := range hooks {
		resp, err := h.RunPhase(ctx, curReq)
		// Propagate Go execution errors immediately.
		if err != nil {
			return resp, err
		}
		mergeFullHookResponse(&merged, &curReq, resp)
		// Stop executing downstream hooks once a hook drops an event or rejects with an error/status.
		if merged.DropEvent || merged.Error != "" || merged.StatusCode >= 400 {
			return merged, nil
		}
	}
	return merged, nil
}

// mergeFullHookResponse merges all HookResponse fields into dst and threads mutated context fields onto curReq.
func mergeFullHookResponse(dst *contract.HookResponse, curReq *contract.HookRequest, next contract.HookResponse) {
	contract.SupersedeHookRewrites(curReq.Phase, dst, next)
	mergeModelAndEventFields(dst, next)
	mergeHTTPAndAuthFields(dst, curReq, next)
	mergeSessionAndEvalFields(dst, curReq, next)
	// Thread rewrites last: a hook may echo the payload it received, which still holds the old value.
	curReq.Payload = contract.ThreadHookRewrites(curReq.Phase, curReq.Payload, next)
}

// mergeModelAndEventFields merges event-drop, model override, tool filters, system directives, and short-circuit text.
func mergeModelAndEventFields(dst *contract.HookResponse, next contract.HookResponse) {
	if next.DropEvent {
		dst.DropEvent = true
	}
	if next.ModelOverride != "" {
		dst.ModelOverride = next.ModelOverride
	}
	if len(next.AllowedTools) > 0 {
		dst.AllowedTools = append([]string(nil), next.AllowedTools...)
	}
	if len(next.HideTools) > 0 {
		dst.HideTools = append(dst.HideTools, next.HideTools...)
	}
	if len(next.SystemDirectives) > 0 {
		dst.SystemDirectives = append(dst.SystemDirectives, next.SystemDirectives...)
	}
	if next.ShortCircuitText != nil {
		txt := *next.ShortCircuitText
		dst.ShortCircuitText = &txt
	}
	// Preserve message rewrites emitted by before_model hooks across chained executors.
	if len(next.RewrittenMessages) > 0 {
		dst.RewrittenMessages = append([]contract.Message(nil), next.RewrittenMessages...)
	}
}

// mergeHTTPAndAuthFields merges Principal, HTTP headers, status code, and error message across chained hooks.
func mergeHTTPAndAuthFields(dst *contract.HookResponse, curReq *contract.HookRequest, next contract.HookResponse) {
	if next.Principal != nil {
		dst.Principal = mergeChainedHookPrincipal(dst.Principal, next.Principal)
		curReq.Principal = contract.Principal{
			UserID:      dst.Principal.UserID,
			Claims:      copyAnyMap(dst.Principal.Claims),
			Credentials: copyStrMap(dst.Principal.Credentials),
		}
	}
	// Merge AgentRuntimePrincipal across chained authenticate/before_model hooks without dropping earlier grants.
	if next.AgentPrincipal != nil {
		dst.AgentPrincipal = mergeAgentPrincipals(dst.AgentPrincipal, next.AgentPrincipal)
	}
	if len(next.Headers) > 0 {
		if dst.Headers == nil {
			dst.Headers = make(map[string]string, len(next.Headers))
		}
		for k, v := range next.Headers {
			dst.Headers[k] = v
		}
	}
	if next.StatusCode != 0 {
		dst.StatusCode = next.StatusCode
	}
	if next.Error != "" {
		dst.Error = next.Error
	}
}

// mergeChainedHookPrincipal overlays next onto prev without losing earlier claims or ephemeral credentials.
func mergeChainedHookPrincipal(prev, next *contract.HookPrincipal) *contract.HookPrincipal {
	if prev == nil {
		return &contract.HookPrincipal{
			UserID:      next.UserID,
			Claims:      copyAnyMap(next.Claims),
			Credentials: copyStrMap(next.Credentials),
		}
	}
	out := &contract.HookPrincipal{
		UserID:      firstNonEmptyStr(next.UserID, prev.UserID),
		Claims:      mergeAnyMaps(prev.Claims, next.Claims),
		Credentials: mergeStrMaps(prev.Credentials, next.Credentials),
	}
	return out
}

// mergeSessionAndEvalFields merges state deltas, server state, visibility, TTL, scores, and payload maps.
func mergeSessionAndEvalFields(dst *contract.HookResponse, curReq *contract.HookRequest, next contract.HookResponse) {
	if len(next.StateDelta) > 0 {
		dst.StateDelta = mergeAnyMaps(dst.StateDelta, next.StateDelta)
		curReq.State = mergeAnyMaps(curReq.State, next.StateDelta)
	}
	if len(next.ServerState) > 0 {
		dst.ServerState = mergeAnyMaps(dst.ServerState, next.ServerState)
		curReq.ServerState = mergeAnyMaps(curReq.ServerState, next.ServerState)
	}
	if next.Hidden != nil {
		v := *next.Hidden
		dst.Hidden = &v
	}
	if next.TTLSeconds != nil {
		v := *next.TTLSeconds
		dst.TTLSeconds = &v
	}
	if next.IncludeHidden != nil {
		v := *next.IncludeHidden
		dst.IncludeHidden = &v
	}
	if len(next.Scores) > 0 {
		dst.Scores = mergeAnyMaps(dst.Scores, next.Scores)
	}
	mergeChainedHookPayload(dst, curReq, next.Payload)
	mergeRewriteFields(dst, next)
}

// mergeChainedHookPayload merges hook payload maps without letting downstream hooks relax an earlier rule.
func mergeChainedHookPayload(dst *contract.HookResponse, curReq *contract.HookRequest, next map[string]any) {
	// Leave existing payload untouched when the current hook emitted no payload map.
	if next == nil {
		return
	}
	priorDecision, _ := dst.Payload["rule_decision"].(string)
	priorPrompt, _ := dst.Payload["approval_prompt"].(string)
	priorOnDeny, _ := dst.Payload["on_deny"].(string)
	dst.Payload = mergeAnyMaps(dst.Payload, next)
	// A refusal or required approval from the rules stays.
	if priorDecision != "" && priorDecision != "allow" {
		dst.Payload["rule_decision"] = priorDecision
		if priorPrompt != "" {
			dst.Payload["approval_prompt"] = priorPrompt
		}
		if priorOnDeny != "" {
			dst.Payload["on_deny"] = priorOnDeny
		}
	}
	curReq.Payload = mergeAnyMaps(curReq.Payload, next)
}

// mergeRewriteFields preserves input, output, message, and finish-result rewrites across chained hooks.
func mergeRewriteFields(dst *contract.HookResponse, next contract.HookResponse) {
	if next.RewrittenInput != nil {
		dst.RewrittenInput = next.RewrittenInput
	}
	if next.RewrittenOutput != nil {
		dst.RewrittenOutput = next.RewrittenOutput
	}
	if len(next.RewrittenMessages) > 0 {
		dst.RewrittenMessages = append([]contract.Message(nil), next.RewrittenMessages...)
	}
	if next.FinishResult != nil {
		dst.FinishResult = next.FinishResult
	}
}

// encodeHookRequestInput converts a HookRequest into a normalized map input for unit-backed hook executors.
func encodeHookRequestInput(req contract.HookRequest) map[string]any {
	raw, err := json.Marshal(req)
	var out map[string]any
	if err == nil {
		_ = json.Unmarshal(raw, &out)
	}
	if out == nil {
		out = map[string]any{}
	}
	// Guarantee core legacy keys always exist even when empty.
	out["phase"] = req.Phase
	out["invocation_id"] = req.InvocationID
	out["session_id"] = req.SessionID
	out["call_id"] = req.CallID
	out["payload"] = req.Payload
	return out
}

// mergeAgentPrincipals overlays next onto prev, combining permissions, scopes, and claims without dropping earlier grants.
func mergeAgentPrincipals(prev, next *contract.AgentRuntimePrincipal) *contract.AgentRuntimePrincipal {
	// Copy next verbatim when no prior agent principal was set by an earlier hook.
	if prev == nil {
		cp := *next
		cp.Permissions = append([]string(nil), next.Permissions...)
		cp.Scopes = append([]string(nil), next.Scopes...)
		cp.Claims = copyAnyMap(next.Claims)
		return &cp
	}
	out := *prev
	out.Subject = firstNonEmptyStr(next.Subject, prev.Subject)
	out.Permissions = mergeUniqueStrings(prev.Permissions, next.Permissions)
	out.Scopes = mergeUniqueStrings(prev.Scopes, next.Scopes)
	out.Claims = mergeAnyMaps(prev.Claims, next.Claims)
	return &out
}

// mergeUniqueStrings appends items from extra not already present in base while preserving order.
func mergeUniqueStrings(base, extra []string) []string {
	if len(base) == 0 && len(extra) == 0 {
		return nil
	}
	seen := make(map[string]struct{}, len(base)+len(extra))
	out := make([]string, 0, len(base)+len(extra))
	for _, s := range append(append([]string(nil), base...), extra...) {
		if _, dup := seen[s]; dup {
			continue
		}
		seen[s] = struct{}{}
		out = append(out, s)
	}
	return out
}

// decodeFullHookResponse decodes any HookResponse fields from a unit tool output map.
func decodeFullHookResponse(output any) contract.HookResponse {
	m, ok := output.(map[string]any)
	// Ignore non-object hook unit return values.
	if !ok || len(m) == 0 {
		return contract.HookResponse{}
	}
	raw, err := json.Marshal(m)
	if err != nil {
		return contract.HookResponse{}
	}
	var resp contract.HookResponse
	if err := json.Unmarshal(raw, &resp); err != nil {
		return contract.HookResponse{}
	}
	return resp
}

// mcpAuthorizer matches MCP clients exposing tool authorization and approval denial policies.
type mcpAuthorizer interface {
	AuthorizeTool(string, contract.AgentRuntimePrincipal) error
	ResolveApprovalDenial(string, string) (contract.ToolCallResult, error)
}

// mcpOnDenyContextKey carries an optional per-tool ApprovalOnDeny override across MCP authorization checks.
type mcpOnDenyContextKey struct{}

// withMCPOnDeny attaches a normalized per-tool ApprovalOnDeny override onto ctx when non-empty.
func withMCPOnDeny(ctx context.Context, onDeny string) context.Context {
	trimmed := strings.ToLower(strings.TrimSpace(onDeny))
	// Leave context unchanged when no explicit per-tool denial policy override was provided.
	if trimmed == "" {
		return ctx
	}
	return context.WithValue(ctx, mcpOnDenyContextKey{}, trimmed)
}

// resolveActiveAgentPrincipal prefers contract.AgentPrincipalFromContext so HTTP-derived principals always reach MCP auth.
func resolveActiveAgentPrincipal(ctx context.Context) (contract.AgentRuntimePrincipal, bool) {
	// Prefer the canonical contract context key populated by HTTP auth middleware.
	if ap := contract.AgentPrincipalFromContext(ctx); ap != nil {
		return *ap, true
	}
	// Fall back to the goruntime-local context helper only when no contract principal is attached.
	return agentPrincipalFromContext(ctx)
}

// resolveMCPDenialPolicy applies an explicit per-tool onDeny override, falling back to auth.ResolveApprovalDenial.
func resolveMCPDenialPolicy(ctx context.Context, auth mcpAuthorizer, toolName, reason string) (contract.ToolCallResult, error) {
	override, _ := ctx.Value(mcpOnDenyContextKey{}).(string)
	// Delegate to the client's server/runtime-wide ApprovalOnDeny policy when no per-tool override is present.
	if override == "" {
		return auth.ResolveApprovalDenial(toolName, reason)
	}
	return applyApprovalOnDeny(override, toolName, reason)
}

// applyApprovalOnDeny formats a denied MCP tool result according to message, skip, or error semantics.
func applyApprovalOnDeny(policy, toolName, reason string) (contract.ToolCallResult, error) {
	msg := strings.TrimSpace(reason)
	// Supply a descriptive default denial message when the authorizer returned an empty error string.
	if msg == "" {
		msg = fmt.Sprintf("approval denied for mcp tool %q", toolName)
	}
	switch strings.ToLower(strings.TrimSpace(policy)) {
	case "message":
		return contract.ToolCallResult{Output: msg, IsErr: false}, nil
	case "skip":
		return contract.ToolCallResult{Output: "skipped: " + msg, IsErr: false}, nil
	default:
		return contract.ToolCallResult{IsErr: true, Error: msg}, fmt.Errorf("%s", msg)
	}
}

// checkMCPToolAuthorization verifies AgentRuntimePrincipal permissions against an MCP client when present in ctx.
func checkMCPToolAuthorization(ctx context.Context, client mcpClient, toolName string) (contract.ToolCallResult, bool, error) {
	auth, ok := client.(mcpAuthorizer)
	if !ok {
		return contract.ToolCallResult{}, false, nil
	}
	ap, hasAP := resolveActiveAgentPrincipal(ctx)
	if !hasAP {
		return contract.ToolCallResult{}, false, nil
	}
	err := auth.AuthorizeTool(toolName, ap)
	if err == nil {
		return contract.ToolCallResult{}, false, nil
	}
	res, denyErr := resolveMCPDenialPolicy(ctx, auth, toolName, err.Error())
	return res, true, denyErr
}

// executeMCPToolWithHooks wraps an MCP client CallTool invocation with authorization checks and MCP lifecycle hooks.
func executeMCPToolWithHooks(
	ctx context.Context,
	hooks contract.HookExecutor,
	serverID string,
	client mcpClient,
	toolName string,
	call contract.ToolCallRequest,
) (contract.ToolCallResult, error) {
	return invokeMCPWithHooks(ctx, hooks, serverID, client, toolName, call, client.CallTool)
}

// executeMCPCapabilityWithHooks wraps an MCP resource or prompt capability tool call with authorization and lifecycle hooks.
func executeMCPCapabilityWithHooks(
	ctx context.Context,
	hooks contract.HookExecutor,
	serverID string,
	client mcpClient,
	toolName string,
	call contract.ToolCallRequest,
) (contract.ToolCallResult, error) {
	return invokeMCPWithHooks(ctx, hooks, serverID, client, toolName, call, func(callCtx context.Context, name string, args map[string]any) (contract.ToolCallResult, error) {
		if callMCPCapabilityTool == nil {
			return contract.ToolCallResult{}, fmt.Errorf("mcp capability tools not linked")
		}
		res, handled, err := callMCPCapabilityTool(callCtx, client, name, args)
		if !handled && err == nil {
			return contract.ToolCallResult{}, fmt.Errorf("mcp capability tool %q not handled", name)
		}
		return res, err
	})
}

// invokeMCPWithHooks enforces AgentRuntimePrincipal authorization and runs before_mcp/after_mcp/on_mcp_error hooks around fn.
func invokeMCPWithHooks(
	ctx context.Context,
	hooks contract.HookExecutor,
	serverID string,
	client mcpClient,
	toolName string,
	call contract.ToolCallRequest,
	fn func(context.Context, string, map[string]any) (contract.ToolCallResult, error),
) (contract.ToolCallResult, error) {
	if deniedRes, denied, denyErr := checkMCPToolAuthorization(ctx, client, toolName); denied {
		return deniedRes, denyErr
	}
	// Propagate the caller's authenticated user ID onto ctx so per-user OAuth MCP tokens stay strictly user-scoped.
	if uid := strings.TrimSpace(call.Principal.UserID); uid != "" {
		ctx = contract.WithRunUser(ctx, uid)
	}
	// Fast-path direct invocation when no lifecycle hooks are configured.
	if hooks == nil {
		return fn(ctx, toolName, call.Input)
	}
	input, callCtx, blockedRes, blocked := runBeforeMCPHook(ctx, hooks, serverID, toolName, call)
	if blocked {
		return blockedRes, nil
	}
	res, err := fn(callCtx, toolName, input)
	// Notify on_mcp_error whenever the MCP transport or upstream tool reports an error.
	if err != nil || res.IsErr {
		errMsg := res.Error
		if err != nil {
			errMsg = err.Error()
		}
		notifyMCPErrorHook(ctx, hooks, serverID, toolName, call, errMsg)
		return res, err
	}
	return runAfterMCPHook(ctx, hooks, serverID, toolName, call, input, res)
}

// runBeforeMCPHook dispatches PhaseBeforeMCP and extracts any hook-mutated tool input map and outbound headers.
func runBeforeMCPHook(
	ctx context.Context,
	hooks contract.HookExecutor,
	serverID, toolName string,
	call contract.ToolCallRequest,
) (map[string]any, context.Context, contract.ToolCallResult, bool) {
	input := call.Input
	resp, err := hooks.RunPhase(ctx, contract.HookRequest{
		Phase:        contract.PhaseBeforeMCP,
		Framework:    "harnest",
		InvocationID: call.InvocationID,
		SessionID:    call.SessionID,
		CallID:       call.CallID,
		Principal:    call.Principal,
		Payload: map[string]any{
			"server": serverID,
			"tool":   toolName,
			"input":  input,
		},
	})
	if err != nil || resp.Error != "" {
		errMsg := firstNonEmptyStr(resp.Error, errText(err))
		notifyMCPErrorHook(ctx, hooks, serverID, toolName, call, errMsg)
		return nil, ctx, contract.ToolCallResult{IsErr: true, Error: errMsg}, true
	}
	if updated, ok := resp.Payload["input"].(map[string]any); ok && updated != nil {
		input = updated
	}
	callCtx := ctx
	// Forward hook-injected outbound HTTP headers to the MCP transport when linked.
	if len(resp.Headers) > 0 && attachMCPHeaders != nil {
		callCtx = attachMCPHeaders(ctx, resp.Headers)
	}
	return input, callCtx, contract.ToolCallResult{}, false
}

// runAfterMCPHook dispatches PhaseAfterMCP and applies any hook-transformed output value.
func runAfterMCPHook(
	ctx context.Context,
	hooks contract.HookExecutor,
	serverID, toolName string,
	call contract.ToolCallRequest,
	input map[string]any,
	res contract.ToolCallResult,
) (contract.ToolCallResult, error) {
	resp, err := hooks.RunPhase(ctx, contract.HookRequest{
		Phase:        contract.PhaseAfterMCP,
		Framework:    "harnest",
		InvocationID: call.InvocationID,
		SessionID:    call.SessionID,
		CallID:       call.CallID,
		Principal:    call.Principal,
		Payload: map[string]any{
			"server": serverID,
			"tool":   toolName,
			"input":  input,
			"output": res.Output,
		},
	})
	if err != nil || resp.Error != "" {
		errMsg := firstNonEmptyStr(resp.Error, errText(err))
		notifyMCPErrorHook(ctx, hooks, serverID, toolName, call, errMsg)
		return contract.ToolCallResult{IsErr: true, Error: errMsg}, nil
	}
	if out, exists := resp.Payload["output"]; exists {
		res.Output = out
	}
	return res, nil
}

// notifyMCPErrorHook dispatches PhaseOnMCPError best-effort when an MCP call or hook fails.
func notifyMCPErrorHook(ctx context.Context, hooks contract.HookExecutor, serverID, toolName string, call contract.ToolCallRequest, errMsg string) {
	_, _ = hooks.RunPhase(ctx, contract.HookRequest{
		Phase:        contract.PhaseOnMCPError,
		Framework:    "harnest",
		InvocationID: call.InvocationID,
		SessionID:    call.SessionID,
		CallID:       call.CallID,
		Principal:    call.Principal,
		Payload: map[string]any{
			"server": serverID,
			"tool":   toolName,
			"error":  errMsg,
		},
	})
}

// errText returns err.Error() when err is non-nil or an empty string otherwise.
func errText(err error) string {
	if err == nil {
		return ""
	}
	return err.Error()
}

// copyAnyMap returns a shallow copy of src or nil when empty.
func copyAnyMap(src map[string]any) map[string]any {
	if len(src) == 0 {
		return nil
	}
	out := make(map[string]any, len(src))
	for k, v := range src {
		out[k] = v
	}
	return out
}

// mergeAnyMaps combines base and overlay into a new map.
func mergeAnyMaps(base, overlay map[string]any) map[string]any {
	out := make(map[string]any, len(base)+len(overlay))
	for k, v := range base {
		out[k] = v
	}
	for k, v := range overlay {
		out[k] = v
	}
	return out
}

// copyStrMap returns a shallow copy of src or nil when empty.
func copyStrMap(src map[string]string) map[string]string {
	if len(src) == 0 {
		return nil
	}
	out := make(map[string]string, len(src))
	for k, v := range src {
		out[k] = v
	}
	return out
}

// mergeStrMaps combines base and overlay string maps into a new map.
func mergeStrMaps(base, overlay map[string]string) map[string]string {
	out := make(map[string]string, len(base)+len(overlay))
	for k, v := range base {
		out[k] = v
	}
	for k, v := range overlay {
		out[k] = v
	}
	return out
}
