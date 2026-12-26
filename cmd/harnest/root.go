// Builds the root `harnest` command, registers every subcommand, and holds shared process settings.
package main

import (
	"context"
	"io"
	"net/http"
	"os"
	"os/exec"

	"github.com/spf13/cobra"

	"harnest.dev/harnest/engine"
	"harnest.dev/harnest/internal/packbinary"
)

const rootDescription = `Harnest by Fused is a native Go compiler, loop runtime, and studio for production agents.

Each agent lives in an ordinary folder with zero-code YAML/Markdown or Go authoring,
plus polyglot units in Go, TypeScript/JavaScript, Python (stdlib unit SDK), or WASM:

  my-agent/
    config.yaml          agent settings, model environment, storage, auth, and server overrides
    agent-card.yaml      A2A 1.0 discovery metadata and capabilities
    instructions.md      root instructions
    agent.go             optional Go root agent (created with --lang go)
    go.mod               optional Go module for native units and lifecycle hooks
    lib/                 reusable Go helper packages
    models/              shared Go structs or JSON Schema / YAML data models
    tools/               discovered tools (Go, TS/JS, Python, or YAML HTTP specs)
    tasks/               queued durable tasks
    cron/                scheduled UTC jobs
    agent-plugins/       Agent Plugins 1.0 packages (plugin.json, skills/, mcp.json)
    extensions/          local reusable Harnest Extensions
    lifecycle/           lifecycle hooks (Go, TS/JS, or Python) and Go storage providers
    subagents/           discovered subagent folders or Go definitions
    mcp/                 declarative MCP server connections (YAML/JSON)
    sandbox/             named sandbox profiles (Go or YAML)
    skills/              progressively loaded agent skills
    tests/evals/         offline eval sets and scoring criteria
    tests/{unit,smoke}/  Go unit and smoke test suites

Typical workflow:

  harnest doctor
  harnest skills install
  harnest init my-agent
  harnest init my-go-agent --lang go
  harnest add tool lookup --project my-agent
  harnest add mcp catalog --url https://mcp.example.com/mcp --token-env CATALOG_MCP_TOKEN --project my-agent
  harnest mcp inspect catalog --project my-agent
  harnest units sync --project my-agent
  harnest test my-agent
  harnest compile my-agent --output .harnest/my-agent
  harnest compile my-agent --format executable --output ./my-agent-bin
  harnest run my-agent "Summarize today's activity"
  harnest serve my-agent --reload
  harnest studio --workspace .

The bundled authoring skills are project-local guidance for coding agents. They are
never compiled as part of an agent's runtime skills.`

type system struct {
	getenv         func(string) string
	userHomeDir    func() (string, error)
	lookPath       func(string) (string, error)
	commandContext func(context.Context, string, ...string) *exec.Cmd
	userCacheDir   func() (string, error)
	executablePath func() (string, error)
	embeddedPack   *packbinary.LoadedPack
	httpClient     *http.Client
}

// defaultSystem wires OS-backed process, environment, and cache providers for the CLI.
func defaultSystem() system {
	return system{
		getenv:         os.Getenv,
		userHomeDir:    os.UserHomeDir,
		lookPath:       exec.LookPath,
		commandContext: exec.CommandContext,
		userCacheDir:   os.UserCacheDir,
		executablePath: os.Executable,
	}
}

type application struct {
	system       system
	version      string
	embeddedPack *packbinary.LoadedPack
}

// newRootCommand assembles the user-facing CLI and loads any appended branded pack payload.
func newRootCommand(sys system, cliVersion string) *cobra.Command {
	// Fill default executablePath lookup for tests constructing custom system structs.
	if sys.executablePath == nil {
		sys.executablePath = os.Executable
	}
	embedded, _ := loadEmbeddedPack(sys)
	return newRootCommandWithPack(sys, cliVersion, embedded)
}

// newRootCommandWithPack binds an optional materialized pack binary into the CLI command tree.
func newRootCommandWithPack(sys system, cliVersion string, embedded *packbinary.LoadedPack) *cobra.Command {
	app := &application{system: sys, version: cliVersion, embeddedPack: embedded}
	command := &cobra.Command{
		Use:           app.cliName(),
		Short:         "Build, test, serve, and visually edit native Harnest agents",
		Long:          rootDescription,
		Version:       cliVersion,
		SilenceErrors: true,
		SilenceUsage:  true,
		CompletionOptions: cobra.CompletionOptions{
			DisableDefaultCmd: true,
		},
	}
	engine.SetSourceResolver(app.resolveAgentSource)
	command.AddCommand(
		app.newUpgradeCommand(),
		app.newSidecarCommand(),
		app.newSDKCommand(),
		app.newAddCommand(),
		app.newMCPCommand(),
		app.newUnitsCommand(),
		app.newCompileCommand(),
		app.newTestCommand(),
		app.newRunCommand(),
		app.newServeCommand(),
		app.newStudioCommand(),
		app.newDoctorCommand(),
		app.newSkillsCommand(),
		app.newAgentPluginsCommand(),
		app.newExtensionsCommand(),
	)
	app.addPackCommands(command)
	app.registerEmbeddedPackCommands(command)
	return command
}

// addPackCommands adds the commands that differ between standard harnest and a company CLI.
func (a *application) addPackCommands(root *cobra.Command) {
	if a.agentPack() != nil {
		root.AddCommand(a.newAgentPackInitCommand(), a.newShowCommand())
		removeHookCommands(root)
		return
	}
	root.AddCommand(a.newInitCommand())
	// Company CLIs use the pack they were built from; only standard harnest creates packs.
	if a.embeddedPack == nil {
		root.AddCommand(a.newPackCommand())
	}
}

// removeHookCommands leaves out commands that create files which an agent made from a pack cannot have.
func removeHookCommands(root *cobra.Command) {
	for _, path := range [][]string{{"extensions"}, {"add", "lifecycle"}} {
		// Find returns the closest parent when a command is missing.
		if found, _, err := root.Find(path); err == nil && found.Name() == path[len(path)-1] {
			found.Parent().RemoveCommand(found)
		}
	}
}

// runCommand executes cmd wired directly to the supplied stdio streams.
func runCommand(command *exec.Cmd, stdin io.Reader, stdout, stderr io.Writer) error {
	command.Stdin = stdin
	command.Stdout = stdout
	command.Stderr = stderr
	return command.Run()
}
