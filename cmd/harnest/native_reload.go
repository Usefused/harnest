// Polls authored files and gracefully compiles, builds, and swaps an in-process native Go HTTP server on changes.
package main

import (
	"context"
	"crypto/tls"
	"fmt"
	"hash/fnv"
	"net"
	"net/http"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"github.com/spf13/cobra"
	"harnest.dev/harnest/engine"
	"harnest.dev/harnest/internal/agentir"
	"harnest.dev/harnest/internal/goruntime"
	"harnest.dev/harnest/internal/goruntime/httpserver"
)

const (
	nativeReloadPollInterval = 500 * time.Millisecond
	nativeReloadDrainTimeout = 10 * time.Second
)

var nativeReloadExtensions = map[string]bool{
	".yaml": true,
	".yml":  true,
	".md":   true,
	".go":   true,
	".ts":   true,
	".js":   true,
	".py":   true,
	".wasm": true,
	".json": true,
}

type fileStamp struct {
	modTime int64
	size    int64
	// sum covers the content of a file that changed moments ago. Some file systems, such as shared folders of virtual
	// machines, keep whole seconds only, so a second edit of the same length would otherwise go unnoticed.
	sum uint64
}

// recentEdit is longer than the coarsest file time and two polls together.
const recentEdit = 5 * time.Second

// same reports whether two stamps describe the same content. Without a sum on both sides, time and size decide.
func (s fileStamp) same(other fileStamp) bool {
	if s.sum != 0 && other.sum != 0 && s.sum != other.sum {
		return false
	}
	return s.modTime == other.modTime && s.size == other.size
}

// stampFile describes a source file's current state.
func stampFile(path string, info os.FileInfo) fileStamp {
	stamp := fileStamp{modTime: info.ModTime().UnixNano(), size: info.Size()}
	if time.Since(info.ModTime()) < recentEdit {
		if content, err := os.ReadFile(path); err == nil {
			hash := fnv.New64a()
			_, _ = hash.Write(content)
			stamp.sum = hash.Sum64()
		}
	}
	return stamp
}

type builtNativeGeneration struct {
	runtime   *goruntime.WiredRuntime
	handler   http.Handler
	cleanup   func()
	addr      string
	tlsKey    string
	tlsCfg    *tls.Config
	agentName string
	pgEnabled bool
	inFlight  sync.WaitGroup
}

// serveHTTP tracks in-flight requests for safe deferred runtime shutdown after handler swap.
func (b *builtNativeGeneration) serveHTTP(w http.ResponseWriter, r *http.Request) {
	b.inFlight.Add(1)
	defer b.inFlight.Done()
	b.handler.ServeHTTP(w, r)
}

// drainAndClose waits up to nativeReloadDrainTimeout for in-flight requests, then closes runtime and temp files.
func (b *builtNativeGeneration) drainAndClose() {
	if b == nil {
		return
	}
	done := make(chan struct{})
	go func() {
		b.inFlight.Wait()
		close(done)
	}()
	select {
	case <-done:
	case <-time.After(nativeReloadDrainTimeout):
	}
	b.closeResources()
}

// closeResources immediately closes the runtime and removes its temporary artifact directory.
func (b *builtNativeGeneration) closeResources() {
	if b == nil {
		return
	}
	if b.runtime != nil {
		_ = b.runtime.Close()
	}
	if b.cleanup != nil {
		b.cleanup()
	}
}

type runningNativeGeneration struct {
	server *http.Server
	active atomic.Pointer[builtNativeGeneration]
	addr   string
	tlsKey string
}

// stop shuts down the HTTP server with a 10s graceful drain, closes the active runtime, and removes temp files.
func (g *runningNativeGeneration) stop() {
	if g == nil {
		return
	}
	if g.server != nil {
		shutCtx, cancel := context.WithTimeout(context.Background(), nativeReloadDrainTimeout)
		_ = g.server.Shutdown(shutCtx)
		cancel()
	}
	if gen := g.active.Swap(nil); gen != nil {
		gen.closeResources()
	}
}

// ServeHTTP dispatches incoming requests to the currently swapped native generation handler.
func (g *runningNativeGeneration) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	gen := g.active.Load()
	// Return 503 transiently if no generation is installed.
	if gen == nil {
		http.Error(w, "server reloading", http.StatusServiceUnavailable)
		return
	}
	gen.serveHTTP(w, r)
}

