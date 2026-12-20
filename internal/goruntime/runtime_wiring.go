// Package goruntime wires policy converters, skill learning observers, sandbox registries, asset leases, and context sinks for Harnest by Fused.
package goruntime

import (
	"context"
	"fmt"
	"io"
	"net/http"
	"os"
	"path/filepath"
	"strings"
	"sync/atomic"
	"time"

	"harnest.dev/harnest/internal/agentir"
	"harnest.dev/harnest/internal/goruntime/contract"
	"harnest.dev/harnest/internal/goruntime/evals"
	"harnest.dev/harnest/internal/goruntime/httpserver"
	"harnest.dev/harnest/internal/goruntime/sandbox"
	"harnest.dev/harnest/internal/goruntime/security"
	"harnest.dev/harnest/internal/goruntime/skills"
	features "harnest.dev/harnest/internal/nativefeatures"
)

type (
	uiSinkContextKey         struct{}
	agentNameContextKey      struct{}
	agentPrincipalContextKey struct{}
)

// UIEventSink receives validated UI events emitted during an active SSE or WebSocket turn.
type UIEventSink func(ctx context.Context, event map[string]any) error

// WithUIEventSink attaches an active-turn UI event sink to ctx for EmitUI callbacks.
func WithUIEventSink(ctx context.Context, sink UIEventSink) context.Context {
	// Avoid shadowing an outer sink with a nil callback.
	if sink == nil {
		return ctx
	}
	return context.WithValue(ctx, uiSinkContextKey{}, sink)
}

// emitUIToContextSink validates the 64 KiB cap and forwards event to any sink attached to ctx.
func emitUIToContextSink(ctx context.Context, event map[string]any) error {
	if err := contract.ValidateUIEventSize(event); err != nil {
		return err
	}
	sink, ok := ctx.Value(uiSinkContextKey{}).(UIEventSink)
	// Drop safely when no interactive SSE/WS sink is attached to this turn.
	if !ok || sink == nil {
		return nil
	}
	return sink(ctx, event)
}

// WithAgentName tags ctx with the executing agent ID so per-agent sandbox grants are enforced.
func WithAgentName(ctx context.Context, name string) context.Context {
	trimmed := strings.TrimSpace(name)
	// Keep context unchanged when no agent identifier is supplied.
	if trimmed == "" {
		return ctx
	}
	return context.WithValue(ctx, agentNameContextKey{}, trimmed)
}

// agentNameFromContext extracts the executing agent ID attached via WithAgentName.
func agentNameFromContext(ctx context.Context) string {
	name, _ := ctx.Value(agentNameContextKey{}).(string)
	return name
}

// WithAgentPrincipal attaches an AgentRuntimePrincipal to ctx for MCP tool authorization checks.
func WithAgentPrincipal(ctx context.Context, p contract.AgentRuntimePrincipal) context.Context {
	return context.WithValue(ctx, agentPrincipalContextKey{}, p)
}

// agentPrincipalFromContext retrieves an AgentRuntimePrincipal from ctx if present.
func agentPrincipalFromContext(ctx context.Context) (contract.AgentRuntimePrincipal, bool) {
	p, ok := ctx.Value(agentPrincipalContextKey{}).(contract.AgentRuntimePrincipal)
	return p, ok
}

// evalEnvEnabled reports whether online evaluation or capture was explicitly opted into with a positive sample rate.
func evalEnvEnabled() bool {
	if isEnvExplicitlyEnabled(os.Getenv("HARNEST_EVAL_ONLINE")) {
		return true
	}
	if !isEnvExplicitlyEnabled(os.Getenv("HARNEST_EVAL_CAPTURE")) {
		return false
	}
	return evals.LoadEnvConfig().CaptureSampleRate > 0
}

// isEnvExplicitlyEnabled treats 1, true, on, and yes (case-insensitive) as explicit opt-in values.
func isEnvExplicitlyEnabled(raw string) bool {
	switch strings.ToLower(strings.TrimSpace(raw)) {
	case "1", "true", "on", "yes":
		return true
	default:
		return false
	}
}

// initExtensions builds and starts declared IR extensions in topological order.
func (r *Runtime) initExtensions(ctx context.Context, opts BuildOptions) error {
	// Skip extension manager setup when the document declares no extensions.
	if len(r.Document.Extensions) == 0 {
		return nil
	}
	mgr, err := NewExtensionManager(ctx, r.Document.Extensions, opts.Extensions, opts.ExtensionFactory)
	if err != nil {
		return fmt.Errorf("init extensions: %w", err)
	}
	meta := map[string]any{
		"service":       r.Document.Metadata.Name,
		"storage_ready": r.Store != nil,
	}
	if err := mgr.Start(ctx, r.BaseDir, meta); err != nil {
		return err
	}
	r.Extensions = mgr
	return nil
}

// initSandboxRegistry populates a per-agent sandbox.Registry with all declared profiles and custom provider overrides.
func (r *Runtime) initSandboxRegistry(providers map[string]contract.SandboxExecutor) *sandbox.Registry {
	reg := sandbox.NewRegistry()
	for name := range r.Document.Sandboxes {
		// Ignore duplicate registration errors when provider overrides share a profile name.
		if r.Sandboxes != nil {
			_ = reg.RegisterProfile(name, r.Sandboxes)
		}
	}
	for name, exec := range providers {
		// Skip nil or wildcard entries when registering concrete profile names.
		if exec == nil || name == "*" {
			continue
		}
		_ = reg.RegisterProfile(name, exec)
	}
	return reg
}

// grantAgentSandboxes registers explicit non-inheriting sandbox grants for one agent spec.
func (r *Runtime) grantAgentSandboxes(id string, spec agentir.AgentSpec) {
	// Skip grant registration when no sandbox registry or grants exist.
	if r.SandboxRegistry == nil || len(spec.Sandboxes) == 0 {
		return
	}
	r.SandboxRegistry.GrantAgent(id, spec.Sandboxes)
	// Also grant under spec.Name when callers address the agent by display name rather than map key.
	if spec.Name != "" && spec.Name != id {
		r.SandboxRegistry.GrantAgent(spec.Name, spec.Sandboxes)
	}
}

