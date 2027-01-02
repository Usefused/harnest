// Reads and writes project source: safe paths, revisions, and changes that apply completely or not at all.
package studio

import (
	"crypto/sha256"
	"encoding/hex"
	"fmt"
	"io/fs"
	"os"
	"path"
	"path/filepath"
	"slices"
	"strings"
	"unicode/utf8"
)

// sourceExtensions lists the text formats that Studio shows and edits.
var sourceExtensions = []string{
	".go", ".mod", ".py", ".ts", ".mts", ".js", ".mjs", ".yaml", ".yml", ".json", ".toml", ".md", ".mdx",
	".txt", ".lock", ".csv", ".j2", ".tmpl", ".html", ".css", ".sql", ".sh",
}

// sourceDocument is one file with the revision a later save must name.
type sourceDocument struct {
	Path     string `json:"path"`
	Text     string `json:"text"`
	Revision string `json:"revision"`
}

// proposedFile is a change for review. Before lets the browser show a diff.
type proposedFile struct {
	Path     string `json:"path"`
	Before   string `json:"before"`
	Text     string `json:"text"`
	Revision string `json:"revision"`
}

// safeJoin resolves rel inside root and rejects paths that leave it, also through links.
func safeJoin(root, rel string) (string, error) {
	clean := filepath.Clean(filepath.FromSlash(strings.TrimSpace(rel)))
	if clean == "." || filepath.IsAbs(clean) || strings.HasPrefix(clean, "..") || strings.Contains(rel, "\\") {
		return "", fmt.Errorf("path escapes project root: %q", rel)
	}
	current := root
	for _, part := range strings.Split(clean, string(filepath.Separator)) {
		current = filepath.Join(current, part)
		// A linked folder could lead anywhere, so no part of the path may be one.
		if info, err := os.Lstat(current); err == nil && info.Mode()&os.ModeSymlink != 0 {
			return "", fmt.Errorf("linked files and folders are excluded: %q", rel)
		}
	}
	return current, nil
}

// projectPath is safeJoin without hidden and generated files, which hold secrets and build output.
func projectPath(root, rel string) (string, error) {
	target, err := safeJoin(root, rel)
	if err != nil {
		return "", err
	}
	for _, part := range strings.Split(path.Clean(rel), "/") {
		if strings.HasPrefix(part, ".") || skipDiscoveryDirs[part] {
			return "", invalid("Hidden and generated files are excluded.")
		}
	}
	return target, nil
}

// readSource returns a text file. A missing file has no revision, so saving it creates it.
func readSource(root, rel string) (sourceDocument, error) {
	target, err := projectPath(root, rel)
	if err != nil {
		return sourceDocument{}, err
	}
	raw, err := readBoundedRegularFile(target)
	if os.IsNotExist(err) {
		return sourceDocument{Path: rel}, nil
	}
	if err != nil {
		return sourceDocument{}, err
	}
	return sourceDocument{Path: rel, Text: string(raw), Revision: sha256Hex(raw)}, nil
}

// readBoundedRegularFile reads a regular UTF-8 file of at most 1 MiB.
func readBoundedRegularFile(target string) ([]byte, error) {
	info, err := os.Lstat(target)
	if err != nil {
		return nil, err
	}
	if !info.Mode().IsRegular() {
		return nil, invalid("Choose a file, not a folder or a link.")
	}
	if info.Size() > maxStudioFileBytes {
		return nil, invalid("Files larger than 1 MiB cannot be edited here.")
	}
	raw, err := os.ReadFile(target)
	if err != nil {
		return nil, invalid("This file cannot be read. Check its permissions.")
	}
	if !utf8.Valid(raw) {
		return nil, invalid("This file is not UTF-8 text.")
	}
	return raw, nil
}

// propose pairs new text with the current file, so applying it later detects other edits.
func propose(root, rel, text string) (proposedFile, error) {
	current, err := readSource(root, rel)
	if err != nil {
		return proposedFile{}, err
	}
	return proposedFile{Path: rel, Before: current.Text, Text: text, Revision: current.Revision}, nil
}