// serveNativeReload watches authored bundle files and hot-swaps the native Go HTTP server on edits.
func (a *application) serveNativeReload(command *cobra.Command, bundle engine.Bundle, options serveOptions) error {
	snapshot := snapshotNativeSourceFiles(bundle.ProjectDir)
	built, err := a.buildNativeGeneration(command, bundle.ProjectDir, options)
	if err != nil {
		return err
	}
	gen, err := bindNativeGeneration(command, built)
	if err != nil {
		built.closeResources()
		return err
	}
	defer gen.stop()
	ticker := time.NewTicker(nativeReloadPollInterval)
	defer ticker.Stop()
	for {
		select {
		case <-command.Context().Done():
			return nil
		case <-ticker.C:
			next := snapshotNativeSourceFiles(bundle.ProjectDir)
			if snapshotsEqual(snapshot, next) {
				continue
			}
			snapshot = next
			gen = a.reloadNativeGeneration(command, bundle.ProjectDir, options, gen)
		}
	}
}

// reloadNativeGeneration builds the next generation before swapping so the prior server stays live on compile errors.
func (a *application) reloadNativeGeneration(
	command *cobra.Command,
	bundleDir string,
	options serveOptions,
	current *runningNativeGeneration,
) *runningNativeGeneration {
	fmt.Fprintln(command.ErrOrStderr(), "Change detected; recompiling native bundle...")
	built, err := a.buildNativeGeneration(command, bundleDir, options)
	// Keep the previous generation actively serving whenever the new build fails.
	if err != nil {
		fmt.Fprintf(command.ErrOrStderr(), "Reload failed: %v (keeping previous generation running)\n", err)
		return current
	}
	// Swap handlers atomically on the existing listener when bind address and TLS config are unchanged.
	if current != nil && current.addr == built.addr && current.tlsKey == built.tlsKey {
		prev := current.active.Swap(built)
		if prev != nil {
			go prev.drainAndClose()
		}
		baseURL := fmt.Sprintf("%s://%s", urlScheme(built.tlsCfg != nil), current.addr)
		writeNativeServeBanner(command.ErrOrStderr(), built.agentName, baseURL, true, built.pgEnabled)
		built.runtime.WriteFeatureStatus(command.ErrOrStderr())
		return current
	}
	// Gracefully drain the old listener only after the replacement generation has already built cleanly.
	current.stop()
	next, err := bindNativeGeneration(command, built)
	if err != nil {
		built.closeResources()
		fmt.Fprintf(command.ErrOrStderr(), "Reload bind failed: %v (waiting for next edit)\n", err)
		return nil
	}
	return next
}

// buildNativeGeneration reloads config, compiles IR, loads TLS, and constructs goruntime without touching the listener.
func (a *application) buildNativeGeneration(
	command *cobra.Command,
	bundleDir string,
	options serveOptions,
) (*builtNativeGeneration, error) {
	bundle, err := loadAgentBundle(bundleDir)
	// Abort build when config.yaml or agent-card.yaml fails validation.
	if err != nil {
		return nil, err
	}
	cfg := resolveNativeServeSettings(bundle, options)
	artifact, cleanup, err := compiledArtifactDirectory("", bundle.Config.Metadata.Name, "harnest-native-reload-")
	// Fail early if ephemeral generation staging cannot be created.
	if err != nil {
		return nil, err
	}
	doc, err := a.compileNativeBundleDirectoryWithPacks(command, bundle, artifact, "", options.packs)
	// Clean up ephemeral staging when IR emission or unit compilation fails.
	if err != nil {
		cleanup()
		return nil, err
	}
	return a.assembleNativeGeneration(command, bundle, doc, artifact, cleanup, cfg, options)
}

