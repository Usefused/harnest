// Implements in-process Go-native execution for agent-ir executables inside harnest-agent.
package main

import (
	"context"
	"crypto/tls"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"log/slog"
	"net"
	"net/http"
	"os"
	"os/signal"
	"path/filepath"
	"strconv"
	"strings"
	"syscall"
	"time"

	"gopkg.in/yaml.v3"
	"harnest.dev/harnest/cmd/harnest-agent/goappbridge"
	"harnest.dev/harnest/internal/agentir"
	"harnest.dev/harnest/internal/agentpack"
	"harnest.dev/harnest/internal/goruntime"
	"harnest.dev/harnest/internal/goruntime/contract"
	"harnest.dev/harnest/internal/goruntime/httpserver"
)

const (
	maxNativeStdinBytes     = 4 * 1024 * 1024
	nativeReadHeaderTimeout = 10 * time.Second
	nativeServeUsage        = "Usage: agent serve [--host HOST] [--port PORT] [--allow-remote] [--max-concurrency N] [--request-timeout SECONDS]"
	nativeRunUsage          = "Usage: agent run [--session ID] [--output text|json|ndjson] [MESSAGE]"
)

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
	return dispatchNativeCommand(doc, artifact, opts)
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
	// The first signal ends the work in progress. From then on, a second one stops the process at once.
	context.AfterFunc(ctx, cancel)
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
func dispatchNativeCommand(doc *agentir.Document, artifact string, opts options) (int, error) {
	sub := "serve"
	rest := opts.args
	// Default to serve when invoked with no subcommand so containers start immediately.
	if len(opts.args) > 0 && !strings.HasPrefix(opts.args[0], "-") {
		sub = opts.args[0]
		rest = opts.args[1:]
	}
	switch sub {
	case "serve":
		// Activate stdin EOF watchdog only for serve so run can read its message from stdin.
		ctx, cancel := nativeContext(opts.watchStdin)
		defer cancel()
		return serveNative(ctx, doc, artifact, opts.server, rest)
	case "run":
		ctx, cancel := nativeContext(false)
		defer cancel()
		return runNative(ctx, doc, artifact, rest)
	default:
		return 1, fmt.Errorf("unknown native command %q (expected serve or run)", sub)
	}
}

type nativeServeFlags struct {
	help                   bool
	host                   string
	port                   int
	allowRemote            bool
	maxConcurrency         int
	requestTimeout         time.Duration
	maxRequestBytes        int64
	playgroundAssets       string
	protectedStatePrefixes []string
	tlsSpec                *agentir.TLSRuntimeSpec
	overrides              nativeServeOverrides
}

type nativeServeOverrides struct {
	host, port, allowRemote, maxConcurrency, requestTimeout bool
}

