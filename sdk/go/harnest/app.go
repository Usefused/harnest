// CLI and runtime bridge entrypoint (RunApp: --emit-ir and --serve-app) for Harnest by Fused.
package harnest

import (
	"context"
	"encoding/json"
	"errors"
	"flag"
	"fmt"
	"io"
	"net"
	"net/http"
	"os"
	"os/signal"
	"strings"
	"sync"
	"syscall"
	"time"
)

// AppServer hosts the loopback HTTP runtime bridge started by --serve-app.
type AppServer struct {
	reg              *Registry
	units            *unitRunner
	listener         net.Listener
	httpServer       *http.Server
	startedResources []namedResource
	closeOnce        sync.Once
	closeErr         error
	stopOnce         sync.Once
	stoppedCh        chan struct{}
}

// Addr returns the bound TCP host:port address (such as "127.0.0.1:54321") of the running bridge server.
func (s *AppServer) Addr() string {
	// Guard against nil server or uninitialized listener.
	if s == nil || s.listener == nil {
		return ""
	}
	return s.listener.Addr().String()
}

// Wait blocks until the bridge server stops via POST /shutdown or Shutdown(ctx).
func (s *AppServer) Wait() {
	// Return immediately on nil server.
	if s == nil {
		return
	}
	<-s.stoppedCh
}

// Shutdown closes all managed resources and model lifecycles and gracefully stops the HTTP listener.
func (s *AppServer) Shutdown(ctx context.Context) error {
	// Guard against nil server pointers.
	if s == nil {
		return nil
	}
	resErr := s.closeResources(ctx)
	httpErr := s.httpServer.Shutdown(ctx)
	// Ignore http.ErrServerClosed since normal shutdown closes the listener.
	if errors.Is(httpErr, http.ErrServerClosed) {
		httpErr = nil
	}
	<-s.stoppedCh
	return errors.Join(resErr, httpErr)
}

// closeResources tears down ManagedResources (in reverse startup order), SpanExporter, ModelLifecycles, and unitRunner once.
func (s *AppServer) closeResources(ctx context.Context) error {
	s.closeOnce.Do(func() {
		var errs []error
		// Close started ManagedResources in reverse order so dependents shut down before foundations.
		for i := len(s.startedResources) - 1; i >= 0; i-- {
			// Record individual resource teardown errors while continuing remaining cleanups.
			if err := s.startedResources[i].res.Close(ctx); err != nil {
				errs = append(errs, fmt.Errorf("close resource %q: %w", s.startedResources[i].name, err))
			}
		}
		errs = append(errs, s.closeTelemetryAndModels(ctx)...)
		// Shut down the in-process unit pipe runner when initialized.
		if s.units != nil {
			_ = s.units.Close()
		}
		s.closeErr = errors.Join(errs...)
	})
	return s.closeErr
}

// closeTelemetryAndModels flushes any registered SpanExporter and closes all registered ModelLifecycles.
func (s *AppServer) closeTelemetryAndModels(ctx context.Context) []error {
	s.reg.mu.RLock()
	exporter := s.reg.telemetryExporter
	models := make([]*Model, 0, len(s.reg.models))
	for _, m := range s.reg.models {
		models = append(models, m)
	}
	s.reg.mu.RUnlock()

	var errs []error
	// Flush and shut down custom telemetry exporter when registered.
	if exporter != nil {
		// Capture exporter shutdown errors without skipping model lifecycle cleanup.
		if err := exporter.Shutdown(ctx); err != nil {
			errs = append(errs, fmt.Errorf("shutdown telemetry exporter: %w", err))
		}
	}
	for _, m := range models {
		// Close each model's custom ModelLifecycle when present.
		if err := m.Close(ctx); err != nil {
			errs = append(errs, fmt.Errorf("close model %q: %w", m.ID(), err))
		}
	}
	return errs
}

// triggerAsyncStop stops the underlying HTTP listener asynchronously so an active /shutdown handler can flush its reply.
func (s *AppServer) triggerAsyncStop() {
	s.stopOnce.Do(func() {
		go func() {
			shutdownCtx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
			defer cancel()
			_ = s.httpServer.Shutdown(shutdownCtx)
		}()
	})
}

// StartServer starts ManagedResources, initializes the unit runner, and binds the HTTP bridge on addr (default "127.0.0.1:0").
func (r *Registry) StartServer(ctx context.Context, root any, addr string) (*AppServer, error) {
	// Register root-owned agents, tools, MCP servers, and models before booting units.
	if err := r.registerRootResources(root); err != nil {
		return nil, err
	}
	// Default empty bind address to ephemeral loopback port.
	if strings.TrimSpace(addr) == "" {
		addr = "127.0.0.1:0"
	}
	started, err := r.startManagedResources(ctx)
	// Abort before opening network sockets if any ManagedResource failed to start.
	if err != nil {
		return nil, err
	}
	runner, err := newUnitRunner(r, root)
	// Roll back started resources if unit declarations failed describe validation.
	if err != nil {
		rollbackStartedResources(ctx, started)
		return nil, err
	}
	ln, err := net.Listen("tcp", addr)
	// Clean up unit runner and started resources if TCP bind fails.
	if err != nil {
		_ = runner.Close()
		rollbackStartedResources(ctx, started)
		return nil, err
	}
	return r.launchBridgeHTTPServer(ln, runner, started), nil
}

