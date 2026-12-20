// `harnest runtime`: installs the CLI's Python runtime; parent of `harnest runtime build`.

package main

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"runtime"
	"strings"

	"github.com/spf13/cobra"

	"harnest.dev/harnest/internal/runtimewheel"
	"harnest.dev/harnest/internal/uvbootstrap"
)

type runtimeInstallOptions struct {
	directory       string
	bootstrapPython string
}

type runtimeBootstrapError struct {
	cause error
}

func (e runtimeBootstrapError) Error() string { return e.cause.Error() }
func (e runtimeBootstrapError) Unwrap() error { return e.cause }

// newRuntimeCommand separates CLI bootstrap installation from portable agent runtime builds.
func (a *application) newRuntimeCommand() *cobra.Command {
	command := &cobra.Command{
		Use:   "runtime",
		Short: "Manage Python environments and portable agent runtime packs",
	}
	command.AddCommand(a.newRuntimeInstallCommand(), a.newRuntimeBuildCommand())
	return command
}

// newRuntimeInstallCommand configures installation with a supported bootstrap Python.
func (a *application) newRuntimeInstallCommand() *cobra.Command {
	options := runtimeInstallOptions{
		bootstrapPython: strings.TrimSpace(a.system.getenv("HARNEST_BOOTSTRAP_PYTHON")),
	}
	command := &cobra.Command{
		Use:   "install",
		Short: "Install the embedded Python runtime into a managed environment",
		Args:  cobra.NoArgs,
		RunE: func(command *cobra.Command, _ []string) error {
			directory, err := a.runtimeDirectory(options.directory)
			if err != nil {
				return err
			}
			artifact, err := a.system.embeddedWheel(a.version)
			if err != nil {
				return fmt.Errorf("load embedded Python runtime: %w", err)
			}
			if err := a.installRuntimeWithDiagnostics(command, directory, options.bootstrapPython, artifact); err != nil {
				return err
			}
			fmt.Fprintf(command.OutOrStdout(), "Installed embedded Harnest runtime %s at %s\n", a.version, directory)
			return nil
		},
	}
	command.Flags().StringVar(
		&options.directory,
		"directory",
		"",
		"managed runtime directory (default: HARNEST_RUNTIME_DIR or ~/.harnest/runtime)",
	)
	command.Flags().StringVar(
		&options.bootstrapPython,
		"bootstrap-python",
		options.bootstrapPython,
		"Python 3.11+ executable used instead of Harnest-managed Python",
	)
	return command
}

func (a *application) installRuntime(
	command *cobra.Command,
	directory string,
	bootstrapPython string,
	artifact runtimewheel.Artifact,
) error {
	wheelPath, cleanup, err := stageRuntimeWheel(artifact)
	if err != nil {
		return err
	}
	defer cleanup()
	bootstrap, discoveryErr := a.resolveBootstrapPython(command.Context(), bootstrapPython)
	if discoveryErr != nil && bootstrapPython == "" {
		return a.installRuntimeWithManagedPython(command, directory, wheelPath, discoveryErr)
	}
	if discoveryErr != nil {
		return discoveryErr
	}
	installErr := a.installRuntimeWithPython(command, directory, bootstrap, wheelPath)
	if bootstrapPython == "" && isRuntimeBootstrapError(installErr) {
		// A version-compatible interpreter can still lack venv/ensurepip support;
		// the managed path keeps that host packaging detail out of the user contract.
		return a.installRuntimeWithManagedPython(command, directory, wheelPath, installErr)
	}
	return installErr
}

