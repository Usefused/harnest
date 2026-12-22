// Package agentir defines compiled pack governance IR types shared across compilation and runtime.
package agentir

import (
	"encoding/json"
	"fmt"
	"strings"

	"gopkg.in/yaml.v3"
)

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

// GovernanceDenyRule blocks matching tools with an optional custom denial message and onDeny behavior.
type GovernanceDenyRule struct {
	Tools   []string `json:"tools" yaml:"tools"`
	Message string   `json:"message,omitempty" yaml:"message,omitempty"`
	OnDeny  string   `json:"onDeny,omitempty" yaml:"onDeny,omitempty"`
}

// ToolGovernanceSpec declares non-relaxable tool allowlists, denylists, and approval gates.
type ToolGovernanceSpec struct {
	Allow           []string                 `json:"allow,omitempty" yaml:"allow,omitempty"`
	AllowGroups     [][]string               `json:"allowGroups,omitempty" yaml:"allowGroups,omitempty"`
	Deny            []string                 `json:"deny,omitempty" yaml:"deny,omitempty"`
	DenyRules       []GovernanceDenyRule     `json:"denyRules,omitempty" yaml:"denyRules,omitempty"`
	RequireApproval []GovernanceApprovalRule `json:"requireApproval,omitempty" yaml:"requireApproval,omitempty"`
}

// UnmarshalYAML decodes tools.deny entries accepting either plain string globs or object deny rules.
func (s *ToolGovernanceSpec) UnmarshalYAML(value *yaml.Node) error {
	var raw struct {
		Allow           []string                 `yaml:"allow"`
		AllowGroups     [][]string               `yaml:"allowGroups"`
		Deny            []yaml.Node              `yaml:"deny"`
		DenyRules       []GovernanceDenyRule     `yaml:"denyRules"`
		RequireApproval []GovernanceApprovalRule `yaml:"requireApproval"`
	}
	// Reject non-mapping tool governance sections early with yaml.v3 diagnostics.
	if err := value.Decode(&raw); err != nil {
		return err
	}
	denyGlobs, denyRules, err := decodeYAMLDenyEntries(raw.Deny)
	if err != nil {
		return err
	}
	s.Allow = raw.Allow
	s.AllowGroups = raw.AllowGroups
	s.Deny = denyGlobs
	s.DenyRules = append(denyRules, raw.DenyRules...)
	s.RequireApproval = raw.RequireApproval
	return nil
}

// decodeYAMLDenyEntries splits mixed string-glob and rule-object YAML deny entries into Deny and DenyRules slices.
func decodeYAMLDenyEntries(nodes []yaml.Node) ([]string, []GovernanceDenyRule, error) {
	var globs []string
	var rules []GovernanceDenyRule
	for i := range nodes {
		n := &nodes[i]
		// Route scalar entries straight to legacy string glob matching.
		if n.Kind == yaml.ScalarNode {
			globs = append(globs, n.Value)
			continue
		}
		// Reject unexpected non-mapping deny entries.
		if n.Kind != yaml.MappingNode {
			return nil, nil, fmt.Errorf("tools.deny[%d]: expected string glob or deny rule object", i)
		}
		var obj rawDenyRuleObject
		if err := n.Decode(&obj); err != nil {
			return nil, nil, fmt.Errorf("tools.deny[%d]: %w", i, err)
		}
		rules = append(rules, obj.toRule())
	}
	return globs, rules, nil
}

// UnmarshalJSON decodes tools.deny entries accepting either plain string globs or object deny rules.
func (s *ToolGovernanceSpec) UnmarshalJSON(data []byte) error {
	var raw struct {
		Allow           []string                 `json:"allow"`
		AllowGroups     [][]string               `json:"allowGroups"`
		Deny            []json.RawMessage        `json:"deny"`
		DenyRules       []GovernanceDenyRule     `json:"denyRules"`
		RequireApproval []GovernanceApprovalRule `json:"requireApproval"`
	}
	// Fail cleanly when incoming IR JSON has malformed field types.
	if err := json.Unmarshal(data, &raw); err != nil {
		return err
	}
	denyGlobs, denyRules, err := decodeJSONDenyEntries(raw.Deny)
	if err != nil {
		return err
	}
	s.Allow = raw.Allow
	s.AllowGroups = raw.AllowGroups
	s.Deny = denyGlobs
	s.DenyRules = append(denyRules, raw.DenyRules...)
	s.RequireApproval = raw.RequireApproval
	return nil
}

// decodeJSONDenyEntries splits mixed JSON string-glob and object deny entries into Deny and DenyRules slices.
func decodeJSONDenyEntries(items []json.RawMessage) ([]string, []GovernanceDenyRule, error) {
	var globs []string
	var rules []GovernanceDenyRule
	for i, item := range items {
		trimmed := strings.TrimSpace(string(item))
		// Treat JSON strings as plain glob patterns for backward compatibility.
		if strings.HasPrefix(trimmed, "\"") {
			var pat string
			if err := json.Unmarshal(item, &pat); err != nil {
				return nil, nil, fmt.Errorf("tools.deny[%d]: %w", i, err)
			}
			globs = append(globs, pat)
			continue
		}
		var obj rawDenyRuleObject
		if err := json.Unmarshal(item, &obj); err != nil {
			return nil, nil, fmt.Errorf("tools.deny[%d]: expected string glob or deny rule object: %w", i, err)
		}
		rules = append(rules, obj.toRule())
	}
	return globs, rules, nil
}

// rawDenyRuleObject accepts either `tools: [...]` or shorthand `tool: "..."` inside a deny rule object.
type rawDenyRuleObject struct {
	Tool    string   `json:"tool" yaml:"tool"`
	Tools   []string `json:"tools" yaml:"tools"`
	Message string   `json:"message" yaml:"message"`
	OnDeny  string   `json:"onDeny" yaml:"onDeny"`
}

// toRule normalizes shorthand singular `tool` into the canonical `Tools` slice.
func (r rawDenyRuleObject) toRule() GovernanceDenyRule {
	tools := append([]string(nil), r.Tools...)
	// Support singular `tool:` shorthand alongside `tools: [...]` lists.
	if trimmed := strings.TrimSpace(r.Tool); trimmed != "" {
		tools = append(tools, trimmed)
	}
	return GovernanceDenyRule{
		Tools:   tools,
		Message: r.Message,
		OnDeny:  r.OnDeny,
	}
}

// ModelGovernanceSpec declares non-relaxable provider/model allowlists and token budget ceilings.
type ModelGovernanceSpec struct {
	ProviderGroups   [][]string       `json:"providerGroups,omitempty" yaml:"providerGroups,omitempty"`
	ModelGroups      [][]string       `json:"modelGroups,omitempty" yaml:"modelGroups,omitempty"`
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
