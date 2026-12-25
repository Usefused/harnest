// Implements Go-native IR compilation, self-contained executable bundling, serve, and run in the CLI.
package main

import (
	"context"
	"crypto/sha256"
	"crypto/tls"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"log/slog"
	"net"
	"net/http"
	"os"
	"path/filepath"
	"runtime"
	"strconv"
	"strings"
	"sync/atomic"
	"time"

	"github.com/spf13/cobra"
	"harnest.dev/harnest/cmd/harnest-agent/goappbridge"
	"harnest.dev/harnest/engine"
	"harnest.dev/harnest/internal/agentir"
	"harnest.dev/harnest/internal/agentlauncher"
	"harnest.dev/harnest/internal/agentpack"
	"harnest.dev/harnest/internal/goruntime"
	"harnest.dev/harnest/internal/goruntime/contract"
	"harnest.dev/harnest/internal/goruntime/httpserver"
	"harnest.dev/harnest/internal/governance"
	playground "harnest.dev/harnest/internal/playground"
)

const (
	nativeFrameworkName         = "harnest"
	nativeHTTPReadHeaderTimeout = 10 * time.Second
	maxSymlinkCopyDepth         = 16
)

// compileNativeBundleDirectory emits agent-ir.json and runtime assets applying any embedded pack governance.
func (a *application) compileNativeBundleDirectory(
	command *cobra.Command,
	bundle engine.Bundle,
	output string,
	entrypoint string,
) (*agentir.Document, error) {
	return a.compileNativeBundleDirectoryWithPacks(command, bundle, output, entrypoint, nil)
}

// compileNativeBundleDirectoryWithPacks emits agent-ir.json, stages units, applies composed pack governance, and copies unit SDKs.
func (a *application) compileNativeBundleDirectoryWithPacks(
	command *cobra.Command,
	bundle engine.Bundle,
	output string,
	entrypoint string,
	packs []string,
) (*agentir.Document, error) {
	resolvedOutput, err := prepareNativeBundleOutputDir(bundle.Directory, output)
	// Abort if output path canonicalization, directory creation, or asset staging fails.
	if err != nil {
		return nil, err
	}
	output = resolvedOutput
	irPath := filepath.Join(output, "agent-ir.json")
	doc, err := a.emitBundleIR(command, bundle, output, irPath, entrypoint)
	if err != nil {
		return nil, err
	}
	warnUnloadedExporters(command.ErrOrStderr(), bundle.Config.Spec.Evaluation)
	// Compile any polyglot tools/**/build.toml or spec.units binaries and register them into agent-ir.json.
	if err := a.compileNativeBuildUnits(command.Context(), bundle, output, doc, irPath); err != nil {
		return nil, err
	}
	// Apply embedded + explicit --pack governance rules and custom Go/WASM/Python hook units before SDK extraction.
	if err := a.applyGovernancePacks(command.Context(), doc, output, packs); err != nil {
		return nil, err
	}
	if len(a.prependEmbeddedPack(packs)) > 0 {
		if err := writeIRFile(doc, irPath); err != nil {
			return nil, err
		}
	}
	if err := applyPackagingAndCopySDK(doc, output); err != nil {
		return nil, err
	}
	return doc, nil
}

// prepareNativeBundleOutputDir canonicalizes output, creates the destination directory, and copies non-IR authoring assets.
func prepareNativeBundleOutputDir(srcDir, output string) (string, error) {
	resolvedOutput, err := canonicalizeOutputPath(output)
	// Canonicalize relative --output paths upfront so child compilers with custom working directories write to the real target.
	if err != nil {
		return "", err
	}
	// Ensure the destination root exists before copying authored assets or emitting binaries.
	if err := os.MkdirAll(resolvedOutput, 0755); err != nil {
		return "", err
	}
	// Copy authoring assets BEFORE writing agent-ir.json so stale source IR never overwrites fresh output.
	if err := copyNativeAssets(srcDir, resolvedOutput); err != nil {
		return "", err
	}
	return resolvedOutput, nil
}

// emitBundleIR lowers a Go agent app, a zero-code declarative bundle, or a Python agent module into a validated IR Document.
func (a *application) emitBundleIR(
	command *cobra.Command,
	bundle engine.Bundle,
	output, irPath, entrypoint string,
) (*agentir.Document, error) {
	hasExplicit := strings.TrimSpace(entrypoint) != "" || strings.TrimSpace(bundle.Config.Spec.Entrypoint) != ""
	entry := resolveEntrypointValue(bundle, entrypoint)
	doc, err := a.loadOrEmitRawBundleIR(command, bundle, output, irPath, entry, hasExplicit)
	// Abort before merging config overrides when IR synthesis or compilation fails.
	if err != nil {
		return nil, err
	}
	mergeBundleConfigIntoIR(doc, bundle)
	// Verify graph and tool invariants after merging config.yaml overrides. Units of other languages are built later.
	if err := doc.ValidateDraft(); err != nil {
		return nil, err
	}
	return doc, writeIRFile(doc, irPath)
}

