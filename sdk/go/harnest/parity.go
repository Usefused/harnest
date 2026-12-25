// Authoring parity constructors and types mirroring Python v0.5.1 (model providers,
// cloud model connectors, token policies, runtime principals, remote/subagents,
// typed decisions, skill learning, sandbox network policies, custom HTTP routes,
// and private one-shot client inputs) for Harnest by Fused.
package harnest

import (
	"context"
	"errors"
	"fmt"
	"net/http"
	"strings"
	"sync"
	"time"
)

// ModelProvider constructs configured *Model instances for a custom provider key.
type ModelProvider interface {
	BuildModel(cfg ModelConfig) (*Model, error)
}

// ModelProviderFunc adapts a plain function into a ModelProvider.
type ModelProviderFunc func(cfg ModelConfig) (*Model, error)

// BuildModel invokes the underlying provider constructor function.
func (f ModelProviderFunc) BuildModel(cfg ModelConfig) (*Model, error) {
	return f(cfg)
}

// RegisterModelProvider registers a named custom model provider on r.
func (r *Registry) RegisterModelProvider(name string, provider ModelProvider) {
	trimmed := strings.TrimSpace(name)
	// Ignore nil registries, blank provider keys, or nil provider implementations.
	if r == nil || trimmed == "" || provider == nil {
		return
	}
	r.mu.Lock()
	defer r.mu.Unlock()
	// Lazily allocate the provider map for zero-value test registries.
	if r.modelProviders == nil {
		r.modelProviders = make(map[string]ModelProvider)
	}
	r.modelProviders[trimmed] = provider
}

// ModelProvider looks up a registered custom model provider by name.
func (r *Registry) ModelProvider(name string) (ModelProvider, bool) {
	// Return cleanly when queried against a nil registry.
	if r == nil {
		return nil, false
	}
	r.mu.RLock()
	defer r.mu.RUnlock()
	p, ok := r.modelProviders[strings.TrimSpace(name)]
	return p, ok
}

// RegisterModelProvider registers a named custom model provider on DefaultRegistry.
func RegisterModelProvider(name string, provider ModelProvider) {
	DefaultRegistry().RegisterModelProvider(name, provider)
}

// BedrockModel constructs a Model configured for Amazon Bedrock Anthropic/Converse models.
func BedrockModel(modelID string, opts ...func(*ModelConfig)) *Model {
	cfg := ModelConfig{
		ID:               "bedrock",
		Provider:         "bedrock",
		Model:            strings.TrimSpace(modelID),
		APIStyle:         APIStyleAnthropicMessages,
		AllowEmptyAPIKey: true,
	}
	// Apply caller-supplied overrides while preserving Bedrock provider defaults.
	for _, opt := range opts {
		if opt != nil {
			opt(&cfg)
		}
	}
	return NewModel(cfg)
}

// VertexModel constructs a Model configured for Google Cloud Vertex AI Gemini models.
func VertexModel(modelID string, opts ...func(*ModelConfig)) *Model {
	cfg := ModelConfig{
		ID:               "vertex",
		Provider:         "vertex",
		Model:            strings.TrimSpace(modelID),
		APIStyle:         APIStyleGemini,
		AllowEmptyAPIKey: true,
	}
	// Apply caller-supplied overrides while preserving Vertex provider defaults.
	for _, opt := range opts {
		if opt != nil {
			opt(&cfg)
		}
	}
	return NewModel(cfg)
}

// AzureOpenAIModel constructs a Model configured for Azure OpenAI deployments.
func AzureOpenAIModel(deployment string, opts ...func(*ModelConfig)) *Model {
	cfg := ModelConfig{
		ID:         "azure_openai",
		Provider:   "azure_openai",
		Model:      strings.TrimSpace(deployment),
		APIKeyEnv:  "AZURE_OPENAI_API_KEY",
		BaseURLEnv: "AZURE_OPENAI_ENDPOINT",
		APIStyle:   APIStyleChatCompletions,
	}
	// Apply caller-supplied overrides while preserving Azure OpenAI defaults.
	for _, opt := range opts {
		if opt != nil {
			opt(&cfg)
		}
	}
	return NewModel(cfg)
}

// ToolSelectorFunc filters or ranks tool schemas prior to a model call under a TokenPolicy.
type ToolSelectorFunc func(ctx context.Context, messages []ModelMessage, tools []ModelToolSchema) ([]ModelToolSchema, error)

