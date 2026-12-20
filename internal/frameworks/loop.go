// Package frameworks owns the single built-in Harnest loop engine identity.
//
// Legacy Python frameworks (ADK, LangGraph, and plugins) live in the separate
// harnest-python branch; this CLI compiles and executes native Harnest loop bundles.
package frameworks

import "fmt"

// LoopName is the canonical spec.framework.name for the built-in Go Harnest loop engine.
const LoopName = "harnest"

// Default returns the built-in Harnest loop engine name.
func Default() string {
	return LoopName
}

// IsLoop reports whether name selects the built-in Harnest loop engine (empty defaults to harnest).
func IsLoop(name string) bool {
	// Empty framework names default to the native loop engine in this Go-only CLI.
	return name == "" || name == LoopName
}

// ValidateEngineSelection ensures config.yaml selects only the built-in Harnest loop engine without adapter packages.
func ValidateEngineSelection(name, pkg string) error {
	// Reject external framework names so users are clearly directed to harnest-python if they need legacy Python adapters.
	if !IsLoop(name) {
		return fmt.Errorf("unsupported framework %q: this CLI runs the native %q loop engine (for ADK/LangGraph, use the harnest-python branch)", name, LoopName)
	}
	// Reject plugin adapter packages because the native loop engine is built into the CLI binary.
	if pkg != "" {
		return fmt.Errorf("spec.framework.package is not supported for built-in framework %q", LoopName)
	}
	return nil
}
