// harnest-agent is the dependency-free native launcher embedded in agent executables.
package main

import (
	"fmt"
	"io"
	"os"
	"os/exec"
	"path/filepath"
	"strings"

	"harnest.dev/harnest/internal/agentpack"
	features "harnest.dev/harnest/internal/nativefeatures"
)

// main preserves the agent's exit status without requiring the Harnest CLI at runtime.
func main() {
	code, err := dispatch(os.Args[1:])
	if err != nil {
		fmt.Fprintln(os.Stderr, "harnest-agent:", err)
	}
	os.Exit(code)
}

// dispatch shares process lifecycle handling between agents and packaged console tools.
func dispatch(args []string) (int, error) {
	filename, err := os.Executable()
	if err != nil {
		return 1, err
	}
	if !features.NativeOnly {
		tool, err := agentpack.ConsoleCommand(filename, args)
		if err != nil {
			return 1, err
		}
		if tool != nil {
			tool.Stdin, tool.Stdout, tool.Stderr = os.Stdin, os.Stdout, os.Stderr
			return waitAgent(tool)
		}
	}
	if helpRequested(args) {
		fmt.Println("Usage: agent [--runtime PATH] [--server-config FILE] [--watch-stdin] serve|run [OPTIONS]\n\n--runtime PATH        Attach the exact runtime pack used at compilation\n--server-config FILE Override packaged server settings for this process\n--watch-stdin         Terminate the agent process group when stdin closes (or set HARNEST_WATCH_STDIN=1)\n\nUse HARNEST_AGENT_RUNTIME for a default attachment and HARNEST_AGENT_CACHE\nto choose the shared runtime cache. Pass serve --help or run --help for command options.")
		return 0, nil
	}
	return launch(args)
}

type options struct {
	runtime, server string
	watchStdin      bool
	args            []string
}

// parseOptions owns only launcher flags before the runtime subcommand.
func parseOptions(args []string) (options, error) {
	result := options{
		runtime:    os.Getenv("HARNEST_AGENT_RUNTIME"),
		watchStdin: watchStdinEnv(os.Getenv("HARNEST_WATCH_STDIN")),
	}
	for len(args) > 0 {
		name, value, equal := strings.Cut(args[0], "=")
		// Handle the boolean watchdog flag without consuming the following argument.
		if name == "--watch-stdin" {
			enabled, err := parseBoolOption(name, value, equal)
			if err != nil {
				return result, err
			}
			result.watchStdin, args = enabled, args[1:]
			continue
		}
		// Stop once a non-launcher token is reached so runtime subcommand flags pass through intact.
		if name != "--runtime" && name != "--server-config" {
			break
		}
		resolved, rest, err := parsePathOption(name, value, equal, args[1:])
		if err != nil {
			return result, err
		}
		if name == "--runtime" {
			result.runtime = resolved
		} else {
			result.server = resolved
		}
		args = rest
	}
	result.args = args
	return result, nil
}

// parsePathOption extracts a required path value from --flag=value or --flag value.
func parsePathOption(name, value string, equal bool, rest []string) (string, []string, error) {
	if !equal {
		// Require an explicit path argument immediately after the flag name.
		if len(rest) == 0 {
			return "", nil, fmt.Errorf("%s requires a path", name)
		}
		value, rest = rest[0], rest[1:]
	}
	// Reject empty values such as --runtime= so missing overrides fail fast.
	if value == "" {
		return "", nil, fmt.Errorf("%s requires a path", name)
	}
	return value, rest, nil
}

// parseBoolOption parses an optional explicit boolean value for a boolean launcher flag.
func parseBoolOption(name, value string, equal bool) (bool, error) {
	// Bare --watch-stdin enables the watchdog.
	if !equal {
		return true, nil
	}
	switch strings.ToLower(strings.TrimSpace(value)) {
	case "1", "true":
		return true, nil
	case "0", "false":
		return false, nil
	default:
		return false, fmt.Errorf("%s requires a boolean value (true, false, 1, or 0)", name)
	}
}

// watchStdinEnv enables parent-stdin watching when HARNEST_WATCH_STDIN is set to 1 or true.
func watchStdinEnv(value string) bool {
	trimmed := strings.TrimSpace(value)
	return trimmed == "1" || strings.EqualFold(trimmed, "true")
}

// watchStdin drains stdin in a background goroutine and closes the channel on EOF or read error.
func watchStdin(stdin io.Reader) <-chan struct{} {
	// Leave the channel nil when stdin watching is disabled so select never fires.
	if stdin == nil {
		return nil
	}
	closed := make(chan struct{})
	go func() {
		_, _ = io.Copy(io.Discard, stdin)
		close(closed)
	}()
	return closed
}