// initLearningStore builds the runtime LearningStore, attaches durable persistence, and configures tool permission checks.
func (r *Runtime) initLearningStore(opts BuildOptions) (*skills.LearningStore, error) {
	// Skip learning store allocation when skills are disabled by build features.
	if !features.Skills {
		return nil, nil
	}
	ls := skills.NewLearningStore(r.Document.Runtime.Learning)
	if err := r.attachLearningPersistence(ls, opts); err != nil {
		return nil, err
	}
	if r.Document.Entrypoint.Kind == "agent" {
		if spec, ok := r.Document.Agents[r.Document.Entrypoint.ID]; ok {
			ls.SetAgentName(firstNonEmptyStr(spec.Name, r.Document.Entrypoint.ID))
			ls.SetAllowedTools(spec.Tools)
			allowed := make(map[string]bool, len(spec.Tools))
			for _, t := range spec.Tools {
				allowed[t] = true
			}
			ls.SetPermissionChecker(func(tool string) bool {
				return len(allowed) == 0 || allowed[tool]
			})
		}
	}
	return ls, nil
}

// attachLearningPersistence configures JSON file persistence for learned skill catalogs when learning is enabled.
func (r *Runtime) attachLearningPersistence(ls *skills.LearningStore, opts BuildOptions) error {
	if !learningSkillsEnabled(r.Document.Runtime.Learning) {
		return nil
	}
	path := strings.TrimSpace(opts.SkillLearningPersistencePath)
	if path == "" && strings.TrimSpace(opts.SkillLearningStorageDir) != "" {
		path = filepath.Join(strings.TrimSpace(opts.SkillLearningStorageDir), "learning_skills.json")
	}
	if path == "" && strings.TrimSpace(r.BaseDir) != "" {
		path = filepath.Join(r.BaseDir, ".harnest", "learning", "skills.json")
	}
	if path == "" {
		return nil
	}
	p, err := skills.NewJSONFileLearningPersistence(path)
	if err != nil {
		return fmt.Errorf("init learning persistence %q: %w", path, err)
	}
	ls.SetPersistence(p)
	return nil
}

// learningSkillsEnabled reports whether automatic/reviewed skill learning is enabled in the IR document.
func learningSkillsEnabled(spec *agentir.LearningRuntimeSpec) bool {
	return spec != nil && spec.SkillsEnabled
}

// learningScope returns the configured skill-learning scope, defaulting to agent-wide.
func (r *Runtime) learningScope() string {
	if r.Document.Runtime.Learning != nil && strings.TrimSpace(r.Document.Runtime.Learning.Scope) != "" {
		return strings.TrimSpace(r.Document.Runtime.Learning.Scope)
	}
	if !features.Skills {
		return "agent"
	}
	return skills.ScopeAgent
}

// defaultLearningSubject returns "" for agent-wide scope (as required by SkillReview.Review) and a non-empty key for scoped catalogs.
func (r *Runtime) defaultLearningSubject() string {
	scope := r.learningScope()
	// Agent-wide SkillReview enforces an empty subject string; scoped catalogs require a non-empty subject.
	if !features.Skills || scope == skills.ScopeAgent {
		return ""
	}
	if r.Document.Entrypoint.Kind == "agent" && strings.TrimSpace(r.Document.Entrypoint.ID) != "" {
		return strings.TrimSpace(r.Document.Entrypoint.ID)
	}
	return "default"
}

// defaultLearningSubjectForContext resolves subject from context principal/agent when learning scope is non-agent.
func (r *Runtime) defaultLearningSubjectForContext(ctx context.Context) string {
	scope := r.learningScope()
	if !features.Skills || scope == skills.ScopeAgent {
		return ""
	}
	if ap, ok := resolveActiveAgentPrincipal(ctx); ok {
		if scope == skills.ScopeTeam {
			if team, _ := ap.Claims["team_id"].(string); strings.TrimSpace(team) != "" {
				return strings.TrimSpace(team)
			}
		}
		if scope == skills.ScopeOrganization {
			if tenant, _ := ap.Claims["tenant_id"].(string); strings.TrimSpace(tenant) != "" {
				return strings.TrimSpace(tenant)
			}
		}
		if strings.TrimSpace(ap.Subject) != "" {
			return strings.TrimSpace(ap.Subject)
		}
	}
	return firstNonEmptyStr(agentNameFromContext(ctx), r.defaultLearningSubject())
}

// skillDecisionFunc adapts DecisionProvider or SkillRanker into a skills.DecisionFunc.
func (r *Runtime) skillDecisionFunc() skills.DecisionFunc {
	// Omit decision adapter when skills are compiled out of slim binaries.
	if !features.Skills {
		return nil
	}
	if r.DecisionProvider != nil {
		return skills.DecisionFuncFromProvider(r.DecisionProvider, "Select relevant skills for the user request.")
	}
	if r.SkillRanker != nil {
		ranker := r.SkillRanker
		return func(ctx context.Context, query string, candidates []skills.Summary) (map[string]float64, error) {
			return ranker.RankSkills(ctx, query, candidates, "Select relevant skills for the user request.")
		}
	}
	return nil
}

// outboundURLChecker returns PermissionPolicy.AllowURL when the IR explicitly declared a PermissionsSpec.
func (r *Runtime) outboundURLChecker() func(string) error {
	// Leave outbound dials unconstrained only when no Permissions block was declared in IR.
	if r.permSpec == nil || r.Permissions == nil {
		return nil
	}
	return r.Permissions.AllowURL
}

// hasFilesystemPolicy reports whether the IR explicitly declared filesystem read-only or read-write roots.
func (r *Runtime) hasFilesystemPolicy() bool {
	if r.permSpec == nil || r.Permissions == nil {
		return false
	}
	return len(r.permSpec.FilesystemReadOnly) > 0 || len(r.permSpec.FilesystemReadWrite) > 0
}

