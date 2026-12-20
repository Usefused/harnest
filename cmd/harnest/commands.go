// `harnest compile`, `harnest test`, and `harnest serve`: the commands that hand an agent to the Python compiler and runtime.

package main

import (
	"bytes"
	"encoding/json"
	"fmt"
	"io"
	"net"
	"os"
	"path/filepath"
	"strconv"
	"strings"

	"github.com/spf13/cobra"
	"gopkg.in/yaml.v3"

	"harnest.dev/harnest/engine"
	"harnest.dev/harnest/internal/agentir"
	"harnest.dev/harnest/internal/agentlauncher"
)

// newCompileCommand selects a source artifact or a native executable with an explicit dependency attachment.
func (a *application) newCompileCommand() *cobra.Command {
	var output string
	var entrypoint string
	var executable executableOptions
	command := &cobra.Command{
		Use:   "compile AGENT_DIR --output PATH",
		Short: "Compile and validate an agent as a standalone artifact",
		Args:  cobra.ExactArgs(1),
		RunE: func(command *cobra.Command, arguments []string) error {
			if strings.TrimSpace(output) == "" {
				return fmt.Errorf("--output is required")
			}
			if err := executable.validate(); err != nil {
				return err
			}
			if executable.enabled() {
				return a.compileExecutable(command, arguments[0], output, entrypoint, executable)
			}
			bundle, err := loadAgentBundle(arguments[0])
			if err != nil {
				return err
			}
			// Compile declarative or Python bundles targeting the native Go runtime into agent-ir.json.
			if isNativeGoBundle(bundle) {
				doc, err := a.compileNativeBundleDirectory(command, bundle, output, entrypoint, executable.embedPython)
				if err != nil {
					return err
				}
				return writeNativeDirectoryCompileArtifacts(output, doc, executable.embedPython)
			}
			selectedEntrypoint := entrypoint
			if selectedEntrypoint == "" {
				selectedEntrypoint = bundle.Config.Spec.Entrypoint
			}
			profile, err := compileProfile(bundle)
			if err != nil {
				return err
			}
			python, err := a.agentPython(command, bundle, profile)
			if err != nil {
				return err
			}
			defer python.releaseLease()
			compilerArguments := []string{
				"compile", bundle.Directory, "--output", output,
				"--entrypoint", selectedEntrypoint,
				"--framework", bundle.Config.Spec.Framework.Name,
				"--mode", bundle.Config.Spec.Framework.EffectiveMode(),
			}
			return runPythonCLI(
				command.Context(),
				a,
				python,
				withCLICompilerInterface(compilerArguments, bundle),
				a.packSubprocessEnv(configuredEnvironment(bundle)),
				command.InOrStdin(),
				command.OutOrStdout(),
				command.ErrOrStderr(),
			)
		},
	}
	command.Flags().StringVarP(&output, "output", "o", "", "compiled artifact directory or executable file")
	command.Flags().StringVar(
		&entrypoint,
		"entrypoint",
		"",
		"source module:symbol (default: spec.entrypoint from config.yaml)",
	)
	command.Flags().StringVar(&executable.runtime, "runtime", "", "attach a runtime pack without copying it into the executable")
	command.Flags().BoolVar(&executable.embed, "embed-runtime", false, "embed the runtime pack into the executable")
	command.Flags().BoolVar(&executable.embedPython, "embed-python", false, "embed a standalone CPython runtime inside native executables requiring Python")
	command.Flags().StringVar(&executable.format, "format", "", "output format: directory (default) or executable")
	command.Flags().StringVar(&executable.python.root, "python-root", "", "local extracted relocatable CPython directory for executable builds (env: HARNEST_PYTHON_ROOT)")
	command.Flags().StringVar(&executable.python.archive, "python-archive", "", "local relocatable CPython archive for executable builds (env: HARNEST_PYTHON_ARCHIVE)")
	command.Flags().StringVar(&executable.python.mirror, "python-mirror", "", "mirror URL for managed CPython downloads (env: HARNEST_PYTHON_MIRROR)")
	return command
}

