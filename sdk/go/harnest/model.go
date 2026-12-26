// Model connectors, environment defaults, and per-model HTTP lifecycle interfaces for Harnest by Fused.
package harnest

import (
	"context"
	"errors"
	"net/http"
	"os"
	"strings"
	"sync"
)

// Supported upstream model wire protocol identifiers matching Harnest IR apiStyle values.
const (
	APIStyleResponses         = "responses"
	APIStyleChatCompletions   = "chat_completions"
	APIStyleAnthropicMessages = "anthropic_messages"
	APIStyleGemini            = "gemini"
)

// Bool returns a pointer to v for optional boolean configuration fields.
func Bool(v bool) *bool { return &v }

// Int returns a pointer to v for optional integer configuration fields.
func Int(v int) *int { return &v }

// Float64 returns a pointer to v for optional floating-point configuration fields.
func Float64(v float64) *float64 { return &v }

// String returns a pointer to v for optional string configuration fields.
func String(v string) *string { return &v }

// ModelConfig configures an LLM endpoint, credentials, generation defaults, and optional custom lifecycle.
type ModelConfig struct {
	ID               string            `json:"id,omitempty"`
	Provider         string            `json:"provider,omitempty"`
	Model            string            `json:"model,omitempty"`
	ModelEnv         string            `json:"model_env,omitempty"`
	BaseURL          string            `json:"base_url,omitempty"`
	BaseURLEnv       string            `json:"base_url_env,omitempty"`
	APIKey           string            `json:"-"`
	APIKeyEnv        string            `json:"api_key_env,omitempty"`
	APIStyle         string            `json:"api_style,omitempty"`
	Headers          map[string]string `json:"headers,omitempty"`
	HeadersEnv       map[string]string `json:"headers_env,omitempty"`
	Thinking         *bool             `json:"thinking,omitempty"`
	ThinkingEnabled  *bool             `json:"thinking_enabled,omitempty"`
	ThinkingBudget   *int              `json:"thinking_budget,omitempty"`
	ReasoningEffort  string            `json:"reasoning_effort,omitempty"`
	PromptCache      *bool             `json:"prompt_cache,omitempty"`
	ProviderPackage  string            `json:"provider_package,omitempty"`
	AzureDeployment  string            `json:"azure_deployment,omitempty"`
	AzureAPIVersion  string            `json:"azure_api_version,omitempty"`
	BedrockRegion    string            `json:"bedrock_region,omitempty"`
	VertexProject    string            `json:"vertex_project,omitempty"`
	VertexLocation   string            `json:"vertex_location,omitempty"`
	CredentialsFile  string            `json:"credentials_file,omitempty"`
	Temperature      *float64          `json:"temperature,omitempty"`
	MaxOutputTokens  *int              `json:"max_output_tokens,omitempty"`
	TopP             *float64          `json:"top_p,omitempty"`
	MaxAttempts      int               `json:"max_attempts,omitempty"`
	InitialBackoffMs int               `json:"initial_backoff_ms,omitempty"`
	AllowEmptyAPIKey bool              `json:"allow_empty_api_key,omitempty"`
	Lifecycle        ModelLifecycle    `json:"-"`
	TLS              *ModelTLS         `json:"tls,omitempty"`
}

// ModelTLS names certificate files for a model behind a private network. Relative paths start at the project directory.
type ModelTLS struct {
	CAFile   string `json:"caFile,omitempty"`
	CertFile string `json:"certFile,omitempty"`
	KeyFile  string `json:"keyFile,omitempty"`
}

// ModelLifecycle customizes per-model HTTP transport (such as custom mTLS) and request/response hooks.
type ModelLifecycle interface {
	CreateTransport(ctx context.Context, model ModelConfig) (*http.Client, error)
	BeforeRequest(ctx context.Context, req *http.Request, body map[string]any, model ModelConfig) (map[string]any, error)
	AfterResponse(ctx context.Context, res ModelStreamResult, model ModelConfig) (ModelStreamResult, error)
	OnError(ctx context.Context, err error, model ModelConfig)
	Close(ctx context.Context, model ModelConfig) error
}

