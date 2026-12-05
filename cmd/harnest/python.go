// Chooses the Python interpreter for a command and loads the agent bundle it runs against.

package main

import (
	"context"
	"fmt"
	"io"
	"os"
	"os/exec"
	"path/filepath"
	"reflect"
	"runtime"
	"sort"
	"strings"

	"harnest.dev/harnest/engine"
	"harnest.dev/harnest/internal/agentscaffold"
)

type pythonSelection struct {
	Executable string
	Source     string
	release    func()
}

// releaseLease relinquishes managed-environment ownership exactly once.
func (p pythonSelection) releaseLease() {
	if p.release != nil {
		p.release()
	}
}

// resolvePython prefers explicit overrides, then the managed runtime and host PATH.
func (a *application) resolvePython() (pythonSelection, error) {
	if value := strings.TrimSpace(a.pythonFlag); value != "" {
		return a.resolvePythonCandidate(value, "--python")
	}
	if value := strings.TrimSpace(a.system.getenv("HARNEST_PYTHON")); value != "" {
		return a.resolvePythonCandidate(value, "HARNEST_PYTHON")
	}

	runtimeDirectory, _ := a.runtimeDirectory("")
	if runtimeDirectory != "" {
		// The managed runtime is a uv environment, so its interpreter lives
		// under Scripts\python.exe on Windows rather than bin/python.
		managed := runtimePythonPath(runtimeDirectory)
		if executable, err := a.system.lookPath(managed); err == nil {
			return pythonSelection{Executable: executable, Source: "managed runtime"}, nil
		}
	}
	if selection, ok := a.resolveHostPython(); ok {
		return selection, nil
	}
	return pythonSelection{}, fmt.Errorf(
		"Python runtime not found; install Harnest, set HARNEST_PYTHON, or pass --python",
	)
}

// resolveHostPython prefers real PATH or Windows-registered Pythons ahead of Microsoft Store aliases.
func (a *application) resolveHostPython() (pythonSelection, bool) {
	var deferredAlias string
	for _, name := range pathPythonCandidates(runtime.GOOS) {
		executable, err := a.system.lookPath(name)
		// Skip missing PATH commands and keep checking lower-priority names.
		if err != nil {
			continue
		}
		// Defer WindowsApps Store aliases until real PATH or Windows-native installs are checked.
		if isWindowsAppsAlias(executable) {
			if deferredAlias == "" {
				deferredAlias = executable
			}
			continue
		}
		return pythonSelection{Executable: executable, Source: "PATH"}, true
	}
	for _, executable := range a.extraDiscoveredPythons(context.Background()) {
		// Defer WindowsApps aliases discovered through platform scans behind direct installations.
		if isWindowsAppsAlias(executable) {
			if deferredAlias == "" {
				deferredAlias = executable
			}
			continue
		}
		return pythonSelection{Executable: executable, Source: "PATH"}, true
	}
	// Fall back to a WindowsApps alias only when no direct Python installation was found.
	if deferredAlias != "" {
		return pythonSelection{Executable: deferredAlias, Source: "PATH"}, true
	}
	return pythonSelection{}, false
}

// extraDiscoveredPythons returns injected or platform-native Python candidates while keeping lookPath mocks hermetic.
func (a *application) extraDiscoveredPythons(ctx context.Context) []string {
	// Honor an explicit discovery hook whenever tests or callers inject one.
	if a.system.discoverPythons != nil {
		return a.system.discoverPythons(ctx)
	}
	// Skip host OS discovery when lookPath was replaced by a test stub so mocked PATH tests stay isolated.
	if !usesDefaultLookPath(a.system.lookPath) {
		return nil
	}
	home, _ := a.system.userHomeDir()
	return discoverPlatformPythons(ctx, a.system.getenv, home, a.system.commandContext)
}

// usesDefaultLookPath reports whether lookPath is the real exec.LookPath function rather than a test stub.
func usesDefaultLookPath(lookPath func(string) (string, error)) bool {
	if lookPath == nil {
		return false
	}
	return reflect.ValueOf(lookPath).Pointer() == reflect.ValueOf(exec.LookPath).Pointer()
}

// pathPythonCandidates lists PATH names in preference order for one host OS.
func pathPythonCandidates(goos string) []string {
	if goos == "windows" {
		// Windows installers register python.exe; python3.exe is usually absent
		// or the Microsoft Store placeholder, so it is only a last resort.
		return []string{"python", "python3"}
	}
	// Prefer supported versioned commands (newest first) ahead of generic python3
	// so older OS interpreters (such as macOS /usr/bin/python3) do not shadow them.
	return []string{"python3.14", "python3.13", "python3.12", "python3.11", "python3"}
}

func (a *application) runtimeDirectory(requested string) (string, error) {
	if value := strings.TrimSpace(requested); value != "" {
		return value, nil
	}
	if value := strings.TrimSpace(a.system.getenv("HARNEST_RUNTIME_DIR")); value != "" {
		return value, nil
	}
	home, err := a.system.userHomeDir()
	if err != nil {
		return "", fmt.Errorf("resolve home directory for managed runtime: %w", err)
	}
	return filepath.Join(home, ".harnest", "runtime"), nil
}

