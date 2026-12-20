// harnest-agent is the dependency-free native launcher embedded in agent executables.
package main

import (
	"fmt"
	"io"
	"os"
	"path/filepath"
	"strings"

	"harnest.dev/harnest/internal/agentpack"
)

// main preserves the agent's exit status without requiring the Harnest CLI at runtime.
func main() {
	code, err := dispatch(os.Args[1:])
	if err != nil {
		fmt.Fprintln(os.Stderr, "harnest-agent:", err)
	}
	os.Exit(code)
}

// dispatch parses executable flags and launches the embedded native Harnest agent payload.
func dispatch(args []string) (int, error) {
	if helpRequested(args) {
		fmt.Println("Usage: agent [--server-config FILE] [--watch-stdin] serve|run [OPTIONS]\n\n--server-config FILE Override packaged server settings for this process\n--watch-stdin         Terminate the agent process group when stdin closes (or set HARNEST_WATCH_STDIN=1)\n\nPass serve --help or run --help for command options.")
		return 0, nil
	}
	return launch(args)
}

type options struct {
	server     string
	watchStdin bool
	args       []string
}

// parseOptions owns only launcher flags before the runtime subcommand.
func parseOptions(args []string) (options, error) {
	result := options{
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
		if name != "--server-config" {
			break
		}
		resolved, rest, err := parsePathOption(name, value, equal, args[1:])
		if err != nil {
			return result, err
		}
		result.server = resolved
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

// launch verifies the packaged executable archive and dispatches native Go execution.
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
	// Reject non-native legacy Python pack executables because this launcher runs Harnest loop agents only.
	if !metadata.NativeGo {
		return 1, fmt.Errorf("legacy Python pack executables are not supported by this Go-only Harnest launcher")
	}
	return launchNative(archive, metadata, opts)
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

// allowedDefault reserves interpreter isolation variables for the launcher.
func allowedDefault(key string) bool {
	upper := strings.ToUpper(key)
	return upper != "PATH" && upper != "VIRTUAL_ENV" && !strings.HasPrefix(upper, "PYTHON")
}

// helpRequested keeps attachment instructions available before a runtime is installed.
func helpRequested(args []string) bool {
	return len(args) == 1 && (args[0] == "--help" || args[0] == "-h")
}