// newTestCommand compiles an agent and delegates its selected test lanes to Python.
func (a *application) newTestCommand() *cobra.Command {
	var evaluation evaluationFlags
	var includeSmoke bool
	var includeEvals bool
	var noOutput bool
	var evalTrajectory string
	var evalOutput string
	command := &cobra.Command{
		Use:   "test AGENT_DIR",
		Short: "Compile an agent and run its authored tests",
		Args:  cobra.ExactArgs(1),
		RunE: func(command *cobra.Command, arguments []string) error {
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
			// Run native Go bundle tests, smoke probes, and evals directly without Python framework setup.
			if isNativeGoBundle(bundle) {
				return a.runNativeTests(command, bundle, nativeTestOptions{
					includeSmoke:   includeSmoke,
					includeEvals:   includeEvals,
					noOutput:       noOutput,
					evalTrajectory: evalTrajectory,
					evalOutput:     evalOutput,
					evaluation:     selectedEvaluation(command),
				})
			}
			profile := developmentEnvironmentProfile
			if includeEvals {
				profile = evalEnvironmentProfile
			}
			progress := startEvalProgress(command, includeEvals && !noOutput, a.system.getenv("TERM"))
			defer progress.close()
			python, err := a.agentPython(command, bundle, profile)
			if err != nil {
				return err
			}
			defer python.releaseLease()
			progress.phase("Running Python tests and evaluations")
			pythonArguments := []string{"test", bundle.Directory}
			pythonArguments = append(
				pythonArguments,
				"--framework", bundle.Config.Spec.Framework.Name,
				"--mode", bundle.Config.Spec.Framework.EffectiveMode(),
			)
			pythonArguments = withCLICompilerInterface(pythonArguments, bundle)
			pythonArguments = withTestOptions(
				pythonArguments, includeSmoke, includeEvals, noOutput,
				evalTrajectory, evalOutput,
			)
			return runPythonCLI(
				command.Context(), a, python, pythonArguments,
				a.packSubprocessEnv(evaluationEnvironment(command, bundle)), command.InOrStdin(),
				command.OutOrStdout(), command.ErrOrStderr(),
			)
		},
	}
	evaluation.bind(command, true)
	command.Flags().BoolVar(&includeSmoke, "smoke", false, "also run tests/smoke")
	command.Flags().BoolVar(&includeEvals, "evals", false, "run evals after Python tests pass")
	command.Flags().BoolVar(
		&noOutput,
		"no-output",
		false,
		"suppress output from unit, smoke, and eval tests",
	)
	command.Flags().StringVar(
		&evalTrajectory,
		"eval-trajectory",
		"business",
		"eval tool trajectory: business or strict",
	)
	command.Flags().StringVar(
		&evalOutput,
		"eval-output",
		"",
		"write the complete structured eval result to this JSON file",
	)
	return command
}

// validateTestOptions rejects option combinations that cannot produce a result.
func validateTestOptions(includeEvals bool, evalTrajectory string, evalOutput string) error {
	if evalTrajectory != "business" && evalTrajectory != "strict" {
		return fmt.Errorf("--eval-trajectory must be business or strict")
	}
	// An output target has no meaningful producer unless the eval lane runs.
	if strings.TrimSpace(evalOutput) != "" && !includeEvals {
		return fmt.Errorf("--eval-output requires --evals")
	}
	return nil
}

