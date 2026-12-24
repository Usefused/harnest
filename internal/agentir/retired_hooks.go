// Finds hook files left in the retired hooks/ folder so projects move them to lifecycle/ instead of losing them silently.
package agentir

import (
	"fmt"
	"os"
	"path/filepath"
	"sort"
	"strings"
)

// RetiredHooksFolder is the former second home for hooks. lifecycle/ is the only one now.
const RetiredHooksFolder = "hooks"

// RetiredHooksDirs lists agent directories ("." and "subagents/<name>") whose hooks/ folder still holds hook files.
func RetiredHooksDirs(absBase string) []string {
	var found []string
	for _, rel := range append([]string{"."}, subagentDirs(absBase)...) {
		// Ignore unrelated folders, such as one that holds only shell scripts for git.
		if holdsHookFile(filepath.Join(absBase, filepath.FromSlash(rel), RetiredHooksFolder)) {
			found = append(found, rel)
		}
	}
	return found
}

// subagentDirs lists public subagent folders relative to absBase in a stable order.
func subagentDirs(absBase string) []string {
	entries, err := os.ReadDir(filepath.Join(absBase, "subagents"))
	// An agent without subagents has nothing more to check.
	if err != nil {
		return nil
	}
	var out []string
	for _, entry := range entries {
		// Skip Go subagent files and ignored _example folders.
		if entry.IsDir() && isPublicEntryName(entry.Name()) {
			out = append(out, "subagents/"+entry.Name())
		}
	}
	sort.Strings(out)
	return out
}

// holdsHookFile reports whether dir directly contains a public file that the compiler used to read as a hook.
func holdsHookFile(dir string) bool {
	entries, err := os.ReadDir(dir)
	// A missing folder is the normal case.
	if err != nil {
		return false
	}
	for _, entry := range entries {
		// Match only the languages that hooks/ supported.
		if !entry.IsDir() && isPublicEntryName(entry.Name()) && isHookFileExt(filepath.Ext(entry.Name())) {
			return true
		}
	}
	return false
}

// isHookFileExt reports whether ext belongs to a language that can implement a hook.
func isHookFileExt(ext string) bool {
	switch strings.ToLower(ext) {
	case ".go", ".ts", ".js", ".py", ".yaml", ".yml", ".wasm":
		return true
	default:
		return false
	}
}

// rejectRetiredHooksFolders fails with the exact command that moves the files.
func rejectRetiredHooksFolders(absBase string) error {
	dirs := RetiredHooksDirs(absBase)
	// Nothing to move.
	if len(dirs) == 0 {
		return nil
	}
	return fmt.Errorf("%s is no longer read; hooks now live in lifecycle/. Run `harnest upgrade` in the agent folder to move the files",
		filepath.ToSlash(filepath.Join(dirs[0], RetiredHooksFolder))+"/")
}
