// Package packagent combines a pack's original agent with the files a team adds, and refuses changes to the original.
package packagent

import (
	"fmt"
	"io/fs"
	"os"
	"path/filepath"
	"slices"
	"strings"
)

// Options names the folders to combine and the pack to mention in errors.
type Options struct {
	Pack    string // Original agent's name and version, for example "support-agent 1.0.0".
	Base    string // Folder of the original agent.
	Project string // Folder of the team's agent.
	Dest    string // Empty folder that receives the complete agent.
}

// ConflictError lists every part of a pack that a project tries to change.
type ConflictError struct {
	Pack  string
	Parts []string
}

// Error explains all conflicts at once, so a team does not fix them one build at a time.
func (e *ConflictError) Error() string {
	return fmt.Sprintf("this agent changes parts that are fixed by pack %s:\n  - %s", e.Pack, strings.Join(e.Parts, "\n  - "))
}

// additiveDirs hold one resource for each file or folder, so a team can add entries but not replace any.
var additiveDirs = []string{
	"tools", "skills", "subagents", "mcp", "tasks", "cron", "agent-plugins", "sandbox", "lib", "models",
	"tests/unit", "tests/smoke", "tests/evals",
}

// teamFiles identify the team's own agent and replace the original's.
var teamFiles = []string{"agent-card.yaml", "harnest-packs.lock"}

// dependencyFiles only list packages to install on the team's machine, so the team's copy is used.
var dependencyFiles = []string{"package.json", "package-lock.json", "tsconfig.json", "pyproject.toml", "uv.lock"}

// DependencyFiles returns the package lists that a new project needs its own copy of.
func DependencyFiles() []string {
	return slices.Clone(dependencyFiles)
}

type composer struct {
	Options
	conflicts []string
}

// Compose writes the complete agent into opts.Dest, or returns a ConflictError without a usable result.
func Compose(opts Options) error {
	c := &composer{Options: opts}
	if err := copyTree(opts.Base, opts.Dest); err != nil {
		return fmt.Errorf("copy pack %s: %w", opts.Pack, err)
	}
	entries, err := os.ReadDir(opts.Project)
	if err != nil {
		return err
	}
	for _, entry := range entries {
		if err := c.addRootEntry(entry); err != nil {
			return err
		}
	}
	if err := c.mergeGo(); err != nil {
		return err
	}
	if len(c.conflicts) > 0 {
		return &ConflictError{Pack: opts.Pack, Parts: c.conflicts}
	}
	return nil
}

// conflict records one refused change.
func (c *composer) conflict(format string, args ...any) {
	c.conflicts = append(c.conflicts, fmt.Sprintf(format, args...))
}

// addRootEntry applies one file or folder from the root of the team's agent.
func (c *composer) addRootEntry(entry fs.DirEntry) error {
	name := entry.Name()
	source := filepath.Join(c.Project, name)
	switch {
	case ignoredAtRoot(entry, source):
		return nil
	case entry.Type()&fs.ModeSymlink != 0:
		c.conflict("%s is a symbolic link", name)
		return nil
	case name == "config.yaml":
		return c.mergeConfig()
	case slices.Contains(teamFiles, name) || slices.Contains(dependencyFiles, name):
		return copyFile(source, filepath.Join(c.Dest, name))
	case entry.IsDir():
		return c.addRootDir(name)
	default:
		return c.addRootFile(name)
	}
}

// ignoredAtRoot leaves out files that never reach the agent. mergeGo handles the module files once all Go files are copied.
func ignoredAtRoot(entry fs.DirEntry, path string) bool {
	return skipEntry(entry) || isCompiledOutput(path) || isDocument(entry.Name()) || slices.Contains([]string{"go.mod", "go.sum"}, entry.Name())
}

// addRootFile accepts new data files and refuses code or instructions, because either would redefine the root agent.
func (c *composer) addRootFile(name string) error {
	if name == "instructions.md" || slices.Contains([]string{".go", ".py", ".ts", ".js", ".mts", ".mjs"}, filepath.Ext(name)) {
		c.conflict("%s: the root agent comes from the pack", name)
		return nil
	}
	if exists(filepath.Join(c.Base, name)) {
		c.conflict("%s: the pack already has this file", name)
		return nil
	}
	return copyFile(filepath.Join(c.Project, name), filepath.Join(c.Dest, name))
}

// addRootDir routes one root folder of the team's agent.
func (c *composer) addRootDir(name string) error {
	switch {
	case name == "lifecycle" || name == "extensions":
		return c.refuseHooks(name)
	case name == "tests":
		return c.addTests()
	case slices.Contains(additiveDirs, name):
		return c.addResources(name)
	case exists(filepath.Join(c.Base, name)):
		c.conflict("%s/: the pack already has this folder", name)
		return nil
	default:
		return copyTree(filepath.Join(c.Project, name), filepath.Join(c.Dest, name))
	}
}

