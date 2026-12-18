// Implements Go-native IR compilation, self-contained executable bundling, serve, and run in the CLI.
package main

import (
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"os"
	"path/filepath"
	"runtime"
	"strconv"
	"strings"
	"time"

	"github.com/spf13/cobra"
	"harnest.dev/harnest/engine"
	"harnest.dev/harnest/internal/agentir"
	"harnest.dev/harnest/internal/agentpack"
	"harnest.dev/harnest/internal/goruntime"
	"harnest.dev/harnest/internal/goruntime/contract"
)

const nativeFrameworkName = "harnest"

// isNativeGoBundle reports whether the bundle targets Harnest's native Go runtime loop.
func isNativeGoBundle(bundle engine.Bundle) bool {
	return bundle.Config.Spec.Framework.EffectiveName() == nativeFrameworkName
}

// compileNativeBundleDirectory emits agent-ir.json and runtime assets into output without downloading CPython.
func (a *application) compileNativeBundleDirectory(
	command *cobra.Command,
	bundle engine.Bundle,
	output string,
	entrypoint string,
	embedPython bool,
) (*agentir.Document, error) {
	if err := os.MkdirAll(output, 0755); err != nil {
		return nil, err
	}
	irPath := filepath.Join(output, "agent-ir.json")
	doc, err := a.emitBundleIR(command, bundle, irPath, entrypoint)
	if err != nil {
		return nil, err
	}
	// Copy authoring assets (skills, units, tools, instructions) and stdlib Python worker if needed.
	if err := copyNativeAssets(bundle.Directory, output); err != nil {
		return nil, err
	}
	if err := applyPackagingAndCopySDK(doc, irPath, output, embedPython); err != nil {
		return nil, err
	}
	return doc, nil
}

// emitBundleIR lowers either a zero-Python agent.yaml or a Python agent module into a validated IR Document.
func (a *application) emitBundleIR(command *cobra.Command, bundle engine.Bundle, irPath, entrypoint string) (*agentir.Document, error) {
	entry := resolveEntrypointValue(bundle, entrypoint)
	// Load declarative agent.yaml directly in Go without launching Python when applicable.
	if yamlPath, ok := resolveDeclarativeYAMLPath(bundle.Directory, entry); ok {
		doc, err := agentir.LoadAgentYAML(yamlPath)
		if err != nil {
			return nil, err
		}
		return doc, writeIRFile(doc, irPath)
	}
	if err := a.runPythonIREmit(command, bundle, irPath, entry); err != nil {
		return nil, err
	}
	doc, err := agentir.LoadFile(irPath)
	if err != nil {
		return nil, err
	}
	// Verify graph, tool, and external-loop invariants before packaging.
	if err := doc.ValidateDeep(); err != nil {
		return nil, err
	}
	return doc, nil
}

// resolveEntrypointValue prefers an explicit CLI entrypoint override over config.yaml.
func resolveEntrypointValue(bundle engine.Bundle, explicit string) string {
	if strings.TrimSpace(explicit) != "" {
		return explicit
	}
	if strings.TrimSpace(bundle.Config.Spec.Entrypoint) != "" {
		return bundle.Config.Spec.Entrypoint
	}
	return "agent:root_agent"
}

// resolveDeclarativeYAMLPath returns an on-disk agent YAML file when zero-Python authoring is used.
func resolveDeclarativeYAMLPath(bundleDir, entry string) (string, bool) {
	lower := strings.ToLower(strings.TrimSpace(entry))
	if strings.HasSuffix(lower, ".yaml") || strings.HasSuffix(lower, ".yml") {
		candidate := filepath.Join(bundleDir, entry)
		if info, err := os.Stat(candidate); err == nil && !info.IsDir() {
			return candidate, true
		}
	}
	agentYAML := filepath.Join(bundleDir, "agent.yaml")
	if info, err := os.Stat(agentYAML); err == nil && !info.IsDir() && !fileExists(filepath.Join(bundleDir, "agent.py")) {
		return agentYAML, true
	}
	return "", false
}

// fileExists reports whether path exists as a non-directory file.
func fileExists(path string) bool {
	info, err := os.Stat(path)
	return err == nil && !info.IsDir()
}

