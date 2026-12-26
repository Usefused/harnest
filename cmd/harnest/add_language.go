// `harnest add tool|task|cron --lang go|ts|js`: scaffolds compiled units and
// the agent's go.mod or package.json on first use.

package main

import (
	"fmt"
	"io"
	"os"
	"path/filepath"
	"regexp"
	"sort"
	"strings"

	"harnest.dev/harnest/internal/unitscaffold"
)

// unitLanguage describes one compiled language `harnest add --lang` supports.
type unitLanguage struct {
	Extension string
	Template  string
	Next      string
	// Manifests maps project files created on first use to their templates.
	Manifests map[string]string
}

const nodeNext = "run `harnest units sync` and `npm install` once, then `harnest test .`; Node.js 18+ must be on PATH"

// unitLanguages maps --lang values to their scaffolds. TypeScript and
// JavaScript share templates written in the common subset of both.
var unitLanguages = map[string]unitLanguage{
	"go": {
		Extension: ".go", Template: ".go.tmpl",
		Next:      "run `harnest units sync` once for editor support, then `harnest test .`; Go 1.22+ must be on PATH",
		Manifests: map[string]string{"go.mod": "add/go.mod.tmpl"},
	},
	"ts": {
		Extension: ".ts", Template: ".js.tmpl", Next: nodeNext,
		Manifests: map[string]string{"package.json": "add/package.json.tmpl", "tsconfig.json": "add/tsconfig.json.tmpl"},
	},
	"js": {
		Extension: ".js", Template: ".js.tmpl", Next: nodeNext,
		Manifests: map[string]string{"package.json": "add/package.json.tmpl"},
	},
}

// unitSourceExtensions lists every language a tool, task, or cron may use, so
// a name cannot be claimed twice in one folder.
var unitSourceExtensions = []string{".py", ".go", ".ts", ".js", ".yaml", ".wasm"}

var packageNameUnsafe = regexp.MustCompile(`[^a-z0-9._-]+`)

// supportsUnitLanguages reports whether a resource kind can use --lang.
func supportsUnitLanguages(kind string) bool {
	return kind == "tool" || kind == "task"
}

// compiledLanguage resolves --lang; ok is false for Python, the default.
func compiledLanguage(language string) (unitLanguage, bool, error) {
	if language == "" || language == "python" {
		return unitLanguage{}, false, nil
	}
	chosen, known := unitLanguages[language]
	if !known {
		return unitLanguage{}, false, fmt.Errorf("--lang must be python, go, ts, or js, got %q", language)
	}
	return chosen, true, nil
}

// scaffoldForLanguage swaps a Python scaffold for a compiled language's template.
func scaffoldForLanguage(scaffold agentResourceScaffold, language string) (agentResourceScaffold, error) {
	chosen, compiled, err := compiledLanguage(language)
	if err != nil || !compiled {
		return scaffold, err
	}
	kind := scaffold.Kind
	scaffold.Extension = chosen.Extension
	scaffold.Source = func(name string) string { return renderUnitTemplate(kind, chosen, name, "") }
	scaffold.Next = func(string) string { return chosen.Next }
	return scaffold, nil
}

// renderUnitTemplate fills one compiled-language template.
func renderUnitTemplate(kind string, language unitLanguage, name, schedule string) string {
	return unitscaffold.Render("add/"+kind+language.Template, map[string]any{"Name": name, "Schedule": schedule})
}

// addUnitResource creates the unit file and, for a language's first unit, its
// project files (go.mod, package.json, tsconfig.json).
func addUnitResource(
	out io.Writer, project, requestedName string, scaffold agentResourceScaffold,
) (string, string, error) {
	created, name, err := addAgentResource(project, requestedName, scaffold)
	if err != nil {
		return created, name, err
	}
	for _, language := range unitLanguages {
		if language.Extension != scaffold.Extension {
			continue
		}
		root := filepath.Dir(filepath.Dir(created))
		manifests, err := ensureFiles(root, language.Manifests)
		for _, manifest := range manifests {
			fmt.Fprintf(out, "Created %s for the agent's %s units\n", manifest, strings.TrimPrefix(language.Extension, "."))
		}
		// Extract the embedded Go SDK when scaffolding Go code so editors resolve imports offline immediately.
		if err == nil && language.Extension == ".go" {
			err = ensureNativeGoSDKExtracted(root)
		}
		return created, name, err
	}
	return created, name, nil
}

// ensureFiles writes each missing project file from its template. Existing
// files are left exactly as written; the compiler builds from private copies.
func ensureFiles(root string, files map[string]string) ([]string, error) {
	names := make([]string, 0, len(files))
	for name := range files {
		names = append(names, name)
	}
	sort.Strings(names)
	var created []string
	for _, name := range names {
		path := filepath.Join(root, name)
		if _, err := os.Lstat(path); err == nil {
			continue
		} else if !os.IsNotExist(err) {
			return created, fmt.Errorf("inspect %s: %w", name, err)
		}
		source := unitscaffold.Render(files[name], map[string]any{"Module": packageName(filepath.Base(root))})
		if err := createScaffoldFile(path, source); err != nil {
			return created, err
		}
		created = append(created, path)
	}
	return created, nil
}

// packageName derives a valid Go module path or npm package name from the
// agent folder name.
func packageName(folder string) string {
	name := strings.Trim(packageNameUnsafe.ReplaceAllString(strings.ToLower(folder), "-"), "-._")
	if name == "" {
		return "agent"
	}
	return name
}
