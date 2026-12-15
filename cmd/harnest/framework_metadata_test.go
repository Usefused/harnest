// Tests that plugin framework metadata recorded in harnest.lock drives add and doctor.

package main

import (
	"os"
	"path/filepath"
	"strings"
	"testing"

	"harnest.dev/harnest/internal/frameworks"
)

const pluginLockFramework = `framework:
  name: crewai
  distribution: crewai
  version: 0.9.1
  plugin:
    display_name: CrewAI
    capabilities: [evals, root-agent-subagents]
    doctor_modules:
      - {module: crewai, distribution: crewai}
`

// pluginAgent scaffolds a managed agent that selects the crewai plugin framework.
// When lock is non-empty it is appended to the scaffold's harnest.lock.
func pluginAgent(t *testing.T, lock string) string {
	t.Helper()
	directory := filepath.Join(t.TempDir(), "plugin-agent")
	if err := createScaffold(directory, "plugin-agent"); err != nil {
		t.Fatal(err)
	}
	configPath := filepath.Join(directory, "config.yaml")
	config := strings.Replace(
		string(mustReadTestFile(t, configPath)),
		"    name: "+frameworks.Default()+"\n",
		"    name: crewai\n    package: harnest-crewai>=0.1,<1\n", 1,
	)
	mustWriteEnvironmentFixture(t, configPath, config)
	if lock != "" {
		lockPath := filepath.Join(directory, "harnest.lock")
		mustWriteEnvironmentFixture(t, lockPath, string(mustReadTestFile(t, lockPath))+lock)
	}
	return directory
}

func TestPluginMetadataComesFromTheLockAfterEnvSync(t *testing.T) {
	missing := pluginAgent(t, "")
	bundle, err := loadAgentBundle(missing)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := frameworkMetadataForBundle(bundle); err == nil || !strings.Contains(err.Error(), "harnest env sync") {
		t.Fatalf("expected an env sync hint, got %v", err)
	}
	if _, err := doctorFrameworkModules([]string{missing}, "crewai"); err == nil {
		t.Fatal("doctor must report a plugin without recorded metadata")
	}
}

func TestRecordedPluginMetadataDrivesCapabilitiesAndDoctor(t *testing.T) {
	recorded := pluginAgent(t, pluginLockFramework)
	bundle, err := loadAgentBundle(recorded)
	if err != nil {
		t.Fatal(err)
	}
	selected, err := frameworkMetadataForBundle(bundle)
	if err != nil {
		t.Fatal(err)
	}
	if selected.DisplayName != "CrewAI" || !selected.Supports(frameworks.RootAgentSubagents) || selected.Supports(frameworks.Graphs) {
		t.Fatalf("unexpected plugin metadata: %+v", selected)
	}
	modules, err := doctorFrameworkModules([]string{recorded}, "crewai")
	if err != nil || len(modules) != 1 || modules[0].Module != "crewai" {
		t.Fatalf("doctor modules = %v, %v", modules, err)
	}
	if got := doctorModulesArgument(modules); got != `[{"module":"crewai","distribution":"crewai"}]` {
		t.Fatalf("doctor argument = %s", got)
	}
}

func TestAddUsesRecordedPluginCapabilities(t *testing.T) {
	missing := pluginAgent(t, "")
	if _, _, err := executeForTest(
		t, defaultSystem(), "add", "subagent", "researcher", "--project", missing,
	); err == nil || !strings.Contains(err.Error(), "harnest env sync") {
		t.Fatalf("expected env sync hint before capabilities are known, got %v", err)
	}
	recorded := pluginAgent(t, pluginLockFramework)
	if _, _, err := executeForTest(
		t, defaultSystem(), "add", "subagent", "researcher", "--project", recorded,
	); err != nil {
		t.Fatalf("a plugin declaring root-agent-subagents must accept subagents: %v", err)
	}
	if _, err := os.Stat(filepath.Join(recorded, "subagents", "researcher.py")); err != nil {
		t.Fatal(err)
	}
	// Capabilities that do not gate a scaffold never need the lock.
	if _, _, err := executeForTest(t, defaultSystem(), "add", "tool", "lookup", "--project", missing); err != nil {
		t.Fatalf("ungated scaffolds must work before env sync: %v", err)
	}
}

func TestLockedPluginMetadataIsValidated(t *testing.T) {
	header := "apiVersion: harnest.dev/v1alpha1\nkind: ProjectLock\nprojectSchema: 6\n"
	if _, err := parseFrameworkPin([]byte(header + pluginLockFramework)); err != nil {
		t.Fatalf("valid plugin pin rejected: %v", err)
	}
	for name, lock := range map[string]string{
		"default with plugin metadata": "framework: {name: langgraph, distribution: langgraph, version: 1.2.11, plugin: {display_name: X, capabilities: [], doctor_modules: []}}",
		"module injection":             "framework: {name: crewai, distribution: crewai, version: 0.9.1, plugin: {display_name: X, capabilities: [], doctor_modules: [{module: 'os; rm', distribution: crewai}]}}",
		"capability shape":             "framework: {name: crewai, distribution: crewai, version: 0.9.1, plugin: {display_name: X, capabilities: ['Evals!'], doctor_modules: []}}",
		"empty display name":           "framework: {name: crewai, distribution: crewai, version: 0.9.1, plugin: {display_name: '', capabilities: [], doctor_modules: []}}",
	} {
		if _, err := parseFrameworkPin([]byte(header + lock)); err == nil {
			t.Errorf("%s: accepted %s", name, lock)
		}
	}
}