// RequestTransformFunc rewrites outbound messages and tools prior to model execution under a TokenPolicy.
type RequestTransformFunc func(ctx context.Context, messages []ModelMessage, tools []ModelToolSchema) ([]ModelMessage, []ModelToolSchema, error)

// TokenCount pairs a token count with explicit provenance; estimates are never provider usage.
type TokenCount struct {
	Tokens    int  `json:"tokens"`
	Estimated bool `json:"estimated"`
}

// CountTokensFunc estimates token usage for outbound prompt messages and tool schemas.
type CountTokensFunc func(ctx context.Context, messages []ModelMessage, tools []ModelToolSchema) (TokenCount, error)

// TokenObserverFunc receives content-free TokenReport observations for policy checks and model calls.
type TokenObserverFunc func(ctx context.Context, report TokenReport)

// TokenReport records token budget estimates, call counts, usage, and violations for authoring parity.
type TokenReport struct {
	AgentName            string   `json:"agent_name,omitempty"`
	Phase                string   `json:"phase,omitempty"`
	ModelCalls           int      `json:"model_calls,omitempty"`
	EstimatedInputTokens int      `json:"estimated_input_tokens"`
	InputTokensEstimated bool     `json:"input_tokens_estimated,omitempty"`
	MaxInputTokens       int      `json:"max_input_tokens,omitempty"`
	MaxOutputTokens      int      `json:"max_output_tokens,omitempty"`
	ContextWindow        int      `json:"context_window,omitempty"`
	ReserveOutputTokens  int      `json:"reserve_output_tokens,omitempty"`
	InputTokens          int      `json:"input_tokens,omitempty"`
	OutputTokens         int      `json:"output_tokens,omitempty"`
	TotalTokens          int      `json:"total_tokens,omitempty"`
	CachedInputTokens    int      `json:"cached_input_tokens,omitempty"`
	DroppedMessages      int      `json:"dropped_messages,omitempty"`
	TruncatedToolResults int      `json:"truncated_tool_results,omitempty"`
	SelectedTools        int      `json:"selected_tools,omitempty"`
	RemovedTools         int      `json:"removed_tools,omitempty"`
	DryRun               bool     `json:"dry_run,omitempty"`
	Exceeded             bool     `json:"exceeded,omitempty"`
	Actions              []string `json:"actions,omitempty"`
}

// TokenPolicy configures input/output token limits, turn compaction, tool selection, callbacks, and dry-run reporting.
type TokenPolicy struct {
	Enabled              *bool                `json:"enabled,omitempty"`
	Observe              *bool                `json:"observe,omitempty"`
	Enforce              *bool                `json:"enforce,omitempty"`
	MaxInputTokens       int                  `json:"max_input_tokens,omitempty"`
	MaxOutputTokens      int                  `json:"max_output_tokens,omitempty"`
	MaxTotalTokens       int                  `json:"max_total_tokens,omitempty"`
	MaxModelCalls        int                  `json:"max_model_calls,omitempty"`
	ContextWindow        int                  `json:"context_window,omitempty"`
	ReserveOutputTokens  int                  `json:"reserve_output_tokens,omitempty"`
	OutputTokenParameter string               `json:"output_token_parameter,omitempty"`
	KeepRecentTurns      int                  `json:"keep_recent_turns,omitempty"`
	MaxToolResultChars   int                  `json:"max_tool_result_chars,omitempty"`
	OnExceed             string               `json:"on_exceed,omitempty"`
	DryRun               bool                 `json:"dry_run,omitempty"`
	ToolSelector         ToolSelectorFunc     `json:"-"`
	RequestTransform     RequestTransformFunc `json:"-"`
	CountTokens          CountTokensFunc      `json:"-"`
	Observer             TokenObserverFunc    `json:"-"`
}

// AgentRuntimePrincipal identifies the runtime agent identity and granted permissions,
// distinct from caller authentication principals so HTTP and agent privileges never conflate.
type AgentRuntimePrincipal struct {
	Subject     string         `json:"subject,omitempty"`
	Permissions []string       `json:"permissions,omitempty"`
	Scopes      []string       `json:"scopes,omitempty"`
	Claims      map[string]any `json:"claims,omitempty"`
}

