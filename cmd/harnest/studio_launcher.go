// `harnest studio`: starts the native Go Harnest Studio server on loopback.
package main

import (
	"fmt"
	"io/fs"
	"os"
	"path/filepath"
	"slices"

	"github.com/spf13/cobra"

	"harnest.dev/harnest/internal/studio"
)

// newStudioCommand configures the local Harnest Studio server command.
func (a *application) newStudioCommand() *cobra.Command {
	var workspace string
	var packs, trustedUI []string
	var port int
	command := &cobra.Command{
		Use:   "studio",
		Short: "Start Harnest Studio in the current folder or a selected workspace",
		Args:  cobra.NoArgs,
		RunE: func(command *cobra.Command, _ []string) error {
			directory, err := studioWorkspace(workspace, port)
			if err != nil {
				return err
			}
			resolvedPacks, err := resolvePackFolders(packs)
			if err != nil {
				return err
			}
			guides, err := fs.Sub(authoringSkill, "authoring_skill")
			if err != nil {
				return err
			}
			srv, err := studio.New(studio.Config{
				Workspace:      directory,
				Port:           port,
				CLICommand:     []string{a.cliName()},
				AgentPack:      a.embeddedPack != nil,
				Packs:          resolvedPacks,
				TrustedUIPacks: trustedUI,
				Stdout:         command.OutOrStdout(),
				Stderr:         command.ErrOrStderr(),
				Guides:         guides,
				Samples:        studioSamples,
			})
			if err != nil {
				return err
			}
			return srv.Run(command.Context())
		},
	}
	command.Flags().StringVar(&workspace, "workspace", ".", "existing workspace folder (default: current working directory)")
	command.Flags().IntVar(&port, "port", 1940, "local Studio port (1024-65535)")
	command.Flags().StringArrayVar(&packs, "ui-pack", nil, "folder with company Studio screens or resources (repeatable)")
	command.Flags().StringArrayVar(&trustedUI, "trust-ui-pack", nil, "allow a named pack's studio UI full JavaScript access (repeatable)")
	return command
}

// studioSamples returns a project's language and the files that `harnest add` would create in it.
func studioSamples(project string) (string, map[string]string) {
	language, samples := projectLanguage(project), map[string]string{}
	scaffolds := append(agentResourceScaffolds(), agentResourceScaffold{Kind: "cron", Directory: "cron"})
	for _, scaffold := range scaffolds {
		// Only tools, tasks and cron jobs have the same shape in every language.
		if !slices.Contains([]string{"tool", "task", "cron"}, scaffold.Kind) {
			continue
		}
		unit := unitScaffold(scaffold, language, unitOptions{Schedule: "0 9 * * *"})
		extension := unit.Extension
		if extension == "" {
			extension = ".py"
		}
		samples[scaffold.Directory+"/sample"+extension] = unit.Source("sample")
	}
	return language, samples
}

// studioWorkspace validates workspace directory and port before starting Studio.
func studioWorkspace(workspace string, port int) (string, error) {
	// Restrict Studio to unprivileged TCP ports.
	if port < 1024 || port > 65535 {
		return "", fmt.Errorf("--port must be between 1024 and 65535")
	}
	directory, err := filepath.Abs(workspace)
	if err != nil {
		return "", fmt.Errorf("resolve Studio workspace: %w", err)
	}
	info, err := os.Stat(directory)
	// Fail clearly if the target workspace path does not exist or is not a folder.
	if err != nil || !info.IsDir() {
		return "", fmt.Errorf("--workspace must be an existing directory: %s", directory)
	}
	return directory, nil
}