// withTestOptions translates validated public flags to the Python test runner.
func withTestOptions(
	arguments []string,
	includeSmoke bool,
	includeEvals bool,
	noOutput bool,
	evalTrajectory string,
	evalOutput string,
) []string {
	if includeSmoke {
		arguments = append(arguments, "--smoke")
	}
	if includeEvals {
		arguments = append(
			arguments, "--evals", "--eval-trajectory", evalTrajectory,
		)
	}
	if noOutput {
		arguments = append(arguments, "--no-output")
	}
	// Validation guarantees an explicit target always has an active eval lane.
	if strings.TrimSpace(evalOutput) != "" {
		arguments = append(arguments, "--eval-output", evalOutput)
	}
	return arguments
}

// newServeCommand exposes one-shot serving and the constrained development supervisor.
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
	command := &cobra.Command{
		Use:   "serve AGENT_DIR",
		Short: "Compile an agent and run its standalone HTTP server",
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
				allowRemote: allowRemote, reload: reload, playground: playground,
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
	command.Flags().BoolVar(
		&allowRemote,
		"allow-remote",
		false,
		"allow a non-loopback bind (the server has no built-in authentication)",
	)
	command.Flags().BoolVar(
		&reload,
		"reload",
		false,
		"warm-compile and restart on authored file changes (development only)",
	)
	command.Flags().BoolVar(
		&playground,
		"playground",
		true,
		"enable or disable the local Playground UI (defaults to true in local dev unless configured in config.yaml/server.yaml)",
	)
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
	overrides            serveOverrides
}

type serveOverrides struct {
	host, port, requestTimeout, maxConcurrency, allowRemote, playground bool
}

// validate keeps transport policy separate from reload-generation policy.
func (o serveOptions) validate() error {
	if err := o.validateHTTPOverrides(); err != nil {
		return err
	}
	return o.validateReload()
}

// validateHTTPOverrides applies only to explicitly authored CLI values.
func (o serveOptions) validateHTTPOverrides() error {
	if o.overrides.host && strings.TrimSpace(o.host) == "" {
		return fmt.Errorf("--host cannot be empty")
	}
	if o.overrides.port && (o.port < 1 || o.port > 65535) {
		return fmt.Errorf("--port must be between 1 and 65535")
	}
	if o.overrides.requestTimeout && o.requestTimeout <= 0 {
		return fmt.Errorf("--request-timeout must be greater than zero")
	}
	if o.overrides.maxConcurrency && o.maxConcurrency < 1 {
		return fmt.Errorf("--max-concurrency must be at least one")
	}
	return nil
}

// validateReload prevents a development process supervisor becoming a deployment path.
func (o serveOptions) validateReload() error {
	if !o.reload {
		return nil
	}
	if strings.TrimSpace(o.output) != "" {
		return fmt.Errorf("--reload uses ephemeral immutable artifacts and cannot use --output")
	}
	if o.allowRemote || !isLoopbackHost(o.host) {
		return fmt.Errorf("--reload is development-only and requires a loopback host without --allow-remote")
	}
	return nil
}