// HasPermission reports whether p explicitly grants perm.
func (p AgentRuntimePrincipal) HasPermission(perm string) bool {
	target := strings.TrimSpace(perm)
	// Reject blank permission names so empty strings never match accidentally.
	if target == "" {
		return false
	}
	for _, granted := range p.Permissions {
		// Require an exact trimmed match to prevent implicit wildcard escalation.
		if strings.TrimSpace(granted) == target {
			return true
		}
	}
	return false
}

// RemoteAgentConfig describes an external A2A or HTTP remote agent endpoint.
type RemoteAgentConfig struct {
	Name          string            `json:"name"`
	Description   string            `json:"description,omitempty"`
	URL           string            `json:"url"`
	Audience      string            `json:"audience,omitempty"`
	Scopes        []string          `json:"scopes,omitempty"`
	HeadersEnv    map[string]string `json:"headers_env,omitempty"`
	TimeoutSecs   int               `json:"timeout_seconds,omitempty"`
	Permissions   []string          `json:"permissions,omitempty"`
	AllowedHosts  []string          `json:"allowed_hosts,omitempty"`
	AllowInsecure bool              `json:"allow_insecure,omitempty"`
}

// RemoteAgent declares a remote agent callable over A2A or HTTP delegation.
type RemoteAgent struct {
	cfg RemoteAgentConfig
}

// NewRemoteAgent constructs a normalized RemoteAgent definition.
func NewRemoteAgent(cfg RemoteAgentConfig) *RemoteAgent {
	cp := cfg
	cp.Name = strings.TrimSpace(cfg.Name)
	cp.URL = strings.TrimSpace(cfg.URL)
	cp.Audience = strings.TrimSpace(cfg.Audience)
	cp.Scopes = appendUniqueNonEmpty(nil, cfg.Scopes...)
	cp.Permissions = appendUniqueNonEmpty(nil, cfg.Permissions...)
	cp.AllowedHosts = appendUniqueNonEmpty(nil, cfg.AllowedHosts...)
	cp.HeadersEnv = cloneStringMap(cfg.HeadersEnv)
	return &RemoteAgent{cfg: cp}
}

// Name returns the remote agent's authored identifier.
func (r *RemoteAgent) Name() string {
	// Return empty string safely on nil receivers.
	if r == nil {
		return ""
	}
	return r.cfg.Name
}

// Config returns a defensive copy of the remote agent configuration.
func (r *RemoteAgent) Config() RemoteAgentConfig {
	// Return zero value safely on nil receivers.
	if r == nil {
		return RemoteAgentConfig{}
	}
	cp := r.cfg
	cp.Scopes = append([]string(nil), r.cfg.Scopes...)
	cp.Permissions = append([]string(nil), r.cfg.Permissions...)
	cp.AllowedHosts = append([]string(nil), r.cfg.AllowedHosts...)
	cp.HeadersEnv = cloneStringMap(r.cfg.HeadersEnv)
	return cp
}

// SubAgent declares a delegated child agent definition mirroring Python's SubAgent constructor.
func SubAgent(cfg AgentConfig) *Agent {
	agent := NewAgent(cfg)
	// Index named subagents in DefaultRegistry so manifest compilation discovers them.
	if name := agent.Name(); name != "" {
		reg := DefaultRegistry()
		reg.mu.Lock()
		reg.subagents[name] = agent
		reg.mu.Unlock()
	}
	return agent
}

// DecisionKind classifies the structured output shape returned by a DecisionProvider.
type DecisionKind string

const (
	// DecisionKindPredicate produces a boolean verdict with optional confidence and rationale.
	DecisionKindPredicate DecisionKind = "predicate"
	// DecisionKindChoice selects one option from a bounded set of candidate strings.
	DecisionKindChoice DecisionKind = "choice"
	// DecisionKindScore produces a bounded numeric score.
	DecisionKindScore DecisionKind = "score"
)

// DecisionCapabilities declares which decision kinds and execution features a provider supports.
type DecisionCapabilities struct {
	Kinds          []DecisionKind `json:"kinds,omitempty"`
	SupportsBatch  bool           `json:"supports_batch,omitempty"`
	SupportsScores bool           `json:"supports_scores,omitempty"`
	MaxChoices     int            `json:"max_choices,omitempty"`
}

