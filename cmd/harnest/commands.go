// Implements `harnest compile`, `harnest test`, and `harnest serve` on the native Go Harnest loop engine.
package main

import (
	"fmt"
	"net"
	"os"
	"path/filepath"
	"strings"

	"github.com/spf13/cobra"

	"harnest.dev/harnest/engine"
	"harnest.dev/harnest/internal/agentir"
	"harnest.dev/harnest/internal/agentpack"
)

// newCompileCommand compiles a bundle into an IR directory or a self-contained native executable.
func (a *application) newCompileCommand() *cobra.Command {
	var output string
	var entrypoint string
	var packs []string
	var baseBinary string
	var executable executableOptions
	command := &cobra.Command{
		Use:   "compile AGENT_DIR --output PATH",
		Short: "Compile and validate an agent as a standalone artifact or executable",
		Args:  cobra.ExactArgs(1),
		RunE: func(command *cobra.Command, arguments []string) error {
			// Require an explicit destination path before reading or copying project assets.
			if strings.TrimSpace(output) == "" {
				return fmt.Errorf("--output is required")
			}
			// Reject unsupported --format values upfront.
			if err := executable.validate(); err != nil {
				return err
			}
			resolvedOutput, err := canonicalizeOutputPath(output)
			// Fail early if a relative --output path cannot be resolved against the current working directory.
			if err != nil {
				return err
			}
			bundle, err := loadAgentBundle(arguments[0])
			if err != nil {
				return err
			}
			if bundle.Config.Pack {
				return a.compilePackAgent(command, bundle, resolvedOutput, packCompileOptions{
					entrypoint: entrypoint, format: executable.format, baseBinary: baseBinary, packs: packs,
				})
			}
			// A runnable agent is built for this computer, so the flag would have no effect.
			if baseBinary != "" {
				return fmt.Errorf("--base-binary needs an agent with pack: true in config.yaml")
			}
			// Dispatch executable packaging when --format executable is requested.
			if executable.enabled() {
				executable.packs = packs
				return a.compileExecutable(command, bundle, resolvedOutput, entrypoint, executable)
			}
			doc, err := a.compileNativeBundleDirectoryWithPacks(command, bundle, resolvedOutput, entrypoint, packs)
			if err != nil {
				return err
			}
			return writeNativeDirectoryCompileArtifacts(resolvedOutput, doc)
		},
	}
	command.Flags().StringVarP(&output, "output", "o", "", "compiled artifact directory or executable file")
	command.Flags().StringVar(
		&entrypoint,
		"entrypoint",
		"",
		"source module:symbol (default: spec.entrypoint from config.yaml)",
	)
	command.Flags().StringVar(&executable.format, "format", "", "output format: directory (default) or executable")
	// Company CLIs never build packs.
	if a.embeddedPack == nil {
		command.Flags().StringVar(&baseBinary, "base-binary", "", "with pack: true, the harnest executable of another platform to build the company CLI for")
	}
	command.Flags().StringSliceVar(&packs, "governance", nil, "folder with company rules and hooks that the agent cannot relax (repeatable)")
	return command
}

// newTestCommand runs native Go unit tests, smoke probes, and evaluation suites directly.
func (a *application) newTestCommand() *cobra.Command {
	var evaluation evaluationFlags
	var includeSmoke bool
	var includeEvals bool
	var noOutput bool
	var evalTrajectory string
	var evalOutput string
	var packs []string
	command := &cobra.Command{
		Use:   "test AGENT_DIR",
		Short: "Validate an agent and run its unit, smoke, and evaluation tests",
		Args:  cobra.ExactArgs(1),
		RunE: func(command *cobra.Command, arguments []string) error {
			// Reject invalid trajectory modes or --eval-output without --evals before running suites.
			if err := validateTestOptions(includeEvals, evalTrajectory, evalOutput); err != nil {
				return err
			}
			bundle, err := loadAgentBundle(arguments[0])
			if err != nil {
				return err
			}
			if err := evaluation.apply(command, bundle.Config.Spec.Evaluation, "offline"); err != nil {
				return err
			}
			return a.runNativeTests(command, bundle, nativeTestOptions{
				includeSmoke:   includeSmoke,
				includeEvals:   includeEvals,
				noOutput:       noOutput,
				evalTrajectory: evalTrajectory,
				evalOutput:     evalOutput,
				packs:          packs,
				evaluation:     selectedEvaluation(command),
			})
		},
	}
	evaluation.bind(command, true)
	command.Flags().BoolVar(&includeSmoke, "smoke", false, "also run tests/smoke")
	command.Flags().BoolVar(&includeEvals, "evals", false, "run evals after unit tests pass")
	command.Flags().BoolVar(&noOutput, "no-output", false, "suppress output from unit, smoke, and eval tests")
	command.Flags().StringVar(&evalTrajectory, "eval-trajectory", "business", "eval tool trajectory: business or strict")
	command.Flags().StringVar(&evalOutput, "eval-output", "", "write the complete structured eval result to this JSON file")
	command.Flags().StringSliceVar(&packs, "governance", nil, "folder with company rules and hooks that the agent cannot relax (repeatable)")
	return command
}

