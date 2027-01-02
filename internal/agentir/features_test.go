// Verifies that the compiler rejects lifecycle settings the runtime would not understand.
package agentir

import (
	"encoding/json"
	"os"
	"reflect"
	"strings"
	"testing"
)

// featureDocument returns a valid document that uses every feature.
func featureDocument() *Document {
	env, symbol := "SMALL_MODEL", "memory_save"
	return &Document{
		APIVersion: APIVersion,
		Metadata:   Metadata{Name: "demo"},
		Entrypoint: Entrypoint{Kind: "agent", ID: "demo"},
		Models: map[string]ModelSpec{
			"default":  {Provider: "openai", Model: "gpt", APIStyle: "responses"},
			"small":    {Provider: "openai_compatible", ModelEnv: &env, APIStyle: "chat_completions"},
			"decision": {Provider: "jev", ModelEnv: &env, APIStyle: APIStyleJEV},
		},
		Agents: map[string]AgentSpec{"demo": {Name: "demo", Model: "default"}},
		Hooks:  map[string]HookUnitSpec{"memory_save": {Name: "memory_save", Runtime: ToolRuntimeSpec{Kind: "native_go", Symbol: &symbol}}},
		Runtime: RuntimeSpec{
			Python:     PythonRuntimeSpec{Packaging: "none"},
			ModelRoles: &ModelRolesSpec{Small: "small", Decision: "decision"},
			Features: map[string]FeatureSpec{
				FeatureMemory: {
					Settings: map[string]any{"capture": map[string]any{"decisions": "Choices"}},
					Steps: map[string]StepSpec{
						"when": {Builtin: "every_turns", With: map[string]any{"turns": 10.0}},
						"save": {Unit: "memory_save"},
					},
				},
				FeatureCompaction: {}, FeatureEvalsImprovement: {}, FeatureSkillsImprovement: {},
			},
		},
	}
}

// TestFeatureValidationNamesTheMistake checks that every unknown or impossible value is a compile error that names it.
func TestFeatureValidationNamesTheMistake(t *testing.T) {
	if err := featureDocument().ValidateDeep(); err != nil {
		t.Fatalf("valid document: %v", err)
	}
	memory := func(d *Document, step string, spec StepSpec) { d.Runtime.Features[FeatureMemory].Steps[step] = spec }
	cases := map[string]struct {
		change func(*Document)
		want   string
	}{
		"feature":      {func(d *Document) { d.Runtime.Features["memroy"] = FeatureSpec{} }, "runtime.features.memroy"},
		"step":         {func(d *Document) { memory(d, "store", StepSpec{Builtin: "extract_memory"}) }, "steps.store: unknown step"},
		"builtin":      {func(d *Document) { memory(d, "extract", StepSpec{Builtin: "keep"}) }, `unknown builtin "keep"`},
		"other step":   {func(d *Document) { memory(d, "extract", StepSpec{Builtin: "every_turns"}) }, `unknown builtin "every_turns"`},
		"own store":    {func(d *Document) { memory(d, "save", StepSpec{Builtin: "save_memory"}) }, "steps.save: Harnest has no version of this step"},
		"both":         {func(d *Document) { memory(d, "extract", StepSpec{Builtin: "extract_memory", Unit: "memory_save"}) }, "exactly one"},
		"no capture":   {func(d *Document) { delete(d.Runtime.Features[FeatureMemory].Settings, "capture") }, "settings.capture: list what should become a memory"},
		"neither":      {func(d *Document) { memory(d, "save", StepSpec{}) }, "exactly one"},
		"unit":         {func(d *Document) { memory(d, "save", StepSpec{Unit: "gone"}) }, `unknown hook unit "gone"`},
		"unit options": {func(d *Document) { memory(d, "save", StepSpec{Unit: "memory_save", With: map[string]any{"a": 1}}) }, "only valid for a builtin"},
		"option": {func(d *Document) {
			memory(d, "when", StepSpec{Builtin: "every_turns", With: map[string]any{"turn": 1}})
		}, "with.turn: unknown"},
		"option value": {func(d *Document) {
			memory(d, "when", StepSpec{Builtin: "every_turns", With: map[string]any{"turns": 0}})
		}, "with.turns"},
		"setting":   {func(d *Document) { d.Runtime.Features[FeatureMemory].Settings["color"] = "red" }, "settings.color: unknown"},
		"capture":   {func(d *Document) { d.Runtime.Features[FeatureMemory].Settings["capture"] = map[string]any{} }, "settings.capture"},
		"role":      {func(d *Document) { d.Runtime.ModelRoles.Small = "tiny" }, `unknown model "tiny"`},
		"jev small": {func(d *Document) { d.Runtime.ModelRoles.Small = "decision" }, "only answers decisions"},
		"jev agent": {func(d *Document) { d.Agents["demo"] = AgentSpec{Name: "demo", Model: "decision"} }, "must name a model"},
		"scope": {func(d *Document) {
			d.Runtime.Features[FeatureSkillsImprovement] = FeatureSpec{Settings: map[string]any{"scope": "team"}}
		}, "settings.scope: must be agent or user"},
		"no approval": {func(d *Document) {
			d.Runtime.Features[FeatureSkillsImprovement] = FeatureSpec{Settings: map[string]any{"approval": "automatic"}}
		}, "settings.approval: unknown"},
		"tls": {func(d *Document) {
			m := d.Models["small"]
			m.TLS = &ModelTLSSpec{CertFile: "client.pem"}
			d.Models["small"] = m
		}, "set together"},
	}
	for name, tc := range cases {
		t.Run(name, func(t *testing.T) {
			doc := featureDocument()
			tc.change(doc)
			err := doc.ValidateDeep()
			if err == nil || !strings.Contains(err.Error(), tc.want) {
				t.Fatalf("got %v, want an error with %q", err, tc.want)
			}
		})
	}
}

