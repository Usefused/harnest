// Package agentir tests opt-in validation for private handlers and scheduled agent turns.
package agentir

import "testing"

// TestDynamicCronTaskNames keeps direct task references unambiguous alongside optional aliases.
func TestDynamicCronTaskNames(t *testing.T) {
	task, other := "report", "other"
	doc := &Document{Tasks: map[string]TaskSpec{task: {}, other: {}}, Crons: map[string]CronSpec{}}
	doc.Crons[task] = CronSpec{Name: task, Dynamic: true, Task: &other}
	// Resolving a task object to its ID must never schedule a different task.
	if err := validateCronsDeep(doc); err == nil {
		t.Fatal("accepted a conflicting alias")
	}
	doc.Crons[task] = CronSpec{Name: task, Dynamic: true, Task: &task, AgentManaged: true}
	// An explicit model opt-in may reuse the same ID for the very same handler.
	if err := validateCronsDeep(doc); err != nil {
		t.Fatal(err)
	}
}

// TestDynamicCronValidation rejects implicit authority or ambiguous execution targets.
func TestDynamicCronValidation(t *testing.T) {
	doc := &Document{Entrypoint: Entrypoint{Kind: "agent", ID: "main"}, Tasks: map[string]TaskSpec{"digest": {Name: "digest"}}}
	task := "digest"
	one := 1
	for _, spec := range []CronSpec{
		{Dynamic: true, Task: &task}, {Dynamic: true, AgentManaged: true, AgentTurn: true}, {Schedule: "0 9 * * *", Task: &task},
	} {
		spec.Name = "approved"
		// Only explicitly opted-in declarations should validate.
		if err := validateCronSpec(doc, spec.Name, spec); err != nil {
			t.Fatal(err)
		}
	}
	for _, spec := range []CronSpec{
		{Task: &task}, {AgentManaged: true, Schedule: "0 9 * * *", Task: &task},
		{Dynamic: true, Task: &task, Schedule: "0 9 * * *"}, {Dynamic: true},
		{Dynamic: true, AgentTurn: true, Task: &task}, {Dynamic: true, AgentTurn: true, MaxRetries: &one},
		{Dynamic: true, Runtime: &ToolRuntimeSpec{Kind: "native_go"}, Task: &task},
	} {
		spec.Name = "invalid"
		// Fail during loading, before any tool becomes visible to the model.
		if err := validateCronSpec(doc, spec.Name, spec); err == nil {
			t.Fatalf("accepted %+v", spec)
		}
	}
}
