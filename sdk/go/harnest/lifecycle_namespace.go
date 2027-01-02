// Unified lifecycle namespace exposing phase hooks, lifecycle features, background model roles,
// runtime policies, and typed portable providers through harnest.Lifecycle and reg.Lifecycle().
package harnest

import "context"

// LifecycleNamespace is the single entry point for registering lifecycle hooks, features,
// runtime policies, and typed application providers on a Registry.
type LifecycleNamespace struct {
	registry *Registry
}

// Lifecycle registers hooks, features, policies, and typed providers on DefaultRegistry.
var Lifecycle = LifecycleNamespace{}

// Lifecycle returns a unified LifecycleNamespace bound to r.
func (r *Registry) Lifecycle() LifecycleNamespace {
	return LifecycleNamespace{registry: r}
}

// target resolves the backing Registry, reading DefaultRegistry dynamically for the package-level Lifecycle value.
func (l LifecycleNamespace) target() *Registry {
	// Resolve DefaultRegistry on each call so ResetDefaultRegistry in tests never leaves a stale pointer.
	if l.registry == nil {
		return DefaultRegistry()
	}
	return l.registry
}

// SmallModel connects the background model used for memory extraction, compaction summaries, and skill drafts.
func (l LifecycleNamespace) SmallModel(m *Model) {
	l.target().registerRole("small", m)
}

// DecisionModel connects the background model used for yes/no, choice, and score decisions.
func (l LifecycleNamespace) DecisionModel(m *Model) {
	l.target().registerRole("decision", m)
}

// Memory connects the project's own memory hooks (Save and Load). Harnest stores nothing itself.
func (l LifecycleNamespace) Memory(cfg MemoryConfig) {
	l.target().registerMemory(cfg)
}

// Compaction enables saved summaries for long conversations. Omitted steps use Harnest's builtins.
func (l LifecycleNamespace) Compaction(cfg CompactionFeature) {
	l.target().registerCompaction(cfg)
}

// EvalsImprovement enables background run scoring and `harnest test --evals` evaluation.
func (l LifecycleNamespace) EvalsImprovement(cfg EvalsImprovementConfig) {
	l.target().registerEvalsImprovement(cfg)
}

// SkillsImprovement enables learning skill drafts from repeated successful workflows.
func (l LifecycleNamespace) SkillsImprovement(cfg SkillsImprovementConfig) {
	l.target().registerSkillsImprovement(cfg)
}

// OutputPolicy configures reasoning, tool activity, subagent, and metadata visibility policy.
func (l LifecycleNamespace) OutputPolicy(policy OutputPolicy) {
	l.target().RegisterOutputPolicy(policy)
}

// ProtectedStateKeys declares client-immutable session state keys.
func (l LifecycleNamespace) ProtectedStateKeys(keys ...string) {
	l.target().RegisterProtectedStateKeys(keys...)
}

// ServerConfig configures HTTP runtime server surfaces, limits, TLS, and CORS settings.
func (l LifecycleNamespace) ServerConfig(cfg ServerConfig) {
	l.target().RegisterServerConfig(cfg)
}

// Sandbox declares a named SandboxConfig profile for IR emission.
func (l LifecycleNamespace) Sandbox(cfg SandboxConfig) {
	l.target().RegisterSandbox(cfg)
}

// Extension registers a modular Extension and runs its contributed lifecycle setup.
func (l LifecycleNamespace) Extension(ext *Extension) {
	l.target().RegisterExtension(ext)
}

// OnAuthenticate registers an authentication listener returning caller identity, claims, and credentials.
func (l LifecycleNamespace) OnAuthenticate(fn func(ctx context.Context, req AuthRequest) (*AuthPrincipal, error), opts ...HookOption) {
	l.target().OnAuthenticate(fn, opts...)
}