// BaseModelLifecycle provides no-op defaults for ModelLifecycle so authors override only needed hooks.
type BaseModelLifecycle struct{}

// CreateTransport returns nil so the default stdlib HTTP client is used unless overridden.
func (BaseModelLifecycle) CreateTransport(context.Context, ModelConfig) (*http.Client, error) {
	return nil, nil
}

// BeforeRequest returns body unmodified before dialing the upstream model endpoint.
func (BaseModelLifecycle) BeforeRequest(_ context.Context, _ *http.Request, body map[string]any, _ ModelConfig) (map[string]any, error) {
	return body, nil
}

// AfterResponse returns res unmodified after streaming finishes.
func (BaseModelLifecycle) AfterResponse(_ context.Context, res ModelStreamResult, _ ModelConfig) (ModelStreamResult, error) {
	return res, nil
}

// OnError observes an upstream or lifecycle failure without additional side effects.
func (BaseModelLifecycle) OnError(context.Context, error, ModelConfig) {}

// Close releases per-model resources when shutting down.
func (BaseModelLifecycle) Close(context.Context, ModelConfig) error {
	return nil
}

// ModelContentPart represents a text, multimodal, or tool-call segment inside a ModelMessage.
type ModelContentPart struct {
	Type      string         `json:"type"`
	Text      string         `json:"text,omitempty"`
	Data      map[string]any `json:"data,omitempty"`
	MimeType  string         `json:"mime_type,omitempty"`
	Base64    string         `json:"base64,omitempty"`
	URL       string         `json:"url,omitempty"`
	AssetID   string         `json:"asset_id,omitempty"`
	Filename  string         `json:"filename,omitempty"`
	SizeBytes int64          `json:"size_bytes,omitempty"`
}

// ModelMessage represents one canonical conversation turn item sent to a model.
type ModelMessage struct {
	IsError    bool               `json:"is_error,omitempty"`
	RunID      string             `json:"run_id,omitempty"`
	Scheduled  bool               `json:"scheduled,omitempty"`
	Role       string             `json:"role"`
	Name       string             `json:"name,omitempty"`
	ToolCallID string             `json:"tool_call_id,omitempty"`
	Content    []ModelContentPart `json:"content,omitempty"`
	Text       string             `json:"text,omitempty"`
}

// ModelToolSchema describes a callable function tool passed to a model stream call.
type ModelToolSchema struct {
	Name        string         `json:"name"`
	Description string         `json:"description,omitempty"`
	InputSchema map[string]any `json:"input_schema,omitempty"`
}

// ModelToolCall captures one model-requested tool call parsed from an SSE stream.
type ModelToolCall struct {
	ID        string         `json:"id"`
	Name      string         `json:"name"`
	Arguments map[string]any `json:"arguments"`
	rawArgs   string
}

// ModelUsage records prompt, completion, and cached token counts for a model turn.
type ModelUsage struct {
	InputTokens  int `json:"input_tokens"`
	OutputTokens int `json:"output_tokens"`
	CachedTokens int `json:"cached_tokens,omitempty"`
}

// ModelStreamResult holds the final aggregated text, reasoning, tool calls, and usage of one model turn.
type ModelStreamResult struct {
	Text      string          `json:"text,omitempty"`
	Reasoning string          `json:"reasoning,omitempty"`
	ToolCalls []ModelToolCall `json:"tool_calls,omitempty"`
	Usage     ModelUsage      `json:"usage"`
}

// ModelStreamRequest carries conversation messages, instructions, and tools to POST /model/stream.
type ModelStreamRequest struct {
	ModelID      string            `json:"model_id,omitempty"`
	Model        *ModelConfig      `json:"model,omitempty"`
	Instructions string            `json:"instructions,omitempty"`
	Messages     []ModelMessage    `json:"messages"`
	Tools        []ModelToolSchema `json:"tools,omitempty"`
	OutputSchema map[string]any    `json:"output_schema,omitempty"`
}