// DecisionRequest asks a DecisionProvider to evaluate a predicate, choice, or score.
type DecisionRequest struct {
	Kind      DecisionKind   `json:"kind"`
	Name      string         `json:"name,omitempty"`
	Prompt    string         `json:"prompt"`
	Input     any            `json:"input,omitempty"`
	Choices   []string       `json:"choices,omitempty"`
	MinScore  *float64       `json:"min_score,omitempty"`
	MaxScore  *float64       `json:"max_score,omitempty"`
	Threshold *float64       `json:"threshold,omitempty"`
	Metadata  map[string]any `json:"metadata,omitempty"`
}

// DecisionResult carries the typed outcome, confidence, and optional rationale of a decision call.
type DecisionResult struct {
	Kind       DecisionKind   `json:"kind"`
	Predicate  *bool          `json:"predicate,omitempty"`
	Choice     string         `json:"choice,omitempty"`
	Score      *float64       `json:"score,omitempty"`
	Confidence *float64       `json:"confidence,omitempty"`
	Rationale  string         `json:"rationale,omitempty"`
	Metadata   map[string]any `json:"metadata,omitempty"`
}

// DecisionProvider evaluates typed decisions independently of any specific model backend.
type DecisionProvider interface {
	Capabilities() DecisionCapabilities
	Decide(ctx context.Context, req DecisionRequest) (DecisionResult, error)
}

// Predicate builds a boolean DecisionRequest evaluated against prompt and input.
func Predicate(name, prompt string) DecisionRequest {
	return DecisionRequest{
		Kind:   DecisionKindPredicate,
		Name:   strings.TrimSpace(name),
		Prompt: prompt,
	}
}

// Choice builds a categorical DecisionRequest restricted to the supplied choices.
func Choice(name, prompt string, choices ...string) DecisionRequest {
	return DecisionRequest{
		Kind:    DecisionKindChoice,
		Name:    strings.TrimSpace(name),
		Prompt:  prompt,
		Choices: append([]string(nil), choices...),
	}
}

// Score builds a bounded numeric DecisionRequest spanning [minScore, maxScore].
func Score(name, prompt string, minScore, maxScore float64) DecisionRequest {
	return DecisionRequest{
		Kind:     DecisionKindScore,
		Name:     strings.TrimSpace(name),
		Prompt:   prompt,
		MinScore: Float64(minScore),
		MaxScore: Float64(maxScore),
	}
}

// Judge wraps a DecisionProvider to execute Predicate, Choice, and Score evaluations.
type Judge struct {
	provider DecisionProvider
}

// NewJudge constructs a Judge backed by provider.
func NewJudge(provider DecisionProvider) *Judge {
	return &Judge{provider: provider}
}

// Evaluate dispatches req to the underlying DecisionProvider.
func (j *Judge) Evaluate(ctx context.Context, req DecisionRequest) (DecisionResult, error) {
	// Fail clearly when callers invoke a Judge with no configured provider.
	if j == nil || j.provider == nil {
		return DecisionResult{}, errors.New("harnest: judge decision provider is not configured")
	}
	return j.provider.Decide(ctx, req)
}

// SkillLearningConfig configures automated skill observation, proposal review, and scoping.
type SkillLearningConfig struct {
	Enabled      bool   `json:"enabled"`
	Mode         string `json:"mode,omitempty"`
	Scope        string `json:"scope,omitempty"`
	MinSuccesses int    `json:"min_successes,omitempty"`
	MaxVersions  int    `json:"max_versions,omitempty"`
	RequireEval  bool   `json:"require_eval,omitempty"`
}

// Canonical sandbox network policy mode values matching contract.SandboxNetwork*.
const (
	SandboxNetworkNone         = "none"
	SandboxNetworkUnrestricted = "unrestricted"
	SandboxNetworkAllowlist    = "allowlist"
)

// SandboxNetworkPolicy specifies outbound network access rules enforced for a sandbox run.
type SandboxNetworkPolicy struct {
	Mode                 string   `json:"mode"`
	AllowedHosts         []string `json:"allowed_hosts,omitempty"`
	AllowedPorts         []int    `json:"allowed_ports,omitempty"`
	BlockPrivateNetworks bool     `json:"block_private_networks,omitempty"`
}

