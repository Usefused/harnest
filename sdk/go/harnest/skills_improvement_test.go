// Tests what the skills_improvement registration writes into the compiled document.
package harnest_test

import (
	"reflect"
	"strings"
	"testing"

	"github.com/usefused/harnest/sdk/go/harnest"
)

// backgroundModel returns a model that is named only by an environment variable.
func backgroundModel(id string) *harnest.Model {
	return harnest.NewModel(harnest.ModelConfig{ID: id, Provider: "openai_compatible", ModelEnv: "BACKGROUND_MODEL"})
}

// TestSkillsImprovementSteps covers a built-in, a function, another file, and the defaults.
func TestSkillsImprovementSteps(t *testing.T) {
	reg := harnest.NewRegistry()
	reg.RegisterSmallModel(backgroundModel("small"))
	reg.RegisterSkillsImprovement(harnest.SkillsImprovementConfig{
		Capture:  harnest.HookUnit("capture_refunds"),
		Decide:   harnest.SameToolSequence(3),
		Draft:    harnest.DraftFunc(func(*harnest.Ctx, harnest.DraftInput) (*harnest.SkillDraft, error) { return nil, nil }),
		Approval: harnest.ApprovalPerson,
	})
	manifest, err := reg.BuildManifest(nil)
	if err != nil {
		t.Fatal(err)
	}
	want := harnest.IRFeatureSpec{Steps: map[string]harnest.IRStepSpec{
		"capture":     {Unit: "capture_refunds"},
		"decide":      {Builtin: "same_tool_sequence", With: map[string]any{"runs": 3}},
		"draft":       {Unit: "skills_improvement_draft"},
		"on_proposal": {Builtin: "save_proposal"},
	}}
	if got := manifest.IR.Runtime.Features["skills_improvement"]; !reflect.DeepEqual(got, want) {
		t.Errorf("unexpected feature: %+v", got)
	}
	if _, ok := manifest.IR.Hooks["skills_improvement_draft"]; !ok {
		t.Error("the user's function must be registered as a hook")
	}
	if got := manifest.IR.Models["small"].Model; got != "$BACKGROUND_MODEL" {
		t.Errorf("an unnamed background model must stay unset, got %q", got)
	}
}

// TestBackgroundRegistrationMistakes reports problems when the project compiles.
func TestBackgroundRegistrationMistakes(t *testing.T) {
	twice := harnest.NewRegistry()
	twice.RegisterSkillsImprovement(harnest.SkillsImprovementConfig{})
	twice.RegisterSkillsImprovement(harnest.SkillsImprovementConfig{})
	if _, err := twice.BuildManifest(nil); err == nil || !strings.Contains(err.Error(), "more than once") {
		t.Errorf("two registrations: %v", err)
	}
	unnamed := harnest.NewRegistry()
	unnamed.RegisterSmallModel(backgroundModel(""))
	if _, err := unnamed.BuildManifest(nil); err == nil || !strings.Contains(err.Error(), "its own ID") {
		t.Errorf("a model without an ID would replace the agent's: %v", err)
	}
}

// TestAgentModelCanAlsoBeSmall allows sharing a model when the author does it on purpose.
func TestAgentModelCanAlsoBeSmall(t *testing.T) {
	model := backgroundModel("")
	reg := harnest.NewRegistry()
	reg.RegisterSmallModel(model)
	manifest, err := reg.BuildManifest(harnest.NewAgent(harnest.AgentConfig{Name: "a", Model: model}))
	if err != nil {
		t.Fatal(err)
	}
	if got := manifest.IR.Models["default"].Model; strings.HasPrefix(got, "$") {
		t.Errorf("the agent still needs a usable model name, got %q", got)
	}
}
