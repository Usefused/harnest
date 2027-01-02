// Works out the language a project was created in, so every `harnest add` command writes the same one.
package main

import (
	"os"
	"path/filepath"
	"strings"

	"gopkg.in/yaml.v3"

	"harnest.dev/harnest/engine"
)

// projectLanguage returns the language of the project's root agent: go, python, ts or js.
// The root agent is the file that `harnest init --lang` writes, so files added later in another language,
// and the manifests that come with them, never change the answer.
func projectLanguage(project string) string {
	// An agent made from a pack has its root agent inside the company CLI. The loaded agent contains both sides.
	if bundle, err := engine.LoadBundle(project); err == nil {
		project = bundle.Directory
	}
	entry := projectEntrypoint(project)
	switch nativeRootLanguage(project, entry, entry != "") {
	case "python":
		return "python"
	case "node":
		return nodeRootLanguage(resolveNodeAppEntry(project, entry, entry != ""))
	case "go":
		return "go"
	default:
		return declarativeProjectLanguage(project)
	}
}

// projectEntrypoint reads spec.entrypoint on its own. `harnest upgrade` also asks for the language of projects
// whose config.yaml no longer loads, and commands that need a valid project check that themselves.
func projectEntrypoint(project string) string {
	raw, err := os.ReadFile(filepath.Join(project, "config.yaml"))
	// A missing file is reported by the command's own project check.
	if err != nil {
		return ""
	}
	var config struct {
		Spec struct {
			Entrypoint string `yaml:"entrypoint"`
		} `yaml:"spec"`
	}
	// Invalid YAML has no entrypoint to follow.
	if yaml.Unmarshal(raw, &config) != nil {
		return ""
	}
	return strings.TrimSpace(config.Spec.Entrypoint)
}

// nodeRootLanguage tells a JavaScript root agent from a TypeScript one.
func nodeRootLanguage(entryFile string) string {
	switch filepath.Ext(entryFile) {
	case ".js", ".mjs":
		return "js"
	default:
		return "ts"
	}
}

// declarativeProjectLanguage covers projects without an agent file. `harnest init` writes those with go.mod, so
// Go stays the answer unless the only manifest belongs to another language.
func declarativeProjectLanguage(project string) string {
	// Checked first, so a pyproject.toml or package.json added for tooling does not switch a Go project.
	if fileExists(filepath.Join(project, "go.mod")) {
		return "go"
	}
	if fileExists(filepath.Join(project, "pyproject.toml")) {
		return "python"
	}
	if fileExists(filepath.Join(project, "package.json")) {
		return "ts"
	}
	return "go"
}
