// Compiles Go-authored Harnest bundles (agent.go, lifecycle/*.go, extensions/*/extension.go) into .harnest/bin/agent-app and emits IR.
package main

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"sort"
	"strings"

	sdkgo "github.com/usefused/harnest/sdk/go"
	"gopkg.in/yaml.v3"
	"harnest.dev/harnest/cmd/harnest-agent/goappbridge"
	"harnest.dev/harnest/engine"
	"harnest.dev/harnest/internal/agentir"
	"harnest.dev/harnest/internal/goruntime"
)

const goAppGeneratedMainDir = "_harnest_app_main"

var goMainFuncPattern = regexp.MustCompile(`(?m)^func\s+main\s*\(`)

// buildNativeRuntimeWithGoApp attaches any compiled .harnest/go-app.json sidecar before calling goruntime.BuildFull.
func buildNativeRuntimeWithGoApp(
	ctx context.Context,
	doc *agentir.Document,
	artifact string,
	opts goruntime.BuildOptions,
) (*goruntime.WiredRuntime, error) {
	return goappbridge.BuildRuntime(ctx, doc, artifact, opts)
}

// hasNativeGoApp reports whether bundleDir contains root Go agent files, lifecycle/*.go hooks, or Go extensions.
func hasNativeGoApp(bundleDir string) bool {
	// Detect root agent.go or custom root Go entrypoint files.
	if hasPublicGoFilesInDir(bundleDir) {
		return true
	}
	// Detect Go lifecycle hook packages under lifecycle/*.go.
	if hasPublicGoFilesInDir(filepath.Join(bundleDir, "lifecycle")) {
		return true
	}
	return len(discoverGoExtensionNames(bundleDir)) > 0
}

// hasPublicGoFilesInDir reports whether dir directly contains at least one public non-test .go source file.
func hasPublicGoFilesInDir(dir string) bool {
	entries, err := os.ReadDir(dir)
	// Treat missing or unreadable directories as having no Go files.
	if err != nil {
		return false
	}
	for _, entry := range entries {
		// Match regular public non-test .go files while ignoring symlinks and _example files.
		if isPublicGoSourceEntry(entry) {
			return true
		}
	}
	return false
}

// isPublicGoSourceEntry reports whether entry is a non-symlink public non-test .go file.
func isPublicGoSourceEntry(entry os.DirEntry) bool {
	// Reject directories and symlinks so bundle scans stay strictly contained.
	if entry.IsDir() || entry.Type()&os.ModeSymlink != 0 {
		return false
	}
	name := entry.Name()
	return isPublicUnitFilename(name) && strings.HasSuffix(name, ".go") && !strings.HasSuffix(name, "_test.go")
}

// discoverGoExtensionNames lists public extension folder names under extensions/<name>/ that contain extension.go.
func discoverGoExtensionNames(bundleDir string) []string {
	extRoot := filepath.Join(bundleDir, "extensions")
	entries, err := os.ReadDir(extRoot)
	// Return empty slice when the bundle has no extensions/ folder.
	if err != nil {
		return nil
	}
	var names []string
	for _, entry := range entries {
		// Ignore non-directories, dotfiles, and underscore-prefixed _example folders.
		if !entry.IsDir() || !isPublicUnitFilename(entry.Name()) {
			continue
		}
		if fileExists(filepath.Join(extRoot, entry.Name(), "extension.go")) {
			names = append(names, entry.Name())
		}
	}
	sort.Strings(names)
	return names
}

type goAppRootSpec struct {
	hasRoot bool
	symbol  string
	pkgName string
	hasMain bool
}

// resolveGoAppRootSpec validates any root Go module:symbol entrypoint or returns hasRoot=false for hook/extension-only bundles.
func resolveGoAppRootSpec(bundleDir, entry string, hasExplicit bool) (goAppRootSpec, error) {
	// Allow bundles whose root is declarative, Python, or TypeScript and whose Go code only adds hooks, units, or extensions.
	if nativeRootLanguage(bundleDir, entry, hasExplicit) != "go" {
		return goAppRootSpec{}, nil
	}
	mod, sym, err := parseGoRootEntrypoint(entry, hasExplicit)
	// Reject malformed module:Symbol entrypoints early.
	if err != nil {
		return goAppRootSpec{}, err
	}
	pkgName, err := readGoEntrypointPackage(bundleDir, mod)
	// Propagate missing file or missing package declaration errors.
	if err != nil {
		return goAppRootSpec{}, err
	}
	return goAppRootSpec{
		hasRoot: true,
		symbol:  sym,
		pkgName: pkgName,
		hasMain: pkgName == "main" && hasRootMainFunc(bundleDir),
	}, nil
}

