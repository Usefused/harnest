// Lifecycle hook phases, typed contexts, fluent model call modifiers, and Registry definitions for Harnest by Fused.
package harnest

import (
	"context"
	"errors"
	"net/http"
	"strings"
	"sync"
)

// Canonical lifecycle hook phase identifiers matching internal/goruntime/contract and Python lifecycle.py.
const (
	PhaseAuthenticate        = "authenticate"
	PhaseBeforeInvoke        = "before_invoke"
	PhaseAfterInvoke         = "after_invoke"
	PhaseOnEvent             = "on_event"
	PhaseOnError             = "on_error"
	PhaseBeforeModel         = "before_model"
	PhaseAfterModel          = "after_model"
	PhaseOnModelError        = "on_model_error"
	PhaseBeforeTool          = "before_tool"
	PhaseAfterTool           = "after_tool"
	PhaseOnToolError         = "on_tool_error"
	PhaseHTTPScope           = "http_scope"
	PhaseBeforeCreateSession = "before_create_session"
	PhaseBeforeListSessions  = "before_list_sessions"
	PhaseSessionCreated      = "session_created"
	PhaseBeforeHTTP          = "before_http"
	PhaseAfterHTTP           = "after_http"
	PhaseOnHTTPError         = "on_http_error"
	PhaseHTTPAgentPrincipal  = "http_agent_principal"
	PhaseBeforeMCP           = "before_mcp"
	PhaseAfterMCP            = "after_mcp"
	PhaseOnMCPError          = "on_mcp_error"
	PhaseFeedbackConfigure   = "feedback_configure"
	PhaseFeedbackBefore      = "feedback_before"
	PhaseFeedbackAfter       = "feedback_after"
	PhaseFeedbackOnError     = "feedback_on_error"
	PhaseOnlineEval          = "online_eval"
)

// DropEvent may be returned from an OnEvent listener to suppress emission of the current streaming event.
var DropEvent = errors.New("harnest: drop event")

// HookOption customizes registration priority or metadata on a lifecycle hook listener.
type HookOption func(*hookConfig)

type hookConfig struct {
	order int
}

// WithOrder sets ascending execution order for a lifecycle hook listener (default 0).
func WithOrder(order int) HookOption {
	return func(cfg *hookConfig) {
		cfg.order = order
	}
}

// AuthPrincipal carries verified caller identity, claims, and ephemeral credentials across hook boundaries.
type AuthPrincipal struct {
	UserID      string            `json:"user_id,omitempty"`
	Claims      map[string]any    `json:"claims,omitempty"`
	Credentials map[string]string `json:"credentials,omitempty"`
}

// HookPrincipal aliases AuthPrincipal to match internal/goruntime/contract.HookPrincipal cleanly.
type HookPrincipal = AuthPrincipal

// AuthRequest delivers HTTP request metadata to OnAuthenticate listeners.
type AuthRequest struct {
	Method   string            `json:"method,omitempty"`
	Path     string            `json:"path,omitempty"`
	Headers  map[string]string `json:"headers,omitempty"`
	Query    map[string]string `json:"query,omitempty"`
	Metadata map[string]any    `json:"metadata,omitempty"`
	Payload  map[string]any    `json:"payload,omitempty"`
}

// Header performs a case-insensitive lookup in AuthRequest.Headers.
func (r AuthRequest) Header(name string) string {
	for k, v := range r.Headers {
		// HTTP header names are case-insensitive per RFC 9110.
		if strings.EqualFold(k, name) {
			return v
		}
	}
	return ""
}

// AgentContext carries invocation identity and mutable state/payload across agent lifecycle hooks.
type AgentContext struct {
	Framework        string         `json:"framework,omitempty"`
	AgentName        string         `json:"agent_name,omitempty"`
	InvocationID     string         `json:"invocation_id,omitempty"`
	SessionID        string         `json:"session_id,omitempty"`
	Principal        AuthPrincipal  `json:"principal,omitempty"`
	Metadata         map[string]any `json:"metadata,omitempty"`
	State            map[string]any `json:"state,omitempty"`
	ServerState      map[string]any `json:"server_state,omitempty"`
	Payload          map[string]any `json:"payload,omitempty"`
	StateDelta       map[string]any `json:"state_delta,omitempty"`
	ServerStateDelta map[string]any `json:"server_state_delta,omitempty"`
	FinishResult     any            `json:"finish_result,omitempty"`
	RewrittenInput   any            `json:"rewritten_input,omitempty"`
	RewrittenOutput  any            `json:"rewritten_output,omitempty"`
}

// RewriteInput records a replacement input payload to emit on HookResponse.RewrittenInput.
func (ac *AgentContext) RewriteInput(input any) {
	// Guard against nil hook contexts.
	if ac != nil {
		ac.RewrittenInput = input
	}
}

// RewriteOutput records a replacement output payload to emit on HookResponse.RewrittenOutput.
func (ac *AgentContext) RewriteOutput(output any) {
	// Guard against nil hook contexts.
	if ac != nil {
		ac.RewrittenOutput = output
	}
}

// Finish records an early terminal result to emit on HookResponse.FinishResult.
func (ac *AgentContext) Finish(result any) {
	// Guard against nil hook contexts.
	if ac != nil {
		ac.FinishResult = result
	}
}

// SetServerStateDelta merges server-private state updates into ac.ServerStateDelta.
func (ac *AgentContext) SetServerStateDelta(delta map[string]any) {
	// Ignore nil receivers or empty delta maps.
	if ac == nil || len(delta) == 0 {
		return
	}
	// Initialize ServerStateDelta lazily before writing keys.
	if ac.ServerStateDelta == nil {
		ac.ServerStateDelta = make(map[string]any, len(delta))
	}
	for k, v := range delta {
		ac.ServerStateDelta[k] = v
	}
}

// AgentEvent represents one incremental stream event observed by OnEvent listeners.
type AgentEvent struct {
	Type string         `json:"type"`
	Data map[string]any `json:"data,omitempty"`
}

// ModelContext provides read-only invocation facts and verified claims to model lifecycle hooks.
type ModelContext struct {
	Framework    string         `json:"framework,omitempty"`
	AgentName    string         `json:"agent_name,omitempty"`
	InvocationID string         `json:"invocation_id,omitempty"`
	SessionID    string         `json:"session_id,omitempty"`
	Step         int            `json:"step,omitempty"`
	Principal    AuthPrincipal  `json:"principal,omitempty"`
	Metadata     map[string]any `json:"metadata,omitempty"`
	State        map[string]any `json:"state,omitempty"`
	ServerState  map[string]any `json:"server_state,omitempty"`
}

// UserID returns the authenticated user identifier for this model turn.
func (m ModelContext) UserID() string {
	return m.Principal.UserID
}

// Claims returns a defensive copy of verified authentication claims without exposing credentials.
func (m ModelContext) Claims() map[string]any {
	return cloneAnyMap(m.Principal.Claims)
}

