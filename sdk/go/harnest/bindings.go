// Registers portable application services as private Go units.
package harnest

import (
	"encoding/json"
	"fmt"
	"strings"
)

// IRBindingSpec identifies one application service by its interface and name.
type IRBindingSpec struct {
	Kind string `json:"kind"`
	Name string `json:"name"`
}

// ProviderRequest carries the operation and arguments shared by all SDKs.
type ProviderRequest struct {
	Name      string         `json:"name"`
	Operation string         `json:"operation"`
	Input     map[string]any `json:"input"`
}

// RegisterProvider attaches an application service to the default registry.
func RegisterProvider(kind, name string, run func(*Ctx, ProviderRequest) (any, error)) {
	DefaultRegistry().RegisterProvider(kind, name, run)
}

// RegisterProvider keeps callbacks local to this application and emits only their unit references.
func (r *Registry) RegisterProvider(kind, name string, run func(*Ctx, ProviderRequest) (any, error)) {
	r.mu.Lock()
	defer r.mu.Unlock()
	r.registerProviderLocked(kind, name, run)
}

// registerProviderLocked installs a callback while the caller holds the registry lock.
func (r *Registry) registerProviderLocked(kind, name string, run func(*Ctx, ProviderRequest) (any, error)) {
	key := fmt.Sprintf("provider_%s_%x", kind, name)
	// The registry reports errors before emitting a partial application manifest.
	if strings.TrimSpace(name) == "" || run == nil || r.hookUnits[key] != nil {
		r.lifecycle.problems = append(r.lifecycle.problems, fmt.Errorf("invalid or duplicate provider %s %q", kind, name))
		return
	}
	// Keep allocation lazy on applications that only use native interfaces.
	if r.hookUnits == nil {
		r.hookUnits = map[string]*HookUnitDef{}
	}
	// Allocate the registration tables only on first use.
	if r.lifecycle.bindings == nil {
		r.lifecycle.bindings = map[string]IRBindingSpec{}
	}
	// The same unit must also be discoverable by the Go app worker.
	if r.lifecycle.units == nil {
		r.lifecycle.units = map[string]*HookUnitDef{}
	}
	h := NewHook(run).Description("Implements " + kind)
	h.name = key
	r.hookUnits[key] = h
	r.lifecycle.units[key] = h
	r.lifecycle.bindings[key] = IRBindingSpec{Kind: kind, Name: name}
}

// bindTokenCallbacks lowers the Go function fields to the same private units as other languages.
func (r *Registry) bindTokenCallbacks(name string, p *TokenPolicy) {
	// Static policies require no units.
	if p == nil || (p.ToolSelector == nil && p.CountTokens == nil && p.Observer == nil && p.RequestTransform == nil) {
		return
	}
	r.mu.Lock()
	defer r.mu.Unlock()
	// A shared agent can be reached through multiple graph nodes and manifest builds.
	if r.lifecycle.tokenBindings[name] == p {
		return
	}
	// Avoid allocating a lookup for registries without any policies.
	if r.lifecycle.tokenBindings == nil {
		r.lifecycle.tokenBindings = map[string]*TokenPolicy{}
	}
	r.lifecycle.tokenBindings[name] = p
	for kind, enabled := range map[string]bool{
		"tokenCounter": p.CountTokens != nil, "tokenObserver": p.Observer != nil,
		"requestTransform": p.RequestTransform != nil, "toolSelector": p.ToolSelector != nil,
	} {
		// Leave unused callbacks on the runtime's native path.
		if enabled {
			r.registerProviderLocked(kind, name, p.invokeCallback)
		}
	}
}

// invokeCallback reconstructs typed Go arguments at the same protocol boundary as other workers.
func (p *TokenPolicy) invokeCallback(ctx *Ctx, req ProviderRequest) (any, error) {
	data, err := json.Marshal(req.Input)
	// Reject a non-JSON payload before applying policy.
	if err != nil {
		return nil, err
	}
	var args struct {
		TokenReport
		Messages []ModelMessage
		Tools    []ModelToolSchema
	}
	// Reject malformed arguments before invoking user code.
	if err = json.Unmarshal(data, &args); err != nil {
		return nil, err
	}
	// Only the operation associated with a registered field can be dispatched.
	switch req.Operation {
	case "token.count":
		return p.CountTokens(ctx.Context, args.Messages, args.Tools)
	case "token.observe":
		p.Observer(ctx.Context, args.TokenReport)
		return nil, nil
	case "token.select":
		return p.ToolSelector(ctx.Context, args.Messages, args.Tools)
	case "token.transform":
		messages, tools, err := p.RequestTransform(ctx.Context, args.Messages, args.Tools)
		return map[string]any{"messages": messages, "tools": tools}, err
	default:
		return nil, fmt.Errorf("unknown token operation %q", req.Operation)
	}
}

// AppConfig adds resources that do not need a live unit or a dedicated builder.
type AppConfig struct {
	DataModels   map[string]map[string]any
	RemoteAgents map[string]map[string]any
	Runtime      *AppRuntimeOptions
}

// DecisionTemplate declares a reusable question with turn-specific input supplied by the caller.
type DecisionTemplate struct {
	Kind      string   `json:"kind"`
	Prompt    string   `json:"prompt"`
	Choices   []string `json:"choices,omitempty"`
	MinScore  *float64 `json:"min_score,omitempty"`
	MaxScore  *float64 `json:"max_score,omitempty"`
	Threshold *float64 `json:"threshold,omitempty"`
}

// AppRuntimeOptions carries portable runtime settings alongside registered server and lifecycle callbacks.
type AppRuntimeOptions struct {
	Decisions          map[string]DecisionTemplate `json:"decisions,omitempty"`
	ProtectedStateKeys []string                    `json:"protectedStateKeys,omitempty"`
	OutputPolicy       *IROutputPolicySpec         `json:"outputPolicy,omitempty"`
	FeedbackConfig     *AppFeedbackConfig          `json:"feedbackConfig,omitempty"`
	Storage            map[string]any              `json:"storage,omitempty"`
	Telemetry          map[string]any              `json:"telemetry,omitempty"`
	Permissions        map[string]any              `json:"permissions,omitempty"`
	Secrets            []map[string]any            `json:"secrets,omitempty"`
	Auth               map[string]any              `json:"auth,omitempty"`
	AgentCard          map[string]any              `json:"agentCard,omitempty"`
}

// AppFeedbackConfig describes the feedback policy shared with external workers.
type AppFeedbackConfig struct {
	Enabled       bool           `json:"enabled"`
	TTLSeconds    float64        `json:"ttlSeconds,omitempty"`
	Playground    *bool          `json:"playground,omitempty"`
	Store         string         `json:"store,omitempty"`
	RetentionDays int            `json:"retentionDays,omitempty"`
	Prompt        string         `json:"prompt,omitempty"`
	Form          map[string]any `json:"form,omitempty"`
}

// ConfigureApp supplies portable defaults on the global registry.
func ConfigureApp(cfg AppConfig) { DefaultRegistry().ConfigureApp(cfg) }

// ConfigureApp records an application configuration without replacing registered services.
func (r *Registry) ConfigureApp(cfg AppConfig) {
	r.mu.Lock()
	defer r.mu.Unlock()
	// Conflicting owners should fail compilation rather than depend on package initialization order.
	if r.appConfig != nil {
		r.lifecycle.problems = append(r.lifecycle.problems, fmt.Errorf("duplicate application configuration"))
		return
	}
	r.appConfig = &cfg
}