// runPythonIREmit invokes local host Python (without downloading CPython) to emit agent-ir.json.
func (a *application) runPythonIREmit(command *cobra.Command, bundle engine.Bundle, irPath, entry string) error {
	python, release, err := a.resolveHostIRPython(command, bundle)
	if err != nil {
		return err
	}
	defer release()

	args := []string{"-m", "harnest.ir_emit", bundle.Directory, "--output", irPath, "--entrypoint", entry}
	process := a.system.commandContext(command.Context(), python, args...)
	process.Env = nativeCompileEnv(a, bundle)
	return runCommand(process, command.InOrStdin(), io.Discard, command.ErrOrStderr())
}

// resolveHostIRPython finds a usable local Python interpreter before falling back to managed agent environments.
func (a *application) resolveHostIRPython(command *cobra.Command, bundle engine.Bundle) (string, func(), error) {
	if p := findLocalHostPython(a, bundle.Directory); p != "" {
		return p, func() {}, nil
	}
	selection, err := a.agentPython(command, bundle, compileEnvironmentProfile)
	if err != nil {
		return "", func() {}, err
	}
	return selection.Executable, selection.releaseLease, nil
}

// findLocalHostPython checks explicit overrides, project .venv, and system PATH Python.
func findLocalHostPython(a *application, bundleDir string) string {
	candidates := []string{
		strings.TrimSpace(a.pythonFlag),
		strings.TrimSpace(a.system.getenv("HARNEST_PYTHON")),
		filepath.Join(bundleDir, ".venv", "bin", "python"),
		filepath.Join(bundleDir, ".venv", "bin", "python3"),
	}
	for _, c := range candidates {
		if c != "" && fileExists(c) {
			return c
		}
	}
	return lookupSystemHostPython(a)
}

// lookupSystemHostPython finds python3 or python on PATH when local virtualenvs are absent.
func lookupSystemHostPython(a *application) string {
	for _, name := range []string{"python3", "python"} {
		if p, err := a.system.lookPath(name); err == nil && p != "" {
			return p
		}
	}
	return ""
}

// nativeCompileEnv configures Python subprocess environment with source checkout PYTHONPATH when available.
func nativeCompileEnv(a *application, bundle engine.Bundle) []string {
	env := a.packSubprocessEnv(configuredEnvironment(bundle))
	root := sourceCheckoutRoot()
	// Add checkout src/ only if not already running against an installed wheel.
	if root != "" {
		srcDir := filepath.Join(root, "src")
		if info, err := os.Stat(srcDir); err == nil && info.IsDir() {
			env = appendPythonPath(env, srcDir)
		}
	}
	return env
}

// appendPythonPath prepends dir to PYTHONPATH in env cleanly without dropping existing entries.
func appendPythonPath(env []string, dir string) []string {
	for i, entry := range env {
		if strings.HasPrefix(entry, "PYTHONPATH=") {
			existing := strings.TrimPrefix(entry, "PYTHONPATH=")
			env[i] = "PYTHONPATH=" + dir + string(os.PathListSeparator) + existing
			return env
		}
	}
	return append(env, "PYTHONPATH="+dir)
}

// applyPackagingAndCopySDK updates packaging metadata on disk and bundles stdlib sdk/python/unit when Python is required.
func applyPackagingAndCopySDK(doc *agentir.Document, irPath, output string, embedPython bool) error {
	// Switch host packaging to embedded only when --embed-python was requested and Python is required.
	if embedPython && doc.Runtime.Python.Required {
		doc.Runtime.Python.Packaging = "embedded"
		if err := writeIRFile(doc, irPath); err != nil {
			return err
		}
	}
	if !doc.Runtime.Python.Required {
		return nil
	}
	sdkSrc := locateUnitSDKSource(output)
	if sdkSrc == "" {
		return nil
	}
	return copyTreeFiltered(sdkSrc, filepath.Join(output, "sdk", "python", "unit"))
}

// writeIRFile computes a deterministic IR digest and writes formatted agent-ir.json to disk.
func writeIRFile(doc *agentir.Document, irPath string) error {
	raw, err := json.MarshalIndent(doc, "", "  ")
	if err != nil {
		return err
	}
	sum := sha256.Sum256(raw)
	doc.Digest = "sha256:" + hex.EncodeToString(sum[:])
	withDigest, err := json.MarshalIndent(doc, "", "  ")
	if err != nil {
		return err
	}
	return os.WriteFile(irPath, append(withDigest, '\n'), 0644)
}