// ModelCallRequest represents an immutable model turn specification modifiable via fluent helpers in BeforeModel.
type ModelCallRequest struct {
	Model            string         `json:"model,omitempty"`
	Provider         string         `json:"provider,omitempty"`
	Messages         []ModelMessage `json:"messages,omitempty"`
	Tools            []string       `json:"tools,omitempty"`
	SystemDirectives []string       `json:"system_directives,omitempty"`

	modelOverridden    bool
	messagesOverridden bool
	hiddenTools        []string
	allowedTools       []string
	hasAllowOverride   bool
	shortCircuit       *string
}

// WithMessages returns a new ModelCallRequest replacing outbound conversation messages.
func (r ModelCallRequest) WithMessages(messages []ModelMessage) ModelCallRequest {
	cp := r.clone()
	cp.Messages = append([]ModelMessage(nil), messages...)
	cp.messagesOverridden = true
	return cp
}

// WithModel returns a new ModelCallRequest targeting a replacement model identifier.
func (r ModelCallRequest) WithModel(name string) ModelCallRequest {
	cp := r.clone()
	trimmed := strings.TrimSpace(name)
	// Ignore blank model names so accidental empty strings do not corrupt routing.
	if trimmed == "" {
		return cp
	}
	cp.Model = trimmed
	cp.modelOverridden = true
	return cp
}

// HideTools returns a new ModelCallRequest with the named tools removed from the visible tool set.
func (r ModelCallRequest) HideTools(names ...string) ModelCallRequest {
	cp := r.clone()
	cp.hiddenTools = appendUniqueNonEmpty(cp.hiddenTools, names...)
	hideSet := toStringSet(names)
	// Filter active Tools slice when an initial tool inventory was supplied.
	if cp.Tools != nil {
		cp.Tools = filterOutNames(cp.Tools, hideSet)
	}
	// Keep explicit AllowedTools consistent if AllowTools was called earlier in the chain.
	if cp.hasAllowOverride {
		cp.allowedTools = filterOutNames(cp.allowedTools, hideSet)
	}
	return cp
}

// AllowTools returns a new ModelCallRequest restricting visible tools to the named allowlist in order.
func (r ModelCallRequest) AllowTools(names ...string) ModelCallRequest {
	cp := r.clone()
	deduped := appendUniqueNonEmpty(nil, names...)
	allowSet := toStringSet(deduped)
	cp.hasAllowOverride = true
	// When no prior tool inventory was populated, adopt the requested unique names directly.
	if cp.Tools == nil {
		cp.Tools = append([]string(nil), deduped...)
		cp.allowedTools = append([]string(nil), deduped...)
		return cp
	}
	filtered := filterKeepNames(cp.Tools, allowSet)
	cp.Tools = filtered
	cp.allowedTools = append([]string(nil), filtered...)
	return cp
}

// AppendDirective returns a new ModelCallRequest with an extra per-call system directive appended.
func (r ModelCallRequest) AppendDirective(text string) ModelCallRequest {
	cp := r.clone()
	trimmed := strings.TrimSpace(text)
	// Ignore blank directives matching Python lifecycle.py validation.
	if trimmed == "" {
		return cp
	}
	cp.SystemDirectives = append(cp.SystemDirectives, text)
	return cp
}

// ShortCircuit returns a new ModelCallRequest that bypasses the upstream LLM and responds directly with text.
func (r ModelCallRequest) ShortCircuit(text string) ModelCallRequest {
	cp := r.clone()
	val := text
	cp.shortCircuit = &val
	return cp
}

// ShortCircuitText reports the configured short-circuit reply text and whether ShortCircuit was invoked.
func (r ModelCallRequest) ShortCircuitText() (string, bool) {
	// Distinguish unset nil pointer from an explicit empty-string short-circuit response.
	if r.shortCircuit == nil {
		return "", false
	}
	return *r.shortCircuit, true
}

// clone creates an independent copy of ModelCallRequest slices and pointers for immutable fluent chaining.
func (r ModelCallRequest) clone() ModelCallRequest {
	cp := r
	// Clone Messages when populated.
	if r.Messages != nil {
		cp.Messages = append([]ModelMessage(nil), r.Messages...)
	}
	// Clone Tools preserving nil vs empty slice distinction.
	if r.Tools != nil {
		cp.Tools = append([]string(nil), r.Tools...)
	}
	// Clone SystemDirectives slice.
	if r.SystemDirectives != nil {
		cp.SystemDirectives = append([]string(nil), r.SystemDirectives...)
	}
	// Clone internal override tracking slices.
	if r.hiddenTools != nil {
		cp.hiddenTools = append([]string(nil), r.hiddenTools...)
	}
	// Clone allowedTools slice independently.
	if r.allowedTools != nil {
		cp.allowedTools = append([]string(nil), r.allowedTools...)
	}
	// Clone shortCircuit string pointer independently.
	if r.shortCircuit != nil {
		s := *r.shortCircuit
		cp.shortCircuit = &s
	}
	return cp
}

// ModelCallResponse carries completed model turn details and optional mutations to AfterModel listeners.
type ModelCallResponse struct {
	Model            string         `json:"model,omitempty"`
	Text             string         `json:"text,omitempty"`
	Reasoning        string         `json:"reasoning,omitempty"`
	ToolCalls        int            `json:"tool_calls,omitempty"`
	Usage            ModelUsage     `json:"usage,omitempty"`
	Payload          map[string]any `json:"payload,omitempty"`
	RewrittenOutput  any            `json:"rewritten_output,omitempty"`
	FinishResult     any            `json:"finish_result,omitempty"`
	StateDelta       map[string]any `json:"state_delta,omitempty"`
	ServerStateDelta map[string]any `json:"server_state_delta,omitempty"`
}

// RewriteOutput records a replacement model output emitted via HookResponse.RewrittenOutput.
func (r *ModelCallResponse) RewriteOutput(output any) {
	// Guard against nil receivers.
	if r != nil {
		r.RewrittenOutput = output
	}
}

// Finish records an early terminal result emitted via HookResponse.FinishResult.
func (r *ModelCallResponse) Finish(result any) {
	// Guard against nil receivers.
	if r != nil {
		r.FinishResult = result
	}
}

// SetServerStateDelta merges server-private state updates into r.ServerStateDelta.
func (r *ModelCallResponse) SetServerStateDelta(delta map[string]any) {
	// Ignore nil receivers or empty delta maps.
	if r == nil || len(delta) == 0 {
		return
	}
	if r.ServerStateDelta == nil {
		r.ServerStateDelta = make(map[string]any, len(delta))
	}
	for k, v := range delta {
		r.ServerStateDelta[k] = v
	}
}

