// Verifies that the published step schema and the runtime describe the same data.
package lifecycle

import (
	"encoding/json"
	"os"
	"reflect"
	"sort"
	"strings"
	"testing"
)

// stepSchema is the part of a JSON schema that the comparison reads.
type stepSchema struct {
	Ref        string                `json:"$ref"`
	Type       string                `json:"type"`
	Required   []string              `json:"required"`
	Properties map[string]stepSchema `json:"properties"`
	Items      *stepSchema           `json:"items"`
	Defs       map[string]stepSchema `json:"$defs"`
}

// TestStepSchemaMatchesTheRuntime compares the names and required fields of every step's input and result.
func TestStepSchemaMatchesTheRuntime(t *testing.T) {
	raw, err := os.ReadFile("../../../schemas/lifecycle-steps.schema.json")
	if err != nil {
		t.Fatal(err)
	}
	var root stepSchema
	if err := json.Unmarshal(raw, &root); err != nil {
		t.Fatal(err)
	}
	contracts := map[string][2]any{
		"memory.when":                    {MemoryProgress{}, true},
		"memory.extract":                 {MemoryInput{}, MemoryExtract{}},
		"memory.save":                    {MemorySnapshot{}, nil},
		"memory.load":                    {MemoryQuery{}, nil},
		"compaction.when":                {ContextUse{}, true},
		"compaction.summarize":           {History{}, Summary{}},
		"evals_improvement.select":       {FinishedRun{}, true},
		"evals_improvement.judge":        {RunToJudge{}, Judgement{}},
		"evals_improvement.on_result":    {EvalResult{}, nil},
		"skills_improvement.capture":     {WorkflowRun{}, Workflow{}},
		"skills_improvement.decide":      {DecideInput{}, SkillDecision{}},
		"skills_improvement.draft":       {DraftInput{}, SkillDraft{}},
		"skills_improvement.on_proposal": {SkillProposal{}, nil},
	}
	if len(root.Properties) != len(contracts) {
		t.Errorf("the schema has %d steps, the runtime %d", len(root.Properties), len(contracts))
	}
	for step, types := range contracts {
		for i, side := range []string{"input", "output"} {
			// Steps without a result accept anything.
			if types[i] != nil {
				compareSchema(t, root, root.Properties[step].Properties[side], reflect.TypeOf(types[i]), step+" "+side)
			}
		}
	}
}

// compareSchema walks objects and lists together.
func compareSchema(t *testing.T, root, schema stepSchema, typ reflect.Type, label string) {
	t.Helper()
	if schema.Ref != "" {
		schema = root.Defs[strings.TrimPrefix(schema.Ref, "#/$defs/")]
	}
	if typ.Kind() == reflect.Slice && schema.Items != nil {
		compareSchema(t, root, *schema.Items, typ.Elem(), label+"[]")
		return
	}
	if typ.Kind() == reflect.Bool && schema.Type != "boolean" {
		t.Errorf("%s: schema says %q, the runtime uses a boolean", label, schema.Type)
	}
	// Times and maps have no fields of their own.
	if typ.Kind() == reflect.Struct && typ.String() != "time.Time" {
		compareFields(t, root, schema, typ, label)
	}
}

// compareFields checks a struct's fields and which of them are required.
func compareFields(t *testing.T, root, schema stepSchema, typ reflect.Type, label string) {
	t.Helper()
	fields, required := jsonFields(typ)
	if !reflect.DeepEqual(sortedStrings(schema.Required), sortedStrings(required)) || len(schema.Properties) != len(fields) {
		t.Errorf("%s: schema requires %v of %d fields, the runtime %v of %d", label, schema.Required, len(schema.Properties), required, len(fields))
	}
	for name, field := range fields {
		compareSchema(t, root, schema.Properties[name], field, label+"."+name)
	}
}

// jsonFields lists a struct's JSON fields, including embedded ones, and which are always present.
func jsonFields(typ reflect.Type) (map[string]reflect.Type, []string) {
	fields, required := map[string]reflect.Type{}, []string{}
	for _, field := range reflect.VisibleFields(typ) {
		name, options, _ := strings.Cut(field.Tag.Get("json"), ",")
		if field.Anonymous || name == "" {
			continue
		}
		fields[name] = field.Type
		if options != "omitempty" {
			required = append(required, name)
		}
	}
	return fields, required
}

// sortedStrings returns a sorted copy.
func sortedStrings(values []string) []string {
	out := append([]string{}, values...)
	sort.Strings(out)
	return out
}
