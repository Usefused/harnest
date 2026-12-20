// Builds single-file Go units (tools/*.go, tasks/*.go, cron/*.go, hooks/*.go) into one static binary matching v0.5.1.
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
	"runtime"
	"sort"
	"strings"

	sdkgo "github.com/usefused/harnest/sdk/go"
	"harnest.dev/harnest/engine"
	"harnest.dev/harnest/internal/agentir"
)

const (
	goUnitSDKModule     = "github.com/usefused/harnest/sdk/go"
	goUnitPrivateModule = "harnest.local/agent"
	goUnitMainPackage   = "harnest_units_main"
)

var (
	goPackageLinePattern = regexp.MustCompile(`(?m)^package\s+(\w+)`)
	goModuleLinePattern  = regexp.MustCompile(`(?m)^module\s+(\S+)`)
)

// buildBuiltinGoUnits discovers tools|tasks|cron|hooks/*.go, generates main.go, builds one static binary, and registers tools.
func buildBuiltinGoUnits(
	ctx context.Context,
	agentDir string,
	output string,
	doc *agentir.Document,
	agentID string,
	slugPrefix string,
	settings engine.CompiledUnitProcess,
) (bool, error) {
	files, err := discoverGoUnitFiles(agentDir)
	if err != nil {
		return false, err
	}
	if len(files) == 0 {
		return false, nil
	}
	goBin, err := exec.LookPath("go")
	if err != nil {
		return false, fmt.Errorf("Go units require the Go toolchain (go 1.22 or newer) on PATH")
	}
	binRel, err := compileGoUnitBinary(ctx, goBin, agentDir, output, slugPrefix+"go", files)
	if err != nil {
		return false, err
	}
	mode := effectiveUnitMode(settings.Mode, "exec")
	timeout := effectiveUnitTimeout(settings.TimeoutSeconds)
	if err := describeAndRegisterUnitProgram(ctx, output, doc, agentID, "Go units", []string{binRel}, mode, timeout); err != nil {
		return false, err
	}
	return true, nil
}

// discoverGoUnitFiles scans tools/, tasks/, cron/, and hooks/ for public *.go unit files and validates declarations.
func discoverGoUnitFiles(agentDir string) ([]discoveredUnitFile, error) {
	var found []discoveredUnitFile
	for _, spec := range unitFolders {
		entries, err := os.ReadDir(filepath.Join(agentDir, spec.folder))
		if err != nil {
			continue
		}
		for _, entry := range entries {
			if !isGoUnitEntry(entry) {
				continue
			}
			unitFile, err := parseGoUnitFile(filepath.Join(agentDir, spec.folder, entry.Name()), spec.folder, spec.kind)
			if err != nil {
				return nil, err
			}
			found = append(found, unitFile)
		}
	}
	sort.Slice(found, func(i, j int) bool { return found[i].relPath < found[j].relPath })
	return found, nil
}

// isGoUnitEntry reports whether entry is a non-test public .go source file.
func isGoUnitEntry(entry os.DirEntry) bool {
	if entry.IsDir() || entry.Type()&os.ModeSymlink != 0 {
		return false
	}
	name := entry.Name()
	return isPublicUnitFilename(name) && strings.HasSuffix(name, ".go") && !strings.HasSuffix(name, "_test.go")
}