// ToolHookContext carries tool call arguments, results, and invocation context to BeforeTool/AfterTool/OnToolError.
type ToolHookContext struct {
	Framework        string         `json:"framework,omitempty"`
	AgentName        string         `json:"agent_name,omitempty"`
	InvocationID     string         `json:"invocation_id,omitempty"`
	SessionID        string         `json:"session_id,omitempty"`
	CallID           string         `json:"call_id,omitempty"`
	ToolName         string         `json:"tool_name,omitempty"`
	Input            map[string]any `json:"input,omitempty"`
	Output           any            `json:"output,omitempty"`
	Principal        AuthPrincipal  `json:"principal,omitempty"`
	Metadata         map[string]any `json:"metadata,omitempty"`
	State            map[string]any `json:"state,omitempty"`
	ServerState      map[string]any `json:"server_state,omitempty"`
	StateDelta       map[string]any `json:"state_delta,omitempty"`
	ServerStateDelta map[string]any `json:"server_state_delta,omitempty"`
	FinishResult     any            `json:"finish_result,omitempty"`
	RewrittenInput   any            `json:"rewritten_input,omitempty"`
	RewrittenOutput  any            `json:"rewritten_output,omitempty"`
}

// RewriteInput records a replacement tool input emitted on HookResponse.RewrittenInput.
func (tc *ToolHookContext) RewriteInput(input any) {
	// Guard against nil receivers.
	if tc != nil {
		tc.RewrittenInput = input
	}
}

// RewriteOutput records a replacement tool output emitted on HookResponse.RewrittenOutput.
func (tc *ToolHookContext) RewriteOutput(output any) {
	// Guard against nil receivers.
	if tc != nil {
		tc.RewrittenOutput = output
	}
}

// Finish records an early terminal result emitted on HookResponse.FinishResult.
func (tc *ToolHookContext) Finish(result any) {
	// Guard against nil receivers.
	if tc != nil {
		tc.FinishResult = result
	}
}

// SetServerStateDelta merges server-private state updates into tc.ServerStateDelta.
func (tc *ToolHookContext) SetServerStateDelta(delta map[string]any) {
	// Ignore nil receivers or empty delta maps.
	if tc == nil || len(delta) == 0 {
		return
	}
	if tc.ServerStateDelta == nil {
		tc.ServerStateDelta = make(map[string]any, len(delta))
	}
	for k, v := range delta {
		tc.ServerStateDelta[k] = v
	}
}

// MCPHookContext carries remote MCP tool context and headers to BeforeMCP/AfterMCP/OnMCPError.
type MCPHookContext struct {
	Framework    string            `json:"framework,omitempty"`
	AgentName    string            `json:"agent_name,omitempty"`
	InvocationID string            `json:"invocation_id,omitempty"`
	SessionID    string            `json:"session_id,omitempty"`
	CallID       string            `json:"call_id,omitempty"`
	ServerName   string            `json:"server_name,omitempty"`
	ToolName     string            `json:"tool_name,omitempty"`
	Input        map[string]any    `json:"input,omitempty"`
	Output       any               `json:"output,omitempty"`
	Headers      map[string]string `json:"headers,omitempty"`
	Principal    AuthPrincipal     `json:"principal,omitempty"`
	Metadata     map[string]any    `json:"metadata,omitempty"`
}

// HTTPHookContext carries HTTP request/response metadata to HTTPScope/BeforeHTTP/AfterHTTP/OnHTTPError/HTTPAgentPrincipal.
type HTTPHookContext struct {
	Method          string            `json:"method,omitempty"`
	Path            string            `json:"path,omitempty"`
	Headers         map[string]string `json:"headers,omitempty"`
	Query           map[string]string `json:"query,omitempty"`
	StatusCode      int               `json:"status_code,omitempty"`
	ResponseHeaders map[string]string `json:"response_headers,omitempty"`
	Principal       AuthPrincipal     `json:"principal,omitempty"`
	Metadata        map[string]any    `json:"metadata,omitempty"`
	Payload         map[string]any    `json:"payload,omitempty"`
}

// SessionCreateHookRequest carries policy-mutable fields for BeforeCreateSession and OnSessionCreated.
type SessionCreateHookRequest struct {
	Framework   string         `json:"framework,omitempty"`
	AgentName   string         `json:"agent_name,omitempty"`
	SessionID   string         `json:"session_id,omitempty"`
	UserID      string         `json:"user_id,omitempty"`
	Principal   AuthPrincipal  `json:"principal,omitempty"`
	State       map[string]any `json:"state,omitempty"`
	StateDelta  map[string]any `json:"state_delta,omitempty"`
	ServerState map[string]any `json:"server_state,omitempty"`
	Hidden      *bool          `json:"hidden,omitempty"`
	TTLSeconds  *float64       `json:"ttl_seconds,omitempty"`
}

// SetHidden updates the session visibility policy flag.
func (r *SessionCreateHookRequest) SetHidden(hidden bool) {
	// Guard against nil pointers.
	if r != nil {
		r.Hidden = Bool(hidden)
	}
}

// SetTTLSeconds sets the session idle expiration TTL in seconds.
func (r *SessionCreateHookRequest) SetTTLSeconds(ttl float64) {
	// Guard against nil pointers.
	if r != nil {
		r.TTLSeconds = Float64(ttl)
	}
}

// SessionListHookQuery carries policy-mutable session listing parameters for BeforeListSessions.
type SessionListHookQuery struct {
	Framework     string        `json:"framework,omitempty"`
	AgentName     string        `json:"agent_name,omitempty"`
	UserID        string        `json:"user_id,omitempty"`
	Principal     AuthPrincipal `json:"principal,omitempty"`
	After         string        `json:"after,omitempty"`
	Limit         int           `json:"limit,omitempty"`
	IncludeHidden *bool         `json:"include_hidden,omitempty"`
}

// SetIncludeHidden controls whether hidden sessions are included in listing results.
func (q *SessionListHookQuery) SetIncludeHidden(include bool) {
	// Guard against nil pointers.
	if q != nil {
		q.IncludeHidden = Bool(include)
	}
}

// FeedbackHookContext carries response feedback submission fields to BeforeFeedback/AfterFeedback/OnFeedbackError.
type FeedbackHookContext struct {
	ResponseID string         `json:"response_id,omitempty"`
	SessionID  string         `json:"session_id,omitempty"`
	UserID     string         `json:"user_id,omitempty"`
	Vote       string         `json:"vote,omitempty"`
	Reason     string         `json:"reason,omitempty"`
	Comment    string         `json:"comment,omitempty"`
	Metadata   map[string]any `json:"metadata,omitempty"`
	Principal  AuthPrincipal  `json:"principal,omitempty"`
	Payload    map[string]any `json:"payload,omitempty"`
}

// OnlineEvalContext carries completed turn telemetry to OnlineEval scoring hooks.
type OnlineEvalContext struct {
	InvocationID string         `json:"invocation_id,omitempty"`
	ResponseID   string         `json:"response_id,omitempty"`
	SessionID    string         `json:"session_id,omitempty"`
	AgentName    string         `json:"agent_name,omitempty"`
	Principal    AuthPrincipal  `json:"principal,omitempty"`
	Input        any            `json:"input,omitempty"`
	Output       any            `json:"output,omitempty"`
	Text         string         `json:"text,omitempty"`
	Metadata     map[string]any `json:"metadata,omitempty"`
	Payload      map[string]any `json:"payload,omitempty"`
}