// serveBundle lends the workspace for eval capture; only reload enables general editing.
func (a *application) serveBundle(command *cobra.Command, bundle engine.Bundle, options serveOptions) error {
	// Serve native Go bundles directly in-process via goruntime without Python framework setup.
	if isNativeGoBundle(bundle) {
		if options.reload {
			return a.serveNativeReload(command, bundle, options)
		}
		return a.serveNativeBundle(command, bundle, options)
	}
	assets, releaseAssets, err := stagePlayground()
	if err != nil {
		return err
	}
	defer releaseAssets()
	options.playgroundAssets = assets
	if options.reload {
		options.authoringRoot = bundle.Directory
		return a.serveReload(command, bundle, options)
	}
	refreshed, python, err := a.reloadBundleAndPython(command, bundle.Directory)
	if err != nil {
		return err
	}
	bundle = refreshed
	defer python.releaseLease()
	// Local dev `harnest serve` enables Playground by default while compiled
	// production server.yaml keeps it off unless explicitly configured.
	options.devPlaygroundDefault = !playgroundExplicitlyConfigured(bundle)
	artifact, cleanup, cached, err := a.serveArtifact(
		command, bundle, python, options.output,
	)
	if err != nil {
		return err
	}
	defer cleanup()
	if cached {
		fmt.Fprintf(
			command.ErrOrStderr(),
			"Using cached compilation for %s\n",
			bundle.Config.Metadata.Name,
		)
	}
	launcher, err := compiledLauncher(artifact)
	if err != nil {
		return err
	}
	args := options.arguments(launcher)
	// The mutable server.yaml is authoritative unless an operator explicitly
	// supplied a serve flag, so the CLI must not advertise stale defaults.
	fmt.Fprintf(
		command.ErrOrStderr(),
		"Serving %s using %s; compiled server.yaml supplies HTTP defaults\n",
		bundle.Config.Metadata.Name, python.Executable,
	)
	server := a.system.commandContext(command.Context(), python.Executable, args...)
	// An environment handoff keeps older locked launchers compatible with this CLI.
	server.Env = append(evaluationEnvironment(command, bundle), "HARNEST_PLAYGROUND_EVAL_ROOT="+bundle.Directory)
	if err := runCommand(server, command.InOrStdin(), command.OutOrStdout(), command.ErrOrStderr()); err != nil {
		return fmt.Errorf("run generated harnest-agent: %w", err)
	}
	return nil
}

// serveArtifact chooses explicit output, managed cache, or contributor temp state.
func (a *application) serveArtifact(
	command *cobra.Command,
	bundle engine.Bundle,
	python pythonSelection,
	output string,
) (string, func(), bool, error) {
	// A judge override can change declarations during authored imports. Keep the default cache intact.
	if strings.TrimSpace(output) == "" && managedServeArtifactCacheAvailable(python) && len(selectedEvaluation(command).Judges) == 0 {
		artifact, cached, err := a.prepareCachedServeArtifact(command, bundle, python)
		return artifact, func() {}, cached, err
	}
	artifact, cleanup, err := compiledArtifactDirectory(
		output, bundle.Config.Metadata.Name, "harnest-serve-",
	)
	if err != nil {
		return "", nil, false, err
	}
	if err := a.compileBundle(command, python, bundle, artifact, command.InOrStdin()); err != nil {
		cleanup()
		return "", nil, false, err
	}
	return artifact, cleanup, false, nil
}

// compiledArtifactDirectory owns cleanup only when the caller did not request retention.
func compiledArtifactDirectory(output, name, prefix string) (string, func(), error) {
	if strings.TrimSpace(output) != "" {
		return output, func() {}, nil
	}
	root, err := os.MkdirTemp("", prefix)
	if err != nil {
		return "", nil, fmt.Errorf("create temporary artifact root: %w", err)
	}
	return filepath.Join(root, name), func() { _ = os.RemoveAll(root) }, nil
}

// compileBundle preserves source-run behavior independently of standalone bundle selections.
func (a *application) compileBundle(
	command *cobra.Command,
	python pythonSelection,
	bundle engine.Bundle,
	artifact string,
	stdin io.Reader,
) error {
	var output bytes.Buffer
	args := []string{"compile", bundle.Directory, "--source-run", "--output", artifact, "--entrypoint", bundle.Config.Spec.Entrypoint, "--framework", bundle.Config.Spec.Framework.Name, "--mode", bundle.Config.Spec.Framework.EffectiveMode()}
	args = withCLICompilerInterface(args, bundle)
	return runPythonCLI(command.Context(), a, python, args, a.packSubprocessEnv(evaluationEnvironment(command, bundle)), stdin, &output, command.ErrOrStderr())
}

// withCLICompilerInterface keeps source policy identical across every compile path.
func withCLICompilerInterface(arguments []string, bundle engine.Bundle) []string {
	if bundle.Config.Spec.Interfaces.CLI {
		return append(arguments, "--enable-cli")
	}
	return arguments
}

