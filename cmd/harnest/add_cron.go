// `harnest add cron NAME`: scaffolds a scheduled task in the agent's cron/ folder.

package main

import (
	"fmt"

	"github.com/spf13/cobra"
	"harnest.dev/harnest/engine"
	"harnest.dev/harnest/internal/pysource"
)

// newAddCronCommand creates one scheduled function without a separate task file.
func (a *application) newAddCronCommand() *cobra.Command {
	var project, schedule, language string
	var dynamic bool
	command := &cobra.Command{
		Use:   "cron NAME",
		Short: "Add a scheduled function with its own queued task",
		Long: `Add a @cron function in cron/ for ADK or LangGraph, in either authoring mode.
The scheduler runs locally by default. Use @durable.cron with persistent
storage to resume after a restart. The default schedule runs daily at 09:00 UTC.
Use --dynamic to set the schedule later with harnest.cron.create.`,
		Example: "  harnest add cron daily-report --schedule '0 9 * * 1-5'\n  harnest add cron reminder --dynamic",
		Args:    cobra.ExactArgs(1),
		RunE: func(command *cobra.Command, arguments []string) error {
			// Dynamic targets cannot simultaneously carry a fixed cron expression.
			if dynamic && command.Flags().Changed("schedule") {
				return fmt.Errorf("--dynamic and --schedule cannot be combined")
			}
			// Validate fixed schedules up front before writing any scaffold file.
			if !dynamic {
				// Reject malformed five-column cron expressions before scaffolding files.
				if err := engine.ValidateCronSchedule(schedule); err != nil {
					return fmt.Errorf("--schedule: %w", err)
				}
			}
			resolvedLang := resolveDefaultUnitLanguage(command, project, language)
			scaffold, err := cronScaffoldForProject(project, schedule, dynamic, resolvedLang)
			// Reject invalid --lang or --dynamic combinations before writing files.
			if err != nil {
				return err
			}
			created, name, err := addUnitResource(command.OutOrStdout(), project, arguments[0], scaffold)
			// Abort on project validation or duplicate cron unit collisions.
			if err != nil {
				return err
			}
			fmt.Fprintf(command.OutOrStdout(), "Added cron %q at %s\n", name, created)
			// Use language-specific guidance for compiled cron units, else Python guidance.
			if scaffold.Next != nil {
				fmt.Fprintf(command.OutOrStdout(), "Next: %s\n", scaffold.Next(name))
			} else {
				fmt.Fprintln(command.OutOrStdout(), "Implement the function, then run harnest serve . from the agent folder.")
			}
			return nil
		},
	}
	command.Flags().StringVar(&project, "project", ".", "Harnest agent root containing config.yaml")
	command.Flags().StringVar(&schedule, "schedule", "0 9 * * *", "five-column UTC cron expression")
	command.Flags().BoolVar(&dynamic, "dynamic", false, "create a target without a fixed schedule")
	command.Flags().StringVar(&language, "lang", "python", "unit language: python, go, ts, js, yaml, or wasm")
	return command
}

// cronScaffoldForProject enables yaml and wasm cron scaffolds on native Go bundles without altering Python behavior.
func cronScaffoldForProject(project, schedule string, dynamic bool, language string) (agentResourceScaffold, error) {
	if language == "yaml" || language == "wasm" {
		if !isNativeProjectRoot(project) {
			return agentResourceScaffold{}, fmt.Errorf("--lang %s is only supported for native Go (harnest) bundles", language)
		}
		if dynamic {
			return agentResourceScaffold{}, fmt.Errorf("--dynamic is only available for Python cron jobs; give a --schedule")
		}
		base := agentResourceScaffold{Kind: "cron", Directory: "cron"}
		return nativeScaffoldForLanguage(base, language)
	}
	if language == "go" && isNativeProjectRoot(project) {
		if dynamic {
			return agentResourceScaffold{}, fmt.Errorf("--dynamic is only available for Python cron jobs; give a --schedule")
		}
		base := agentResourceScaffold{Kind: "cron", Directory: "cron"}
		return nativeScaffoldForProjectLanguage(project, base, language, schedule)
	}
	return cronScaffold(schedule, dynamic, language)
}

// cronScaffold selects the Python or compiled-language cron scaffold template.
func cronScaffold(schedule string, dynamic bool, language string) (agentResourceScaffold, error) {
	scaffold := agentResourceScaffold{Kind: "cron", Directory: "cron", Source: func(name string) string {
		return cronResourceSource(name, schedule, dynamic)
	}}
	chosen, compiled, err := compiledLanguage(language)
	// Return early for default Python scaffolds or invalid language names.
	if err != nil || !compiled {
		return scaffold, err
	}
	// Compiled cron units always require a static schedule declared in code.
	if dynamic {
		return scaffold, fmt.Errorf("--dynamic is only available for Python cron jobs; give a --schedule")
	}
	scaffold, err = scaffoldForLanguage(scaffold, language)
	scaffold.Source = func(name string) string { return renderUnitTemplate("cron", chosen, name, schedule) }
	return scaffold, err
}

// cronResourceSource keeps fixed and dynamic targets on the same task contract.
func cronResourceSource(name, schedule string, dynamic bool) string {
	return pysource.Render("add/cron.py.tmpl", map[string]any{"Name": name, "Schedule": schedule, "Dynamic": dynamic})
}