// launch verifies the attachment before importing any agent or dependency code.
func launch(args []string) (int, error) {
	opts, err := parseOptions(args)
	if err != nil {
		return 1, err
	}
	filename, err := os.Executable()
	if err != nil {
		return 1, err
	}
	archive, metadata, err := agentpack.ReadExecutable(filename)
	if err != nil {
		return 1, err
	}
	defer archive.Close()
	if err = metadata.Runtime.CheckHost(); err != nil {
		return 1, err
	}
	// Dispatch pure Go-native or hybrid agent-ir executables without requiring a Python runtime pack.
	if metadata.NativeGo {
		return launchNative(archive, metadata, opts)
	}
	temporary, err := os.MkdirTemp("", "harnest-agent-*")
	if err != nil {
		return 1, err
	}
	defer os.RemoveAll(temporary)
	return launchAttachedPython(archive, metadata, opts, temporary)
}

// launchAttachedPython materializes the Python dependency pack, extracts agent code, and invokes the Python runtime.
func launchAttachedPython(archive *agentpack.Archive, metadata agentpack.Executable, opts options, temporary string) (int, error) {
	pack, err := extractAttachedRuntime(archive, metadata, opts.runtime, temporary)
	if err != nil {
		return 1, err
	}
	root, err := attachRuntime(pack, metadata.Runtime)
	if err != nil {
		return 1, err
	}
	artifact := filepath.Join(temporary, "agent")
	if err = agentpack.ExtractPrefix(archive, "agent", artifact); err != nil {
		return 1, err
	}
	if err = overrideServer(opts.server, artifact); err != nil {
		return 1, err
	}
	return runAgent(root, artifact, opts.args, metadata.Environment, opts.watchStdin)
}

// extractAttachedRuntime expands bundled objects only when no external attachment was selected.
func extractAttachedRuntime(archive *agentpack.Archive, metadata agentpack.Executable, selected, temporary string) (string, error) {
	pack := selected
	if pack == "" && metadata.Embedded {
		pack = filepath.Join(temporary, "runtime")
		if err := agentpack.ExtractPrefix(archive, "runtime", pack); err != nil {
			return "", err
		}
	}
	if pack == "" {
		return "", fmt.Errorf("attach runtime %s with --runtime PATH or HARNEST_AGENT_RUNTIME", metadata.Runtime.Digest)
	}
	return pack, nil
}

// attachRuntime compares complete identities, including platform and dependency inputs.
func attachRuntime(pack string, expected agentpack.Reference) (string, error) {
	actual, err := agentpack.ReadManifest(pack)
	if err != nil {
		return "", err
	}
	if actual.Digest != expected.Digest {
		return "", fmt.Errorf("attached runtime %s does not match required %s", actual.Digest, expected.Digest)
	}
	cache, err := agentpack.CacheDirectory(os.Getenv("HARNEST_AGENT_CACHE"), os.UserCacheDir)
	if err != nil {
		return "", err
	}
	return agentpack.Materialize(pack, cache, actual)
}

// overrideServer leaves the immutable executable untouched when deployment policy changes.
func overrideServer(source, artifact string) error {
	if source == "" {
		return nil
	}
	data, err := os.ReadFile(source)
	if err != nil {
		return err
	}
	return os.WriteFile(filepath.Join(artifact, "server.yaml"), data, 0600)
}

// runAgent connects terminal streams and leaves writable application state outside the cache.
func runAgent(root, artifact string, args []string, defaults map[string]string, watch bool) (int, error) {
	m, err := agentpack.ReadManifest(root)
	if err != nil {
		return 1, err
	}
	python, argv := agentpack.PythonCommand(root, m, "harnest.runtime", append([]string{"--artifact", artifact}, args...))
	command := exec.Command(python, argv...)
	command.Env = agentpack.Environment(root, m)
	for key, value := range defaults {
		if _, exists := os.LookupEnv(key); !exists && allowedDefault(key) {
			command.Env = append(command.Env, key+"="+value)
		}
	}
	command.Stdout, command.Stderr = os.Stdout, os.Stderr
	// When watching parent stdin for host death, keep the child off os.Stdin so reads never race.
	if watch {
		return waitAgentWithWatchdog(command, os.Stdin)
	}
	command.Stdin = os.Stdin
	return waitAgent(command)
}

// allowedDefault reserves interpreter isolation variables for the launcher.
func allowedDefault(key string) bool {
	upper := strings.ToUpper(key)
	return upper != "PATH" && upper != "VIRTUAL_ENV" && !strings.HasPrefix(upper, "PYTHON")
}

// helpRequested keeps attachment instructions available before a runtime is installed.
func helpRequested(args []string) bool {
	return len(args) == 1 && (args[0] == "--help" || args[0] == "-h")
}