// nativeRootLanguage names the language owning the root agent (go, python, node), or "" for a declarative root.
// Lifecycle files in any other language only add hooks to that root.
func nativeRootLanguage(bundleDir, entry string, hasExplicit bool) string {
	// Without an entrypoint, root Go sources win, matching the established lookup order.
	if !hasExplicit && hasPublicGoFilesInDir(bundleDir) {
		return "go"
	}
	// An explicit module selects the file that exists; Go is checked first because all languages may share the name "agent".
	if hasExplicit && goEntrypointFileExists(bundleDir, entry) {
		return "go"
	}
	if isPythonRootEntrypoint(bundleDir, entry, hasExplicit) {
		return "python"
	}
	if resolveNodeAppEntry(bundleDir, entry, hasExplicit) != "" {
		return "node"
	}
	// Report an unresolvable explicit entrypoint through the Go loader instead of silently ignoring it.
	if hasExplicit {
		return "go"
	}
	return ""
}

// goEntrypointFileExists reports whether an explicit module:Symbol entrypoint resolves to a Go source file.
func goEntrypointFileExists(bundleDir, entry string) bool {
	mod, _, _ := strings.Cut(strings.TrimSpace(entry), ":")
	// A blank module would otherwise probe for a file named ".go".
	if strings.TrimSpace(mod) == "" {
		return false
	}
	return fileExists(filepath.Join(bundleDir, filepath.FromSlash(strings.ReplaceAll(strings.TrimSpace(mod), ".", "/"))+".go"))
}

// parseGoRootEntrypoint normalizes entry (defaulting to agent:RootAgent) and splits module:Symbol.
func parseGoRootEntrypoint(entry string, hasExplicit bool) (string, string, error) {
	targetEntry := normalizeGoEntrypointText(entry, hasExplicit)
	mod, sym, ok := strings.Cut(targetEntry, ":")
	mod, sym = strings.TrimSpace(mod), strings.TrimSpace(sym)
	// Require non-empty module and symbol identifiers separated by ':'.
	if !ok || mod == "" || sym == "" {
		return "", "", fmt.Errorf("Go entrypoint %q must use module:Symbol syntax (e.g. agent:RootAgent)", targetEntry)
	}
	return mod, sym, nil
}

// normalizeGoEntrypointText defaults omitted or Python-default entrypoints to agent:RootAgent.
func normalizeGoEntrypointText(entry string, hasExplicit bool) string {
	trimmed := strings.TrimSpace(entry)
	// Default Go root entrypoints to agent:RootAgent when omitted in config.yaml.
	if !hasExplicit || trimmed == "" || trimmed == "agent:root_agent" {
		return "agent:RootAgent"
	}
	return trimmed
}

// readGoEntrypointPackage reads the Go file corresponding to mod in bundleDir and extracts its package name.
func readGoEntrypointPackage(bundleDir, mod string) (string, error) {
	goFile := filepath.Join(bundleDir, filepath.FromSlash(strings.ReplaceAll(mod, ".", "/"))+".go")
	raw, err := os.ReadFile(goFile)
	// Surface missing Go root entrypoint files clearly.
	if err != nil {
		return "", fmt.Errorf("read Go entrypoint %s: %w", goFile, err)
	}
	pkgMatch := goPackageLinePattern.FindStringSubmatch(string(raw))
	// Reject Go files without a valid package declaration.
	if len(pkgMatch) < 2 {
		return "", fmt.Errorf("%s has no package declaration", goFile)
	}
	return pkgMatch[1], nil
}

// hasRootMainFunc reports whether any public root .go file in bundleDir already defines `func main(`.
func hasRootMainFunc(bundleDir string) bool {
	entries, err := os.ReadDir(bundleDir)
	if err != nil {
		return false
	}
	for _, entry := range entries {
		if !isPublicGoSourceEntry(entry) {
			continue
		}
		raw, err := os.ReadFile(filepath.Join(bundleDir, entry.Name()))
		if err == nil && goMainFuncPattern.Match(raw) {
			return true
		}
	}
	return false
}