// Validate checks that mode, allowed hosts, and port numbers are consistent.
func (p SandboxNetworkPolicy) Validate() error {
	switch p.Mode {
	case SandboxNetworkNone, SandboxNetworkUnrestricted:
		// Reject allowlist fields outside allowlist mode so misconfigurations fail fast.
		if len(p.AllowedHosts) > 0 || len(p.AllowedPorts) > 0 {
			return errors.New("allowed_hosts and allowed_ports are only valid when mode is allowlist")
		}
		return nil
	case SandboxNetworkAllowlist:
		// Verify host allowlist entries before checking port bounds.
		if err := validateSandboxHosts(p.AllowedHosts); err != nil {
			return err
		}
		return validateSandboxPorts(p.AllowedPorts)
	default:
		return errors.New("sandbox network policy mode must be none, unrestricted, or allowlist")
	}
}

// validateSandboxHosts ensures allowlist mode specifies at least one non-blank host.
func validateSandboxHosts(hosts []string) error {
	// Refuse an empty allowlist because it is ambiguous between deny-all and misconfiguration.
	if len(hosts) == 0 {
		return errors.New("allowed_hosts must not be empty when mode is allowlist")
	}
	for _, host := range hosts {
		// Reject blank hostnames that cannot match any destination.
		if strings.TrimSpace(host) == "" {
			return errors.New("allowed_hosts entries must not be empty")
		}
	}
	return nil
}

// validateSandboxPorts ensures every configured port falls within 1..65535.
func validateSandboxPorts(ports []int) error {
	for _, port := range ports {
		// Reject out-of-range TCP/UDP port numbers.
		if port < 1 || port > 65535 {
			return fmt.Errorf("allowed_ports entry %d must be between 1 and 65535", port)
		}
	}
	return nil
}

// CustomHTTPRoute declares an application HTTP route registered via RegisterHTTPRoute.
type CustomHTTPRoute struct {
	Pattern string
	Handler http.Handler
}

// NewCustomHTTPRoute builds a CustomHTTPRoute and registers it on DefaultRegistry when handler is non-nil.
func NewCustomHTTPRoute(pattern string, handler http.Handler) CustomHTTPRoute {
	route := CustomHTTPRoute{
		Pattern: strings.TrimSpace(pattern),
		Handler: handler,
	}
	// Register immediately to mirror Python's custom route decorator ergonomics.
	if route.Pattern != "" && route.Handler != nil {
		DefaultRegistry().RegisterHTTPRoute(route.Pattern, route.Handler)
	}
	return route
}

// PrivateInput declares a schema-only private one-shot client input tool excluded from durable history.
func PrivateInput[In any](name, description string) *ToolDef {
	def := ClientTool[In](name, description)
	def.privateInput = true
	return def
}

// AuthenticationError signals a sanitized HTTP or agent authentication failure (status 401/403).
type AuthenticationError struct {
	Code    string
	Message string
	Cause   error
}

// Error returns the sanitized authentication error message.
func (e *AuthenticationError) Error() string {
	// Fall back to a generic unauthorized message when Message is blank.
	if e == nil || strings.TrimSpace(e.Message) == "" {
		return "authentication failed"
	}
	return e.Message
}

// Unwrap exposes the underlying error for errors.Is/errors.As without leaking details in Error().
func (e *AuthenticationError) Unwrap() error {
	// Guard against nil error pointers.
	if e == nil {
		return nil
	}
	return e.Cause
}

// SandboxBudget constrains CPU, memory, process count, and scratch disk usage inside a sandbox.
type SandboxBudget struct {
	CPU          *float64 `json:"cpu,omitempty"`
	MemoryBytes  *int64   `json:"memoryBytes,omitempty"`
	PIDs         *int     `json:"pids,omitempty"`
	ScratchBytes *int64   `json:"scratchBytes,omitempty"`
}

// SandboxConfig declares a full sandbox profile including language, network rules, and resource budget.
type SandboxConfig struct {
	Name           string                `json:"name"`
	Provider       string                `json:"provider"`
	Language       string                `json:"language,omitempty"`
	Image          string                `json:"image,omitempty"`
	TimeoutSeconds int                   `json:"timeout_seconds,omitempty"`
	MaxOutputBytes int64                 `json:"max_output_bytes,omitempty"`
	Network        *SandboxNetworkPolicy `json:"network,omitempty"`
	Budget         *SandboxBudget        `json:"budget,omitempty"`
}

