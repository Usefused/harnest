// Package devstudio enforces workspace path containment, symlink rejection,
// allowed authoring path policies, and atomic file replacement.
package devstudio

import (
	"crypto/sha256"
	"encoding/hex"
	"fmt"
	"io"
	"net/http"
	"os"
	"path"
	"path/filepath"
	"regexp"
	"strings"
	"unicode/utf8"
)

var (
	// resourceNamePattern restricts generated resource filenames and Python/YAML identifiers to one safe segment.
	resourceNamePattern = regexp.MustCompile(`^[A-Za-z][A-Za-z0-9_]*$`)
	// rootEvalSuitePattern restricts eval-only capture mode to top-level tests/evals/<name>.evalset.json files.
	rootEvalSuitePattern = regexp.MustCompile(`^tests/evals/[^./_\\:][^/\\:]*\.evalset\.json$`)
)

// allowedSourceExtensions lists file extensions eligible for Studio source previews and authoring edits.
var allowedSourceExtensions = map[string]bool{
	".py":   true,
	".md":   true,
	".mdx":  true,
	".yaml": true,
	".yml":  true,
	".json": true,
	".toml": true,
	".go":   true,
	".ts":   true,
	".js":   true,
	".mjs":  true,
}

// allowedRootFiles lists top-level files editable in native Harnest by Fused projects.
var allowedRootFiles = map[string]bool{
	"agent.go":        true,
	"config.yaml":     true,
	"config.yml":      true,
	"instructions.md": true,
	"agent-card.yaml": true,
	"agent-card.yml":  true,
}

// allowedScopeDirectories lists standard workspace subdirectories whose text documents may be authored.
var allowedScopeDirectories = map[string]bool{
	"skills":     true,
	"models":     true,
	"tools":      true,
	"tasks":      true,
	"cron":       true,
	"hooks":      true,
	"lifecycle":  true,
	"extensions": true,
	"sandbox":    true,
	"evals":      true,
	"tests":      true,
}

// requireName validates that value is a single identifier starting with an ASCII letter followed by letters, digits, or underscores.
func requireName(value string) (string, error) {
	// Reject empty names, hyphens, spaces, traversal characters, or leading digits/underscores.
	if !resourceNamePattern.MatchString(value) {
		return "", newStatusError(http.StatusUnprocessableEntity, "Use a name starting with a letter, followed by letters, digits, or underscores")
	}
	return value, nil
}

// canonicalWorkspaceDir resolves dir to an existing symlink-free canonical directory path.
func canonicalWorkspaceDir(dir string) (string, error) {
	trimmed := strings.TrimSpace(dir)
	// Reject blank directory roots so relative paths never resolve against the process working directory.
	if trimmed == "" {
		return "", fmt.Errorf("workspace directory is empty")
	}
	abs, err := filepath.Abs(trimmed)
	// Fail closed if the operating system cannot compute an absolute path.
	if err != nil {
		return "", err
	}
	resolved, err := filepath.EvalSymlinks(abs)
	// Reject non-existent roots before checking file mode metadata.
	if err != nil {
		return "", err
	}
	info, err := os.Stat(resolved)
	// Require a real directory rather than a regular file or device node.
	if err != nil || !info.IsDir() {
		return "", fmt.Errorf("workspace path is not a directory")
	}
	return resolved, nil
}

// splitSafeRelativePath validates a POSIX relative path, rejecting absolute paths, traversal, dotfiles, and underscore prefixes.
func splitSafeRelativePath(rel string) ([]string, error) {
	// Reject empty paths, leading/trailing slashes, Windows backslashes, or null bytes immediately.
	if !isCleanRelativeSyntax(rel) {
		return nil, newStatusError(http.StatusNotFound, "Source file not available")
	}
	parts := strings.Split(rel, "/")
	for _, part := range parts {
		// Reject empty segments, dot/parent traversal, dotfiles, and underscore-prefixed private files.
		if !isSafePathSegment(part) {
			return nil, newStatusError(http.StatusNotFound, "Source file not available")
		}
	}
	return parts, nil
}