// ModelStreamEvent represents one NDJSON event line emitted during POST /model/stream.
type ModelStreamEvent struct {
	Type     string             `json:"type"`
	Text     string             `json:"text,omitempty"`
	ToolCall *ModelToolCall     `json:"tool_call,omitempty"`
	Usage    *ModelUsage        `json:"usage,omitempty"`
	Result   *ModelStreamResult `json:"result,omitempty"`
	Error    string             `json:"error,omitempty"`
	Data     map[string]any     `json:"data,omitempty"`
}

// Model wraps a normalized ModelConfig and caches any custom HTTP transport created by ModelLifecycle.
type Model struct {
	cfg ModelConfig
	// authored is the model name from the project, without the default that agents get.
	authored string
	mu       sync.Mutex
	client   *http.Client
}

// IsCompiling reports whether offline IR compilation is active (HARNEST_COMPILING=1).
func IsCompiling() bool {
	return strings.TrimSpace(os.Getenv("HARNEST_COMPILING")) == "1"
}

// DeferredModel defers runtime model construction while HARNEST_COMPILING=1 so offline compilation avoids reading secrets or dialing APIs.
type DeferredModel struct {
	placeholder ModelConfig
	factory     func() (*Model, error)
	mu          sync.Mutex
	resolved    *Model
}

// NewDeferredModel creates a DeferredModel backed by placeholder metadata during compile mode and factory at runtime.
func NewDeferredModel(placeholder ModelConfig, factory func() (*Model, error)) *DeferredModel {
	return &DeferredModel{
		placeholder: normalizeModelConfig(placeholder),
		factory:     factory,
	}
}

// Resolve invokes the lazy factory outside compile mode and caches the resulting Model.
func (d *DeferredModel) Resolve() (*Model, error) {
	// Guard against nil receivers when optional deferred models are passed around.
	if d == nil {
		return nil, errors.New("harnest: deferred model is nil")
	}
	// Fail closed during compile mode so runtime factories never touch live credentials or endpoints.
	if IsCompiling() {
		return nil, errors.New("harnest: cannot resolve DeferredModel while HARNEST_COMPILING=1")
	}
	d.mu.Lock()
	defer d.mu.Unlock()
	// Reuse previously resolved Model so the factory executes at most once.
	if d.resolved != nil {
		return d.resolved, nil
	}
	// Reject deferred models constructed without a runtime factory.
	if d.factory == nil {
		return nil, errors.New("harnest: deferred model factory is nil")
	}
	m, err := d.factory()
	// Leave cache empty on failure so callers see the exact error and can retry if desired.
	if err != nil {
		return nil, err
	}
	// Refuse nil factory results rather than silently falling back to a default model.
	if m == nil {
		return nil, errors.New("harnest: deferred model factory returned nil")
	}
	d.resolved = m
	return m, nil
}

// Model returns a registered placeholder Model during offline compilation or resolves via factory at runtime.
func (d *DeferredModel) Model() (*Model, error) {
	// Guard against nil receivers consistently with Resolve.
	if d == nil {
		return nil, errors.New("harnest: deferred model is nil")
	}
	// Emit placeholder IR metadata without running runtime factory code during compile mode.
	if IsCompiling() {
		return NewModel(d.placeholder), nil
	}
	return d.Resolve()
}

// PlaceholderConfig returns a defensive copy of the placeholder ModelConfig used during offline compilation.
func (d *DeferredModel) PlaceholderConfig() ModelConfig {
	// Return normalized defaults when called on a nil receiver.
	if d == nil {
		return normalizeModelConfig(ModelConfig{})
	}
	return (&Model{cfg: d.placeholder}).Config()
}

// NewModel constructs a Model with normalized defaults and registers it with DefaultRegistry.
func NewModel(cfg ModelConfig) *Model {
	normalized := normalizeModelConfig(cfg)
	m := &Model{cfg: normalized, authored: strings.TrimSpace(cfg.Model)}
	DefaultRegistry().RegisterModel(m)
	return m
}