// refuseHooks blocks folders whose code runs around every turn and could rewrite the original's behavior.
func (c *composer) refuseHooks(name string) error {
	entries, err := os.ReadDir(filepath.Join(c.Project, name))
	if err != nil {
		return err
	}
	for _, entry := range entries {
		// Guides and examples are never compiled.
		if skipEntry(entry) || strings.HasPrefix(entry.Name(), "_") {
			continue
		}
		c.conflict("%s/%s: only the pack can have lifecycle hooks and extensions", name, entry.Name())
	}
	return nil
}

// addTests combines each test suite, so the original's tests also run for the team's agent.
func (c *composer) addTests() error {
	entries, err := os.ReadDir(filepath.Join(c.Project, "tests"))
	if err != nil {
		return err
	}
	for _, entry := range entries {
		rel := "tests/" + entry.Name()
		if entry.IsDir() && slices.Contains(additiveDirs, rel) {
			if err := c.addResources(rel); err != nil {
				return err
			}
		} else if err := c.addResource("tests", entry, nil); err != nil {
			return err
		}
	}
	return nil
}

// addResources adds each entry of one resource folder unless the pack already has a resource with that name.
func (c *composer) addResources(dir string) error {
	taken := resourceNames(filepath.Join(c.Base, filepath.FromSlash(dir)))
	entries, err := os.ReadDir(filepath.Join(c.Project, filepath.FromSlash(dir)))
	if err != nil {
		return err
	}
	for _, entry := range entries {
		if err := c.addResource(dir, entry, taken); err != nil {
			return err
		}
	}
	return nil
}

// addResource copies one tool, skill, subagent or similar entry.
func (c *composer) addResource(dir string, entry fs.DirEntry, taken map[string]string) error {
	name := entry.Name()
	source := filepath.Join(c.Project, filepath.FromSlash(dir), name)
	target := filepath.Join(c.Dest, filepath.FromSlash(dir), name)
	switch {
	case skipEntry(entry):
		return nil
	case entry.Type()&fs.ModeSymlink != 0:
		c.conflict("%s/%s is a symbolic link", dir, name)
		return nil
	case strings.HasPrefix(name, "_") && exists(target):
		// Folder guides and __init__.py exist on both sides and define no resource.
		return nil
	case taken[resourceName(name)] != "":
		c.conflict("%s/%s: the pack already has %s/%s", dir, name, dir, taken[resourceName(name)])
		return nil
	case entry.IsDir():
		return copyTree(source, target)
	default:
		return copyFile(source, target)
	}
}

// resourceNames indexes the public entries of a pack folder by the name that Harnest gives the resource.
func resourceNames(dir string) map[string]string {
	names := map[string]string{}
	entries, _ := os.ReadDir(dir)
	for _, entry := range entries {
		if !strings.HasPrefix(entry.Name(), "_") {
			names[resourceName(entry.Name())] = entry.Name()
		}
	}
	return names
}

// resourceName ignores the language and spelling, so refund-order.py cannot shadow refund_order.go.
func resourceName(entry string) string {
	stem, _, _ := strings.Cut(entry, ".")
	return strings.ToLower(strings.ReplaceAll(stem, "-", "_"))
}

// skipEntry leaves out hidden files, such as .env and .harnest, and installed packages.
func skipEntry(entry fs.DirEntry) bool {
	name := entry.Name()
	return strings.HasPrefix(name, ".") || slices.Contains([]string{"node_modules", "venv", "__pycache__"}, name)
}

// isDocument reports files that describe a repository and never reach the agent.
func isDocument(name string) bool {
	upper := strings.ToUpper(name)
	for _, prefix := range []string{"README", "LICENSE", "CHANGELOG"} {
		if strings.HasPrefix(upper, prefix) {
			return true
		}
	}
	return false
}

// isCompiledOutput recognizes a folder written by `harnest compile`.
func isCompiledOutput(dir string) bool {
	return exists(filepath.Join(dir, "harnest-build-report.json"))
}

// exists reports whether anything is at path.
func exists(path string) bool {
	_, err := os.Lstat(path)
	return err == nil
}

// copyTree copies the regular files below source.
func copyTree(source, target string) error {
	return filepath.WalkDir(source, func(path string, entry fs.DirEntry, err error) error {
		if err != nil {
			return err
		}
		rel, err := filepath.Rel(source, path)
		if err != nil {
			return err
		}
		destination := filepath.Join(target, rel)
		// The root may itself be a hidden cache folder.
		if path != source && skipEntry(entry) {
			if entry.IsDir() {
				return filepath.SkipDir
			}
			return nil
		}
		if entry.IsDir() {
			return os.MkdirAll(destination, 0o755)
		}
		// A link could pull in files from outside the agent.
		if !entry.Type().IsRegular() {
			return fmt.Errorf("%s is not a regular file", path)
		}
		return copyFile(path, destination)
	})
}

// copyFile copies one file with its permissions.
func copyFile(source, target string) error {
	info, err := os.Stat(source)
	if err != nil {
		return err
	}
	data, err := os.ReadFile(source)
	if err != nil {
		return err
	}
	if err := os.MkdirAll(filepath.Dir(target), 0o755); err != nil {
		return err
	}
	return os.WriteFile(target, data, info.Mode().Perm())
}
