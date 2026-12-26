// Connects the small and decision models, which never share an address or a key with the agent's model.
package goruntime

import (
	"context"
	"os"
	"path/filepath"
	"strings"

	"harnest.dev/harnest/internal/agentir"
	"harnest.dev/harnest/internal/goruntime/contract"
	"harnest.dev/harnest/internal/goruntime/lifecycle"
	"harnest.dev/harnest/internal/goruntime/llm"
	"harnest.dev/harnest/internal/governance"
)

// roleModel resolves the connection of a model role, or explains why it cannot be used.
func (r *Runtime) roleModel(role string) (llm.ModelConfig, string) {
	id := r.Document.Runtime.ModelRoles.ID(role)
	spec, declared := r.Document.Models[id]
	if id == "" || !declared {
		return llm.ModelConfig{}, "no " + role + " model"
	}
	cfg := llm.ResolveModelConfig(spec)
	// An empty variable means the team has not connected this model. The agent's model is never a substitute.
	if cfg.Model == "" {
		return cfg, "no " + role + " model"
	}
	// A registered model provider owns its transport and does not need an HTTP endpoint.
	if problem := connectionProblem(role, spec, cfg); problem != "" && !r.hasApplicationModel(cfg) {
		return cfg, problem
	}
	if rules := r.Document.Runtime.Governance; rules != nil {
		// The compiler cannot see a name that comes from the environment.
		if err := governance.CheckModelAllowed(rules.Models, cfg.Provider, cfg.Model); err != nil {
			return cfg, err.Error()
		}
	}
	r.resolveModelFiles(&cfg)
	return cfg, ""
}

// hasApplicationModel checks whether this runtime has a private provider for a background model.
func (r *Runtime) hasApplicationModel(cfg llm.ModelConfig) bool {
	for _, b := range r.Document.Runtime.Bindings {
		// A different provider cannot supply this model's connection.
		if b.Kind == "modelProvider" && (strings.EqualFold(b.Name, cfg.Provider) || strings.EqualFold(b.Name, cfg.ProviderPackage)) {
			return true
		}
	}
	return false
}

// connectionProblem finds settings that would send a request to the wrong place or with the wrong key.
func connectionProblem(role string, spec agentir.ModelSpec, cfg llm.ModelConfig) string {
	custom := namedValue(spec.BaseURL, spec.BaseURLEnv) != ""
	// Azure falls back to the process-wide key, which belongs to the agent's model.
	if custom && cfg.APIKey == "" && strings.HasPrefix(strings.ToLower(spec.Provider), "azure") {
		return "the " + role + " model has no key of its own"
	}
	// A guessed address could send conversations out of a company network.
	if !custom && !hasOwnAddress(spec) {
		return missingAddress(role, spec)
	}
	return ""
}

// hasOwnAddress reports whether a provider's name says where its requests go.
func hasOwnAddress(spec agentir.ModelSpec) bool {
	// Dedicated decision services run anywhere.
	if spec.APIStyle == agentir.APIStyleJEV {
		return false
	}
	switch strings.ToLower(strings.TrimSpace(spec.Provider)) {
	case "openai", "anthropic", "gemini", "bedrock", "vertex", "vertex_ai", "ollama":
		return true
	case "azure", "azure_openai":
		// The agent's Azure models use the same variable.
		return strings.TrimSpace(os.Getenv("AZURE_OPENAI_ENDPOINT")) != ""
	default:
		return false
	}
}

// missingAddress names the variable to set, or the role when the project declared none.
func missingAddress(role string, spec agentir.ModelSpec) string {
	if name := strings.TrimSpace(derefStr(spec.BaseURLEnv)); name != "" {
		return name + " is not set"
	}
	return "the " + role + " model has no base URL"
}

// namedValue returns a setting from its environment variable or, without one, its literal value.
func namedValue(literal, env *string) string {
	if env != nil {
		if value := strings.TrimSpace(os.Getenv(*env)); value != "" {
			return value
		}
	}
	return strings.TrimSpace(derefStr(literal))
}

// roleProblem explains why a role's model cannot be used, or returns an empty string when it can.
func (r *Runtime) roleProblem(role string) string {
	// A decision provider supplied by the host application needs no model.
	if role == agentir.RoleDecision && r.DecisionProvider != nil {
		return ""
	}
	_, problem := r.roleModel(role)
	return problem
}

// smallModel connects the small model for background work.
func (r *Runtime) smallModel(opts BuildOptions) (*lifecycle.Model, string) {
	cfg, problem := r.roleModel(agentir.RoleSmall)
	if problem != "" {
		return nil, problem
	}
	r.attachRoleLifecycle(agentir.RoleSmall, &cfg, opts)
	return &lifecycle.Model{Client: r.modelClient(opts), Config: cfg}, ""
}

// attachRoleLifecycle uses only hooks registered for this very model. A catch-all hook could add the agent's credentials.
func (r *Runtime) attachRoleLifecycle(role string, cfg *llm.ModelConfig, opts BuildOptions) {
	if hooks, ok := opts.ModelLifecycles[r.Document.Runtime.ModelRoles.ID(role)]; ok && hooks != nil {
		cfg.Lifecycle = hooks
	}
}

// modelClient returns the client that agents use as well.
func (r *Runtime) modelClient(opts BuildOptions) llm.Client {
	client := opts.LLMClient
	// Every fallback retains the runtime's outbound URL policy.
	if client == nil {
		client = llm.NewHTTPClient(wrapHTTPClientWithURLPolicy(opts.HTTPClient, r.outboundURLChecker()))
	}
	if len(opts.ModelProviders) > 0 {
		return applicationModels{providers: opts.ModelProviders, fallback: client}
	}
	return client
}

// applicationModels selects per-runtime providers before the standard model client.
type applicationModels struct {
	providers map[string]llm.Client
	fallback  llm.Client
}

// Stream gives explicitly named provider packages precedence over provider names.
func (c applicationModels) Stream(ctx context.Context, req llm.StreamRequest, emit contract.EmitFunc) (llm.StreamResult, error) {
	for _, name := range []string{req.Model.ProviderPackage, req.Model.Provider} {
		// Only a provider belonging to this application may see the request.
		if client := c.providers[strings.ToLower(strings.TrimSpace(name))]; client != nil {
			return client.Stream(ctx, req, emit)
		}
	}
	return c.fallback.Stream(ctx, req, emit)
}

// resolveModelFiles finds certificate files in the build or the project, or relative to the working directory.
func (r *Runtime) resolveModelFiles(cfg *llm.ModelConfig) {
	if cfg.TLS == nil {
		return
	}
	resolve := func(path string) string {
		if path == "" || filepath.IsAbs(path) {
			return path
		}
		// The build is a copy that has no certificates when the project is served from its own folder.
		for _, dir := range []string{r.BaseDir, r.stateDir} {
			candidate := filepath.Join(dir, path)
			if _, err := os.Stat(candidate); dir != "" && err == nil {
				return candidate
			}
		}
		return path
	}
	cfg.TLS = &llm.TLSFiles{CAFile: resolve(cfg.TLS.CAFile), CertFile: resolve(cfg.TLS.CertFile), KeyFile: resolve(cfg.TLS.KeyFile)}
}