func compiledLauncher(artifact string) (string, error) {
	launcher := filepath.Join(artifact, "harnest-agent")
	info, err := os.Lstat(launcher)
	if err != nil {
		return "", fmt.Errorf("inspect generated launcher: %w", err)
	}
	if !info.Mode().IsRegular() {
		return "", fmt.Errorf("generated launcher %s is not a regular file", launcher)
	}
	return launcher, nil
}

// arguments carries CLI-owned source authority and forces loopback under reload.
func (o serveOptions) arguments(launcher string) []string {
	args := []string{launcher, "serve"}
	if o.authoringRoot != "" {
		args = append(args, "--authoring-root", o.authoringRoot)
	}
	if o.playgroundAssets != "" {
		args = append(args, "--playground-assets", o.playgroundAssets)
	}
	args = o.appendPlaygroundFlag(args)
	if o.reload || o.overrides.host {
		args = append(args, "--host", o.host)
	}
	if o.overrides.port {
		args = append(args, "--port", strconv.Itoa(o.port))
	}
	if o.overrides.requestTimeout {
		args = append(args, "--request-timeout", strconv.FormatFloat(o.requestTimeout, 'g', -1, 64))
	}
	if o.overrides.maxConcurrency {
		args = append(args, "--max-concurrency", strconv.Itoa(o.maxConcurrency))
	}
	if o.overrides.allowRemote && o.allowRemote {
		args = append(args, "--allow-remote")
	}
	return args
}

// appendPlaygroundFlag forwards explicit CLI choices or the local dev default.
func (o serveOptions) appendPlaygroundFlag(args []string) []string {
	if o.overrides.playground {
		if o.playground {
			return append(args, "--playground")
		}
		return append(args, "--no-playground")
	}
	// Enable Playground automatically during local `harnest serve` when the
	// authored project did not explicitly configure server.playground.enabled.
	if o.devPlaygroundDefault {
		return append(args, "--playground")
	}
	return args
}

// playgroundExplicitlyConfigured reports whether authored config owns playground.enabled.
func playgroundExplicitlyConfigured(bundle engine.Bundle) bool {
	if bundle.Config.Server != nil && bundle.Config.Server.Playground != nil && bundle.Config.Server.Playground.Enabled != nil {
		return true
	}
	// A legacy server.yaml file owns its own playground.enabled setting.
	_, err := os.Lstat(filepath.Join(bundle.Directory, "server.yaml"))
	return err == nil
}

// isLoopbackHost accepts only names and addresses that cannot bind externally.
func isLoopbackHost(host string) bool {
	trimmed := strings.TrimSpace(host)
	if strings.EqualFold(trimmed, "localhost") {
		return true
	}
	ip := net.ParseIP(trimmed)
	return ip != nil && ip.IsLoopback()
}

// writeNativeDirectoryCompileArtifacts emits harnest-build-report.json and server.yaml beside agent-ir.json.
func writeNativeDirectoryCompileArtifacts(output string, doc *agentir.Document, embeddedPython bool) error {
	if err := writeNativeDirectoryBuildReport(output, doc, embeddedPython); err != nil {
		return err
	}
	return writeNativeServerYAML(output, doc.Runtime.Server)
}

// writeNativeDirectoryBuildReport records native Go compile metadata in harnest-build-report.json.
func writeNativeDirectoryBuildReport(output string, doc *agentir.Document, embeddedPython bool) error {
	plan := agentlauncher.ForDocument(doc)
	report := map[string]any{
		"format":         "native_go",
		"apiVersion":     doc.APIVersion,
		"agent":          doc.Metadata.Name,
		"digest":         doc.Digest,
		"pythonRequired": doc.Runtime.Python.Required,
		"packaging":      doc.Runtime.Python.Packaging,
		"embeddedPython": embeddedPython,
		"unitKinds":      doc.UnitKinds(),
		"capabilities":   plan,
	}
	raw, err := json.MarshalIndent(report, "", "  ")
	if err != nil {
		return err
	}
	return os.WriteFile(filepath.Join(output, "harnest-build-report.json"), append(raw, '\n'), 0o644)
}

