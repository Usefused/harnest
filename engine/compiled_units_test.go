// Tests for compiled-unit (Go) task and cron sources and spec.units settings.

package engine

import (
	"strings"
	"testing"
)

func TestCompiledTaskAndCronSourcesAcceptGoFiles(t *testing.T) {
	accepted := []CompiledTask{
		{Name: "harnest.app.tasks.send_receipt", Source: "tasks/send_receipt.go"},
		{Name: "harnest.app.tasks.cron.nightly", Source: "cron/nightly.go"},
		{Name: "harnest.app.tasks.cron.nightly", Source: "cron/nightly.py"},
		{Name: "harnest.app.tasks.notify", Source: "tasks/notify.ts"},
		{Name: "harnest.app.tasks.cron.digest", Source: "cron/digest.js"},
	}
	for _, task := range accepted {
		if !validCompiledTaskSource(task) {
			t.Errorf("rejected %s from %s", task.Name, task.Source)
		}
	}
	rejected := []CompiledTask{
		{Name: "harnest.app.tasks.send_receipt", Source: "tasks/send_receipt.rs"},
		{Name: "harnest.app.tasks.cron.nightly", Source: "cron/other.go"},
		{Name: "harnest.app.tasks.cron.nightly", Source: "cron/nightly.go.py"},
	}
	for _, task := range rejected {
		if validCompiledTaskSource(task) {
			t.Errorf("accepted %s from %s", task.Name, task.Source)
		}
	}
	cron := CompiledCron{Name: "harnest.app.cron.nightly", Source: "cron/nightly.go"}
	if err := validateCompiledCronIdentity("app", cron); err != nil {
		t.Fatalf("Go cron identity: %v", err)
	}
}

func TestCompiledUnitSettingsAreBounded(t *testing.T) {
	valid := []CompiledUnitProcess{{}, {Mode: "exec"}, {Mode: "serve", TimeoutSeconds: 3600, MaxConcurrency: 256}}
	for _, settings := range valid {
		units := CompiledUnits{"go": settings, "node": settings}
		if err := validateCompiledUnits("agent", units); err != nil {
			t.Errorf("rejected %+v: %v", settings, err)
		}
	}
	invalid := map[string]CompiledUnitProcess{
		"mode":           {Mode: "daemon"},
		"timeoutSeconds": {TimeoutSeconds: 3601},
		"maxConcurrency": {MaxConcurrency: 257},
	}
	for field, settings := range invalid {
		units := CompiledUnits{"go": settings}
		err := validateCompiledUnits("agent", units)
		if err == nil || !strings.Contains(err.Error(), field) {
			t.Errorf("%s: expected an error naming the field, got %v", field, err)
		}
	}
	if err := validateCompiledUnits("agent", CompiledUnits{"unsupported": {}}); err == nil {
		t.Fatal("unregistered language accepted")
	}
	nodeErr := validateCompiledUnits("agent", CompiledUnits{"node": {Mode: "daemon"}})
	if nodeErr == nil || !strings.Contains(nodeErr.Error(), "spec.units.node.mode") {
		t.Fatalf("node settings: %v", nodeErr)
	}
	if err := validateCompiledUnits("agent", nil); err != nil {
		t.Fatalf("absent units block: %v", err)
	}
}

func TestUserSuppliedUnitProgram(t *testing.T) {
	java := CompiledUnitProcess{
		Build: []string{"./gradlew", "shadowJar"}, Artifact: "build/libs/tools.jar",
		Command: []string{"java", "-jar", "{artifact}"}, Mode: "serve",
	}
	if err := validateCompiledUnits("agent", CompiledUnits{"java": java, "rust": {Artifact: "bin/worker", Suffixes: []string{".rs"}}}); err != nil {
		t.Fatal(err)
	}
	for _, invalid := range []CompiledUnitProcess{
		{Artifact: "../worker"}, {Artifact: "/worker"}, {Artifact: "bin/worker", Command: []string{"java"}},
		{Artifact: "app.jar", Suffixes: []string{".go"}}, {Build: []string{"make"}},
	} {
		if err := validateCompiledUnits("agent", CompiledUnits{"java": invalid}); err == nil {
			t.Errorf("accepted invalid program: %#v", invalid)
		}
	}
	cron := CompiledCron{Name: "harnest.app.cron.nightly", Source: "cron/nightly.unit"}
	if err := validateCompiledCronIdentity("app", cron); err != nil {
		t.Fatal(err)
	}
}

// TestGeneratedHookUnitDeclarationValidation verifies compiled hooks/*.unit pass Go source validation.
func TestGeneratedHookUnitDeclarationValidation(t *testing.T) {
	accepted := []string{"tools/quote.unit", "tasks/receipt.unit", "cron/daily.unit", "hooks/before_prompt.unit"}
	for _, relative := range accepted {
		if !generatedUnitDeclaration.MatchString(relative) {
			t.Errorf("generatedUnitDeclaration rejected valid path %q", relative)
		}
	}
	rejected := []string{"hooks/_private.unit", "hooks/BadName.unit", "other/before_prompt.unit", "hooks/nested/a.unit"}
	for _, relative := range rejected {
		if generatedUnitDeclaration.MatchString(relative) {
			t.Errorf("generatedUnitDeclaration accepted invalid path %q", relative)
		}
	}
}