// assembleNativeGeneration wires goruntime, TLS config, and HTTP middleware for a candidate reload generation.
func (a *application) assembleNativeGeneration(
	command *cobra.Command,
	bundle engine.Bundle,
	doc *agentir.Document,
	artifact string,
	cleanup func(),
	cfg resolvedNativeServe,
	options serveOptions,
) (*builtNativeGeneration, error) {
	applyBundleEnvDefaults(bundle.Config.Spec.Environment)
	tlsCfg, err := httpserver.BuildTLSConfig(doc.Runtime.Server.TLS)
	// Release staged files if TLS configuration fails to load.
	if err != nil {
		cleanup()
		return nil, err
	}
	playgroundFS := applyNativeServePlayground(doc, bundle, options)
	rtHolder := &nativeRuntimeHolder{}
	rt, err := buildNativeRuntimeWithGoApp(command.Context(), doc, artifact, goruntime.BuildOptions{
		Logger:           serverLogger(command.ErrOrStderr()),
		MaxConcurrency:   cfg.maxConcurrency,
		MaxBodyBytes:     cfg.maxRequestBytes,
		RequestTimeout:   cfg.requestTimeout,
		AllowRemote:      cfg.allowRemote,
		PlaygroundFS:     playgroundFS,
		CustomRoutes:     a.buildNativePlaygroundRoutes(bundle, doc, true, rtHolder),
		ReloadGeneration: nextNativeReloadGeneration(),
		StateDir:         bundle.ProjectDir,
	})
	// Release staged files if runtime wiring fails.
	if err != nil {
		cleanup()
		return nil, err
	}
	rtHolder.set(rt)
	return &builtNativeGeneration{
		runtime:   rt,
		handler:   wrapNativeServeMiddleware(rt.Handler, cfg.requestTimeout, cfg.maxRequestBytes),
		cleanup:   cleanup,
		addr:      net.JoinHostPort(cfg.host, strconv.Itoa(cfg.port)),
		tlsKey:    tlsSpecKey(doc.Runtime.Server.TLS),
		tlsCfg:    tlsCfg,
		agentName: doc.Metadata.Name,
		pgEnabled: doc.Runtime.Server.Playground,
	}, nil
}

// bindNativeGeneration opens a TCP listener for built and launches HTTP/HTTPS serving with swappable handler state.
func bindNativeGeneration(command *cobra.Command, built *builtNativeGeneration) (*runningNativeGeneration, error) {
	ln, err := net.Listen("tcp", built.addr)
	if err != nil {
		return nil, err
	}
	gen := &runningNativeGeneration{addr: built.addr, tlsKey: built.tlsKey}
	gen.active.Store(built)
	srv := &http.Server{
		Handler:           gen,
		ReadHeaderTimeout: nativeHTTPReadHeaderTimeout,
		TLSConfig:         built.tlsCfg,
	}
	gen.server = srv
	go serveGenerationListener(srv, ln, built.tlsCfg != nil)
	baseURL := fmt.Sprintf("%s://%s", urlScheme(built.tlsCfg != nil), ln.Addr().String())
	writeNativeServeBanner(command.ErrOrStderr(), built.agentName, baseURL, true, built.pgEnabled)
	built.runtime.WriteFeatureStatus(command.ErrOrStderr())
	return gen, nil
}

// tlsSpecKey produces a comparable string key so TLS changes trigger a listener rebind instead of in-place swap.
func tlsSpecKey(spec *agentir.TLSRuntimeSpec) string {
	if spec == nil {
		return ""
	}
	ca := ""
	if spec.CACerts != nil {
		ca = *spec.CACerts
	}
	return strings.Join([]string{spec.CertFile, spec.KeyFile, ca, spec.ClientAuth}, "|")
}

// serveGenerationListener runs HTTP or HTTPS until shutdown.
func serveGenerationListener(srv *http.Server, ln net.Listener, useTLS bool) {
	if useTLS {
		_ = srv.ServeTLS(ln, "", "")
		return
	}
	_ = srv.Serve(ln)
}

// urlScheme returns https when TLS is enabled, otherwise http.
func urlScheme(useTLS bool) string {
	if useTLS {
		return "https"
	}
	return "http"
}

// snapshotNativeSourceFiles captures mtime and size for watched authoring files excluding caches and VCS dirs.
func snapshotNativeSourceFiles(root string) map[string]fileStamp {
	stamps := make(map[string]fileStamp)
	_ = filepath.WalkDir(root, func(path string, entry os.DirEntry, err error) error {
		if err != nil {
			return nil
		}
		if entry.IsDir() {
			if shouldSkipReloadDir(entry.Name()) {
				return filepath.SkipDir
			}
			return nil
		}
		if !nativeReloadExtensions[strings.ToLower(filepath.Ext(entry.Name()))] {
			return nil
		}
		info, statErr := entry.Info()
		if statErr != nil || !info.Mode().IsRegular() {
			return nil
		}
		stamps[path] = stampFile(path, info)
		return nil
	})
	return stamps
}

// shouldSkipReloadDir ignores internal runtime, VCS, and dependency directories during reload polling.
func shouldSkipReloadDir(name string) bool {
	switch name {
	case ".harnest", ".git", ".venv", "node_modules", "__pycache__":
		return true
	default:
		return false
	}
}

// snapshotsEqual reports whether two watched file maps hold identical paths, sizes, and modification times.
func snapshotsEqual(a, b map[string]fileStamp) bool {
	if len(a) != len(b) {
		return false
	}
	for k, v := range a {
		if other, ok := b[k]; !ok || !v.same(other) {
			return false
		}
	}
	return true
}