// installRuntimeWithPython creates and populates the managed runtime using a host Python interpreter.
func (a *application) installRuntimeWithPython(
	command *cobra.Command,
	directory, bootstrap, wheelPath string,
) error {
	target, err := absoluteRuntimeTarget(directory)
	// Fail early if a relative target directory cannot be resolved before pinning subprocess Dir.
	if err != nil {
		return err
	}
	// Prefer system or embedded uv with the host Python so UV_INDEX_URL, UV_DEFAULT_INDEX, and uv.toml are honored.
	if uvPath, embeddedUV, cleanupUV, uvErr := a.resolveUVWithOrigin(); uvErr == nil {
		defer cleanupUV()
		if err := a.installHostPythonWithUV(command, target, uvPath, embeddedUV, bootstrap, wheelPath); err == nil {
			return nil
		} else if !isRuntimeBootstrapError(err) {
			return err
		}
		// Fall back to the host interpreter's stdlib venv + pip when uv cannot initialize the host Python venv.
		return a.installRuntimeWithStdlibVenv(command, target, bootstrap, wheelPath)
	}
	return a.installRuntimeWithStdlibVenv(command, target, bootstrap, wheelPath)
}

// installHostPythonWithUV creates the host-Python venv via resolved uv and retries embedded uv if system uv fails.
func (a *application) installHostPythonWithUV(
	command *cobra.Command,
	target, uvPath string,
	embeddedUV bool,
	bootstrap, wheelPath string,
) error {
	err := a.installRuntimeWithUV(command, target, uvPath, bootstrap, wheelPath, false)
	// Return immediately on success or when embedded uv / explicit HARNEST_UV was already used.
	if err == nil || embeddedUV || strings.TrimSpace(a.system.getenv("HARNEST_UV")) != "" {
		return err
	}
	embPath, embCleanup, embErr := a.stageEmbeddedUV()
	// Keep the original system-uv error if no embedded uv fallback is available in this build.
	if embErr != nil {
		return err
	}
	defer embCleanup()
	return a.installRuntimeWithUV(command, target, embPath, bootstrap, wheelPath, false)
}

// installRuntimeWithStdlibVenv creates the managed runtime using the host interpreter's stdlib venv and pip.
func (a *application) installRuntimeWithStdlibVenv(
	command *cobra.Command,
	target, bootstrap, wheelPath string,
) error {
	workingDirectory := runtimeCommandWorkingDirectory(target, wheelPath)
	// Run stdlib venv creation in a stable existing directory so stale caller CWDs cannot fail bootstrap.
	if err := a.runRuntimeCommandInDirectory(command, workingDirectory, nil, bootstrap, "-m", "venv", target); err != nil {
		return runtimeBootstrapError{cause: fmt.Errorf("create managed Python environment: %w", err)}
	}
	python := runtimePythonPath(target)
	// Keep pip install pinned to the same stable working directory while installing the staged wheel.
	if err := a.runRuntimeCommandInDirectory(
		command,
		workingDirectory,
		nil,
		python,
		"-m", "pip", "--disable-pip-version-check", "install", "--upgrade", wheelPath,
	); err != nil {
		return fmt.Errorf("install embedded Harnest runtime: %w", err)
	}
	return nil
}

func isRuntimeBootstrapError(err error) bool {
	var bootstrapErr runtimeBootstrapError
	return errors.As(err, &bootstrapErr)
}