// StartInProcess initializes root resources and returns an in-memory HTTP handler and cleanup function without opening any TCP port.
func (r *Registry) StartInProcess(
	ctx context.Context,
	root any,
	cbTransport http.RoundTripper,
) (http.Handler, *AppManifest, func(context.Context) error, error) {
	// Register root-owned agents, tools, MCP servers, and models before building manifest or units.
	if err := r.registerRootResources(root); err != nil {
		return nil, nil, nil, err
	}
	manifest, err := r.BuildManifest(root)
	// Abort before starting resources if the authored manifest is invalid.
	if err != nil {
		return nil, nil, nil, err
	}
	started, err := r.startManagedResources(ctx)
	// Abort if any ManagedResource failed to initialize.
	if err != nil {
		return nil, nil, nil, err
	}
	runner, err := newUnitRunnerWithTransport(r, root, cbTransport)
	// Roll back started resources if unit declarations failed describe validation.
	if err != nil {
		rollbackStartedResources(ctx, started)
		return nil, nil, nil, err
	}
	srv := &AppServer{
		reg:              r,
		units:            runner,
		startedResources: started,
		stoppedCh:        make(chan struct{}),
	}
	close(srv.stoppedCh)
	mux := http.NewServeMux()
	srv.registerBridgeRoutes(mux)
	return mux, manifest, srv.closeResources, nil
}

// launchBridgeHTTPServer wires routes and auth middleware and begins serving HTTP requests on ln.
func (r *Registry) launchBridgeHTTPServer(ln net.Listener, runner *unitRunner, started []namedResource) *AppServer {
	srv := &AppServer{
		reg:              r,
		units:            runner,
		listener:         ln,
		startedResources: started,
		stoppedCh:        make(chan struct{}),
	}
	mux := http.NewServeMux()
	srv.registerBridgeRoutes(mux)
	token := strings.TrimSpace(os.Getenv(AppBridgeTokenEnv))
	srv.httpServer = &http.Server{
		Handler:           withBridgeAuth(token, mux),
		ReadHeaderTimeout: 30 * time.Second,
	}
	go func() {
		defer close(srv.stoppedCh)
		_ = srv.httpServer.Serve(ln)
	}()
	return srv
}

// startManagedResources invokes Start(ctx) on every registered ManagedResource in registration order.
func (r *Registry) startManagedResources(ctx context.Context) ([]namedResource, error) {
	r.mu.RLock()
	resources := append([]namedResource(nil), r.resources...)
	r.mu.RUnlock()

	started := make([]namedResource, 0, len(resources))
	for _, item := range resources {
		// Roll back previously started resources in reverse order if startup fails partway through.
		if err := item.res.Start(ctx); err != nil {
			rollbackStartedResources(ctx, started)
			return nil, fmt.Errorf("start resource %q: %w", item.name, err)
		}
		started = append(started, item)
	}
	return started, nil
}

// rollbackStartedResources closes already-started ManagedResources in reverse order after a startup error.
func rollbackStartedResources(ctx context.Context, started []namedResource) {
	for i := len(started) - 1; i >= 0; i-- {
		_ = started[i].res.Close(ctx)
	}
}

// RunApp executes the Harnest CLI/runtime contract (--emit-ir, --serve-app, or --serve-units) using DefaultRegistry.
func RunApp(root any, args []string) error {
	return DefaultRegistry().RunApp(root, args)
}

// RunApp executes the Harnest CLI/runtime contract (--emit-ir or --serve-app) against r, writing protocol output to os.Stdout.
func (r *Registry) RunApp(root any, args []string) error {
	return r.RunAppWithWriter(context.Background(), root, args, os.Stdout)
}

// RunAppWithWriter executes RunApp while directing --emit-ir JSON or --serve-app handshake output to stdout.
func (r *Registry) RunAppWithWriter(ctx context.Context, root any, args []string, stdout io.Writer) error {
	return r.RunAppWithIO(ctx, root, args, os.Stdin, stdout)
}

// RunAppWithIO is RunAppWithWriter with an explicit stdin, which --serve-units reads protocol requests from.
func (r *Registry) RunAppWithIO(ctx context.Context, root any, args []string, stdin io.Reader, stdout io.Writer) error {
	opts, err := parseAppFlags(args)
	// Surface invalid CLI flags immediately.
	if err != nil {
		return err
	}
	// Handle --emit-ir by serializing AppManifest JSON to stdout and exiting 0.
	if opts.emitIR {
		return r.emitManifestJSON(root, stdout)
	}
	// Handle --serve-units by answering describe/describe.app/invoke/resume over NDJSON until stdin closes.
	if opts.serveUnits {
		return r.serveUnitsContext(ctx, root, stdin, stdout)
	}
	// Handle --serve-app by starting the HTTP bridge, announcing {"addr": ...}, and serving until shutdown.
	if opts.serveApp {
		return r.serveBridgeLoop(ctx, root, opts.addr, stdout)
	}
	// Validate root manifest even when run without flags so `go run .` catches structural authoring mistakes early.
	_, err = r.BuildManifest(root)
	return err
}