// HookRequest matches internal/goruntime/contract.HookRequest for POST /hook/run deserialization.
type HookRequest struct {
	Phase        string            `json:"phase"`
	Framework    string            `json:"framework,omitempty"`
	AgentName    string            `json:"agent_name,omitempty"`
	InvocationID string            `json:"invocation_id,omitempty"`
	SessionID    string            `json:"session_id,omitempty"`
	CallID       string            `json:"call_id,omitempty"`
	Method       string            `json:"method,omitempty"`
	Path         string            `json:"path,omitempty"`
	Headers      map[string]string `json:"headers,omitempty"`
	Query        map[string]string `json:"query,omitempty"`
	Metadata     map[string]any    `json:"metadata,omitempty"`
	State        map[string]any    `json:"state,omitempty"`
	ServerState  map[string]any    `json:"server_state,omitempty"`
	Principal    AuthPrincipal     `json:"principal,omitempty"`
	Payload      map[string]any    `json:"payload,omitempty"`
}

// HookResponse matches internal/goruntime/contract.HookResponse for POST /hook/run serialization.
type HookResponse struct {
	DropEvent         bool                   `json:"drop_event,omitempty"`
	ModelOverride     string                 `json:"model_override,omitempty"`
	AllowedTools      []string               `json:"allowed_tools,omitempty"`
	HideTools         []string               `json:"hide_tools,omitempty"`
	SystemDirectives  []string               `json:"system_directives,omitempty"`
	ShortCircuitText  *string                `json:"short_circuit_text,omitempty"`
	FinishResult      any                    `json:"finish_result,omitempty"`
	RewrittenInput    any                    `json:"rewritten_input,omitempty"`
	RewrittenOutput   any                    `json:"rewritten_output,omitempty"`
	RewrittenMessages []ModelMessage         `json:"rewritten_messages,omitempty"`
	Principal         *AuthPrincipal         `json:"principal,omitempty"`
	AgentPrincipal    *AgentRuntimePrincipal `json:"agent_principal,omitempty"`
	Headers           map[string]string      `json:"headers,omitempty"`
	StatusCode        int                    `json:"status_code,omitempty"`
	StateDelta        map[string]any         `json:"state_delta,omitempty"`
	ServerState       map[string]any         `json:"server_state,omitempty"`
	Hidden            *bool                  `json:"hidden,omitempty"`
	TTLSeconds        *float64               `json:"ttl_seconds,omitempty"`
	IncludeHidden     *bool                  `json:"include_hidden,omitempty"`
	Scores            map[string]any         `json:"scores,omitempty"`
	Payload           map[string]any         `json:"payload,omitempty"`
	Error             string                 `json:"error,omitempty"`
}

type hookListenerFunc func(ctx context.Context, state *hookRunState) error

type registeredHook struct {
	order int
	seq   int
	fn    hookListenerFunc
}

type namedResource struct {
	name string
	res  ManagedResource
}

// Registry stores authored tools, tasks, crons, models, extensions, lifecycle hooks, and runtime providers.
type Registry struct {
	mu                       sync.RWMutex
	hooks                    map[string][]registeredHook
	nextSeq                  int
	models                   map[string]*Model
	modelOrder               []string
	tools                    map[string]*ToolDef
	toolOrder                []string
	tasks                    map[string]*TaskDef
	taskOrder                []string
	crons                    map[string]*CronDef
	cronOrder                []string
	hookUnits                map[string]*HookUnitDef
	folderTools              []string
	subagentTools            map[string][]string
	mcpServers               map[string]*MCPServer
	mcpOrder                 []string
	extensions               map[string]*Extension
	extensionOrder           []string
	subagents                map[string]*Agent
	sessionStore             SessionStore
	protectedStateKeys       []string
	assetStore               AssetStore
	memoryStore              MemoryStore
	durabilityStore          DurabilityStore
	durabilityCodec          DurabilityCodec
	customStores             map[string]CustomStore
	credentialProvider       CredentialProviderFunc
	scopedCredentialProvider ScopedCredentialProviderFunc
	skillSources             map[string]SkillSource
	httpMux                  *http.ServeMux
	httpRoutes               []string
	feedbackCfg              *FeedbackConfig
	outputPolicy             *OutputPolicy
	telemetryExporter        SpanExporter
	resources                []namedResource
	sandboxProviders         map[string]SandboxProviderFunc
	sandboxConfigs           map[string]SandboxConfig
	skillLearningCfg         *SkillLearningConfig
	serverCfg                *ServerConfig
	modelProviders           map[string]ModelProvider
}

var (
	defaultRegistryMu sync.RWMutex
	defaultRegistry   = NewRegistry()
)

// NewRegistry creates an empty, isolated Registry instance.
func NewRegistry() *Registry {
	return &Registry{
		hooks:            make(map[string][]registeredHook),
		models:           make(map[string]*Model),
		tools:            make(map[string]*ToolDef),
		tasks:            make(map[string]*TaskDef),
		crons:            make(map[string]*CronDef),
		mcpServers:       make(map[string]*MCPServer),
		extensions:       make(map[string]*Extension),
		subagents:        make(map[string]*Agent),
		customStores:     make(map[string]CustomStore),
		skillSources:     make(map[string]SkillSource),
		httpMux:          http.NewServeMux(),
		sandboxProviders: make(map[string]SandboxProviderFunc),
		sandboxConfigs:   make(map[string]SandboxConfig),
		modelProviders:   make(map[string]ModelProvider),
	}
}

// DefaultRegistry returns the process-wide default Registry populated by package-level registrations.
func DefaultRegistry() *Registry {
	defaultRegistryMu.RLock()
	defer defaultRegistryMu.RUnlock()
	return defaultRegistry
}

// ResetDefaultRegistry replaces DefaultRegistry with a fresh empty Registry (primarily for unit testing).
func ResetDefaultRegistry() *Registry {
	fresh := NewRegistry()
	defaultRegistryMu.Lock()
	defaultRegistry = fresh
	defaultRegistryMu.Unlock()
	return fresh
}

// RegisterModel records a Model in the registry so its configuration and ModelLifecycle are discoverable.
func (r *Registry) RegisterModel(m *Model) {
	// Ignore nil registries or nil models.
	if r == nil || m == nil {
		return
	}
	r.mu.Lock()
	defer r.mu.Unlock()
	id := m.ID()
	// Track insertion order once per unique model ID.
	if _, exists := r.models[id]; !exists {
		r.modelOrder = append(r.modelOrder, id)
	}
	r.models[id] = m
}