func (a *application) resolvePythonCandidate(value, source string) (pythonSelection, error) {
	executable, err := a.system.lookPath(value)
	if err != nil {
		return pythonSelection{}, fmt.Errorf("%s Python executable %q is unavailable: %w", source, value, err)
	}
	return pythonSelection{Executable: executable, Source: source}, nil
}

// configuredEnvironment preserves explicit project settings and resolves scaffold model defaults.
func configuredEnvironment(bundle engine.Bundle) []string {
	overrides := make(map[string]string, len(bundle.Config.Spec.Environment)+1)
	for key, value := range bundle.Config.Spec.Environment {
		// Fresh scaffolds contain examples so offline compilation works before model setup.
		if isModelExample(key, value) && os.Getenv(key) != "" {
			continue
		}
		overrides[key] = value
	}
	overrides["PYTHONDONTWRITEBYTECODE"] = "1"
	return mergedEnvironment(overrides)
}

// isModelExample identifies only the two literal values generated by init.
func isModelExample(key, value string) bool {
	return (key == "OPENAI_MODEL" && value == agentscaffold.ExampleModel) ||
		(key == "OPENAI_BASE_URL" && value == agentscaffold.ExampleBaseURL)
}

type envEntry struct {
	key   string
	value string
}

// mergedEnvironment overlays overrides onto os.Environ() using the host OS's key-matching rules.
func mergedEnvironment(overrides map[string]string) []string {
	return mergedEnvironmentForOS(runtime.GOOS, os.Environ(), overrides)
}

// mergedEnvironmentForOS merges env entries case-insensitively on Windows and preserves hidden drive-CWD entries.
func mergedEnvironmentForOS(goos string, base []string, overrides map[string]string) []string {
	values := make(map[string]envEntry, len(base)+len(overrides))
	var driveEntries []string
	for _, item := range base {
		// Windows os.Environ() includes hidden drive-CWD entries like `=C:=C:\...` that must not collide under an empty key.
		if goos == "windows" && strings.HasPrefix(item, "=") {
			driveEntries = append(driveEntries, item)
			continue
		}
		key, value, found := strings.Cut(item, "=")
		// Ignore malformed environment items without a key/value separator.
		if !found || key == "" {
			continue
		}
		values[envMapKey(goos, key)] = envEntry{key: key, value: value}
	}
	for key, value := range overrides {
		values[envMapKey(goos, key)] = envEntry{key: key, value: value}
	}
	return formatMergedEnvironment(driveEntries, values)
}

// envMapKey normalizes environment variable names case-insensitively on Windows.
func envMapKey(goos, key string) string {
	// Windows environment variables are case-insensitive; normalizing prevents duplicate Path/PATH or UV_* keys.
	if goos == "windows" {
		return strings.ToUpper(key)
	}
	return key
}

// formatMergedEnvironment emits deterministic sorted environment entries with any Windows drive-CWD prefixes first.
func formatMergedEnvironment(driveEntries []string, values map[string]envEntry) []string {
	sort.Strings(driveEntries)
	keys := make([]string, 0, len(values))
	for key := range values {
		keys = append(keys, key)
	}
	sort.Strings(keys)
	environment := make([]string, 0, len(driveEntries)+len(keys))
	environment = append(environment, driveEntries...)
	for _, mapKey := range keys {
		entry := values[mapKey]
		environment = append(environment, entry.key+"="+entry.value)
	}
	return environment
}

func loadAgentBundle(value string) (engine.Bundle, error) {
	directory := value
	info, err := os.Stat(value)
	if err == nil && !info.IsDir() {
		directory = filepath.Dir(value)
	}
	bundle, err := engine.LoadBundle(directory)
	if err != nil {
		return engine.Bundle{}, fmt.Errorf("load agent bundle: %w", err)
	}
	return bundle, nil
}

// runPythonCLI preserves command failures and streams test output without buffering.
func runPythonCLI(
	ctx context.Context,
	app *application,
	python pythonSelection,
	arguments []string,
	environment []string,
	stdin io.Reader,
	stdout, stderr io.Writer,
) error {
	commandArguments := append([]string{"-m", "harnest.cli"}, arguments...)
	// Progress must reach the parent while an eval is waiting on model calls,
	// even when the spinner wraps stdout/stderr in subprocess pipes.
	if len(arguments) > 0 && arguments[0] == "test" {
		commandArguments = append([]string{"-u"}, commandArguments...)
	}
	command := app.system.commandContext(ctx, python.Executable, commandArguments...)
	// Propagate the branded CLI name so Python pack and compiler errors match the active executable.
	effectiveEnv := withCLINameEnv(environment, app.cliName())
	if effectiveEnv != nil {
		command.Env = effectiveEnv
	}
	if err := runCommand(command, stdin, stdout, stderr); err != nil {
		return fmt.Errorf("run Python Harnest CLI: %w", err)
	}
	return nil
}
