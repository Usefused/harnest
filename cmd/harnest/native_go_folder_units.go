// Discovers folder-authored Go tools, tasks, crons, and hooks for native compilation and single-binary in-process linking.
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

	"harnest.dev/harnest/engine"
	"harnest.dev/harnest/internal/agentir"
	"harnest.dev/harnest/internal/agentlauncher"
)

const (
	goUnitSDKModule     = "github.com/usefused/harnest/sdk/go"
	goUnitPrivateModule = "harnest.local/agent"
	goLifecycleFolder   = "lifecycle"
)

var (
	goPackageLinePattern = regexp.MustCompile(`(?m)^package\s+(\w+)`)
	goHookUnitPattern    = regexp.MustCompile(`(?m)^var\s+\w+\s*=\s*\w+\.NewHook(?:Func)?\b`)
	goModuleLinePattern  = regexp.MustCompile(`(?m)^module\s+(\S+)`)
	goFolderUnitSpecs    = []struct {
		folder string
		kind   string
	}{
		{"tools", "tool"},
		{"tasks", "task"},
		{"cron", "cron"},
		{goLifecycleFolder, "hook"},
		{"sandbox", "sandbox"},
		{"mcp", "mcp"},
	}
)

// goModReplaceEntry captures one replace entry from `go mod edit -json`.
type goModReplaceEntry struct {
	Old struct {
		Path    string `json:"Path"`
		Version string `json:"Version"`
	} `json:"Old"`
	New struct {
		Path string `json:"Path"`
	} `json:"New"`
}

// goModRequireEntry captures one require entry from `go mod edit -json`.
type goModRequireEntry struct {
	Path string `json:"Path"`
}

// scopedGoFolderUnit binds a discovered tools|tasks|cron|lifecycle/*.go file to root ("") or a subagent ID.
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

