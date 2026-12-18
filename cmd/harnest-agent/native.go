// Implements in-process Go-native execution for agent-ir executables inside harnest-agent.
package main

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"os"
	"os/signal"
	"path/filepath"
	"strconv"
	"strings"
	"syscall"
	"time"

	"harnest.dev/harnest/internal/agentir"
	"harnest.dev/harnest/internal/agentpack"
	"harnest.dev/harnest/internal/goruntime"
	"harnest.dev/harnest/internal/goruntime/contract"
)

const maxNativeStdinBytes = 4 * 1024 * 1024

// launchNative extracts a Go-native IR payload and executes serve or run directly in-process.
func launchNative(archive *agentpack.Archive, metadata agentpack.Executable, opts options) (int, error) {
	temporary, err := os.MkdirTemp("", "harnest-native-*")
	if err != nil {
		return 1, err
	}
	defer os.RemoveAll(temporary)

	artifact := filepath.Join(temporary, "agent")
	// Extract the compiled agent assets and agent-ir.json into a private workspace directory.
	if err := agentpack.ExtractPrefix(archive, "agent", artifact); err != nil {
		return 1, err
	}
	// Place any bundled runtime (such as optional embedded CPython) directly under artifact/runtime for pyunit.
	if metadata.Embedded {
		if err := agentpack.ExtractPrefix(archive, "runtime", filepath.Join(artifact, "runtime")); err != nil {
			return 1, err
		}
	}
	applyNativeEnvironment(metadata.Environment)
	doc, err := agentir.LoadFile(filepath.Join(artifact, "agent-ir.json"))
	if err != nil {
		return 1, err
	}
	// Run full IR graph and tool cross-reference checks before serving traffic.
	if err := doc.ValidateDeep(); err != nil {
		return 1, err
	}
	ctx, cancel := nativeContext(opts.watchStdin)
	defer cancel()
	return dispatchNativeCommand(ctx, doc, artifact, opts.args)
}

// applyNativeEnvironment seeds default environment variables configured on the agent without overwriting deployment values.
func applyNativeEnvironment(defaults map[string]string) {
	for key, value := range defaults {
		if _, exists := os.LookupEnv(key); !exists && allowedDefault(key) {
			_ = os.Setenv(key, value)
		}
	}
}

// nativeContext wires OS signals and optional parent-stdin EOF watchdog into one cancellable context.
func nativeContext(watch bool) (context.Context, context.CancelFunc) {
	ctx, cancel := signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM)
	// Cancel execution promptly when a parent supervisor closes stdin under --watch-stdin.
	if !watch {
		return ctx, cancel
	}
	closed := watchStdin(os.Stdin)
	go func() {
		select {
		case <-closed:
			cancel()
		case <-ctx.Done():
		}
	}()
	return ctx, cancel
}

// dispatchNativeCommand selects serve or run from launcher subcommand arguments.
func dispatchNativeCommand(ctx context.Context, doc *agentir.Document, artifact string, args []string) (int, error) {
	sub := "serve"
	rest := args
	// Default to serve when invoked with no subcommand so containers start immediately.
	if len(args) > 0 && !strings.HasPrefix(args[0], "-") {
		sub = args[0]
		rest = args[1:]
	}
	switch sub {
	case "serve":
		return serveNative(ctx, doc, artifact, rest)
	case "run":
		return runNative(ctx, doc, artifact, rest)
	default:
		return 1, fmt.Errorf("unknown native command %q (expected serve or run)", sub)
	}
}

type nativeServeFlags struct {
	host           string
	port           int
	maxConcurrency int
	requestTimeout time.Duration
}

// parseNativeServeFlags parses serve flags while tolerating legacy launcher flags gracefully.
func parseNativeServeFlags(args []string) (nativeServeFlags, error) {
	cfg := nativeServeFlags{host: "127.0.0.1", port: 1907}
	for i := 0; i < len(args); i++ {
		arg := args[i]
		name, value, hasEq := strings.Cut(arg, "=")
		step, err := applyServeFlag(&cfg, name, value, hasEq, args[i:])
		if err != nil {
			return cfg, err
		}
		i += step
	}
	return cfg, nil
}

