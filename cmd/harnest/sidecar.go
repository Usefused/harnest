// Implements `harnest sidecar`: headless bidirectional SidecarProtocol v1 NDJSON server for governance and embedded loops.
package main

import (
	"fmt"
	"os"
	"path/filepath"

	"github.com/spf13/cobra"

	"harnest.dev/harnest/internal/sidecar"
)

// newSidecarCommand registers `harnest sidecar` for in-app framework governance and embedded Harnest Loop runtimes.
func (a *application) newSidecarCommand() *cobra.Command {
	var packs []string
	var cwd string
	command := &cobra.Command{
		Use:    "sidecar",
		Short:  "Run the stdio SidecarProtocol server for embedded agents and framework governance",
		Hidden: true,
		Args:   cobra.NoArgs,
		RunE: func(cmd *cobra.Command, _ []string) error {
			resolvedPacks, err := resolvePackFolders(packs)
			// Fail closed if any explicit --governance folder is missing pack.yaml.
			if err != nil {
				return err
			}
			// Always prepend any pack stamped inside a branded Fused Pack binary.
			allPacks := a.prependEmbeddedPack(resolvedPacks)
			baseDir, err := resolveSidecarBaseDir(cwd)
			if err != nil {
				return err
			}
			srv := sidecar.NewServer(sidecar.Config{
				CLIVersion: a.version,
				PackDirs:   allPacks,
				BaseDir:    baseDir,
			})
			return srv.Serve(cmd.Context(), cmd.InOrStdin(), cmd.OutOrStdout())
		},
	}
	command.Flags().StringSliceVar(&packs, "governance", nil, "folder with company rules and hooks that the agent cannot relax (repeatable)")
	command.Flags().StringVar(&cwd, "cwd", "", "base working directory for sidecar operations (defaults to current directory)")
	return command
}

// resolveSidecarBaseDir resolves --cwd or falls back to the process working directory.
func resolveSidecarBaseDir(cwd string) (string, error) {
	if cwd == "" {
		return os.Getwd()
	}
	abs, err := filepath.Abs(cwd)
	// Fail cleanly when the requested working directory cannot be normalized.
	if err != nil {
		return "", fmt.Errorf("resolve --cwd %q: %w", cwd, err)
	}
	return abs, nil
}
