// Defines the IR shape of lifecycle features: the steps they run and the models they use.
package agentir

import (
	"encoding/json"
	"fmt"
	"maps"
	"math"
	"sort"
	"strings"
)

// Lifecycle feature names accepted under runtime.features.
const (
	FeatureMemory            = "memory"
	FeatureCompaction        = "compaction"
	FeatureEvalsImprovement  = "evals_improvement"
	FeatureSkillsImprovement = "skills_improvement"
)

// Memory steps that connect the project's own store.
const (
	// StepSave receives what was found in a conversation.
	StepSave = "save"
	// StepLoad returns what the agent should know about a user.
	StepLoad = "load"
)

// Model roles that lifecycle features may use.
const (
	RoleSmall    = "small"
	RoleDecision = "decision"
)

// APIStyleJEV is a dedicated decision service. It cannot hold a conversation.
const APIStyleJEV = "jev"

// ModelRolesSpec names the entries of models that background work uses instead of an agent's model.
type ModelRolesSpec struct {
	Small    string `json:"small,omitempty" yaml:"small,omitempty"`
	Decision string `json:"decision,omitempty" yaml:"decision,omitempty"`
}

// ID returns the model that fills a role, or an empty string when nothing does.
func (r *ModelRolesSpec) ID(role string) string {
	// Documents without lifecycle models have no roles section.
	if r == nil {
		return ""
	}
	// Roles are a closed set, so an unknown name is simply unfilled.
	switch role {
	case RoleSmall:
		return r.Small
	case RoleDecision:
		return r.Decision
	default:
		return ""
	}
}

// FeatureSpec configures one lifecycle feature. A feature that is absent from the IR is off.
type FeatureSpec struct {
	Settings map[string]any      `json:"settings,omitempty" yaml:"settings,omitempty"`
	Steps    map[string]StepSpec `json:"steps,omitempty" yaml:"steps,omitempty"`
}

// StepSpec selects the one function that does a step's work: a Harnest builtin or a private hook unit.
type StepSpec struct {
	Builtin string         `json:"builtin,omitempty" yaml:"builtin,omitempty"`
	With    map[string]any `json:"with,omitempty" yaml:"with,omitempty"`
	Unit    string         `json:"unit,omitempty" yaml:"unit,omitempty"`
}

// Approval rules for publishing a learned skill.
const (
	// ApprovalPerson keeps every learned skill away from agents until a person releases it.
	ApprovalPerson = "person"
	// ApprovalEvaluated also requires a passing evaluation before a person can release it.
	ApprovalEvaluated = "evaluated"
	// ApprovalAutomatic releases a skill as soon as its evaluation passes.
	ApprovalAutomatic = "automatic"
)

// Who shares learned skills.
const (
	// ScopeAgent gives every learned skill to everyone who uses the agent.
	ScopeAgent = "agent"
	// ScopeUser keeps the learned skills of each signed-in user separate.
	ScopeUser = "user"
)

// BuiltinSameToolSequence groups runs by the order of their tools, which needs no model.
const BuiltinSameToolSequence = "same_tool_sequence"

// DefaultSkillRuns is how many similar runs are needed before a skill is written.
const DefaultSkillRuns = 5

// StepDefinition describes a step that a feature runs.
type StepDefinition struct {
	Name string
	// Builtin is Harnest's version. Without one, the step runs only when the project connects its own function.
	Builtin string
	// Role is the model the builtin needs. A replaced step never needs one.
	Role string
	// Feeds names the project's own step that receives the result. While that one is not connected, this one never runs.
	Feeds string
	// With checks the builtin's options.
	With map[string]settingCheck
	// Others are builtins that may do the step instead of the default one.
	Others []StepDefinition
}

// Option returns the definition of one of the step's builtins. An empty name means the default.
func (d StepDefinition) Option(builtin string) (StepDefinition, bool) {
	// Nothing can stand in for a step that only the project can do.
	if d.Builtin == "" {
		return StepDefinition{}, false
	}
	if builtin == "" || builtin == d.Builtin {
		return d, true
	}
	for _, other := range d.Others {
		// Names are exact so a typo is reported rather than guessed.
		if other.Builtin == builtin {
			return other, true
		}
	}
	return StepDefinition{}, false
}

// CheckOptions rejects options that the step's builtin does not have.
func (d StepDefinition) CheckOptions(with map[string]any) error {
	return checkSettings(d.Builtin, d.With, with)
}

// FeatureDefinition describes a lifecycle feature in the order its steps run.
type FeatureDefinition struct {
	Name     string
	Settings map[string]settingCheck
	Steps    []StepDefinition
}

