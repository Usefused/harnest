// Shared pure-Go filesystem, naming, and temporary artifact helpers for the Harnest CLI.
package main

import (
	"encoding/json"
	"fmt"
	"os"
	"path/filepath"
	"regexp"
	"strings"
)

var (
	// identifierPattern matches ASCII snake_case / identifier names used for extensions and unit resources.
	identifierPattern = regexp.MustCompile(`^[A-Za-z_][A-Za-z0-9_]*$`)
	// projectSepPattern collapses PEP 503 separators (-, _, .) into canonical hyphens.
	projectSepPattern = regexp.MustCompile(`[-_.]+`)
)

// pathWithinDirectory reports whether candidate lies inside root without escaping via "..".
func pathWithinDirectory(root, candidate string) bool {
	rel, err := filepath.Rel(root, candidate)
	// Reject paths that escape root or fail relative path resolution.
	return err == nil && rel != ".." && !strings.HasPrefix(rel, ".."+string(filepath.Separator))
}

// readRegularDependencyFile reads a regular (non-symlink) file, failing on directories or symlinks.
func readRegularDependencyFile(path string) ([]byte, error) {
	info, err := os.Lstat(path)
	if err != nil {
		return nil, err
	}
	// Reject symlinks and non-regular files to avoid traversing outside the agent directory.
	if !info.Mode().IsRegular() {
		return nil, fmt.Errorf("%s must be a regular file", path)
	}
	return os.ReadFile(path)
}

// replaceRegularFileMode atomically writes data to path preserving perm.
func replaceRegularFileMode(path string, data []byte, perm os.FileMode) error {
	dir := filepath.Dir(path)
	tmp, err := os.CreateTemp(dir, ".harnest-write-*")
	if err != nil {
		return err
	}
	tmpPath := tmp.Name()
	if _, err := tmp.Write(data); err != nil {
		_ = tmp.Close()
		_ = os.Remove(tmpPath)
		return err
	}
	if err := tmp.Chmod(perm); err != nil {
		_ = tmp.Close()
		_ = os.Remove(tmpPath)
		return err
	}
	if err := tmp.Close(); err != nil {
		_ = os.Remove(tmpPath)
		return err
	}
	return os.Rename(tmpPath, path)
}

// compiledArtifactDirectory returns output (if non-empty) or creates a temporary build directory with cleanup.
func compiledArtifactDirectory(output, name, prefix string) (string, func(), error) {
	// Honor an explicit destination directory without scheduling deletion.
	if strings.TrimSpace(output) != "" {
		abs, err := filepath.Abs(output)
		if err != nil {
			return "", nil, err
		}
		return abs, func() {}, nil
	}
	temp, err := os.MkdirTemp("", prefix+name+"-*")
	if err != nil {
		return "", nil, err
	}
	return temp, func() { _ = os.RemoveAll(temp) }, nil
}

// writeNativeJSONReport formats and writes a JSON build report atomically.
func writeNativeJSONReport(path string, report any) error {
	if err := os.MkdirAll(filepath.Dir(path), 0o755); err != nil {
		return err
	}
	encoded, err := json.MarshalIndent(report, "", "  ")
	if err != nil {
		return err
	}
	return replaceRegularFileMode(path, append(encoded, '\n'), 0o644)
}

// normalizeProjectName normalizes package names using lowercase hyphenated PEP 503 rules.
func normalizeProjectName(value string) string {
	return projectSepPattern.ReplaceAllString(strings.ToLower(strings.TrimSpace(value)), "-")
}

// validPythonIdentifier reports whether name is a valid ASCII identifier.
func validPythonIdentifier(name string) bool {
	return identifierPattern.MatchString(name)
}

// resolvePackFolders resolves --pack paths to absolute directories containing pack.yaml.
func resolvePackFolders(packs []string) ([]string, error) {
	folders := make([]string, 0, len(packs))
	for _, path := range packs {
		abs, err := filepath.Abs(path)
		if err != nil {
			return nil, err
		}
		info, err := os.Stat(filepath.Join(abs, packManifestFile))
		// Fail closed if any requested pack directory lacks pack.yaml.
		if err != nil || !info.Mode().IsRegular() {
			return nil, fmt.Errorf("pack must contain %s: %s", packManifestFile, path)
		}
		folders = append(folders, abs)
	}
	return folders, nil
}