// RegisterTool records a ToolDef in the registry for IR emission and --serve-app execution.
func (r *Registry) RegisterTool(t *ToolDef) {
	// Ignore nil registries, nil tools, or unnamed placeholders.
	if r == nil || t == nil || t.name == "" {
		return
	}
	r.mu.Lock()
	defer r.mu.Unlock()
	// Track deterministic insertion order for unique tool names.
	if _, exists := r.tools[t.name]; !exists {
		r.toolOrder = append(r.toolOrder, t.name)
	}
	r.tools[t.name] = t
}

// RegisterTask records a TaskDef in the registry for IR emission and --serve-app execution.
func (r *Registry) RegisterTask(t *TaskDef) {
	// Ignore nil registries, nil tasks, or unnamed placeholders.
	if r == nil || t == nil || t.name == "" {
		return
	}
	r.mu.Lock()
	defer r.mu.Unlock()
	// Track deterministic insertion order for unique task names.
	if _, exists := r.tasks[t.name]; !exists {
		r.taskOrder = append(r.taskOrder, t.name)
	}
	r.tasks[t.name] = t
}

// RegisterCron records a CronDef in the registry for IR emission and --serve-app execution.
func (r *Registry) RegisterCron(c *CronDef) {
	// Ignore nil registries, nil crons, or unnamed placeholders.
	if r == nil || c == nil || c.name == "" {
		return
	}
	r.mu.Lock()
	defer r.mu.Unlock()
	// Track deterministic insertion order for unique cron names.
	if _, exists := r.crons[c.name]; !exists {
		r.cronOrder = append(r.cronOrder, c.name)
	}
	r.crons[c.name] = c
}

// RegisterMCPServer records an MCPServer in the registry for IR emission.
func (r *Registry) RegisterMCPServer(s *MCPServer) {
	// Ignore nil registries, nil servers, or unnamed entries.
	if r == nil || s == nil || s.name == "" {
		return
	}
	r.mu.Lock()
	defer r.mu.Unlock()
	// Track deterministic insertion order for unique server names.
	if _, exists := r.mcpServers[s.name]; !exists {
		r.mcpOrder = append(r.mcpOrder, s.name)
	}
	r.mcpServers[s.name] = s
}

// RegisterExtension records ext, its contributed tools/MCP/subagents, and executes its lifecycle callbacks against r.
func (r *Registry) RegisterExtension(ext *Extension) {
	// Ignore nil registries, nil extensions, or unnamed entries.
	if r == nil || ext == nil || ext.name == "" {
		return
	}
	r.storeExtensionEntry(ext)
	r.applyExtensionContributions(ext)
}

// storeExtensionEntry records ext and its top-level subagent map entries under r.mu.
func (r *Registry) storeExtensionEntry(ext *Extension) {
	r.mu.Lock()
	defer r.mu.Unlock()
	// Record unique extension order before releasing lock for contribution callbacks.
	if _, exists := r.extensions[ext.name]; !exists {
		r.extensionOrder = append(r.extensionOrder, ext.name)
	}
	r.extensions[ext.name] = ext
	for _, sub := range ext.subagents {
		// Index named subagents so manifest compilation includes contributed subagents.
		if sub != nil && sub.Name() != "" {
			r.subagents[sub.Name()] = sub
		}
	}
}

// applyExtensionContributions registers tools, MCP servers, subagent resources, and lifecycle callbacks from ext.
func (r *Registry) applyExtensionContributions(ext *Extension) {
	for _, t := range ext.tools {
		r.RegisterTool(t)
	}
	for _, srv := range ext.mcpServers {
		r.RegisterMCPServer(srv)
	}
	for _, sub := range ext.subagents {
		r.registerAgentResources(sub)
	}
	for _, fn := range ext.lifecycleFns {
		fn(r)
	}
}

// registerAgentResources recursively registers models, tools, MCP servers, and subagents reachable from agent.
func (r *Registry) registerAgentResources(agent *Agent) {
	// Stop recursion on nil agents.
	if r == nil || agent == nil {
		return
	}
	cfg := agent.Config()
	// Register the agent's model so any custom ModelLifecycle is discoverable by --serve-app.
	if cfg.Model != nil {
		r.RegisterModel(cfg.Model)
	}
	for _, t := range cfg.Tools {
		r.RegisterTool(t)
	}
	for _, srv := range cfg.MCP {
		r.RegisterMCPServer(srv)
	}
	for _, sub := range cfg.Subagents {
		r.registerAgentResources(sub)
	}
}

// addHook appends an ordered listener for phase in thread-safe sequence order.
func (r *Registry) addHook(phase string, opts []HookOption, fn hookListenerFunc) {
	// Ignore nil registries or nil listener callbacks.
	if r == nil || fn == nil {
		return
	}
	var cfg hookConfig
	for _, opt := range opts {
		// Apply non-nil HookOptions such as WithOrder.
		if opt != nil {
			opt(&cfg)
		}
	}
	r.mu.Lock()
	defer r.mu.Unlock()
	r.nextSeq++
	r.hooks[phase] = append(r.hooks[phase], registeredHook{
		order: cfg.order,
		seq:   r.nextSeq,
		fn:    fn,
	})
}

// OnAuthenticate registers an authentication listener returning caller identity, claims, and ephemeral credentials.
func (r *Registry) OnAuthenticate(fn func(ctx context.Context, req AuthRequest) (*AuthPrincipal, error), opts ...HookOption) {
	// Guard against nil callbacks.
	if fn == nil {
		return
	}
	r.addHook(PhaseAuthenticate, opts, func(ctx context.Context, st *hookRunState) error {
		return runAuthenticateHook(ctx, st, fn)
	})
}

// BeforeAgent registers a listener invoked before an agent turn begins (phase "before_invoke").
func (r *Registry) BeforeAgent(fn func(ctx context.Context, ac *AgentContext) error, opts ...HookOption) {
	// Guard against nil callbacks.
	if fn == nil {
		return
	}
	r.addHook(PhaseBeforeInvoke, opts, func(ctx context.Context, st *hookRunState) error {
		return runAgentHook(ctx, st, fn)
	})
}

// AfterAgent registers a listener invoked after an agent turn completes (phase "after_invoke").
func (r *Registry) AfterAgent(fn func(ctx context.Context, ac *AgentContext) error, opts ...HookOption) {
	// Guard against nil callbacks.
	if fn == nil {
		return
	}
	r.addHook(PhaseAfterInvoke, opts, func(ctx context.Context, st *hookRunState) error {
		return runAgentHook(ctx, st, fn)
	})
}

// OnEvent registers a listener for incremental streaming events (return DropEvent to omit an event).
func (r *Registry) OnEvent(fn func(ctx context.Context, ac *AgentContext, ev AgentEvent) error, opts ...HookOption) {
	// Guard against nil callbacks.
	if fn == nil {
		return
	}
	r.addHook(PhaseOnEvent, opts, func(ctx context.Context, st *hookRunState) error {
		return runOnEventHook(ctx, st, fn)
	})
}

