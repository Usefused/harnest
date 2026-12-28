// Bundles single-file TypeScript and JavaScript units (tools|tasks|cron|lifecycle/*.{ts,js}) into one ESM module matching v0.5.1.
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

	"harnest.dev/harnest/engine"
	"harnest.dev/harnest/internal/agentir"
	sdknode "harnest.dev/harnest/sdk/node"
)

const (
	// nodeSDKLibrary is the one package name TypeScript and JavaScript files import, bundled from the embedded SDK.
	nodeSDKLibrary      = "@harnest/sdk"
	nodeUnitRequireShim = "import{createRequire as __h}from'node:module';const require=__h(import.meta.url);"
)

var (
	nodeSkippedSuffixPattern = regexp.MustCompile(`\.(d|test|spec)\.[tj]s$`)
	nodeDefaultExportPattern = regexp.MustCompile(`(?m)^\s*export\s+default\b`)
)

// buildBuiltinNodeUnits discovers tools|tasks|cron|lifecycle/*.{ts,js}, bundles them with esbuild, and registers tools.
func buildBuiltinNodeUnits(
	ctx context.Context,
	agentDir string,
	output string,
	doc *agentir.Document,
	agentID string,
	slugPrefix string,
	settings engine.CompiledUnitProcess,
) (bool, error) {
	files, err := discoverNodeUnitFiles(agentDir)
	if err != nil {
		return false, err
	}
	if len(files) == 0 {
		return false, nil
	}
	if _, err := exec.LookPath("node"); err != nil {
		return false, fmt.Errorf("JavaScript and TypeScript units require Node.js 18 or newer on PATH")
	}
	esbuildBin, err := findEsbuildBinary(agentDir)
	if err != nil {
		return false, err
	}
	bundleRel, err := bundleNodeUnits(ctx, esbuildBin, agentDir, output, slugPrefix+"node", files, "")
	if err != nil {
		return false, err
	}
	mode := effectiveUnitMode(settings.Mode, "serve")
	timeout := effectiveUnitTimeout(settings.TimeoutSeconds)
	if err := describeAndRegisterUnitProgram(ctx, output, doc, agentID, "Node units", []string{"node", bundleRel}, mode, timeout); err != nil {
		return false, err
	}
	return true, nil
}

// discoverNodeUnitFiles loads project units plus validated extension sources in dependency order.
func discoverNodeUnitFiles(agentDir string) ([]discoveredUnitFile, error) {
	var found []discoveredUnitFile
	for _, spec := range unitFolders {
		files, err := nodeFolderFiles(agentDir, spec.folder, spec.folder, spec.kind)
		// A malformed module cannot be left out of the compiled agent.
		if err != nil {
			return nil, err
		}
		found = append(found, files...)
	}
	sort.Slice(found, func(i, j int) bool { return found[i].relPath < found[j].relPath })
	extensions, err := agentir.OrderedExtensionSpecs(agentDir)
	// Do not build or import files from an invalid extension.
	if err != nil {
		return nil, err
	}
	for _, ext := range extensions {
		units, err := nodeExtensionFiles(agentDir, ext)
		// Keep discovery atomic across all extension contributions.
		if err != nil {
			return nil, err
		}
		found = append(found, units...)
	}
	return found, nil
}

// nodeExtensionFiles imports a TypeScript package once and bundles only declared unit folders.
func nodeExtensionFiles(root string, ext agentir.ExtensionSpec) ([]discoveredUnitFile, error) {
	var files []discoveredUnitFile
	// The verified entrypoint may register providers and lifecycle callbacks on import.
	if ext.Language == "typescript" {
		rel := filepath.Join(ext.Path, "extension.ts")
		files = append(files, discoveredUnitFile{path: evalSymlinksOrAbs(filepath.Join(root, rel)), relPath: filepath.ToSlash(rel)})
	}
	for _, folder := range []string{"tools", "lifecycle"} {
		for _, dir := range ext.Contributes[folder] {
			kind := map[string]string{"tools": "tool", "lifecycle": "hook"}[folder]
			units, err := nodeFolderFiles(root, filepath.Join(ext.Path, dir), folder, kind)
			// Use the same unit validation for extension and project-owned files.
			if err != nil {
				return nil, err
			}
			files = append(files, units...)
		}
	}
	return files, nil
}