// loadAgentInstruction reads inline or file instructions and enforces AllowRead when filesystem roots are declared.
func (r *Runtime) loadAgentInstruction(spec *agentir.InstructionSpec) (string, error) {
	if spec != nil && spec.File != nil && strings.TrimSpace(*spec.File) != "" && r.hasFilesystemPolicy() {
		target := strings.TrimSpace(*spec.File)
		if !filepath.IsAbs(target) {
			if err := r.Permissions.AllowRead(filepath.Join(r.BaseDir, target)); err != nil {
				return "", err
			}
		}
	}
	return loadInstruction(r.BaseDir, spec)
}

// CheckURL enforces the runtime PermissionPolicy outbound allowlist when configured.
func (r *Runtime) CheckURL(rawURL string) error {
	if r.Permissions == nil {
		return fmt.Errorf("permission policy unavailable")
	}
	return r.Permissions.AllowURL(rawURL)
}

// CheckRead enforces the runtime PermissionPolicy filesystem read allowlist when configured.
func (r *Runtime) CheckRead(path string) error {
	if r.Permissions == nil {
		return fmt.Errorf("permission policy unavailable")
	}
	return r.Permissions.AllowRead(path)
}

// CheckWrite enforces the runtime PermissionPolicy filesystem write allowlist when configured.
func (r *Runtime) CheckWrite(path string) error {
	if r.Permissions == nil {
		return fmt.Errorf("permission policy unavailable")
	}
	return r.Permissions.AllowWrite(path)
}

// dialMCPServer connects via connectMCPWithOptions when available, falling back to legacy connectMCP.
func dialMCPServer(ctx context.Context, id string, spec agentir.MCPServerSpec, hc *http.Client, opts mcpConnectOptions) (mcpClient, error) {
	// Prefer option-aware dial so URLChecker and ApprovalOnDeny policies are applied during connection.
	if connectMCPWithOptions != nil {
		return connectMCPWithOptions(ctx, id, spec, hc, opts)
	}
	if connectMCP == nil {
		return nil, fmt.Errorf("MCP transport not linked")
	}
	return connectMCP(ctx, id, spec, hc)
}

// buildHTTPToolExecutorWithChecker resolves env placeholders and attaches an optional URL allowlist checker.
func buildHTTPToolExecutorWithChecker(spec agentir.ToolSpec, hc *http.Client, urlChecker func(string) error) (contract.ToolExecutor, error) {
	// Reject HTTP tools without a declared URL since there is no target endpoint to call.
	if spec.Runtime.URL == nil || strings.TrimSpace(*spec.Runtime.URL) == "" {
		return nil, fmt.Errorf("http tool %q requires a non-empty url", spec.Name)
	}
	expanded := strings.TrimSpace(os.ExpandEnv(*spec.Runtime.URL))
	// Fail fast when env expansion produces an empty URL.
	if expanded == "" {
		return nil, fmt.Errorf("http tool %q url expanded to empty string", spec.Name)
	}
	return &httpToolExecutor{url: expanded, hc: hc, urlChecker: urlChecker}, nil
}

// resolveOutputPolicy merges per-agent OutputPolicySpec overrides onto the global BuildOptions policy.
func resolveOutputPolicy(global *contract.OutputPolicy, spec *agentir.OutputPolicySpec) *contract.OutputPolicy {
	// Keep the caller's global policy verbatim when the agent declares no override.
	if spec == nil {
		return global
	}
	out := contract.DefaultOutputPolicy()
	if global != nil {
		out = *global
	}
	applyOutputBool(&out.ToolActivity, spec.ToolActivity)
	applyOutputBool(&out.SubagentMessages, spec.SubagentMessages)
	applyOutputBool(&out.Thinking, spec.Thinking)
	applyOutputBool(&out.DecisionResults, spec.DecisionResults)
	applyOutputBool(&out.AgentMetadata, spec.AgentMetadata)
	applyOutputBool(&out.PersistRawAgentMetadata, spec.PersistRawAgentMetadata)
	// Honor explicit AgentMetadataMode override (suppress, normalized, or raw) without mutating global policy.
	if spec.AgentMetadataMode != nil {
		if mode := strings.ToLower(strings.TrimSpace(*spec.AgentMetadataMode)); mode != "" {
			out.AgentMetadataMode = contract.AgentMetadataMode(mode)
		}
	}
	return &out
}

// applyOutputBool copies an optional boolean override when non-nil.
func applyOutputBool(dst *bool, src *bool) {
	if src != nil {
		*dst = *src
	}
}

// convertTokenPolicy maps an IR TokenPolicySpec into a contract.TokenPolicy including MaxTotalTokens and OnExceed.
func convertTokenPolicy(spec *agentir.TokenPolicySpec) *contract.TokenPolicy {
	if spec == nil {
		return nil
	}
	out := &contract.TokenPolicy{DryRun: spec.DryRun}
	applyPositiveInt(&out.MaxInputTokens, spec.MaxInputTokens)
	applyPositiveInt(&out.MaxOutputTokens, spec.MaxOutputTokens)
	// Preserve MaxTotalTokens independently so input+output sum is enforced separately from MaxInputTokens.
	applyPositiveInt(&out.MaxTotalTokens, spec.MaxTotalTokens)
	applyPositiveInt(&out.KeepRecentTurns, spec.KeepRecentTurns)
	applyPositiveInt(&out.MaxToolResultChars, spec.MaxToolResultChars)
	if spec.OnExceed != nil {
		out.OnExceed = strings.ToLower(strings.TrimSpace(*spec.OnExceed))
	}
	return out
}

// applyPositiveInt copies src into dst when src points to a strictly positive integer.
func applyPositiveInt(dst, src *int) {
	if src != nil && *src > 0 {
		*dst = *src
	}
}

// assetLeaseStore matches AssetStore implementations supporting transient media leases.
type assetLeaseStore interface {
	BindLease(ctx context.Context, assetID, leaseID string) error
	ReleaseLease(ctx context.Context, leaseID string) error
	HasLeases(assetID string) bool
}