// compileAndEmitNativeGoApp builds .harnest/bin/agent-app, runs --emit-ir, merges declarative resources, and writes go-app.json.
func (a *application) compileAndEmitNativeGoApp(
	ctx context.Context,
	bundle engine.Bundle,
	output, entry string,
	hasExplicit bool,
) (*agentir.Document, error) {
	rootSpec, err := resolveGoAppRootSpec(bundle.Directory, entry, hasExplicit)
	// Reject invalid root module:Symbol entrypoints before staging build directories.
	if err != nil {
		return nil, err
	}
	folderUnits, err := discoverScopedGoFolderUnits(bundle.Directory, bundle.Config.Spec.Units)
	// Reject malformed Go folder unit files before invoking the compiler.
	if err != nil {
		return nil, err
	}
	resolvedOutput, err := canonicalizeOutputPath(output)
	// Canonicalize output before joining .harnest/bin/agent-app so `go build -o` in a temp dir never writes a relative binary.
	if err != nil {
		return nil, err
	}
	output = resolvedOutput
	binRel := goappbridge.DefaultBinaryRelPath()
	binAbs := filepath.Join(output, filepath.FromSlash(binRel))
	if err := a.provideGoApp(ctx, bundle, output, binAbs, rootSpec, folderUnits); err != nil {
		return nil, err
	}
	manifest, err := runGoAppEmitIR(ctx, a, bundle, binAbs)
	// Propagate --emit-ir execution or JSON parse failures.
	if err != nil {
		return nil, err
	}
	doc, err := mergeEmittedGoAppManifest(bundle, rootSpec.hasRoot, manifest, folderUnits)
	// Abort if merged IR synthesis fails.
	if err != nil {
		return nil, err
	}
	err = goappbridge.WriteMetadata(output, goappbridge.Metadata{
		Binary:       binRel,
		Capabilities: manifest.Capabilities,
	})
	return doc, err
}

// provideGoApp writes the Go app program into the output, from source unless a company CLI already contains it.
func (a *application) provideGoApp(
	ctx context.Context, bundle engine.Bundle, output, binAbs string, rootSpec goAppRootSpec, folderUnits []scopedGoFolderUnit,
) error {
	prebuilt, err := a.prebuiltGoApp(bundle)
	if err != nil {
		return err
	}
	if prebuilt != "" {
		return copyRegularFile(prebuilt, binAbs, 0o755)
	}
	goBin, err := exec.LookPath("go")
	// Provide actionable toolchain guidance when `go` is absent on PATH.
	if err != nil {
		return fmt.Errorf("this agent contains Go code, which needs the Go toolchain (go 1.22 or newer) on PATH")
	}
	// Exclude any nested output directory from the sources.
	skipDir := nestedBundleOutputDir(evalSymlinksOrAbs(bundle.Directory), output)
	return buildStagedGoAppBinary(ctx, goBin, bundle.Directory, binAbs, skipDir, rootSpec, folderUnits)
}

// nestedBundleOutputDir returns the canonical nested output path when output lies strictly inside realBundle.
func nestedBundleOutputDir(realBundle, output string) string {
	resolved, err := canonicalizeOutputPath(output)
	// Ignore unresolvable or root-equal paths so root Go sources remain visible.
	if err != nil || resolved == realBundle {
		return ""
	}
	// Exclude the output tree when compiling into a subdirectory of the agent root (such as ./dist).
	if pathWithinDirectory(realBundle, resolved) {
		return resolved
	}
	return ""
}