// nodeFolderFiles reads one public source folder and retains bundle-relative diagnostic paths.
func nodeFolderFiles(root, rel, folder, kind string) ([]discoveredUnitFile, error) {
	entries, err := os.ReadDir(filepath.Join(root, rel))
	// Top-level unit directories are optional.
	if os.IsNotExist(err) {
		return nil, nil
	}
	// Surface permission and filesystem errors instead of silently dropping a capability.
	if err != nil {
		return nil, err
	}
	var files []discoveredUnitFile
	for _, entry := range entries {
		// Exclude helpers, test modules, and symlinks.
		if !isNodeUnitEntry(entry) {
			continue
		}
		path := filepath.Join(rel, entry.Name())
		file, err := parseNodeUnitFile(filepath.Join(root, path), folder, kind)
		if err != nil {
			return nil, err
		}
		file.relPath = filepath.ToSlash(path)
		files = append(files, file)
	}
	return files, nil
}

// isNodeUnitEntry reports whether entry is a public .ts or .js unit source file excluding tests and .d.ts declarations.
func isNodeUnitEntry(entry os.DirEntry) bool {
	if entry.IsDir() || entry.Type()&os.ModeSymlink != 0 {
		return false
	}
	name := entry.Name()
	if !isPublicUnitFilename(name) || nodeSkippedSuffixPattern.MatchString(name) {
		return false
	}
	ext := strings.ToLower(filepath.Ext(name))
	return ext == ".ts" || ext == ".js"
}

// parseNodeUnitFile verifies the module filename and that it default-exports a unit.
func parseNodeUnitFile(path, folder, kind string) (discoveredUnitFile, error) {
	raw, err := os.ReadFile(path)
	if err != nil {
		return discoveredUnitFile{}, err
	}
	stem := strings.TrimSuffix(filepath.Base(path), filepath.Ext(path))
	if !unitNamePattern.MatchString(stem) {
		return discoveredUnitFile{}, fmt.Errorf("%s/%s: unit filename must be snake_case", folder, filepath.Base(path))
	}
	hasDefault := nodeDefaultExportPattern.Match(raw)
	// Require `export default` for single-unit files while allowing side-effect `lifecycle.*()` registrations in lifecycle/.
	if !hasDefault && folder != "lifecycle" {
		return discoveredUnitFile{}, fmt.Errorf("%s/%s must `export default %s({ ... })` from %s", folder, filepath.Base(path), kind, nodeSDKLibrary)
	}
	return discoveredUnitFile{
		name:             stem,
		kind:             kind,
		folder:           folder,
		path:             evalSymlinksOrAbs(path),
		relPath:          folder + "/" + filepath.Base(path),
		hasDefaultExport: hasDefault,
	}, nil
}

// findEsbuildBinary prefers the agent's local node_modules/.bin/esbuild before falling back to PATH.
func findEsbuildBinary(agentDir string) (string, error) {
	binName := "esbuild"
	if runtime.GOOS == "windows" {
		binName = "esbuild.cmd"
	}
	local := filepath.Join(agentDir, "node_modules", ".bin", binName)
	if fileExists(local) {
		return local, nil
	}
	if global, err := exec.LookPath("esbuild"); err == nil {
		return global, nil
	}
	return "", fmt.Errorf("JavaScript and TypeScript units are bundled with esbuild; run `harnest units sync` and `npm install` in the agent folder")
}