// BindAssetLease attaches a transient lease ID to prevent deletion of an in-flight media asset.
func (r *Runtime) BindAssetLease(ctx context.Context, assetID, leaseID string) error {
	ls, ok := r.Assets.(assetLeaseStore)
	if !ok {
		return fmt.Errorf("asset store does not support leases")
	}
	return ls.BindLease(ctx, assetID, leaseID)
}

// ReleaseAssetLease releases a transient media lease once the associated run finishes.
func (r *Runtime) ReleaseAssetLease(ctx context.Context, leaseID string) error {
	ls, ok := r.Assets.(assetLeaseStore)
	if !ok {
		return fmt.Errorf("asset store does not support leases")
	}
	return ls.ReleaseLease(ctx, leaseID)
}

// AssetHasLeases reports whether assetID currently holds any active transient lease.
func (r *Runtime) AssetHasLeases(assetID string) bool {
	ls, ok := r.Assets.(assetLeaseStore)
	if !ok {
		return false
	}
	return ls.HasLeases(assetID)
}

// requireSkillReview resolves the tenant-scoped SkillReview handle or fails if skill learning is unavailable.
func (r *Runtime) requireSkillReview(subject string) (*skills.SkillReview, error) {
	// Refuse review handles when skills are compiled out or skill learning is disabled.
	if !features.Skills || r.SkillLearning == nil {
		return nil, fmt.Errorf("skill learning is not enabled")
	}
	return r.SkillLearning.Review(subject)
}

// SkillReviewList lists all skill candidates for subject for HTTP or Playground review routes.
func (r *Runtime) SkillReviewList(ctx context.Context, subject string) ([]skills.SkillCandidate, error) {
	rev, err := r.requireSkillReview(subject)
	if err != nil {
		return nil, err
	}
	return rev.List(ctx)
}

// SkillReviewGet fetches one skill candidate version for subject by version identifier.
func (r *Runtime) SkillReviewGet(ctx context.Context, subject, version string) (skills.SkillCandidate, bool, error) {
	items, err := r.SkillReviewList(ctx, subject)
	if err != nil {
		return skills.SkillCandidate{}, false, err
	}
	for _, cand := range items {
		if cand.Version == version {
			return cand, true, nil
		}
	}
	return skills.SkillCandidate{}, false, nil
}

// SkillReviewPropose drafts a new learned skill candidate for subject.
func (r *Runtime) SkillReviewPropose(ctx context.Context, subject string, cand skills.SkillCandidate) (skills.SkillCandidate, error) {
	rev, err := r.requireSkillReview(subject)
	if err != nil {
		return skills.SkillCandidate{}, err
	}
	return rev.ProposeDraft(ctx, cand)
}

// SkillReviewEvaluate runs held-out evaluation cases against a candidate version for subject.
func (r *Runtime) SkillReviewEvaluate(ctx context.Context, subject, version string, cases []string, run skills.EvalRunner) (skills.SkillEvaluation, error) {
	rev, err := r.requireSkillReview(subject)
	if err != nil {
		return skills.SkillEvaluation{}, err
	}
	return rev.Evaluate(ctx, version, cases, run)
}

// SkillReviewApprove promotes an evaluated candidate version to active and ensures live catalog activation.
func (r *Runtime) SkillReviewApprove(ctx context.Context, subject, version string) (skills.SkillCandidate, error) {
	rev, err := r.requireSkillReview(subject)
	if err != nil {
		return skills.SkillCandidate{}, err
	}
	cand, err := rev.Approve(ctx, version)
	if err != nil {
		return skills.SkillCandidate{}, err
	}
	// Mount the live learned skill source on the runtime loader when available.
	if r.Skills != nil {
		_, _ = r.SkillLearning.ActivateOnLoader(r.Skills, subject)
	}
	return cand, nil
}

// SkillReviewReject rejects a pending candidate version for subject.
func (r *Runtime) SkillReviewReject(ctx context.Context, subject, version string) (skills.SkillCandidate, error) {
	rev, err := r.requireSkillReview(subject)
	if err != nil {
		return skills.SkillCandidate{}, err
	}
	return rev.Reject(ctx, version)
}

// SkillReviewRollback reverts the active learned skill catalog for subject to version.
func (r *Runtime) SkillReviewRollback(ctx context.Context, subject, version string) (skills.SkillCandidate, error) {
	rev, err := r.requireSkillReview(subject)
	if err != nil {
		return skills.SkillCandidate{}, err
	}
	return rev.Rollback(ctx, version)
}

// SkillReviewRetire retires an active or candidate version from the learned skill catalog for subject.
func (r *Runtime) SkillReviewRetire(ctx context.Context, subject, version string) (skills.SkillCandidate, error) {
	rev, err := r.requireSkillReview(subject)
	if err != nil {
		return skills.SkillCandidate{}, err
	}
	return rev.Retire(ctx, version)
}

// SkillReviewObserveRun records a completed run observation into subject's SkillReview engine.
func (r *Runtime) SkillReviewObserveRun(ctx context.Context, subject string, obs skills.RunObservation) (bool, error) {
	rev, err := r.requireSkillReview(subject)
	if err != nil {
		return false, err
	}
	return rev.ObserveRun(ctx, obs)
}

// ActivateLearnedSkills mounts subject's active learned skill catalog onto r.Skills.
func (r *Runtime) ActivateLearnedSkills(subject string) (*skills.LearnedSkillSource, error) {
	// Refuse activation when skills are compiled out or skill learning is disabled.
	if !features.Skills || r.SkillLearning == nil {
		return nil, fmt.Errorf("skill learning is not enabled")
	}
	// Lazily initialize a loader when static bundle skills were absent.
	if r.Skills == nil {
		loader, err := skills.NewLoader(r.BaseDir, r.Document.Skills)
		if err != nil {
			return nil, fmt.Errorf("init skills loader: %w", err)
		}
		r.Skills = loader
	}
	return r.SkillLearning.ActivateOnLoader(r.Skills, subject)
}