type appCLIOptions struct {
	emitIR     bool
	serveApp   bool
	serveUnits bool
	addr       string
}

// parseAppFlags parses --emit-ir, --serve-app, --serve-units, and --addr flags without exiting the process on error.
func parseAppFlags(args []string) (appCLIOptions, error) {
	var opts appCLIOptions
	fs := flag.NewFlagSet("harnest-app", flag.ContinueOnError)
	fs.SetOutput(io.Discard)
	fs.BoolVar(&opts.emitIR, "emit-ir", false, "Emit AppManifest JSON to stdout and exit")
	fs.BoolVar(&opts.serveApp, "serve-app", false, "Serve local HTTP runtime bridge")
	fs.BoolVar(&opts.serveUnits, "serve-units", false, "Serve unit protocol v1 (incl. describe.app) on stdin/stdout")
	fs.StringVar(&opts.addr, "addr", "127.0.0.1:0", "Bind address for --serve-app")
	// Parse provided CLI slice cleanly.
	if err := fs.Parse(args); err != nil {
		return appCLIOptions{}, err
	}
	// Reject mutually exclusive mode flags.
	if opts.emitIR && opts.serveApp {
		return appCLIOptions{}, fmt.Errorf("harnest: --emit-ir and --serve-app cannot be used together")
	}
	// --serve-units owns stdout for protocol frames, so it cannot share a process with another mode.
	if opts.serveUnits && (opts.emitIR || opts.serveApp) {
		return appCLIOptions{}, fmt.Errorf("harnest: --serve-units cannot be combined with --emit-ir or --serve-app")
	}
	return opts, nil
}

// emitManifestJSON compiles AppManifest and writes compact UTF-8 JSON followed by a newline to stdout.
func (r *Registry) emitManifestJSON(root any, stdout io.Writer) error {
	manifest, err := r.BuildManifest(root)
	// Propagate compilation errors to non-zero exit handling.
	if err != nil {
		return err
	}
	enc := json.NewEncoder(stdout)
	enc.SetEscapeHTML(false)
	return enc.Encode(manifest)
}

// serveBridgeLoop starts AppServer, writes {"addr": "..."} to stdout, and blocks until /shutdown, context cancel, or OS signal.
func (r *Registry) serveBridgeLoop(ctx context.Context, root any, addr string, stdout io.Writer) error {
	sigCtx, stopSignals := signal.NotifyContext(ctx, os.Interrupt, syscall.SIGTERM)
	defer stopSignals()

	srv, err := r.StartServer(sigCtx, root, addr)
	// Surface resource startup or bind errors immediately.
	if err != nil {
		return err
	}
	handshake, _ := json.Marshal(map[string]string{"addr": srv.Addr()})
	// Write and flush {"addr": "127.0.0.1:<port>"}\n immediately so the parent runtime can connect without polling.
	if _, err := stdout.Write(append(handshake, '\n')); err != nil {
		shutdownCtx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
		defer cancel()
		_ = srv.Shutdown(shutdownCtx)
		return err
	}
	flushStdoutFile(stdout)
	lifelineCh := watchParentLifeline()

	// Block until POST /shutdown completes, the parent lifeline pipe closes on parent exit, or an OS signal arrives.
	select {
	case <-srv.stoppedCh:
		return srv.closeErr
	case <-lifelineCh:
		shutdownCtx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
		defer cancel()
		return srv.Shutdown(shutdownCtx)
	case <-sigCtx.Done():
		shutdownCtx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
		defer cancel()
		return srv.Shutdown(shutdownCtx)
	}
}

// watchParentLifeline monitors os.Stdin for EOF when HARNEST_PARENT_LIFELINE=stdin so hard parent kills never orphan workers.
func watchParentLifeline() <-chan struct{} {
	// Leave the channel nil (blocking forever in select) when not launched under a parent stdin lifeline.
	if os.Getenv("HARNEST_PARENT_LIFELINE") != "stdin" {
		return nil
	}
	ch := make(chan struct{})
	go func() {
		_, _ = io.Copy(io.Discard, os.Stdin)
		close(ch)
	}()
	return ch
}

// flushStdoutFile calls Sync on *os.File writers when supported (ignoring EINVAL on pipes/sockets).
func flushStdoutFile(w io.Writer) {
	// Sync underlying file handle if w is an *os.File.
	if f, ok := w.(*os.File); ok {
		_ = f.Sync()
	}
}