// BeforeAgent registers a before_invoke listener invoked before an agent turn begins.
func (l LifecycleNamespace) BeforeAgent(fn func(ctx context.Context, ac *AgentContext) error, opts ...HookOption) {
	l.target().BeforeAgent(fn, opts...)
}

// AfterAgent registers an after_invoke listener invoked after an agent turn completes.
func (l LifecycleNamespace) AfterAgent(fn func(ctx context.Context, ac *AgentContext) error, opts ...HookOption) {
	l.target().AfterAgent(fn, opts...)
}

// OnEvent registers an on_event listener observing incremental stream events (return DropEvent to suppress).
func (l LifecycleNamespace) OnEvent(fn func(ctx context.Context, ac *AgentContext, ev AgentEvent) error, opts ...HookOption) {
	l.target().OnEvent(fn, opts...)
}

// OnAgentError registers an on_error listener observing terminal agent invocation failures.
func (l LifecycleNamespace) OnAgentError(fn func(ctx context.Context, ac *AgentContext, agentErr error) error, opts ...HookOption) {
	l.target().OnAgentError(fn, opts...)
}

// BeforeModel registers a before_model listener that can override the model, filter tools, append directives, or short-circuit.
func (l LifecycleNamespace) BeforeModel(fn func(ctx context.Context, mc ModelContext, req ModelCallRequest) (ModelCallRequest, error), opts ...HookOption) {
	l.target().BeforeModel(fn, opts...)
}

// AfterModel registers an after_model listener observing completed model responses.
func (l LifecycleNamespace) AfterModel(fn func(ctx context.Context, mc ModelContext, res ModelCallResponse) error, opts ...HookOption) {
	l.target().AfterModel(fn, opts...)
}

// AfterModelMutator registers a mutable after_model listener able to rewrite output, finish early, or emit state mutations.
func (l LifecycleNamespace) AfterModelMutator(fn func(ctx context.Context, mc ModelContext, res *ModelCallResponse) error, opts ...HookOption) {
	l.target().AfterModelMutator(fn, opts...)
}

// OnModelError registers an on_model_error listener invoked when a model step fails.
func (l LifecycleNamespace) OnModelError(fn func(ctx context.Context, mc ModelContext, modelErr error) error, opts ...HookOption) {
	l.target().OnModelError(fn, opts...)
}

// BeforeTool registers a before_tool listener invoked before each tool execution.
func (l LifecycleNamespace) BeforeTool(fn func(ctx context.Context, tc *ToolHookContext) error, opts ...HookOption) {
	l.target().BeforeTool(fn, opts...)
}

// AfterTool registers an after_tool listener invoked after a tool succeeds.
func (l LifecycleNamespace) AfterTool(fn func(ctx context.Context, tc *ToolHookContext) error, opts ...HookOption) {
	l.target().AfterTool(fn, opts...)
}

// OnToolError registers an on_tool_error listener invoked when a tool fails.
func (l LifecycleNamespace) OnToolError(fn func(ctx context.Context, tc *ToolHookContext, toolErr error) error, opts ...HookOption) {
	l.target().OnToolError(fn, opts...)
}

// BeforeMCP registers a before_mcp listener invoked before calling a remote MCP tool.
func (l LifecycleNamespace) BeforeMCP(fn func(ctx context.Context, mc *MCPHookContext) error, opts ...HookOption) {
	l.target().BeforeMCP(fn, opts...)
}

// AfterMCP registers an after_mcp listener invoked after a remote MCP tool succeeds.
func (l LifecycleNamespace) AfterMCP(fn func(ctx context.Context, mc *MCPHookContext) error, opts ...HookOption) {
	l.target().AfterMCP(fn, opts...)
}

// OnMCPError registers an on_mcp_error listener invoked when a remote MCP operation fails.
func (l LifecycleNamespace) OnMCPError(fn func(ctx context.Context, mc *MCPHookContext, mcpErr error) error, opts ...HookOption) {
	l.target().OnMCPError(fn, opts...)
}