// applyChanges writes every file or none. It checks all revisions first and restores the originals if a write fails.
func applyChanges(root string, changes []sourceDocument) ([]sourceDocument, error) {
	before, err := checkRevisions(root, changes)
	if err != nil {
		return nil, err
	}
	saved := make([]sourceDocument, 0, len(changes))
	for i, change := range changes {
		target, err := projectPath(root, change.Path)
		if err == nil {
			err = writeSourceFile(target, change.Text)
		}
		if err != nil {
			restoreSource(root, before[:i])
			return nil, fmt.Errorf("save %s: %w", change.Path, err)
		}
		saved = append(saved, sourceDocument{Path: change.Path, Text: change.Text, Revision: sha256Hex([]byte(change.Text))})
	}
	return saved, nil
}

// checkRevisions returns the current files after making sure none changed since the user saw it.
func checkRevisions(root string, changes []sourceDocument) ([]sourceDocument, error) {
	seen := map[string]bool{}
	before := make([]sourceDocument, 0, len(changes))
	for _, change := range changes {
		if seen[change.Path] {
			return nil, invalid("%s appears twice in one change.", change.Path)
		}
		seen[change.Path] = true
		if len(change.Text) > maxStudioFileBytes {
			return nil, invalid("%s is larger than 1 MiB.", change.Path)
		}
		current, err := readSource(root, change.Path)
		if err != nil {
			return nil, err
		}
		if current.Revision != change.Revision {
			return nil, conflict("%s changed on disk. Reload it before saving.", change.Path)
		}
		before = append(before, current)
	}
	return before, nil
}

// restoreSource undoes the files a failed change already wrote.
func restoreSource(root string, before []sourceDocument) {
	for _, original := range before {
		target, err := projectPath(root, original.Path)
		if err != nil {
			continue
		}
		if original.Revision == "" {
			_ = os.Remove(target)
			continue
		}
		_ = writeSourceFile(target, original.Text)
	}
}

// writeSourceFile replaces a file in one step and keeps its permissions.
func writeSourceFile(target, text string) error {
	if err := os.MkdirAll(filepath.Dir(target), 0o755); err != nil {
		return err
	}
	mode := fs.FileMode(0o644)
	if info, err := os.Stat(target); err == nil {
		mode = info.Mode().Perm()
	}
	return writeAtomicFile(target, []byte(text), mode)
}

// writeAtomicFile writes data to a sibling temp file and renames it over target.
func writeAtomicFile(target string, data []byte, mode fs.FileMode) error {
	tmp, err := os.CreateTemp(filepath.Dir(target), ".harnest-studio-*")
	if err != nil {
		return err
	}
	// After the rename this removes nothing.
	defer os.Remove(tmp.Name())
	_, writeErr := tmp.Write(data)
	if err := errorsFirst(writeErr, tmp.Chmod(mode), tmp.Close()); err != nil {
		return err
	}
	return os.Rename(tmp.Name(), target)
}

// errorsFirst returns the first failure of steps that must all run.
func errorsFirst(errs ...error) error {
	for _, err := range errs {
		if err != nil {
			return err
		}
	}
	return nil
}

// listProjectFiles returns the sorted source files of a project, without hidden, generated and binary ones.
func listProjectFiles(root string) []string {
	files := []string{}
	_ = filepath.WalkDir(root, func(p string, entry fs.DirEntry, err error) error {
		if err != nil || p == root {
			return nil
		}
		excluded := strings.HasPrefix(entry.Name(), ".") || skipDiscoveryDirs[entry.Name()]
		if entry.IsDir() {
			if excluded {
				return filepath.SkipDir
			}
			return nil
		}
		rel, err := filepath.Rel(root, p)
		if err == nil && !excluded && entry.Type().IsRegular() && isSourceFile(entry.Name()) {
			files = append(files, filepath.ToSlash(rel))
		}
		return nil
	})
	slices.Sort(files)
	return files
}

// isSourceFile accepts known text formats and files without an extension, such as Dockerfile.
func isSourceFile(name string) bool {
	extension := strings.ToLower(path.Ext(name))
	return extension == "" || slices.Contains(sourceExtensions, extension)
}

// sha256Hex returns the lowercase hex SHA-256 digest of data.
func sha256Hex(data []byte) string {
	sum := sha256.Sum256(data)
	return hex.EncodeToString(sum[:])
}
