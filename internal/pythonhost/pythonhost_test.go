// Verifies which interpreters are accepted and which one is chosen.
package pythonhost

import (
	"fmt"
	"os"
	"path/filepath"
	"runtime"
	"strings"
	"testing"
)

// fakePython writes a command that only knows its version.
func fakePython(t *testing.T, dir, name, output string) string {
	t.Helper()
	path := filepath.Join(dir, name)
	if err := os.WriteFile(path, []byte(fmt.Sprintf("#!/bin/sh\necho '%s'\n", output)), 0o755); err != nil {
		t.Fatal(err)
	}
	return path
}

// TestCheckVersion covers the boundary, later releases and output that names no version.
func TestCheckVersion(t *testing.T) {
	for output, supported := range map[string]bool{
		"Python 3.9.6": false, "Python 3.12.11": false, "Python 2.7.18": false,
		"Python 3.13.0": true, "Python 3.13.0rc1+": true, "Python 3.14.2": true, "Python 4.0.0": true, "custom build": true, "": true,
	} {
		err := checkVersion("/usr/bin/python3", output)
		if (err == nil) != supported {
			t.Errorf("%q: %v", output, err)
		}
		if err != nil && (!strings.Contains(err.Error(), "Python 3.13 or newer") || !strings.Contains(err.Error(), output)) {
			t.Errorf("the message must name both versions: %v", err)
		}
	}
}

// TestFindSkipsAnOldPython covers a system python3 next to a newer release, and one alone.
func TestFindSkipsAnOldPython(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("the fake interpreters are shell scripts")
	}
	dir := t.TempDir()
	t.Setenv("PATH", dir)
	if _, err := Find(); err == nil || !strings.Contains(err.Error(), "no Python interpreter") {
		t.Fatalf("got %v", err)
	}
	fakePython(t, dir, "python3", "Python 3.9.6")
	if _, err := Find(); err == nil || !strings.Contains(err.Error(), "3.9.6") {
		t.Fatalf("got %v", err)
	}
	want := fakePython(t, dir, "python3.13", "Python 3.13.1")
	if got, err := Find(); err != nil || got != want {
		t.Fatalf("got %q, %v", got, err)
	}
}