// installRuntimeWithManagedPython bootstraps a managed Python interpreter and Harnest wheel via system or embedded uv.
func (a *application) installRuntimeWithManagedPython(
	command *cobra.Command,
	directory, wheelPath string,
	discoveryErr error,
) error {
	target, err := absoluteRuntimeTarget(directory)
	// Resolve relative targets before changing process.Dir so uv creates the environment at the requested location.
	if err != nil {
		return err
	}
	uvPath, embeddedUV, cleanup, err := a.resolveUVWithOrigin()
	// Surface missing uv alongside the earlier host-Python discovery failure.
	if err != nil {
		return fmt.Errorf("bootstrap managed Python after %v: %w", discoveryErr, err)
	}
	defer cleanup()
	writeManagedPythonBootstrapNotice(command.OutOrStdout(), uvPath, embeddedUV)
	managedErr := a.installRuntimeWithUV(command, target, uvPath, uvbootstrap.ManagedPythonVersion, wheelPath, true)
	if managedErr == nil {
		return nil
	}
	// Retry with bundled embedded uv when an older or misconfigured system uv on PATH failed to install Python 3.14.
	if !embeddedUV && strings.TrimSpace(a.system.getenv("HARNEST_UV")) == "" {
		if embPath, embCleanup, embErr := a.stageEmbeddedUV(); embErr == nil {
			defer embCleanup()
			if retryErr := a.installRuntimeWithUV(command, target, embPath, uvbootstrap.ManagedPythonVersion, wheelPath, true); retryErr == nil {
				return nil
			}
			// If managed Python downloads are blocked (e.g. offline corporate firewall), let embedded uv probe host/registry Pythons.
			if fallbackErr := a.installRuntimeWithUVSystemDiscovery(command, target, embPath, wheelPath); fallbackErr == nil {
				return nil
			}
		}
	}
	// Last resort when managed download fails: let uv use any compatible system or Windows Registry Python directly.
	if fallbackErr := a.installRuntimeWithUVSystemDiscovery(command, target, uvPath, wheelPath); fallbackErr == nil {
		return nil
	}
	return managedErr
}

// writeManagedPythonBootstrapNotice prints which uv executable is being used for managed Python installation.
func writeManagedPythonBootstrapNotice(out io.Writer, uvPath string, embeddedUV bool) {
	// Report accurately whether managed Python is being installed via system uv or embedded uv.
	if embeddedUV {
		fmt.Fprintf(
			out,
			"No compatible system Python found; installing managed Python %s with embedded uv %s.\n",
			uvbootstrap.ManagedPythonVersion,
			uvbootstrap.Version,
		)
		return
	}
	fmt.Fprintf(
		out,
		"No compatible system Python found; installing managed Python %s with system uv (%s).\n",
		uvbootstrap.ManagedPythonVersion,
		uvPath,
	)
}

// installRuntimeWithUV creates the runtime venv and installs the embedded wheel using the selected uv binary.
func (a *application) installRuntimeWithUV(
	command *cobra.Command,
	target, uvPath, pythonSpec, wheelPath string,
	managedOnly bool,
) error {
	overrides := map[string]string{
		"UV_PYTHON_INSTALL_DIR": managedPythonDirectory(target),
	}
	// Ensure uv.toml `python-downloads = "manual"` does not block managed Python installation unless downloads are explicitly disabled.
	if managedOnly && !strings.EqualFold(strings.TrimSpace(a.system.getenv("UV_PYTHON_DOWNLOADS")), "never") {
		overrides["UV_PYTHON_DOWNLOADS"] = "automatic"
	}
	environment := a.uvEnvironment(overrides)
	workingDirectory := runtimeCommandWorkingDirectory(target, uvPath)
	venvArgs := []string{"venv", "--python", pythonSpec}
	// Request uv-managed CPython explicitly when no compatible system interpreter was found.
	if managedOnly {
		venvArgs = append(venvArgs, "--managed-python")
	}
	venvArgs = append(venvArgs, "--clear", target)
	// Pin uv's working directory outside target so --clear cannot unlink uv's own CWD and stale shell CWDs never fail bootstrap.
	if err := a.runRuntimeCommandInDirectory(command, workingDirectory, environment, uvPath, venvArgs...); err != nil {
		if managedOnly {
			return fmt.Errorf("install managed Python %s: %w", pythonSpec, err)
		}
		return runtimeBootstrapError{cause: fmt.Errorf("create managed Python environment: %w", err)}
	}
	// Install the staged wheel from the same verified working directory so uv never depends on the caller's shell CWD.
	if err := a.runRuntimeCommandInDirectory(
		command,
		workingDirectory,
		environment,
		uvPath,
		"pip", "install", "--python", runtimePythonPath(target), "--upgrade", wheelPath,
	); err != nil {
		return fmt.Errorf("install embedded Harnest runtime: %w", err)
	}
	return nil
}