// nonEmptyPtr returns a pointer to the trimmed string, or nil when empty.
func nonEmptyPtr(raw string) *string {
	trimmed := strings.TrimSpace(raw)
	// Represent empty strings as nil so optional IR fields omit cleanly during serialization.
	if trimmed == "" {
		return nil
	}
	return &trimmed
}

// applyGovernancePacks loads embedded + explicit --pack directories, composes them non-relaxably, and applies them to doc.
func (a *application) applyGovernancePacks(ctx context.Context, doc *agentir.Document, stageDir string, explicitPacks []string) error {
	packDirs := a.prependEmbeddedPack(explicitPacks)
	// Skip pack loading when neither an embedded pack nor --pack flags are active.
	if len(packDirs) == 0 {
		return nil
	}
	loaded, err := governance.LoadPacks(packDirs)
	if err != nil {
		return err
	}
	composed, err := governance.Compose(loaded)
	if err != nil || composed == nil {
		return err
	}
	if err := governance.ApplyToDocument(ctx, doc, composed, stageDir); err != nil {
		return err
	}
	return doc.ValidateDeep()
}

// loadOrEmitRawBundleIR selects Go, Python, Node/TS, custom describe.app, or zero-code folder synthesis for loop bundles.
func (a *application) loadOrEmitRawBundleIR(
	command *cobra.Command,
	bundle engine.Bundle,
	output, irPath, entry string,
	hasExplicit bool,
) (*agentir.Document, error) {
	// Combine code in every language present; a lifecycle file never depends on the root agent's language.
	if hasNativeGoBundle(bundle) || hasPythonAppOrLifecycle(bundle.Directory, entry, hasExplicit) || hasNodeAppOrLifecycle(bundle.Directory, entry, hasExplicit) {
		return a.emitCodeBundleIR(command.Context(), bundle, output, entry, hasExplicit)
	}
	// Synthesize zero-code single-agent native bundles directly from config.yaml, instructions.md, and resource folders.
	if shouldUseDeclarativeBundle(bundle, hasExplicit) {
		return agentir.LoadDeclarativeBundle(bundle.Directory, bundle.Config.Metadata.Name)
	}
	// Support pure custom spec.units.<lang> (e.g. Java) apps that declare their root Agent/Graph via describe.app.
	if len(bundle.Config.Spec.Units) > 0 {
		return a.compileCustomSpecApp(command.Context(), bundle, output)
	}
	return nil, fmt.Errorf("The harnest loop engine requires zero-code folders (config.yaml + instructions.md), agent.go, agent.py, agent.ts, or a spec.units describe.app binary.")
}

// emitCodeBundleIR starts from the Go app (or declarative folders) and overlays the Python and TypeScript/JS code of the same bundle.
func (a *application) emitCodeBundleIR(
	ctx context.Context,
	bundle engine.Bundle,
	output, entry string,
	hasExplicit bool,
) (*agentir.Document, error) {
	hasGo := hasNativeGoBundle(bundle)
	doc, err := a.baseCodeBundleIR(ctx, bundle, output, entry, hasExplicit, hasGo)
	if err != nil {
		return nil, err
	}
	rootLanguage := nativeRootLanguage(bundle.Directory, entry, hasExplicit)
	targets := resolvePythonDescribeTargets(bundle.Directory, entry, hasExplicit, rootLanguage == "python")
	// Overlay a Python root agent, Python lifecycle hooks, or both.
	if len(targets) > 0 {
		if err := overlayPythonApp(ctx, bundle, output, doc, targets); err != nil {
			return nil, err
		}
	}
	// TypeScript/JS hooks beside a Go or Python project are bundled with the other Node units later.
	if rootLanguage == "node" || (!hasGo && len(targets) == 0) {
		if err := overlayNodeApp(ctx, bundle, output, entry, hasExplicit, doc); err != nil {
			return nil, err
		}
	}
	return doc, nil
}

// baseCodeBundleIR returns the Go app IR when the bundle has Go code, or the IR of its declarative folders.
func (a *application) baseCodeBundleIR(
	ctx context.Context,
	bundle engine.Bundle,
	output, entry string,
	hasExplicit, hasGo bool,
) (*agentir.Document, error) {
	// Go emits its own IR, already merged with the declarative folders.
	if hasGo {
		return a.compileAndEmitNativeGoApp(ctx, bundle, output, entry, hasExplicit)
	}
	return agentir.LoadDeclarativeBundle(bundle.Directory, bundle.Config.Metadata.Name)
}

// isPythonRootEntrypoint reports whether the configured or default root entrypoint resolves to a Python module on disk.
func isPythonRootEntrypoint(bundleDir, entry string, hasExplicit bool) bool {
	// Inspect the explicit module path when config.yaml or --entrypoint named module:symbol.
	if hasExplicit {
		mod, _, ok := strings.Cut(strings.TrimSpace(entry), ":")
		// Treat non-module strings cautiously as non-Python when no colon separator exists.
		if !ok || strings.TrimSpace(mod) == "" {
			return false
		}
		relPy := filepath.FromSlash(strings.ReplaceAll(strings.TrimSpace(mod), ".", "/")) + ".py"
		return fileExists(filepath.Join(bundleDir, relPy))
	}
	return fileExists(filepath.Join(bundleDir, "agent.py"))
}

