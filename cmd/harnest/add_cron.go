// Package main scaffolds fixed cron handlers and dynamic targets in the agent's cron folder.
package main

import (
	"fmt"
	"strings"

	"github.com/spf13/cobra"
	"harnest.dev/harnest/engine"
)

// cronFlags keeps scheduling authority separate from the choice of execution target.
type cronFlags struct {
	dynamic, managed, turn bool
	task                   string
}

// newAddCronCommand creates a fixed handler or an explicitly authorized dynamic target.
func (a *application) newAddCronCommand() *cobra.Command {
	var project, schedule string
	var flags cronFlags
	command := &cobra.Command{
		Use:   "cron NAME",
		Short: "Add a scheduled function with its own queued task",
		Long: `Add a fixed UTC job or an approved dynamic target in cron/.
Custom tools can schedule registered tasks or inline callbacks directly
without adding a cron file. Use --dynamic to declare a separate target.
Add --agent-managed to let the root Loop agent manage jobs for that target.
Use --task for a registered task or --agent-turn for a future prompt.`,
		Example: "  harnest add cron daily-report --schedule '0 9 * * 1-5'\n  harnest add cron reminder --dynamic --agent-turn --agent-managed",
		Args:    cobra.ExactArgs(1),
		RunE: func(command *cobra.Command, arguments []string) error {
			// Reject incompatible options before creating a file.
			if err := flags.validate(command); err != nil {
				return err
			}
			// Validate fixed schedules up front before writing any scaffold file.
			if !flags.dynamic {
				// Reject malformed five-column cron expressions before scaffolding files.
				if err := engine.ValidateCronSchedule(schedule); err != nil {
					return fmt.Errorf("--schedule: %w", err)
				}
			}
			scaffold, err := flags.scaffold(schedule, projectLanguage(project))
			// Reject a dynamic job without a target before writing files.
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
	command.Flags().BoolVar(&flags.managed, "agent-managed", false, "expose this dynamic target to the root Loop agent")
	command.Flags().BoolVar(&flags.turn, "agent-turn", false, "run a future prompt in this session (requires --dynamic)")
	command.Flags().StringVar(&flags.task, "task", "", "registered task ID to schedule (requires --dynamic)")
	command.Flags().BoolVar(&flags.dynamic, "dynamic", false, "create a target without a fixed schedule")
	// A target can invoke exactly one executor.
	command.MarkFlagsMutuallyExclusive("task", "agent-turn")
	return command
}

// validate rejects accidental opt-in and ambiguous target declarations.
func (f cronFlags) validate(cmd *cobra.Command) error {
	// The default expression is ignored for dynamic jobs, but explicit schedules conflict.
	if f.dynamic && cmd.Flags().Changed("schedule") {
		return fmt.Errorf("--dynamic and --schedule cannot be combined")
	}
	// Choosing a target or its access mode must not silently enable scheduling.
	if !f.dynamic && (f.managed || f.turn || f.task != "") {
		return fmt.Errorf("--agent-managed, --task and --agent-turn require --dynamic")
	}
	// Catch an empty explicit task flag before falling back to a new handler.
	if cmd.Flags().Changed("task") && strings.TrimSpace(f.task) == "" {
		return fmt.Errorf("--task requires a task ID")
	}
	return nil
}

// scaffold uses language-independent declarations for existing tasks and future turns.
func (f cronFlags) scaffold(schedule, language string) (agentResourceScaffold, error) {
	// A reference target needs no new executable handler.
	if f.turn || f.task != "" {
		return agentResourceScaffold{Kind: "cron", Directory: "cron", Extension: ".yaml", Source: f.targetSource, Next: func(string) string { return "Run harnest serve . from the agent folder." }}, nil
	}
	return f.handler(schedule, language)
}

// targetSource emits only the opted-in capabilities for this alias.
func (f cronFlags) targetSource(name string) string {
	target := "agentTurn: true"
	// Task IDs are quoted so they cannot introduce extra YAML keys.
	if f.task != "" {
		target = fmt.Sprintf("task: %q", strings.TrimSpace(f.task))
	}
	return fmt.Sprintf("name: %q\ndynamic: true\nagentManaged: %t\n%s\n", name, f.managed, target)
}

// handler scaffolds a new job in the project's language.
func (f cronFlags) handler(schedule, language string) (agentResourceScaffold, error) {
	// The Go SDK has no handler of its own for a dynamic target, only a task or a future turn.
	if f.dynamic && language == "go" {
		return agentResourceScaffold{}, fmt.Errorf(
			"--dynamic needs a target in Go: add --task TASK_ID to schedule a task from tasks/, or --agent-turn to run a future prompt")
	}
	return unitScaffold(agentResourceScaffold{Kind: "cron", Directory: "cron"}, language,
		unitOptions{Schedule: schedule, Dynamic: f.dynamic, AgentManaged: f.managed}), nil
}