// bundleNodeUnits writes the generated entry module, extracts @harnest/sdk, and bundles units + optional appEntryPath into one ESM file.
func bundleNodeUnits(
	ctx context.Context,
	esbuildBin string,
	agentDir string,
	output string,
	slug string,
	files []discoveredUnitFile,
	appEntryPath string,
) (string, error) {
	workDir, err := os.MkdirTemp("", "harnest-node-units-*")
	if err != nil {
		return "", err
	}
	defer os.RemoveAll(workDir)
	workDir = evalSymlinksOrAbs(workDir)

	sdkDir := filepath.Join(workDir, "sdk", "node")
	if err := sdknode.ExtractTo(sdkDir); err != nil {
		return "", fmt.Errorf("extract embedded Node unit SDK: %w", err)
	}
	entryPath := filepath.Join(workDir, "main.mjs")
	if err := os.WriteFile(entryPath, []byte(renderNodeUnitEntry(files, appEntryPath)), 0644); err != nil {
		return "", err
	}
	relBundle := filepath.ToSlash(filepath.Join("compiled_units", slug, "units.mjs"))
	absBundle := filepath.Join(output, filepath.FromSlash(relBundle))
	if err := os.MkdirAll(filepath.Dir(absBundle), 0755); err != nil {
		return "", err
	}
	if err := runEsbuild(ctx, esbuildBin, agentDir, entryPath, sdkDir, absBundle); err != nil {
		return "", err
	}
	return relBundle, nil
}

// renderNodeUnitEntry generates the ESM entrypoint registering folder units, lifecycle modules, and optional agent.ts/agent.js root.
func renderNodeUnitEntry(files []discoveredUnitFile, appEntryPath string) string {
	var b strings.Builder
	b.WriteString("// Code generated by Fused. DO NOT EDIT.\n")
	fmt.Fprintf(&b, "import { buildNodeAppWorker, isUnit, run } from %q;\n", nodeSDKLibrary)
	for i, f := range files {
		quoted, _ := json.Marshal(f.path)
		// Import side-effect lifecycle modules directly when they do not export a default unit.
		if !f.hasDefaultExport {
			fmt.Fprintf(&b, "import %s;\n", string(quoted))
			continue
		}
		fmt.Fprintf(&b, "import unit%d from %s;\n", i, string(quoted))
	}
	if appEntryPath != "" {
		quotedApp, _ := json.Marshal(evalSymlinksOrAbs(appEntryPath))
		fmt.Fprintf(&b, "import * as appMod from %s;\n", string(quotedApp))
	}
	b.WriteString("\nconst folderUnits = [\n")
	for i, f := range files {
		if !f.hasDefaultExport {
			continue
		}
		nameJSON, _ := json.Marshal(f.name)
		relJSON, _ := json.Marshal(f.relPath)
		fmt.Fprintf(&b, "  [%s, unit%d, %s],\n", string(nameJSON), i, string(relJSON))
	}
	b.WriteString("];\n")
	b.WriteString("for (const [, unit, file] of folderUnits) {\n")
	b.WriteString("  if (!isUnit(unit)) throw new Error(`${file} must default-export tool(), task(), cron(), or hook()`);\n")
	b.WriteString("}\n")
	if appEntryPath != "" {
		b.WriteString("const appRoot = appMod.default ?? appMod.rootAgent ?? appMod.app ?? appMod.agent ?? appMod.graph;\n")
		b.WriteString("const worker = buildNodeAppWorker(folderUnits.map(([name, unit]) => [name, unit]), appRoot);\n")
	} else {
		b.WriteString("const worker = buildNodeAppWorker(folderUnits.map(([name, unit]) => [name, unit]));\n")
	}
	b.WriteString("await run(worker.units, { appDescription: worker.appDescription });\n")
	return b.String()
}

// runEsbuild invokes esbuild to bundle the generated entry module and its dependencies into a single ESM file.
func runEsbuild(ctx context.Context, esbuildBin, agentDir, entryPath, sdkDir, outBundle string) error {
	buildCtx, cancel := context.WithTimeout(ctx, unitBuildTimeout)
	defer cancel()
	args := []string{
		entryPath,
		"--bundle",
		"--platform=node",
		"--format=esm",
		"--target=node18",
		"--outfile=" + outBundle,
		"--alias:" + nodeSDKLibrary + "=" + sdkDir,
		"--log-level=error",
		"--banner:js=" + nodeUnitRequireShim,
	}
	cmd := exec.CommandContext(buildCtx, esbuildBin, args...)
	cmd.Dir = agentDir
	cmd.Env = cleanUnitBuildEnv()
	var stderr bytes.Buffer
	cmd.Stderr = &stderr
	if err := cmd.Run(); err != nil {
		return fmt.Errorf("esbuild failed: %w\n%s", err, tailString(stderr.String(), maxBuildErrorTail))
	}
	return nil
}
