// Package unitpy embeds the stdlib-only Fused Python unit SDK sources for release binaries.
package unitpy

import (
	"embed"
	"fmt"
	"io/fs"
	"os"
	"path/filepath"
	"strings"
)

// Files holds all embedded Python source files in the unit package, excluding bytecode caches.
//
//go:embed *.py
var Files embed.FS

// ExtractTo writes all embedded Python unit SDK source files directly into dstDir.
func ExtractTo(dstDir string) error {
	// Reject empty destination paths before creating directories or writing files.
	if strings.TrimSpace(dstDir) == "" {
		return fmt.Errorf("destination directory must be non-empty")
	}
	// Ensure the target package directory exists before extracting individual source files.
	if err := os.MkdirAll(dstDir, 0o755); err != nil {
		return fmt.Errorf("create destination directory %s: %w", dstDir, err)
	}
	entries, err := fs.ReadDir(Files, ".")
	if err != nil {
		return fmt.Errorf("read embedded unit SDK files: %w", err)
	}
	for _, entry := range entries {
		// Skip directories and any unexpected non-Python entries defensively.
		if entry.IsDir() || !strings.HasSuffix(entry.Name(), ".py") {
			continue
		}
		if err := extractFile(dstDir, entry.Name()); err != nil {
			return err
		}
	}
	return nil
}

// extractFile copies one embedded source file into dstDir.
func extractFile(dstDir, name string) error {
	data, err := Files.ReadFile(name)
	if err != nil {
		return fmt.Errorf("read embedded file %s: %w", name, err)
	}
	target := filepath.Join(dstDir, name)
	// Write extracted sources as readable non-executable Python files.
	if err := os.WriteFile(target, data, 0o644); err != nil {
		return fmt.Errorf("write extracted file %s: %w", target, err)
	}
	return nil
}