// installRuntimeWithUVSystemDiscovery asks uv to create the runtime using any compatible host/registry Python without requiring a download.
func (a *application) installRuntimeWithUVSystemDiscovery(
	command *cobra.Command,
	target, uvPath, wheelPath string,
) error {
	environment := a.uvEnvironment(map[string]string{
		"UV_PYTHON_INSTALL_DIR": managedPythonDirectory(target),
	})
	workingDirectory := runtimeCommandWorkingDirectory(target, uvPath)
	// Prefer any supported system Python (including PEP 514 Windows Registry installs) when managed download fails.
	if err := a.runRuntimeCommandInDirectory(
		command,
		workingDirectory,
		environment,
		uvPath,
		"venv", "--python", uvbootstrap.SupportedPythonSpec, "--python-preference", "only-system", "--clear", target,
	); err != nil {
		return err
	}
	// Install the staged Harnest wheel into the discovered system-Python environment.
	return a.runRuntimeCommandInDirectory(
		command,
		workingDirectory,
		environment,
		uvPath,
		"pip", "install", "--python", runtimePythonPath(target), "--upgrade", wheelPath,
	)
}

// stageEmbeddedUV extracts the release-bundled uv binary to a temporary directory for isolated execution.
func (a *application) stageEmbeddedUV() (string, func(), error) {
	artifact, err := a.system.embeddedUV()
	if err != nil {
		return "", nil, err
	}
	return stageUV(artifact)
}

// resolveUV prefers HARNEST_UV or a system-installed uv on PATH before staging the embedded uv binary.
func (a *application) resolveUV() (string, func(), error) {
	path, _, cleanup, err := a.resolveUVWithOrigin()
	return path, cleanup, err
}

// resolveUVWithOrigin resolves the preferred uv executable and reports whether it came from the embedded bundle.
func (a *application) resolveUVWithOrigin() (string, bool, func(), error) {
	// Honor an explicit HARNEST_UV override when configured by the user or corporate tooling.
	if override := strings.TrimSpace(a.system.getenv("HARNEST_UV")); override != "" {
		resolved, err := a.system.lookPath(override)
		// Fail loudly on an explicit HARNEST_UV override instead of silently falling back.
		if err != nil {
			return "", false, nil, fmt.Errorf("HARNEST_UV executable %q is unavailable: %w", override, err)
		}
		return resolved, false, func() {}, nil
	}
	// Prefer an already-installed system uv on PATH so host wrappers, certs, and caches are reused first.
	if executable, err := a.system.lookPath("uv"); err == nil && strings.TrimSpace(executable) != "" {
		return executable, false, func() {}, nil
	}
	// Fall back to the embedded uv binary bundled in released Harnest executables.
	stagedPath, cleanup, err := a.stageEmbeddedUV()
	if err != nil {
		return "", false, nil, err
	}
	return stagedPath, true, cleanup, nil
}

// uvEnvironment builds subprocess env vars for uv, preserving user uv.toml, platform system certs, Python mirror, and legacy PIP_INDEX_URL.
func (a *application) uvEnvironment(overrides map[string]string) []string {
	return a.uvEnvironmentForOS(runtime.GOOS, os.Environ(), overrides)
}

// uvEnvironmentForOS applies platform-aware uv environment defaults over base without overwriting explicit caller settings.
func (a *application) uvEnvironmentForOS(goos string, base []string, overrides map[string]string) []string {
	merged := make(map[string]string, len(overrides)+4)
	for key, value := range overrides {
		merged[key] = value
	}
	merged["UV_NO_PROGRESS"] = "1"
	// Enable the platform native certificate store on Windows and macOS so corporate proxies and root CAs do not break uv downloads.
	if a.shouldEnablePlatformSystemCerts(goos, merged) {
		merged["UV_SYSTEM_CERTS"] = "true"
	}
	// Bridge legacy PIP_INDEX_URL to UV_DEFAULT_INDEX only when no explicit UV index env var is set.
	if a.shouldBridgePIPIndex(merged) {
		merged["UV_DEFAULT_INDEX"] = strings.TrimSpace(a.system.getenv("PIP_INDEX_URL"))
	}
	// Bridge HARNEST_PYTHON_MIRROR or a company pack pythonMirror to UV_PYTHON_INSTALL_MIRROR when the caller did not set one.
	if mirror := a.defaultPythonMirror(merged); mirror != "" {
		merged["UV_PYTHON_INSTALL_MIRROR"] = mirror
	}
	return mergedEnvironmentForOS(goos, base, merged)
}

