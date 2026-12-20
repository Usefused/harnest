// The units command prepares the libraries compiled tools, tasks and cron jobs import.

package main

import (
	"fmt"
	"path/filepath"

	"github.com/spf13/cobra"
	sdkgo "github.com/usefused/harnest/sdk/go"
	"harnest.dev/harnest/engine"
	"harnest.dev/harnest/internal/agentir"
	sdknode "harnest.dev/harnest/sdk/node"
)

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
			// Sync Go and Node unit SDKs directly in pure Go for native bundles without requiring Python.
			if isNativeGoBundle(bundle) {
				return syncNativeUnitSDKs(bundle, command)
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

// syncNativeUnitSDKs extracts Go and Node unit SDKs and emits Go/TS data models into .harnest/sdk without Python.
func syncNativeUnitSDKs(bundle engine.Bundle, command *cobra.Command) error {
	projectDir := bundle.Directory
	goDir := filepath.Join(projectDir, ".harnest", "sdk", "go")
	if err := sdkgo.ExtractTo(goDir); err != nil {
		return fmt.Errorf("sync Go unit SDK: %w", err)
	}
	nodeDir := filepath.Join(projectDir, ".harnest", "sdk", "node")
	if err := sdknode.ExtractTo(nodeDir); err != nil {
		return fmt.Errorf("sync Node unit SDK: %w", err)
	}
	// Emit typed Go and TypeScript model bindings when the declarative bundle declares dataModels.
	if err := emitNativeDataModels(bundle, filepath.Join(projectDir, ".harnest", "sdk", "models")); err != nil {
		return err
	}
	fmt.Fprintf(command.OutOrStdout(), "Synced Go and Node unit libraries into %s\n", filepath.Join(projectDir, ".harnest", "sdk"))
	return nil
}

// emitNativeDataModels loads declarative IR dataModels and generates Go/TS bindings when present.
func emitNativeDataModels(bundle engine.Bundle, outDir string) error {
	// Skip declarative bundle discovery when Python owns the root entrypoint module.
	if fileExists(filepath.Join(bundle.Directory, "agent.py")) || !fileExists(filepath.Join(bundle.Directory, "instructions.md")) {
		return nil
	}
	doc, err := agentir.LoadDeclarativeBundle(bundle.Directory, bundle.Config.Metadata.Name)
	// Surface schema or folder discovery errors during `harnest units sync`.
	if err != nil {
		return fmt.Errorf("load declarative bundle for model generation: %w", err)
	}
	// Skip code generation when no models/*.schema.json files exist in the project.
	if len(doc.DataModels) == 0 {
		return nil
	}
	return agentir.GenerateModels(doc.DataModels, outDir)
}