// learningObserverRunnable wraps an agent Runnable to report completed runs to SkillReview.ObserveRun.
type learningObserverRunnable struct {
	agentName string
	rt        *Runtime
	inner     contract.Runnable
}

// wrapWithLearningObserver attaches automatic ObserveRun reporting when skill learning is enabled.
func (r *Runtime) wrapWithLearningObserver(id string, spec agentir.AgentSpec, inner contract.Runnable) contract.Runnable {
	// Skip wrapping entirely when skills are excluded by build features or learning is disabled.
	if !features.Skills || !learningSkillsEnabled(r.Document.Runtime.Learning) || r.SkillLearning == nil {
		return inner
	}
	return &learningObserverRunnable{
		agentName: firstNonEmptyStr(spec.Name, id),
		rt:        r,
		inner:     inner,
	}
}

// Run executes the wrapped agent with agent-name context tagging and observes the completed run for skill learning.
func (l *learningObserverRunnable) Run(ctx context.Context, req contract.RunRequest, emit contract.EmitFunc) (contract.RunResult, error) {
	ctx = WithAgentName(ctx, l.agentName)
	var tools []string
	var toolErr bool
	wrappedEmit := func(ev contract.StreamEvent) {
		recordObservedEvent(ev, &tools, &toolErr)
		if emit != nil {
			emit(ev)
		}
	}
	res, err := l.inner.Run(ctx, req, wrappedEmit)
	l.observeCompletion(ctx, req.RunID, req.Principal, res, err, tools, toolErr)
	return res, err
}

// Resume forwards resume calls with agent-name context tagging and observes completed resumes for skill learning.
func (l *learningObserverRunnable) Resume(ctx context.Context, req contract.ResumeRequest, emit contract.EmitFunc) (contract.RunResult, error) {
	ctx = WithAgentName(ctx, l.agentName)
	var tools []string
	var toolErr bool
	wrappedEmit := func(ev contract.StreamEvent) {
		recordObservedEvent(ev, &tools, &toolErr)
		if emit != nil {
			emit(ev)
		}
	}
	res, err := l.inner.Resume(ctx, req, wrappedEmit)
	l.observeCompletion(ctx, req.RunID, req.Principal, res, err, tools, toolErr)
	return res, err
}

// recordObservedEvent extracts tool names and error flags from emitted stream events for skill observation.
func recordObservedEvent(ev contract.StreamEvent, tools *[]string, toolErr *bool) {
	if ev.Type == "tool.call" || ev.Type == "response.tool_call" {
		if name, ok := ev.Data["name"].(string); ok && name != "" {
			*tools = append(*tools, name)
		}
	}
	if ev.Type == "tool.result" || ev.Type == "response.tool_result" {
		if isErr, ok := ev.Data["is_err"].(bool); ok && isErr {
			*toolErr = true
		}
	}
}

// observeCompletion resolves the tenant subject and records terminal runs on SkillReview.
func (l *learningObserverRunnable) observeCompletion(
	ctx context.Context,
	runID string,
	principal contract.Principal,
	res contract.RunResult,
	runErr error,
	tools []string,
	toolErr bool,
) {
	// Skip non-terminal runs such as suspended approvals.
	if res.Status == contract.StatusSuspended {
		return
	}
	scope := l.rt.learningScope()
	subject := ""
	// Resolve tenant subjects only when learning scope is not agent-wide.
	if scope != skills.ScopeAgent {
		resolved, err := skills.ResolveSubject(scope, principal)
		if err != nil {
			return
		}
		subject = resolved
	}
	status := string(res.Status)
	if runErr != nil {
		status = string(contract.StatusFailed)
	}
	_, _ = l.rt.SkillReviewObserveRun(ctx, subject, skills.RunObservation{
		AgentName:    l.agentName,
		InvocationID: runID,
		Subject:      subject,
		Tools:        tools,
		ToolErrors:   toolErr,
		Status:       status,
	})
}

// assetLeaseSeq generates unique lease and callback invocation IDs without external dependencies.
var assetLeaseSeq atomic.Uint64

// attachUIEventSink binds an httpserver UIEventSinkCallback onto ctx using goruntime's sink key.
func attachUIEventSink(ctx context.Context, sink httpserver.UIEventSinkCallback) context.Context {
	if sink == nil {
		return ctx
	}
	return WithUIEventSink(ctx, UIEventSink(sink))
}

// Optional MCP hooks populated by wire_mcp.go when MCP support is linked.
var (
	mcpCapabilityTools    func(client mcpClient) []contract.ToolSchema
	callMCPCapabilityTool func(ctx context.Context, client mcpClient, name string, args map[string]any) (contract.ToolCallResult, bool, error)
	startMCPSubscription  func(ctx context.Context, client mcpClient, uris []string) (io.Closer, error)
)

// mcpCapabilityToolExecutor dispatches MCP resource and prompt capability tools through authorization and hooks.
type mcpCapabilityToolExecutor struct {
	serverID string
	client   mcpClient
	toolName string
	hooks    contract.HookExecutor
}

// Execute invokes the bound MCP capability tool wrapped with principal authorization and MCP lifecycle hooks.
func (e *mcpCapabilityToolExecutor) Execute(ctx context.Context, call contract.ToolCallRequest) (contract.ToolCallResult, error) {
	return executeMCPCapabilityWithHooks(ctx, e.hooks, e.serverID, e.client, e.toolName, call)
}

// skillSelectionOptions holds resolved defaults for DecisionSkillSelector construction.
type skillSelectionOptions struct {
	instructions      string
	maxCandidates     int
	timeout           time.Duration
	fallbackToKeyword bool
}

// resolveSkillSelectionOptions captures BuildOptions defaults for DecisionSkillSelector.
func resolveSkillSelectionOptions(opts BuildOptions) skillSelectionOptions {
	maxCand := opts.SkillSelectionMaxCandidates
	// Default maxCandidates to 30 so decision skill selection stays bounded unless overridden.
	if maxCand <= 0 {
		maxCand = 30
	}
	return skillSelectionOptions{
		instructions:      strings.TrimSpace(opts.SkillSelectionInstructions),
		maxCandidates:     maxCand,
		timeout:           opts.SkillSelectionTimeout,
		fallbackToKeyword: opts.SkillSelectionFallbackToKeyword,
	}
}

