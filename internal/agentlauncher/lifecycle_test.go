// Verifies that lifecycle features bring what they need and leave the rest out.
package agentlauncher

import (
	"go/parser"
	"go/token"
	"strings"
	"testing"

	"harnest.dev/harnest/internal/agentir"
)

// TestPlanLinksOnlyDeclaredFeatures checks one feature with its model protocol and scheduler.
func TestPlanLinksOnlyDeclaredFeatures(t *testing.T) {
	doc := &agentir.Document{
		Agents: map[string]agentir.AgentSpec{"main": {Model: "one"}},
		Models: map[string]agentir.ModelSpec{"one": {APIStyle: "responses"}, "small": {APIStyle: "chat_completions"}},
	}
	if p := ForDocument(doc); p["Lifecycle"] || p["Work"] || p["ChatCompletions"] || p["DecisionModel"] {
		t.Fatalf("a project without features links %v", p)
	}
	doc.Runtime.ModelRoles = &agentir.ModelRolesSpec{Small: "small"}
	doc.Runtime.Features = map[string]agentir.FeatureSpec{agentir.FeatureMemory: {}}
	p := ForDocument(doc)
	for _, name := range []string{"Lifecycle", "Memory", "Work", "ChatCompletions"} {
		if !p[name] {
			t.Errorf("missing %s", name)
		}
	}
	for _, name := range []string{"Compaction", "EvalsImprovement", "SkillsImprovement", "DecisionModel", "Skills", "OnlineEval"} {
		if p[name] {
			t.Errorf("%s is linked without being used", name)
		}
	}
}

// TestPlanDefinesEveryFlag checks that the generated file replaces every constant of the normal build.
func TestPlanDefinesEveryFlag(t *testing.T) {
	generated := string(ForDocument(&agentir.Document{}).source())
	file, err := parser.ParseFile(token.NewFileSet(), "../nativefeatures/defaults.go", nil, 0)
	if err != nil {
		t.Fatal(err)
	}
	for name := range file.Scope.Objects {
		if !strings.Contains(generated, "const "+name+" = ") {
			t.Errorf("a slim build does not define %s", name)
		}
	}
}
