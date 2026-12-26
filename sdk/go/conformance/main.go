// Command conformance serves the protocol conformance units so the shared
// fixtures in sdk/protocol/conformance can run against the Go library.
package main

import (
	"os"

	"github.com/usefused/harnest/sdk/go/conformance/units"
	"github.com/usefused/harnest/sdk/go/unit"
)

// fixtureApp is the fixed app description that describe.app returns when
// HARNEST_CONFORMANCE_APP=fixture; it must match app_cases.json.
func fixtureApp() (any, error) {
	return map[string]any{
		"apiVersion": "harnest.dev/ir/v1",
		"metadata":   map[string]any{"name": "conformance_app"},
		"entrypoint": map[string]any{"kind": "agent", "id": "root"},
		"models":     map[string]any{"default": map[string]any{"provider": "openai", "model": "gpt-4o", "apiKeyEnv": "OPENAI_API_KEY", "apiStyle": "chat_completions"}},
		"agents":     map[string]any{"root": map[string]any{"name": "root", "model": "default", "tools": []string{"echo"}}},
		"capabilities": map[string]any{
			"phases": []string{"before_model"}, "modelLifecycles": []string{}, "sessionStore": false,
			"protectedStateKeys": []string{}, "assetStore": false, "memoryStore": false, "durabilityStore": false,
			"customStores": []string{}, "credentialProvider": false, "skillSources": []string{}, "httpRoutes": []string{},
			"outputPolicy": nil, "feedbackConfig": nil, "telemetryExporter": false, "resources": []string{}, "sandboxProviders": []string{},
		},
	}, nil
}

// main serves the conformance units, adding the fixture app provider on request.
func main() {
	var options []unit.Option
	// Only the provider suite opts in; the default suite proves unit-only workers report app: null.
	if os.Getenv("HARNEST_CONFORMANCE_APP") == "fixture" {
		options = append(options, unit.WithAppDescription(fixtureApp))
	}
	unit.RunWith(options, units.All()...)
}