// mergeSkillSelectionSpec overlays per-agent IR SkillSelectionSpec overrides onto BuildOptions defaults.
func mergeSkillSelectionSpec(base skillSelectionOptions, spec *agentir.SkillSelectionSpec) skillSelectionOptions {
	out := base
	if spec == nil {
		return out
	}
	if spec.Instructions != nil && strings.TrimSpace(*spec.Instructions) != "" {
		out.instructions = strings.TrimSpace(*spec.Instructions)
	}
	if spec.MaxCandidates != nil && *spec.MaxCandidates > 0 {
		out.maxCandidates = *spec.MaxCandidates
	}
	if spec.TimeoutSeconds != nil && *spec.TimeoutSeconds > 0 {
		out.timeout = time.Duration(*spec.TimeoutSeconds) * time.Second
	}
	mergeSkillFallback(&out.fallbackToKeyword, spec.Fallback)
	return out
}

// mergeSkillFallback updates fallbackToKeyword from an explicit IR fallback mode string.
func mergeSkillFallback(dst *bool, raw *string) {
	if raw == nil {
		return
	}
	switch strings.ToLower(strings.TrimSpace(*raw)) {
	case "keyword", "lexical":
		*dst = true
	case "error", "none", "strict":
		*dst = false
	}
}

// checkSkillReadPermissions verifies local skill directories pass AllowRead when filesystem policy is declared.
func (r *Runtime) checkSkillReadPermissions() error {
	if !r.hasFilesystemPolicy() {
		return nil
	}
	for id, spec := range r.Document.Skills {
		p := strings.TrimSpace(spec.Path)
		if p == "" {
			continue
		}
		target := p
		if !filepath.IsAbs(target) {
			target = filepath.Join(r.BaseDir, target)
		}
		if err := r.Permissions.AllowRead(target); err != nil {
			return fmt.Errorf("skill %q read denied: %w", id, err)
		}
	}
	return nil
}

// urlPolicyRoundTripper enforces an outbound URL allowlist checker before dialing any HTTP request.
type urlPolicyRoundTripper struct {
	base    http.RoundTripper
	checker func(string) error
}

// RoundTrip checks req.URL against checker and delegates to base when approved.
func (rt urlPolicyRoundTripper) RoundTrip(req *http.Request) (*http.Response, error) {
	if rt.checker != nil && req != nil && req.URL != nil {
		if err := rt.checker(req.URL.String()); err != nil {
			return nil, fmt.Errorf("outbound url denied: %w", err)
		}
	}
	base := rt.base
	if base == nil {
		base = http.DefaultTransport
	}
	return base.RoundTrip(req)
}

// wrapHTTPClientWithURLPolicy clones hc and wraps its Transport with urlPolicyRoundTripper when checker is non-nil.
func wrapHTTPClientWithURLPolicy(hc *http.Client, checker func(string) error) *http.Client {
	if checker == nil {
		return hc
	}
	var out http.Client
	if hc != nil {
		out = *hc
	}
	out.Transport = urlPolicyRoundTripper{base: out.Transport, checker: checker}
	return &out
}

// agentContextRunnable attaches executing agent name onto ctx before delegating Run and Resume.
type agentContextRunnable struct {
	name  string
	inner contract.Runnable
}

// wrapWithAgentContext tags calls to inner with name for per-agent sandbox grant enforcement.
func wrapWithAgentContext(name string, inner contract.Runnable) contract.Runnable {
	if inner == nil || strings.TrimSpace(name) == "" {
		return inner
	}
	return &agentContextRunnable{name: strings.TrimSpace(name), inner: inner}
}

// Run tags ctx with the executing agent name and delegates to inner.Run.
func (a *agentContextRunnable) Run(ctx context.Context, req contract.RunRequest, emit contract.EmitFunc) (contract.RunResult, error) {
	return a.inner.Run(WithAgentName(ctx, a.name), req, emit)
}

// Resume tags ctx with the executing agent name and delegates to inner.Resume.
func (a *agentContextRunnable) Resume(ctx context.Context, req contract.ResumeRequest, emit contract.EmitFunc) (contract.RunResult, error) {
	return a.inner.Resume(WithAgentName(ctx, a.name), req, emit)
}

// effectiveMCPOnDeny selects per-server approval.onDeny over the runtime-wide default policy.
func effectiveMCPOnDeny(spec agentir.MCPServerSpec, fallback string) string {
	if spec.Approval != nil && spec.Approval.OnDeny != nil {
		if trimmed := strings.ToLower(strings.TrimSpace(*spec.Approval.OnDeny)); trimmed != "" {
			return trimmed
		}
	}
	return strings.ToLower(strings.TrimSpace(fallback))
}

// resolveMCPOnDenyForTool checks client.ApprovalOnDenyForTool before falling back to serverOnDeny.
func resolveMCPOnDenyForTool(client mcpClient, toolName, serverOnDeny string) string {
	type toolOnDenyProvider interface {
		ApprovalOnDenyForTool(string) string
	}
	if p, ok := client.(toolOnDenyProvider); ok {
		if policy := strings.ToLower(strings.TrimSpace(p.ApprovalOnDenyForTool(toolName))); policy != "" {
			return policy
		}
	}
	return strings.ToLower(strings.TrimSpace(serverOnDeny))
}

// buildMCPToolOptions builds loop ToolOptionsSpec carrying MCP approval metadata and resolved onDeny policy.
func buildMCPToolOptions(client mcpClient, toolName, onDeny string) *agentir.ToolOptionsSpec {
	approval := client.ApprovalForTool(toolName)
	if approval == nil && onDeny == "" {
		return nil
	}
	opts := &agentir.ToolOptionsSpec{Approval: approval}
	if onDeny != "" {
		d := onDeny
		opts.OnDeny = &d
	}
	return opts
}

