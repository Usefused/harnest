// Selects the files reachable from the final native IR for standalone executables.
package main

import (
	"path"
	"path/filepath"
	"strings"

	"harnest.dev/harnest/internal/agentir"
)

// nativeAssetFilter keeps dynamic project resources when workers can read paths outside the IR.
func nativeAssetFilter(doc *agentir.Document) func(string) bool {
	return nativeAssetFilterForMode(doc, false)
}

// nativeAssetFilterForMode builds the archive asset filter while omitting sidecar Go binaries when linked single-process.
func nativeAssetFilterForMode(doc *agentir.Document, inProcessGo bool) func(string) bool {
	files := map[string]bool{
		"agent-ir.json": true,
	}
	// Retain sidecar Go binaries only when the launcher was not linked with user Go packages in-process.
	if !inProcessGo {
		files[".harnest/go-app.json"] = true
		files[".harnest/bin/agent-app"] = true
		files[".harnest/bin/agent-app.exe"] = true
	}
	for _, agent := range doc.Agents {
		if instr := agent.Instruction; instr != nil && instr.File != nil {
			files[path.Clean(filepath.ToSlash(*instr.File))] = true
		}
	}
	var resourceDirs []string
	for _, skill := range doc.Skills {
		dir := path.Clean(filepath.ToSlash(skill.Path))
		if strings.EqualFold(path.Ext(dir), ".md") {
			files[dir] = true
			dir = path.Dir(dir)
		} else {
			files[path.Join(dir, "SKILL.md")] = true
		}
		// The skill loader permits any nested resource when no allowlist is declared.
		if len(skill.Resources) == 0 {
			resourceDirs = append(resourceDirs, dir)
		}
		for _, res := range skill.Resources {
			files[path.Join(dir, filepath.ToSlash(res))] = true
		}
	}
	return selectUnitAssets(doc, files, resourceDirs, inProcessGo)
}

// selectUnitAssets includes exact compiled module paths and preserves dynamic worker imports.
// Studio also needs the original sources for its read-only project view.
func selectUnitAssets(doc *agentir.Document, files map[string]bool, resourceDirs []string, inProcessGo bool) func(string) bool {
	dynamic := needsProjectFiles(doc)
	for _, unit := range doc.UnitRuntimes() {
		if unit.Kind == "wasm" && unit.Module != nil {
			files[path.Clean(filepath.ToSlash(*unit.Module))] = true
		}
		if unit.Kind == "process_unit" && !recordCompiledCommand(files, unit.Command) {
			dynamic = true
		}
	}
	return runtimeFileFilter(files, resourceDirs, dynamic, inProcessGo)
}

// runtimeFileFilter preserves files reachable through runtime lookups while excluding build-only artifacts.
func runtimeFileFilter(files map[string]bool, resourceDirs []string, dynamic, inProcessGo bool) func(string) bool {
	return func(name string) bool {
		// Always exclude sidecar Go binaries when user Go code was already linked into the launcher binary.
		if inProcessGo && isSidecarGoArtifact(name) {
			return false
		}
		if files[name] {
			return true
		}
		// Compiler-only Python discovery and stale worker outputs never run in an executable.
		if name == "sdk/python/harnest/sdk/describe.py" || strings.HasPrefix(name, "compiled_units/") {
			return false
		}
		return inResourceDirs(name, resourceDirs) || dynamic
	}
}

// isSidecarGoArtifact reports whether a relative bundle path is a linked-away Go sidecar output.
func isSidecarGoArtifact(name string) bool {
	return name == ".harnest/go-app.json" ||
		name == ".harnest/bin/agent-app" ||
		name == ".harnest/bin/agent-app.exe"
}

// inResourceDirs reports whether a relative path falls inside any declared runtime resource directory.
func inResourceDirs(name string, resourceDirs []string) bool {
	for _, dir := range resourceDirs {
		// A dot entry keeps the entire project tree for opaque runtime lookups.
		if dir == "." || strings.HasPrefix(name, dir+"/") {
			return true
		}
	}
	return false
}

// recordCompiledCommand recognizes generated Go, Node and custom unit artifacts in command arguments.
func recordCompiledCommand(files map[string]bool, command []string) bool {
	found := false
	for _, arg := range command {
		name := path.Clean(strings.ReplaceAll(arg, "\\", "/"))
		if strings.HasPrefix(name, "compiled_units/") {
			files[name] = true
			found = true
		}
	}
	return found
}

// needsProjectFiles preserves resources used by opaque code, local services or the Playground.
func needsProjectFiles(doc *agentir.Document) bool {
	if doc.Runtime.Python.Required || doc.Runtime.Server.Playground || len(doc.Sandboxes) > 0 {
		return true
	}
	for _, server := range doc.MCPServers {
		if server.Transport == "stdio" {
			return true
		}
	}
	return false
}