// applyServeFlag applies one CLI option and reports how many additional positional tokens were consumed.
func applyServeFlag(cfg *nativeServeFlags, name, value string, hasEq bool, slice []string) (int, error) {
	// Skip boolean dev flags that do not take values.
	if isBoolServeFlag(name) {
		return 0, nil
	}
	val, step, err := readFlagValue(name, value, hasEq, slice)
	if err != nil {
		return 0, err
	}
	return step, assignServeField(cfg, name, val)
}

// isBoolServeFlag identifies boolean flags shared with the Python server CLI.
func isBoolServeFlag(name string) bool {
	return name == "--allow-remote" || name == "--playground" || name == "--no-playground"
}

// readFlagValue extracts a flag's value from either --flag=val or --flag val syntax.
func readFlagValue(name, value string, hasEq bool, slice []string) (string, int, error) {
	if hasEq {
		return value, 0, nil
	}
	if len(slice) < 2 {
		return "", 0, fmt.Errorf("%s requires a value", name)
	}
	return slice[1], 1, nil
}

// assignServeField parses numeric or string serve settings into nativeServeFlags.
func assignServeField(cfg *nativeServeFlags, name, val string) error {
	switch name {
	case "--host":
		cfg.host = val
	case "--port":
		port, err := strconv.Atoi(val)
		if err != nil {
			return fmt.Errorf("invalid --port %q: %w", val, err)
		}
		cfg.port = port
	case "--max-concurrency":
		limit, err := strconv.Atoi(val)
		if err != nil {
			return fmt.Errorf("invalid --max-concurrency %q: %w", val, err)
		}
		cfg.maxConcurrency = limit
	case "--request-timeout":
		secs, err := strconv.ParseFloat(val, 64)
		if err != nil {
			return fmt.Errorf("invalid --request-timeout %q: %w", val, err)
		}
		cfg.requestTimeout = time.Duration(secs * float64(time.Second))
	case "--authoring-root", "--playground-assets":
		// Legacy Python dev flags are accepted cleanly as no-ops by native binaries.
		return nil
	default:
		return fmt.Errorf("unknown serve option %q", name)
	}
	return nil
}

// serveNative builds goruntime in-process and serves HTTP/SSE traffic until context cancellation.
func serveNative(ctx context.Context, doc *agentir.Document, artifact string, args []string) (int, error) {
	cfg, err := parseNativeServeFlags(args)
	if err != nil {
		return 1, err
	}
	rt, err := goruntime.BuildFull(ctx, doc, artifact, goruntime.BuildOptions{
		MaxConcurrency: cfg.maxConcurrency,
	})
	if err != nil {
		return 1, err
	}
	defer rt.Close()

	ln, err := net.Listen("tcp", net.JoinHostPort(cfg.host, strconv.Itoa(cfg.port)))
	if err != nil {
		return 1, err
	}
	defer ln.Close()
	fmt.Fprintf(os.Stderr, "Serving %s natively at http://%s\n", doc.Metadata.Name, ln.Addr().String())
	return serveHTTPWithContext(ctx, ln, rt.Handler, cfg.requestTimeout)
}

// serveHTTPWithContext runs net/http until ctx is canceled and shuts down connections gracefully.
func serveHTTPWithContext(ctx context.Context, ln net.Listener, handler http.Handler, writeTimeout time.Duration) (int, error) {
	srv := &http.Server{Handler: handler}
	// Apply write timeout only on non-zero configuration so SSE streams stay unconstrained by default.
	if writeTimeout > 0 {
		srv.ReadHeaderTimeout = writeTimeout
	}
	errCh := make(chan error, 1)
	go func() { errCh <- srv.Serve(ln) }()
	select {
	case <-ctx.Done():
		shutCtx, cancel := context.WithTimeout(context.Background(), 3*time.Second)
		defer cancel()
		_ = srv.Shutdown(shutCtx)
		return 0, nil
	case err := <-errCh:
		if errors.Is(err, http.ErrServerClosed) {
			return 0, nil
		}
		return 1, err
	}
}