// resolveEntrypointValue prefers an explicit CLI entrypoint override over config.yaml.
func resolveEntrypointValue(bundle engine.Bundle, explicit string) string {
	// Honor CLI --entrypoint overrides ahead of config.yaml.
	if strings.TrimSpace(explicit) != "" {
		return strings.TrimSpace(explicit)
	}
	// Use config.yaml spec.entrypoint when present.
	if strings.TrimSpace(bundle.Config.Spec.Entrypoint) != "" {
		return strings.TrimSpace(bundle.Config.Spec.Entrypoint)
	}
	return "agent:root_agent"
}

// serverFeatureEnabled decodes a config.yaml server toggle from a bool, string, or {enabled: bool} map.
func serverFeatureEnabled(raw any) (bool, bool) {
	switch v := raw.(type) {
	case bool:
		return v, true
	case string:
		if parsed, err := strconv.ParseBool(strings.TrimSpace(v)); err == nil {
			return parsed, true
		}
	case map[string]any:
		if enabled, ok := v["enabled"]; ok {
			return serverFeatureEnabled(enabled)
		}
	}
	return false, false
}

// fileExists reports whether path exists as a non-directory file.
func fileExists(path string) bool {
	info, err := os.Stat(path)
	return err == nil && !info.IsDir()
}

// applyPackagingAndCopySDK extracts the embedded stdlib Python unit + harnest alias SDK when Python units are declared.
func applyPackagingAndCopySDK(doc *agentir.Document, output string) error {
	// Skip extraction when no Python unit tools, tasks, cron jobs, or hooks are present.
	if !doc.UnitKinds()["python_unit"] {
		return nil
	}
	// Fail closed if the embedded stdlib unit SDK cannot be extracted into a Python-unit bundle.
	if err := extractPythonUnitAndHarnestSDK(filepath.Join(output, "sdk", "python")); err != nil {
		return fmt.Errorf("extract embedded Python unit SDK: %w", err)
	}
	return nil
}

// writeIRFile computes a canonical SHA-256 digest (matching agentir) and writes formatted agent-ir.json to disk.
func writeIRFile(doc *agentir.Document, irPath string) error {
	cp := *doc
	cp.Digest = ""
	canonical, err := json.Marshal(cp)
	if err != nil {
		return err
	}
	sum := sha256.Sum256(canonical)
	doc.Digest = "sha256:" + hex.EncodeToString(sum[:])
	withDigest, err := json.MarshalIndent(doc, "", "  ")
	if err != nil {
		return err
	}
	return os.WriteFile(irPath, append(withDigest, '\n'), 0644)
}

// sourceCheckoutRoot locates the Harnest Go module root via HARNEST_SOURCE_ROOT or runtime.Caller(0).
func sourceCheckoutRoot() string {
	// Honor HARNEST_SOURCE_ROOT first so -trimpath release CLI binaries can link Go apps in-process.
	if envRoot := strings.TrimSpace(os.Getenv("HARNEST_SOURCE_ROOT")); envRoot != "" {
		if info, err := os.Stat(filepath.Join(envRoot, "go.mod")); err == nil && !info.IsDir() {
			return envRoot
		}
		return ""
	}
	_, file, _, ok := runtime.Caller(0)
	if !ok {
		return ""
	}
	root := filepath.Dir(filepath.Dir(filepath.Dir(file)))
	if _, err := os.Stat(filepath.Join(root, "go.mod")); err == nil {
		return root
	}
	return ""
}

// copyNativeAssets copies authored runtime assets while preventing recursive self-copy or stale IR reuse.
func copyNativeAssets(srcDir, dstDir string) error {
	absSrc, err := canonicalizeOutputPath(srcDir)
	// Fail closed if the source bundle path cannot be canonicalized.
	if err != nil {
		return err
	}
	absDst, err := canonicalizeOutputPath(dstDir)
	// Fail closed if the destination bundle path cannot be canonicalized.
	if err != nil {
		return err
	}
	// Skip copying when compiling in place.
	if absSrc == absDst {
		return nil
	}
	skipDir := ""
	// Skip the output tree when output resides inside the agent source directory (e.g., under .harnest/ or ./dist).
	if pathWithinDirectory(absSrc, absDst) {
		skipDir = absDst
	}
	return copyTreeFiltered(absSrc, absDst, skipDir, true)
}

// copyTreeFiltered recursively copies regular runtime files while excluding hidden dirs, caches, virtualenvs, and compiled outputs.
func copyTreeFiltered(srcDir, dstDir, skipAbsDir string, skipRootIR bool) error {
	return filepath.WalkDir(srcDir, func(path string, entry os.DirEntry, walkErr error) error {
		if walkErr != nil {
			return walkErr
		}
		// Skip the active nested output folder and any previously compiled bundle directories.
		if shouldSkipSubtree(srcDir, path, skipAbsDir, entry) {
			return filepath.SkipDir
		}
		rel, err := filepath.Rel(srcDir, path)
		if err != nil || rel == "." {
			return err
		}
		if skipWalkEntry(rel, entry, skipRootIR) {
			return skipWalkResult(entry)
		}
		target := filepath.Join(dstDir, rel)
		if entry.IsDir() {
			return os.MkdirAll(target, 0755)
		}
		return copySingleFile(path, target, entry)
	})
}

