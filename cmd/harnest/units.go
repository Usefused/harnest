// The units command prepares the libraries compiled tools, tasks and cron jobs import.

package main

import "github.com/spf13/cobra"

// newUnitsCommand groups compiled-unit maintenance commands.
func (a *application) newUnitsCommand() *cobra.Command {
	command := &cobra.Command{
		Use:   "units",
		Short: "Manage tools, tasks, and cron jobs written in compiled languages",
	}
	command.AddCommand(a.newUnitsSyncCommand())
	return command
}

// newUnitsSyncCommand makes the bundled unit libraries available before compilation.
func (a *application) newUnitsSyncCommand() *cobra.Command {
	var project string
	command := &cobra.Command{
		Use:   "sync",
		Short: "Write the unit libraries matching this Harnest version into .harnest/sdk",
		Args:  cobra.NoArgs,
		RunE: func(command *cobra.Command, _ []string) error {
			bundle, err := loadAgentBundle(project)
			if err != nil {
				return err
			}
			python, err := a.agentPython(command, bundle, runtimeEnvironmentProfile)
			if err != nil {
				return err
			}
			defer python.releaseLease()
			args := []string{"units", "sync", "--project", bundle.Directory}
			return runPythonCLI(command.Context(), a, python, args, configuredEnvironment(bundle), command.InOrStdin(), command.OutOrStdout(), command.ErrOrStderr())
		},
	}
	command.Flags().StringVar(&project, "project", ".", "agent directory (default: current folder)")
	return command
}