// ServerTLSConfig configures server TLS and optional mutual TLS verification in IR.
type ServerTLSConfig struct {
	CertFile   string `json:"certFile"`
	KeyFile    string `json:"keyFile"`
	CACerts    string `json:"caCerts,omitempty"`
	ClientAuth string `json:"clientAuth,omitempty"`
}

// ServerCORSConfig configures Cross-Origin Resource Sharing headers on the HTTP server in IR.
type ServerCORSConfig struct {
	AllowedOrigins   []string `json:"allowedOrigins,omitempty"`
	AllowedMethods   []string `json:"allowedMethods,omitempty"`
	AllowedHeaders   []string `json:"allowedHeaders,omitempty"`
	AllowCredentials bool     `json:"allowCredentials,omitempty"`
	MaxAgeSeconds    int      `json:"maxAgeSeconds,omitempty"`
}

// ServerConfig configures runtime HTTP protocol surfaces, limits, TLS, and CORS policies.
type ServerConfig struct {
	A2A                    bool              `json:"a2a,omitempty"`
	AGUI                   bool              `json:"agui,omitempty"`
	Live                   bool              `json:"live,omitempty"`
	OpenAPI                bool              `json:"openapi,omitempty"`
	Playground             bool              `json:"playground,omitempty"`
	Host                   string            `json:"host,omitempty"`
	Port                   int               `json:"port,omitempty"`
	AllowRemote            bool              `json:"allowRemote,omitempty"`
	MaxRequestBytes        int64             `json:"maxRequestBytes,omitempty"`
	MaxConcurrentRequests  int               `json:"maxConcurrentRequests,omitempty"`
	RequestTimeoutSeconds  float64           `json:"requestTimeoutSeconds,omitempty"`
	AgentPrincipal         string            `json:"agentPrincipal,omitempty"`
	Feedback               bool              `json:"feedback,omitempty"`
	OnlineEval             bool              `json:"onlineEval,omitempty"`
	ProtectedStatePrefixes []string          `json:"protectedStatePrefixes,omitempty"`
	TLS                    *ServerTLSConfig  `json:"tls,omitempty"`
	CORS                   *ServerCORSConfig `json:"cors,omitempty"`
}

// ThresholdPolicy decides whether a numeric Score verdict passes a configured minimum threshold.
type ThresholdPolicy struct {
	Min       float64 `json:"min"`
	Inclusive bool    `json:"inclusive,omitempty"`
}

// Allows reports whether score satisfies the configured threshold bound.
func (p ThresholdPolicy) Allows(score float64) bool {
	// Honor inclusive >= comparison when opted in; otherwise require strict >.
	if p.Inclusive {
		return score >= p.Min
	}
	return score > p.Min
}

// ChoicePolicy constrains acceptable Choice verdicts to an allowlist with an optional fallback label.
type ChoicePolicy struct {
	Allowed  []string `json:"allowed,omitempty"`
	Fallback string   `json:"fallback,omitempty"`
}

// Resolve validates choice against Allowed, returning Fallback when configured or an error otherwise.
func (p ChoicePolicy) Resolve(choice string) (string, error) {
	trimmed := strings.TrimSpace(choice)
	// Allow any non-empty label when no explicit allowlist is defined.
	if len(p.Allowed) == 0 {
		return trimmed, nil
	}
	for _, candidate := range p.Allowed {
		// Match trimmed choice strings case-insensitively to prevent whitespace drift.
		if strings.EqualFold(strings.TrimSpace(candidate), trimmed) {
			return strings.TrimSpace(candidate), nil
		}
	}
	// Fall back gracefully when a default choice label is configured.
	if strings.TrimSpace(p.Fallback) != "" {
		return strings.TrimSpace(p.Fallback), nil
	}
	return "", fmt.Errorf("harnest: choice %q is not permitted by ChoicePolicy", trimmed)
}

// DailyBudget enforces a per-UTC-day call limit for automated decision judge evaluations.
type DailyBudget struct {
	MaxCalls int
	Now      func() time.Time

	mu    sync.Mutex
	day   string
	count int
}

// NewDailyBudget creates a DailyBudget permitting up to maxCalls evaluations per UTC day.
func NewDailyBudget(maxCalls int) *DailyBudget {
	return &DailyBudget{MaxCalls: maxCalls, Now: time.Now}
}