// skipWalkEntry reports whether a directory entry should be omitted from copied native bundles.
func skipWalkEntry(rel string, entry os.DirEntry, skipRootIR bool) bool {
	if skipRootIR && rel == "agent-ir.json" {
		return true
	}
	return shouldSkipCopyEntry(entry.Name(), entry.IsDir())
}

// skipWalkResult skips descending into excluded directories while dropping excluded files individually.
func skipWalkResult(entry os.DirEntry) error {
	if entry.IsDir() {
		return filepath.SkipDir
	}
	return nil
}

// copyTreeDereference copies a directory tree dereferencing symlinks into real regular files for ZIP payloads.
func copyTreeDereference(srcDir, dstDir string, depth int) error {
	if depth > maxSymlinkCopyDepth {
		return fmt.Errorf("symlink nesting exceeded %d levels while staging %s", maxSymlinkCopyDepth, srcDir)
	}
	entries, err := os.ReadDir(srcDir)
	if err != nil {
		return err
	}
	if err := os.MkdirAll(dstDir, 0755); err != nil {
		return err
	}
	for _, entry := range entries {
		if shouldSkipCopyEntry(entry.Name(), entry.IsDir()) {
			continue
		}
		if err := copyEntryDereference(filepath.Join(srcDir, entry.Name()), filepath.Join(dstDir, entry.Name()), depth); err != nil {
			return err
		}
	}
	return nil
}

// copyEntryDereference follows symlinks to regular files or subdirectories so embedded CPython ZIPs contain only regular files.
func copyEntryDereference(srcPath, dstPath string, depth int) error {
	info, err := os.Stat(srcPath)
	// Skip dangling symlinks that have no target on disk.
	if errors.Is(err, os.ErrNotExist) {
		return nil
	}
	if err != nil {
		return err
	}
	if info.IsDir() {
		return copyTreeDereference(srcPath, dstPath, depth+1)
	}
	if !info.Mode().IsRegular() {
		return nil
	}
	return copyRegularFile(srcPath, dstPath, info.Mode().Perm()&0777)
}

// shouldSkipCopyEntry omits build artifacts, VCS/cache directories, and virtualenvs from agent bundles.
func shouldSkipCopyEntry(name string, isDir bool) bool {
	if strings.HasPrefix(name, ".") {
		return true
	}
	if isDir && (name == "__pycache__" || name == "node_modules" || name == "venv") {
		return true
	}
	return false
}

// copySingleFile streams one source file to target while preserving executable permissions.
func copySingleFile(src, dst string, entry os.DirEntry) error {
	info, err := entry.Info()
	if err != nil || !info.Mode().IsRegular() {
		return err
	}
	return copyRegularFile(src, dst, info.Mode().Perm()&0777)
}

// copyRegularFile copies a regular file's bytes and permission bits to dst.
func copyRegularFile(src, dst string, perm os.FileMode) error {
	if err := os.MkdirAll(filepath.Dir(dst), 0755); err != nil {
		return err
	}
	in, err := os.Open(src)
	if err != nil {
		return err
	}
	defer in.Close()
	out, err := os.OpenFile(dst, os.O_CREATE|os.O_TRUNC|os.O_WRONLY, perm)
	if err != nil {
		return err
	}
	_, copyErr := io.Copy(out, in)
	closeErr := out.Close()
	if copyErr != nil {
		return copyErr
	}
	return closeErr
}

// compileNativeExecutable compiles a native Go executable with zero Python when unused or optional embedded CPython.
func (a *application) compileNativeExecutable(
	command *cobra.Command,
	bundle engine.Bundle,
	output string,
	entrypoint string,
	options executableOptions,
) error {
	// Require .exe on Windows before resolving paths or staging build artifacts.
	if runtime.GOOS == "windows" && !strings.EqualFold(filepath.Ext(output), ".exe") {
		return fmt.Errorf("Windows executable output must end in .exe")
	}
	resolvedOutput, err := canonicalizeOutputPath(output)
	// Canonicalize relative --output executable targets so atomic publishing and reports use an absolute path.
	if err != nil {
		return err
	}
	output = resolvedOutput
	if err := validateAgentBuildOutput(bundle, output); err != nil {
		return err
	}
	temporary, err := os.MkdirTemp("", "harnest-native-build-*")
	if err != nil {
		return err
	}
	defer os.RemoveAll(temporary)

	artifact := filepath.Join(temporary, "agent")
	doc, err := a.compileNativeBundleDirectory(command, bundle, artifact, entrypoint)
	if err != nil {
		return err
	}
	goApp, err := prepareInProcessGoLauncher(command.Context(), bundle, temporary, entrypoint)
	if err != nil {
		return err
	}
	return a.writeAndSignNativeBinary(command, output, artifact, "", doc, bundle.Config.Spec.Environment, goApp)
}