// settingCheck reports why a decoded setting is invalid.
type settingCheck func(value any) error

// featureDefinitions is the only list of features. SDKs emit these names and the validator rejects any other.
var featureDefinitions = []FeatureDefinition{
	{
		Name: FeatureMemory,
		Settings: map[string]settingCheck{
			"capture": checkDescriptions, "idleMinutes": checkPositive, "maxBytes": checkWhole,
		},
		Steps: []StepDefinition{
			{Name: "when", Builtin: "every_turns", With: map[string]settingCheck{"turns": checkWhole}},
			{Name: "extract", Builtin: "extract_memory", Role: RoleSmall, Feeds: StepSave},
			// Harnest keeps no memory of its own: the project decides where it goes and what comes back.
			{Name: StepSave},
			{Name: StepLoad},
		},
	},
	{
		Name:     FeatureCompaction,
		Settings: map[string]settingCheck{"keepMessages": checkWhole},
		Steps: []StepDefinition{
			{Name: "when", Builtin: "near_context_limit", With: map[string]settingCheck{"ratio": checkFraction}},
			{Name: "summarize", Builtin: "summarize_history", Role: RoleSmall},
		},
	},
	{
		Name:     FeatureEvalsImprovement,
		Settings: map[string]settingCheck{"checks": checkDescriptions, "passScore": checkFraction, "dailyLimit": checkWhole, "version": checkText},
		Steps: []StepDefinition{
			{Name: "select", Builtin: "sample_runs", With: map[string]settingCheck{"rate": checkFraction}},
			{Name: "judge", Builtin: "judge_run", Role: RoleDecision},
			{Name: "on_result", Builtin: "record_scores"},
		},
	},
	{
		Name:     FeatureSkillsImprovement,
		Settings: map[string]settingCheck{"approval": checkApproval, "scope": checkScope},
		Steps: []StepDefinition{
			{Name: "capture", Builtin: "capture_workflow"},
			{Name: "decide", Builtin: "decide_skill", Role: RoleDecision, With: map[string]settingCheck{"runs": checkWhole},
				Others: []StepDefinition{{Builtin: BuiltinSameToolSequence, With: map[string]settingCheck{"runs": checkWhole}}}},
			{Name: "draft", Builtin: "draft_skill", Role: RoleSmall},
			{Name: "on_proposal", Builtin: "save_proposal"},
		},
	},
}

// FeatureByName returns the definition of a lifecycle feature.
func FeatureByName(name string) (FeatureDefinition, bool) {
	for _, def := range featureDefinitions {
		// Names are exact so a typo is reported rather than guessed.
		if def.Name == name {
			return def, true
		}
	}
	return FeatureDefinition{}, false
}

// Step returns the definition of one of the feature's steps.
func (d FeatureDefinition) Step(name string) (StepDefinition, bool) {
	for _, step := range d.Steps {
		// Names are exact so a typo is reported rather than guessed.
		if step.Name == name {
			return step, true
		}
	}
	return StepDefinition{}, false
}

// ResolveStep returns the step's configuration, using Harnest's builtin when the IR leaves it out.
func (f FeatureSpec) ResolveStep(def StepDefinition) StepSpec {
	step := f.Steps[def.Name]
	// An omitted step keeps the default behaviour.
	if step.Unit == "" && step.Builtin == "" {
		step.Builtin = def.Builtin
	}
	return step
}

// Connected reports whether the project runs a step with a function of its own.
func (f FeatureSpec) Connected(step string) bool {
	return f.Steps[step].Unit != ""
}

// Feature returns a lifecycle feature declared by the document.
func (d *Document) Feature(name string) (FeatureSpec, bool) {
	// A missing document has every feature off.
	if d == nil {
		return FeatureSpec{}, false
	}
	spec, ok := d.Runtime.Features[name]
	return spec, ok
}

// FeatureRoles lists the model roles whose builtins a declared feature runs.
func (d *Document) FeatureRoles(name string) []string {
	spec, ok := d.Feature(name)
	def, known := FeatureByName(name)
	// Undeclared features need no model.
	if !ok || !known {
		return nil
	}
	var roles []string
	for _, step := range def.Steps {
		// Nobody would receive the result, so no model is needed for it.
		if step.Feeds != "" && !spec.Connected(step.Feeds) {
			continue
		}
		chosen := spec.ResolveStep(step)
		used, ok := step.Option(chosen.Builtin)
		// A replaced step brings its own connection, if it needs one.
		if ok && used.Role != "" && chosen.Unit == "" {
			roles = append(roles, used.Role)
		}
	}
	return roles
}

