// Scaffolds lifecycle/<name> in the one language that the project's lifecycle compiler reads.
package main

import (
	"fmt"
	"strings"

	"github.com/spf13/cobra"
	"harnest.dev/harnest/engine"
	"harnest.dev/harnest/internal/unitscaffold"
)

// runAddLifecycleResource creates one lifecycle file without breaking the project's build.
func runAddLifecycleResource(
	command *cobra.Command,
	scaffold agentResourceScaffold,
	project, language, requestedName string,
) error {
	// An omitted flag follows the project instead of the flag's display default.
	if !command.Flags().Changed("lang") {
		language = ""
	}
	resolved, err := resolveLifecycleLanguage(project, language)
	if err != nil {
		return err
	}
	chosen := lifecycleScaffoldFor(scaffold, resolved)
	created, normalized, err := addUnitResource(command.OutOrStdout(), project, requestedName, chosen)
	// Propagate validation or duplicate-file errors directly.
	if err != nil {
		return err
	}
	fmt.Fprintf(command.OutOrStdout(), "Added %s %q at %s\n", chosen.Kind, normalized, created)
	next := chosen.Next(normalized)
	if isLifecycleDefault(normalized) {
		next = lifecycleDefaultNext(project, normalized, resolved)
	}
	fmt.Fprintf(command.OutOrStdout(), "Next: %s\n", next)
	return nil
}

// resolveLifecycleLanguage picks the project's lifecycle language and refuses one its compiler would ignore.
func resolveLifecycleLanguage(project, requested string) (string, error) {
	resolved, err := normalizeLifecycleLanguage(requested)
	if err != nil {
		return "", err
	}
	required := requiredLifecycleLanguage(project)
	// Only one lifecycle language is compiled, and existing code decides which one.
	if resolved != "" && required != "" && resolved != required {
		return "", fmt.Errorf(
			"--lang %s does not fit this project: its agent or lifecycle code is written in %s, and only one language is compiled for lifecycle/",
			resolved, required,
		)
	}
	// Prefer the explicit choice, then existing code, then project manifests.
	for _, candidate := range []string{resolved, required} {
		if candidate != "" {
			return candidate, nil
		}
	}
	return detectNativeProjectUnitLanguage(project), nil
}

// normalizeLifecycleLanguage accepts the same language names as `harnest init`.
func normalizeLifecycleLanguage(language string) (string, error) {
	normalized, err := validateInitLanguage(language)
	if err != nil {
		return "", fmt.Errorf("--lang for lifecycle must be go, python, or ts, got %q", language)
	}
	return normalized, nil
}

// requiredLifecycleLanguage returns the language already compiled for the project, or "" while either would work.
func requiredLifecycleLanguage(project string) string {
	bundle, err := engine.LoadBundle(project)
	// Invalid projects are reported by the scaffold validation that follows.
	if err != nil {
		return ""
	}
	entry := strings.TrimSpace(bundle.Config.Spec.Entrypoint)
	// The checks run in the same order as the compiler, where Go code comes first.
	switch {
	case hasNativeGoBundle(bundle):
		return "go"
	case hasPythonAppOrLifecycle(project, entry, entry != ""):
		return "python"
	case hasNodeAppOrLifecycle(project, entry, entry != ""):
		return "ts"
	default:
		return ""
	}
}

// lifecycleScaffoldFor selects the template, extension and next step for one lifecycle language.
func lifecycleScaffoldFor(scaffold agentResourceScaffold, language string) agentResourceScaffold {
	scaffold.Next = func(string) string {
		return "customize the lifecycle phase in lifecycle/ and run `harnest test .`"
	}
	switch language {
	case "python":
		scaffold.Extension = ".py"
		scaffold.Source = func(name string) string { return renderLifecycleTemplate("py", name) }
	case "ts":
		scaffold.Extension = ".ts"
		scaffold.Source = func(name string) string { return renderLifecycleTemplate("js", name) }
		scaffold.Next = func(string) string { return nodeNext }
	default:
		scaffold.Extension = ".go"
		scaffold.Source = renderGoLifecycleSource
	}
	starter := scaffold.Source
	scaffold.Source = func(name string) string {
		// The name of a default file brings that file back instead of an empty hook.
		if isLifecycleDefault(name) {
			return renderLifecycleDefault(name, language)
		}
		return starter(name)
	}
	return scaffold
}

// renderLifecycleTemplate fills the Python or TypeScript lifecycle starter.
func renderLifecycleTemplate(suffix, name string) string {
	return unitscaffold.Render("add/lifecycle."+suffix+".tmpl", map[string]any{"Name": name})
}