// writeNativeServerYAML emits a canonical server.yaml mirroring the compiled ServerRuntimeSpec.
func writeNativeServerYAML(output string, srv agentir.ServerRuntimeSpec) error {
	doc := buildServerYAMLMap(srv)
	raw, err := yaml.Marshal(doc)
	if err != nil {
		return err
	}
	return os.WriteFile(filepath.Join(output, "server.yaml"), raw, 0o644)
}

// buildServerYAMLMap builds the YAML-serializable map for server.yaml from agentir.ServerRuntimeSpec.
func buildServerYAMLMap(srv agentir.ServerRuntimeSpec) map[string]any {
	out := map[string]any{
		"apiVersion":      agentir.APIVersion,
		"kind":            "Server",
		"a2a":             srv.A2A,
		"agui":            srv.AGUI,
		"live":            srv.Live,
		"openapi":         srv.OpenAPI,
		"frameworkServer": srv.FrameworkServer,
		"playground":      map[string]any{"enabled": srv.Playground},
		"http":            buildServerHTTPYAML(srv),
	}
	if srv.AgentPrincipal != nil && strings.TrimSpace(*srv.AgentPrincipal) != "" {
		out["agentPrincipal"] = strings.TrimSpace(*srv.AgentPrincipal)
	}
	if srv.MaxRequestBytes != nil && *srv.MaxRequestBytes > 0 {
		out["limits"] = map[string]any{"maxRequestBytes": *srv.MaxRequestBytes}
	}
	if tlsMap := buildServerTLSYAML(srv.TLS); len(tlsMap) > 0 {
		out["tls"] = tlsMap
	}
	if len(srv.ProtectedStatePrefixes) > 0 {
		out["protectedStatePrefixes"] = append([]string(nil), srv.ProtectedStatePrefixes...)
	}
	return out
}

// buildServerHTTPYAML projects bind, concurrency, and timeout defaults into the server.yaml http block.
func buildServerHTTPYAML(srv agentir.ServerRuntimeSpec) map[string]any {
	httpMap := map[string]any{
		"allowRemote": srv.AllowRemote,
	}
	if srv.Host != nil && strings.TrimSpace(*srv.Host) != "" {
		httpMap["host"] = strings.TrimSpace(*srv.Host)
	}
	if srv.Port != nil && *srv.Port > 0 {
		httpMap["port"] = *srv.Port
	}
	if srv.MaxConcurrentRequests != nil && *srv.MaxConcurrentRequests > 0 {
		httpMap["maxConcurrentRequests"] = *srv.MaxConcurrentRequests
	}
	if srv.RequestTimeoutSeconds != nil && *srv.RequestTimeoutSeconds > 0 {
		httpMap["requestTimeoutSeconds"] = *srv.RequestTimeoutSeconds
	}
	return httpMap
}

// buildServerTLSYAML projects configured TLS and mTLS fields into the server.yaml tls block.
func buildServerTLSYAML(tls *agentir.TLSRuntimeSpec) map[string]any {
	if tls == nil {
		return nil
	}
	out := map[string]any{}
	if strings.TrimSpace(tls.CertFile) != "" {
		out["certFile"] = strings.TrimSpace(tls.CertFile)
	}
	if strings.TrimSpace(tls.KeyFile) != "" {
		out["keyFile"] = strings.TrimSpace(tls.KeyFile)
	}
	if tls.CACerts != nil && strings.TrimSpace(*tls.CACerts) != "" {
		out["caCerts"] = strings.TrimSpace(*tls.CACerts)
	}
	if strings.TrimSpace(tls.ClientAuth) != "" {
		out["clientAuth"] = strings.TrimSpace(tls.ClientAuth)
	}
	return out
}