// locateUnitSDKSource finds the repo's stdlib sdk/python/unit folder for self-contained native bundles.
func locateUnitSDKSource(bundleOut string) string {
	candidates := []string{}
	if root := sourceCheckoutRoot(); root != "" {
		candidates = append(candidates, filepath.Join(root, "sdk", "python", "unit"))
	}
	candidates = append(candidates, filepath.Join(bundleOut, "sdk", "python", "unit"))
	for _, c := range candidates {
		if fileExists(filepath.Join(c, "__main__.py")) {
			return c
		}
	}
	return ""
}

// sourceCheckoutRoot locates the repository root when running from a source build or tests.
func sourceCheckoutRoot() string {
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

// copyNativeAssets copies authored tools, skills, WASM modules, instructions, and graphs into output.
func copyNativeAssets(srcDir, dstDir string) error {
	absSrc, _ := filepath.Abs(srcDir)
	absDst, _ := filepath.Abs(dstDir)
	// Skip recursive self-copy if compiling in place.
	if absSrc == absDst {
		return nil
	}
	return copyTreeFiltered(srcDir, dstDir)
}

// copyTreeFiltered recursively copies regular runtime files while excluding hidden dirs, caches, and virtualenvs.
func copyTreeFiltered(srcDir, dstDir string) error {
	return filepath.WalkDir(srcDir, func(path string, entry os.DirEntry, walkErr error) error {
		if walkErr != nil {
			return walkErr
		}
		rel, err := filepath.Rel(srcDir, path)
		if err != nil || rel == "." {
			return err
		}
		if shouldSkipCopyEntry(entry.Name(), entry.IsDir()) {
			if entry.IsDir() {
				return filepath.SkipDir
			}
			return nil
		}
		target := filepath.Join(dstDir, rel)
		if entry.IsDir() {
			return os.MkdirAll(target, 0755)
		}
		return copySingleFile(path, target, entry)
	})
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
	if err := os.MkdirAll(filepath.Dir(dst), 0755); err != nil {
		return err
	}
	in, err := os.Open(src)
	if err != nil {
		return err
	}
	defer in.Close()
	out, err := os.OpenFile(dst, os.O_CREATE|os.O_TRUNC|os.O_WRONLY, info.Mode().Perm()&0777)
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
	if runtime.GOOS == "windows" && !strings.EqualFold(filepath.Ext(output), ".exe") {
		return fmt.Errorf("Windows executable output must end in .exe")
	}
	if err := validateAgentBuildOutput(bundle, output); err != nil {
		return err
	}
	temporary, err := os.MkdirTemp("", "harnest-native-build-*")
	if err != nil {
		return err
	}
	defer os.RemoveAll(temporary)

	artifact := filepath.Join(temporary, "agent")
	doc, err := a.compileNativeBundleDirectory(command, bundle, artifact, entrypoint, options.embedPython)
	if err != nil {
		return err
	}
	runtimeDir, err := a.stageOptionalEmbeddedPython(command, temporary, doc, options)
	if err != nil {
		return err
	}
	return a.writeAndSignNativeBinary(command, output, artifact, runtimeDir, doc, bundle.Config.Spec.Environment)
}

// stageOptionalEmbeddedPython bundles standalone CPython only when --embed-python is set and Python is required.
func (a *application) stageOptionalEmbeddedPython(
	command *cobra.Command,
	temporary string,
	doc *agentir.Document,
	options executableOptions,
) (string, error) {
	if !options.embedPython || !doc.Runtime.Python.Required {
		return "", nil
	}
	staging := filepath.Join(temporary, "py-stage")
	if err := os.MkdirAll(staging, 0755); err != nil {
		return "", err
	}
	uv, cleanupUV, err := a.optionalPackUV(options.python)
	if err != nil {
		return "", err
	}
	defer cleanupUV()
	payload, _, err := a.packInterpreter(command, uv, staging, resolvePythonMinor(doc.Runtime.Python.Version), options.python)
	if err != nil {
		return "", err
	}
	runtimeDir := filepath.Join(temporary, "runtime")
	if err := copyTreeFiltered(payload.Base, filepath.Join(runtimeDir, "python")); err != nil {
		return "", err
	}
	return runtimeDir, nil
}

// optionalPackUV locates uv only when neither --python-root nor --python-archive supplies CPython offline.
func (a *application) optionalPackUV(python packPythonOptions) (string, func(), error) {
	resolved := resolvePackPythonOptions(python, a.system.getenv)
	if resolved.root != "" || resolved.archive != "" {
		return "", func() {}, nil
	}
	return a.packUV()
}

// resolvePythonMinor returns a normalized Python minor version string, defaulting to 3.12.
func resolvePythonMinor(version *string) string {
	if version != nil && strings.TrimSpace(*version) != "" {
		return strings.TrimSpace(*version)
	}
	return "3.12"
}

// writeAndSignNativeBinary attaches agent-ir assets behind the native launcher, signs it, and writes its build report.
func (a *application) writeAndSignNativeBinary(
	command *cobra.Command,
	output, artifact, runtimeDir string,
	doc *agentir.Document,
	environment map[string]string,
) error {
	launcher, err := loadAgentLauncher(command)
	if err != nil {
		return err
	}
	if err := agentpack.WriteNativeExecutable(output, launcher, artifact, runtimeDir, doc.Digest, environment); err != nil {
		return err
	}
	if err := signAgentExecutable(command, a, output); err != nil {
		return err
	}
	if err := writeNativeBuildReport(output, doc, runtimeDir != ""); err != nil {
		return err
	}
	fmt.Fprintf(command.OutOrStdout(), "Native agent executable: %s\nPackaging: %s (python required: %t)\nReport: %s.build-report.json\n",
		output, doc.Runtime.Python.Packaging, doc.Runtime.Python.Required, output)
	return nil
}

// writeNativeBuildReport records native runtime capabilities and Python packaging beside the built binary.
func writeNativeBuildReport(output string, doc *agentir.Document, embeddedPython bool) error {
	info, err := os.Stat(output)
	var size int64
	if err == nil {
		size = info.Size()
	}
	report := map[string]any{
		"format":         "native_go",
		"apiVersion":     doc.APIVersion,
		"digest":         doc.Digest,
		"pythonRequired": doc.Runtime.Python.Required,
		"packaging":      doc.Runtime.Python.Packaging,
		"embeddedPython": embeddedPython,
		"binaryBytes":    size,
	}
	raw, err := json.MarshalIndent(report, "", "  ")
	if err != nil {
		return err
	}
	return os.WriteFile(output+".build-report.json", append(raw, '\n'), 0644)
}

// serveNativeBundle compiles the native IR bundle and runs goruntime's HTTP/SSE server directly in-process.
func (a *application) serveNativeBundle(command *cobra.Command, bundle engine.Bundle, options serveOptions) error {
	artifact, cleanup, err := compiledArtifactDirectory(options.output, bundle.Config.Metadata.Name, "harnest-native-serve-")
	if err != nil {
		return err
	}
	defer cleanup()

	doc, err := a.compileNativeBundleDirectory(command, bundle, artifact, "", false)
	if err != nil {
		return err
	}
	applyBundleEnvDefaults(bundle.Config.Spec.Environment)
	rt, err := goruntime.BuildFull(command.Context(), doc, artifact, goruntime.BuildOptions{
		MaxConcurrency: options.maxConcurrency,
	})
	if err != nil {
		return err
	}
	defer rt.Close()

	ln, err := net.Listen("tcp", net.JoinHostPort(options.host, strconv.Itoa(options.port)))
	if err != nil {
		return err
	}
	defer ln.Close()
	fmt.Fprintf(command.ErrOrStderr(), "Serving %s natively at http://%s\n", doc.Metadata.Name, ln.Addr().String())
	return serveNativeHTTP(command, ln, rt.Handler, options.requestTimeout)
}

// serveNativeHTTP runs net/http on ln until the CLI command context is canceled.
func serveNativeHTTP(command *cobra.Command, ln net.Listener, handler http.Handler, requestTimeoutSeconds float64) error {
	srv := &http.Server{Handler: handler}
	if requestTimeoutSeconds > 0 {
		srv.ReadHeaderTimeout = time.Duration(requestTimeoutSeconds * float64(time.Second))
	}
	errCh := make(chan error, 1)
	go func() { errCh <- srv.Serve(ln) }()
	select {
	case <-command.Context().Done():
		_ = srv.Close()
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

	doc, err := a.compileNativeBundleDirectory(command, bundle, artifact, "", false)
	if err != nil {
		return err
	}
	applyBundleEnvDefaults(bundle.Config.Spec.Environment)
	rt, err := goruntime.BuildFull(command.Context(), doc, artifact, goruntime.BuildOptions{})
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

// applyBundleEnvDefaults applies default environment settings from config.yaml without overriding OS env vars.
func applyBundleEnvDefaults(defaults map[string]string) {
	for k, v := range defaults {
		if _, exists := os.LookupEnv(k); !exists {
			_ = os.Setenv(k, v)
		}
	}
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