// OnAgentError registers a listener observing terminal agent invocation errors (phase "on_error").
func (r *Registry) OnAgentError(fn func(ctx context.Context, ac *AgentContext, agentErr error) error, opts ...HookOption) {
	// Guard against nil callbacks.
	if fn == nil {
		return
	}
	r.addHook(PhaseOnError, opts, func(ctx context.Context, st *hookRunState) error {
		return runAgentErrorHook(ctx, st, fn)
	})
}

// BeforeModel registers a listener that can override the model, filter tools, append directives, or short-circuit.
func (r *Registry) BeforeModel(fn func(ctx context.Context, mc ModelContext, req ModelCallRequest) (ModelCallRequest, error), opts ...HookOption) {
	// Guard against nil callbacks.
	if fn == nil {
		return
	}
	r.addHook(PhaseBeforeModel, opts, func(ctx context.Context, st *hookRunState) error {
		return runBeforeModelHook(ctx, st, fn)
	})
}

// AfterModel registers a listener invoked after a model step finishes streaming.
func (r *Registry) AfterModel(fn func(ctx context.Context, mc ModelContext, res ModelCallResponse) error, opts ...HookOption) {
	// Guard against nil callbacks.
	if fn == nil {
		return
	}
	r.addHook(PhaseAfterModel, opts, func(ctx context.Context, st *hookRunState) error {
		return runAfterModelHook(ctx, st, fn)
	})
}

// AfterModelMutator registers an after_model listener receiving a mutable *ModelCallResponse so it can emit output, finish, or state mutations.
func (r *Registry) AfterModelMutator(fn func(ctx context.Context, mc ModelContext, res *ModelCallResponse) error, opts ...HookOption) {
	// Guard against nil callbacks.
	if fn == nil {
		return
	}
	r.addHook(PhaseAfterModel, opts, func(ctx context.Context, st *hookRunState) error {
		return runAfterModelMutatorHook(ctx, st, fn)
	})
}

// HookCount reports how many lifecycle hook listeners are registered for phase on r.
func (r *Registry) HookCount(phase string) int {
	// Return zero cleanly for nil registries.
	if r == nil {
		return 0
	}
	r.mu.RLock()
	defer r.mu.RUnlock()
	return len(r.hooks[strings.TrimSpace(phase)])
}

// OnModelError registers a listener invoked when a model step fails.
func (r *Registry) OnModelError(fn func(ctx context.Context, mc ModelContext, modelErr error) error, opts ...HookOption) {
	// Guard against nil callbacks.
	if fn == nil {
		return
	}
	r.addHook(PhaseOnModelError, opts, func(ctx context.Context, st *hookRunState) error {
		return runOnModelErrorHook(ctx, st, fn)
	})
}

// BeforeTool registers a listener invoked before each tool execution.
func (r *Registry) BeforeTool(fn func(ctx context.Context, tc *ToolHookContext) error, opts ...HookOption) {
	// Guard against nil callbacks.
	if fn == nil {
		return
	}
	r.addHook(PhaseBeforeTool, opts, func(ctx context.Context, st *hookRunState) error {
		return runToolHook(ctx, st, fn)
	})
}

// AfterTool registers a listener invoked after a tool execution completes without error.
func (r *Registry) AfterTool(fn func(ctx context.Context, tc *ToolHookContext) error, opts ...HookOption) {
	// Guard against nil callbacks.
	if fn == nil {
		return
	}
	r.addHook(PhaseAfterTool, opts, func(ctx context.Context, st *hookRunState) error {
		return runToolHook(ctx, st, fn)
	})
}

// OnToolError registers a listener invoked when a tool execution fails.
func (r *Registry) OnToolError(fn func(ctx context.Context, tc *ToolHookContext, toolErr error) error, opts ...HookOption) {
	// Guard against nil callbacks.
	if fn == nil {
		return
	}
	r.addHook(PhaseOnToolError, opts, func(ctx context.Context, st *hookRunState) error {
		return runToolErrorHook(ctx, st, fn)
	})
}

// BeforeMCP registers a listener invoked before calling a remote MCP tool.
func (r *Registry) BeforeMCP(fn func(ctx context.Context, mc *MCPHookContext) error, opts ...HookOption) {
	// Guard against nil callbacks.
	if fn == nil {
		return
	}
	r.addHook(PhaseBeforeMCP, opts, func(ctx context.Context, st *hookRunState) error {
		return runMCPHook(ctx, st, fn)
	})
}

// AfterMCP registers a listener invoked after a remote MCP tool call succeeds.
func (r *Registry) AfterMCP(fn func(ctx context.Context, mc *MCPHookContext) error, opts ...HookOption) {
	// Guard against nil callbacks.
	if fn == nil {
		return
	}
	r.addHook(PhaseAfterMCP, opts, func(ctx context.Context, st *hookRunState) error {
		return runMCPHook(ctx, st, fn)
	})
}

// OnMCPError registers a listener invoked when a remote MCP operation fails.
func (r *Registry) OnMCPError(fn func(ctx context.Context, mc *MCPHookContext, mcpErr error) error, opts ...HookOption) {
	// Guard against nil callbacks.
	if fn == nil {
		return
	}
	r.addHook(PhaseOnMCPError, opts, func(ctx context.Context, st *hookRunState) error {
		return runMCPErrorHook(ctx, st, fn)
	})
}

// HTTPScope registers an outer HTTP request scope listener (phase "http_scope").
func (r *Registry) HTTPScope(fn func(ctx context.Context, hc *HTTPHookContext) error, opts ...HookOption) {
	// Guard against nil callbacks.
	if fn == nil {
		return
	}
	r.addHook(PhaseHTTPScope, opts, func(ctx context.Context, st *hookRunState) error {
		return runHTTPHook(ctx, st, fn)
	})
}

// BeforeHTTP registers an HTTP middleware listener invoked before handling server requests (phase "before_http").
func (r *Registry) BeforeHTTP(fn func(ctx context.Context, hc *HTTPHookContext) error, opts ...HookOption) {
	// Guard against nil callbacks.
	if fn == nil {
		return
	}
	r.addHook(PhaseBeforeHTTP, opts, func(ctx context.Context, st *hookRunState) error {
		return runHTTPHook(ctx, st, fn)
	})
}

// AfterHTTP registers an HTTP middleware listener invoked after handling server requests (phase "after_http").
func (r *Registry) AfterHTTP(fn func(ctx context.Context, hc *HTTPHookContext) error, opts ...HookOption) {
	// Guard against nil callbacks.
	if fn == nil {
		return
	}
	r.addHook(PhaseAfterHTTP, opts, func(ctx context.Context, st *hookRunState) error {
		return runHTTPHook(ctx, st, fn)
	})
}

