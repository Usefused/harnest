// Resolves the model behind Build with AI from company packs and the environment.
package studio

import (
	"crypto/x509"
	"fmt"
	"net/url"
	"os"
	"strconv"
	"strings"

	"harnest.dev/harnest/internal/goruntime/llm"
)

const (
	defaultBuilderTimeout   = 120
	maxBuilderTimeout       = 1800
	defaultBuilderMaxTokens = 12000
	maxBuilderMaxTokens     = 131072
)

// builderDefaults are the fields that studio.yaml may set under builder. It names a key's variable, never the key.
type builderDefaults struct {
	Model     string `yaml:"model"`
	APIBase   string `yaml:"api_base"`
	APIKeyEnv string `yaml:"api_key_env"`
	CABundle  string `yaml:"ca_bundle"`
	Timeout   int    `yaml:"timeout"`
	MaxTokens int    `yaml:"max_tokens"`
}

// builderConfig is the result for the lifetime of the server.
type builderConfig struct {
	model     string
	apiBase   string
	apiKey    string
	caBundle  string
	timeout   int
	maxTokens int
}

// builderProvider describes how to reach one provider without further settings.
type builderProvider struct {
	name    string
	style   string
	baseURL string
	keys    []string
	bases   []string
	keyless bool
}

var builderProviders = []builderProvider{
	{name: "openai", style: llm.APIStyleChatCompletions, baseURL: "https://api.openai.com/v1", keys: []string{"OPENAI_API_KEY"}, bases: []string{"OPENAI_BASE_URL"}},
	{name: "anthropic", style: llm.APIStyleAnthropicMessages, baseURL: "https://api.anthropic.com", keys: []string{"ANTHROPIC_API_KEY"}},
	{name: "gemini", style: llm.APIStyleGemini, baseURL: "https://generativelanguage.googleapis.com", keys: []string{"GEMINI_API_KEY", "GOOGLE_API_KEY"}},
	{name: "ollama", style: llm.APIStyleChatCompletions, baseURL: "http://127.0.0.1:11434/v1", keyless: true},
}

// overlay replaces only the fields that a later pack sets.
func (d builderDefaults) overlay(next builderDefaults) builderDefaults {
	d.Model = firstText(next.Model, d.Model)
	d.APIBase = firstText(next.APIBase, d.APIBase)
	d.APIKeyEnv = firstText(next.APIKeyEnv, d.APIKeyEnv)
	d.CABundle = firstText(next.CABundle, d.CABundle)
	if next.Timeout != 0 {
		d.Timeout = next.Timeout
	}
	if next.MaxTokens != 0 {
		d.MaxTokens = next.MaxTokens
	}
	return d
}

// check finds mistakes of a setup without the local environment, so a company CLI cannot ship them.
func (d builderDefaults) check() error {
	for name, value := range map[string][2]int{"timeout": {d.Timeout, maxBuilderTimeout}, "max_tokens": {d.MaxTokens, maxBuilderMaxTokens}} {
		// Zero means that the setup leaves the default.
		if value[0] < 0 || value[0] > value[1] {
			return fmt.Errorf("builder.%s must be between 1 and %d", name, value[1])
		}
	}
	return builderConfig{apiBase: d.APIBase, caBundle: d.CABundle}.validate()
}

// firstText returns the first value that is not blank.
func firstText(values ...string) string {
	for _, value := range values {
		if trimmed := strings.TrimSpace(value); trimmed != "" {
			return trimmed
		}
	}
	return ""
}

// firstEnv returns the first environment variable that is set.
func firstEnv(names ...string) string {
	for _, name := range names {
		if value := strings.TrimSpace(os.Getenv(name)); value != "" {
			return value
		}
	}
	return ""
}

// newBuilderConfig applies the packs in launch order. The local environment decides over them.
func newBuilderConfig(packs []*loadedPack) (builderConfig, error) {
	defaults := builderDefaults{Timeout: defaultBuilderTimeout, MaxTokens: defaultBuilderMaxTokens}
	for _, pack := range packs {
		defaults = defaults.overlay(pack.Builder)
	}
	config := builderConfig{
		model:    firstText(os.Getenv("HARNEST_BUILDER_MODEL"), defaults.Model, os.Getenv("OPENAI_MODEL")),
		apiBase:  strings.TrimRight(firstText(os.Getenv("HARNEST_BUILDER_API_BASE"), defaults.APIBase), "/"),
		apiKey:   firstEnv("HARNEST_BUILDER_API_KEY"),
		caBundle: firstText(os.Getenv("HARNEST_BUILDER_CA_BUNDLE"), defaults.CABundle),
	}
	if config.apiKey == "" && defaults.APIKeyEnv != "" {
		config.apiKey = firstEnv(defaults.APIKeyEnv)
	}
	var err error
	if config.timeout, err = builderLimit("HARNEST_BUILDER_TIMEOUT_SECONDS", defaults.Timeout, maxBuilderTimeout); err != nil {
		return builderConfig{}, err
	}
	if config.maxTokens, err = builderLimit("HARNEST_BUILDER_MAX_TOKENS", defaults.MaxTokens, maxBuilderMaxTokens); err != nil {
		return builderConfig{}, err
	}
	return config, config.validate()
}

