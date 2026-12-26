// Package harnestpy embeds the unified pure-source Fused Python SDK (Runtime, SidecarClient and packs for ADK and LangGraph apps).
package harnestpy

import (
	"embed"
	"fmt"
	"io/fs"
	"os"
	"path/filepath"
	"strings"
)

// Files holds all embedded Python sources in the harnest package, excluding bytecode caches.
//
//go:embed *.py
var Files embed.FS

// frameworkShims lists the optional framework modules omitted from compiled native agent bundles.
var frameworkShims = map[string]bool{
	"adk.py":       true,
	"langgraph.py": true,
}

// ExtractAllTo writes every embedded harnest Python source file (including lazy adk/langgraph shims) into dstDir.
func ExtractAllTo(dstDir string) error {
	return extractMatching(dstDir, false)
}

// ExtractNativeOnlyTo writes pure native Harnest SDK files while omitting optional adk.py and langgraph.py shims.
func ExtractNativeOnlyTo(dstDir string) error {
	return extractMatching(dstDir, true)
}

// extractMatching copies embedded Python modules into dstDir, optionally leaving out the framework modules.
func extractMatching(dstDir string, nativeOnly bool) error {
	// Reject empty destination paths before creating directories or writing files.
	if strings.TrimSpace(dstDir) == "" {
		return fmt.Errorf("destination directory must be non-empty")
	}
	if err := os.MkdirAll(dstDir, 0o755); err != nil {
		return fmt.Errorf("create destination directory %s: %w", dstDir, err)
	}
	entries, err := fs.ReadDir(Files, ".")
	if err != nil {
		return fmt.Errorf("read embedded harnest Python SDK files: %w", err)
	}
	for _, entry := range entries {
		name := entry.Name()
		// Skip directories and non-Python entries defensively.
		if entry.IsDir() || !strings.HasSuffix(name, ".py") {
			continue
		}
		// Leave the optional framework modules out of compiled native agent bundles.
		if nativeOnly && frameworkShims[name] {
			continue
		}
		data, err := Files.ReadFile(name)
		if err != nil {
			return fmt.Errorf("read embedded file %s: %w", name, err)
		}
		if err := os.WriteFile(filepath.Join(dstDir, name), data, 0o644); err != nil {
			return fmt.Errorf("write extracted file %s: %w", filepath.Join(dstDir, name), err)
		}
	}
	return nil
}