// HTTPScope registers an outer http_scope request listener.
func (l LifecycleNamespace) HTTPScope(fn func(ctx context.Context, hc *HTTPHookContext) error, opts ...HookOption) {
	l.target().HTTPScope(fn, opts...)
}

// BeforeHTTP registers a before_http middleware listener.
func (l LifecycleNamespace) BeforeHTTP(fn func(ctx context.Context, hc *HTTPHookContext) error, opts ...HookOption) {
	l.target().BeforeHTTP(fn, opts...)
}

// AfterHTTP registers an after_http middleware listener.
func (l LifecycleNamespace) AfterHTTP(fn func(ctx context.Context, hc *HTTPHookContext) error, opts ...HookOption) {
	l.target().AfterHTTP(fn, opts...)
}

// OnHTTPError registers an on_http_error listener observing HTTP server failures.
func (l LifecycleNamespace) OnHTTPError(fn func(ctx context.Context, hc *HTTPHookContext, httpErr error) error, opts ...HookOption) {
	l.target().OnHTTPError(fn, opts...)
}

// HTTPAgentPrincipal registers an http_agent_principal listener deriving caller permissions for HTTP runs.
func (l LifecycleNamespace) HTTPAgentPrincipal(fn func(ctx context.Context, hc *HTTPHookContext) (*AuthPrincipal, error), opts ...HookOption) {
	l.target().HTTPAgentPrincipal(fn, opts...)
}

// HTTPAgentRuntimePrincipal registers an AgentRuntimePrincipal listener for http_agent_principal.
func (l LifecycleNamespace) HTTPAgentRuntimePrincipal(fn func(ctx context.Context, hc *HTTPHookContext) (*AgentRuntimePrincipal, error), opts ...HookOption) {
	l.target().HTTPAgentRuntimePrincipal(fn, opts...)
}

// BeforeCreateSession registers a before_create_session listener.
func (l LifecycleNamespace) BeforeCreateSession(fn func(ctx context.Context, req *SessionCreateHookRequest) error, opts ...HookOption) {
	l.target().BeforeCreateSession(fn, opts...)
}

// BeforeListSessions registers a before_list_sessions listener.
func (l LifecycleNamespace) BeforeListSessions(fn func(ctx context.Context, q *SessionListHookQuery) error, opts ...HookOption) {
	l.target().BeforeListSessions(fn, opts...)
}

// OnSessionCreated registers a session_created post-commit listener.
func (l LifecycleNamespace) OnSessionCreated(fn func(ctx context.Context, req *SessionCreateHookRequest) error, opts ...HookOption) {
	l.target().OnSessionCreated(fn, opts...)
}

// ConfigureFeedback configures response feedback eligibility, TTL, and form metadata.
func (l LifecycleNamespace) ConfigureFeedback(cfg FeedbackConfig) {
	l.target().ConfigureFeedback(cfg)
}

// BeforeFeedback registers a feedback_before listener.
func (l LifecycleNamespace) BeforeFeedback(fn func(ctx context.Context, fc *FeedbackHookContext) error, opts ...HookOption) {
	l.target().BeforeFeedback(fn, opts...)
}

// AfterFeedback registers a feedback_after listener.
func (l LifecycleNamespace) AfterFeedback(fn func(ctx context.Context, fc *FeedbackHookContext) error, opts ...HookOption) {
	l.target().AfterFeedback(fn, opts...)
}

// OnFeedbackError registers a feedback_on_error listener.
func (l LifecycleNamespace) OnFeedbackError(fn func(ctx context.Context, fc *FeedbackHookContext, fbErr error) error, opts ...HookOption) {
	l.target().OnFeedbackError(fn, opts...)
}

// OnlineEval registers an online_eval scorer returning metric scores for completed responses.
func (l LifecycleNamespace) OnlineEval(fn func(ctx context.Context, ec OnlineEvalContext) (map[string]any, error), opts ...HookOption) {
	l.target().OnlineEval(fn, opts...)
}