// policyAssetStore enforces filesystem PermissionPolicy.AllowWrite on asset mutations while forwarding metadata and lease methods.
type policyAssetStore struct {
	inner contract.AssetStore
	perms *security.PermissionPolicy
	root  string
}

// wrapAssetStoreWithPolicy wraps filesystem AssetStores with policyAssetStore when filesystem policy is declared.
func (r *Runtime) wrapAssetStoreWithPolicy() {
	if r.Assets == nil || !r.hasFilesystemPolicy() {
		return
	}
	spec := r.Document.Runtime.Storage.Assets
	if spec == nil {
		return
	}
	kind := strings.ToLower(strings.TrimSpace(spec.Kind))
	if kind != "filesystem" && kind != "fs" {
		return
	}
	r.Assets = &policyAssetStore{
		inner: r.Assets,
		perms: r.Permissions,
		root:  resolveAssetRoot(spec, r.BaseDir),
	}
}

// Put verifies filesystem write permission before forwarding to inner.Put.
func (p *policyAssetStore) Put(ctx context.Context, req contract.AssetPutRequest) (*contract.AssetRecord, error) {
	if p.perms != nil {
		if err := p.perms.AllowWrite(p.root); err != nil {
			return nil, fmt.Errorf("asset write denied: %w", err)
		}
	}
	return p.inner.Put(ctx, req)
}

// Get forwards asset reads to inner.Get.
func (p *policyAssetStore) Get(ctx context.Context, assetID string) (*contract.AssetRecord, error) {
	return p.inner.Get(ctx, assetID)
}

// Delete verifies filesystem write permission before forwarding to inner.Delete.
func (p *policyAssetStore) Delete(ctx context.Context, assetID string) error {
	if p.perms != nil {
		if err := p.perms.AllowWrite(p.root); err != nil {
			return fmt.Errorf("asset write denied: %w", err)
		}
	}
	return p.inner.Delete(ctx, assetID)
}

// Stat forwards metadata lookups to inner when supported, otherwise strips Data from Get.
func (p *policyAssetStore) Stat(ctx context.Context, assetID string) (*contract.AssetRecord, error) {
	if sp, ok := p.inner.(assetStatProvider); ok {
		return sp.Stat(ctx, assetID)
	}
	rec, err := p.inner.Get(ctx, assetID)
	if err != nil || rec == nil {
		return rec, err
	}
	cp := *rec
	cp.Data = nil
	return &cp, nil
}

// URL forwards asset URL lookups to inner when supported.
func (p *policyAssetStore) URL(ctx context.Context, assetID string) (string, error) {
	if up, ok := p.inner.(assetPlainURLProvider); ok {
		return up.URL(ctx, assetID)
	}
	if up, ok := p.inner.(assetURLProvider); ok {
		return up.URL(ctx, assetID)
	}
	return "", fmt.Errorf("asset store does not support URL lookup")
}

// BindLease forwards transient asset lease binding to inner when supported.
func (p *policyAssetStore) BindLease(ctx context.Context, assetID, leaseID string) error {
	if ls, ok := p.inner.(assetLeaseStore); ok {
		return ls.BindLease(ctx, assetID, leaseID)
	}
	return fmt.Errorf("asset store does not support leases")
}

// MarkTransient forwards transient asset marking to inner when supported.
func (p *policyAssetStore) MarkTransient(assetID string) error {
	type transientMarker interface {
		MarkTransient(assetID string) error
	}
	if tm, ok := p.inner.(transientMarker); ok {
		return tm.MarkTransient(assetID)
	}
	return fmt.Errorf("asset store does not support transient marking")
}

// ReleaseLease forwards transient asset lease release to inner when supported.
func (p *policyAssetStore) ReleaseLease(ctx context.Context, leaseID string) error {
	if ls, ok := p.inner.(assetLeaseStore); ok {
		return ls.ReleaseLease(ctx, leaseID)
	}
	return fmt.Errorf("asset store does not support leases")
}

// HasLeases forwards active lease checks to inner when supported.
func (p *policyAssetStore) HasLeases(assetID string) bool {
	if ls, ok := p.inner.(assetLeaseStore); ok {
		return ls.HasLeases(assetID)
	}
	return false
}

// assetLeaseRunnable binds transient leases for asset IDs referenced in Run/Resume inputs and releases them on return.
type assetLeaseRunnable struct {
	rt    *Runtime
	inner contract.Runnable
}

// wrapWithAssetLeases wraps inner so referenced uploaded assets remain pinned for the duration of each Run/Resume.
func wrapWithAssetLeases(rt *Runtime, inner contract.Runnable) contract.Runnable {
	if rt == nil || inner == nil {
		return inner
	}
	return &assetLeaseRunnable{rt: rt, inner: inner}
}

// Run binds leases for any asset_ids found in req.Input and releases them once inner.Run finishes.
func (a *assetLeaseRunnable) Run(ctx context.Context, req contract.RunRequest, emit contract.EmitFunc) (contract.RunResult, error) {
	leaseID := a.bindInputAssets(ctx, req.RunID, req.Input)
	if leaseID != "" {
		defer func() { _ = a.rt.ReleaseAssetLease(context.Background(), leaseID) }()
	}
	return a.inner.Run(ctx, req, emit)
}

// Resume binds leases for any asset_ids found in req.Payload and releases them once inner.Resume finishes.
func (a *assetLeaseRunnable) Resume(ctx context.Context, req contract.ResumeRequest, emit contract.EmitFunc) (contract.RunResult, error) {
	leaseID := a.bindInputAssets(ctx, req.RunID, req.Payload)
	if leaseID != "" {
		defer func() { _ = a.rt.ReleaseAssetLease(context.Background(), leaseID) }()
	}
	return a.inner.Resume(ctx, req, emit)
}

