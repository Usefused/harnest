// Tests that the embedded harnest Python package keeps the harnest/sdk layout and extracts without bytecode.
package harnestpy

import (
	"io/fs"
	"os"
	"path/filepath"
	"strings"
	"testing"
)

// sdkModules lists the harnest/sdk modules every worker and inspector needs.
var sdkModules = []string{"sdk/__init__.py", "sdk/__main__.py", "sdk/describe.py", "sdk/loader.py", "sdk/protocol.py"}

// TestEmbeddedFilesExcludeBytecode verifies only .py sources are embedded and harnest/sdk is present.
func TestEmbeddedFilesExcludeBytecode(t *testing.T) {
	seen := map[string]bool{}
	err := fs.WalkDir(Files, ".", func(name string, entry fs.DirEntry, walkErr error) error {
		if walkErr != nil {
			return walkErr
		}
		// Reject bytecode directories or compiled Python artifacts.
		if strings.Contains(name, "__pycache__") || strings.HasSuffix(name, ".pyc") {
			t.Fatalf("unexpected bytecode artifact embedded: %s", name)
		}
		seen[name] = true
		return nil
	})
	if err != nil {
		t.Fatalf("walk embedded files: %v", err)
	}
	for _, name := range append([]string{"__init__.py", "runtime.py"}, sdkModules...) {
		// Fail if embed globbing skipped a required module.
		if !seen[name] {
			t.Fatalf("expected embedded file %s is missing", name)
		}
	}
}

// TestExtractSDKToWritesOnlyTheWorkerPackage verifies inspectors get harnest/sdk without the runtime or frameworks.
func TestExtractSDKToWritesOnlyTheWorkerPackage(t *testing.T) {
	// Guard against empty destination paths.
	if err := ExtractSDKTo("   "); err == nil {
		t.Fatalf("expected error for empty destination directory")
	}
	dst := filepath.Join(t.TempDir(), "harnest")
	if err := ExtractSDKTo(dst); err != nil {
		t.Fatalf("ExtractSDKTo failed: %v", err)
	}
	assertExtractedMatches(t, dst, append([]string{"__init__.py"}, sdkModules...))
	for _, absent := range []string{"runtime.py", "sidecar.py", "governance.py", "adk.py", "langgraph.py"} {
		// The worker package must not carry the embedded runtime or the framework adapters.
		if _, err := os.Stat(filepath.Join(dst, absent)); !os.IsNotExist(err) {
			t.Fatalf("ExtractSDKTo wrote %s (err=%v)", absent, err)
		}
	}
}

// TestExtractAllToWritesTheWholePackage verifies installs and exports get every module in place.
func TestExtractAllToWritesTheWholePackage(t *testing.T) {
	dst := filepath.Join(t.TempDir(), "harnest")
	if err := ExtractAllTo(dst); err != nil {
		t.Fatalf("ExtractAllTo failed: %v", err)
	}
	assertExtractedMatches(t, dst, append([]string{"__init__.py", "runtime.py", "adk.py", "langgraph.py"}, sdkModules...))
}

// assertExtractedMatches checks that each named file was extracted byte-for-byte and no bytecode cache was written.
func assertExtractedMatches(t *testing.T, dst string, names []string) {
	t.Helper()
	for _, name := range names {
		want, err := Files.ReadFile(name)
		if err != nil {
			t.Fatalf("read embedded %s: %v", name, err)
		}
		got, err := os.ReadFile(filepath.Join(dst, filepath.FromSlash(name)))
		if err != nil {
			t.Fatalf("read extracted %s: %v", name, err)
		}
		// Confirm extracted bytes match the embedded source verbatim.
		if string(got) != string(want) {
			t.Fatalf("extracted %s contents mismatch", name)
		}
	}
	// Extraction must never create bytecode caches.
	if _, err := os.Stat(filepath.Join(dst, "sdk", "__pycache__")); !os.IsNotExist(err) {
		t.Fatalf("expected no __pycache__ in extracted directory, got err=%v", err)
	}
}