// parseNativeServeFlags parses serve flags, supporting -h/--help and -- end-of-flags.
func parseNativeServeFlags(args []string) (nativeServeFlags, error) {
	cfg := nativeServeFlags{host: "127.0.0.1", port: 1907}
	for i := 0; i < len(args); i++ {
		arg := args[i]
		// Stop flag parsing after "--".
		if arg == "--" {
			if i+1 < len(args) {
				return cfg, fmt.Errorf("unexpected positional argument %q", args[i+1])
			}
			break
		}
		// Print serve usage cleanly when help is requested.
		if arg == "-h" || arg == "--help" {
			cfg.help = true
			return cfg, nil
		}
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
	// Handle boolean flags without consuming the following argument.
	if isBoolServeFlag(name) {
		return 0, assignBoolServeFlag(cfg, name, value, hasEq)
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

// assignBoolServeFlag applies boolean serve options such as --allow-remote.
func assignBoolServeFlag(cfg *nativeServeFlags, name, value string, hasEq bool) error {
	if name == "--allow-remote" {
		enabled, err := parseBoolOption(name, value, hasEq)
		if err != nil {
			return err
		}
		cfg.allowRemote = enabled
		cfg.overrides.allowRemote = true
	}
	return nil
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
		cfg.overrides.host = true
	case "--port":
		return assignPortField(cfg, val)
	case "--max-concurrency":
		return assignConcurrencyField(cfg, val)
	case "--request-timeout":
		return assignTimeoutField(cfg, val)
	case "--playground-assets":
		cfg.playgroundAssets = val
		return nil
	case "--authoring-root":
		// Legacy Python dev flag is accepted cleanly as a no-op by native binaries.
		return nil
	default:
		return fmt.Errorf("unknown serve option %q", name)
	}
	return nil
}

// assignPortField validates and records an explicit --port flag.
func assignPortField(cfg *nativeServeFlags, val string) error {
	port, err := strconv.Atoi(val)
	if err != nil || port < 1 || port > 65535 {
		return fmt.Errorf("invalid --port %q (expected 1-65535)", val)
	}
	cfg.port = port
	cfg.overrides.port = true
	return nil
}

// assignConcurrencyField validates and records an explicit --max-concurrency flag.
func assignConcurrencyField(cfg *nativeServeFlags, val string) error {
	limit, err := strconv.Atoi(val)
	if err != nil || limit < 1 {
		return fmt.Errorf("invalid --max-concurrency %q (expected >= 1)", val)
	}
	cfg.maxConcurrency = limit
	cfg.overrides.maxConcurrency = true
	return nil
}

// assignTimeoutField validates and records an explicit --request-timeout flag.
func assignTimeoutField(cfg *nativeServeFlags, val string) error {
	secs, err := strconv.ParseFloat(val, 64)
	if err != nil || secs <= 0 {
		return fmt.Errorf("invalid --request-timeout %q (expected > 0)", val)
	}
	cfg.requestTimeout = time.Duration(secs * float64(time.Second))
	cfg.overrides.requestTimeout = true
	return nil
}

type nativeServerFile struct {
	Server                      *nativeServerSettings   `yaml:"server" json:"server"`
	Spec                        *nativeServerSettings   `yaml:"spec" json:"spec"`
	HTTP                        *nativeHTTPSettings     `yaml:"http" json:"http"`
	Limits                      *nativeServerLimits     `yaml:"limits" json:"limits"`
	TLS                         *agentir.TLSRuntimeSpec `yaml:"tls" json:"tls"`
	ProtectedStatePrefixes      []string                `yaml:"protectedStatePrefixes,omitempty" json:"protectedStatePrefixes,omitempty"`
	ProtectedStatePrefixesSnake []string                `yaml:"protected_state_prefixes,omitempty" json:"protected_state_prefixes,omitempty"`
}

type nativeServerSettings struct {
	Host                        string                  `yaml:"host" json:"host"`
	Port                        int                     `yaml:"port" json:"port"`
	AllowRemote                 *bool                   `yaml:"allowRemote" json:"allowRemote"`
	RequestTimeoutSeconds       float64                 `yaml:"requestTimeoutSeconds" json:"requestTimeoutSeconds"`
	MaxConcurrentRequests       int                     `yaml:"maxConcurrentRequests" json:"maxConcurrentRequests"`
	AgentPrincipal              string                  `yaml:"agentPrincipal" json:"agentPrincipal"`
	HTTP                        *nativeHTTPSettings     `yaml:"http" json:"http"`
	Limits                      *nativeServerLimits     `yaml:"limits" json:"limits"`
	TLS                         *agentir.TLSRuntimeSpec `yaml:"tls" json:"tls"`
	ProtectedStatePrefixes      []string                `yaml:"protectedStatePrefixes,omitempty" json:"protectedStatePrefixes,omitempty"`
	ProtectedStatePrefixesSnake []string                `yaml:"protected_state_prefixes,omitempty" json:"protected_state_prefixes,omitempty"`
}

type nativeHTTPSettings struct {
	Host                  string  `yaml:"host" json:"host"`
	Port                  int     `yaml:"port" json:"port"`
	AllowRemote           *bool   `yaml:"allowRemote" json:"allowRemote"`
	RequestTimeoutSeconds float64 `yaml:"requestTimeoutSeconds" json:"requestTimeoutSeconds"`
	MaxConcurrentRequests int     `yaml:"maxConcurrentRequests" json:"maxConcurrentRequests"`
}

type nativeServerLimits struct {
	MaxRequestBytes int64 `yaml:"maxRequestBytes" json:"maxRequestBytes"`
}

// isPOSIXIdentStart reports whether ch is an ASCII letter or underscore permitted to start an env var name.
func isPOSIXIdentStart(ch byte) bool {
	return (ch >= 'A' && ch <= 'Z') || (ch >= 'a' && ch <= 'z') || ch == '_'
}

// isPOSIXEnvIdent validates that name conforms to standard POSIX environment variable syntax.
func isPOSIXEnvIdent(name string) bool {
	// Require a non-empty identifier beginning with a letter or underscore.
	if len(name) == 0 || !isPOSIXIdentStart(name[0]) {
		return false
	}
	for i := 1; i < len(name); i++ {
		ch := name[i]
		// Allow ASCII letters, digits, and underscores in subsequent positions.
		if !isPOSIXIdentStart(ch) && (ch < '0' || ch > '9') {
			return false
		}
	}
	return true
}

// pureEnvRefName extracts VAR when s is strictly a single ${VAR} environment reference.
func pureEnvRefName(s string) (string, bool) {
	// Require exact ${...} delimiters so partial paths like "/certs/${ENV}/tls.crt" stay strings.
	if len(s) < 4 || !strings.HasPrefix(s, "${") || !strings.HasSuffix(s, "}") {
		return "", false
	}
	name := s[2 : len(s)-1]
	// Enforce standard POSIX identifier rules matching schemas/server.schema.json environmentReference.
	if !isPOSIXEnvIdent(name) {
		return "", false
	}
	return name, true
}

// expandServerYAMLNode resolves ${VAR} placeholders inside a parsed YAML tree so quoted "${PORT}" decodes into typed fields.
func expandServerYAMLNode(node *yaml.Node) {
	if node == nil {
		return
	}
	// Expand scalar leaves while re-typing standalone ${VAR} references for int/bool/float targets.
	if node.Kind == yaml.ScalarNode {
		if envName, isPure := pureEnvRefName(node.Value); isPure {
			if val, ok := os.LookupEnv(envName); ok {
				node.Value = val
				node.Style = 0
				node.Tag = ""
			} else {
				node.Value = ""
				node.Style = 0
				node.Tag = "!!null"
			}
			return
		}
		if strings.Contains(node.Value, "$") {
			node.Value = os.Expand(node.Value, func(key string) string {
				if val, ok := os.LookupEnv(key); ok {
					return val
				}
				return ""
			})
		}
		return
	}
	for _, child := range node.Content {
		expandServerYAMLNode(child)
	}
}

// parseNativeServerConfigYAML parses server.yaml and expands both unquoted and quoted ${VAR} references cleanly.
func parseNativeServerConfigYAML(data []byte, out *nativeServerFile) error {
	var doc yaml.Node
	if err := yaml.Unmarshal(data, &doc); err != nil {
		return err
	}
	// Skip decoding when the config file is empty or comment-only.
	if doc.Kind == 0 || len(doc.Content) == 0 {
		return nil
	}
	expandServerYAMLNode(&doc)
	return doc.Decode(out)
}

// mergeNativeServerConfig layers --server-config defaults underneath explicit CLI serve flags.
func mergeNativeServerConfig(cfg *nativeServeFlags, serverConfigPath string) error {
	// Skip file loading when the operator did not supply --server-config.
	if strings.TrimSpace(serverConfigPath) == "" {
		return nil
	}
	data, err := os.ReadFile(serverConfigPath)
	if err != nil {
		return fmt.Errorf("read --server-config %s: %w", serverConfigPath, err)
	}
	var parsed nativeServerFile
	if err := parseNativeServerConfigYAML(data, &parsed); err != nil {
		return fmt.Errorf("parse --server-config %s: %w", serverConfigPath, err)
	}
	httpCfg, limitsCfg, tlsCfg := selectServerSections(parsed)
	applyNativeHTTPDefaults(cfg, httpCfg)
	if limitsCfg != nil && limitsCfg.MaxRequestBytes > 0 {
		cfg.maxRequestBytes = limitsCfg.MaxRequestBytes
	}
	if tlsCfg != nil {
		cfg.tlsSpec = tlsCfg
	}
	if prefixes := selectProtectedStatePrefixes(parsed); len(prefixes) > 0 {
		cfg.protectedStatePrefixes = prefixes
	}
	return nil
}

// selectProtectedStatePrefixes reads camelCase or snake_case prefixes from nested server, spec, or top-level YAML.
func selectProtectedStatePrefixes(parsed nativeServerFile) []string {
	for _, block := range []*nativeServerSettings{parsed.Server, parsed.Spec} {
		if block == nil {
			continue
		}
		if len(block.ProtectedStatePrefixes) > 0 {
			return append([]string(nil), block.ProtectedStatePrefixes...)
		}
		if len(block.ProtectedStatePrefixesSnake) > 0 {
			return append([]string(nil), block.ProtectedStatePrefixesSnake...)
		}
	}
	if len(parsed.ProtectedStatePrefixes) > 0 {
		return append([]string(nil), parsed.ProtectedStatePrefixes...)
	}
	if len(parsed.ProtectedStatePrefixesSnake) > 0 {
		return append([]string(nil), parsed.ProtectedStatePrefixesSnake...)
	}
	return nil
}

// selectServerSections supports nested server:, spec:, and top-level http:/limits:/tls: files.
func selectServerSections(parsed nativeServerFile) (*nativeHTTPSettings, *nativeServerLimits, *agentir.TLSRuntimeSpec) {
	if parsed.Server != nil {
		return mergeTopLevelHTTP(parsed.Server), parsed.Server.Limits, parsed.Server.TLS
	}
	if parsed.Spec != nil {
		return mergeTopLevelHTTP(parsed.Spec), parsed.Spec.Limits, parsed.Spec.TLS
	}
	return parsed.HTTP, parsed.Limits, parsed.TLS
}

// mergeTopLevelHTTP folds direct server.* bind and limit fields with nested server.http settings.
func mergeTopLevelHTTP(srv *nativeServerSettings) *nativeHTTPSettings {
	merged := &nativeHTTPSettings{
		Host:                  srv.Host,
		Port:                  srv.Port,
		AllowRemote:           srv.AllowRemote,
		RequestTimeoutSeconds: srv.RequestTimeoutSeconds,
		MaxConcurrentRequests: srv.MaxConcurrentRequests,
	}
	if srv.HTTP == nil {
		return merged
	}
	overlayNativeHTTP(merged, srv.HTTP)
	return merged
}

// overlayNativeHTTP overwrites non-zero fields from nested http: onto merged server defaults.
func overlayNativeHTTP(dst, src *nativeHTTPSettings) {
	if strings.TrimSpace(src.Host) != "" {
		dst.Host = src.Host
	}
	if src.Port > 0 {
		dst.Port = src.Port
	}
	if src.AllowRemote != nil {
		dst.AllowRemote = src.AllowRemote
	}
	if src.RequestTimeoutSeconds > 0 {
		dst.RequestTimeoutSeconds = src.RequestTimeoutSeconds
	}
	if src.MaxConcurrentRequests > 0 {
		dst.MaxConcurrentRequests = src.MaxConcurrentRequests
	}
}

// applyNativeHTTPDefaults copies server config values into cfg only when the CLI did not override them.
func applyNativeHTTPDefaults(cfg *nativeServeFlags, httpCfg *nativeHTTPSettings) {
	if httpCfg == nil {
		return
	}
	applyNativeBindDefaults(cfg, httpCfg)
	applyNativeLimitDefaults(cfg, httpCfg)
}

// applyNativeBindDefaults applies host, port, and allowRemote from --server-config unless overridden by CLI.
func applyNativeBindDefaults(cfg *nativeServeFlags, httpCfg *nativeHTTPSettings) {
	// Honor --server-config host override over packaged IR defaults when no explicit --host CLI flag was passed.
	if !cfg.overrides.host && strings.TrimSpace(httpCfg.Host) != "" {
		cfg.host = strings.TrimSpace(httpCfg.Host)
		cfg.overrides.host = true
	}
	// Honor --server-config port override over packaged IR defaults when no explicit --port CLI flag was passed.
	if !cfg.overrides.port && httpCfg.Port > 0 {
		cfg.port = httpCfg.Port
		cfg.overrides.port = true
	}
	// Honor --server-config allowRemote override over packaged IR defaults when no explicit --allow-remote CLI flag was passed.
	if !cfg.overrides.allowRemote && httpCfg.AllowRemote != nil {
		cfg.allowRemote = *httpCfg.AllowRemote
		cfg.overrides.allowRemote = true
	}
}

// applyNativeLimitDefaults applies concurrency and timeout from --server-config unless overridden by CLI.
func applyNativeLimitDefaults(cfg *nativeServeFlags, httpCfg *nativeHTTPSettings) {
	if !cfg.overrides.maxConcurrency && httpCfg.MaxConcurrentRequests > 0 {
		cfg.maxConcurrency = httpCfg.MaxConcurrentRequests
	}
	if !cfg.overrides.requestTimeout && httpCfg.RequestTimeoutSeconds > 0 {
		cfg.requestTimeout = time.Duration(httpCfg.RequestTimeoutSeconds * float64(time.Second))
	}
}

// isNativeLoopbackHost reports whether host binds strictly to a loopback interface.
func isNativeLoopbackHost(host string) bool {
	trimmed := strings.TrimSpace(host)
	if strings.EqualFold(trimmed, "localhost") {
		return true
	}
	ip := net.ParseIP(trimmed)
	return ip != nil && ip.IsLoopback()
}

// serveNative builds goruntime in-process and serves HTTP/SSE traffic until context cancellation.
func serveNative(ctx context.Context, doc *agentir.Document, artifact, serverConfig string, args []string) (int, error) {
	cfg, done, err := prepareNativeServeConfig(doc, serverConfig, args)
	if err != nil {
		return 1, err
	}
	if done {
		return 0, nil
	}
	tlsCfg, playgroundFS, err := loadNativeServeResources(cfg)
	if err != nil {
		return 1, err
	}
	rt, err := goappbridge.BuildRuntime(ctx, doc, artifact, goruntime.BuildOptions{
		// Background failures never reach a response, so the server's own log is the only place for them.
		Logger:         slog.New(slog.NewTextHandler(os.Stderr, &slog.HandlerOptions{Level: slog.LevelWarn})),
		MaxConcurrency: cfg.maxConcurrency,
		MaxBodyBytes:   cfg.maxRequestBytes,
		RequestTimeout: cfg.requestTimeout,
		AllowRemote:    cfg.allowRemote,
		PlaygroundFS:   playgroundFS,
		CustomRoutes:   buildLauncherPlaygroundRoutes(doc, artifact),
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
	fmt.Fprintf(os.Stderr, "Serving %s natively at %s://%s\n", doc.Metadata.Name, serverScheme(tlsCfg), ln.Addr().String())
	rt.WriteFeatureStatus(os.Stderr)
	handler := wrapNativeHTTPMiddleware(rt.Handler, cfg.requestTimeout, cfg.maxRequestBytes)
	return serveHTTPWithContext(ctx, ln, handler, tlsCfg)
}

// prepareNativeServeConfig parses CLI flags, merges server config and IR defaults, and enforces bind safety.
func prepareNativeServeConfig(doc *agentir.Document, serverConfig string, args []string) (nativeServeFlags, bool, error) {
	cfg, err := parseNativeServeFlags(args)
	if err != nil {
		return cfg, false, err
	}
	if cfg.help {
		fmt.Println(nativeServeUsage)
		return cfg, true, nil
	}
	applyIRServerDefaults(&cfg, doc.Runtime.Server)
	// Layer --server-config overrides above packaged IR server defaults while keeping explicit CLI flags highest priority.
	if err := mergeNativeServerConfig(&cfg, serverConfig); err != nil {
		return cfg, false, err
	}
	// Propagate server.yaml protectedStatePrefixes back into IR so runtime enforcement sees them.
	if len(cfg.protectedStatePrefixes) > 0 {
		doc.Runtime.Server.ProtectedStatePrefixes = append([]string(nil), cfg.protectedStatePrefixes...)
	}
	// Refuse non-loopback binds unless explicitly opted in via --allow-remote, server config, or IR.
	if !cfg.allowRemote && !isNativeLoopbackHost(cfg.host) {
		return cfg, false, fmt.Errorf("non-loopback bind host %q requires --allow-remote (server has no built-in auth)", cfg.host)
	}
	return cfg, false, nil
}

// loadNativeServeResources resolves optional TLS config and Playground assets filesystem.
func loadNativeServeResources(cfg nativeServeFlags) (*tls.Config, fs.FS, error) {
	tlsCfg, err := httpserver.BuildTLSConfig(cfg.tlsSpec)
	if err != nil {
		return nil, nil, err
	}
	playgroundFS, err := loadPlaygroundFS(cfg.playgroundAssets)
	if err != nil {
		return nil, nil, err
	}
	return tlsCfg, playgroundFS, nil
}

// serverScheme returns https when TLS is configured and http otherwise.
func serverScheme(tlsCfg *tls.Config) string {
	if tlsCfg != nil {
		return "https"
	}
	return "http"
}

// applyIRServerDefaults fills unset launcher flags from compiled runtime.server IR policy.
func applyIRServerDefaults(cfg *nativeServeFlags, srv agentir.ServerRuntimeSpec) {
	applyIRBindDefaults(cfg, srv)
	applyIRLimitDefaults(cfg, srv)
	if cfg.tlsSpec == nil && srv.TLS != nil {
		cfg.tlsSpec = srv.TLS
	}
	if len(cfg.protectedStatePrefixes) == 0 && len(srv.ProtectedStatePrefixes) > 0 {
		cfg.protectedStatePrefixes = append([]string(nil), srv.ProtectedStatePrefixes...)
	}
}

// applyIRBindDefaults copies host, port, and allowRemote from IR when CLI flags did not override them.
func applyIRBindDefaults(cfg *nativeServeFlags, srv agentir.ServerRuntimeSpec) {
	if !cfg.overrides.host && hasNonEmptyPtrString(srv.Host) {
		cfg.host = strings.TrimSpace(*srv.Host)
	}
	if !cfg.overrides.port && isValidPortPtr(srv.Port) {
		cfg.port = *srv.Port
	}
	if !cfg.overrides.allowRemote && srv.AllowRemote {
		cfg.allowRemote = true
	}
}

// applyIRLimitDefaults copies concurrency, body size limit, and request timeout from IR when unset.
func applyIRLimitDefaults(cfg *nativeServeFlags, srv agentir.ServerRuntimeSpec) {
	// Fill default concurrency cap from IR when neither CLI nor server.yaml set one.
	if !cfg.overrides.maxConcurrency && cfg.maxConcurrency <= 0 && hasPositivePtrInt(srv.MaxConcurrentRequests) {
		cfg.maxConcurrency = *srv.MaxConcurrentRequests
	}
	// Fill max request body bytes from IR when server.yaml left it unset.
	if cfg.maxRequestBytes <= 0 && hasPositivePtrInt64(srv.MaxRequestBytes) {
		cfg.maxRequestBytes = *srv.MaxRequestBytes
	}
	// Fill request timeout from IR when neither CLI nor server.yaml set one.
	if shouldApplyIRTimeout(cfg, srv) {
		cfg.requestTimeout = time.Duration(*srv.RequestTimeoutSeconds * float64(time.Second))
	}
}

// hasNonEmptyPtrString reports whether ptr is non-nil and contains non-whitespace text.
func hasNonEmptyPtrString(ptr *string) bool {
	return ptr != nil && strings.TrimSpace(*ptr) != ""
}

// isValidPortPtr reports whether ptr is non-nil and points to a valid TCP port (1-65535).
func isValidPortPtr(ptr *int) bool {
	return ptr != nil && *ptr >= 1 && *ptr <= 65535
}

// hasPositivePtrInt reports whether ptr is non-nil and points to a strictly positive integer.
func hasPositivePtrInt(ptr *int) bool {
	return ptr != nil && *ptr > 0
}

// hasPositivePtrInt64 reports whether ptr is non-nil and points to a positive value.
func hasPositivePtrInt64(ptr *int64) bool {
	return ptr != nil && *ptr > 0
}

// shouldApplyIRTimeout reports whether IR requestTimeoutSeconds should fill the unset launcher timeout.
func shouldApplyIRTimeout(cfg *nativeServeFlags, srv agentir.ServerRuntimeSpec) bool {
	return !cfg.overrides.requestTimeout && cfg.requestTimeout <= 0 && srv.RequestTimeoutSeconds != nil && *srv.RequestTimeoutSeconds > 0
}

// A headless launcher has no Studio or connector dependencies.
var buildLauncherPlaygroundRoutes = func(*agentir.Document, string) []httpserver.CustomRoute { return nil }

// loadPlaygroundFS wraps an explicit --playground-assets directory with os.DirFS for the HTTP server.
func loadPlaygroundFS(dir string) (fs.FS, error) {
	trimmed := strings.TrimSpace(dir)
	if trimmed == "" {
		return nil, nil
	}
	info, err := os.Stat(trimmed)
	if err != nil || !info.IsDir() {
		return nil, fmt.Errorf("invalid --playground-assets directory %q", trimmed)
	}
	return os.DirFS(trimmed), nil
}

// wrapNativeHTTPMiddleware enforces body size limits and non-streaming request deadlines without throttling SSE.
func wrapNativeHTTPMiddleware(next http.Handler, requestTimeout time.Duration, maxRequestBytes int64) http.Handler {
	if requestTimeout <= 0 && maxRequestBytes <= 0 {
		return next
	}
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		// Reject known-length oversized bodies immediately with 413 Payload Too Large.
		if maxRequestBytes > 0 && r.ContentLength > maxRequestBytes {
			writeNativePayloadTooLarge(w)
			return
		}
		// Enforce configured request body ceiling for chunked or unknown-length payloads.
		if maxRequestBytes > 0 && r.Body != nil {
			r.Body = http.MaxBytesReader(w, r.Body, maxRequestBytes)
		}
		// Apply deadline only on non-streaming requests so SSE and WebSocket sessions stay alive.
		if requestTimeout > 0 && !isStreamingHTTPRequest(r) {
			rctx, cancel := context.WithTimeout(r.Context(), requestTimeout)
			defer cancel()
			r = r.WithContext(rctx)
		}
		next.ServeHTTP(w, r)
	})
}

// writeNativePayloadTooLarge writes a canonical HTTP 413 JSON error envelope matching the wire contract.
func writeNativePayloadTooLarge(w http.ResponseWriter) {
	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(http.StatusRequestEntityTooLarge)
	_, _ = io.WriteString(w, `{"detail":"Request body too large"}`)
}

// isStreamingHTTPRequest identifies SSE, WebSocket, and live streaming endpoints exempt from request deadlines.
func isStreamingHTTPRequest(r *http.Request) bool {
	accept := strings.ToLower(r.Header.Get("Accept"))
	upgrade := strings.ToLower(r.Header.Get("Upgrade"))
	if strings.Contains(accept, "text/event-stream") || strings.Contains(upgrade, "websocket") {
		return true
	}
	if strings.EqualFold(r.URL.Query().Get("stream"), "true") {
		return true
	}
	return strings.HasPrefix(r.URL.Path, "/live") || strings.HasPrefix(r.URL.Path, "/agui")
}

// serveHTTPWithContext runs net/http with optional TLS and a fixed ReadHeaderTimeout until ctx is canceled.
func serveHTTPWithContext(ctx context.Context, ln net.Listener, handler http.Handler, tlsCfg *tls.Config) (int, error) {
	srv := &http.Server{
		Handler:           handler,
		ReadHeaderTimeout: nativeReadHeaderTimeout,
		TLSConfig:         tlsCfg,
	}
	errCh := make(chan error, 1)
	go func() {
		// Use ServeTLS when TLS configuration is provided so certificates are negotiated on the listener.
		if tlsCfg != nil {
			errCh <- srv.ServeTLS(ln, "", "")
			return
		}
		errCh <- srv.Serve(ln)
	}()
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
	help    bool
	session string
	output  string
	message string
}

// parseNativeRunFlags extracts run options and at most one positional message, supporting -h/--help and --.
func parseNativeRunFlags(args []string) (nativeRunFlags, error) {
	cfg := nativeRunFlags{output: "text"}
	endOfFlags := false
	for i := 0; i < len(args); i++ {
		arg := args[i]
		if !endOfFlags && arg == "--" {
			endOfFlags = true
			continue
		}
		if !endOfFlags && (arg == "-h" || arg == "--help") {
			cfg.help = true
			return cfg, nil
		}
		step, err := applyRunToken(&cfg, arg, args[i:], endOfFlags)
		if err != nil {
			return cfg, err
		}
		i += step
	}
	return cfg, nil
}

// applyRunToken parses one positional MESSAGE argument or one run option flag.
func applyRunToken(cfg *nativeRunFlags, arg string, slice []string, endOfFlags bool) (int, error) {
	if endOfFlags || !strings.HasPrefix(arg, "-") {
		// Reject extra positional arguments instead of silently overwriting MESSAGE.
		if cfg.message != "" {
			return 0, fmt.Errorf("unexpected extra argument %q (expected at most one MESSAGE)", arg)
		}
		cfg.message = arg
		return 0, nil
	}
	name, value, hasEq := strings.Cut(arg, "=")
	val, step, err := readFlagValue(name, value, hasEq, slice)
	if err != nil {
		return 0, err
	}
	return step, assignRunField(cfg, name, val)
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
	if cfg.help {
		fmt.Println(nativeRunUsage)
		return 0, nil
	}
	msg, err := resolveNativeRunInput(cfg.message, os.Stdin)
	if err != nil {
		return 1, err
	}
	rt, err := goappbridge.BuildRuntime(ctx, doc, artifact, goruntime.BuildOptions{})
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
