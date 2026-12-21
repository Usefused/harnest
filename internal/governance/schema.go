// Package governance parses, composes, applies, and evaluates pure-Go Harnest pack governance policies.
package governance

import (
	"harnest.dev/harnest/internal/agentir"
	"harnest.dev/harnest/internal/goruntime/contract"
)

// PackManifest represents a validated pack.yaml (harnest.dev/pack/v1) manifest.
type PackManifest struct {
	APIVersion  string          `yaml:"apiVersion" json:"apiVersion"`
	Name        string          `yaml:"name" json:"name"`
	Version     string          `yaml:"version" json:"version"`
	Title       string          `yaml:"title,omitempty" json:"title,omitempty"`
	Description string          `yaml:"description,omitempty" json:"description,omitempty"`
	Command     string          `yaml:"command,omitempty" json:"command,omitempty"`
	Skills      []string        `yaml:"skills,omitempty" json:"skills,omitempty"`
	Packages    []string        `yaml:"packages,omitempty" json:"packages,omitempty"`
	Resources   any             `yaml:"resources,omitempty" json:"resources,omitempty"`
	Governance  *GovernanceSpec `yaml:"governance,omitempty" json:"governance,omitempty"`
}

// GovernanceSpec declares non-relaxable declarative policies and custom unit hooks inside pack.yaml.
type GovernanceSpec struct {
	Enforcement   string                       `yaml:"enforcement,omitempty" json:"enforcement,omitempty"`
	Auth          *agentir.AuthRuntimeSpec     `yaml:"auth,omitempty" json:"auth,omitempty"`
	Tools         *agentir.ToolGovernanceSpec  `yaml:"tools,omitempty" json:"tools,omitempty"`
	Models        *agentir.ModelGovernanceSpec `yaml:"models,omitempty" json:"models,omitempty"`
	Output        *agentir.OutputPolicySpec    `yaml:"output,omitempty" json:"output,omitempty"`
	Data          *DataGovernanceSpec          `yaml:"data,omitempty" json:"data,omitempty"`
	Observability *ObservabilityGovernanceSpec `yaml:"observability,omitempty" json:"observability,omitempty"`
	Hooks         map[string][]PackHookSpec    `yaml:"hooks,omitempty" json:"hooks,omitempty"`
}

// DataGovernanceSpec declares protected session state prefixes and outbound network/filesystem bounds.
type DataGovernanceSpec struct {
	ProtectedStatePrefixes []string                 `yaml:"protectedStatePrefixes,omitempty" json:"protectedStatePrefixes,omitempty"`
	Permissions            *agentir.PermissionsSpec `yaml:"permissions,omitempty" json:"permissions,omitempty"`
}

// ObservabilityGovernanceSpec declares mandatory telemetry, TLS, and remote-bind guardrails.
type ObservabilityGovernanceSpec struct {
	RequireTelemetry          bool    `yaml:"requireTelemetry,omitempty" json:"requireTelemetry,omitempty"`
	EndpointEnv               *string `yaml:"endpointEnv,omitempty" json:"endpointEnv,omitempty"`
	RequireTLS                bool    `yaml:"requireTLS,omitempty" json:"requireTLS,omitempty"`
	DisallowRemoteWithoutAuth bool    `yaml:"disallowRemoteWithoutAuth,omitempty" json:"disallowRemoteWithoutAuth,omitempty"`
}

// PackHookSpec defines one custom Go, WASM, Python, or generic process lifecycle hook owned by a pack.
type PackHookSpec struct {
	ID             string   `yaml:"id" json:"id"`
	Kind           string   `yaml:"kind" json:"kind"`
	Path           string   `yaml:"path,omitempty" json:"path,omitempty"`
	Symbol         string   `yaml:"symbol,omitempty" json:"symbol,omitempty"`
	Command        []string `yaml:"command,omitempty" json:"command,omitempty"`
	Mode           string   `yaml:"mode,omitempty" json:"mode,omitempty"`
	Order          *int     `yaml:"order,omitempty" json:"order,omitempty"`
	TimeoutSeconds *int     `yaml:"timeoutSeconds,omitempty" json:"timeoutSeconds,omitempty"`
	Description    string   `yaml:"description,omitempty" json:"description,omitempty"`
}

// BoundPackHook associates a validated PackHookSpec with its owning pack directory, name, and phase.
type BoundPackHook struct {
	PackName string
	PackDir  string
	Phase    string
	Spec     PackHookSpec
}

// LoadedPack represents a validated pack loaded from disk along with its content digest.
type LoadedPack struct {
	Dir       string
	Digest    string
	Manifest  PackManifest
	HasPackPy bool
	HasPackGo bool
}

