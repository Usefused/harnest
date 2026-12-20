// `harnest units`: extracts embedded Go, Node, and Python unit SDKs into .harnest/sdk.
package main

import (
	"fmt"
	"path/filepath"

	"github.com/spf13/cobra"
	sdkgo "github.com/usefused/harnest/sdk/go"
	"harnest.dev/harnest/engine"
	"harnest.dev/harnest/internal/agentir"
	sdknode "harnest.dev/harnest/sdk/node"
	unitpy "harnest.dev/harnest/sdk/python/unit"
)

// newUnitsCommand groups multi-language unit SDK maintenance commands.
func (a *application) newUnitsCommand() *cobra.Command {
	command := &cobra.Command{
		Use:   "units",
		Short: "Manage tools, tasks, cron jobs, and hooks written in Go, JS/TS, or Python",
	}
	command.AddCommand(a.newUnitsSyncCommand())
	return command
}

// newUnitsSyncCommand writes the version-matched unit SDKs into .harnest/sdk for editor resolution.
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
			return syncNativeUnitSDKs(bundle, command)
		},
	}
	command.Flags().StringVar(&project, "project", ".", "agent directory (default: current folder)")
	return command
}

// syncNativeUnitSDKs extracts Go, Node, and stdlib Python unit SDKs and emits typed data models into .harnest/sdk.
func syncNativeUnitSDKs(bundle engine.Bundle, command *cobra.Command) error {
	sdkRoot := filepath.Join(bundle.Directory, ".harnest", "sdk")
	if err := sdkgo.ExtractTo(filepath.Join(sdkRoot, "go")); err != nil {
		return fmt.Errorf("sync Go unit SDK: %w", err)
	}
	if err := sdknode.ExtractTo(filepath.Join(sdkRoot, "node")); err != nil {
		return fmt.Errorf("sync Node unit SDK: %w", err)
	}
	if err := unitpy.ExtractTo(filepath.Join(sdkRoot, "python", "unit")); err != nil {
		return fmt.Errorf("sync Python unit SDK: %w", err)
	}
	// Emit typed Go and TypeScript model bindings when the declarative bundle declares dataModels.
	if err := emitNativeDataModels(bundle, filepath.Join(sdkRoot, "models")); err != nil {
		return err
	}
	fmt.Fprintf(command.OutOrStdout(), "Synced Go, Node, and Python unit libraries into %s\n", sdkRoot)
	return nil
}

// emitNativeDataModels loads declarative IR dataModels and generates Go/TS bindings when present.
func emitNativeDataModels(bundle engine.Bundle, outDir string) error {
	// Skip declarative bundle discovery when instructions.md is absent (e.g. inline agent.go only).
	if !fileExists(filepath.Join(bundle.Directory, "instructions.md")) {
		return nil
	}
	doc, err := agentir.LoadDeclarativeBundle(bundle.Directory, bundle.Config.Metadata.Name)
	if err != nil {
		return fmt.Errorf("load declarative bundle for model generation: %w", err)
	}
	// Skip code generation when no models/*.schema.json files exist in the project.
	if len(doc.DataModels) == 0 {
		return nil
	}
	return agentir.GenerateModels(doc.DataModels, outDir)
}
