// Shared pure-Go filesystem, naming, and temporary artifact helpers for the Harnest CLI.
package main

import (
	"encoding/json"
	"fmt"
	"os"
	"path/filepath"
	"regexp"
	"strings"

	"harnest.dev/harnest/internal/agentpack"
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

// canonicalizeOutputPath resolves path to an absolute path and evaluates symlinks on its deepest existing ancestor.
func canonicalizeOutputPath(path string) (string, error) {
	abs, err := filepath.Abs(path)
	// Propagate working-directory lookup failures before touching build outputs.
	if err != nil {
		return "", err
	}
	return evalExistingAncestorSymlinks(abs), nil
}

// evalExistingAncestorSymlinks canonicalizes symlinks on the longest existing prefix of absPath so /var and /private/var match.
func evalExistingAncestorSymlinks(absPath string) string {
	cur := filepath.Clean(absPath)
	var tail []string
	for {
		// Re-append not-yet-created leaf segments once an existing ancestor resolves on disk.
		if resolved, err := filepath.EvalSymlinks(cur); err == nil {
			for i := len(tail) - 1; i >= 0; i-- {
				resolved = filepath.Join(resolved, tail[i])
			}
			return resolved
		}
		parent := filepath.Dir(cur)
		// Stop climbing once the filesystem root is reached without resolving.
		if parent == cur {
			return filepath.Clean(absPath)
		}
		tail = append(tail, filepath.Base(cur))
		cur = parent
	}
}

// isCompiledBundleDir reports whether dirPath is an existing compiled bundle artifact containing harnest-build-report.json.
func isCompiledBundleDir(dirPath string) bool {
	return fileExists(filepath.Join(dirPath, agentpack.BuildReportFile))
}

// shouldSkipSubtree excludes the active nested output target and any previously compiled bundle directories during source walks.
func shouldSkipSubtree(rootDir, path, skipAbsDir string, entry os.DirEntry) bool {
	// Never skip the root directory being walked or non-directory entries.
	if path == rootDir || !entry.IsDir() {
		return false
	}
	// Exclude the in-progress nested --output folder and any prior compiled bundle directory.
	return (skipAbsDir != "" && path == skipAbsDir) || isCompiledBundleDir(path)
}

// compiledArtifactDirectory returns output (if non-empty) or creates a temporary build directory with cleanup.
func compiledArtifactDirectory(output, name, prefix string) (string, func(), error) {
	// Honor an explicit destination directory without scheduling deletion.
	if strings.TrimSpace(output) != "" {
		abs, err := canonicalizeOutputPath(output)
		// Fail closed if the requested output path cannot be resolved against the working directory.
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

// packManifestFile describes a folder with Studio screens, or with rules for ADK, LangGraph and embedded agents.
const packManifestFile = "pack.yaml"

// resolvePackFolders resolves pack.yaml folders for Studio and the sidecar to absolute directories containing pack.yaml.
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
