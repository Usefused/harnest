// Package agentir defines external loop and pack governance IR types shared across compilation and runtime.
package agentir

// ExternalLoopTransportSpec configures how Harnest communicates with an external loop over stdio.
type ExternalLoopTransportSpec struct {
	Kind    string            `json:"kind" yaml:"kind"`
	Command []string          `json:"command,omitempty" yaml:"command,omitempty"`
	Env     map[string]string `json:"env,omitempty" yaml:"env,omitempty"`
	Cwd     *string           `json:"cwd,omitempty" yaml:"cwd,omitempty"`
}

// ExternalLoopSpec declares an external framework agent (ADK, LangGraph, or custom) wrapped via LoopProtocol stdio.
type ExternalLoopSpec struct {
	Name               string                    `json:"name" yaml:"name"`
	Framework          string                    `json:"framework" yaml:"framework"`
	Description        *string                   `json:"description,omitempty" yaml:"description,omitempty"`
	Transport          ExternalLoopTransportSpec `json:"transport" yaml:"transport"`
	ExposeHarnessTools bool                      `json:"exposeHarnessTools,omitempty" yaml:"exposeHarnessTools,omitempty"`
	InputSchema        map[string]any            `json:"inputSchema,omitempty" yaml:"inputSchema,omitempty"`
	OutputSchema       map[string]any            `json:"outputSchema,omitempty" yaml:"outputSchema,omitempty"`
}

// GovernancePackRef identifies one pack contributing composed governance rules to an IR document.
type GovernancePackRef struct {
	Name    string `json:"name" yaml:"name"`
	Version string `json:"version" yaml:"version"`
	Digest  string `json:"digest,omitempty" yaml:"digest,omitempty"`
}

// GovernanceApprovalRule requires human approval before invoking any matching tool name or glob.
type GovernanceApprovalRule struct {
	Tools   []string `json:"tools" yaml:"tools"`
	Message string   `json:"message,omitempty" yaml:"message,omitempty"`
	OnDeny  string   `json:"onDeny,omitempty" yaml:"onDeny,omitempty"`
}

// ToolGovernanceSpec declares non-relaxable tool allowlists, denylists, and approval gates.
type ToolGovernanceSpec struct {
	Allow           []string                 `json:"allow,omitempty" yaml:"allow,omitempty"`
	Deny            []string                 `json:"deny,omitempty" yaml:"deny,omitempty"`
	RequireApproval []GovernanceApprovalRule `json:"requireApproval,omitempty" yaml:"requireApproval,omitempty"`
}

// ModelGovernanceSpec declares non-relaxable provider/model allowlists and token budget ceilings.
type ModelGovernanceSpec struct {
	AllowedProviders []string         `json:"allowedProviders,omitempty" yaml:"allowedProviders,omitempty"`
	AllowedModels    []string         `json:"allowedModels,omitempty" yaml:"allowedModels,omitempty"`
	TokenPolicy      *TokenPolicySpec `json:"tokenPolicy,omitempty" yaml:"tokenPolicy,omitempty"`
}

// GovernanceRuntimeSpec captures the compiled, non-relaxable pack governance policy applied at runtime.
type GovernanceRuntimeSpec struct {
	Packs        []GovernancePackRef  `json:"packs,omitempty" yaml:"packs,omitempty"`
	Enforcement  string               `json:"enforcement,omitempty" yaml:"enforcement,omitempty"`
	Tools        *ToolGovernanceSpec  `json:"tools,omitempty" yaml:"tools,omitempty"`
	Models       *ModelGovernanceSpec `json:"models,omitempty" yaml:"models,omitempty"`
	OutputPolicy *OutputPolicySpec    `json:"outputPolicy,omitempty" yaml:"outputPolicy,omitempty"`
	Hooks        map[string]HookList  `json:"hooks,omitempty" yaml:"hooks,omitempty"`
}