// OnHTTPError registers an HTTP error observer listener (phase "on_http_error").
func (r *Registry) OnHTTPError(fn func(ctx context.Context, hc *HTTPHookContext, httpErr error) error, opts ...HookOption) {
	// Guard against nil callbacks.
	if fn == nil {
		return
	}
	r.addHook(PhaseOnHTTPError, opts, func(ctx context.Context, st *hookRunState) error {
		return runHTTPErrorHook(ctx, st, fn)
	})
}

// HTTPAgentPrincipal registers a listener that derives runtime agent permissions for built-in HTTP invocation routes.
func (r *Registry) HTTPAgentPrincipal(fn func(ctx context.Context, hc *HTTPHookContext) (*AuthPrincipal, error), opts ...HookOption) {
	// Guard against nil callbacks.
	if fn == nil {
		return
	}
	r.addHook(PhaseHTTPAgentPrincipal, opts, func(ctx context.Context, st *hookRunState) error {
		return runHTTPAgentPrincipalHook(ctx, st, fn)
	})
}

// HTTPAgentRuntimePrincipal registers a listener returning an explicit AgentRuntimePrincipal on PhaseHTTPAgentPrincipal.
func (r *Registry) HTTPAgentRuntimePrincipal(fn func(ctx context.Context, hc *HTTPHookContext) (*AgentRuntimePrincipal, error), opts ...HookOption) {
	// Guard against nil callbacks.
	if fn == nil {
		return
	}
	r.addHook(PhaseHTTPAgentPrincipal, opts, func(ctx context.Context, st *hookRunState) error {
		return runHTTPAgentRuntimePrincipalHook(ctx, st, fn)
	})
}

// BeforeCreateSession registers a listener that can mutate ServerState, StateDelta, Hidden, and TTLSeconds on new sessions.
func (r *Registry) BeforeCreateSession(fn func(ctx context.Context, req *SessionCreateHookRequest) error, opts ...HookOption) {
	// Guard against nil callbacks.
	if fn == nil {
		return
	}
	r.addHook(PhaseBeforeCreateSession, opts, func(ctx context.Context, st *hookRunState) error {
		return runSessionCreateHook(ctx, st, fn)
	})
}

// BeforeListSessions registers a listener that can mutate IncludeHidden on tenant session list queries.
func (r *Registry) BeforeListSessions(fn func(ctx context.Context, q *SessionListHookQuery) error, opts ...HookOption) {
	// Guard against nil callbacks.
	if fn == nil {
		return
	}
	r.addHook(PhaseBeforeListSessions, opts, func(ctx context.Context, st *hookRunState) error {
		return runSessionListHook(ctx, st, fn)
	})
}

// OnSessionCreated registers a post-commit observer invoked after a new session is persisted (phase "session_created").
func (r *Registry) OnSessionCreated(fn func(ctx context.Context, req *SessionCreateHookRequest) error, opts ...HookOption) {
	// Guard against nil callbacks.
	if fn == nil {
		return
	}
	r.addHook(PhaseSessionCreated, opts, func(ctx context.Context, st *hookRunState) error {
		return runSessionCreateHook(ctx, st, fn)
	})
}

// BeforeFeedback registers a listener invoked before persisting user feedback (phase "feedback_before").
func (r *Registry) BeforeFeedback(fn func(ctx context.Context, fc *FeedbackHookContext) error, opts ...HookOption) {
	// Guard against nil callbacks.
	if fn == nil {
		return
	}
	r.addHook(PhaseFeedbackBefore, opts, func(ctx context.Context, st *hookRunState) error {
		return runFeedbackHook(ctx, st, fn)
	})
}

// AfterFeedback registers a listener invoked after user feedback is saved (phase "feedback_after").
func (r *Registry) AfterFeedback(fn func(ctx context.Context, fc *FeedbackHookContext) error, opts ...HookOption) {
	// Guard against nil callbacks.
	if fn == nil {
		return
	}
	r.addHook(PhaseFeedbackAfter, opts, func(ctx context.Context, st *hookRunState) error {
		return runFeedbackHook(ctx, st, fn)
	})
}

// OnFeedbackError registers a listener invoked when feedback processing fails (phase "feedback_on_error").
func (r *Registry) OnFeedbackError(fn func(ctx context.Context, fc *FeedbackHookContext, fbErr error) error, opts ...HookOption) {
	// Guard against nil callbacks.
	if fn == nil {
		return
	}
	r.addHook(PhaseFeedbackOnError, opts, func(ctx context.Context, st *hookRunState) error {
		return runFeedbackErrorHook(ctx, st, fn)
	})
}

// OnlineEval registers an online evaluation scorer returning metric scores for completed responses (phase "online_eval").
func (r *Registry) OnlineEval(fn func(ctx context.Context, ec OnlineEvalContext) (map[string]any, error), opts ...HookOption) {
	// Guard against nil callbacks.
	if fn == nil {
		return
	}
	r.addHook(PhaseOnlineEval, opts, func(ctx context.Context, st *hookRunState) error {
		return runOnlineEvalHook(ctx, st, fn)
	})
}

// OnAuthenticate registers an authentication listener on DefaultRegistry.
func OnAuthenticate(fn func(ctx context.Context, req AuthRequest) (*AuthPrincipal, error), opts ...HookOption) {
	DefaultRegistry().OnAuthenticate(fn, opts...)
}

// BeforeAgent registers a before_invoke listener on DefaultRegistry.
func BeforeAgent(fn func(ctx context.Context, ac *AgentContext) error, opts ...HookOption) {
	DefaultRegistry().BeforeAgent(fn, opts...)
}

// AfterAgent registers an after_invoke listener on DefaultRegistry.
func AfterAgent(fn func(ctx context.Context, ac *AgentContext) error, opts ...HookOption) {
	DefaultRegistry().AfterAgent(fn, opts...)
}

// OnEvent registers an on_event listener on DefaultRegistry.
func OnEvent(fn func(ctx context.Context, ac *AgentContext, ev AgentEvent) error, opts ...HookOption) {
	DefaultRegistry().OnEvent(fn, opts...)
}

// OnAgentError registers an on_error listener on DefaultRegistry.
func OnAgentError(fn func(ctx context.Context, ac *AgentContext, agentErr error) error, opts ...HookOption) {
	DefaultRegistry().OnAgentError(fn, opts...)
}

// BeforeModel registers a before_model listener on DefaultRegistry.
func BeforeModel(fn func(ctx context.Context, mc ModelContext, req ModelCallRequest) (ModelCallRequest, error), opts ...HookOption) {
	DefaultRegistry().BeforeModel(fn, opts...)
}

// AfterModel registers an after_model listener on DefaultRegistry.
func AfterModel(fn func(ctx context.Context, mc ModelContext, res ModelCallResponse) error, opts ...HookOption) {
	DefaultRegistry().AfterModel(fn, opts...)
}

// AfterModelMutator registers a mutable after_model listener on DefaultRegistry.
func AfterModelMutator(fn func(ctx context.Context, mc ModelContext, res *ModelCallResponse) error, opts ...HookOption) {
	DefaultRegistry().AfterModelMutator(fn, opts...)
}