// shouldEnablePlatformSystemCerts reports whether uv should default to the OS native TLS certificate store.
func (a *application) shouldEnablePlatformSystemCerts(goos string, overrides map[string]string) bool {
	// Default to platform certs on Windows (Cert Store) and macOS (Keychain) where enterprise root CAs are installed.
	if goos != "windows" && goos != "darwin" {
		return false
	}
	// Preserve any explicit caller or override TLS setting so users can opt out cleanly.
	if strings.TrimSpace(a.system.getenv("UV_SYSTEM_CERTS")) != "" ||
		strings.TrimSpace(a.system.getenv("UV_NATIVE_TLS")) != "" {
		return false
	}
	return strings.TrimSpace(overrides["UV_SYSTEM_CERTS"]) == "" &&
		strings.TrimSpace(overrides["UV_NATIVE_TLS"]) == ""
}

// defaultPythonMirror resolves an explicit Harnest or embedded pack Python download mirror without clobbering UV_PYTHON_INSTALL_MIRROR.
func (a *application) defaultPythonMirror(overrides map[string]string) string {
	// Always honor an explicit override or uv's own mirror variable first.
	if strings.TrimSpace(overrides["UV_PYTHON_INSTALL_MIRROR"]) != "" ||
		strings.TrimSpace(a.system.getenv("UV_PYTHON_INSTALL_MIRROR")) != "" {
		return ""
	}
	if mirror := strings.TrimSpace(a.system.getenv("HARNEST_PYTHON_MIRROR")); mirror != "" {
		return mirror
	}
	// Fall back to a company pack's declared Python mirror when running a branded pack binary.
	if a.embeddedPack != nil {
		return strings.TrimSpace(a.embeddedPack.Manifest.PythonMirror)
	}
	return ""
}

// shouldBridgePIPIndex reports whether PIP_INDEX_URL should populate UV_DEFAULT_INDEX for uv commands.
func (a *application) shouldBridgePIPIndex(overrides map[string]string) bool {
	if strings.TrimSpace(a.system.getenv("PIP_INDEX_URL")) == "" {
		return false
	}
	// Never override an explicit UV_DEFAULT_INDEX or UV_INDEX_URL from the caller or agent config.
	if strings.TrimSpace(a.system.getenv("UV_DEFAULT_INDEX")) != "" ||
		strings.TrimSpace(a.system.getenv("UV_INDEX_URL")) != "" {
		return false
	}
	return strings.TrimSpace(overrides["UV_DEFAULT_INDEX"]) == "" &&
		strings.TrimSpace(overrides["UV_INDEX_URL"]) == ""
}

// resolveBootstrapPython finds a supported 3.11+ host Python across PATH and Windows-native install locations.
func (a *application) resolveBootstrapPython(ctx context.Context, requested string) (string, error) {
	if requested != "" {
		return a.resolveRequestedBootstrapPython(ctx, requested)
	}
	candidates := a.collectBootstrapCandidates(ctx)
	problems := make([]string, 0, len(candidates))
	for _, executable := range candidates {
		resolved, err := a.validateBootstrapPythonExecutable(ctx, executable)
		// Return the first verified 3.11+ interpreter, resolving Store aliases to their real binary path.
		if err == nil {
			return resolved, nil
		}
		problems = append(problems, err.Error())
	}
	return "", unsupportedPythonError(problems)
}

