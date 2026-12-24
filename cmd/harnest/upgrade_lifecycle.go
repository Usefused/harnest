// Moves hook files from the retired hooks/ folder into lifecycle/ as part of `harnest upgrade`.
package main

import (
	"bytes"
	"errors"
	"fmt"
	"io/fs"
	"os"
	"path/filepath"
	"regexp"
	"sort"
	"strings"

	"github.com/spf13/cobra"

	"harnest.dev/harnest/internal/agentir"
)

var (
	retiredGoPackagePattern = regexp.MustCompile(`(?m)^package\s+hooks(_test)?\b`)
	// retiredHooksRefPattern finds imports and paths that still point at the old folder.
	retiredHooksRefPattern = regexp.MustCompile(`(?m)(?:^|["'\x60\s./])hooks/[\w.-]+|/hooks["'\x60]|^\s*(?:from|import)\s+hooks\b`)
)

// hookFileMove is one planned rename from hooks/ to lifecycle/.
type hookFileMove struct {
	from, to string
}

// upgradeHooksFolders moves every retired hooks/ folder to lifecycle/ and reports whether there was anything to move.
func upgradeHooksFolders(command *cobra.Command, agentDir string, dryRun bool) (bool, error) {
	dirs := agentir.RetiredHooksDirs(agentDir)
	var moves []hookFileMove
	for _, rel := range dirs {
		planned, err := planHooksFolderMove(agentDir, rel)
		// Check every folder first so a conflict never leaves a half-moved project.
		if err != nil {
			return false, err
		}
		moves = append(moves, planned...)
	}
	// Nothing is left in the old layout.
	if len(moves) == 0 {
		return false, nil
	}
	verb := "Moved"
	if dryRun {
		verb = "Would move"
	} else if err := applyHookMoves(agentDir, dirs, moves); err != nil {
		return false, err
	}
	out := command.OutOrStdout()
	for _, move := range moves {
		fmt.Fprintf(out, "%s %s -> %s\n", verb, move.from, move.to)
	}
	for _, file := range filesMentioningHooksFolder(agentDir, moves) {
		fmt.Fprintf(out, "REVIEW %s still mentions the hooks folder; update it by hand if it means this agent's hooks\n", file)
	}
	return true, nil
}

// planHooksFolderMove lists the renames for one agent directory and refuses to overwrite an existing lifecycle file.
func planHooksFolderMove(agentDir, rel string) ([]hookFileMove, error) {
	source := filepath.Join(agentDir, filepath.FromSlash(rel), agentir.RetiredHooksFolder)
	info, err := os.Lstat(source)
	if err != nil {
		return nil, err
	}
	// Moving through a link would change files outside the project.
	if info.Mode()&os.ModeSymlink != 0 {
		return nil, fmt.Errorf("%s is a symlink; move its files to lifecycle/ by hand", filepath.ToSlash(filepath.Join(rel, agentir.RetiredHooksFolder)))
	}
	var moves []hookFileMove
	err = filepath.WalkDir(source, func(path string, entry fs.DirEntry, err error) error {
		// Bytecode caches are recreated on demand and must not travel with the sources.
		if err == nil && entry.IsDir() && entry.Name() == "__pycache__" {
			return filepath.SkipDir
		}
		if err != nil || entry.IsDir() {
			return err
		}
		inner, err := filepath.Rel(source, path)
		if err != nil {
			return err
		}
		move := hookFileMove{
			from: filepath.ToSlash(filepath.Join(rel, agentir.RetiredHooksFolder, inner)),
			to:   filepath.ToSlash(filepath.Join(rel, "lifecycle", inner)),
		}
		if err := rejectHookNameConflict(agentDir, move); err != nil {
			return err
		}
		moves = append(moves, move)
		return nil
	})
	return moves, err
}