// FromOpenAIEnvironment constructs a Model wired to OPENAI_MODEL, OPENAI_BASE_URL, and optional OPENAI_API_KEY.
func FromOpenAIEnvironment() *Model {
	return NewModel(ModelConfig{
		ID:               "default",
		Provider:         "openai_compatible",
		ModelEnv:         "OPENAI_MODEL",
		BaseURLEnv:       "OPENAI_BASE_URL",
		APIKeyEnv:        "OPENAI_API_KEY",
		APIStyle:         APIStyleChatCompletions,
		AllowEmptyAPIKey: true,
	})
}

// ID returns the model's stable IR identifier.
func (m *Model) ID() string {
	// Return default ID safely if receiver is nil.
	if m == nil || m.cfg.ID == "" {
		return "default"
	}
	return m.cfg.ID
}

// Config returns a defensive copy of the model's authored configuration.
func (m *Model) Config() ModelConfig {
	// Guard against nil receivers when inspecting optional agent models.
	if m == nil {
		return normalizeModelConfig(ModelConfig{})
	}
	cp := m.cfg
	cp.Headers = cloneStringMap(m.cfg.Headers)
	cp.HeadersEnv = cloneStringMap(m.cfg.HeadersEnv)
	cp.Thinking = cloneBoolPtr(m.cfg.Thinking)
	cp.ThinkingEnabled = cloneBoolPtr(m.cfg.ThinkingEnabled)
	cp.ThinkingBudget = cloneIntPtr(m.cfg.ThinkingBudget)
	return cp
}

// cloneBoolPtr returns an independent copy of p when non-nil.
func cloneBoolPtr(p *bool) *bool {
	// Preserve nil so unset tri-state booleans remain distinguishable from false.
	if p == nil {
		return nil
	}
	v := *p
	return &v
}

// cloneIntPtr returns an independent copy of p when non-nil.
func cloneIntPtr(p *int) *int {
	// Preserve nil so unset numeric budgets remain distinguishable from zero.
	if p == nil {
		return nil
	}
	v := *p
	return &v
}

// normalizeModelConfig fills canonical provider, ID, protocol style, and fallback model name defaults.
func normalizeModelConfig(cfg ModelConfig) ModelConfig {
	// Assign default model key so single-model agents require no boilerplate ID.
	if strings.TrimSpace(cfg.ID) == "" {
		cfg.ID = "default"
	}
	// Default provider to openai for OpenAI-compatible chat/responses endpoints.
	if strings.TrimSpace(cfg.Provider) == "" {
		cfg.Provider = "openai"
	}
	// Default wire style to chat_completions matching FromOpenAIEnvironment.
	if strings.TrimSpace(cfg.APIStyle) == "" {
		cfg.APIStyle = APIStyleChatCompletions
	}
	// Populate fallback model ID from ModelEnv or canonical default so offline IR emission stays valid.
	if strings.TrimSpace(cfg.Model) == "" {
		cfg.Model = resolveEnvOrFallback(cfg.ModelEnv, "gpt-4o")
	}
	cfg.Headers = cloneStringMap(cfg.Headers)
	cfg.HeadersEnv = cloneStringMap(cfg.HeadersEnv)
	return cfg
}

// resolveRuntimeModelConfig resolves live environment variables and per-call overrides for streaming.
func (m *Model) resolveRuntimeModelConfig(override *ModelConfig) ModelConfig {
	cfg := m.Config()
	// Prefer live ModelEnv value over static compile-time fallback when set.
	if envModel := readTrimmedEnv(cfg.ModelEnv); envModel != "" {
		cfg.Model = envModel
	}
	// Prefer live BaseURLEnv value over static BaseURL when set.
	if envURL := readTrimmedEnv(cfg.BaseURLEnv); envURL != "" {
		cfg.BaseURL = envURL
	}
	// Resolve API key from environment only when literal APIKey was not set directly in Go.
	if strings.TrimSpace(cfg.APIKey) == "" && cfg.APIKeyEnv != "" {
		cfg.APIKey = readTrimmedEnv(cfg.APIKeyEnv)
	}
	// Default BaseURL by protocol when neither literal nor environment URL was supplied.
	if strings.TrimSpace(cfg.BaseURL) == "" {
		cfg.BaseURL = defaultProviderBaseURL(cfg.Provider, cfg.APIStyle)
	}
	cfg.BaseURL = strings.TrimRight(strings.TrimSpace(cfg.BaseURL), "/")
	cfg.Headers = mergeResolvedHeaders(cfg.Headers, cfg.HeadersEnv)
	applyModelCallOverride(&cfg, override)
	// Strip optional "openai/" LiteLLM wire-protocol prefix while keeping slashes in real model slugs.
	if strings.HasPrefix(cfg.Model, "openai/") {
		cfg.Model = strings.TrimPrefix(cfg.Model, "openai/")
	}
	return cfg
}