// buildStagedGoAppBinary stages user Go code + embedded SDK in a clean temp workspace and compiles binAbs.
func buildStagedGoAppBinary(
	ctx context.Context,
	goBin, bundleDir, binAbs, skipAbsDir string,
	rootSpec goAppRootSpec,
	folderUnits []scopedGoFolderUnit,
) error {
	// Prevent user directories from colliding with the generated entry package name.
	if _, err := os.Stat(filepath.Join(bundleDir, goAppGeneratedMainDir)); err == nil {
		return fmt.Errorf("%s/ is reserved for Fused's generated Go app entry point", goAppGeneratedMainDir)
	}
	resolvedBinAbs, err := canonicalizeOutputPath(binAbs)
	// Ensure -o always receives an absolute path because `go build` runs with cmd.Dir set to stageDir.
	if err != nil {
		return err
	}
	binAbs = resolvedBinAbs
	stageDir, err := os.MkdirTemp("", "harnest-go-app-*")
	if err != nil {
		return err
	}
	defer os.RemoveAll(stageDir)
	stageDir = evalSymlinksOrAbs(stageDir)
	realBundle := evalSymlinksOrAbs(bundleDir)

	targetPkg, err := stageGoAppWorkspace(ctx, goBin, realBundle, stageDir, skipAbsDir, rootSpec, folderUnits)
	// Abort before `go build` if staging or SDK pinning failed.
	if err != nil {
		return err
	}
	if err := os.MkdirAll(filepath.Dir(binAbs), 0755); err != nil {
		return err
	}
	args := []string{"build", "-trimpath", "-ldflags=-s -w", "-o", binAbs, targetPkg}
	_, err = runGoUnitTool(ctx, goBin, stageDir, args)
	return err
}

// stageGoAppWorkspace copies Go sources, extracts embedded sdk/go, pins go.mod, and writes the generated main entry point.
func stageGoAppWorkspace(
	ctx context.Context,
	goBin, realBundle, stageDir, skipAbsDir string,
	rootSpec goAppRootSpec,
	folderUnits []scopedGoFolderUnit,
) (string, error) {
	if err := copyGoAppSources(realBundle, stageDir, skipAbsDir); err != nil {
		return "", err
	}
	if err := ensureStagedGoMod(realBundle, stageDir); err != nil {
		return "", err
	}
	modulePath, err := readGoModulePath(stageDir)
	if err != nil {
		return "", err
	}
	sdkDir := filepath.Join(stageDir, ".harnest", "sdk", "go")
	// Extract the embedded Fused Go SDK so compilation works completely offline.
	if err := sdkgo.ExtractTo(sdkDir); err != nil {
		return "", fmt.Errorf("extract embedded Go SDK: %w", err)
	}
	if err := pinGoModToEmbeddedSDK(ctx, goBin, realBundle, filepath.Join(stageDir, "go.mod"), sdkDir); err != nil {
		return "", err
	}
	hasLifecycle := hasPublicGoFilesInDir(filepath.Join(realBundle, "lifecycle"))
	extNames := orderedGoExtensionNames(realBundle)
	return writeGeneratedGoAppMain(stageDir, modulePath, rootSpec, hasLifecycle, extNames, folderUnits)
}

// copyGoAppSources copies non-test Go source files and //go:embed assets from realBundle into stageDir while excluding ignored folders, nested outputs, and extension go.mod files.
func copyGoAppSources(realBundle, stageDir, skipAbsDir string) error {
	return filepath.WalkDir(realBundle, func(path string, entry os.DirEntry, walkErr error) error {
		if walkErr != nil || path == realBundle {
			return walkErr
		}
		// Exclude the active nested --output target and any previously compiled bundle directories.
		if shouldSkipSubtree(realBundle, path, skipAbsDir, entry) {
			return filepath.SkipDir
		}
		rel, err := filepath.Rel(realBundle, path)
		if err != nil {
			return err
		}
		relSlash := filepath.ToSlash(rel)
		if entry.IsDir() {
			if shouldSkipGoAppDir(entry, relSlash) {
				return filepath.SkipDir
			}
			return nil
		}
		if !shouldCopyGoAppFile(entry, relSlash) {
			return nil
		}
		if err := copyPlainUnitFileSafe(path, filepath.Join(stageDir, rel)); err != nil {
			return err
		}
		return copyGoEmbedAssets(realBundle, stageDir, rel)
	})
}

// copyGoEmbedAssets stages non-Go files referenced via //go:embed directives in goRelPath.
func copyGoEmbedAssets(realBundle, stageDir, goRelPath string) error {
	raw, err := os.ReadFile(filepath.Join(realBundle, goRelPath))
	// Propagate unexpected read errors on a Go source file that was just staged.
	if err != nil {
		return err
	}
	patterns := extractGoEmbedPatterns(string(raw))
	pkgRelDir := filepath.Dir(goRelPath)
	for _, pattern := range patterns {
		// Stage every regular file or subtree matched by each //go:embed glob pattern.
		if err := copyOneEmbedPattern(realBundle, stageDir, pkgRelDir, pattern); err != nil {
			return err
		}
	}
	return nil
}

