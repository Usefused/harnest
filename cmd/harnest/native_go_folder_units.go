// Discovers folder-authored Go tools, tasks, crons, and hooks for native compilation and single-binary in-process linking.
package main

import (
	"context"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"sort"
	"strings"

	"harnest.dev/harnest/engine"
	"harnest.dev/harnest/internal/agentir"
	"harnest.dev/harnest/internal/agentlauncher"
)

// scopedGoFolderUnit binds a discovered tools|tasks|cron|hooks/*.go file to root ("") or a subagent ID.
type scopedGoFolderUnit struct {
	agentID   string
	importRel string
	alias     string
	file      discoveredUnitFile
}

// hasNativeGoBundle reports whether bundle contains Go root/lifecycle/extension code or native Go folder units.
func hasNativeGoBundle(bundle engine.Bundle) bool {
	// Always activate Go compilation when root agent.go, lifecycle/*.go, or Go extensions exist.
	if hasNativeGoApp(bundle.Directory) {
		return true
	}
	// Defer to custom spec.units.go artifact builders when explicitly configured in config.yaml.
	if hasCustomArtifact(bundle.Config.Spec.Units, "go") {
		return false
	}
	return hasAnyGoFolderUnits(bundle.Directory)
}

// hasAnyGoFolderUnits reports whether root or any public subagent directory contains public Go unit files.
func hasAnyGoFolderUnits(bundleDir string) bool {
	if hasDirGoUnitFiles(bundleDir) {
		return true
	}
	for _, subName := range listPublicSubagentDirs(bundleDir) {
		if hasDirGoUnitFiles(filepath.Join(bundleDir, "subagents", subName)) {
			return true
		}
	}
	return false
}

// hasDirGoUnitFiles reports whether dir/{tools,tasks,cron,hooks} contains at least one public non-test .go file.
func hasDirGoUnitFiles(dir string) bool {
	for _, spec := range unitFolders {
		if hasPublicGoFilesInDir(filepath.Join(dir, spec.folder)) {
			return true
		}
	}
	return false
}

// listPublicSubagentDirs returns sorted public subdirectory names under bundleDir/subagents.
func listPublicSubagentDirs(bundleDir string) []string {
	entries, err := os.ReadDir(filepath.Join(bundleDir, "subagents"))
	// Treat missing subagents/ directory as empty.
	if err != nil {
		return nil
	}
	var names []string
	for _, entry := range entries {
		// Ignore non-directories, dotfiles, and underscore-prefixed _example folders.
		if entry.IsDir() && isPublicUnitFilename(entry.Name()) {
			names = append(names, entry.Name())
		}
	}
	sort.Strings(names)
	return names
}

// discoverScopedGoFolderUnits collects root and subagent Go folder units unless spec.units.go overrides with an external artifact.
func discoverScopedGoFolderUnits(bundleDir string, configured engine.CompiledUnits) ([]scopedGoFolderUnit, error) {
	// Honor explicit spec.units.go.artifact overrides without claiming folder Go files natively.
	if hasCustomArtifact(configured, "go") {
		return nil, nil
	}
	var out []scopedGoFolderUnit
	aliasByRel := make(map[string]string)
	nextIdx := 0
	assignAlias := func(importRel string) string {
		// Reuse the same import alias for all unit files inside one Go package directory.
		if existing, ok := aliasByRel[importRel]; ok {
			return existing
		}
		nextIdx++
		alias := fmt.Sprintf("ufolder%d", nextIdx)
		aliasByRel[importRel] = alias
		return alias
	}
	rootFiles, err := discoverGoUnitFiles(bundleDir)
	// Propagate filename, package, or variable declaration errors immediately.
	if err != nil {
		return nil, err
	}
	for _, f := range rootFiles {
		out = append(out, scopedGoFolderUnit{
			agentID:   "",
			importRel: f.folder,
			alias:     assignAlias(f.folder),
			file:      f,
		})
	}
	for _, subName := range listPublicSubagentDirs(bundleDir) {
		subFiles, subErr := discoverGoUnitFiles(filepath.Join(bundleDir, "subagents", subName))
		// Surface subagent Go unit syntax or naming errors cleanly.
		if subErr != nil {
			return nil, subErr
		}
		for _, f := range subFiles {
			rel := "subagents/" + subName + "/" + f.folder
			out = append(out, scopedGoFolderUnit{
				agentID:   subName,
				importRel: rel,
				alias:     assignAlias(rel),
				file:      f,
			})
		}
	}
	return out, nil
}

