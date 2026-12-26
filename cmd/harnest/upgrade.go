// `harnest upgrade`: updates the project layout, or moves an agent to the pack inside a company CLI.
package main

import (
	"fmt"
	"path/filepath"

	"github.com/spf13/cobra"
)

// newUpgradeCommand registers `harnest upgrade [AGENT_DIR]`.
func (a *application) newUpgradeCommand() *cobra.Command {
	var dryRun bool
	command := &cobra.Command{
		Use:   "upgrade [AGENT_DIR]",
		Short: "Move an agent to the current project layout, or to the pack in a newer company CLI",
		Args:  cobra.MaximumNArgs(1),
		RunE: func(command *cobra.Command, args []string) error {
			targetDir := "."
			if len(args) == 1 {
				targetDir = args[0]
			}
			absDir, err := filepath.Abs(targetDir)
			if err != nil {
				return fmt.Errorf("resolve agent directory: %w", err)
			}
			if handled, err := a.upgradeAgentPack(command, absDir, dryRun); handled || err != nil {
				return err
			}
			changed, err := upgradeProjectLayout(command, absDir, dryRun)
			if err == nil && !changed {
				fmt.Fprintln(command.OutOrStdout(), "This project is up to date")
			}
			return err
		},
	}
	command.Flags().BoolVar(&dryRun, "dry-run", false, "preview planned changes without writing files")
	return command
}

// upgradeProjectLayout applies every change to files Harnest itself defines and reports whether any was needed.
func upgradeProjectLayout(command *cobra.Command, agentDir string, dryRun bool) (bool, error) {
	moved, err := upgradeHooksFolders(command, agentDir, dryRun)
	if err != nil {
		return false, err
	}
	replaced, err := upgradeLearningConfig(command, agentDir, dryRun)
	return moved || replaced, err
}
