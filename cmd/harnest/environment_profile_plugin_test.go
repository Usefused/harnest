// Tests that plugin frameworks install through their own package rather than Harnest extras.

package main

import (
	"slices"
	"testing"

	"harnest.dev/harnest/engine"
)

func TestPluginFrameworkInstallsItsPackageInsteadOfHarnestExtras(t *testing.T) {
	if got := frameworkWheelExtras("adk", true); !slices.Equal(got, []string{"adk", "adk-mcp"}) {
		t.Fatalf("default extras = %v", got)
	}
	if got := frameworkWheelExtras("crewai", true); len(got) != 0 {
		t.Fatalf("plugin extras = %v, want none", got)
	}
	if got := harnestRequirement(nil, "file:///wheel.whl"); got != "harnest @ file:///wheel.whl" {
		t.Fatalf("bare requirement = %q", got)
	}
	if got := harnestRequirement([]string{"adk", "test"}, ""); got != "harnest[adk,test]" {
		t.Fatalf("extras requirement = %q", got)
	}
	plugin := engine.AgentFramework{Name: "crewai", Package: "harnest-crewai>=0.1,<1"}
	if got := frameworkPackageRequirements(plugin); !slices.Equal(got, []string{"harnest-crewai>=0.1,<1"}) {
		t.Fatalf("plugin package requirements = %v", got)
	}
	owned, err := compilerOwnedDistributions(plugin)
	if err != nil {
		t.Fatal(err)
	}
	if _, ok := owned["harnest-crewai"]; !ok {
		t.Fatal("the plugin adapter package must be compiler-owned so projects cannot pin a second copy")
	}
	if _, err := compilerOwnedDistributions(engine.AgentFramework{Name: "crewai"}); err == nil {
		t.Fatal("a plugin framework without a package must be rejected")
	}
}
