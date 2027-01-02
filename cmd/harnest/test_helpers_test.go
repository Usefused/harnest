// Shared test helpers for reading files, scaffolding native loop agents, and asserting files in cmd/harnest tests.
package main

import (
	"os"
	"path/filepath"
	"strings"
	"testing"
)

// mustReadTestFile reads path or fails the test immediately.
func mustReadTestFile(t *testing.T, path string) []byte {
	t.Helper()
	data, err := os.ReadFile(path)
	if err != nil {
		t.Fatalf("read %s: %v", path, err)
	}
	return data
}

// createScaffold writes a guided native Harnest loop agent fixture into directory.
func createScaffold(directory, name string) error {
	return createNativeStarterScaffoldWithLanguage(directory, name, "", scaffoldGuidedProfile)
}

// createMinimalNativeScaffold writes a minimal native Harnest loop agent fixture into directory.
func createMinimalNativeScaffold(directory, name string) error {
	return createNativeStarterScaffoldWithLanguage(directory, name, "", scaffoldMinimalProfile)
}

// writeTestFile writes content to dir/rel, creating parent directories as needed.
func writeTestFile(t *testing.T, dir, rel, content string) string {
	t.Helper()
	full := filepath.Join(dir, filepath.FromSlash(rel))
	if err := os.MkdirAll(filepath.Dir(full), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(full, []byte(content), 0o644); err != nil {
		t.Fatal(err)
	}
	return full
}

// assertFilesExist fails if any relative path does not exist inside root.
func assertFilesExist(t *testing.T, root string, paths []string) {
	t.Helper()
	for _, rel := range paths {
		if _, err := os.Stat(filepath.Join(root, filepath.FromSlash(rel))); err != nil {
			t.Fatalf("expected %s inside %s: %v", rel, root, err)
		}
	}
}

// assertFilesContain fails unless every file in expected exists inside root and contains its required substring.
func assertFilesContain(t *testing.T, root string, expected map[string]string) {
	t.Helper()
	for rel, needle := range expected {
		data := string(mustReadTestFile(t, filepath.Join(root, filepath.FromSlash(rel))))
		if !strings.Contains(data, needle) {
			t.Fatalf("expected %s to contain %q, got:\n%s", rel, needle, data)
		}
	}
}

// writeExecutable writes an executable script to path for CLI subprocess tests.
func writeExecutable(t *testing.T, path, contents string) {
	t.Helper()
	if err := os.MkdirAll(filepath.Dir(path), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(path, []byte(contents), 0o755); err != nil {
		t.Fatal(err)
	}
}