// Allow consumes one evaluation credit for the current UTC day and reports whether it stayed within budget.
func (b *DailyBudget) Allow() bool {
	// Unlimited budgets always permit evaluations.
	if b == nil || b.MaxCalls <= 0 {
		return true
	}
	nowFn := b.Now
	// Default to time.Now when callers did not inject a deterministic test clock.
	if nowFn == nil {
		nowFn = time.Now
	}
	today := nowFn().UTC().Format("2006-01-02")
	b.mu.Lock()
	defer b.mu.Unlock()
	// Reset counter at UTC midnight rollover.
	if b.day != today {
		b.day = today
		b.count = 0
	}
	// Fail closed once daily evaluation limit has been reached.
	if b.count >= b.MaxCalls {
		return false
	}
	b.count++
	return true
}

// Remaining returns how many evaluation credits remain for the current UTC day.
func (b *DailyBudget) Remaining() int {
	// Report zero remaining on nil budgets or non-positive limits.
	if b == nil || b.MaxCalls <= 0 {
		return 0
	}
	nowFn := b.Now
	// Default to wall clock when no test clock is set.
	if nowFn == nil {
		nowFn = time.Now
	}
	today := nowFn().UTC().Format("2006-01-02")
	b.mu.Lock()
	defer b.mu.Unlock()
	// When the tracked day has rolled over, the full daily allowance is available.
	if b.day != today {
		return b.MaxCalls
	}
	rem := b.MaxCalls - b.count
	if rem < 0 {
		return 0
	}
	return rem
}

// DecisionJudge evaluates typed decisions with optional DailyBudget enforcement.
type DecisionJudge interface {
	Decide(ctx context.Context, req DecisionRequest) (DecisionResult, error)
}

// BoundJudge binds a DecisionProvider to a fixed DecisionRequest template and optional budget/policy guards.
type BoundJudge struct {
	provider DecisionProvider
	template DecisionRequest
	budget   *DailyBudget
}

// NewBoundJudge constructs a BoundJudge combining provider, request template, and optional DailyBudget.
func NewBoundJudge(provider DecisionProvider, template DecisionRequest, budget *DailyBudget) *BoundJudge {
	return &BoundJudge{provider: provider, template: template, budget: budget}
}

// Decide evaluates input against the bound template while enforcing any attached DailyBudget.
func (b *BoundJudge) Decide(ctx context.Context, req DecisionRequest) (DecisionResult, error) {
	// Reject unconfigured bound judges clearly.
	if b == nil || b.provider == nil {
		return DecisionResult{}, errors.New("harnest: bound judge provider is not configured")
	}
	// Enforce daily evaluation cap before issuing upstream provider calls.
	if b.budget != nil && !b.budget.Allow() {
		return DecisionResult{}, errors.New("harnest: decision daily budget exceeded")
	}
	return b.provider.Decide(ctx, mergeDecisionRequest(b.template, req))
}

// Evaluate runs input through the bound decision template using Decide.
func (b *BoundJudge) Evaluate(ctx context.Context, input any) (DecisionResult, error) {
	return b.Decide(ctx, DecisionRequest{Input: input})
}

// mergeDecisionRequest fills unset fields on req from template while preserving explicit per-call overrides.
func mergeDecisionRequest(template, req DecisionRequest) DecisionRequest {
	out := template
	// Preserve explicit kind override when provided by caller.
	if req.Kind != "" {
		out.Kind = req.Kind
	}
	// Preserve explicit name override when provided.
	if strings.TrimSpace(req.Name) != "" {
		out.Name = strings.TrimSpace(req.Name)
	}
	// Preserve explicit prompt override when provided.
	if strings.TrimSpace(req.Prompt) != "" {
		out.Prompt = req.Prompt
	}
	// Always forward runtime input value when non-nil.
	if req.Input != nil {
		out.Input = req.Input
	}
	// Override choice allowlist only when caller supplied choices.
	if len(req.Choices) > 0 {
		out.Choices = append([]string(nil), req.Choices...)
	}
	// Merge numeric bounds when explicitly overridden.
	if req.MinScore != nil {
		out.MinScore = req.MinScore
	}
	if req.MaxScore != nil {
		out.MaxScore = req.MaxScore
	}
	if req.Threshold != nil {
		out.Threshold = req.Threshold
	}
	// Shallow-copy metadata when provided so templates remain immutable.
	if req.Metadata != nil {
		out.Metadata = cloneAnyMap(req.Metadata)
	}
	return out
}