// ValidateDraft checks a document whose Node and custom-program units are not built yet. A step may name one of them,
// so an unknown hook is accepted here and reported by ValidateDeep once every unit is known.
func (d *Document) ValidateDraft() error {
	draft := *d
	draft.Hooks = maps.Clone(d.Hooks)
	if draft.Hooks == nil {
		draft.Hooks = map[string]HookUnitSpec{}
	}
	for _, feature := range d.Runtime.Features {
		for _, step := range feature.Steps {
			if _, known := draft.Hooks[step.Unit]; step.Unit != "" && !known {
				draft.Hooks[step.Unit] = HookUnitSpec{Name: step.Unit, Runtime: ToolRuntimeSpec{Kind: "process_unit", Symbol: &step.Unit, Command: []string{"pending"}}}
			}
		}
	}
	return draft.ValidateDeep()
}

// validateFeatures checks lifecycle features and the models they use against the feature list.
func (d *Document) validateFeatures() error {
	if err := d.validateModelRoles(); err != nil {
		return err
	}
	if err := d.validateAgentModels(); err != nil {
		return err
	}
	for _, name := range sortedNames(d.Runtime.Features) {
		def, ok := FeatureByName(name)
		if !ok {
			return fmt.Errorf("runtime.features.%s: unknown feature (known: %s)", name, knownFeatures())
		}
		if err := d.validateFeature(def, d.Runtime.Features[name]); err != nil {
			return err
		}
	}
	return nil
}

// validateModelRoles requires every filled role to name a declared model.
func (d *Document) validateModelRoles() error {
	for _, role := range []string{RoleSmall, RoleDecision} {
		id := d.Runtime.ModelRoles.ID(role)
		// An empty role leaves its features idle.
		if id == "" {
			continue
		}
		model, ok := d.Models[id]
		if !ok {
			return fmt.Errorf("runtime.modelRoles.%s: unknown model %q", role, id)
		}
		if role == RoleSmall && model.APIStyle == APIStyleJEV {
			return fmt.Errorf("runtime.modelRoles.small: apiStyle %q only answers decisions", APIStyleJEV)
		}
	}
	return nil
}

// validateAgentModels keeps the looser rules for role models away from agents.
func (d *Document) validateAgentModels() error {
	for _, name := range sortedNames(d.Agents) {
		model, ok := d.Models[d.Agents[name].Model]
		// The agent validator already reports unknown models.
		if !ok {
			continue
		}
		if strings.TrimSpace(model.Model) == "" {
			return fmt.Errorf("agent %q: model %q must name a model", name, d.Agents[name].Model)
		}
		if model.APIStyle == APIStyleJEV {
			return fmt.Errorf("agent %q: apiStyle %q is only valid for the decision model", name, APIStyleJEV)
		}
	}
	return nil
}

// validateFeature checks one feature's settings and steps.
func (d *Document) validateFeature(def FeatureDefinition, spec FeatureSpec) error {
	label := "runtime.features." + def.Name
	if err := checkSettings(label+".settings", def.Settings, spec.Settings); err != nil {
		return err
	}
	for _, name := range sortedNames(spec.Steps) {
		stepLabel := label + ".steps." + name
		step, ok := def.Step(name)
		if !ok {
			return fmt.Errorf("%s: unknown step", stepLabel)
		}
		if err := d.validateStep(stepLabel, step, spec.Steps[name]); err != nil {
			return err
		}
	}
	return checkCapture(def, spec)
}

// checkCapture requires the project to say what a memory is before the small model looks for one.
func checkCapture(def FeatureDefinition, spec FeatureSpec) error {
	// A project with its own extract step decides that in its own code.
	if def.Name != FeatureMemory || !spec.Connected(StepSave) || spec.Connected("extract") {
		return nil
	}
	if spec.Settings["capture"] == nil {
		return fmt.Errorf("runtime.features.memory.settings.capture: list what should become a memory, or use your own extract step")
	}
	return nil
}

// validateStep requires exactly one known builtin or declared unit.
func (d *Document) validateStep(label string, def StepDefinition, step StepSpec) error {
	// Two functions for one step would leave the author guessing which one ran.
	if (step.Builtin == "") == (step.Unit == "") {
		return fmt.Errorf("%s: set exactly one of builtin or unit", label)
	}
	if step.Unit != "" {
		return d.validateStepUnit(label, step)
	}
	if def.Builtin == "" {
		return fmt.Errorf("%s: Harnest has no version of this step; connect your own function", label)
	}
	chosen, ok := def.Option(step.Builtin)
	if !ok {
		return fmt.Errorf("%s: unknown builtin %q (known: %s)", label, step.Builtin, def.builtinNames())
	}
	return checkSettings(label+".with", chosen.With, step.With)
}

