// Tests validation of spec.units process settings and custom protocol programs.
package engine

import (
	"strings"
	"testing"
)

// TestCompiledUnitSettingsAreBounded ensures mode, timeout, concurrency, and built-in language rules fail closed.
func TestCompiledUnitSettingsAreBounded(t *testing.T) {
	valid := []CompiledUnitProcess{{}, {Mode: "exec"}, {Mode: "serve", TimeoutSeconds: 3600, MaxConcurrency: 256}}
	for _, settings := range valid {
		units := CompiledUnits{"go": settings, "node": settings}
		// Accept valid defaults and boundary settings for built-in languages.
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
		// Require error messages to identify the invalid setting field.
		if err == nil || !strings.Contains(err.Error(), field) {
			t.Errorf("%s: expected an error naming the field, got %v", field, err)
		}
	}
	// Reject unknown unit languages that do not supply an explicit artifact.
	if err := validateCompiledUnits("agent", CompiledUnits{"unsupported": {}}); err == nil {
		t.Fatal("unregistered language accepted")
	}
	nodeErr := validateCompiledUnits("agent", CompiledUnits{"node": {Mode: "daemon"}})
	// Confirm node process errors preserve the full field path.
	if nodeErr == nil || !strings.Contains(nodeErr.Error(), "spec.units.node.mode") {
		t.Fatalf("node settings: %v", nodeErr)
	}
	// Allow omitting spec.units entirely.
	if err := validateCompiledUnits("agent", nil); err != nil {
		t.Fatalf("absent units block: %v", err)
	}
}

// TestUserSuppliedUnitProgram validates custom build/command/suffix settings for protocol programs.
func TestUserSuppliedUnitProgram(t *testing.T) {
	java := CompiledUnitProcess{
		Build: []string{"./gradlew", "shadowJar"}, Artifact: "build/libs/tools.jar",
		Command: []string{"java", "-jar", "{artifact}"}, Mode: "serve",
	}
	// Accept well-formed custom language unit specs.
	if err := validateCompiledUnits("agent", CompiledUnits{"java": java, "rust": {Artifact: "bin/worker", Suffixes: []string{".rs"}}}); err != nil {
		t.Fatal(err)
	}
	for _, invalid := range []CompiledUnitProcess{
		{Artifact: "../worker"}, {Artifact: "/worker"}, {Artifact: "bin/worker", Command: []string{"java"}},
		{Artifact: "app.jar", Suffixes: []string{".go"}}, {Build: []string{"make"}},
	} {
		// Reject unsafe paths, missing {artifact}, colliding suffixes, and build commands without an artifact.
		if err := validateCompiledUnits("agent", CompiledUnits{"java": invalid}); err == nil {
			t.Errorf("accepted invalid program: %#v", invalid)
		}
	}
}
