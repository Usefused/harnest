// Builds a team's Go files inside the pack's Go module and refuses Go code that registers hooks.
package packagent

import (
	"fmt"
	"go/ast"
	"go/parser"
	"go/token"
	"io/fs"
	"os"
	"path/filepath"
	"regexp"
	"slices"
	"strconv"
	"strings"
)

const goSDKPath = "github.com/usefused/harnest/sdk/go"

var (
	goModuleLine  = regexp.MustCompile(`(?m)^module\s+"?([^\s"]+)`)
	goRequireLine = regexp.MustCompile(`(?m)^\s*(?:require\s+)?([^\s()]+\.[^\s()]+)\s+(v\S+)`)
	// hookFunctions change the whole agent from any package, because Go runs init() in every file it compiles.
	hookFunctions = regexp.MustCompile(`^(After|Before|On|HTTPAgent|HTTPScope|Lifecycle|Register|Configure|NewHook|DefaultRegistry|ResetDefaultRegistry)`)
)

// mergeGo combines the Go modules of both agents after all files are in place.
func (c *composer) mergeGo() error {
	files, err := goFiles(c.Project)
	if err != nil {
		return err
	}
	for _, rel := range files {
		if err := c.checkGoFile(rel); err != nil {
			return err
		}
	}
	projectMod, err := os.ReadFile(filepath.Join(c.Project, "go.mod"))
	// Without a module of its own, the team's Go code cannot import its own packages.
	if os.IsNotExist(err) {
		return nil
	}
	if err != nil {
		return err
	}
	baseMod, err := os.ReadFile(filepath.Join(c.Base, "go.mod"))
	if os.IsNotExist(err) {
		return c.copyGoModule()
	}
	if err != nil {
		return err
	}
	return c.joinGoModules(string(baseMod), string(projectMod), files)
}

// copyGoModule uses the team's module as it is, because the pack has none.
func (c *composer) copyGoModule() error {
	for _, name := range []string{"go.mod", "go.sum"} {
		if exists(filepath.Join(c.Project, name)) {
			if err := copyFile(filepath.Join(c.Project, name), filepath.Join(c.Dest, name)); err != nil {
				return err
			}
		}
	}
	return nil
}

// joinGoModules keeps the pack's module, adds the team's dependencies, and points the team's imports at it.
func (c *composer) joinGoModules(baseMod, projectMod string, files []string) error {
	required := map[string]bool{goSDKPath: true}
	for _, match := range goRequireLine.FindAllStringSubmatch(baseMod, -1) {
		required[match[1]] = true
	}
	joined := strings.TrimRight(baseMod, "\n") + "\n"
	for _, match := range goRequireLine.FindAllStringSubmatch(projectMod, -1) {
		// The pack's version wins, so adding a tool never changes what the original was tested with.
		if !required[match[1]] {
			required[match[1]] = true
			joined += fmt.Sprintf("\nrequire %s %s\n", match[1], match[2])
		}
	}
	if err := os.WriteFile(filepath.Join(c.Dest, "go.mod"), []byte(joined), 0o644); err != nil {
		return err
	}
	if err := c.joinGoSums(); err != nil {
		return err
	}
	from, to := moduleName(projectMod), moduleName(baseMod)
	for _, rel := range files {
		if err := rewriteImports(filepath.Join(c.Dest, rel), from, to); err != nil {
			return err
		}
	}
	return nil
}

// joinGoSums keeps the checksums of both modules.
func (c *composer) joinGoSums() error {
	seen := map[string]bool{}
	var lines []string
	for _, dir := range []string{c.Base, c.Project} {
		data, err := os.ReadFile(filepath.Join(dir, "go.sum"))
		if err != nil && !os.IsNotExist(err) {
			return err
		}
		for _, line := range strings.Split(string(data), "\n") {
			if line != "" && !seen[line] {
				seen[line] = true
				lines = append(lines, line)
			}
		}
	}
	if len(lines) == 0 {
		return nil
	}
	return os.WriteFile(filepath.Join(c.Dest, "go.sum"), []byte(strings.Join(lines, "\n")+"\n"), 0o644)
}

// moduleName reads the module path of a go.mod file.
func moduleName(source string) string {
	if match := goModuleLine.FindStringSubmatch(source); match != nil {
		return match[1]
	}
	return ""
}

// goFiles lists the Go files in the folders that a team may add to.
func goFiles(project string) ([]string, error) {
	var files []string
	for _, dir := range additiveDirs {
		root := filepath.Join(project, filepath.FromSlash(dir))
		if !exists(root) {
			continue
		}
		err := filepath.WalkDir(root, func(path string, entry fs.DirEntry, err error) error {
			if err != nil {
				return err
			}
			if skipEntry(entry) && entry.IsDir() {
				return filepath.SkipDir
			}
			// The compiler ignores files that start with an underscore.
			if entry.IsDir() || filepath.Ext(path) != ".go" || strings.HasPrefix(entry.Name(), "_") {
				return nil
			}
			rel, err := filepath.Rel(project, path)
			files = append(files, rel)
			return err
		})
		if err != nil {
			return nil, err
		}
	}
	return files, nil
}

// HasGoCode reports whether a team wrote Go of its own, which must be built together with the original's.
func HasGoCode(project string) (bool, error) {
	files, err := goFiles(project)
	return len(files) > 0, err
}

// checkGoFile refuses calls that would add a hook or replace a part of the agent from inside a tool file.
func (c *composer) checkGoFile(rel string) error {
	set := token.NewFileSet()
	file, err := parser.ParseFile(set, filepath.Join(c.Project, rel), nil, parser.SkipObjectResolution)
	if err != nil {
		return err
	}
	sdk := sdkNames(file)
	ast.Inspect(file, func(node ast.Node) bool {
		selector, ok := node.(*ast.SelectorExpr)
		if !ok {
			return true
		}
		if name, ok := selector.X.(*ast.Ident); ok && slices.Contains(sdk, name.Name) && hookFunctions.MatchString(selector.Sel.Name) {
			c.conflict("%s:%d: only the pack can call harnest.%s", filepath.ToSlash(rel), set.Position(node.Pos()).Line, selector.Sel.Name)
		}
		return true
	})
	return nil
}

// sdkNames returns the names under which a file imports the Harnest SDK.
func sdkNames(file *ast.File) []string {
	var names []string
	for _, spec := range file.Imports {
		path, err := strconv.Unquote(spec.Path.Value)
		if err != nil || path != goSDKPath+"/harnest" {
			continue
		}
		if spec.Name != nil {
			names = append(names, spec.Name.Name)
		} else {
			names = append(names, "harnest")
		}
	}
	return names
}

// rewriteImports changes imports of the team's own packages to the module that they are built in.
func rewriteImports(path, from, to string) error {
	source, err := os.ReadFile(path)
	if err != nil || from == "" || from == to {
		return err
	}
	set := token.NewFileSet()
	file, err := parser.ParseFile(set, path, source, parser.ImportsOnly)
	if err != nil {
		return err
	}
	// Work backwards, so earlier positions stay valid.
	for _, spec := range slices.Backward(file.Imports) {
		imported, err := strconv.Unquote(spec.Path.Value)
		if err != nil || !strings.HasPrefix(imported, from+"/") {
			continue
		}
		start, end := set.Position(spec.Path.Pos()).Offset, set.Position(spec.Path.End()).Offset
		replacement := strconv.Quote(to + strings.TrimPrefix(imported, from))
		source = slices.Concat(source[:start], []byte(replacement), source[end:])
	}
	return os.WriteFile(path, source, 0o644)
}