// applyModelCallOverride overlays per-request model, thinking, caching, retry, cloud, or sampling overrides sent by the runtime loop.
func applyModelCallOverride(dst *ModelConfig, override *ModelConfig) {
	// Skip when caller passed no per-turn override block.
	if override == nil {
		return
	}
	applyModelIdentityOverrides(dst, override)
	applyModelThinkingAndCloudOverrides(dst, override)
	applyModelSamplingOverrides(dst, override)
}

// applyModelIdentityOverrides copies model slug, endpoint URL, wire style, package, and API key overrides.
func applyModelIdentityOverrides(dst, override *ModelConfig) {
	// Honor dynamic BeforeModel model name overrides while retaining transport/lifecycle settings.
	if strings.TrimSpace(override.Model) != "" {
		dst.Model = strings.TrimSpace(override.Model)
	}
	// Allow runtime to supply resolved BaseURL when bridging from IR config.
	if strings.TrimSpace(override.BaseURL) != "" {
		dst.BaseURL = strings.TrimRight(strings.TrimSpace(override.BaseURL), "/")
	}
	// Allow runtime to supply resolved APIStyle when overridden.
	if strings.TrimSpace(override.APIStyle) != "" {
		dst.APIStyle = strings.TrimSpace(override.APIStyle)
	}
	// Forward optional provider package identifier.
	if strings.TrimSpace(override.ProviderPackage) != "" {
		dst.ProviderPackage = strings.TrimSpace(override.ProviderPackage)
	}
	// Allow runtime to supply resolved APIKey unless AllowEmptyAPIKey intentionally cleared it.
	if strings.TrimSpace(override.APIKey) != "" && strings.TrimSpace(dst.APIKey) == "" && !dst.AllowEmptyAPIKey {
		dst.APIKey = strings.TrimSpace(override.APIKey)
	}
}

// applyModelThinkingAndCloudOverrides copies thinking, prompt-cache, retry, and cloud connector overrides.
func applyModelThinkingAndCloudOverrides(dst, override *ModelConfig) {
	if override.Thinking != nil {
		dst.Thinking = cloneBoolPtr(override.Thinking)
	}
	if override.ThinkingEnabled != nil {
		dst.ThinkingEnabled = cloneBoolPtr(override.ThinkingEnabled)
	}
	if override.ThinkingBudget != nil {
		dst.ThinkingBudget = cloneIntPtr(override.ThinkingBudget)
	}
	if strings.TrimSpace(override.ReasoningEffort) != "" {
		dst.ReasoningEffort = strings.TrimSpace(override.ReasoningEffort)
	}
	if override.PromptCache != nil {
		dst.PromptCache = cloneBoolPtr(override.PromptCache)
	}
	if override.MaxAttempts > 0 {
		dst.MaxAttempts = override.MaxAttempts
	}
	if override.InitialBackoffMs > 0 {
		dst.InitialBackoffMs = override.InitialBackoffMs
	}
	applyModelCloudFields(dst, override)
}

// applyModelCloudFields copies Azure, Bedrock, Vertex, and CredentialsFile overrides when populated.
func applyModelCloudFields(dst, override *ModelConfig) {
	if strings.TrimSpace(override.AzureDeployment) != "" {
		dst.AzureDeployment = strings.TrimSpace(override.AzureDeployment)
	}
	if strings.TrimSpace(override.AzureAPIVersion) != "" {
		dst.AzureAPIVersion = strings.TrimSpace(override.AzureAPIVersion)
	}
	if strings.TrimSpace(override.BedrockRegion) != "" {
		dst.BedrockRegion = strings.TrimSpace(override.BedrockRegion)
	}
	if strings.TrimSpace(override.VertexProject) != "" {
		dst.VertexProject = strings.TrimSpace(override.VertexProject)
	}
	if strings.TrimSpace(override.VertexLocation) != "" {
		dst.VertexLocation = strings.TrimSpace(override.VertexLocation)
	}
	if strings.TrimSpace(override.CredentialsFile) != "" {
		dst.CredentialsFile = strings.TrimSpace(override.CredentialsFile)
	}
}