// extractGoEmbedPatterns parses space-separated glob patterns from //go:embed directives in Go source text.
func extractGoEmbedPatterns(src string) []string {
	var patterns []string
	for _, line := range strings.Split(src, "\n") {
		trimmed := strings.TrimSpace(line)
		// Only inspect Go compiler embed directive comments.
		if !strings.HasPrefix(trimmed, "//go:embed ") && !strings.HasPrefix(trimmed, "//go:embed\t") {
			continue
		}
		rest := strings.TrimSpace(strings.TrimPrefix(trimmed, "//go:embed"))
		for _, field := range strings.Fields(rest) {
			cleaned := strings.TrimPrefix(strings.Trim(field, `"`+"`"), "all:")
			// Skip empty tokens after stripping quotes or the optional all: prefix.
			if cleaned != "" {
				patterns = append(patterns, cleaned)
			}
		}
	}
	return patterns
}

// copyOneEmbedPattern expands one package-relative //go:embed glob inside realBundle and copies matching regular files into stageDir.
func copyOneEmbedPattern(realBundle, stageDir, pkgRelDir, pattern string) error {
	globExpr := filepath.Join(realBundle, pkgRelDir, filepath.FromSlash(pattern))
	matches, err := filepath.Glob(globExpr)
	// Reject syntactically invalid //go:embed glob patterns early.
	if err != nil {
		return fmt.Errorf("invalid //go:embed pattern %q: %w", pattern, err)
	}
	for _, match := range matches {
		// Refuse paths that escape the bundle directory boundary.
		if !pathWithinDirectory(realBundle, match) {
			return fmt.Errorf("//go:embed pattern %q escapes bundle root", pattern)
		}
		if err := copyMatchedEmbedEntry(realBundle, stageDir, match); err != nil {
			return err
		}
	}
	return nil
}

// copyMatchedEmbedEntry copies a single embedded regular file or recursively copies an embedded directory subtree.
func copyMatchedEmbedEntry(realBundle, stageDir, match string) error {
	info, err := os.Lstat(match)
	// Propagate stat errors on matched embed targets.
	if err != nil {
		return err
	}
	// Reject symlinks inside //go:embed targets to preserve bundle containment.
	if info.Mode()&os.ModeSymlink != 0 {
		return fmt.Errorf("//go:embed symlink %q is not permitted", match)
	}
	// Recurse into embedded directories so directory-level //go:embed trees stage intact.
	if info.IsDir() {
		return copyEmbeddedDirTree(realBundle, stageDir, match)
	}
	rel, err := filepath.Rel(realBundle, match)
	if err != nil {
		return err
	}
	return copyPlainUnitFileSafe(match, filepath.Join(stageDir, rel))
}

// copyEmbeddedDirTree copies regular files under dirMatch from realBundle into stageDir.
func copyEmbeddedDirTree(realBundle, stageDir, dirMatch string) error {
	return filepath.WalkDir(dirMatch, func(p string, d os.DirEntry, walkErr error) error {
		// Abort walk immediately on filesystem errors or directory entries.
		if walkErr != nil || d.IsDir() {
			return walkErr
		}
		// Reject symlinks nested within an embedded directory tree.
		if d.Type()&os.ModeSymlink != 0 {
			return fmt.Errorf("//go:embed symlink %q is not permitted", p)
		}
		rel, err := filepath.Rel(realBundle, p)
		if err != nil {
			return err
		}
		return copyPlainUnitFileSafe(p, filepath.Join(stageDir, rel))
	})
}

// shouldSkipGoAppDir excludes internal caches, tests, compiled units, and underscore-prefixed ignored directories.
func shouldSkipGoAppDir(entry os.DirEntry, relSlash string) bool {
	name := entry.Name()
	// Skip hidden dirs, underscore-prefixed _example folders, virtualenvs, and test folders.
	if isSkippedBuildEntry(entry) || strings.HasPrefix(name, "_") {
		return true
	}
	return relSlash == "tests" || relSlash == "compiled_units"
}

// shouldCopyGoAppFile selects regular non-test .go source files while omitting underscore-prefixed ignored files.
func shouldCopyGoAppFile(entry os.DirEntry, relSlash string) bool {
	// Reject symlinks and non-Go or test files.
	if entry.Type()&os.ModeSymlink != 0 {
		return false
	}
	name := entry.Name()
	if !isPublicUnitFilename(name) || !strings.HasSuffix(name, ".go") || strings.HasSuffix(name, "_test.go") {
		return false
	}
	_ = relSlash
	return true
}

