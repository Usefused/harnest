// Package harnestpy embeds the pure-source Harnest Python SDK: the harnest.sdk package, the embedded runtime and packs for ADK and LangGraph apps.
package harnestpy

import (
	"embed"
	"fmt"
	"io/fs"
	"os"
	"path"
	"path/filepath"
	"strings"
)

// Files holds every embedded Python source in the harnest package, including harnest/sdk, and no bytecode caches.
//
//go:embed *.py sdk/*.py
var Files embed.FS

// frameworkShims lists the optional framework modules omitted from compiled native agent bundles.
var frameworkShims = map[string]bool{
	"adk.py":       true,
	"langgraph.py": true,
}

// ExtractAllTo writes the whole harnest package (including harnest/sdk and the lazy adk/langgraph modules) into dstDir.
func ExtractAllTo(dstDir string) error {
	return extractMatching(dstDir, func(string) bool { return true })
}

// ExtractNativeOnlyTo writes the harnest package while omitting the optional adk.py and langgraph.py modules.
func ExtractNativeOnlyTo(dstDir string) error {
	return extractMatching(dstDir, func(name string) bool { return !frameworkShims[name] })
}

// ExtractSDKTo writes only what `python -m harnest.sdk` needs: the package marker and harnest/sdk.
// Build steps that inspect or serve Python units use it so they never ship the runtime or framework modules.
func ExtractSDKTo(dstDir string) error {
	return extractMatching(dstDir, func(name string) bool {
		return name == "__init__.py" || strings.HasPrefix(name, "sdk/")
	})
}

// extractMatching copies the embedded Python modules accepted by keep into dstDir, preserving the harnest/sdk layout.
func extractMatching(dstDir string, keep func(name string) bool) error {
	// Reject empty destination paths before creating directories or writing files.
	if strings.TrimSpace(dstDir) == "" {
		return fmt.Errorf("destination directory must be non-empty")
	}
	return fs.WalkDir(Files, ".", func(name string, entry fs.DirEntry, walkErr error) error {
		// Propagate embedded filesystem errors immediately.
		if walkErr != nil {
			return walkErr
		}
		// Directories are created on demand for the files they contain.
		if entry.IsDir() || !strings.HasSuffix(name, ".py") || !keep(name) {
			return nil
		}
		return extractFile(dstDir, name)
	})
}

// extractFile copies one embedded source file into dstDir, creating its parent package directory.
func extractFile(dstDir, name string) error {
	data, err := Files.ReadFile(name)
	if err != nil {
		return fmt.Errorf("read embedded file %s: %w", name, err)
	}
	target := filepath.Join(dstDir, filepath.FromSlash(name))
	if err := os.MkdirAll(filepath.Join(dstDir, filepath.FromSlash(path.Dir(name))), 0o755); err != nil {
		return fmt.Errorf("create directory for %s: %w", target, err)
	}
	// Write extracted sources as readable non-executable Python files.
	if err := os.WriteFile(target, data, 0o644); err != nil {
		return fmt.Errorf("write extracted file %s: %w", target, err)
	}
	return nil
}