// validateTestOptions rejects option combinations that cannot produce a meaningful test result.
func validateTestOptions(includeEvals bool, evalTrajectory string, evalOutput string) error {
	// Accept only the two defined trajectory scoring policies.
	if evalTrajectory != "business" && evalTrajectory != "strict" {
		return fmt.Errorf("--eval-trajectory must be business or strict")
	}
	// An output target has no meaningful producer unless the eval lane runs.
	if strings.TrimSpace(evalOutput) != "" && !includeEvals {
		return fmt.Errorf("--eval-output requires --evals")
	}
	return nil
}

// newServeCommand exposes one-shot serving and the loopback-only development reload supervisor.
func (a *application) newServeCommand() *cobra.Command {
	var evaluation evaluationFlags
	var output string
	var host string
	var port int
	var requestTimeout float64
	var maxConcurrency int
	var allowRemote bool
	var reload bool
	var playground bool
	var packs []string
	command := &cobra.Command{
		Use:   "serve AGENT_DIR",
		Short: "Compile an agent and run its native HTTP/SSE/WebSocket server",
		Args:  cobra.ExactArgs(1),
		RunE: func(command *cobra.Command, arguments []string) error {
			bundle, err := loadAgentBundle(arguments[0])
			if err != nil {
				return err
			}
			if err := evaluation.apply(command, bundle.Config.Spec.Evaluation, "online"); err != nil {
				return err
			}
			options := serveOptions{
				output: output, host: host, port: port,
				requestTimeout: requestTimeout, maxConcurrency: maxConcurrency,
				allowRemote: allowRemote, reload: reload, playground: playground, packs: packs,
				overrides: serveOverrides{
					host:           command.Flags().Changed("host"),
					port:           command.Flags().Changed("port"),
					requestTimeout: command.Flags().Changed("request-timeout"),
					maxConcurrency: command.Flags().Changed("max-concurrency"),
					allowRemote:    command.Flags().Changed("allow-remote"),
					playground:     command.Flags().Changed("playground"),
				},
			}
			if err := options.validate(); err != nil {
				return err
			}
			return a.serveBundle(command, bundle, options)
		},
	}
	evaluation.bind(command, false)
	command.Flags().StringVarP(&output, "output", "o", "", "retain the compiled artifact in this directory")
	command.Flags().StringVar(&host, "host", "127.0.0.1", "HTTP bind host")
	command.Flags().IntVar(&port, "port", 1907, "HTTP bind port")
	command.Flags().Float64Var(&requestTimeout, "request-timeout", 0, "non-streaming request deadline in seconds")
	command.Flags().IntVar(&maxConcurrency, "max-concurrency", 0, "maximum concurrent in-flight requests")
	command.Flags().BoolVar(&allowRemote, "allow-remote", false, "allow a non-loopback bind")
	command.Flags().BoolVar(&reload, "reload", false, "recompile and swap generation on file changes (development only)")
	command.Flags().BoolVar(&playground, "playground", true, "enable or disable the local Playground UI")
	command.Flags().StringSliceVar(&packs, "governance", nil, "folder with company rules and hooks that the agent cannot relax (repeatable)")
	return command
}

type serveOptions struct {
	playgroundAssets     string
	authoringRoot        string
	output, host         string
	port                 int
	requestTimeout       float64
	maxConcurrency       int
	allowRemote          bool
	reload               bool
	playground           bool
	devPlaygroundDefault bool
	packs                []string
	overrides            serveOverrides
}