// ensureStagedGoMod copies go.mod (and optional go.sum) from realBundle or synthesizes a private fallback module.
func ensureStagedGoMod(realBundle, stageDir string) error {
	srcMod := filepath.Join(realBundle, "go.mod")
	dstMod := filepath.Join(stageDir, "go.mod")
	// Copy user-authored go.mod and optional go.sum when present in the bundle root.
	if fileExists(srcMod) {
		if err := copyPlainUnitFile(srcMod, dstMod); err != nil {
			return err
		}
		if fileExists(filepath.Join(realBundle, "go.sum")) {
			_ = copyPlainUnitFile(filepath.Join(realBundle, "go.sum"), filepath.Join(stageDir, "go.sum"))
		}
		return nil
	}
	content := fmt.Sprintf("module %s\n\ngo 1.22\n", goUnitPrivateModule)
	return os.WriteFile(dstMod, []byte(content), 0644)
}

// orderedGoExtensionNames sorts Go extensions topologically by requires.extensions so Go init() hooks fire in dependency order.
func orderedGoExtensionNames(bundleDir string) []string {
	names := discoverGoExtensionNames(bundleDir)
	// Skip dependency parsing when fewer than two Go extensions exist.
	if len(names) <= 1 {
		return names
	}
	deps := readGoExtensionDeps(bundleDir, names)
	return topoSortNames(names, deps)
}

// readGoExtensionDeps parses optional requires.extensions lists from each Go extension's extension.yaml.
func readGoExtensionDeps(bundleDir string, names []string) map[string][]string {
	known := make(map[string]bool, len(names))
	for _, n := range names {
		known[n] = true
	}
	deps := make(map[string][]string, len(names))
	for _, name := range names {
		raw, err := os.ReadFile(filepath.Join(bundleDir, "extensions", name, "extension.yaml"))
		if err != nil {
			continue
		}
		var parsed struct {
			Requires struct {
				Extensions []string `yaml:"extensions"`
			} `yaml:"requires"`
		}
		if yaml.Unmarshal(raw, &parsed) != nil {
			continue
		}
		for _, dep := range parsed.Requires.Extensions {
			if known[dep] {
				deps[name] = append(deps[name], dep)
			}
		}
	}
	return deps
}

// topoSortNames visits dependencies before dependents in deterministic lexicographical order.
func topoSortNames(names []string, deps map[string][]string) []string {
	state := make(map[string]int, len(names))
	out := make([]string, 0, len(names))
	var visit func(string)
	visit = func(n string) {
		if state[n] != 0 {
			return
		}
		state[n] = 1
		for _, d := range deps[n] {
			visit(d)
		}
		state[n] = 2
		out = append(out, n)
	}
	for _, n := range names {
		visit(n)
	}
	return out
}

// writeGeneratedGoAppMain writes _harnest_app_main/main.go (or root main wrapper when root uses package main) and returns its build target.
func writeGeneratedGoAppMain(
	stageDir, modulePath string,
	rootSpec goAppRootSpec,
	hasLifecycle bool,
	extNames []string,
	folderUnits []scopedGoFolderUnit,
) (string, error) {
	// Compile root package directly when author wrote `package main` with their own `func main()`.
	if rootSpec.hasRoot && rootSpec.pkgName == "main" && rootSpec.hasMain {
		return ".", nil
	}
	// Generate an in-package main file when root uses `package main` without `func main()`.
	if rootSpec.hasRoot && rootSpec.pkgName == "main" {
		src := renderGoAppMainSource(modulePath, rootSpec.symbol, false, true, hasLifecycle, extNames, folderUnits)
		return ".", os.WriteFile(filepath.Join(stageDir, "_harnest_app_generated_main.go"), []byte(src), 0644)
	}
	mainDir := filepath.Join(stageDir, goAppGeneratedMainDir)
	if err := os.MkdirAll(mainDir, 0755); err != nil {
		return "", err
	}
	src := renderGoAppMainSource(modulePath, rootSpec.symbol, rootSpec.hasRoot, false, hasLifecycle, extNames, folderUnits)
	if err := os.WriteFile(filepath.Join(mainDir, "main.go"), []byte(src), 0644); err != nil {
		return "", err
	}
	return "./" + goAppGeneratedMainDir, nil
}