// isCleanRelativeSyntax checks top-level character and slash invariants on a relative POSIX path.
func isCleanRelativeSyntax(rel string) bool {
	// Disallow empty strings, absolute prefixes, trailing slashes, backslashes, and NUL runes.
	if rel == "" || strings.HasPrefix(rel, "/") || strings.HasSuffix(rel, "/") {
		return false
	}
	return !strings.Contains(rel, "\\") && !strings.ContainsRune(rel, 0)
}

// isSafePathSegment reports whether a single path segment is public, non-empty, and free of dot/underscore prefixes.
func isSafePathSegment(part string) bool {
	// Exclude empty segments ("a//b"), "." / "..", dotfiles (".env"), and private ("_example") entries.
	if part == "" || part == "." || part == ".." {
		return false
	}
	return !strings.HasPrefix(part, ".") && !strings.HasPrefix(part, "_")
}

// resolveContainedTarget verifies every existing component under canonicalRoot is symlink-free and stays inside canonicalRoot.
func resolveContainedTarget(canonicalRoot string, parts []string) (string, error) {
	cur := canonicalRoot
	for idx, part := range parts {
		cur = filepath.Join(cur, part)
		isLast := idx == len(parts)-1
		// Check each prefix with Lstat so symlinked directories or symlinked files are caught before traversal.
		if err := verifyNonSymlinkComponent(cur, isLast); err != nil {
			return "", err
		}
	}
	relCheck, err := filepath.Rel(canonicalRoot, cur)
	// Guard against any unexpected path escape outside canonicalRoot.
	if err != nil || relCheck == ".." || strings.HasPrefix(relCheck, ".."+string(filepath.Separator)) {
		return "", newStatusError(http.StatusNotFound, "Source file not available")
	}
	return cur, nil
}

// verifyNonSymlinkComponent ensures an existing filesystem entry is never a symlink and has the expected dir/file mode.
func verifyNonSymlinkComponent(candidate string, isLast bool) error {
	info, err := os.Lstat(candidate)
	// Missing intermediate folders or target files are allowed for new document creation paths.
	if os.IsNotExist(err) {
		return nil
	}
	// Fail closed on permission errors or symlinked components.
	if err != nil || info.Mode()&os.ModeSymlink != 0 {
		return newStatusError(http.StatusNotFound, "Source file not available")
	}
	// Intermediate path segments must be directories when they already exist on disk.
	if !isLast && !info.IsDir() {
		return newStatusError(http.StatusNotFound, "Source file not available")
	}
	// Final target segments must be regular files when they already exist on disk.
	if isLast && !info.Mode().IsRegular() {
		return newStatusError(http.StatusNotFound, "Source file not available")
	}
	return nil
}

// hasAllowedSourceExt reports whether rel carries one of the permitted text source suffixes.
func hasAllowedSourceExt(rel string) bool {
	ext := strings.ToLower(path.Ext(rel))
	return allowedSourceExtensions[ext]
}

// isPermittedAuthoringPath checks whether rel is editable under evalOnly or full workspace authoring rules.
func (s *Store) isPermittedAuthoringPath(rel string, parts []string, evalOnly bool, indexed map[string]bool, isPyProject bool) bool {
	// Plain serve capture mode permits only root tests/evals/<name>.evalset.json suites.
	if evalOnly {
		return rootEvalSuitePattern.MatchString(rel)
	}
	// Any file already indexed in the workspace Studio projection is permitted.
	if indexed[rel] {
		return true
	}
	return isConventionalWorkspacePath(parts, isPyProject)
}