// rejectHookNameConflict refuses a target whose name is already used in lifecycle/, in any language.
func rejectHookNameConflict(agentDir string, move hookFileMove) error {
	target := filepath.Join(agentDir, filepath.FromSlash(move.to))
	stem := strings.TrimSuffix(target, filepath.Ext(target))
	for _, candidate := range append([]string{filepath.Ext(target)}, unitSourceExtensions...) {
		_, err := os.Lstat(stem + candidate)
		// A free name is the expected case.
		if errors.Is(err, fs.ErrNotExist) {
			continue
		}
		if err != nil {
			return err
		}
		return fmt.Errorf("cannot move %s: lifecycle already has %s. Rename one of them and run `harnest upgrade` again; no files were moved",
			move.from, filepath.Base(stem+candidate))
	}
	return nil
}

// applyHookMoves renames the planned files, updates their Go package line, and removes the emptied folders.
func applyHookMoves(agentDir string, dirs []string, moves []hookFileMove) error {
	for _, move := range moves {
		from := filepath.Join(agentDir, filepath.FromSlash(move.from))
		to := filepath.Join(agentDir, filepath.FromSlash(move.to))
		if err := os.MkdirAll(filepath.Dir(to), 0o755); err != nil {
			return err
		}
		if err := os.Rename(from, to); err != nil {
			return fmt.Errorf("move %s: %w", move.from, err)
		}
		if err := rewriteHookGoPackage(to); err != nil {
			return fmt.Errorf("update package of %s: %w", move.to, err)
		}
	}
	for _, rel := range dirs {
		// Only caches can remain here, because every other file was moved.
		if err := os.RemoveAll(filepath.Join(agentDir, filepath.FromSlash(rel), agentir.RetiredHooksFolder)); err != nil {
			return err
		}
	}
	return nil
}

// rewriteHookGoPackage renames `package hooks` in a moved Go file, since a Go package is named after its folder here.
func rewriteHookGoPackage(path string) error {
	// Files in other languages carry no package line.
	if filepath.Ext(path) != ".go" {
		return nil
	}
	info, err := os.Stat(path)
	if err != nil {
		return err
	}
	raw, err := os.ReadFile(path)
	if err != nil {
		return err
	}
	updated := retiredGoPackagePattern.ReplaceAll(raw, []byte("package lifecycle$1"))
	// Leave files in nested packages untouched.
	if bytes.Equal(raw, updated) {
		return nil
	}
	return os.WriteFile(path, updated, info.Mode().Perm())
}

// filesMentioningHooksFolder lists project files that still refer to hooks/, skipping generated and vendored folders.
func filesMentioningHooksFolder(agentDir string, moves []hookFileMove) []string {
	moving := make(map[string]bool, len(moves))
	for _, move := range moves {
		moving[move.from] = true
	}
	var found []string
	_ = filepath.WalkDir(agentDir, func(path string, entry fs.DirEntry, err error) error {
		// This list is advice, so an unreadable entry must not fail a finished move.
		if err != nil {
			return nil
		}
		if entry.IsDir() {
			return skipReferenceDir(path == agentDir, entry.Name())
		}
		rel, relErr := filepath.Rel(agentDir, path)
		// A dry run still sees the files that are about to move.
		if relErr != nil || moving[filepath.ToSlash(rel)] || !isReferenceSource(entry) {
			return nil
		}
		raw, readErr := os.ReadFile(path)
		if readErr == nil && retiredHooksRefPattern.Match(raw) {
			found = append(found, filepath.ToSlash(rel))
		}
		return nil
	})
	sort.Strings(found)
	return found
}

// skipReferenceDir prunes hidden, generated, and vendored directories below the project root.
func skipReferenceDir(isRoot bool, name string) error {
	// Never prune the project itself, whatever its folder is called.
	if isRoot {
		return nil
	}
	if strings.HasPrefix(name, ".") || name == "node_modules" || name == "compiled_units" || name == "__pycache__" {
		return filepath.SkipDir
	}
	return nil
}

// isReferenceSource limits the reference search to source, config, and documentation files.
func isReferenceSource(entry fs.DirEntry) bool {
	// Symlinks may point outside the project.
	if !entry.Type().IsRegular() {
		return false
	}
	switch strings.ToLower(filepath.Ext(entry.Name())) {
	case ".go", ".py", ".ts", ".js", ".yaml", ".yml", ".json", ".toml", ".md":
		return true
	default:
		return false
	}
}
