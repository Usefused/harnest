// Tests the built-in Harnest loop framework identity and validation rules.
package frameworks

import "testing"

// TestValidateEngineSelection verifies omitted and "harnest" selections succeed while legacy Python frameworks fail clearly.
func TestValidateEngineSelection(t *testing.T) {
	// Accept empty (default) and explicit "harnest" without a package requirement.
	for _, name := range []string{"", LoopName} {
		if !IsLoop(name) {
			t.Fatalf("expected IsLoop(%q) to be true", name)
		}
		if err := ValidateEngineSelection(name, ""); err != nil {
			t.Fatalf("unexpected error for %q: %v", name, err)
		}
	}
	// Reject adapter packages on the built-in loop engine.
	if err := ValidateEngineSelection(LoopName, "harnest-adk>=0.5"); err == nil {
		t.Fatal("expected package rejection for built-in loop framework")
	}
	// Reject removed Python frameworks with clear guidance.
	for _, name := range []string{"adk", "langgraph", "crewai"} {
		if IsLoop(name) {
			t.Fatalf("expected IsLoop(%q) to be false", name)
		}
		if err := ValidateEngineSelection(name, ""); err == nil {
			t.Fatalf("expected error for unsupported framework %q", name)
		}
	}
}
