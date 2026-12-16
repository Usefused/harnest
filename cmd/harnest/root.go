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
	"harnest.dev/harnest/internal/runtimewheel"
	"harnest.dev/harnest/internal/uvbootstrap"
)

const rootDescription = `Harnest builds self-contained ADK or LangGraph agents from ordinary folders.

Each agent owns its deployment config, Agent Card, instructions, Python
definition, discovered tools and subagents, evaluations, and authored tests:

  my-agent/
    config.yaml          agent settings and optional server overrides
    agent-card.yaml      discovery metadata and capabilities
    agent.py             root Agent with compiler-owned imports
    instructions.md      root instructions
    pyproject.toml       one dependency set for the agent and Harnest Extensions
    lib/                 reusable Python helpers imported as harnest.lib.*
    models/              Pydantic contracts imported as harnest.models.*
    tools/               discovered Python tools
    tasks/               durable Python tasks
    cron/                scheduled functions with automatic queued tasks
    agent-plugins/       Agent Plugins 1.0: plugin.json, optional skills/ and mcp.json
    extensions/          reusable Harnest Extension packages
    lifecycle/           application lifecycle hooks and resource factories
    subagents/           discovered Agent definitions
    mcp/                 MCPClient connections to external MCP servers
    sandbox/             optional ADK isolated code-execution backend
    skills/              progressively loaded agent skills
    tests/evals/          offline eval sets and scoring criteria
    tests/{unit,smoke}/   authored pytest suites

Typical workflow:

  harnest skills install
  harnest agent-plugins install ./portable-plugin --project my-agent
  harnest extensions init postgres --project my-agent
  harnest extensions install ./harnest-extension-postgres --project my-agent
  harnest extensions install threadify --project my-agent
  harnest extensions search postgres
  harnest pack init acme --output ./acme-pack
  harnest init minimal-agent --minimal
  harnest add mcp catalog --url https://mcp.example.com/mcp --token-env CATALOG_MCP_TOKEN --project minimal-agent
  harnest mcp inspect catalog --project minimal-agent
  harnest add subagent researcher --project minimal-agent
  harnest add cron daily-report --schedule "0 9 * * 1-5" --project minimal-agent
  harnest add tool search --project minimal-agent
  harnest init my-agent --framework adk
  harnest init my-graph --framework langgraph
  harnest init example-agent --framework adk --example
  harnest init support-agent --template support
  harnest template package support-agent
  harnest env sync my-agent
  harnest env sync my-agent --profile development
  harnest add eval answer-quality --project my-agent --i
  harnest mode advanced my-agent --check
  harnest upgrade my-agent
  harnest upgrade my-agent --apply
  harnest test my-agent
  harnest test my-agent --smoke --evals
  harnest test my-agent --evals --eval-trajectory strict
  harnest test my-agent --evals --eval-output eval-result.json
  harnest compile my-agent --output .harnest/my-agent
  harnest run my-agent "Summarize today's activity"
  harnest serve my-agent
  harnest serve my-agent --reload
  harnest studio
  harnest studio --workspace my-agent

Released commands use agent environments for runtime and compilation, and eval
environments for tests. Dependency edits can use an alternate directory while
a running command holds the primary interpreter. These environments derive
from config.yaml, authored dependency metadata, the corresponding committed
Harnest lock, and the embedded Harnest wheel. Framework MCP and evaluation
dependencies are installed only when the source or command needs them.
Harnest Extensions declare extension.yaml kind Extension, export extension
from extension.py, and share that interpreter; their module is
harnest.extensions.<name>. Use harnest upgrade to migrate retired RuntimePlugin
packages and legacy plugins/ folders; agent-plugins/ is reserved for declarative Agent Plugins.
CLI Python is selected from --python, HARNEST_PYTHON, the private Harnest
runtime, or python3 on PATH.

The bundled authoring skill is project-local guidance for coding agents. It is
never compiled as one of the generated agent's runtime skills.`

type system struct {
	getenv               func(string) string
	userHomeDir          func() (string, error)
	lookPath             func(string) (string, error)
	discoverPythons      func(context.Context) []string
	commandContext       func(context.Context, string, ...string) *exec.Cmd
	embeddedWheel        func(string) (runtimewheel.Artifact, error)
	embeddedUV           func() (uvbootstrap.Artifact, error)
	loadCompiledArtifact func(string, engine.Bundle) (engine.CompiledArtifact, error)
	userCacheDir         func() (string, error)
	executablePath       func() (string, error)
	embeddedPack         *packbinary.LoadedPack
	httpClient           *http.Client
	pypiBaseURL          string
}

func defaultSystem() system {
	return system{
		getenv:               os.Getenv,
		userHomeDir:          os.UserHomeDir,
		lookPath:             exec.LookPath,
		commandContext:       exec.CommandContext,
		embeddedWheel:        runtimewheel.Embedded,
		embeddedUV:           uvbootstrap.Embedded,
		loadCompiledArtifact: engine.LoadCompiledArtifact,
		userCacheDir:         os.UserCacheDir,
		executablePath:       os.Executable,
		pypiBaseURL:          "https://pypi.org",
	}
}

type application struct {
	system       system
	version      string
	pythonFlag   string
	embeddedPack *packbinary.LoadedPack
}

// newRootCommand assembles the user-facing CLI and its shared process policy.
func newRootCommand(sys system, cliVersion string) *cobra.Command {
	if sys.executablePath == nil {
		sys.executablePath = os.Executable
	}
	embedded, _ := loadEmbeddedPack(sys)
	return newRootCommandWithPack(sys, cliVersion, embedded)
}

// newRootCommandWithPack binds an optional materialized pack binary into the CLI tree.
func newRootCommandWithPack(sys system, cliVersion string, embedded *packbinary.LoadedPack) *cobra.Command {
	app := &application{system: sys, version: cliVersion, embeddedPack: embedded}
	command := &cobra.Command{
		Use:           app.cliName(),
		Short:         "Build, test, and run filesystem-first agent graphs",
		Long:          rootDescription,
		Version:       cliVersion,
		SilenceErrors: true,
		SilenceUsage:  true,
		CompletionOptions: cobra.CompletionOptions{
			DisableDefaultCmd: true,
		},
	}
	command.PersistentFlags().StringVar(
		&app.pythonFlag,
		"python",
		"",
		"Python executable (overrides HARNEST_PYTHON and the managed runtime)",
	)
	command.AddCommand(
		app.newInitCommand(),
		app.newAddCommand(),
		app.newMCPCommand(),
		app.newChannelsCommand(),
		app.newUnitsCommand(),
		app.newCompileCommand(),
		app.newProvisionCommand(),
		app.newTestCommand(),
		app.newRunCommand(),
		app.newServeCommand(),
		app.newStudioCommand(),
		app.newDoctorCommand(),
		app.newRuntimeCommand(),
		app.newEnvironmentCommand(),
		app.newSkillsCommand(),
		app.newAgentPluginsCommand(),
		app.newExtensionsCommand(),
		app.newTemplateCommand(),
		app.newPackCommand(),
		app.newModeCommand(),
		app.newUpgradeCommand(),
	)
	app.registerEmbeddedPackCommands(command)
	return command
}

func runCommand(command *exec.Cmd, stdin io.Reader, stdout, stderr io.Writer) error {
	command.Stdin = stdin
	command.Stdout = stdout
	command.Stderr = stderr
	return command.Run()
}
