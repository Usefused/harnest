// Moves files and complete folders inside a project, and detects changes in folders of any content.
package studio

import (
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"os"
	"path"
	"path/filepath"
	"regexp"
	"strings"
)

const (
	maxPackageEntries = 3000
	maxPackageBytes   = 128 << 20
)

// locationPattern finds imports that only work from the file's current folder.
var locationPattern = map[string]*regexp.Regexp{
	".py": regexp.MustCompile(`(?m)^\s*from\s+\.|\b__file__\b`),
	".ts": regexp.MustCompile(`(?:from|import|require)\s*\(?\s*["']\.`),
	".js": regexp.MustCompile(`(?:from|import|require)\s*\(?\s*["']\.`),
}

// checkMoves refuses a move that would overwrite something or break the moved code.
func checkMoves(root string, moves []sourceMove) error {
	for _, move := range moves {
		source, err := projectPath(root, move.From)
		if err != nil {
			return err
		}
		target, err := projectPath(root, move.To)
		if err != nil {
			return err
		}
		info, err := os.Lstat(source)
		if err != nil {
			return conflict("%s is no longer there. Refresh the project.", move.From)
		}
		if _, err := os.Lstat(target); err == nil {
			return conflict("%s already exists. Rename one of them first.", move.To)
		}
		if !info.IsDir() {
			if err := checkRelocatable(source, move.From); err != nil {
				return err
			}
		}
	}
	return nil
}

// checkRelocatable refuses code whose relative imports would point elsewhere after the move.
func checkRelocatable(source, rel string) error {
	pattern := locationPattern[path.Ext(rel)]
	if pattern == nil {
		return nil
	}
	raw, err := os.ReadFile(source)
	if err != nil {
		return err
	}
	if pattern.Match(raw) {
		return invalid("%s depends on its folder, for example through a relative import. Change that in its source before moving it.", rel)
	}
	return nil
}

// applyMoves moves everything, or puts back what it moved when one step fails.
func applyMoves(root string, moves []sourceMove) error {
	for i, move := range moves {
		if err := moveSource(root, move); err != nil {
			for _, done := range moves[:i] {
				_ = moveSource(root, sourceMove{From: done.To, To: done.From})
			}
			return fmt.Errorf("move %s: %w", move.From, err)
		}
	}
	return nil
}

// moveSource renames one file or folder and never replaces another.
func moveSource(root string, move sourceMove) error {
	source, err := projectPath(root, move.From)
	if err != nil {
		return err
	}
	target, err := projectPath(root, move.To)
	if err != nil {
		return err
	}
	return renameExclusive(source, target)
}

// renameExclusive creates the target's folder and refuses an occupied target.
func renameExclusive(source, target string) error {
	if _, err := os.Lstat(target); err == nil {
		return conflict("%s already exists.", filepath.Base(target))
	}
	if err := os.MkdirAll(filepath.Dir(target), 0o755); err != nil {
		return err
	}
	return os.Rename(source, target)
}

// ownershipRevision changes when a file appears, disappears or changes in anything that can move.
func ownershipRevision(root string, files []string, resources []ownedResource) (string, error) {
	digest := sha256.New()
	fmt.Fprintln(digest, strings.Join(files, "\n"))
	for _, resource := range resources {
		content, err := contentDigest(filepath.Join(root, filepath.FromSlash(resource.Path)))
		if err != nil {
			return "", err
		}
		fmt.Fprintln(digest, resource.Path, content)
	}
	return hex.EncodeToString(digest.Sum(nil)), nil
}

// contentDigest covers every file below target, including binary and hidden ones.
func contentDigest(target string) (string, error) {
	digest := sha256.New()
	entries, total := 0, int64(0)
	err := filepath.WalkDir(target, func(p string, entry fs.DirEntry, err error) error {
		if err != nil {
			return err
		}
		info, err := entry.Info()
		if err != nil {
			return err
		}
		entries, total = entries+1, total+info.Size()
		if entries > maxPackageEntries || total > maxPackageBytes {
			return invalid("%s is too large to manage in Studio.", filepath.Base(target))
		}
		rel, err := filepath.Rel(target, p)
		if err != nil {
			return err
		}
		fmt.Fprintln(digest, rel, info.Mode())
		if !info.Mode().IsRegular() {
			return nil
		}
		return hashFile(digest, p)
	})
	return hex.EncodeToString(digest.Sum(nil)), err
}

// hashFile adds the content of one file to a digest.
func hashFile(digest io.Writer, name string) error {
	file, err := os.Open(name)
	if err != nil {
		return err
	}
	_, copyErr := io.Copy(digest, file)
	return errors.Join(copyErr, file.Close())
}
