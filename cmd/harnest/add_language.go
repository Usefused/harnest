// Scaffolds tools, tasks and cron jobs in the project's language, with its go.mod or package.json on first use.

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

// unitLanguage describes one compiled language that a project can use.
type unitLanguage struct {
	Extension string
	// Template is the ending of the unit templates. Go units render from renderNativeGoFolderUnitSource instead.
	Template string
	Next     string
	// Manifests maps project files created on first use to their templates.
	Manifests map[string]string
}

const nodeNext = "run `harnest units sync` and `npm install` once, then `harnest test .`; Node.js 18+ must be on PATH"

// unitLanguages maps the compiled project languages to their scaffolds. Python is absent because its units need no
// build. TypeScript and JavaScript share templates written in the common subset of both.
var unitLanguages = map[string]unitLanguage{
	"go": {
		Extension: ".go", Next: "run `harnest test .`; Go 1.22+ must be on PATH",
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

// unitOptions carries the settings only cron templates read.
type unitOptions struct {
	Schedule              string
	Dynamic, AgentManaged bool
}

// unitScaffold fills in the source, extension and next step of a tool, task or cron job for the project's language.
func unitScaffold(scaffold agentResourceScaffold, language string, options unitOptions) agentResourceScaffold {
	kind, template := scaffold.Kind, ".py.tmpl"
	// Python keeps the scaffold's own next step and the default extension.
	if chosen, compiled := unitLanguages[language]; compiled {
		template = chosen.Template
		scaffold.Extension = chosen.Extension
		scaffold.Next = func(string) string { return chosen.Next }
	}
	scaffold.Source = func(name string) string {
		if language == "go" {
			return renderNativeGoFolderUnitSource(kind, name, options.Schedule)
		}
		return unitscaffold.Render("add/"+kind+template, map[string]any{
			"Name": name, "Schedule": options.Schedule, "Dynamic": options.Dynamic, "AgentManaged": options.AgentManaged,
		})
	}
	return scaffold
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