// uniqueFolderUnitImports returns deduplicated (alias, importPath) pairs in deterministic order.
func uniqueFolderUnitImports(modulePath string, units []scopedGoFolderUnit) [][2]string {
	seen := make(map[string]bool, len(units))
	var imports [][2]string
	for _, u := range units {
		// Emit each folder package import at most once.
		if seen[u.importRel] {
			continue
		}
		seen[u.importRel] = true
		imports = append(imports, [2]string{u.alias, modulePath + "/" + u.importRel})
	}
	return imports
}

// writeFolderUnitBindings appends harnest.MustBindFolderUnit calls into a generated init() or main body.
func writeFolderUnitBindings(b *strings.Builder, units []scopedGoFolderUnit) {
	for _, u := range units {
		fmt.Fprintf(
			b,
			"\tharnest.MustBindFolderUnit(%q, %q, %q, %q, %s.%s)\n",
			u.agentID, u.file.kind, u.file.name, u.file.doc, u.alias, u.file.variable,
		)
	}
}

// attachScopedFolderToolsToIR ensures root and subagent folder Go tools are attached to their owning IR AgentSpecs.
func attachScopedFolderToolsToIR(doc *agentir.Document, units []scopedGoFolderUnit) {
	// Skip when no folder units were discovered or doc has no agents.
	if doc == nil || len(units) == 0 || len(doc.Agents) == 0 {
		return
	}
	rootID := resolveNativeRootAgentID(doc)
	for _, u := range units {
		// Only tool units attach onto AgentSpec.Tools.
		if u.file.kind != "tool" {
			continue
		}
		targetAgent := u.agentID
		if targetAgent == "" {
			targetAgent = rootID
		}
		if targetAgent == "" {
			continue
		}
		toolKey := chooseCompiledToolKey(doc, targetAgent, u.file.name)
		if _, exists := doc.Tools[toolKey]; !exists {
			toolKey = u.file.name
		}
		if _, exists := doc.Tools[toolKey]; exists {
			attachCompiledToolToAgent(doc, targetAgent, toolKey)
		}
	}
}

// prepareInProcessGoLauncher stages bundle's Go module for single-binary in-process linking when supported.
func prepareInProcessGoLauncher(
	ctx context.Context,
	bundle engine.Bundle,
	temporary, entrypoint string,
) (*agentlauncher.InProcessGoApp, error) {
	// Skip in-process Go linking when the bundle contains no Go code.
	if !hasNativeGoBundle(bundle) {
		return nil, nil
	}
	checkoutRoot := sourceCheckoutRoot()
	goBin, lookErr := exec.LookPath("go")
	// Fall back cleanly when running outside a source checkout or without `go` on PATH.
	if checkoutRoot == "" || lookErr != nil {
		return nil, nil
	}
	hasExplicit := strings.TrimSpace(entrypoint) != "" || strings.TrimSpace(bundle.Config.Spec.Entrypoint) != ""
	entry := resolveEntrypointValue(bundle, entrypoint)
	rootSpec, err := resolveGoAppRootSpec(bundle.Directory, entry, hasExplicit)
	if err != nil {
		return nil, err
	}
	// Preserve standalone agent-app execution when the author wrote a custom `func main()` in `package main`.
	if rootSpec.hasRoot && rootSpec.hasMain {
		return nil, nil
	}
	folderUnits, err := discoverScopedGoFolderUnits(bundle.Directory, bundle.Config.Spec.Units)
	if err != nil {
		return nil, err
	}
	return stageInProcessGoModule(ctx, goBin, checkoutRoot, bundle.Directory, temporary, rootSpec, folderUnits)
}

