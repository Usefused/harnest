// Go-side registration of the harnest-loop engine, kept apart from the Python-generated catalogue.
//
// The Python catalogue in frameworks.json only describes Python frameworks (adk, langgraph and
// plugins). The loop engine is selected solely by an explicit spec.framework.name of "harnest",
// so it is registered here in Go and never appears in Python-owned metadata or in Choices().
package frameworks

import "fmt"

// LoopName is the spec.framework.name that opts a project into the Go harnest-loop engine (beta).
const LoopName = "harnest"

// IsLoop reports whether name explicitly selects the harnest-loop engine.
func IsLoop(name string) bool {
	// Exact match only: an empty name keeps resolving to the Python default.
	return name == LoopName
}

// ValidateEngineSelection validates a config.yaml framework selection for either engine.
// The loop engine is built in and takes no adapter package; every other name keeps the
// Python-engine rules implemented by ValidateSelection.
func ValidateEngineSelection(name, pkg string) error {
	// The loop engine ships inside the loop binary, so a plugin package cannot apply to it.
	if IsLoop(name) {
		if pkg != "" {
			return fmt.Errorf("spec.framework.package is only for framework plugins; %s is built in", LoopName)
		}
		return nil
	}
	return ValidateSelection(name, pkg)
}
