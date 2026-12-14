// Agent evaluation settings and package validation before any Python code runs.
package engine

import (
	"fmt"
	"regexp"
	"slices"

	"gopkg.in/yaml.v3"
)

// BuiltinEvaluationRunner is the default suite engine when runners are omitted.
const BuiltinEvaluationRunner = "adk"

var judgeNamePattern = regexp.MustCompile(`^[A-Za-z0-9][A-Za-z0-9_.-]{0,63}$`)

// AgentEvaluation keeps scoring, suite execution and delivery independent.
type AgentEvaluation struct {
	Judges    map[string]EvaluationJudge `yaml:"judges,omitempty" json:"judges,omitempty"`
	Runners   []EvaluationRunner         `yaml:"runners,omitempty" json:"runners,omitempty"`
	Exporters []EvaluationExporter       `yaml:"exporters,omitempty" json:"exporters,omitempty"`
}

type EvaluationJudge struct {
	Default         string                       `yaml:"default" json:"default"`
	Implementations map[string]EvaluationFactory `yaml:"implementations" json:"implementations"`
}

type EvaluationFactory struct {
	Entrypoint string         `yaml:"entrypoint" json:"entrypoint"`
	Options    map[string]any `yaml:"options,omitempty" json:"options,omitempty"`
}

type EvaluationRunner struct {
	Name       string         `yaml:"name" json:"name"`
	Entrypoint string         `yaml:"entrypoint,omitempty" json:"entrypoint,omitempty"`
	Options    map[string]any `yaml:"options,omitempty" json:"options,omitempty"`
}

type EvaluationExporter struct {
	Name              string   `yaml:"name" json:"name"`
	Sources           []string `yaml:"sources" json:"sources"`
	EvaluationFactory `yaml:",inline"`
}

// EffectiveRunners keeps implicit suite selection separate from explicit empty lists.
func (e *AgentEvaluation) EffectiveRunners() []EvaluationRunner {
	if e == nil || e.Runners == nil {
		return []EvaluationRunner{{Name: BuiltinEvaluationRunner}}
	}
	return e.Runners
}

// UsesBuiltinRunner includes legacy projects and judge-only configurations.
func (e *AgentEvaluation) UsesBuiltinRunner() bool {
	for _, runner := range e.EffectiveRunners() {
		if runner.Name == BuiltinEvaluationRunner {
			return true
		}
	}
	return false
}

// UsesADK is the earlier name of UsesBuiltinRunner.
//
// Deprecated: use UsesBuiltinRunner.
func (e *AgentEvaluation) UsesADK() bool {
	return e.UsesBuiltinRunner()
}

// validate rejects ambiguous registrations before resolving the evaluation environment.
func (e *AgentEvaluation) validate() error {
	if e == nil {
		return nil
	}
	for name, judge := range e.Judges {
		if err := judge.validate(name); err != nil {
			return err
		}
	}
	if err := e.validateRunners(); err != nil {
		return err
	}
	seen := make(map[string]bool)
	for _, exporter := range e.Exporters {
		if seen[exporter.Name] || !agentNamePattern.MatchString(exporter.Name) {
			return fmt.Errorf("invalid or duplicate evaluation exporter name %q", exporter.Name)
		}
		seen[exporter.Name] = true
		if err := exporter.validate(); err != nil {
			return err
		}
	}
	return nil
}

// validate checks every implementation even when it is not the default.
func (j EvaluationJudge) validate(name string) error {
	if !judgeNamePattern.MatchString(name) {
		return fmt.Errorf("invalid evaluation judge name %q", name)
	}
	if _, ok := j.Implementations[j.Default]; !ok {
		return fmt.Errorf("evaluation judge %q requires a declared default implementation", name)
	}
	for key, impl := range j.Implementations {
		if !agentNamePattern.MatchString(key) || !entrypointPattern.MatchString(impl.Entrypoint) {
			return fmt.Errorf("invalid implementation %q for evaluation judge %q", key, name)
		}
	}
	return nil
}

// validate requires explicit delivery scopes so installation cannot enable exports.
func (e EvaluationExporter) validate() error {
	if !entrypointPattern.MatchString(e.Entrypoint) {
		return fmt.Errorf("evaluation exporter %q requires a module:function entrypoint", e.Name)
	}
	if len(e.Sources) == 0 {
		return fmt.Errorf("evaluation exporter %q requires sources", e.Name)
	}
	for i, source := range e.Sources {
		if (source != "online" && source != "offline") || slices.Contains(e.Sources[:i], source) {
			return fmt.Errorf("invalid or duplicate source for evaluation exporter %q", e.Name)
		}
	}
	return nil
}

// validateRunners enforces unique names without rewriting the authored run order.
func (e *AgentEvaluation) validateRunners() error {
	if e.Runners != nil && len(e.Runners) == 0 {
		return fmt.Errorf("spec.evaluation.runners must not be empty")
	}
	seen := map[string]bool{}
	for _, runner := range e.Runners {
		if !agentNamePattern.MatchString(runner.Name) || seen[runner.Name] {
			return fmt.Errorf("invalid or duplicate evaluation runner name %q", runner.Name)
		}
		seen[runner.Name] = true
		if err := runner.validate(); err != nil {
			return err
		}
	}
	return nil
}

// validate keeps the built-in runner's existing eval-set configuration authoritative.
func (r EvaluationRunner) validate() error {
	if r.Name == BuiltinEvaluationRunner {
		if r.Entrypoint != "" || r.Options != nil {
			return fmt.Errorf("the %s evaluation runner accepts only name", BuiltinEvaluationRunner)
		}
	} else if !entrypointPattern.MatchString(r.Entrypoint) {
		return fmt.Errorf("evaluation runner %q requires a module:function entrypoint", r.Name)
	}
	return nil
}

// checkEvaluationYAML rejects explicit nulls and scalar coercion before decoding
// into Go structs would turn them into absent fields or valid-looking names.
func checkEvaluationYAML(node yaml.Node) error {
	if node.Kind == 0 {
		return nil
	}
	var fields any
	if err := node.Decode(&fields); err != nil {
		return err
	}
	return checkEvaluationFields(fields)
}

// checkEvaluationFields leaves option values to their owning package.
func checkEvaluationFields(fields any) error {
	switch value := fields.(type) {
	case map[string]any:
		for key, child := range value {
			if err := checkEvaluationField(value, key, child); err != nil {
				return err
			}
		}
	case []any:
		for _, child := range value {
			if err := checkEvaluationFields(child); err != nil {
				return err
			}
		}
	case string:
		if value == "" {
			return fmt.Errorf("empty evaluation setting")
		}
	default:
		return fmt.Errorf("expected evaluation names, mappings or lists")
	}
	return nil
}

// checkEvaluationField recognizes options only on factories, since a judge
// or implementation can also be named "options".
func checkEvaluationField(parent map[string]any, key string, child any) error {
	if _, factory := parent["entrypoint"].(string); factory && key == "options" {
		if _, ok := child.(map[string]any); !ok {
			return fmt.Errorf("evaluation options must be a mapping")
		}
		return nil
	}
	return checkEvaluationFields(child)
}