// writeAndSignNativeBinary stages, signs, and atomically moves the executable into output.
func (a *application) writeAndSignNativeBinary(
	command *cobra.Command,
	output, artifact, runtimeDir string,
	doc *agentir.Document,
	environment map[string]string,
	goApp *agentlauncher.InProcessGoApp,
) error {
	plan := agentlauncher.ForDocument(doc)
	applyGoAppLauncherCapabilities(plan, artifact)
	raw, inprocLinked, err := agentlauncher.NativeWithGoApp(command.Context(), plan, goApp)
	if err != nil {
		return err
	}
	// Strip sidecar Go binaries from the packaged archive once Go packages are linked directly into the launcher.
	if inprocLinked {
		_ = os.Remove(filepath.Join(artifact, ".harnest", "go-app.json"))
		_ = os.Remove(filepath.Join(artifact, ".harnest", "bin", "agent-app"))
		_ = os.Remove(filepath.Join(artifact, ".harnest", "bin", "agent-app.exe"))
	}
	launcher, err := prepareLauncher(command, raw)
	if err != nil {
		return err
	}
	if err := os.MkdirAll(filepath.Dir(output), 0755); err != nil {
		return err
	}
	stage, err := os.MkdirTemp(filepath.Dir(output), ".agent-publish-*")
	if err != nil {
		return err
	}
	defer os.RemoveAll(stage)
	stagedBin := filepath.Join(stage, "agent")
	payload := agentpack.NativePayload{Include: nativeAssetFilterForMode(doc, inprocLinked)}
	if err := payload.WriteExecutable(stagedBin, launcher, artifact, runtimeDir, doc.Digest, environment); err != nil {
		return err
	}
	if err := signAgentExecutable(command, a, stagedBin); err != nil {
		return err
	}
	// Atomically publish the signed executable only after signing succeeds.
	if err := os.Rename(stagedBin, output); err != nil {
		return err
	}
	if err := writeNativeBuildReportWithMode(output, doc, runtimeDir != "", inprocLinked, plan, len(launcher)); err != nil {
		return err
	}
	fmt.Fprintf(command.OutOrStdout(), "Native agent executable: %s\nPackaging: %s (python required: %t)\nReport: %s.build-report.json\n",
		output, doc.Runtime.Python.Packaging, doc.Runtime.Python.Required, output)
	return nil
}

// writeNativeBuildReportWithMode records native runtime capabilities, single-process Go status, and Python packaging beside output.
func writeNativeBuildReportWithMode(output string, doc *agentir.Document, embeddedPython, inProcessGo bool, plan agentlauncher.Plan, launcherBytes int) error {
	info, err := os.Stat(output)
	if err != nil {
		return err
	}
	report := map[string]any{
		"format":         "native_go",
		"apiVersion":     doc.APIVersion,
		"digest":         doc.Digest,
		"pythonRequired": doc.Runtime.Python.Required,
		"packaging":      doc.Runtime.Python.Packaging,
		"embeddedPython": embeddedPython,
		"inProcessGo":    inProcessGo,
		"binaryBytes":    info.Size(),
		"launcherBytes":  launcherBytes,
		"capabilities":   plan,
	}
	raw, err := json.MarshalIndent(report, "", "  ")
	if err != nil {
		return err
	}
	return os.WriteFile(output+".build-report.json", append(raw, '\n'), 0644)
}

type resolvedNativeServe struct {
	host            string
	port            int
	allowRemote     bool
	maxConcurrency  int
	requestTimeout  time.Duration
	maxRequestBytes int64
}

// resolveNativeServeSettings layers config.yaml server settings underneath explicit CLI flags.
func resolveNativeServeSettings(bundle engine.Bundle, options serveOptions) resolvedNativeServe {
	cfg := resolvedNativeServe{host: options.host, port: options.port}
	applyBundleServerHTTP(&cfg, bundle.Config.Server, options.overrides)
	if options.overrides.maxConcurrency {
		cfg.maxConcurrency = options.maxConcurrency
	}
	if options.overrides.requestTimeout {
		cfg.requestTimeout = time.Duration(options.requestTimeout * float64(time.Second))
	}
	if options.overrides.allowRemote {
		cfg.allowRemote = options.allowRemote
	}
	if bundle.Config.Server != nil && bundle.Config.Server.Limits != nil {
		if n, ok := parseConfigInt64(bundle.Config.Server.Limits.MaxRequestBytes); ok && n > 0 {
			cfg.maxRequestBytes = n
		}
	}
	return cfg
}

// applyBundleServerHTTP applies config.yaml server and server.http defaults where the CLI did not override them.
func applyBundleServerHTTP(cfg *resolvedNativeServe, server *engine.AgentServerSettings, overrides serveOverrides) {
	if server == nil {
		return
	}
	topLevel := &engine.AgentHTTPSettings{
		Host:                  server.Host,
		Port:                  server.Port,
		AllowRemote:           server.AllowRemote,
		MaxConcurrentRequests: server.MaxConcurrentRequests,
	}
	// Apply top-level server.* bind and concurrency settings before nested server.http overrides.
	applyBundleBindDefaults(cfg, topLevel, overrides)
	applyBundleLimitDefaults(cfg, topLevel, overrides)
	if server.HTTP == nil {
		return
	}
	applyBundleBindDefaults(cfg, server.HTTP, overrides)
	applyBundleLimitDefaults(cfg, server.HTTP, overrides)
}

