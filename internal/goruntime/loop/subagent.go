// Package loop provides the imperative SubAgentRunner handle with depth limiting and isolated sessions.
package loop

import (
	"context"
	"errors"
	"fmt"
	"sync"
	"time"

	"harnest.dev/harnest/internal/goruntime/contract"
)

// MaxSubagentDepth caps nested subagent spawning to prevent unbounded recursive delegation.
const MaxSubagentDepth = 3

// subagentDepthKey is the unexported context key tracking recursive subagent call depth.
type subagentDepthKey struct{}

// withSubagentDepth returns a child context with depth incremented by one.
func withSubagentDepth(ctx context.Context, depth int) context.Context {
	return context.WithValue(ctx, subagentDepthKey{}, depth)
}

// subagentDepthFromContext extracts the current nested subagent depth (0 at root).
func subagentDepthFromContext(ctx context.Context) int {
	if d, ok := ctx.Value(subagentDepthKey{}).(int); ok {
		return d
	}
	return 0
}

// SubAgentOptions configures an imperative SubAgentRunner handle spawned inside tools or tasks.
type SubAgentOptions struct {
	Name            string
	Runnable        contract.Runnable
	ParentSessionID string
	ParentRunID     string
	Principal       contract.Principal
	RequestTimeout  time.Duration
	Hooks           contract.HookExecutor
	OutputPolicy    *contract.OutputPolicy
	AgentPrincipal  *contract.AgentRuntimePrincipal
	Emit            contract.EmitFunc
}

// SubAgentRunner manages Start, Run, Resume, and Close lifecycle for an ephemeral subagent invocation.
type SubAgentRunner struct {
	mu                         sync.Mutex
	opts                       SubAgentOptions
	started                    bool
	closed                     bool
	seq                        int
	currentSession, currentRun string
}

// NewSubAgentRunner validates opts and returns an unstarted SubAgentRunner handle.
func NewSubAgentRunner(opts SubAgentOptions) (*SubAgentRunner, error) {
	// Reject runners without a backing Runnable so Start never succeeds on an unusable handle.
	if opts.Runnable == nil {
		return nil, errors.New("subagent runner requires a non-nil Runnable")
	}
	return &SubAgentRunner{opts: opts}, nil
}

// Start activates the runner after enforcing MaxSubagentDepth and lifecycle state checks.
func (r *SubAgentRunner) Start(ctx context.Context) error {
	r.mu.Lock()
	defer r.mu.Unlock()
	// Refuse restarting a closed handle.
	if r.closed {
		return fmt.Errorf("subagent %q is closed", r.opts.Name)
	}
	// Enforce depth ceiling upfront before launching nested agent work.
	if subagentDepthFromContext(ctx) >= MaxSubagentDepth {
		return fmt.Errorf("subagent %q exceeded MaxSubagentDepth (%d)", r.opts.Name, MaxSubagentDepth)
	}
	r.started = true
	return nil
}

// Run executes the wrapped subagent in an isolated child session while propagating hooks and suspensions.
func (r *SubAgentRunner) Run(ctx context.Context, input any, state map[string]any) (contract.RunResult, error) {
	sessionID, runID, err := r.prepareCall(ctx)
	if err != nil {
		return contract.RunResult{}, err
	}
	callCtx, cancel := withSubagentTimeout(withSubagentDepth(ctx, subagentDepthFromContext(ctx)+1), r.opts.RequestTimeout)
	defer cancel()

	target := attachParentHooks(r.opts.Runnable, r.opts.Hooks, r.opts.OutputPolicy, r.opts.AgentPrincipal)
	return target.Run(callCtx, contract.RunRequest{
		RunID:     runID,
		SessionID: sessionID,
		Input:     input,
		State:     cloneMap(state),
		Principal: r.opts.Principal,
	}, r.opts.Emit)
}

// Resume forwards a continuation resume payload to a suspended subagent inside its isolated child session.
func (r *SubAgentRunner) Resume(ctx context.Context, req contract.ResumeRequest) (contract.RunResult, error) {
	r.mu.Lock()
	closed := r.closed
	started := r.started
	r.mu.Unlock()
	// Reject resume calls on unstarted or closed handles.
	if closed || !started {
		return contract.RunResult{}, fmt.Errorf("subagent %q is not running", r.opts.Name)
	}
	callCtx, cancel := withSubagentTimeout(withSubagentDepth(ctx, subagentDepthFromContext(ctx)+1), r.opts.RequestTimeout)
	defer cancel()
	target := attachParentHooks(r.opts.Runnable, r.opts.Hooks, r.opts.OutputPolicy, r.opts.AgentPrincipal)
	return target.Resume(callCtx, req, r.opts.Emit)
}

// ResumeCurrent continues the runner's own last session using the original principal.
func (r *SubAgentRunner) ResumeCurrent(ctx context.Context, wait *contract.SuspendInfo, payload, state map[string]any) (contract.RunResult, error) {
	r.mu.Lock()
	session, run := r.currentSession, r.currentRun
	r.mu.Unlock()
	// A resume may only target a checkpoint returned by a completed child call.
	if wait == nil || session == "" {
		return contract.RunResult{}, errors.New("no active child session")
	}
	return r.Resume(ctx, contract.ResumeRequest{RunID: run, SessionID: session, Principal: r.opts.Principal, ContinuationID: wait.ContinuationID, Reason: wait.Reason, Payload: payload, State: state})
}