// OnModelError registers an on_model_error listener on DefaultRegistry.
func OnModelError(fn func(ctx context.Context, mc ModelContext, modelErr error) error, opts ...HookOption) {
	DefaultRegistry().OnModelError(fn, opts...)
}

// BeforeTool registers a before_tool listener on DefaultRegistry.
func BeforeTool(fn func(ctx context.Context, tc *ToolHookContext) error, opts ...HookOption) {
	DefaultRegistry().BeforeTool(fn, opts...)
}

// AfterTool registers an after_tool listener on DefaultRegistry.
func AfterTool(fn func(ctx context.Context, tc *ToolHookContext) error, opts ...HookOption) {
	DefaultRegistry().AfterTool(fn, opts...)
}

// OnToolError registers an on_tool_error listener on DefaultRegistry.
func OnToolError(fn func(ctx context.Context, tc *ToolHookContext, toolErr error) error, opts ...HookOption) {
	DefaultRegistry().OnToolError(fn, opts...)
}

// BeforeMCP registers a before_mcp listener on DefaultRegistry.
func BeforeMCP(fn func(ctx context.Context, mc *MCPHookContext) error, opts ...HookOption) {
	DefaultRegistry().BeforeMCP(fn, opts...)
}

// AfterMCP registers an after_mcp listener on DefaultRegistry.
func AfterMCP(fn func(ctx context.Context, mc *MCPHookContext) error, opts ...HookOption) {
	DefaultRegistry().AfterMCP(fn, opts...)
}

// OnMCPError registers an on_mcp_error listener on DefaultRegistry.
func OnMCPError(fn func(ctx context.Context, mc *MCPHookContext, mcpErr error) error, opts ...HookOption) {
	DefaultRegistry().OnMCPError(fn, opts...)
}

// HTTPScope registers an http_scope listener on DefaultRegistry.
func HTTPScope(fn func(ctx context.Context, hc *HTTPHookContext) error, opts ...HookOption) {
	DefaultRegistry().HTTPScope(fn, opts...)
}

// BeforeHTTP registers a before_http listener on DefaultRegistry.
func BeforeHTTP(fn func(ctx context.Context, hc *HTTPHookContext) error, opts ...HookOption) {
	DefaultRegistry().BeforeHTTP(fn, opts...)
}

// AfterHTTP registers an after_http listener on DefaultRegistry.
func AfterHTTP(fn func(ctx context.Context, hc *HTTPHookContext) error, opts ...HookOption) {
	DefaultRegistry().AfterHTTP(fn, opts...)
}

// OnHTTPError registers an on_http_error listener on DefaultRegistry.
func OnHTTPError(fn func(ctx context.Context, hc *HTTPHookContext, httpErr error) error, opts ...HookOption) {
	DefaultRegistry().OnHTTPError(fn, opts...)
}

// HTTPAgentPrincipal registers an http_agent_principal listener on DefaultRegistry.
func HTTPAgentPrincipal(fn func(ctx context.Context, hc *HTTPHookContext) (*AuthPrincipal, error), opts ...HookOption) {
	DefaultRegistry().HTTPAgentPrincipal(fn, opts...)
}

// HTTPAgentRuntimePrincipal registers an AgentRuntimePrincipal listener for http_agent_principal on DefaultRegistry.
func HTTPAgentRuntimePrincipal(fn func(ctx context.Context, hc *HTTPHookContext) (*AgentRuntimePrincipal, error), opts ...HookOption) {
	DefaultRegistry().HTTPAgentRuntimePrincipal(fn, opts...)
}

// BeforeCreateSession registers a before_create_session listener on DefaultRegistry.
func BeforeCreateSession(fn func(ctx context.Context, req *SessionCreateHookRequest) error, opts ...HookOption) {
	DefaultRegistry().BeforeCreateSession(fn, opts...)
}

// BeforeListSessions registers a before_list_sessions listener on DefaultRegistry.
func BeforeListSessions(fn func(ctx context.Context, q *SessionListHookQuery) error, opts ...HookOption) {
	DefaultRegistry().BeforeListSessions(fn, opts...)
}

// OnSessionCreated registers a session_created listener on DefaultRegistry.
func OnSessionCreated(fn func(ctx context.Context, req *SessionCreateHookRequest) error, opts ...HookOption) {
	DefaultRegistry().OnSessionCreated(fn, opts...)
}

// BeforeFeedback registers a feedback_before listener on DefaultRegistry.
func BeforeFeedback(fn func(ctx context.Context, fc *FeedbackHookContext) error, opts ...HookOption) {
	DefaultRegistry().BeforeFeedback(fn, opts...)
}

// AfterFeedback registers a feedback_after listener on DefaultRegistry.
func AfterFeedback(fn func(ctx context.Context, fc *FeedbackHookContext) error, opts ...HookOption) {
	DefaultRegistry().AfterFeedback(fn, opts...)
}

// OnFeedbackError registers a feedback_on_error listener on DefaultRegistry.
func OnFeedbackError(fn func(ctx context.Context, fc *FeedbackHookContext, fbErr error) error, opts ...HookOption) {
	DefaultRegistry().OnFeedbackError(fn, opts...)
}

// OnlineEval registers an online_eval scorer on DefaultRegistry.
func OnlineEval(fn func(ctx context.Context, ec OnlineEvalContext) (map[string]any, error), opts ...HookOption) {
	DefaultRegistry().OnlineEval(fn, opts...)
}

// toStringSet builds a trimmed non-empty lookup set from names.
func toStringSet(names []string) map[string]struct{} {
	set := make(map[string]struct{}, len(names))
	for _, n := range names {
		trimmed := strings.TrimSpace(n)
		// Only index non-empty names.
		if trimmed != "" {
			set[trimmed] = struct{}{}
		}
	}
	return set
}

// filterOutNames returns items excluding any entry present in dropSet.
func filterOutNames(items []string, dropSet map[string]struct{}) []string {
	out := make([]string, 0, len(items))
	for _, item := range items {
		// Retain items not listed in dropSet.
		if _, drop := dropSet[item]; !drop {
			out = append(out, item)
		}
	}
	return out
}

// filterKeepNames returns items present in keepSet preserving their original order.
func filterKeepNames(items []string, keepSet map[string]struct{}) []string {
	out := make([]string, 0, len(items))
	for _, item := range items {
		// Retain only items explicitly allowed by keepSet.
		if _, keep := keepSet[item]; keep {
			out = append(out, item)
		}
	}
	return out
}

// cloneAnyMap returns a shallow copy of src so hook context mutations stay isolated.
func cloneAnyMap(src map[string]any) map[string]any {
	// Return an initialized empty map when src is nil so callers can safely write entries.
	if src == nil {
		return map[string]any{}
	}
	dst := make(map[string]any, len(src))
	for k, v := range src {
		dst[k] = v
	}
	return dst
}