// applyBundleBindDefaults copies host, port, and allowRemote from config.yaml unless overridden by CLI flags.
func applyBundleBindDefaults(cfg *resolvedNativeServe, h *engine.AgentHTTPSettings, overrides serveOverrides) {
	if !overrides.host {
		if s, ok := h.Host.(string); ok && strings.TrimSpace(s) != "" {
			cfg.host = strings.TrimSpace(s)
		}
	}
	if !overrides.port {
		if p, ok := parseConfigInt64(h.Port); ok && p >= 1 && p <= 65535 {
			cfg.port = int(p)
		}
	}
	if !overrides.allowRemote {
		if on, ok := serverFeatureEnabled(h.AllowRemote); ok {
			cfg.allowRemote = on
		}
	}
}

// applyBundleLimitDefaults copies concurrency and request timeout from config.yaml unless overridden by CLI flags.
func applyBundleLimitDefaults(cfg *resolvedNativeServe, h *engine.AgentHTTPSettings, overrides serveOverrides) {
	if !overrides.maxConcurrency {
		if n, ok := parseConfigInt64(h.MaxConcurrentRequests); ok && n > 0 {
			cfg.maxConcurrency = int(n)
		}
	}
	if !overrides.requestTimeout {
		if secs, ok := parseConfigFloat64(h.RequestTimeoutSeconds); ok && secs > 0 {
			cfg.requestTimeout = time.Duration(secs * float64(time.Second))
		}
	}
}

// parseConfigInt64 converts YAML numeric or numeric-string values to int64.
func parseConfigInt64(raw any) (int64, bool) {
	switch v := raw.(type) {
	case int:
		return int64(v), true
	case int64:
		return v, true
	case float64:
		return int64(v), true
	case string:
		n, err := strconv.ParseInt(strings.TrimSpace(v), 10, 64)
		return n, err == nil
	default:
		return 0, false
	}
}

// parseConfigFloat64 converts YAML numeric or numeric-string values to float64.
func parseConfigFloat64(raw any) (float64, bool) {
	switch v := raw.(type) {
	case int:
		return float64(v), true
	case int64:
		return float64(v), true
	case float64:
		return v, true
	case string:
		f, err := strconv.ParseFloat(strings.TrimSpace(v), 64)
		return f, err == nil
	default:
		return 0, false
	}
}

var nativeGenerationSeq atomic.Uint64

// nextNativeReloadGeneration produces a unique token across restarts and hot reloads for Playground auto-refresh.
func nextNativeReloadGeneration() string {
	seq := nativeGenerationSeq.Add(1)
	return fmt.Sprintf("gen-%d-%d", time.Now().UnixNano(), seq)
}

// applyNativeServePlayground resolves --playground overrides and local-dev defaults, returning PlaygroundFS when active.
func applyNativeServePlayground(doc *agentir.Document, bundle engine.Bundle, options serveOptions) fs.FS {
	// Explicit --playground=true|false CLI flag overrides authored config.yaml and IR settings.
	if options.overrides.playground {
		doc.Runtime.Server.Playground = options.playground
	} else if !hasBundlePlaygroundSetting(bundle) {
		// Default local `harnest serve` to options.playground (true) when config.yaml omits server.playground.enabled.
		doc.Runtime.Server.Playground = options.playground
	}
	// Mount embedded static Playground files only when the Playground surface is enabled.
	if doc.Runtime.Server.Playground {
		return playground.Files
	}
	return nil
}

// hasBundlePlaygroundSetting reports whether config.yaml explicitly sets server.playground.enabled.
func hasBundlePlaygroundSetting(bundle engine.Bundle) bool {
	return bundle.Config.Server != nil &&
		bundle.Config.Server.Playground != nil &&
		bundle.Config.Server.Playground.Enabled != nil
}

// writeNativeServeBanner logs the active listening URL and optional Playground URL to errOut.
func writeNativeServeBanner(errOut io.Writer, agentName, baseURL string, reload, playgroundEnabled bool) {
	modeLabel := "natively"
	// Distinguish development hot-reload generations in the startup status line.
	if reload {
		modeLabel = "natively (reload)"
	}
	// Advertise the canonical v0.5.1 Playground root (/) whenever local Playground UI serving is enabled.
	if playgroundEnabled {
		fmt.Fprintf(errOut, "Serving %s %s at %s (Playground: %s/)\n", agentName, modeLabel, baseURL, baseURL)
		return
	}
	fmt.Fprintf(errOut, "Serving %s %s at %s\n", agentName, modeLabel, baseURL)
}

// serverLogger writes background failures to the terminal, because no response ever reports them.
func serverLogger(out io.Writer) *slog.Logger {
	return slog.New(slog.NewTextHandler(out, &slog.HandlerOptions{Level: slog.LevelWarn}))
}