// Close marks the SubAgentRunner closed so subsequent Run or Start calls fail cleanly.
func (r *SubAgentRunner) Close(_ context.Context) error {
	r.mu.Lock()
	defer r.mu.Unlock()
	r.closed = true
	return nil
}

// prepareCall checks lifecycle state and depth limit while minting isolated run and session IDs.
func (r *SubAgentRunner) prepareCall(ctx context.Context) (string, string, error) {
	r.mu.Lock()
	defer r.mu.Unlock()
	// Require Start before Run and disallow reuse after Close.
	if r.closed {
		return "", "", fmt.Errorf("subagent %q is closed", r.opts.Name)
	}
	if !r.started {
		return "", "", fmt.Errorf("subagent %q must be started before Run", r.opts.Name)
	}
	if subagentDepthFromContext(ctx) >= MaxSubagentDepth {
		return "", "", fmt.Errorf("subagent %q exceeded MaxSubagentDepth (%d)", r.opts.Name, MaxSubagentDepth)
	}
	r.seq++
	runID := fmt.Sprintf("%s_sub_%s_%d", r.opts.ParentRunID, r.opts.Name, r.seq)
	sessionID := ""
	if r.opts.ParentSessionID != "" {
		sessionID = fmt.Sprintf("%s::sub:%s_%d", r.opts.ParentSessionID, r.opts.Name, r.seq)
	}
	// Keep child identity private so a caller cannot substitute the parent session on resume.
	r.currentSession, r.currentRun = sessionID, runID
	return sessionID, runID, nil
}

// withSubagentTimeout applies RequestTimeout when greater than zero.
func withSubagentTimeout(ctx context.Context, timeout time.Duration) (context.Context, context.CancelFunc) {
	if timeout > 0 {
		return context.WithTimeout(ctx, timeout)
	}
	return ctx, func() {}
}

// attachParentHooks returns a shallow clone of a child *Agent inheriting parent hooks, OutputPolicy, and AgentPrincipal when unset.
func attachParentHooks(
	target contract.Runnable,
	parentHooks contract.HookExecutor,
	parentPolicy *contract.OutputPolicy,
	parentPrincipal *contract.AgentRuntimePrincipal,
) contract.Runnable {
	child, ok := target.(*Agent)
	// Leave non-*Agent runnables (remote A2A, custom stubs) untouched.
	if !ok || child == nil {
		return target
	}
	clonedCfg, changed := inheritChildConfig(child.cfg, parentHooks, parentPolicy, parentPrincipal)
	if !changed {
		return target
	}
	return &Agent{cfg: clonedCfg}
}

// inheritChildConfig merges parent hooks ahead of child hooks and fills unset OutputPolicy and AgentPrincipal on a child copy.
func inheritChildConfig(
	cfg Config,
	parentHooks contract.HookExecutor,
	parentPolicy *contract.OutputPolicy,
	parentPrincipal *contract.AgentRuntimePrincipal,
) (Config, bool) {
	changed := false
	// Merge parent hooks ahead of any child-owned hooks so parent policies always run first.
	if parentHooks != nil {
		if cfg.Hooks == nil {
			cfg.Hooks = parentHooks
		} else {
			cfg.Hooks = mergedHookExecutor{parent: parentHooks, child: cfg.Hooks}
		}
		changed = true
	}
	if cfg.OutputPolicy == nil && parentPolicy != nil {
		p := *parentPolicy
		cfg.OutputPolicy = &p
		changed = true
	}
	if cfg.AgentPrincipal == nil && parentPrincipal != nil {
		cfg.AgentPrincipal = parentPrincipal
		changed = true
	}
	return cfg, changed
}

// mergedHookExecutor runs parent lifecycle hooks before child hooks and merges non-halting responses.
type mergedHookExecutor struct {
	parent contract.HookExecutor
	child  contract.HookExecutor
}

// RunPhase executes parent hooks first, short-circuiting on errors/drops/finishes, then runs child hooks.
func (m mergedHookExecutor) RunPhase(ctx context.Context, req contract.HookRequest) (contract.HookResponse, error) {
	pResp, err := m.parent.RunPhase(ctx, req)
	// Stop immediately when parent hooks block, drop, short-circuit, or finish the phase.
	if err != nil || hookHaltsChain(pResp) {
		return pResp, err
	}
	childReq := applyParentHookDeltaToRequest(req, pResp)
	cResp, err := m.child.RunPhase(ctx, childReq)
	// Propagate child errors, drops, or blocking responses directly to the loop.
	if err != nil || cResp.Error != "" || cResp.DropEvent {
		return cResp, err
	}
	contract.SupersedeHookRewrites(req.Phase, &pResp, cResp)
	return mergeHookResponses(pResp, cResp), nil
}