// collectBootstrapCandidates merges PATH lookups and Windows-native locations with Store aliases tried last.
func (a *application) collectBootstrapCandidates(ctx context.Context) []string {
	var primary, deferred []string
	seen := make(map[string]struct{})
	add := func(executable string) {
		key := canonicalExecutableKey(executable, runtime.GOOS)
		// Deduplicate equivalent paths using the host OS's case sensitivity rules.
		if key == "" || executableAlreadyChecked(seen, key) {
			return
		}
		// Defer WindowsApps Store aliases behind direct installs so broken stubs never shadow real interpreters.
		if isWindowsAppsAlias(executable) {
			deferred = append(deferred, executable)
			return
		}
		primary = append(primary, executable)
	}
	for _, candidate := range bootstrapCandidatesForOS(runtime.GOOS) {
		if executable, err := a.system.lookPath(candidate); err == nil {
			add(executable)
		}
	}
	for _, executable := range a.extraDiscoveredPythons(ctx) {
		add(executable)
	}
	return append(primary, deferred...)
}

// resolveRequestedBootstrapPython validates an explicit --bootstrap-python or HARNEST_BOOTSTRAP_PYTHON override.
func (a *application) resolveRequestedBootstrapPython(ctx context.Context, requested string) (string, error) {
	executable, err := a.system.lookPath(requested)
	if err != nil {
		return "", fmt.Errorf("bootstrap Python executable %q is unavailable: %w", requested, err)
	}
	resolved, err := a.validateBootstrapPythonExecutable(ctx, executable)
	if err != nil {
		return "", err
	}
	return resolved, nil
}

// executableAlreadyChecked records executable in seen and reports whether it was already visited.
func executableAlreadyChecked(seen map[string]struct{}, executable string) bool {
	if _, exists := seen[executable]; exists {
		return true
	}
	seen[executable] = struct{}{}
	return false
}

// unsupportedPythonError explains the minimum version after discovery is exhausted.
func unsupportedPythonError(problems []string) error {
	detail := "no Python executable was found on PATH"
	if len(problems) != 0 {
		detail = strings.Join(problems, "; ")
	}
	return fmt.Errorf(
		"Python 3.11 or newer was not found: %s",
		detail,
	)
}

// validateBootstrapPython rejects hosts older than the runtime package supports.
func (a *application) validateBootstrapPython(ctx context.Context, executable string) error {
	_, err := a.validateBootstrapPythonExecutable(ctx, executable)
	return err
}

// validateBootstrapPythonExecutable verifies Python 3.11+ and resolves WindowsApps aliases to their real executable path.
func (a *application) validateBootstrapPythonExecutable(ctx context.Context, executable string) (string, error) {
	process := a.system.commandContext(
		ctx,
		executable,
		"-c",
		"import platform, sys; import os; print(platform.python_version()); print(os.path.realpath(sys.executable)); raise SystemExit(0 if sys.version_info >= (3, 11) else 1)",
	)
	var stdout bytes.Buffer
	process.Stdout = &stdout
	process.Stderr = io.Discard
	if err := process.Run(); err != nil {
		version := firstNonEmptyLine(stdout.String())
		// Report the detected version cleanly when an older interpreter was executed.
		if version != "" {
			return "", fmt.Errorf("Python %s at %s is unsupported", version, executable)
		}
		return "", fmt.Errorf("inspect Python at %s: %w", executable, err)
	}
	// Resolve Microsoft Store App Execution Aliases to the underlying python.exe so uv venv does not choke on the reparse point.
	if isWindowsAppsAlias(executable) {
		if resolved := secondNonEmptyLine(stdout.String()); resolved != "" && existingFile(resolved) {
			return resolved, nil
		}
	}
	return executable, nil
}

// firstNonEmptyLine returns the first trimmed non-empty line from probe output.
func firstNonEmptyLine(output string) string {
	for _, line := range strings.Split(output, "\n") {
		if trimmed := strings.TrimSpace(line); trimmed != "" {
			return trimmed
		}
	}
	return ""
}