// builderLimit reads a number from the environment and checks its range.
func builderLimit(name string, fallback, limit int) (int, error) {
	value := fallback
	if raw := firstEnv(name); raw != "" {
		var err error
		if value, err = strconv.Atoi(raw); err != nil {
			return 0, fmt.Errorf("%s must be a number", name)
		}
	}
	if value < 1 || value > limit {
		return 0, fmt.Errorf("Studio's builder limit must be between 1 and %d (%s)", limit, name)
	}
	return value, nil
}

// validate reports settings that would only fail with the first request.
func (c builderConfig) validate() error {
	if c.apiBase != "" {
		if err := checkEndpoint(c.apiBase); err != nil {
			return fmt.Errorf("Studio's builder api_base: %w", err)
		}
	}
	if c.caBundle == "" {
		return nil
	}
	raw, err := os.ReadFile(c.caBundle)
	if err != nil {
		return fmt.Errorf("read Studio's builder CA bundle: %w", err)
	}
	if !x509.NewCertPool().AppendCertsFromPEM(raw) || strings.Contains(string(raw), "PRIVATE KEY") {
		return fmt.Errorf("Studio's builder CA bundle must contain only PEM certificates: %s", c.caBundle)
	}
	return nil
}

// checkEndpoint accepts an HTTP address without anything secret in it.
func checkEndpoint(raw string) error {
	parsed, err := url.Parse(raw)
	valid := err == nil && (parsed.Scheme == "http" || parsed.Scheme == "https") && parsed.Hostname() != ""
	valid = valid && !strings.ContainsAny(raw, " \"'")
	if !valid || parsed.User != nil || parsed.RawQuery != "" || parsed.Fragment != "" {
		return invalid("Use an http or https address without credentials, query or fragment.")
	}
	return nil
}

// settings returns what the browser may know. It never includes the key.
func (c builderConfig) settings() map[string]any {
	return map[string]any{
		"model": c.model, "configured": c.model != "", "custom_ca": c.caBundle != "", "timeout": c.timeout, "max_tokens": c.maxTokens,
	}
}

// resolve combines the settings with the choices of one request.
func (c builderConfig) resolve(body builderRequest) (llm.ModelConfig, error) {
	model := firstText(body.Model, c.model)
	if model == "" {
		return llm.ModelConfig{}, invalid("Choose a builder model first, for example openai/your-model.")
	}
	provider, name := c.provider(model)
	key := firstText(c.apiKey, firstEnv(provider.keys...))
	base := firstText(c.apiBase, firstEnv(provider.bases...), provider.baseURL)
	// A company or local endpoint may work without a key, the public ones never do.
	keyless := provider.keyless || base != provider.baseURL
	if key == "" && !keyless {
		return llm.ModelConfig{}, invalid("Set HARNEST_BUILDER_API_KEY or %s in the terminal, then start Studio again.", provider.keys[0])
	}
	tokens := clampLimit(body.MaxTokens, c.maxTokens, maxBuilderMaxTokens)
	config := llm.ModelConfig{
		Provider: provider.name, Model: name, BaseURL: strings.TrimRight(base, "/"), APIKey: key, APIStyle: provider.style,
		MaxOutputTokens: &tokens, MaxAttempts: 2, InitialBackoff: 500, AllowEmptyAPIKey: keyless,
	}
	if c.caBundle != "" {
		config.TLS = &llm.TLSFiles{CAFile: c.caBundle}
	}
	return config, nil
}

// provider reads the prefix of a model name. Without one, well-known names select their own provider.
func (c builderConfig) provider(model string) (builderProvider, string) {
	for _, provider := range builderProviders {
		if name, ok := strings.CutPrefix(model, provider.name+"/"); ok {
			return provider, name
		}
	}
	// A custom endpoint speaks the common chat protocol, whatever its models are called.
	if c.apiBase == "" && strings.HasPrefix(model, "claude-") {
		return builderProviders[1], model
	}
	if c.apiBase == "" && strings.HasPrefix(model, "gemini-") {
		return builderProviders[2], model
	}
	return builderProviders[0], model
}

// clampLimit prefers the request's number and keeps it in range.
func clampLimit(requested, fallback, limit int) int {
	if requested <= 0 {
		return fallback
	}
	return min(requested, limit)
}
