// File features.go owns optional runtime features built from replaceable steps, and the model roles they use.
package agentir

import (
	"fmt"
	"slices"
	"sort"
	"strings"
)

// Model roles name the connections used for background work. A role never falls back to the agent's own model.
const (
	ModelRoleSmall    = "small"
	ModelRoleDecision = "decision"
)

// FeatureSkillsImprovement turns repeated workflows into skill proposals.
const FeatureSkillsImprovement = "skills_improvement"

// Steps of the skills_improvement feature, in the order they run.
const (
	StepCapture    = "capture"
	StepDecide     = "decide"
	StepDraft      = "draft"
	StepOnProposal = "on_proposal"
)

// Built-in functions Harnest supplies for the skills_improvement steps.
const (
	BuiltinCaptureWorkflow  = "capture_workflow"
	BuiltinDecideSkill      = "decide_skill"
	BuiltinSameToolSequence = "same_tool_sequence"
	BuiltinDraftSkill       = "draft_skill"
	BuiltinSaveProposal     = "save_proposal"
)

// Values of the skills_improvement approval setting.
const (
	// ApprovalPerson publishes a skill once a person approves it.
	ApprovalPerson = "person"
	// ApprovalEvaluated also requires a passing evaluation before a person can approve.
	ApprovalEvaluated = "evaluated"
	// ApprovalAutomatic publishes a skill as soon as its evaluation passes.
	ApprovalAutomatic = "automatic"
)

// DefaultSkillRuns is how many similar runs a workflow needs before it can become a skill.
const DefaultSkillRuns = 5

// FeatureSpec configures one optional feature. A feature that is missing from the document is off.
type FeatureSpec struct {
	Settings map[string]any      `json:"settings,omitempty" yaml:"settings,omitempty"`
	Steps    map[string]StepSpec `json:"steps,omitempty" yaml:"steps,omitempty"`
}

// StepSpec names the one function that does a step: a Harnest built-in or a private hook unit, never both.
type StepSpec struct {
	Builtin string         `json:"builtin,omitempty" yaml:"builtin,omitempty"`
	With    map[string]any `json:"with,omitempty" yaml:"with,omitempty"`
	Unit    string         `json:"unit,omitempty" yaml:"unit,omitempty"`
}

// UnsetModelName is the model name an SDK writes when a background model has only an environment variable.
func UnsetModelName(env string) string {
	return "$" + env
}

// IsSet reports whether a background model has a real model name, so an unset variable leaves its features idle.
func (m ModelSpec) IsSet(getenv func(string) string) bool {
	if m.ModelEnv != nil && strings.TrimSpace(getenv(*m.ModelEnv)) != "" {
		return true
	}
	return m.Model != "" && !strings.HasPrefix(m.Model, "$")
}

// stepContract lists the built-ins allowed for a step. The first one is the default.
type stepContract struct {
	builtins []string
}

// featureContract lists what a feature accepts, so a misspelled name fails the compile instead of being ignored.
type featureContract struct {
	steps    map[string]stepContract
	settings map[string]func(any) error
}

// featureContracts owns the list of features. Every SDK compiles to these names.
var featureContracts = map[string]featureContract{
	FeatureSkillsImprovement: {
		steps: map[string]stepContract{
			StepCapture:    {builtins: []string{BuiltinCaptureWorkflow}},
			StepDecide:     {builtins: []string{BuiltinDecideSkill, BuiltinSameToolSequence}},
			StepDraft:      {builtins: []string{BuiltinDraftSkill}},
			StepOnProposal: {builtins: []string{BuiltinSaveProposal}},
		},
		settings: map[string]func(any) error{"approval": validateApprovalSetting},
	},
}

// builtinOptions lists the options of each built-in that has any.
var builtinOptions = map[string]map[string]func(any) error{
	BuiltinDecideSkill:      {"runs": validateRunsOption},
	BuiltinSameToolSequence: {"runs": validateRunsOption},
}

// ResolveStep returns the function configured for a step, or the feature's default built-in.
func (f FeatureSpec) ResolveStep(feature, step string) StepSpec {
	// An authored choice always wins.
	if spec, ok := f.Steps[step]; ok {
		return spec
	}
	contract := featureContracts[feature].steps[step]
	// Unknown steps have no default; validation rejects them earlier.
	if len(contract.builtins) == 0 {
		return StepSpec{}
	}
	return StepSpec{Builtin: contract.builtins[0]}
}

// RunsOption reads the runs option of a decide built-in, or the default.
func (s StepSpec) RunsOption() int {
	runs, ok := wholeNumber(s.With["runs"])
	if !ok {
		return DefaultSkillRuns
	}
	return runs
}