// hasDirGoUnitFiles reports whether dir/{tools,tasks,cron,lifecycle,sandbox,mcp} contains at least one public non-test .go file.
func hasDirGoUnitFiles(dir string) bool {
	for _, spec := range goFolderUnitSpecs {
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

// attachScopedFolderToolsToIR ensures root and subagent folder Go tools, sandboxes, and MCP servers attach onto their owning IR AgentSpecs.
func attachScopedFolderToolsToIR(doc *agentir.Document, units []scopedGoFolderUnit) {
	// Skip when no folder units were discovered or doc has no agents.
	if doc == nil || len(units) == 0 || len(doc.Agents) == 0 {
		return
	}
	rootID := resolveNativeRootAgentID(doc)
	for _, u := range units {
		targetAgent := u.agentID
		// Default root-scoped folder declarations onto the root agent.
		if targetAgent == "" {
			targetAgent = rootID
		}
		if targetAgent == "" {
			continue
		}
		attachOneScopedFolderUnitToIR(doc, targetAgent, u.file)
	}
}

// attachOneScopedFolderUnitToIR links a single discovered Go tool, sandbox, or MCP server onto targetAgent.
func attachOneScopedFolderUnitToIR(doc *agentir.Document, targetAgent string, file discoveredUnitFile) {
	switch file.kind {
	case "tool":
		toolKey := chooseCompiledToolKey(doc, targetAgent, file.name)
		if _, exists := doc.Tools[toolKey]; !exists {
			toolKey = file.name
		}
		if _, exists := doc.Tools[toolKey]; exists {
			attachCompiledToolToAgent(doc, targetAgent, toolKey)
		}
	case "sandbox":
		// Attach discovered Go sandboxes onto the owning agent spec when lowered in doc.Sandboxes.
		if _, exists := doc.Sandboxes[file.name]; exists {
			if spec, ok := doc.Agents[targetAgent]; ok {
				spec.Sandboxes = appendUniqueStrings(spec.Sandboxes, file.name)
				doc.Agents[targetAgent] = spec
			}
		}
	case "mcp":
		// Attach discovered Go MCP servers onto the owning agent spec when lowered in doc.MCPServers.
		if _, exists := doc.MCPServers[file.name]; exists {
			if spec, ok := doc.Agents[targetAgent]; ok {
				spec.MCP = appendUniqueStrings(spec.MCP, file.name)
				doc.Agents[targetAgent] = spec
			}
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
	if err := copyGoAppSources(realBundle, stageDir, ""); err != nil {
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

// discoverGoUnitFiles scans tools/, tasks/, cron/, lifecycle/, sandbox/, and mcp/ for public *.go unit files and validates declarations.
func discoverGoUnitFiles(agentDir string) ([]discoveredUnitFile, error) {
	var found []discoveredUnitFile
	for _, spec := range goFolderUnitSpecs {
		entries, err := os.ReadDir(filepath.Join(agentDir, spec.folder))
		// Treat missing optional unit directories as empty rather than errors.
		if err != nil {
			continue
		}
		for _, entry := range entries {
			// Skip subdirectories, symlinks, test files, and ignored _example files.
			if !isGoUnitEntry(entry) {
				continue
			}
			path := filepath.Join(agentDir, spec.folder, entry.Name())
			// Most lifecycle files register listeners in init() and declare no named unit.
			if spec.folder == goLifecycleFolder && !declaresGoHookUnit(path) {
				continue
			}
			unitFile, err := parseGoUnitFile(path, spec.folder, spec.kind)
			// Fail immediately on malformed filenames, package headers, or missing exported variables.
			if err != nil {
				return nil, err
			}
			found = append(found, unitFile)
		}
	}
	sort.Slice(found, func(i, j int) bool { return found[i].relPath < found[j].relPath })
	return found, nil
}

// declaresGoHookUnit reports whether a lifecycle file declares a private hook with harnest.NewHook or harnest.NewHookFunc.
func declaresGoHookUnit(path string) bool {
	raw, err := os.ReadFile(path)
	// Leave unreadable files to the Go toolchain, which reports them with full context.
	return err == nil && goHookUnitPattern.Match(raw)
}

// isGoUnitEntry reports whether entry is a non-test public .go source file.
func isGoUnitEntry(entry os.DirEntry) bool {
	// Reject subdirectories and symlinks so unit discovery stays confined to regular files.
	if entry.IsDir() || entry.Type()&os.ModeSymlink != 0 {
		return false
	}
	name := entry.Name()
	return isPublicUnitFilename(name) && strings.HasSuffix(name, ".go") && !strings.HasSuffix(name, "_test.go")
}

// parseGoUnitFile checks package <folder> and var <PascalName> = ... conventions and captures its doc comment.
func parseGoUnitFile(path, folder, kind string) (discoveredUnitFile, error) {
	raw, err := os.ReadFile(path)
	// Surface filesystem read failures before inspecting Go source syntax.
	if err != nil {
		return discoveredUnitFile{}, err
	}
	text := string(raw)
	stem := strings.TrimSuffix(filepath.Base(path), ".go")
	// Require snake_case filenames so unit identifiers map deterministically across languages.
	if !unitNamePattern.MatchString(stem) {
		return discoveredUnitFile{}, fmt.Errorf("%s/%s: unit filename must be snake_case", folder, filepath.Base(path))
	}
	pkgMatch := goPackageLinePattern.FindStringSubmatch(text)
	// Enforce package-per-folder conventions so generated entrypoints import folder packages cleanly.
	if len(pkgMatch) < 2 || pkgMatch[1] != folder {
		return discoveredUnitFile{}, fmt.Errorf("%s/%s must start with `package %s`", folder, filepath.Base(path), folder)
	}
	variable := snakeToGoIdent(stem)
	declPattern := regexp.MustCompile(`(?m)^var\s+` + regexp.QuoteMeta(variable) + `\s*=`)
	loc := declPattern.FindStringIndex(text)
	// Require an exported top-level variable matching the PascalCase filename stem.
	if loc == nil {
		return discoveredUnitFile{}, fmt.Errorf("%s/%s must declare `var %s = harnest.New%s(...)`", folder, filepath.Base(path), variable, strings.ToUpper(kind[:1])+kind[1:])
	}
	return discoveredUnitFile{
		name:     stem,
		kind:     kind,
		folder:   folder,
		path:     path,
		relPath:  folder + "/" + filepath.Base(path),
		variable: variable,
		doc:      extractGoDocComment(text, loc[0]),
	}, nil
}

// snakeToGoIdent converts a snake_case file stem into the exported Go variable name (e.g. refund_order -> RefundOrder).
func snakeToGoIdent(stem string) string {
	var b strings.Builder
	for _, part := range strings.Split(stem, "_") {
		// Ignore empty segments from repeated underscores cleanly.
		if part == "" {
			continue
		}
		b.WriteString(strings.ToUpper(part[:1]) + part[1:])
	}
	return b.String()
}

// extractGoDocComment collects contiguous // comment lines written directly above a Go declaration.
func extractGoDocComment(text string, pos int) string {
	lines := strings.Split(strings.TrimRight(text[:pos], "\n"), "\n")
	var collected []string
	for i := len(lines) - 1; i >= 0; i-- {
		trimmed := strings.TrimSpace(lines[i])
		// Stop walking upward at the first blank or non-comment line above the declaration.
		if !strings.HasPrefix(trimmed, "//") {
			break
		}
		collected = append(collected, strings.TrimSpace(strings.TrimPrefix(trimmed, "//")))
	}
	for i, j := 0, len(collected)-1; i < j; i, j = i+1, j-1 {
		collected[i], collected[j] = collected[j], collected[i]
	}
	return strings.TrimSpace(strings.Join(collected, " "))
}

// readGoModulePath returns the agent's go.mod module path or the private fallback for single-file agents without go.mod.
func readGoModulePath(agentDir string) (string, error) {
	raw, err := os.ReadFile(filepath.Join(agentDir, "go.mod"))
	// Fall back to the synthetic private module path when the bundle omits go.mod.
	if os.IsNotExist(err) {
		return goUnitPrivateModule, nil
	}
	// Surface unexpected go.mod read errors immediately.
	if err != nil {
		return "", err
	}
	match := goModuleLinePattern.FindStringSubmatch(string(raw))
	// Reject go.mod files lacking a module directive so generated imports never dangle.
	if len(match) < 2 {
		return "", fmt.Errorf("go.mod has no module declaration")
	}
	return match[1], nil
}

// pinGoModToEmbeddedSDK makes relative replace directives absolute and pins sdk/go to the extracted embedded copy.
func pinGoModToEmbeddedSDK(ctx context.Context, goBin, buildRoot, modPath, sdkDir string) error {
	raw, err := runGoUnitTool(ctx, goBin, buildRoot, []string{"mod", "edit", "-json", modPath})
	// Abort if `go mod edit -json` rejects the staged go.mod syntax.
	if err != nil {
		return err
	}
	var parsed struct {
		Require []goModRequireEntry `json:"Require"`
		Replace []goModReplaceEntry `json:"Replace"`
	}
	// Guard against malformed JSON returned by the Go toolchain.
	if err := json.Unmarshal([]byte(raw), &parsed); err != nil {
		return fmt.Errorf("parse go mod edit -json: %w", err)
	}
	edits := collectGoModEdits(buildRoot, sdkDir, parsed.Require, parsed.Replace)
	args := append([]string{"mod", "edit"}, edits...)
	args = append(args, modPath)
	_, err = runGoUnitTool(ctx, goBin, buildRoot, args)
	return err
}

// collectGoModEdits builds -replace and -require flags so staged go.mod files work cleanly outside the agent root.
func collectGoModEdits(buildRoot, sdkDir string, reqs []goModRequireEntry, replaces []goModReplaceEntry) []string {
	var edits []string
	for _, rep := range replaces {
		// Skip existing sdk/go replace directives because we always pin sdk/go to sdkDir below.
		if rep.Old.Path == goUnitSDKModule {
			continue
		}
		// Rewrite relative local replace targets to absolute paths so staged temp builds resolve them.
		if strings.HasPrefix(rep.New.Path, "./") || strings.HasPrefix(rep.New.Path, "../") {
			oldRef := formatReplacedModuleRef(rep.Old.Path, rep.Old.Version)
			absTarget := evalSymlinksOrAbs(filepath.Join(buildRoot, filepath.FromSlash(rep.New.Path)))
			edits = append(edits, fmt.Sprintf("-replace=%s=%s", oldRef, absTarget))
		}
	}
	// Add a synthetic sdk/go requirement when the bundle's go.mod has not required it yet.
	if !hasSDKModuleRequirement(reqs) {
		edits = append(edits, "-require="+goUnitSDKModule+"@v0.0.0")
	}
	return append(edits, fmt.Sprintf("-replace=%s=%s", goUnitSDKModule, sdkDir))
}

// formatReplacedModuleRef formats Old.Path and optional Old.Version for `go mod edit -replace`.
func formatReplacedModuleRef(modPath, version string) string {
	// Preserve version-pinned replace keys (`path@version`) when authored in go.mod.
	if version != "" {
		return modPath + "@" + version
	}
	return modPath
}

// hasSDKModuleRequirement reports whether reqs already declares github.com/usefused/harnest/sdk/go.
func hasSDKModuleRequirement(reqs []goModRequireEntry) bool {
	for _, r := range reqs {
		// Match the embedded Fused Go SDK module path exactly.
		if r.Path == goUnitSDKModule {
			return true
		}
	}
	return false
}

// runGoUnitTool runs a Go toolchain subcommand with GOWORK=off and CGO_ENABLED=0 for reproducible static binaries.
func runGoUnitTool(ctx context.Context, goBin, workDir string, args []string) (string, error) {
	buildCtx, cancel := context.WithTimeout(ctx, unitBuildTimeout)
	defer cancel()
	cmd := exec.CommandContext(buildCtx, goBin, args...)
	cmd.Dir = workDir
	cmd.Env = append(append(cleanUnitBuildEnv(), "CGO_ENABLED=0", "GOWORK=off"), goTargetEnv(ctx)...)
	var stdout, stderr bytes.Buffer
	cmd.Stdout = &stdout
	cmd.Stderr = &stderr
	// Surface bounded compiler diagnostics when the Go subcommand exits non-zero.
	if err := cmd.Run(); err != nil {
		return "", fmt.Errorf("go %s failed: %w\n%s", args[0], err, tailString(stderr.String(), maxBuildErrorTail))
	}
	return stdout.String(), nil
}

// evalSymlinksOrAbs resolves symlinks so Go build paths match cmd.Dir even across macOS /var -> /private/var links.
func evalSymlinksOrAbs(path string) string {
	abs, err := filepath.Abs(path)
	// Return the original path unchanged if relative path resolution fails.
	if err != nil {
		return path
	}
	// Canonicalize symlinked directories when the target already exists on disk.
	if resolved, err := filepath.EvalSymlinks(abs); err == nil {
		return resolved
	}
	return abs
}