// applyModelSamplingOverrides copies temperature, max output tokens, top-p, and header overrides.
func applyModelSamplingOverrides(dst, override *ModelConfig) {
	if override.Temperature != nil {
		v := *override.Temperature
		dst.Temperature = &v
	}
	if override.MaxOutputTokens != nil {
		v := *override.MaxOutputTokens
		dst.MaxOutputTokens = &v
	}
	if override.TopP != nil {
		v := *override.TopP
		dst.TopP = &v
	}
	if len(override.Headers) > 0 {
		if dst.Headers == nil {
			dst.Headers = make(map[string]string, len(override.Headers))
		}
		for k, v := range override.Headers {
			dst.Headers[k] = v
		}
	}
}

// defaultProviderBaseURL selects the standard upstream base URL for a provider and API style.
func defaultProviderBaseURL(provider, apiStyle string) string {
	// Route local Ollama endpoints to their standard loopback port.
	if strings.EqualFold(provider, "ollama") {
		return "http://127.0.0.1:11434/v1"
	}
	// Select canonical cloud endpoint matching the configured wire protocol.
	switch apiStyle {
	case APIStyleAnthropicMessages:
		return "https://api.anthropic.com"
	case APIStyleGemini:
		return "https://generativelanguage.googleapis.com"
	default:
		return "https://api.openai.com/v1"
	}
}

// mergeResolvedHeaders combines static headers with headers resolved from environment variables.
func mergeResolvedHeaders(staticHeaders, envHeaders map[string]string) map[string]string {
	out := cloneStringMap(staticHeaders)
	// Return early when no environment-backed headers were configured.
	if len(envHeaders) == 0 {
		return out
	}
	// Initialize output map lazily when static headers were nil.
	if out == nil {
		out = make(map[string]string, len(envHeaders))
	}
	for headerName, envSpec := range envHeaders {
		// Resolve either ${VAR} template syntax or plain environment variable names.
		if val := resolveHeaderEnvSpec(envSpec); val != "" {
			out[headerName] = val
		}
	}
	return out
}

// resolveHeaderEnvSpec expands ${VAR} templates or reads a named environment variable directly.
func resolveHeaderEnvSpec(spec string) string {
	trimmed := strings.TrimSpace(spec)
	// Skip empty header specs defensively.
	if trimmed == "" {
		return ""
	}
	// Expand inline ${VAR} templates such as "Bearer ${TOKEN}".
	if strings.Contains(trimmed, "${") {
		return os.ExpandEnv(trimmed)
	}
	return readTrimmedEnv(trimmed)
}

// resolveEnvOrFallback returns the trimmed value of envName or fallback when unset.
func resolveEnvOrFallback(envName, fallback string) string {
	// Prefer live environment value when configured and non-blank.
	if val := readTrimmedEnv(envName); val != "" {
		return val
	}
	return fallback
}

// readTrimmedEnv reads and trims whitespace from an environment variable name.
func readTrimmedEnv(envName string) string {
	// Guard against empty env var names so os.Getenv is not called unnecessarily.
	if strings.TrimSpace(envName) == "" {
		return ""
	}
	return strings.TrimSpace(os.Getenv(strings.TrimSpace(envName)))
}

// cloneStringMap returns a shallow copy of src so caller mutations cannot affect stored state.
func cloneStringMap(src map[string]string) map[string]string {
	// Preserve nil maps to avoid allocating empty maps on every config read.
	if src == nil {
		return nil
	}
	dst := make(map[string]string, len(src))
	for k, v := range src {
		dst[k] = v
	}
	return dst
}