// ComposedPolicy holds the non-relaxable union/intersection of one or more ordered packs.
type ComposedPolicy struct {
	Packs         []agentir.GovernancePackRef
	Enforcement   string
	Auth          *agentir.AuthRuntimeSpec
	Tools         *agentir.ToolGovernanceSpec
	Models        *agentir.ModelGovernanceSpec
	Output        *agentir.OutputPolicySpec
	Data          *DataGovernanceSpec
	Observability *ObservabilityGovernanceSpec
	Hooks         []BoundPackHook
}

// Summary provides a compact read-only governance view suitable for /agent and Harnest Studio.
type Summary struct {
	Packs       []agentir.GovernancePackRef `json:"packs,omitempty"`
	Enforcement string                      `json:"enforcement,omitempty"`
	AuthMode    string                      `json:"authMode,omitempty"`
	Coverage    string                      `json:"coverage,omitempty"`
	ToolRules   int                         `json:"toolRules"`
	ModelRules  int                         `json:"modelRules"`
	HookCount   int                         `json:"hookCount"`
	HookKinds   []string                    `json:"hookKinds,omitempty"`
}

// DefaultPackHookOrder places pack hooks ahead of agent-level hooks by default.
const DefaultPackHookOrder = -1000

// validHookPhases enumerates every canonical lifecycle hook phase supported by the Fused Go runtime.
var validHookPhases = map[string]bool{
	contract.PhaseAuthenticate:        true,
	contract.PhaseBeforeInvoke:        true,
	contract.PhaseAfterInvoke:         true,
	contract.PhaseOnEvent:             true,
	contract.PhaseOnError:             true,
	contract.PhaseBeforeModel:         true,
	contract.PhaseAfterModel:          true,
	contract.PhaseOnModelError:        true,
	contract.PhaseBeforeTool:          true,
	contract.PhaseAfterTool:           true,
	contract.PhaseOnToolError:         true,
	contract.PhaseHTTPScope:           true,
	contract.PhaseBeforeCreateSession: true,
	contract.PhaseBeforeListSessions:  true,
	contract.PhaseSessionCreated:      true,
	contract.PhaseBeforeHTTP:          true,
	contract.PhaseAfterHTTP:           true,
	contract.PhaseOnHTTPError:         true,
	contract.PhaseHTTPAgentPrincipal:  true,
	contract.PhaseBeforeMCP:           true,
	contract.PhaseAfterMCP:            true,
	contract.PhaseOnMCPError:          true,
	contract.PhaseFeedbackConfigure:   true,
	contract.PhaseFeedbackBefore:      true,
	contract.PhaseFeedbackAfter:       true,
	contract.PhaseFeedbackOnError:     true,
	contract.PhaseOnlineEval:          true,
}

// IsValidHookPhase reports whether phase matches a canonical Fused runtime lifecycle hook phase.
func IsValidHookPhase(phase string) bool {
	return validHookPhases[phase]
}

// Summarize builds a read-only governance summary from a compiled IR document.
func Summarize(doc *agentir.Document, coverage string) *Summary {
	// Omit governance summary completely when neither packs nor governance rules are active.
	if doc == nil || doc.Runtime.Governance == nil {
		return nil
	}
	gov := doc.Runtime.Governance
	out := &Summary{
		Packs:       append([]agentir.GovernancePackRef(nil), gov.Packs...),
		Enforcement: firstNonEmpty(gov.Enforcement, "strict"),
		Coverage:    coverage,
	}
	if doc.Runtime.Auth != nil && doc.Runtime.Auth.Mode != "" {
		out.AuthMode = doc.Runtime.Auth.Mode
	}
	out.ToolRules = countToolRules(gov.Tools)
	out.ModelRules = countModelRules(gov.Models)
	out.HookCount, out.HookKinds = summarizeHooks(doc.Hooks, gov.Hooks)
	return out
}

// countToolRules returns the total number of allow, deny, deny-rule, and approval rules declared on tools.
func countToolRules(spec *agentir.ToolGovernanceSpec) int {
	if spec == nil {
		return 0
	}
	return len(spec.Allow) + len(spec.Deny) + len(spec.DenyRules) + len(spec.RequireApproval)
}

// countModelRules returns the count of provider/model allowlist entries plus one when tokenPolicy is set.
func countModelRules(spec *agentir.ModelGovernanceSpec) int {
	if spec == nil {
		return 0
	}
	n := len(spec.AllowedProviders) + len(spec.AllowedModels)
	if spec.TokenPolicy != nil {
		n++
	}
	return n
}

// summarizeHooks counts pack hook bindings and collects distinct backing runtime kinds.
func summarizeHooks(units map[string]agentir.HookUnitSpec, hooks map[string]agentir.HookList) (int, []string) {
	seen := make(map[string]bool)
	count := 0
	for _, list := range hooks {
		for _, ref := range list {
			count++
			if unit, ok := units[ref.Unit]; ok && unit.Runtime.Kind != "" {
				seen[unit.Runtime.Kind] = true
			}
		}
	}
	var kinds []string
	for k := range seen {
		kinds = append(kinds, k)
	}
	sortStrings(kinds)
	return count, kinds
}
