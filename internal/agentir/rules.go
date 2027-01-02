// Defines the rules that an agent's config.yaml sets under spec.rules: which tools and models may be used.
package agentir

import (
	"fmt"
	"slices"

	"gopkg.in/yaml.v3"
)

// RulesSpec limits what the agent may use. Rules only restrict, so adding one never allows more.
type RulesSpec struct {
	Tools  *ToolRulesSpec  `json:"tools,omitempty" yaml:"tools,omitempty"`
	Models *ModelRulesSpec `json:"models,omitempty" yaml:"models,omitempty"`
}

// ToolRulesSpec lists allowed tools, blocked tools and tools that wait for a person. Names may use * and ?.
type ToolRulesSpec struct {
	Allow           []string   `json:"allow,omitempty" yaml:"allow,omitempty"`
	Deny            []ToolRule `json:"deny,omitempty" yaml:"deny,omitempty"`
	RequireApproval []ToolRule `json:"requireApproval,omitempty" yaml:"requireApproval,omitempty"`
}

// ToolRule selects tools, and says what the person or the model is told about them.
type ToolRule struct {
	Tools   []string `json:"tools" yaml:"tools"`
	Message string   `json:"message,omitempty" yaml:"message,omitempty"`
	OnDeny  string   `json:"onDeny,omitempty" yaml:"onDeny,omitempty"`
}

// ModelRulesSpec lists allowed providers and models, and limits the tokens of one run.
type ModelRulesSpec struct {
	AllowedProviders []string         `json:"allowedProviders,omitempty" yaml:"allowedProviders,omitempty"`
	AllowedModels    []string         `json:"allowedModels,omitempty" yaml:"allowedModels,omitempty"`
	TokenBudget      *TokenBudgetSpec `json:"tokenBudget,omitempty" yaml:"tokenBudget,omitempty"`
}

// TokenBudgetSpec stops a run whose model calls together use more tokens than this.
type TokenBudgetSpec struct {
	MaxInputTokens  *int `json:"maxInputTokens,omitempty" yaml:"maxInputTokens,omitempty"`
	MaxOutputTokens *int `json:"maxOutputTokens,omitempty" yaml:"maxOutputTokens,omitempty"`
	MaxTotalTokens  *int `json:"maxTotalTokens,omitempty" yaml:"maxTotalTokens,omitempty"`
}

// UnmarshalYAML accepts a tool name on its own, as well as a rule with a message.
func (r *ToolRule) UnmarshalYAML(node *yaml.Node) error {
	if node.Kind == yaml.ScalarNode {
		*r = ToolRule{Tools: []string{node.Value}}
		return nil
	}
	if node.Kind != yaml.MappingNode {
		return fmt.Errorf("line %d: a tool rule must be a tool name or have a tools list", node.Line)
	}
	// Decoding a node ignores unknown keys, and a misspelled rule must not be skipped silently.
	for i := 0; i < len(node.Content); i += 2 {
		if key := node.Content[i]; !slices.Contains([]string{"tools", "message", "onDeny"}, key.Value) {
			return fmt.Errorf("line %d: field %s not found in a tool rule", key.Line, key.Value)
		}
	}
	type plain ToolRule
	return node.Decode((*plain)(r))
}
