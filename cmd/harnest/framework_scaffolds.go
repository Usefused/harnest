// Starter files that differ by agent framework, read from one folder per framework under internal/pysource/files/init/frameworks/.

package main

import (
	"fmt"
	"path"
	"strings"
	"text/template"

	"harnest.dev/harnest/internal/frameworks"
	"harnest.dev/harnest/internal/pysource"
)

// Each default framework in the embedded catalogue has a folder of starter files under
// internal/pysource/files/init/frameworks/<name>/, so init itself names no
// framework:
//
//   - advanced/ holds the files `harnest init --mode advanced` writes, at least
//     agent.py (or agent.py.tmpl).
//   - starter/ optionally replaces shared starter files for every mode.
//
// Templates receive {{.Name}}, the agent's Python identifier. Adding a framework
// means adding its folder; TestEveryFrameworkHasAScaffold checks the two match.
const frameworkScaffoldRoot = "init/frameworks/"

// frameworkScaffoldFiles renders one framework's starter/ or advanced/ files,
// keyed by the path they are written to in the new agent.
func frameworkScaffoldFiles(framework, kind, identifier string) map[string]string {
	if !frameworks.Known(framework) {
		panic(fmt.Sprintf("framework %q has no init scaffold", framework))
	}
	folder := frameworkScaffoldRoot + framework + "/" + kind + "/"
	files := map[string]string{}
	for _, name := range pysource.Names(folder) {
		target := strings.TrimSuffix(strings.TrimPrefix(name, folder), ".tmpl")
		files[path.Clean(target)] = pysource.Source(name, map[string]any{"Name": identifier})
	}
	return files
}

// frameworkScaffoldSource returns one framework's rendered starter/ or
// advanced/ files for an agent, keyed by the path they are written to.
type frameworkScaffoldSource func(kind string) map[string]string

// embeddedFrameworkScaffold reads a default framework's files from internal/pysource.
func embeddedFrameworkScaffold(framework, identifier string) frameworkScaffoldSource {
	return func(kind string) map[string]string {
		return frameworkScaffoldFiles(framework, kind, identifier)
	}
}

// renderedFrameworkScaffold serves files that were already rendered, such as a
// plugin's scaffold; a nil map means the framework ships none.
func renderedFrameworkScaffold(files map[string]map[string]string) frameworkScaffoldSource {
	return func(kind string) map[string]string {
		return files[kind]
	}
}

// applyFrameworkStarterFiles lets the selected framework replace shared starter files.
func applyFrameworkStarterFiles(files map[string]string, source frameworkScaffoldSource) {
	for target, content := range source("starter") {
		files[target] = content
	}
}

// protectedScaffoldPaths are written by init from its own flags, so a plugin
// scaffold may not replace them (mirrors harnest.frameworks.scaffold).
var protectedScaffoldPaths = map[string]bool{"config.yaml": true, "harnest.lock": true, "pyproject.toml": true}

// renderPluginScaffold validates and renders the raw files a plugin adapter
// ships (as printed by `python -m harnest.frameworks scaffold`). Keys are
// "<kind>/<path>"; .tmpl files are Go templates that receive {{.Name}}, like
// the defaults' templates.
func renderPluginScaffold(raw map[string]string, identifier string) (map[string]map[string]string, error) {
	rendered := map[string]map[string]string{}
	for key, content := range raw {
		kind, target, err := pluginScaffoldTarget(key)
		if err != nil {
			return nil, err
		}
		if strings.HasSuffix(key, ".tmpl") {
			if content, err = renderPluginTemplate(key, content, identifier); err != nil {
				return nil, err
			}
		}
		if rendered[kind] == nil {
			rendered[kind] = map[string]string{}
		}
		rendered[kind][target] = content
	}
	return rendered, nil
}

// pluginScaffoldTarget splits a plugin scaffold key into its kind and the
// agent-relative path it is written to, refusing paths outside the agent or
// on files init owns.
func pluginScaffoldTarget(key string) (string, string, error) {
	kind, relative, found := strings.Cut(key, "/")
	target := path.Clean(strings.TrimSuffix(relative, ".tmpl"))
	if !found || (kind != "starter" && kind != "advanced") {
		return "", "", fmt.Errorf("plugin scaffold file %q must be under starter/ or advanced/", key)
	}
	if !writableScaffoldTarget(target) {
		return "", "", fmt.Errorf("plugin scaffold file %q may not be written to %s", key, target)
	}
	return kind, target, nil
}

// writableScaffoldTarget keeps a cleaned plugin scaffold path inside the agent
// and away from files and state the CLI owns.
func writableScaffoldTarget(target string) bool {
	escapes := path.IsAbs(target) || target == "." || target == ".." || strings.HasPrefix(target, "../")
	owned := protectedScaffoldPaths[target] || target == ".harnest" || strings.HasPrefix(target, ".harnest/")
	return !escapes && !owned
}

// renderPluginTemplate fills {{.Name}} in one plugin template; any other field
// is an error rather than an empty string.
func renderPluginTemplate(name, content, identifier string) (string, error) {
	parsed, err := template.New(name).Option("missingkey=error").Parse(content)
	if err != nil {
		return "", fmt.Errorf("plugin scaffold template %s: %w", name, err)
	}
	var output strings.Builder
	if err := parsed.Execute(&output, map[string]any{"Name": identifier}); err != nil {
		return "", fmt.Errorf("plugin scaffold template %s: %w", name, err)
	}
	return output.String(), nil
}