// hookHaltsChain reports whether a parent HookResponse should stop downstream child hook execution.
func hookHaltsChain(resp contract.HookResponse) bool {
	return resp.Error != "" || resp.DropEvent || resp.ShortCircuitText != nil || resp.FinishResult != nil
}

// applyParentHookDeltaToRequest copies parent state mutations, payload edits, and rewrites into a child HookRequest clone.
func applyParentHookDeltaToRequest(req contract.HookRequest, parentResp contract.HookResponse) contract.HookRequest {
	// Preserve the caller's payload map; parallel hooks may still read it.
	if len(parentResp.Payload) > 0 {
		req.Payload = mergeMaps(req.Payload, parentResp.Payload)
	}
	req.Payload = contract.ThreadHookRewrites(req.Phase, req.Payload, parentResp)
	// Skip copying when the parent hook emitted no state mutations.
	if len(parentResp.StateDelta) == 0 && len(parentResp.ServerState) == 0 {
		return req
	}
	req.State = mergeMaps(req.State, parentResp.StateDelta)
	req.ServerState = mergeMaps(req.ServerState, parentResp.ServerState)
	return req
}

// mergeHookResponses combines parent and child hook responses without letting child hooks drop parent restrictions.
func mergeHookResponses(parent, child contract.HookResponse) contract.HookResponse {
	out := parent
	out.StateDelta = mergeOptionalAnyMaps(parent.StateDelta, child.StateDelta)
	out.ServerState = mergeOptionalAnyMaps(parent.ServerState, child.ServerState)
	out.Payload = mergeOptionalAnyMaps(parent.Payload, child.Payload)
	out.Scores = mergeOptionalAnyMaps(parent.Scores, child.Scores)
	out.Headers = mergeOptionalStringMaps(parent.Headers, child.Headers)
	out.HideTools = append(append([]string(nil), parent.HideTools...), child.HideTools...)
	out.SystemDirectives = append(append([]string(nil), parent.SystemDirectives...), child.SystemDirectives...)
	out.AllowedTools = intersectAllowedTools(parent.AllowedTools, child.AllowedTools)
	applyChildHookOverrides(&out, child)
	return out
}

// applyChildHookOverrides copies scalar and pointer override fields from child when explicitly populated.
func applyChildHookOverrides(out *contract.HookResponse, child contract.HookResponse) {
	if child.ModelOverride != "" {
		out.ModelOverride = child.ModelOverride
	}
	if child.ShortCircuitText != nil {
		out.ShortCircuitText = child.ShortCircuitText
	}
	if child.FinishResult != nil {
		out.FinishResult = child.FinishResult
	}
	if child.RewrittenInput != nil {
		out.RewrittenInput = child.RewrittenInput
	}
	if child.RewrittenOutput != nil {
		out.RewrittenOutput = child.RewrittenOutput
	}
	applyChildIdentityOverrides(out, child)
}

// applyChildIdentityOverrides applies optional principal, status, and session-policy overrides from child hooks.
func applyChildIdentityOverrides(out *contract.HookResponse, child contract.HookResponse) {
	if child.Principal != nil {
		out.Principal = child.Principal
	}
	if child.AgentPrincipal != nil {
		out.AgentPrincipal = child.AgentPrincipal
	}
	if child.StatusCode != 0 {
		out.StatusCode = child.StatusCode
	}
	if child.Hidden != nil {
		out.Hidden = child.Hidden
	}
	if child.TTLSeconds != nil {
		out.TTLSeconds = child.TTLSeconds
	}
	if child.IncludeHidden != nil {
		out.IncludeHidden = child.IncludeHidden
	}
}

// mergeOptionalAnyMaps merges two optional map[string]any values while returning nil when both are empty.
func mergeOptionalAnyMaps(base, overlay map[string]any) map[string]any {
	if len(base) == 0 && len(overlay) == 0 {
		return nil
	}
	return mergeMaps(base, overlay)
}

// mergeOptionalStringMaps merges two optional string maps while returning nil when both are empty.
func mergeOptionalStringMaps(base, overlay map[string]string) map[string]string {
	if len(base) == 0 && len(overlay) == 0 {
		return nil
	}
	out := make(map[string]string, len(base)+len(overlay))
	for k, v := range base {
		out[k] = v
	}
	for k, v := range overlay {
		out[k] = v
	}
	return out
}

// intersectAllowedTools keeps the tighter allowlist when both parent and child hooks restrict AllowedTools.
// Returning a non-nil empty slice on disjoint lists ensures filterAllowedTools denies all tools instead of widening.
func intersectAllowedTools(parent, child []string) []string {
	if parent == nil {
		return append([]string(nil), child...)
	}
	if child == nil {
		return append([]string(nil), parent...)
	}
	allowed := make(map[string]struct{}, len(parent))
	for _, name := range parent {
		allowed[name] = struct{}{}
	}
	out := []string{}
	for _, name := range child {
		// Retain only tools permitted by both parent and child allowlists.
		if _, ok := allowed[name]; ok {
			out = append(out, name)
		}
	}
	return out
}
