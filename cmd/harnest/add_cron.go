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

// scaffold writes a new handler, or a target for an existing task or future turns in the project's language.
func (f cronFlags) scaffold(schedule, language string) (agentResourceScaffold, error) {
	// A reference target needs no new executable handler, only a declaration in the project's SDK.
	if f.turn || f.task != "" {
		return f.target(language), nil
	}
	return f.handler(schedule, language)
}

// target declares a dynamic task or agent-turn target with the project's SDK. Go declares it in cron/, as a folder
// unit. Python and TypeScript have no folder form for a target without a handler, so the declaration goes into
// lifecycle/, where app-wide settings live, through configure_app or configureApp.
func (f cronFlags) target(language string) agentResourceScaffold {
	next := func(string) string { return "Run harnest serve . from the agent folder." }
	switch language {
	case "python":
		return agentResourceScaffold{Kind: "cron", Directory: "lifecycle", Extension: ".py", Source: f.pythonTarget, Next: next}
	case "ts", "js":
		return agentResourceScaffold{Kind: "cron", Directory: "lifecycle", Extension: "." + language, Source: f.nodeTarget, Next: next}
	default:
		return agentResourceScaffold{Kind: "cron", Directory: "cron", Extension: ".go", Source: f.goTarget, Next: next}
	}
}

// targetPurpose describes what tools may schedule under the target, for the comment at the top of the file.
func (f cronFlags) targetPurpose() string {
	// A task target schedules an existing task; otherwise the target runs future prompts in the session.
	if f.task != "" {
		return fmt.Sprintf("the %s task", strings.TrimSpace(f.task))
	}
	return "future turns of the agent"
}

// goTarget declares the target as a cron/ folder unit, using only the opted-in capabilities.
func (f cronFlags) goTarget(name string) string {
	definition := "harnest.NewAgentTurnCron()"
	// Task IDs are quoted so they cannot change the generated Go code.
	if f.task != "" {
		definition = fmt.Sprintf("harnest.NewDynamicCronTask(%q)", strings.TrimSpace(f.task))
	}
	// Only an explicit --agent-managed lets the root agent manage jobs for this target.
	if f.managed {
		definition += ".AgentManaged(true)"
	}
	ident := snakeToGoIdent(name)
	return fmt.Sprintf("// Schedule target %s for this Fused Harnest bundle.\npackage cron\n\n"+
		"import \"github.com/usefused/harnest/sdk/go/harnest\"\n\n"+
		"// %s lets tools schedule %s, with no fixed schedule of its own.\nvar %s = %s\n",
		name, ident, f.targetPurpose(), ident, definition)
}

// pythonTarget declares the target with configure_app, using only the opted-in capabilities.
func (f cronFlags) pythonTarget(name string) string {
	target := `"agent_turn": True`
	// Task IDs are quoted so they cannot change the generated Python code.
	if f.task != "" {
		target = fmt.Sprintf(`"task": %q`, strings.TrimSpace(f.task))
	}
	managed := "False"
	// Only an explicit --agent-managed lets the root agent manage jobs for this target.
	if f.managed {
		managed = "True"
	}
	return fmt.Sprintf("\"\"\"Schedule target %s: lets tools schedule %s, with no fixed schedule of its own.\"\"\"\n\n"+
		"from harnest.sdk import configure_app\n\n"+
		"configure_app(crons={%q: {\"dynamic\": True, %s, \"agent_managed\": %s}})\n",
		name, f.targetPurpose(), name, target, managed)
}

// nodeTarget declares the target with configureApp, using only the opted-in capabilities.
func (f cronFlags) nodeTarget(name string) string {
	target := "agentTurn: true"
	// Task IDs are quoted so they cannot change the generated TypeScript code.
	if f.task != "" {
		target = fmt.Sprintf("task: %q", strings.TrimSpace(f.task))
	}
	return fmt.Sprintf("// Schedule target %s: lets tools schedule %s, with no fixed schedule of its own.\n"+
		"import { configureApp } from \"@harnest/sdk\";\n\n"+
		"configureApp({ crons: { %s: { dynamic: true, %s, agentManaged: %t } } });\n",
		name, f.targetPurpose(), name, target, f.managed)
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