// isConventionalWorkspacePath checks whether parts falls under a permitted native or subagent authoring location.
func isConventionalWorkspacePath(parts []string, isPyProject bool) bool {
	tail := stripSubagentScopePrefix(parts)
	// Require at least one remaining filename segment inside the resolved agent scope.
	if len(tail) == 0 {
		return false
	}
	// Check single-segment root files inside the root or subagents/<name> folder.
	if len(tail) == 1 {
		return allowedRootFiles[tail[0]] || (isPyProject && tail[0] == "agent.py")
	}
	// Allow flat subagent source files such as subagents/<name>.go (or .py in Python projects).
	if len(parts) >= 2 && parts[len(parts)-2] == "subagents" && isAgentScopePrefix(parts[:len(parts)-2]) {
		return isAllowedSubagentFile(parts[len(parts)-1], isPyProject)
	}
	return isAllowedScopedResource(tail, isPyProject)
}

// stripSubagentScopePrefix peels off leading ("subagents", "<name>") directory pairs to reach the scope-local path.
func stripSubagentScopePrefix(parts []string) []string {
	cur := parts
	for len(cur) >= 3 && cur[0] == "subagents" && cur[1] != "" {
		cur = cur[2:]
	}
	return cur
}

// isAgentScopePrefix reports whether parts consists solely of zero or more ("subagents", "<name>") pairs.
func isAgentScopePrefix(parts []string) bool {
	// Odd-length prefixes cannot form complete ("subagents", "<name>") pairs.
	if len(parts)%2 != 0 {
		return false
	}
	for i := 0; i < len(parts); i += 2 {
		// Every pair must start with the literal "subagents" folder and a non-empty child name.
		if parts[i] != "subagents" || parts[i+1] == "" {
			return false
		}
	}
	return true
}

// isAllowedSubagentFile validates single-file subagent declarations under subagents/<name>.{go,py}.
func isAllowedSubagentFile(filename string, isPyProject bool) bool {
	ext := strings.ToLower(path.Ext(filename))
	stem := strings.TrimSuffix(filename, path.Ext(filename))
	// Require a clean identifier stem for subagent filenames.
	if !resourceNamePattern.MatchString(stem) {
		return false
	}
	// Allow .py flat subagents only inside Python-authored projects.
	if ext == ".py" {
		return isPyProject
	}
	return ext == ".go"
}

// isAllowedScopedResource checks scope-relative paths under mcp/, skills/, models/, tools/, tasks/, cron/, hooks/, evals/, and tests/.
func isAllowedScopedResource(tail []string, isPyProject bool) bool {
	top := tail[0]
	// Enforce single-directory depth and valid extensions for mcp/<name>.{yaml,yml,json,py}.
	if top == "mcp" {
		return len(tail) == 2 && isAllowedMCPFilename(tail[1], isPyProject)
	}
	return allowedScopeDirectories[top]
}

// isAllowedMCPFilename checks whether filename is a valid MCP declaration inside mcp/.
func isAllowedMCPFilename(filename string, isPyProject bool) bool {
	ext := strings.ToLower(path.Ext(filename))
	stem := strings.TrimSuffix(filename, path.Ext(filename))
	// Enforce identifier naming on MCP connection stems.
	if !resourceNamePattern.MatchString(stem) {
		return false
	}
	// Permit mcp/<name>.py factories when agent.py owns the project.
	if ext == ".py" {
		return isPyProject
	}
	return ext == ".yaml" || ext == ".yml" || ext == ".json"
}

// readBoundedUTF8File reads at most maxSourceBytes from absPath and returns its UTF-8 text and sha256 hex digest.
func readBoundedUTF8File(absPath string, previewErr bool) (string, string, bool, error) {
	f, err := os.Open(absPath)
	// Report absent documents with exists=false so authoring reads can return empty revision "".
	if os.IsNotExist(err) {
		return "", "", false, nil
	}
	// Surface unexpected open failures as 404 unavailable.
	if err != nil {
		return "", "", false, newStatusError(http.StatusNotFound, "Source file not available")
	}
	defer f.Close()
	data, err := io.ReadAll(io.LimitReader(f, maxSourceBytes+1))
	// Fail closed on filesystem read errors.
	if err != nil {
		return "", "", false, newStatusError(http.StatusUnprocessableEntity, "Unable to read source file")
	}
	// Return 413 Payload Too Large when the file exceeds the 1 MiB source ceiling.
	if len(data) > maxSourceBytes {
		return "", "", true, oversizedError(previewErr)
	}
	// Reject binary or non-UTF-8 files before decoding text for the browser.
	if !utf8.Valid(data) {
		return "", "", true, newStatusError(http.StatusUnprocessableEntity, "Source file must be valid UTF-8")
	}
	sum := sha256.Sum256(data)
	return string(data), hex.EncodeToString(sum[:]), true, nil
}

