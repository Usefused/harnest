// Package unitpy embeds the stdlib-only Fused Python unit SDK sources for release binaries.
package unitpy

import (
	"io/fs"
	"os"
	"path/filepath"
	"strings"
	"testing"
)

// TestEmbeddedFilesExcludeBytecode verifies only .py source files are embedded.
func TestEmbeddedFilesExcludeBytecode(t *testing.T) {
	expected := map[string]bool{
		"__init__.py": false,
		"__main__.py": false,
		"describe.py": false,
		"loader.py":   false,
		"protocol.py": false,
	}
	err := fs.WalkDir(Files, ".", func(path string, d fs.DirEntry, walkErr error) error {
		if walkErr != nil {
			return walkErr
		}
		// Reject bytecode directories or compiled Python artifacts.
		if strings.Contains(path, "__pycache__") || strings.HasSuffix(path, ".pyc") {
			t.Fatalf("unexpected bytecode artifact embedded: %s", path)
		}
		if d.IsDir() {
			return nil
		}
		if _, ok := expected[path]; ok {
			expected[path] = true
		}
		return nil
	})
	if err != nil {
		t.Fatalf("walk embedded files: %v", err)
	}
	for name, seen := range expected {
		// Fail if any required SDK module was skipped by embed globbing.
		if !seen {
			t.Fatalf("expected embedded file %s is missing", name)
		}
	}
}

// TestExtractTo writes the embedded Python unit package to disk and verifies byte equality.
func TestExtractTo(t *testing.T) {
	// Guard against empty destination paths.
	if err := ExtractTo("   "); err == nil {
		t.Fatalf("expected error for empty destination directory")
	}

	dst := filepath.Join(t.TempDir(), "unit")
	if err := ExtractTo(dst); err != nil {
		t.Fatalf("ExtractTo failed: %v", err)
	}
	for _, name := range []string{"__init__.py", "__main__.py", "describe.py", "loader.py", "protocol.py"} {
		want, err := Files.ReadFile(name)
		if err != nil {
			t.Fatalf("read embedded %s: %v", name, err)
		}
		got, err := os.ReadFile(filepath.Join(dst, name))
		if err != nil {
			t.Fatalf("read extracted %s: %v", name, err)
		}
		// Confirm extracted bytes match embedded source contents verbatim.
		if string(got) != string(want) {
			t.Fatalf("extracted %s contents mismatch", name)
		}
	}
	if _, err := os.Stat(filepath.Join(dst, "__pycache__")); !os.IsNotExist(err) {
		t.Fatalf("expected no __pycache__ in extracted directory, got err=%v", err)
	}
}