// parseGoUnitFile checks package <folder> and var <PascalName> = ... conventions and captures its doc comment.
func parseGoUnitFile(path, folder, kind string) (discoveredUnitFile, error) {
	raw, err := os.ReadFile(path)
	if err != nil {
		return discoveredUnitFile{}, err
	}
	text := string(raw)
	stem := strings.TrimSuffix(filepath.Base(path), ".go")
	if !unitNamePattern.MatchString(stem) {
		return discoveredUnitFile{}, fmt.Errorf("%s/%s: unit filename must be snake_case", folder, filepath.Base(path))
	}
	pkgMatch := goPackageLinePattern.FindStringSubmatch(text)
	if len(pkgMatch) < 2 || pkgMatch[1] != folder {
		return discoveredUnitFile{}, fmt.Errorf("%s/%s must start with `package %s`", folder, filepath.Base(path), folder)
	}
	variable := snakeToGoIdent(stem)
	declPattern := regexp.MustCompile(`(?m)^var\s+` + regexp.QuoteMeta(variable) + `\s*=`)
	loc := declPattern.FindStringIndex(text)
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

// compileGoUnitBinary generates main.go, prepares -overlay and -modfile with embedded sdk/go, and compiles one static binary.
func compileGoUnitBinary(
	ctx context.Context,
	goBin string,
	agentDir string,
	output string,
	slug string,
	files []discoveredUnitFile,
) (string, error) {
	if _, err := os.Stat(filepath.Join(agentDir, goUnitMainPackage)); err == nil {
		return "", fmt.Errorf("%s/ is reserved for Fused's generated Go unit entry point", goUnitMainPackage)
	}
	workDir, err := os.MkdirTemp("", "harnest-go-units-*")
	if err != nil {
		return "", err
	}
	defer os.RemoveAll(workDir)
	workDir = evalSymlinksOrAbs(workDir)
	realAgent := evalSymlinksOrAbs(agentDir)

	sdkDir := filepath.Join(workDir, "sdk", "go")
	if err := sdkgo.ExtractTo(sdkDir); err != nil {
		return "", fmt.Errorf("extract embedded Go unit SDK: %w", err)
	}
	modulePath, err := readGoModulePath(realAgent)
	if err != nil {
		return "", err
	}
	mainPath := filepath.Join(workDir, "main.go")
	if err := os.WriteFile(mainPath, []byte(renderGoUnitMain(modulePath, files)), 0644); err != nil {
		return "", err
	}
	buildRoot, overlayPath, modPath, err := prepareGoUnitBuildInputs(ctx, goBin, realAgent, workDir, sdkDir, mainPath)
	if err != nil {
		return "", err
	}
	binName := "units"
	if runtime.GOOS == "windows" {
		binName = "units.exe"
	}
	relBin := filepath.ToSlash(filepath.Join("compiled_units", slug, binName))
	absBin := filepath.Join(output, filepath.FromSlash(relBin))
	if err := os.MkdirAll(filepath.Dir(absBin), 0755); err != nil {
		return "", err
	}
	args := []string{
		"build", "-trimpath", "-ldflags=-s -w",
		"-modfile=" + modPath,
		"-overlay=" + overlayPath,
		"-o", absBin,
		"./" + goUnitMainPackage,
	}
	if _, err := runGoUnitTool(ctx, goBin, buildRoot, args); err != nil {
		return "", err
	}
	return relBin, nil
}

// renderGoUnitMain emits the generated Go main package registering every discovered unit file.
func renderGoUnitMain(modulePath string, files []discoveredUnitFile) string {
	folderSet := map[string]struct{}{}
	for _, f := range files {
		folderSet[f.folder] = struct{}{}
	}
	folders := make([]string, 0, len(folderSet))
	for folder := range folderSet {
		folders = append(folders, folder)
	}
	sort.Strings(folders)

	var b strings.Builder
	b.WriteString("// Code generated by Fused. DO NOT EDIT.\n\npackage main\n\nimport (\n")
	fmt.Fprintf(&b, "\tunit %q\n", goUnitSDKModule+"/unit")
	for _, folder := range folders {
		fmt.Fprintf(&b, "\th%s %q\n", folder, modulePath+"/"+folder)
	}
	b.WriteString(")\n\nfunc main() {\n\tunit.Run(\n")
	for _, f := range files {
		fmt.Fprintf(&b, "\t\tunit.Named(%q, h%s.%s).WithDoc(%q),\n", f.name, f.folder, f.variable, f.doc)
	}
	b.WriteString("\t)\n}\n")
	return b.String()
}

// readGoModulePath returns the agent's go.mod module path or the private fallback for single-file agents without go.mod.
func readGoModulePath(agentDir string) (string, error) {
	raw, err := os.ReadFile(filepath.Join(agentDir, "go.mod"))
	if os.IsNotExist(err) {
		return goUnitPrivateModule, nil
	}
	if err != nil {
		return "", err
	}
	match := goModuleLinePattern.FindStringSubmatch(string(raw))
	if len(match) < 2 {
		return "", fmt.Errorf("go.mod has no module declaration")
	}
	return match[1], nil
}

// prepareGoUnitBuildInputs writes overlay.json and a private build.mod pointing github.com/usefused/harnest/sdk/go at sdkDir.
func prepareGoUnitBuildInputs(
	ctx context.Context,
	goBin, realAgent, workDir, sdkDir, mainPath string,
) (string, string, string, error) {
	buildRoot, replacements, err := prepareGoModuleOverlay(realAgent, workDir)
	if err != nil {
		return "", "", "", err
	}
	replacements[filepath.Join(buildRoot, goUnitMainPackage, "main.go")] = mainPath
	overlayBytes, err := json.Marshal(map[string]any{"Replace": replacements})
	if err != nil {
		return "", "", "", err
	}
	overlayPath := filepath.Join(workDir, "overlay.json")
	if err := os.WriteFile(overlayPath, overlayBytes, 0644); err != nil {
		return "", "", "", err
	}
	modPath := filepath.Join(workDir, "build.mod")
	if err := copyPlainUnitFile(filepath.Join(buildRoot, "go.mod"), modPath); err != nil {
		return "", "", "", err
	}
	if fileExists(filepath.Join(buildRoot, "go.sum")) {
		_ = copyPlainUnitFile(filepath.Join(buildRoot, "go.sum"), filepath.Join(workDir, "build.sum"))
	}
	if err := pinGoModToEmbeddedSDK(ctx, goBin, buildRoot, modPath, sdkDir); err != nil {
		return "", "", "", err
	}
	return buildRoot, overlayPath, modPath, nil
}

// prepareGoModuleOverlay uses realAgent when go.mod exists, or creates a private module overlay for standalone Go unit files.
func prepareGoModuleOverlay(realAgent, workDir string) (string, map[string]string, error) {
	if fileExists(filepath.Join(realAgent, "go.mod")) {
		return realAgent, map[string]string{}, nil
	}
	modDir := filepath.Join(workDir, "module")
	if err := os.MkdirAll(modDir, 0755); err != nil {
		return "", nil, err
	}
	modContent := fmt.Sprintf("module %s\n\ngo 1.22\n", goUnitPrivateModule)
	if err := os.WriteFile(filepath.Join(modDir, "go.mod"), []byte(modContent), 0644); err != nil {
		return "", nil, err
	}
	replacements := map[string]string{}
	err := walkAgentGoFiles(realAgent, func(relPath, absPath string) {
		replacements[filepath.Join(modDir, filepath.FromSlash(relPath))] = absPath
	})
	return modDir, replacements, err
}

// walkAgentGoFiles visits all non-ignored .go files in root so private-module overlays include tools/ and lib/.
func walkAgentGoFiles(root string, visit func(relPath, absPath string)) error {
	return filepath.WalkDir(root, func(path string, entry os.DirEntry, err error) error {
		if err != nil {
			return nil
		}
		if path == root {
			return nil
		}
		if entry.IsDir() {
			if isSkippedBuildEntry(entry) {
				return filepath.SkipDir
			}
			return nil
		}
		if entry.Type()&os.ModeSymlink != 0 || !strings.HasSuffix(entry.Name(), ".go") || strings.HasSuffix(entry.Name(), "_test.go") {
			return nil
		}
		rel, err := filepath.Rel(root, path)
		if err == nil {
			visit(filepath.ToSlash(rel), path)
		}
		return nil
	})
}

// pinGoModToEmbeddedSDK makes relative replace directives absolute and pins sdk/go to the extracted embedded copy.
func pinGoModToEmbeddedSDK(ctx context.Context, goBin, buildRoot, modPath, sdkDir string) error {
	raw, err := runGoUnitTool(ctx, goBin, buildRoot, []string{"mod", "edit", "-json", modPath})
	if err != nil {
		return err
	}
	var parsed struct {
		Require []struct {
			Path string `json:"Path"`
		} `json:"Require"`
		Replace []struct {
			Old struct {
				Path    string `json:"Path"`
				Version string `json:"Version"`
			} `json:"Old"`
			New struct {
				Path string `json:"Path"`
			} `json:"New"`
		} `json:"Replace"`
	}
	if err := json.Unmarshal([]byte(raw), &parsed); err != nil {
		return fmt.Errorf("parse go mod edit -json: %w", err)
	}
	edits := collectGoModEdits(buildRoot, sdkDir, parsed.Require, parsed.Replace)
	args := append([]string{"mod", "edit"}, edits...)
	args = append(args, modPath)
	_, err = runGoUnitTool(ctx, goBin, buildRoot, args)
	return err
}

// collectGoModEdits builds -replace and -require flags so build.mod works cleanly outside the agent root.
func collectGoModEdits(
	buildRoot, sdkDir string,
	reqs []struct {
		Path string `json:"Path"`
	},
	replaces []struct {
		Old struct {
			Path    string `json:"Path"`
			Version string `json:"Version"`
		} `json:"Old"`
		New struct {
			Path string `json:"Path"`
		} `json:"New"`
	},
) []string {
	var edits []string
	for _, rep := range replaces {
		if rep.Old.Path == goUnitSDKModule {
			continue
		}
		if strings.HasPrefix(rep.New.Path, "./") || strings.HasPrefix(rep.New.Path, "../") {
			oldRef := rep.Old.Path
			if rep.Old.Version != "" {
				oldRef += "@" + rep.Old.Version
			}
			absTarget := evalSymlinksOrAbs(filepath.Join(buildRoot, filepath.FromSlash(rep.New.Path)))
			edits = append(edits, fmt.Sprintf("-replace=%s=%s", oldRef, absTarget))
		}
	}
	hasSDK := false
	for _, r := range reqs {
		if r.Path == goUnitSDKModule {
			hasSDK = true
			break
		}
	}
	if !hasSDK {
		edits = append(edits, "-require="+goUnitSDKModule+"@v0.0.0")
	}
	return append(edits, fmt.Sprintf("-replace=%s=%s", goUnitSDKModule, sdkDir))
}

// runGoUnitTool runs a Go toolchain subcommand with GOWORK=off and CGO_ENABLED=0 for reproducible static unit binaries.
func runGoUnitTool(ctx context.Context, goBin, workDir string, args []string) (string, error) {
	buildCtx, cancel := context.WithTimeout(ctx, unitBuildTimeout)
	defer cancel()
	cmd := exec.CommandContext(buildCtx, goBin, args...)
	cmd.Dir = workDir
	cmd.Env = append(cleanUnitBuildEnv(), "CGO_ENABLED=0", "GOWORK=off")
	var stdout, stderr bytes.Buffer
	cmd.Stdout = &stdout
	cmd.Stderr = &stderr
	if err := cmd.Run(); err != nil {
		return "", fmt.Errorf("go %s failed: %w\n%s", args[0], err, tailString(stderr.String(), maxBuildErrorTail))
	}
	return stdout.String(), nil
}

// evalSymlinksOrAbs resolves symlinks so Go -overlay paths match cmd.Dir even across macOS /var -> /private/var links.
func evalSymlinksOrAbs(path string) string {
	abs, err := filepath.Abs(path)
	if err != nil {
		return path
	}
	if resolved, err := filepath.EvalSymlinks(abs); err == nil {
		return resolved
	}
	return abs
}