type serveOverrides struct {
	host, port, requestTimeout, maxConcurrency, allowRemote, playground bool
}

// validate keeps transport policy checks separate from reload-generation constraints.
func (o serveOptions) validate() error {
	if err := o.validateHTTPOverrides(); err != nil {
		return err
	}
	return o.validateReload()
}

// validateHTTPOverrides checks only CLI flags explicitly supplied by the operator.
func (o serveOptions) validateHTTPOverrides() error {
	// Reject blank host strings when --host was passed explicitly.
	if o.overrides.host && strings.TrimSpace(o.host) == "" {
		return fmt.Errorf("--host cannot be empty")
	}
	// Reject out-of-range TCP ports when --port was passed explicitly.
	if o.overrides.port && (o.port < 1 || o.port > 65535) {
		return fmt.Errorf("--port must be between 1 and 65535")
	}
	// Reject non-positive deadlines when --request-timeout was passed explicitly.
	if o.overrides.requestTimeout && o.requestTimeout <= 0 {
		return fmt.Errorf("--request-timeout must be greater than zero")
	}
	// Reject zero or negative concurrency caps when --max-concurrency was passed explicitly.
	if o.overrides.maxConcurrency && o.maxConcurrency < 1 {
		return fmt.Errorf("--max-concurrency must be at least one")
	}
	return nil
}

// validateReload keeps development hot-reload restricted to loopback ephemeral artifacts.
func (o serveOptions) validateReload() error {
	if !o.reload {
		return nil
	}
	// Reload swaps ephemeral in-memory generations and cannot write a fixed --output directory.
	if strings.TrimSpace(o.output) != "" {
		return fmt.Errorf("--reload uses ephemeral immutable artifacts and cannot use --output")
	}
	// Prevent exposing file-editing reload endpoints on non-loopback interfaces.
	if o.allowRemote || !isLoopbackHost(o.host) {
		return fmt.Errorf("--reload is development-only and requires a loopback host without --allow-remote")
	}
	return nil
}

// serveBundle serves a Harnest loop bundle in-process with optional hot reload.
func (a *application) serveBundle(command *cobra.Command, bundle engine.Bundle, options serveOptions) error {
	if options.reload {
		return a.serveNativeReload(command, bundle, options)
	}
	return a.serveNativeBundle(command, bundle, options)
}

// loadAgentBundle wraps engine.LoadBundle for CLI commands and tests.
func loadAgentBundle(directory string) (engine.Bundle, error) {
	return engine.LoadBundle(directory)
}

// configuredEnvironment builds a deterministic child environment combining process env and config.yaml overrides.
func configuredEnvironment(bundle engine.Bundle) []string {
	return mergedEnvironment(bundle.Config.Spec.Environment)
}

// mergedEnvironment overlays key/value overrides onto the current process environment.
func mergedEnvironment(overrides map[string]string) []string {
	environment := append([]string{}, os.Environ()...)
	for key, value := range overrides {
		environment = append(environment, key+"="+value)
	}
	return environment
}

// isLoopbackHost reports whether host resolves strictly to loopback (localhost or loopback IP).
func isLoopbackHost(host string) bool {
	trimmed := strings.TrimSpace(host)
	// Accept canonical localhost hostname ignoring case.
	if strings.EqualFold(trimmed, "localhost") {
		return true
	}
	ip := net.ParseIP(trimmed)
	return ip != nil && ip.IsLoopback()
}

// writeNativeDirectoryCompileArtifacts writes harnest-build-report.json and server.yaml beside agent-ir.json.
func writeNativeDirectoryCompileArtifacts(output string, doc *agentir.Document) error {
	report := map[string]any{
		"format":         "native_go",
		"apiVersion":     doc.APIVersion,
		"digest":         doc.Digest,
		"pythonRequired": doc.Runtime.Python.Required,
		"packaging":      doc.Runtime.Python.Packaging,
	}
	if err := writeNativeJSONReport(filepath.Join(output, agentpack.BuildReportFile), report); err != nil {
		return err
	}
	serverYAML := "apiVersion: harnest.dev/v1alpha1\nkind: Server\nspec:\n  http:\n    host: 127.0.0.1\n    port: 1907\n"
	return os.WriteFile(filepath.Join(output, "server.yaml"), []byte(serverYAML), 0o644)
}