// serveNativeBundle compiles the native IR bundle and runs goruntime's HTTP/SSE server directly in-process.
func (a *application) serveNativeBundle(command *cobra.Command, bundle engine.Bundle, options serveOptions) error {
	cfg := resolveNativeServeSettings(bundle, options)
	// Enforce loopback guard unless --allow-remote or server.http.allowRemote explicitly permits remote binds.
	if !cfg.allowRemote && !isLoopbackHost(cfg.host) {
		return fmt.Errorf("non-loopback bind host %q requires --allow-remote (server has no built-in auth)", cfg.host)
	}
	artifact, cleanup, err := compiledArtifactDirectory(options.output, bundle.Config.Metadata.Name, "harnest-native-serve-")
	// Abort before compilation if the temporary or explicit artifact directory cannot be created.
	if err != nil {
		return err
	}
	defer cleanup()

	doc, err := a.compileNativeBundleDirectoryWithPacks(command, bundle, artifact, "", options.packs)
	// Surface IR or compiled-unit build errors before binding a network socket.
	if err != nil {
		return err
	}
	return a.serveCompiledNativeDocument(command, bundle, doc, artifact, cfg, options)
}

// serveCompiledNativeDocument builds goruntime with local Playground/generation options and serves HTTP/HTTPS.
func (a *application) serveCompiledNativeDocument(
	command *cobra.Command,
	bundle engine.Bundle,
	doc *agentir.Document,
	artifact string,
	cfg resolvedNativeServe,
	options serveOptions,
) error {
	applyBundleEnvDefaults(bundle.Config.Spec.Environment)
	tlsCfg, err := httpserver.BuildTLSConfig(doc.Runtime.Server.TLS)
	// Fail closed if configured TLS certificates or CA bundles cannot be loaded.
	if err != nil {
		return err
	}
	playgroundFS := applyNativeServePlayground(doc, bundle, options)
	rtHolder := &nativeRuntimeHolder{}
	buildOpts := goruntime.BuildOptions{
		Logger:           serverLogger(command.ErrOrStderr()),
		MaxConcurrency:   cfg.maxConcurrency,
		MaxBodyBytes:     cfg.maxRequestBytes,
		RequestTimeout:   cfg.requestTimeout,
		AllowRemote:      cfg.allowRemote,
		PlaygroundFS:     playgroundFS,
		CustomRoutes:     a.buildNativePlaygroundRoutes(bundle, doc, false, rtHolder),
		ReloadGeneration: nextNativeReloadGeneration(),
		// The compiled artifact is temporary; stored data belongs to the project.
		StateDir: bundle.Directory,
	}
	rt, err := buildNativeRuntimeWithGoApp(command.Context(), doc, artifact, buildOpts)
	// Abort before opening the TCP listener if runtime wiring fails.
	if err != nil {
		return err
	}
	rtHolder.set(rt)
	defer rt.Close()

	ln, err := net.Listen("tcp", net.JoinHostPort(cfg.host, strconv.Itoa(cfg.port)))
	// Surface port bind conflicts clearly to the operator.
	if err != nil {
		return err
	}
	defer ln.Close()
	baseURL := fmt.Sprintf("%s://%s", urlScheme(tlsCfg != nil), ln.Addr().String())
	writeNativeServeBanner(command.ErrOrStderr(), doc.Metadata.Name, baseURL, false, doc.Runtime.Server.Playground)
	rt.WriteFeatureStatus(command.ErrOrStderr())
	handler := wrapNativeServeMiddleware(rt.Handler, cfg.requestTimeout, cfg.maxRequestBytes)
	return serveNativeHTTP(command, ln, handler, tlsCfg)
}

// wrapNativeServeMiddleware enforces maxRequestBytes and non-streaming requestTimeout without cutting off SSE streams.
func wrapNativeServeMiddleware(next http.Handler, requestTimeout time.Duration, maxRequestBytes int64) http.Handler {
	if requestTimeout <= 0 && maxRequestBytes <= 0 {
		return next
	}
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		// Reject known-length oversized bodies immediately with 413 Payload Too Large.
		if maxRequestBytes > 0 && r.ContentLength > maxRequestBytes {
			writePayloadTooLargeJSON(w)
			return
		}
		if maxRequestBytes > 0 && r.Body != nil {
			r.Body = http.MaxBytesReader(w, r.Body, maxRequestBytes)
		}
		if requestTimeout > 0 && !isStreamingServeRequest(r) {
			rctx, cancel := context.WithTimeout(r.Context(), requestTimeout)
			defer cancel()
			r = r.WithContext(rctx)
		}
		next.ServeHTTP(w, r)
	})
}

// writePayloadTooLargeJSON writes a canonical HTTP 413 JSON error envelope matching the wire contract.
func writePayloadTooLargeJSON(w http.ResponseWriter) {
	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(http.StatusRequestEntityTooLarge)
	_, _ = io.WriteString(w, `{"detail":"Request body too large"}`)
}