// secondNonEmptyLine returns the second trimmed non-empty line (resolved sys.executable) from probe output.
func secondNonEmptyLine(output string) string {
	foundFirst := false
	for _, line := range strings.Split(output, "\n") {
		trimmed := strings.TrimSpace(line)
		// Skip blank lines before and between probe outputs.
		if trimmed == "" {
			continue
		}
		if !foundFirst {
			foundFirst = true
			continue
		}
		return trimmed
	}
	return ""
}

// installRuntimeWithDiagnostics runs installRuntime and captures output to a Windows log file if bootstrap fails.
func (a *application) installRuntimeWithDiagnostics(
	command *cobra.Command,
	directory, bootstrapPython string,
	artifact runtimewheel.Artifact,
) error {
	// Only tee console output on Windows where MSI deferred custom actions hide stdout/stderr on rollback.
	if runtime.GOOS != "windows" {
		return a.installRuntime(command, directory, bootstrapPython, artifact)
	}
	var transcript bytes.Buffer
	origOut, origErr := command.OutOrStdout(), command.ErrOrStderr()
	command.SetOut(io.MultiWriter(origOut, &transcript))
	command.SetErr(io.MultiWriter(origErr, &transcript))
	defer func() {
		command.SetOut(origOut)
		command.SetErr(origErr)
	}()
	err := a.installRuntime(command, directory, bootstrapPython, artifact)
	if err != nil {
		writeWindowsRuntimeInstallLog(directory, err, transcript.String())
	}
	return err
}

// writeWindowsRuntimeInstallLog persists runtime install errors and subprocess output on Windows MSI failures.
func writeWindowsRuntimeInstallLog(directory string, installErr error, transcript string) {
	if installErr == nil {
		return
	}
	target, err := absoluteRuntimeTarget(directory)
	if err != nil {
		return
	}
	parent := filepath.Dir(target)
	if err := os.MkdirAll(parent, 0o700); err != nil {
		return
	}
	var content strings.Builder
	content.WriteString("error: ")
	content.WriteString(installErr.Error())
	content.WriteByte('\n')
	if trimmed := strings.TrimSpace(transcript); trimmed != "" {
		content.WriteString("\noutput:\n")
		content.WriteString(trimmed)
		content.WriteByte('\n')
	}
	_ = os.WriteFile(filepath.Join(parent, "runtime-install.log"), []byte(content.String()), 0o600)
}

func (a *application) runRuntimeCommand(command *cobra.Command, executable string, arguments ...string) error {
	process := a.system.commandContext(command.Context(), executable, arguments...)
	return runCommand(
		process,
		command.InOrStdin(),
		command.OutOrStdout(),
		command.ErrOrStderr(),
	)
}

// runRuntimeCommandWithEnvironment runs a runtime subprocess with explicit environment variables.
func (a *application) runRuntimeCommandWithEnvironment(
	command *cobra.Command,
	environment []string,
	executable string,
	arguments ...string,
) error {
	return a.runRuntimeCommandInDirectory(command, "", environment, executable, arguments...)
}

// runRuntimeCommandInDirectory executes a runtime subprocess with optional working directory and environment overrides.
func (a *application) runRuntimeCommandInDirectory(
	command *cobra.Command,
	directory string,
	environment []string,
	executable string,
	arguments ...string,
) error {
	process := a.system.commandContext(command.Context(), executable, arguments...)
	// Setting process.Dir insulates uv and bootstrap interpreters from removed or unlinked caller CWDs.
	if directory != "" {
		process.Dir = directory
	}
	// Apply explicit environment variables only when provided so callers can inherit process defaults cleanly.
	if environment != nil {
		process.Env = environment
	}
	return runCommand(
		process,
		command.InOrStdin(),
		command.OutOrStdout(),
		command.ErrOrStderr(),
	)
}

// absoluteRuntimeTarget normalizes target paths without consulting os.Getwd when already absolute.
func absoluteRuntimeTarget(directory string) (string, error) {
	// Avoid filepath.Abs for absolute paths because os.Getwd fails when invoked from an unlinked shell directory.
	if filepath.IsAbs(directory) {
		return filepath.Clean(directory), nil
	}
	return filepath.Abs(directory)
}

