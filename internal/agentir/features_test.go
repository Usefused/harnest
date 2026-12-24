// Tests that a misspelled or incomplete feature fails the compile instead of being ignored.
package agentir

import (
	"strings"
	"testing"
)

// TestFeatureValidation covers each way a document can name something Harnest does not know.
func TestFeatureValidation(t *testing.T) {
	step := func(name string, spec StepSpec) RuntimeSpec {
		return RuntimeSpec{Features: map[string]FeatureSpec{FeatureSkillsImprovement: {Steps: map[string]StepSpec{name: spec}}}}
	}
	for name, tc := range map[string]struct {
		runtime RuntimeSpec
		want    string
	}{
		"empty feature":       {RuntimeSpec{Features: map[string]FeatureSpec{FeatureSkillsImprovement: {}}}, ""},
		"declared unit":       {step(StepCapture, StepSpec{Unit: "mine"}), ""},
		"runs from JSON":      {step(StepDecide, StepSpec{Builtin: BuiltinDecideSkill, With: map[string]any{"runs": float64(3)}}), ""},
		"unknown feature":     {RuntimeSpec{Features: map[string]FeatureSpec{"skill_improvement": {}}}, "unknown feature"},
		"unknown step":        {step("captures", StepSpec{Unit: "mine"}), "unknown step"},
		"unknown builtin":     {step(StepDraft, StepSpec{Builtin: BuiltinSaveProposal}), "unknown builtin"},
		"missing unit":        {step(StepDraft, StepSpec{Unit: "gone"}), "lifecycle/gone"},
		"builtin and unit":    {step(StepDraft, StepSpec{Builtin: BuiltinDraftSkill, Unit: "mine"}), "either"},
		"neither":             {step(StepDraft, StepSpec{}), "either"},
		"options on a unit":   {step(StepDecide, StepSpec{Unit: "mine", With: map[string]any{"runs": 3}}), "only for built-in"},
		"half a run":          {step(StepDecide, StepSpec{Builtin: BuiltinDecideSkill, With: map[string]any{"runs": 2.5}}), "whole number"},
		"unknown option":      {step(StepDecide, StepSpec{Builtin: BuiltinDecideSkill, With: map[string]any{"run": 2}}), "unknown option"},
		"unknown approval":    {RuntimeSpec{Features: map[string]FeatureSpec{FeatureSkillsImprovement: {Settings: map[string]any{"approval": "auto"}}}}, "person, evaluated or automatic"},
		"unknown role":        {RuntimeSpec{ModelRoles: map[string]string{"tiny": "m"}}, "unknown role"},
		"role without model":  {RuntimeSpec{ModelRoles: map[string]string{ModelRoleSmall: "gone"}}, "unknown model"},
		"role with its model": {RuntimeSpec{ModelRoles: map[string]string{ModelRoleSmall: "m"}}, ""},
	} {
		doc := &Document{Runtime: tc.runtime, Models: map[string]ModelSpec{"m": {}}, Hooks: map[string]HookUnitSpec{"mine": {}}}
		err := validateFeaturesDeep(doc)
		if (tc.want == "") != (err == nil) || err != nil && !strings.Contains(err.Error(), tc.want) {
			t.Errorf("%s: want %q, got %v", name, tc.want, err)
		}
	}
}

// TestBackgroundModelIsSet keeps an unset variable from falling back to a model the user never chose.
func TestBackgroundModelIsSet(t *testing.T) {
	env := "SMALL_MODEL"
	set := func(value string) func(string) string { return func(string) string { return value } }
	for _, tc := range []struct {
		model ModelSpec
		value string
		want  bool
	}{
		{ModelSpec{Model: UnsetModelName(env), ModelEnv: &env}, "", false},
		{ModelSpec{Model: UnsetModelName(env), ModelEnv: &env}, "tiny", true},
		{ModelSpec{Model: "tiny"}, "", true},
		{ModelSpec{Model: "tiny", ModelEnv: &env}, "", true},
	} {
		if got := tc.model.IsSet(set(tc.value)); got != tc.want {
			t.Errorf("%+v with %q: got %v", tc.model, tc.value, got)
		}
	}
}