// isStreamingServeRequest identifies SSE, WebSocket, and live routes exempt from non-streaming deadlines.
func isStreamingServeRequest(r *http.Request) bool {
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

// serveNativeHTTP runs net/http on ln with optional TLS and fixed ReadHeaderTimeout until ctx is canceled.
func serveNativeHTTP(command *cobra.Command, ln net.Listener, handler http.Handler, tlsCfg *tls.Config) error {
	srv := &http.Server{
		Handler:           handler,
		ReadHeaderTimeout: nativeHTTPReadHeaderTimeout,
		TLSConfig:         tlsCfg,
	}
	errCh := make(chan error, 1)
	go func() {
		// Use ServeTLS when a TLSConfig is configured so certificates are enforced on the listener.
		if tlsCfg != nil {
			errCh <- srv.ServeTLS(ln, "", "")
			return
		}
		errCh <- srv.Serve(ln)
	}()
	select {
	case <-command.Context().Done():
		shutCtx, cancel := context.WithTimeout(context.Background(), 3*time.Second)
		defer cancel()
		if err := srv.Shutdown(shutCtx); err != nil {
			_ = srv.Close()
		}
		return nil
	case err := <-errCh:
		if errors.Is(err, http.ErrServerClosed) {
			return nil
		}
		return err
	}
}

// runNativeBundle compiles IR and runs one native Go turn locally without spawning a Python server.
func (a *application) runNativeBundle(command *cobra.Command, bundle engine.Bundle, message string, options runOptions) error {
	artifact, cleanup, err := compiledArtifactDirectory("", bundle.Config.Metadata.Name, "harnest-native-run-")
	if err != nil {
		return err
	}
	defer cleanup()

	doc, err := a.compileNativeBundleDirectoryWithPacks(command, bundle, artifact, "", options.packs)
	if err != nil {
		return err
	}
	applyBundleEnvDefaults(bundle.Config.Spec.Environment)
	rt, err := buildNativeRuntimeWithGoApp(command.Context(), doc, artifact, goruntime.BuildOptions{StateDir: bundle.Directory})
	if err != nil {
		return err
	}
	defer rt.Close()

	emit := nativeCLIRunEmitter(options.output, command.OutOrStdout())
	res, err := rt.Entrypoint.Run(command.Context(), contract.RunRequest{
		RunID:     fmt.Sprintf("run_%d", time.Now().UnixNano()),
		SessionID: options.session,
		Input:     message,
	}, emit)
	if err != nil {
		return err
	}
	return writeNativeCLIRunResult(options.output, res, command.OutOrStdout())
}

// applyBundleEnvDefaults applies safe default environment settings from config.yaml without overriding OS env vars.
func applyBundleEnvDefaults(defaults map[string]string) {
	for k, v := range defaults {
		if _, exists := os.LookupEnv(k); !exists && allowedNativeEnvDefault(k) {
			_ = os.Setenv(k, v)
		}
	}
}

// allowedNativeEnvDefault reserves interpreter isolation variables from agent config overrides.
func allowedNativeEnvDefault(key string) bool {
	upper := strings.ToUpper(key)
	return upper != "PATH" && upper != "VIRTUAL_ENV" && !strings.HasPrefix(upper, "PYTHON")
}

// nativeCLIRunEmitter streams NDJSON events to out when requested by --output ndjson.
func nativeCLIRunEmitter(format string, out io.Writer) contract.EmitFunc {
	if format != "ndjson" {
		return nil
	}
	return func(ev contract.StreamEvent) {
		if raw, err := json.Marshal(ev); err == nil {
			_, _ = fmt.Fprintf(out, "%s\n", raw)
		}
	}
}

// writeNativeCLIRunResult prints run output in text, json, or ndjson format and propagates failures.
func writeNativeCLIRunResult(format string, res contract.RunResult, out io.Writer) error {
	if format == "json" || format == "ndjson" {
		raw, err := json.Marshal(res)
		if err != nil {
			return err
		}
		_, _ = fmt.Fprintf(out, "%s\n", raw)
	} else if res.Text != "" {
		_, _ = fmt.Fprintln(out, res.Text)
	}
	if res.Status == contract.StatusFailed {
		return fmt.Errorf("%s", res.ErrorMessage)
	}
	return nil
}

// applyGoAppLauncherCapabilities enables optional runtime subsystems required by programmatic Go App registrations.
func applyGoAppLauncherCapabilities(plan agentlauncher.Plan, artifact string) {
	// Guard against nil capability plans.
	if plan == nil {
		return
	}
	meta, ok, err := goappbridge.LoadMetadata(artifact)
	// Leave the static IR plan unchanged when no Go App metadata sidecar exists.
	if err != nil || !ok || meta == nil {
		return
	}
	// Link the progressive-disclosure skills subsystem when Go code registered dynamic SkillSources.
	if len(meta.Capabilities.SkillSources) > 0 {
		plan["Skills"] = true
	}
	// Link the sandbox subsystem when Go code registered custom SandboxProviders.
	if len(meta.Capabilities.SandboxProviders) > 0 {
		plan["Sandboxes"] = true
	}
}
