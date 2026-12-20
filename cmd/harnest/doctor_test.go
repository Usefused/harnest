// Tests `harnest doctor` checks for the pure-Go Harnest loop runtime and optional host unit interpreters.
package main

import (
	"bytes"
	"path/filepath"
	"strings"
	"testing"
)

// TestDoctorReportsNativeLoopEnvironment verifies doctor succeeds cleanly without Python when no .py units exist.
func TestDoctorReportsNativeLoopEnvironment(t *testing.T) {
	project := filepath.Join(t.TempDir(), "native-agent")
	if err := createMinimalNativeScaffold(project, "native-agent"); err != nil {
		t.Fatal(err)
	}
	stdout, _, err := executeForTest(t, defaultSystem(), "doctor", project)
	if err != nil {
		t.Fatalf("doctor failed on clean native agent: %v\noutput:\n%s", err, stdout)
	}
	for _, want := range []string{"[ok] Go CLI: harnest", "[ok] Framework: harnest", "[ok] Embedded Go unit SDK", "[ok] Embedded Node unit SDK", "[ok] Embedded Python unit SDK", "[ok] Agent IR: valid declarative bundle", "not required"} {
		if !strings.Contains(stdout, want) {
			t.Fatalf("expected %q in doctor output:\n%s", want, stdout)
		}
	}
}

// TestDoctorChecksOptionalPythonOnlyForPythonUnits confirms Python on PATH is required only when .py units exist.
func TestDoctorChecksOptionalPythonOnlyForPythonUnits(t *testing.T) {
	project := filepath.Join(t.TempDir(), "py-unit-agent")
	if err := createMinimalNativeScaffold(project, "py-unit-agent"); err != nil {
		t.Fatal(err)
	}
	writeTestFile(t, project, "tools/lookup.py", "def lookup(q: str) -> str:\n    return q\n")
	sys := defaultSystem()
	sys.lookPath = func(name string) (string, error) {
		if name == "go" {
			return "/usr/bin/go", nil
		}
		return "", &missingBinErr{name}
	}
	var out bytes.Buffer
	app := &application{system: sys, version: "0.5.0"}
	if problems := app.checkDoctorLoopProject(project, &out); problems == 0 {
		t.Fatalf("expected missing python warning/failure when tools/*.py exists, got output:\n%s", out.String())
	}
	if !strings.Contains(out.String(), "Python unit runtime") {
		t.Fatalf("expected Python unit runtime diagnostic, got:\n%s", out.String())
	}
}

type missingBinErr struct{ name string }

// Error formats a missing executable lookup error for tests.
func (e *missingBinErr) Error() string { return "not found: " + e.name }
