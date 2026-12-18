package frameworks

import (
	"encoding/json"
	"os"
	"path/filepath"
	"reflect"
	"slices"
	"strings"
	"testing"
)

// readSourceJSON decodes one Python-owned metadata file from the source tree.
func readSourceJSON(t *testing.T, value any, parts ...string) {
	t.Helper()
	data, err := os.ReadFile(filepath.Join(append([]string{"..", "..", "src"}, parts...)...))
	if err != nil {
		t.Fatalf("read %s: %v", filepath.Join(parts...), err)
	}
	if err := json.Unmarshal(data, value); err != nil {
		t.Fatalf("decode %s: %v", filepath.Join(parts...), err)
	}
}

// The embedded catalogue is generated from the Python sources; this fails when
// it is stale (run python scripts/framework_catalogue.py).
func TestEmbeddedCatalogueMatchesPythonSources(t *testing.T) {
	var release struct {
		DefaultFramework          string   `json:"default_framework"`
		SharedRuntimeRequirements []string `json:"shared_runtime_requirements"`
		DefaultAdapters           []string `json:"default_adapters"`
	}
	readSourceJSON(t, &release, "harnest", "frameworks", "frameworks.json")
	if release.DefaultFramework != metadata.DefaultFramework ||
		!slices.Equal(release.SharedRuntimeRequirements, metadata.SharedRuntimeRequirements) ||
		len(release.DefaultAdapters) != len(metadata.Frameworks) {
		t.Fatal("internal/frameworks/frameworks.json is stale; run python scripts/framework_catalogue.py")
	}
	for index, adapter := range release.DefaultAdapters {
		module, _, _ := strings.Cut(adapter, ":")
		parts := strings.Split(module, ".")
		var declared Framework
		readSourceJSON(t, &declared, append(parts[:len(parts)-1], "framework.json")...)
		if !reflect.DeepEqual(declared, metadata.Frameworks[index]) {
			t.Fatalf("catalogue entry %d differs from %s framework.json; run python scripts/framework_catalogue.py", index, module)
		}
	}
}

func TestValidateSelectionSeparatesDefaultsFromPlugins(t *testing.T) {
	cases := []struct {
		name, pkg string
		ok        bool
	}{
		{"adk", "", true},
		{"adk", "harnest-adk>=1", false},
		{"crewai", "harnest-crewai>=0.1,<1", true},
		{"crewai", "", false},
		{"crewai", "--index-url=https://example.test", false},
		{"crewai", "harnest-crewai\n--pre", false},
		{"CrewAI", "harnest-crewai", false},
	}
	for _, item := range cases {
		err := ValidateSelection(item.name, item.pkg)
		if (err == nil) != item.ok {
			t.Errorf("ValidateSelection(%q, %q) = %v, want ok=%v", item.name, item.pkg, err, item.ok)
		}
	}
	if IsPlugin("adk") || !IsPlugin("crewai") {
		t.Fatal("IsPlugin must be true only outside the default catalogue")
	}
}

func TestRegistryExposesBothBuiltInFrameworks(t *testing.T) {
	if got := Choices(); got != "adk or langgraph" {
		t.Fatalf("Choices() = %q", got)
	}
	adk, ok := Lookup("adk")
	if !ok || adk.Distribution != "google-adk" || !adk.Supports(RootAgentSubagents) {
		t.Fatalf("unexpected adk metadata: %+v", adk)
	}
	langgraph, ok := Lookup("langgraph")
	if !ok || langgraph.Supports(RootAgentSubagents) || !langgraph.Supports(Evals) {
		t.Fatalf("unexpected langgraph metadata: %+v", langgraph)
	}
	if Known("unknown") {
		t.Fatal("unknown framework must not be registered")
	}
}

func TestDefaultIsARegisteredFramework(t *testing.T) {
	if !Known(Default()) {
		t.Fatalf("Default() = %q is not registered", Default())
	}
}

// TestRuntimeRequirementsOmitOptionalStoreDrivers confirms store drivers stay opt-in extras.
func TestRuntimeRequirementsOmitOptionalStoreDrivers(t *testing.T) {
	adk, _ := Lookup("adk")
	got := adk.RuntimeRequirements()
	want := []string{"google-adk>=2.8,<3"}
	if len(got) != len(want) {
		t.Fatalf("RuntimeRequirements() = %v", got)
	}
	for index := range want {
		if got[index] != want[index] {
			t.Fatalf("RuntimeRequirements() = %v, want %v", got, want)
		}
	}
}