type nativeRunFlags struct {
	session string
	output  string
	message string
}

// parseNativeRunFlags extracts run options and optional positional message.
func parseNativeRunFlags(args []string) (nativeRunFlags, error) {
	cfg := nativeRunFlags{output: "text"}
	for i := 0; i < len(args); i++ {
		arg := args[i]
		if !strings.HasPrefix(arg, "-") {
			cfg.message = arg
			continue
		}
		name, value, hasEq := strings.Cut(arg, "=")
		val, step, err := readFlagValue(name, value, hasEq, args[i:])
		if err != nil {
			return cfg, err
		}
		i += step
		if err := assignRunField(&cfg, name, val); err != nil {
			return cfg, err
		}
	}
	return cfg, nil
}

// assignRunField assigns one run flag after validating output formats.
func assignRunField(cfg *nativeRunFlags, name, val string) error {
	switch name {
	case "--session":
		cfg.session = val
	case "--output":
		if val != "text" && val != "json" && val != "ndjson" {
			return fmt.Errorf("--output must be text, json, or ndjson")
		}
		cfg.output = val
	default:
		return fmt.Errorf("unknown run option %q", name)
	}
	return nil
}

// runNative invokes the compiled IR entrypoint once and writes text, JSON, or NDJSON to stdout.
func runNative(ctx context.Context, doc *agentir.Document, artifact string, args []string) (int, error) {
	cfg, err := parseNativeRunFlags(args)
	if err != nil {
		return 1, err
	}
	msg, err := resolveNativeRunInput(cfg.message, os.Stdin)
	if err != nil {
		return 1, err
	}
	rt, err := goruntime.BuildFull(ctx, doc, artifact, goruntime.BuildOptions{})
	if err != nil {
		return 1, err
	}
	defer rt.Close()

	runID := fmt.Sprintf("run_%d", time.Now().UnixNano())
	emit := buildRunEmitter(cfg.output, os.Stdout)
	res, err := rt.Entrypoint.Run(ctx, contract.RunRequest{
		RunID:     runID,
		SessionID: cfg.session,
		Input:     msg,
	}, emit)
	if err != nil {
		return 1, err
	}
	return writeNativeRunResult(cfg.output, res, os.Stdout)
}

// resolveNativeRunInput reads prompt input from positional args or bounded stdin.
func resolveNativeRunInput(explicit string, stdin io.Reader) (string, error) {
	if strings.TrimSpace(explicit) != "" {
		return explicit, nil
	}
	data, err := io.ReadAll(io.LimitReader(stdin, maxNativeStdinBytes+1))
	if err != nil {
		return "", err
	}
	if len(data) > maxNativeStdinBytes {
		return "", fmt.Errorf("input exceeds 4 MiB limit")
	}
	trimmed := strings.TrimRight(string(data), "\r\n")
	if strings.TrimSpace(trimmed) == "" {
		return "", fmt.Errorf("message is required as an argument or on stdin")
	}
	return trimmed, nil
}

// buildRunEmitter streams NDJSON events incrementally when requested by --output ndjson.
func buildRunEmitter(format string, out io.Writer) contract.EmitFunc {
	if format != "ndjson" {
		return nil
	}
	return func(ev contract.StreamEvent) {
		raw, err := json.Marshal(ev)
		if err == nil {
			_, _ = fmt.Fprintf(out, "%s\n", raw)
		}
	}
}

// writeNativeRunResult emits formatted output and translates non-done statuses to exit codes.
func writeNativeRunResult(format string, res contract.RunResult, out io.Writer) (int, error) {
	switch format {
	case "json", "ndjson":
		raw, err := json.Marshal(res)
		if err != nil {
			return 1, err
		}
		_, _ = fmt.Fprintf(out, "%s\n", raw)
	default:
		if res.Text != "" {
			_, _ = fmt.Fprintln(out, res.Text)
		}
	}
	if res.Status == contract.StatusFailed {
		return 1, fmt.Errorf("%s", res.ErrorMessage)
	}
	return 0, nil
}
