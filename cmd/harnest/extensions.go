// `harnest extensions`: scaffolds and installs local Harnest Extension packages.
package main

import "github.com/spf13/cobra"

// newExtensionsCommand owns local extension authoring and installation.
func (a *application) newExtensionsCommand() *cobra.Command {
	command := &cobra.Command{
		Use:   "extensions",
		Short: "Create and install local Harnest Extensions",
		Long: `Create a local Go Harnest Extension or install an application-local extension
folder into an agent's extensions/ directory without executing package code.

PyPI Python extension discovery and installation live in the harnest-python branch.`,
	}
	command.AddCommand(
		a.newExtensionInitCommand(),
		a.newExtensionInstallCommand(),
	)
	return command
}