// ValidateBuiltinStep checks a built-in that lifecycle code asked for at run time.
func ValidateBuiltinStep(feature, step string, spec StepSpec) error {
	contract, ok := featureContracts[feature].steps[step]
	if !ok {
		return fmt.Errorf("unknown step %s.%s", feature, step)
	}
	if spec.Builtin == "" {
		return nil
	}
	return validateStep(&Document{}, feature+"."+step, contract, spec)
}

// validateFeaturesDeep checks model roles and every feature against the names Harnest knows.
func validateFeaturesDeep(d *Document) error {
	for _, role := range sortedKeys(d.Runtime.ModelRoles) {
		if role != ModelRoleSmall && role != ModelRoleDecision {
			return fmt.Errorf("runtime.modelRoles: unknown role %q; use small or decision", role)
		}
		id := d.Runtime.ModelRoles[role]
		if _, ok := d.Models[id]; !ok {
			return fmt.Errorf("runtime.modelRoles.%s references unknown model %q", role, id)
		}
	}
	for _, name := range sortedKeys(d.Runtime.Features) {
		contract, ok := featureContracts[name]
		if !ok {
			return fmt.Errorf("runtime.features: unknown feature %q; known features are %s", name, strings.Join(sortedKeys(featureContracts), ", "))
		}
		if err := validateFeature(d, name, contract, d.Runtime.Features[name]); err != nil {
			return err
		}
	}
	return nil
}

// validateFeature checks the settings and steps of one feature.
func validateFeature(d *Document, name string, contract featureContract, spec FeatureSpec) error {
	path := "runtime.features." + name
	if err := validateOptions(path+".settings", contract.settings, spec.Settings); err != nil {
		return err
	}
	for _, step := range sortedKeys(spec.Steps) {
		known, ok := contract.steps[step]
		if !ok {
			return fmt.Errorf("%s: unknown step %q; steps are %s", path, step, strings.Join(sortedKeys(contract.steps), ", "))
		}
		if err := validateStep(d, path+".steps."+step, known, spec.Steps[step]); err != nil {
			return err
		}
	}
	return nil
}

// validateStep requires exactly one known built-in or one declared hook unit.
func validateStep(d *Document, path string, contract stepContract, spec StepSpec) error {
	if (spec.Builtin == "") == (spec.Unit == "") {
		return fmt.Errorf("%s must name either a builtin or a unit", path)
	}
	if spec.Unit != "" {
		// Options belong to built-ins; a unit reads its own configuration.
		if len(spec.With) > 0 {
			return fmt.Errorf("%s: with is only for built-in steps", path)
		}
		if _, ok := d.Hooks[spec.Unit]; !ok {
			return fmt.Errorf("%s references unknown hook unit %q; add lifecycle/%s in any supported language", path, spec.Unit, spec.Unit)
		}
		return nil
	}
	if !slices.Contains(contract.builtins, spec.Builtin) {
		return fmt.Errorf("%s: unknown builtin %q; use %s", path, spec.Builtin, strings.Join(contract.builtins, " or "))
	}
	return validateOptions(path+".with", builtinOptions[spec.Builtin], spec.With)
}

// validateOptions rejects unknown keys and passes each known value to its own check.
func validateOptions(path string, known map[string]func(any) error, values map[string]any) error {
	for _, key := range sortedKeys(values) {
		check, ok := known[key]
		if !ok {
			return fmt.Errorf("%s: unknown option %q", path, key)
		}
		if err := check(values[key]); err != nil {
			return fmt.Errorf("%s.%s %w", path, key, err)
		}
	}
	return nil
}

// validateApprovalSetting accepts only the published approval modes.
func validateApprovalSetting(value any) error {
	mode, _ := value.(string)
	if !slices.Contains([]string{ApprovalPerson, ApprovalEvaluated, ApprovalAutomatic}, mode) {
		return fmt.Errorf("must be person, evaluated or automatic, got %v", value)
	}
	return nil
}

// validateRunsOption keeps the threshold in a range that still describes a repeated workflow.
func validateRunsOption(value any) error {
	runs, ok := wholeNumber(value)
	if !ok || runs < 1 || runs > 100 {
		return fmt.Errorf("must be a whole number from 1 to 100, got %v", value)
	}
	return nil
}

// wholeNumber reads an integer from either Go code or decoded JSON.
func wholeNumber(value any) (int, bool) {
	switch n := value.(type) {
	case int:
		return n, true
	case float64:
		return int(n), n == float64(int(n))
	default:
		return 0, false
	}
}

// sortedKeys returns map keys in a stable order so errors do not change between runs.
func sortedKeys[V any](m map[string]V) []string {
	keys := make([]string, 0, len(m))
	for key := range m {
		keys = append(keys, key)
	}
	sort.Strings(keys)
	return keys
}