// renderGoAppMainSource generates the Go main entrypoint calling harnest.RunApp and binding folder units, lifecycle, and extensions.
func renderGoAppMainSource(
	modulePath, symbol string,
	importRoot, samePackageRoot, hasLifecycle bool,
	extNames []string,
	folderUnits []scopedGoFolderUnit,
) string {
	var b strings.Builder
	b.WriteString("// Code generated by Fused. DO NOT EDIT.\n\npackage main\n\nimport (\n")
	b.WriteString("\t\"fmt\"\n\t\"os\"\n")
	fmt.Fprintf(&b, "\tharnest %q\n", goUnitSDKModule+"/harnest")
	// Import the root agent package when root Go files declare a library package such as `package agent`.
	if importRoot {
		fmt.Fprintf(&b, "\trootpkg %q\n", modulePath)
	}
	// Blank-import lifecycle/ so its init() hook registrations execute before RunApp.
	if hasLifecycle {
		fmt.Fprintf(&b, "\t_ %q\n", modulePath+"/lifecycle")
	}
	for _, ext := range extNames {
		fmt.Fprintf(&b, "\t_ %q\n", modulePath+"/extensions/"+ext)
	}
	for _, imp := range uniqueFolderUnitImports(modulePath, folderUnits) {
		fmt.Fprintf(&b, "\t%s %q\n", imp[0], imp[1])
	}
	b.WriteString(")\n\n")
	b.WriteString(renderGoAppRootUnwrapper())
	rootExpr := "nil"
	if importRoot {
		rootExpr = "unwrapHarnestRoot(any(rootpkg." + symbol + "))"
	} else if samePackageRoot {
		rootExpr = "unwrapHarnestRoot(any(" + symbol + "))"
	}
	b.WriteString("func main() {\n")
	writeFolderUnitBindings(&b, folderUnits)
	fmt.Fprintf(&b, "\tif err := harnest.RunApp(%s, os.Args[1:]); err != nil {\n\t\tfmt.Fprintln(os.Stderr, err)\n\t\tos.Exit(1)\n\t}\n}\n", rootExpr)
	return b.String()
}

// renderGoAppRootUnwrapper emits a helper normalizing value, pointer, and double-pointer Agent/Graph variables for RunApp.
func renderGoAppRootUnwrapper() string {
	return `func unwrapHarnestRoot(v any) any {
	switch item := v.(type) {
	case harnest.Agent:
		return &item
	case **harnest.Agent:
		if item == nil {
			return nil
		}
		return *item
	case harnest.Graph:
		return &item
	case **harnest.Graph:
		if item == nil {
			return nil
		}
		return *item
	default:
		return v
	}
}

`
}

type emittedGoAppManifest struct {
	IR           agentir.Document         `json:"ir"`
	Capabilities goappbridge.Capabilities `json:"capabilities"`
}

// runGoAppEmitIR executes `<binAbs> --emit-ir` and decodes the emitted AppManifest JSON.
func runGoAppEmitIR(ctx context.Context, a *application, bundle engine.Bundle, binAbs string) (*emittedGoAppManifest, error) {
	cmd := exec.CommandContext(ctx, binAbs, "--emit-ir")
	cmd.Dir = bundle.Directory
	// Mark compile-time IR emission so harnest.IsCompiling() / NewDeferredModel skip runtime factories.
	cmd.Env = append(withCLINameEnv(configuredEnvironment(bundle), a.cliName()), "HARNEST_COMPILING=1")
	var stdout, stderr bytes.Buffer
	cmd.Stdout = &stdout
	cmd.Stderr = &stderr
	// Surface stderr diagnostics when --emit-ir exits non-zero.
	if err := cmd.Run(); err != nil {
		return nil, fmt.Errorf("agent-app --emit-ir failed: %w\n%s", err, strings.TrimSpace(stderr.String()))
	}
	var manifest emittedGoAppManifest
	// Fail closed if --emit-ir produced malformed JSON output.
	decoder := json.NewDecoder(&stdout)
	// A setting this CLI does not know must stop the build instead of silently having no effect.
	decoder.DisallowUnknownFields()
	if err := decoder.Decode(&manifest); err != nil {
		return nil, fmt.Errorf("decode agent-app --emit-ir output: %w", err)
	}
	return &manifest, nil
}
