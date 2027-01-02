// Scaffolds lifecycle/<name>: a hook in any language, or one of the default feature files.
package main

import (
	"fmt"

	"github.com/spf13/cobra"
	"harnest.dev/harnest/internal/unitscaffold"
)

// runAddLifecycleResource scaffolds lifecycle/<name>.{go,py,ts,js} in the project's language.
func runAddLifecycleResource(
	command *cobra.Command,
	scaffold agentResourceScaffold,
	project, requestedName string,
) error {
	language := projectLanguage(project)
	chosen := lifecycleScaffoldFor(scaffold, language)
	created, normalized, err := addUnitResource(command.OutOrStdout(), project, requestedName, chosen)
	// Propagate validation or duplicate-file errors directly.
	if err != nil {
		return err
	}
	fmt.Fprintf(command.OutOrStdout(), "Added %s %q at %s\n", chosen.Kind, normalized, created)
	next := chosen.Next(normalized)
	if isLifecycleDefault(normalized) {
		next = lifecycleDefaultNext(project, normalized, language)
		if err := keepUserDataOutOfGit(command.OutOrStdout(), project); err != nil {
			return err
		}
	}
	fmt.Fprintf(command.OutOrStdout(), "Next: %s\n", next)
	return nil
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
	case "ts", "js":
		scaffold.Extension = "." + language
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