// stageInProcessGoModule stages user Go sources into temporary/inproc-user-mod and generates the cmd/harnest-agent overlay.
func stageInProcessGoModule(
	ctx context.Context,
	goBin, checkoutRoot, bundleDir, temporary string,
	rootSpec goAppRootSpec,
	folderUnits []scopedGoFolderUnit,
) (*agentlauncher.InProcessGoApp, error) {
	stageDir := evalSymlinksOrAbs(filepath.Join(temporary, "inproc-user-mod"))
	if err := os.MkdirAll(stageDir, 0o755); err != nil {
		return nil, err
	}
	realBundle := evalSymlinksOrAbs(bundleDir)
	if err := copyGoAppSources(realBundle, stageDir); err != nil {
		return nil, err
	}
	// Rewrite root `package main` (without custom func main) so cmd/harnest-agent can import the root package.
	if rootSpec.hasRoot && rootSpec.pkgName == "main" {
		if err := rewriteRootMainPackageToLibrary(stageDir); err != nil {
			return nil, err
		}
	}
	if err := ensureStagedGoMod(realBundle, stageDir); err != nil {
		return nil, err
	}
	modulePath, err := readGoModulePath(stageDir)
	// Avoid workspace module path collisions if an agent ever declared harnest.dev/harnest.
	if err != nil || modulePath == "harnest.dev/harnest" {
		return nil, err
	}
	sdkDir := evalSymlinksOrAbs(filepath.Join(checkoutRoot, "sdk", "go"))
	if err := pinGoModToEmbeddedSDK(ctx, goBin, realBundle, filepath.Join(stageDir, "go.mod"), sdkDir); err != nil {
		return nil, err
	}
	hasLifecycle := hasPublicGoFilesInDir(filepath.Join(realBundle, "lifecycle"))
	extNames := orderedGoExtensionNames(realBundle)
	overlaySrc := renderInProcessAgentOverlay(modulePath, rootSpec, hasLifecycle, extNames, folderUnits)
	return &agentlauncher.InProcessGoApp{
		ModuleDir:         stageDir,
		MainOverlaySource: overlaySrc,
	}, nil
}

// rewriteRootMainPackageToLibrary rewrites top-level `package main` files in stageDir to `package _harnest_user_root`.
func rewriteRootMainPackageToLibrary(stageDir string) error {
	entries, err := os.ReadDir(stageDir)
	if err != nil {
		return err
	}
	for _, entry := range entries {
		if !isPublicGoSourceEntry(entry) {
			continue
		}
		p := filepath.Join(stageDir, entry.Name())
		raw, readErr := os.ReadFile(p)
		if readErr != nil {
			return readErr
		}
		rewritten := goPackageLinePattern.ReplaceAllString(string(raw), "package _harnest_user_root")
		if writeErr := os.WriteFile(p, []byte(rewritten), 0o600); writeErr != nil {
			return writeErr
		}
	}
	return nil
}

// renderInProcessAgentOverlay renders the cmd/harnest-agent overlay file linking user Go packages directly in memory.
func renderInProcessAgentOverlay(
	modulePath string,
	rootSpec goAppRootSpec,
	hasLifecycle bool,
	extNames []string,
	folderUnits []scopedGoFolderUnit,
) string {
	var b strings.Builder
	b.WriteString("//go:build !harnest_pack\n\n// Code generated by Fused. DO NOT EDIT.\n\npackage main\n\nimport (\n")
	b.WriteString("\t\"context\"\n\t\"encoding/json\"\n\t\"net/http\"\n")
	fmt.Fprintf(&b, "\tharnest %q\n", goUnitSDKModule+"/harnest")
	b.WriteString("\t\"harnest.dev/harnest/cmd/harnest-agent/goappbridge\"\n")
	if rootSpec.hasRoot {
		fmt.Fprintf(&b, "\trootpkg %q\n", modulePath)
	}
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
	if rootSpec.hasRoot {
		rootExpr = "unwrapHarnestRoot(any(rootpkg." + rootSpec.symbol + "))"
	}
	b.WriteString("func init() {\n")
	writeFolderUnitBindings(&b, folderUnits)
	fmt.Fprintf(&b, "\tgoappbridge.RegisterInProcessApp(func(ctx context.Context, cb http.RoundTripper) (http.Handler, json.RawMessage, func(context.Context) error, error) {\n")
	fmt.Fprintf(&b, "\t\th, manifest, cleanup, err := harnest.DefaultRegistry().StartInProcess(ctx, %s, cb)\n", rootExpr)
	b.WriteString("\t\tif err != nil {\n\t\t\treturn nil, nil, nil, err\n\t\t}\n")
	b.WriteString("\t\tcapsRaw, err := json.Marshal(manifest.Capabilities)\n")
	b.WriteString("\t\tif err != nil {\n\t\t\t_ = cleanup(context.Background())\n\t\t\treturn nil, nil, nil, err\n\t\t}\n")
	b.WriteString("\t\treturn h, capsRaw, cleanup, nil\n\t})\n}\n")
	return b.String()
}