// TestFeatureRolesFollowReplacedSteps checks that a project that replaces the model steps needs no model.
func TestFeatureRolesFollowReplacedSteps(t *testing.T) {
	doc := featureDocument()
	if got := doc.FeatureRoles(FeatureSkillsImprovement); !reflect.DeepEqual(got, []string{RoleDecision, RoleSmall}) {
		t.Fatalf("default roles: %v", got)
	}
	doc.Runtime.Features[FeatureSkillsImprovement] = FeatureSpec{Steps: map[string]StepSpec{"decide": {Builtin: BuiltinSameToolSequence, With: map[string]any{"runs": 3}}}}
	if got := doc.FeatureRoles(FeatureSkillsImprovement); !reflect.DeepEqual(got, []string{RoleSmall}) {
		t.Fatalf("counting equal runs needs no decision model: %v", got)
	}
	if err := doc.ValidateDeep(); err != nil {
		t.Fatal(err)
	}
	memory := doc.Runtime.Features[FeatureMemory]
	if got := doc.FeatureRoles(FeatureMemory); !reflect.DeepEqual(got, []string{RoleSmall}) {
		t.Fatalf("saving what the small model found needs %v", got)
	}
	memory.Steps["extract"] = StepSpec{Unit: "memory_save"}
	delete(memory.Settings, "capture")
	if err := doc.ValidateDeep(); err != nil {
		t.Fatalf("the project's own extract step needs no capture: %v", err)
	}
	if got := doc.FeatureRoles(FeatureMemory); len(got) != 0 {
		t.Fatalf("replaced extract still needs %v", got)
	}
	delete(memory.Steps, "extract")
	memory.Steps["load"] = StepSpec{Unit: "memory_save"}
	delete(memory.Steps, "save")
	if err := doc.ValidateDeep(); err != nil || len(doc.FeatureRoles(FeatureMemory)) != 0 {
		t.Fatalf("a project that only loads needs neither capture nor model: %v", err)
	}
	if got := doc.FeatureRoles("unknown"); got != nil {
		t.Fatalf("undeclared feature needs %v", got)
	}
}

// TestReleaseSkillIsAChoice accepts Harnest's second version of the last skills step.
func TestReleaseSkillIsAChoice(t *testing.T) {
	doc := featureDocument()
	doc.Runtime.Features[FeatureSkillsImprovement] = FeatureSpec{Steps: map[string]StepSpec{"on_proposal": {Builtin: BuiltinReleaseSkill}}}
	if err := doc.ValidateDeep(); err != nil {
		t.Fatal(err)
	}
}

// TestSchemasListTheSameFeatures keeps the published schemas equal to the validator's list.
func TestSchemasListTheSameFeatures(t *testing.T) {
	for _, file := range []string{"agent-ir", "app-describe"} {
		raw, err := os.ReadFile("../../schemas/" + file + ".schema.json")
		if err != nil {
			t.Fatal(err)
		}
		var schema struct {
			Defs map[string]struct {
				Properties map[string]schemaObject `json:"properties"`
			} `json:"$defs"`
		}
		if err := json.Unmarshal(raw, &schema); err != nil {
			t.Fatal(err)
		}
		got := schema.Defs["featuresSpec"].Properties
		if len(got) != len(featureDefinitions) {
			t.Fatalf("%s lists %d features, want %d", file, len(got), len(featureDefinitions))
		}
		for _, def := range featureDefinitions {
			checkFeatureSchema(t, file, def, got[def.Name])
		}
	}
}

// schemaObject is the part of a JSON schema that the comparison reads.
type schemaObject struct {
	Ref        string                  `json:"$ref"`
	Const      string                  `json:"const"`
	Properties map[string]schemaObject `json:"properties"`
	OneOf      []schemaObject          `json:"oneOf"`
}

// checkFeatureSchema compares one feature's settings, steps, builtins and options.
func checkFeatureSchema(t *testing.T, file string, def FeatureDefinition, got schemaObject) {
	t.Helper()
	settings, steps := got.Properties["settings"].Properties, got.Properties["steps"].Properties
	if !sameNames(settings, def.Settings) {
		t.Errorf("%s: settings of %s differ from the validator", file, def.Name)
	}
	if len(steps) != len(def.Steps) {
		t.Fatalf("%s: %s lists %d steps, want %d", file, def.Name, len(steps), len(def.Steps))
	}
	for _, step := range def.Steps {
		// Only the project's own unit can do this step.
		if step.Builtin == "" {
			if steps[step.Name].Ref != "#/$defs/unitStepSpec" {
				t.Errorf("%s: %s.%s must accept only a unit", file, def.Name, step.Name)
			}
			continue
		}
		choices := steps[step.Name].OneOf
		options := append([]StepDefinition{step}, step.Others...)
		// The last choice is always the project's own unit.
		if len(choices) != len(options)+1 {
			t.Errorf("%s: %s.%s offers %d choices, want %d", file, def.Name, step.Name, len(choices), len(options)+1)
			continue
		}
		for i, option := range options {
			if choices[i].Properties["builtin"].Const != option.Builtin || !sameNames(choices[i].Properties["with"].Properties, option.With) {
				t.Errorf("%s: builtin %s of %s.%s differs from the validator", file, option.Builtin, def.Name, step.Name)
			}
		}
	}
}

// sameNames reports whether two maps have equal keys.
func sameNames[A, B any](a map[string]A, b map[string]B) bool {
	return reflect.DeepEqual(sortedNames(a), sortedNames(b))
}