// builtinNames lists the step's builtins for error messages.
func (d StepDefinition) builtinNames() string {
	names := []string{d.Builtin}
	for _, other := range d.Others {
		names = append(names, other.Builtin)
	}
	return strings.Join(names, ", ")
}

// validateStepUnit checks that a replaced step names a private hook unit.
func (d *Document) validateStepUnit(label string, step StepSpec) error {
	if _, ok := d.Hooks[step.Unit]; !ok {
		return fmt.Errorf("%s: unknown hook unit %q", label, step.Unit)
	}
	// Options belong to builtins. A unit already has its own configuration.
	if len(step.With) > 0 {
		return fmt.Errorf("%s: with is only valid for a builtin", label)
	}
	return nil
}

// checkSettings rejects unknown names and invalid values.
func checkSettings(label string, checks map[string]settingCheck, values map[string]any) error {
	for _, name := range sortedNames(values) {
		check, ok := checks[name]
		if !ok {
			return fmt.Errorf("%s.%s: unknown setting", label, name)
		}
		if err := check(values[name]); err != nil {
			return fmt.Errorf("%s.%s: %w", label, name, err)
		}
	}
	return nil
}

// checkDescriptions requires a non-empty map from a name to what it means.
func checkDescriptions(value any) error {
	entries, ok := value.(map[string]any)
	// An empty map would run a model that has nothing to look for.
	if !ok || len(entries) == 0 {
		return fmt.Errorf("must be a non-empty map of names to descriptions")
	}
	for _, name := range sortedNames(entries) {
		text, isText := entries[name].(string)
		if !isText || strings.TrimSpace(text) == "" || strings.TrimSpace(name) == "" {
			return fmt.Errorf("%q needs a description", name)
		}
	}
	return nil
}

// checkApproval requires one of the known approval rules.
func checkApproval(value any) error {
	switch value {
	case ApprovalPerson, ApprovalEvaluated, ApprovalAutomatic:
		return nil
	default:
		return fmt.Errorf("must be %s, %s or %s", ApprovalPerson, ApprovalEvaluated, ApprovalAutomatic)
	}
}

// checkScope requires one of the known scopes.
func checkScope(value any) error {
	if value != ScopeAgent && value != ScopeUser {
		return fmt.Errorf("must be %s or %s", ScopeAgent, ScopeUser)
	}
	return nil
}

// checkText requires text that says something.
func checkText(value any) error {
	if text, ok := value.(string); !ok || strings.TrimSpace(text) == "" {
		return fmt.Errorf("must be text")
	}
	return nil
}

// checkPositive requires a number above zero.
func checkPositive(value any) error {
	if number, ok := SettingNumber(value); !ok || number <= 0 {
		return fmt.Errorf("must be a positive number")
	}
	return nil
}

// checkWhole requires a whole number of at least one.
func checkWhole(value any) error {
	if number, ok := SettingNumber(value); !ok || number < 1 || number != math.Trunc(number) {
		return fmt.Errorf("must be a whole number of at least 1")
	}
	return nil
}

// checkFraction requires a number above zero and at most one.
func checkFraction(value any) error {
	if number, ok := SettingNumber(value); !ok || number <= 0 || number > 1 {
		return fmt.Errorf("must be above 0 and at most 1")
	}
	return nil
}

// SettingNumber reads a finite number from decoded JSON or YAML, or from a document built in Go.
func SettingNumber(value any) (float64, bool) {
	var number float64
	switch v := value.(type) {
	case float64:
		number = v
	case int:
		number = float64(v)
	case int64:
		number = float64(v)
	case json.Number:
		parsed, err := v.Float64()
		if err != nil {
			return 0, false
		}
		number = parsed
	default:
		return 0, false
	}
	return number, !math.IsNaN(number) && !math.IsInf(number, 0)
}

// knownFeatures lists the feature names for error messages.
func knownFeatures() string {
	names := make([]string, 0, len(featureDefinitions))
	for _, def := range featureDefinitions {
		names = append(names, def.Name)
	}
	return strings.Join(names, ", ")
}

// sortedNames orders map keys so errors are the same on every run.
func sortedNames[V any](values map[string]V) []string {
	names := make([]string, 0, len(values))
	for name := range values {
		names = append(names, name)
	}
	sort.Strings(names)
	return names
}