// oversizedError selects the v0.5.1 413 detail text for Studio previews versus authoring reads.
func oversizedError(previewErr bool) error {
	// Match playground_studio.py ("Source preview exceeds 1 MiB") vs playground_authoring.py ("Source exceeds 1 MiB").
	if previewErr {
		return newStatusError(http.StatusRequestEntityTooLarge, "Source preview exceeds 1 MiB")
	}
	return newStatusError(http.StatusRequestEntityTooLarge, "Source exceeds 1 MiB")
}

// atomicReplaceFile writes text to a sibling temporary file, fsyncs it, re-verifies symlink safety, and renames it over absPath.
func atomicReplaceFile(canonicalRoot string, parts []string, absPath, text string) error {
	parentDir := filepath.Dir(absPath)
	// Materialize missing conventional directories (such as mcp/ or tests/evals/) before creating temp files.
	if err := os.MkdirAll(parentDir, 0o755); err != nil {
		return newStatusError(http.StatusUnprocessableEntity, "Unable to prepare destination directory")
	}
	// Re-verify containment after MkdirAll so a concurrent symlink swap on parentDir cannot redirect writes.
	if _, err := resolveContainedTarget(canonicalRoot, parts); err != nil {
		return err
	}
	perm := existingFilePerm(absPath)
	tmp, err := os.CreateTemp(parentDir, ".harnest-edit-*")
	// Fail cleanly without touching absPath if temporary file creation fails.
	if err != nil {
		return newStatusError(http.StatusInternalServerError, "Unable to stage atomic file write")
	}
	tmpName := tmp.Name()
	cleanup := true
	defer func() {
		// Remove leftover temporary file whenever staging or rename does not complete.
		if cleanup {
			_ = os.Remove(tmpName)
		}
	}()
	// Write full contents, flush to disk, and apply target permissions before atomic rename.
	if err := writeAndSyncTemp(tmp, text, perm); err != nil {
		return err
	}
	// Re-check target path containment right before os.Rename.
	if _, err := resolveContainedTarget(canonicalRoot, parts); err != nil {
		return err
	}
	// Atomically replace the destination file so reload file watchers never observe partial writes.
	if err := os.Rename(tmpName, absPath); err != nil {
		return newStatusError(http.StatusInternalServerError, "Unable to commit file write")
	}
	cleanup = false
	return nil
}

// existingFilePerm preserves an existing file's permission bits or defaults to 0o600 for newly created files.
func existingFilePerm(absPath string) os.FileMode {
	info, err := os.Lstat(absPath)
	// Preserve existing mode bits when replacing an existing regular file.
	if err == nil && info.Mode().IsRegular() {
		return info.Mode().Perm()
	}
	return 0o600
}

// writeAndSyncTemp writes text to tmp, fsyncs the descriptor, closes it, and applies perm.
func writeAndSyncTemp(tmp *os.File, text string, perm os.FileMode) error {
	_, writeErr := io.WriteString(tmp, text)
	syncErr := tmp.Sync()
	closeErr := tmp.Close()
	// Abort if writing, fsyncing, or closing the temporary file failed.
	if writeErr != nil || syncErr != nil || closeErr != nil {
		return newStatusError(http.StatusInternalServerError, "Unable to flush staged file")
	}
	// Apply preserved or default permissions on the staged file before atomic replacement.
	if err := os.Chmod(tmp.Name(), perm); err != nil {
		return newStatusError(http.StatusInternalServerError, "Unable to set staged file permissions")
	}
	return nil
}
