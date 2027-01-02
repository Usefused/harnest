// Implements `harnest sidecar`: the stdio server behind the SDKs' embedded agents and, in a company CLI, behind ADK and LangGraph apps.
package main

import (
	"context"
	"fmt"
	"os"
	"path/filepath"

	"github.com/spf13/cobra"

	"harnest.dev/harnest/internal/goruntime"
	"harnest.dev/harnest/internal/sidecar"
)

// newSidecarCommand registers the server that the SDKs start.
func (a *application) newSidecarCommand() *cobra.Command {
	var cwd string
	command := &cobra.Command{
		Use:    "sidecar",
		Short:  "Run the stdio SidecarProtocol server for the SDKs",
		Hidden: true,
		Args:   cobra.NoArgs,
		RunE: func(cmd *cobra.Command, _ []string) error {
			baseDir, err := resolveSidecarBaseDir(cwd)
			if err != nil {
				return err
			}
			protocol := cmd.OutOrStdout()
			// Only protocol messages may reach stdout, and building the pack can print progress.
			cmd.SetOut(cmd.ErrOrStderr())
			config := sidecar.Config{CLIVersion: a.version}
			if a.embeddedPack != nil {
				config.Pack = a.sidecarPack(cmd, baseDir)
			}
			return sidecar.NewServer(config).Serve(cmd.Context(), cmd.InOrStdin(), protocol)
		},
	}
	command.Flags().StringVar(&cwd, "cwd", "", "base working directory for sidecar operations (defaults to current directory)")
	return command
}

// sidecarPack describes the original inside this company CLI and how to start it.
func (a *application) sidecarPack(command *cobra.Command, stateDir string) *sidecar.Pack {
	manifest := a.embeddedPack.Manifest
	project, _ := os.ReadFile(filepath.Join(a.embeddedPack.AgentDir(), "pyproject.toml"))
	return &sidecar.Pack{
		Name: manifest.Name, Version: manifest.Version, Command: manifest.Command, PythonProject: string(project),
		Open: func(ctx context.Context) (*goruntime.WiredRuntime, func(), error) {
			return a.openOriginal(ctx, command, stateDir)
		},
	}
}

// openOriginal builds the original as `serve` does, without its schedules: they belong to Harnest agents, and would run in every app.
func (a *application) openOriginal(ctx context.Context, command *cobra.Command, stateDir string) (*goruntime.WiredRuntime, func(), error) {
	bundle, err := loadAgentBundle(a.embeddedPack.AgentDir())
	if err != nil {
		return nil, nil, err
	}
	artifact, release, err := compiledArtifactDirectory("", bundle.Config.Metadata.Name, "harnest-pack-")
	if err != nil {
		return nil, nil, err
	}
	doc, err := a.compileNativeBundleDirectory(command, bundle, artifact, "")
	if err != nil {
		release()
		return nil, nil, err
	}
	doc.Crons = nil
	applyBundleEnvDefaults(bundle.Config.Spec.Environment)
	runtime, err := buildNativeRuntimeWithGoApp(ctx, doc, artifact, goruntime.BuildOptions{
		Logger: serverLogger(command.ErrOrStderr()), StateDir: stateDir, EmbeddedIdentity: true,
	})
	if err != nil {
		release()
		return nil, nil, err
	}
	return runtime, release, nil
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