// bindInputAssets extracts string IDs under "asset_ids" and binds a shared transient lease ID when any exist.
func (a *assetLeaseRunnable) bindInputAssets(ctx context.Context, runID string, input any) string {
	ids := extractAssetIDs(input)
	if len(ids) == 0 || a.rt == nil {
		return ""
	}
	leaseID := fmt.Sprintf("lease-%s-%d", firstNonEmptyStr(runID, "run"), assetLeaseSeq.Add(1))
	bound := false
	for _, id := range ids {
		if err := a.rt.BindAssetLease(ctx, id, leaseID); err == nil {
			bound = true
		}
	}
	if !bound {
		return ""
	}
	return leaseID
}

// agentNameContextKey and unitCallMetaContextKey hold runtime identity metadata for units and hooks.
type unitCallMetaContextKey struct{}

// unitCallMeta carries normalized agent hierarchy, framework, idempotency key, and request metadata for unit runtimes.
type unitCallMeta struct {
	framework       string
	agentName       string
	parentAgentName string
	depth           int
	isRoot          bool
	idempotencyKey  string
	metadata        map[string]any
}

// unitCallMetaAttachers are registered by optional unit wiring files (WASM, process_unit, python_unit).
var unitCallMetaAttachers []func(context.Context, unitCallMeta) context.Context

// attachUnitCallMetadata stores meta in ctx and forwards it to every registered unit runtime attacher.
func attachUnitCallMetadata(ctx context.Context, meta unitCallMeta) context.Context {
	out := context.WithValue(ctx, unitCallMetaContextKey{}, meta)
	for _, fn := range unitCallMetaAttachers {
		if fn != nil {
			out = fn(out, meta)
		}
	}
	return out
}

// agentCallMetaFromContext retrieves unitCallMeta previously attached to ctx.
func agentCallMetaFromContext(ctx context.Context) (unitCallMeta, bool) {
	if ctx == nil {
		return unitCallMeta{}, false
	}
	meta, ok := ctx.Value(unitCallMetaContextKey{}).(unitCallMeta)
	return meta, ok
}

// evalEnvConfig loads online evaluation environment settings via evals.LoadEnvConfig.
func evalEnvConfig() evals.EnvConfig {
	return evals.LoadEnvConfig()
}

// prepareAgentContext binds the agent name onto ctx and returns a no-op release callback.
func (a *agentContextRunnable) prepareAgentContext(ctx context.Context, _ contract.EmitFunc) (context.Context, func()) {
	return WithAgentName(ctx, a.name), func() {}
}

// FilterAuthorizedMCPTools returns only the MCP tools principal is allowed to invoke on mcpID.
func (r *Runtime) FilterAuthorizedMCPTools(mcpID string, principal contract.AgentRuntimePrincipal) []contract.ToolSchema {
	client, ok := r.MCPClients[mcpID]
	if !ok || client == nil {
		return nil
	}
	type toolFilterProvider interface {
		FilterAuthorizedTools(contract.AgentRuntimePrincipal) []contract.ToolSchema
	}
	if fp, ok := client.(toolFilterProvider); ok {
		return fp.FilterAuthorizedTools(principal)
	}
	if auth, ok := client.(mcpAuthorizer); ok {
		var allowed []contract.ToolSchema
		for _, tool := range client.Tools() {
			if auth.AuthorizeTool(tool.Name, principal) == nil {
				allowed = append(allowed, tool)
			}
		}
		return allowed
	}
	return client.Tools()
}

// observationTracker tracks executed tool names, errors, and overlapping concurrent calls across stream events.
type observationTracker struct {
	tools   []string
	inFlight map[string]struct{}
	toolErr bool
	overlap bool
}

// newObservationTracker initializes an empty observationTracker.
func newObservationTracker() *observationTracker {
	return &observationTracker{inFlight: make(map[string]struct{})}
}

// record updates tracked tools, error status, and overlap detection from one stream event.
func (o *observationTracker) record(ev contract.StreamEvent) {
	if ev.Type == "tool.call" || ev.Type == "response.tool_call" {
		o.recordToolCall(ev.Data)
		return
	}
	if ev.Type == "tool.result" || ev.Type == "response.tool_result" {
		o.recordToolResult(ev.Data)
	}
}

// recordToolCall captures invoked tool name and detects overlapping in-flight tool calls.
func (o *observationTracker) recordToolCall(data map[string]any) {
	if name, ok := data["name"].(string); ok && name != "" {
		o.tools = append(o.tools, name)
	}
	if callID, ok := data["call_id"].(string); ok && callID != "" {
		o.inFlight[callID] = struct{}{}
		if len(o.inFlight) > 1 {
			o.overlap = true
		}
	}
}

// recordToolResult clears in-flight call tracking and records tool error flags.
func (o *observationTracker) recordToolResult(data map[string]any) {
	if callID, ok := data["call_id"].(string); ok && callID != "" {
		delete(o.inFlight, callID)
	}
	if isErr, ok := data["is_err"].(bool); ok && isErr {
		o.toolErr = true
	}
	if isErr, ok := data["is_error"].(bool); ok && isErr {
		o.toolErr = true
	}
}

// snapshot returns collected tool names, whether any tool errored, and whether overlapping calls occurred.
func (o *observationTracker) snapshot() ([]string, bool, bool) {
	return append([]string(nil), o.tools...), o.toolErr, o.overlap
}

// extractAssetIDs pulls asset ID strings from an input map's "asset_id" or "asset_ids" fields.
func extractAssetIDs(input any) []string {
	m, ok := input.(map[string]any)
	if !ok || m == nil {
		return nil
	}
	var out []string
	if single, ok := m["asset_id"].(string); ok && strings.TrimSpace(single) != "" {
		out = append(out, strings.TrimSpace(single))
	}
	return appendAssetIDSlice(out, m["asset_ids"])
}

// appendAssetIDSlice appends non-empty string entries from a []string or []any slice into dst.
func appendAssetIDSlice(dst []string, raw any) []string {
	switch typed := raw.(type) {
	case []string:
		return append(dst, typed...)
	case []any:
		for _, item := range typed {
			if s, ok := item.(string); ok && strings.TrimSpace(s) != "" {
				dst = append(dst, strings.TrimSpace(s))
			}
		}
		return dst
	default:
		return dst
	}
}