// runtimeCommandWorkingDirectory chooses an existing directory outside targetDirectory so `uv venv --clear`
// never removes its own working directory and callers in unlinked shells never trigger missing-CWD errors.
func runtimeCommandWorkingDirectory(targetDirectory, stagedAssetPath string) string {
	cleanedTarget := filepath.Clean(targetDirectory)
	parent := filepath.Dir(cleanedTarget)
	// Prefer targetDirectory's parent when it exists and is distinct from the cleared target itself.
	if parent != "" && parent != cleanedTarget {
		// Verify parent exists on disk before using it because fresh runtime installs may not have created ~/.harnest yet.
		if info, err := os.Stat(parent); err == nil && info.IsDir() {
			return parent
		}
	}
	stagedDirectory := filepath.Dir(stagedAssetPath)
	// Fall back to the staged asset directory created by MkdirTemp when the target's parent does not exist yet.
	if stagedDirectory != "" {
		// Guard against synthetic test paths where stagedAssetPath may not live on disk.
		if info, err := os.Stat(stagedDirectory); err == nil && info.IsDir() {
			return stagedDirectory
		}
	}
	return os.TempDir()
}

// stageRuntimeWheel keeps every candidate in a private directory removed with the SDK.
func stageRuntimeWheel(artifact runtimewheel.Artifact) (string, func(), error) {
	wheel, cleanup, err := stageEmbeddedArtifact("harnest-embedded-runtime-", artifact.Name, artifact.Contents, 0o600)
	if err != nil {
		return "", nil, err
	}
	for _, adapter := range artifact.Adapters {
		filename := filepath.Join(filepath.Dir(wheel), filepath.Base(adapter.Name))
		if err := os.WriteFile(filename, adapter.Contents, 0o600); err != nil {
			cleanup()
			return "", nil, fmt.Errorf("stage adapter wheel: %w", err)
		}
	}
	return wheel, cleanup, nil
}

// withAdapterWheels offers local distributions without adding unselected adapters
// to the environment or recording temporary paths in portable hash locks.
func withAdapterWheels(wheel string, arguments ...string) []string {
	entries, _ := os.ReadDir(filepath.Dir(wheel))
	for _, entry := range entries {
		if strings.HasPrefix(entry.Name(), "harnest_") && strings.HasSuffix(entry.Name(), ".whl") {
			return append(arguments, "--find-links", filepath.Dir(wheel))
		}
	}
	return arguments
}

func stageUV(artifact uvbootstrap.Artifact) (string, func(), error) {
	return stageEmbeddedArtifact("harnest-embedded-uv-", artifact.Name, artifact.Contents, 0o700)
}

func stageEmbeddedArtifact(prefix, name string, contents []byte, mode os.FileMode) (string, func(), error) {
	directory, err := os.MkdirTemp("", prefix)
	if err != nil {
		return "", nil, fmt.Errorf("create embedded artifact staging directory: %w", err)
	}
	cleanup := func() { _ = os.RemoveAll(directory) }
	artifactPath := filepath.Join(directory, filepath.Base(name))
	if err := os.WriteFile(artifactPath, contents, mode); err != nil {
		cleanup()
		return "", nil, fmt.Errorf("stage embedded artifact: %w", err)
	}
	return artifactPath, cleanup, nil
}

func managedPythonDirectory(runtimeDirectory string) string {
	return filepath.Join(filepath.Dir(runtimeDirectory), "python")
}

// runtimePythonPath returns the interpreter inside a uv-created environment on this host.
func runtimePythonPath(directory string) string {
	return environmentPython(runtime.GOOS, directory)
}

// environmentPython follows uv's environment layout, which differs on Windows.
func environmentPython(goos, directory string) string {
	if goos == "windows" {
		return filepath.Join(directory, "Scripts", "python.exe")
	}
	return filepath.Join(directory, "bin", "python")
}
