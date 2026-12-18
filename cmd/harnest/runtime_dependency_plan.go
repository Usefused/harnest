// Works out the runtime packages an agent needs from its agents, MCP clients, extensions, and packages.

package main

import (
	"fmt"
	"os"
	"path/filepath"
	"sort"
	"strings"

	"github.com/pelletier/go-toml/v2"

	"harnest.dev/harnest/engine"
	"harnest.dev/harnest/internal/packbinary"
)

const (
	runtimeRequirementsLockFile = "harnest-runtime.lock"
	maxDependencyFileBytes      = 16 * 1024 * 1024
)

// runtimeDependencyPlan is the filesystem-only input used before Python imports.
type runtimeDependencyPlan struct {
	ProjectFiles          []string
	CompileRequirements   []string
	HasMCP                bool
	HasCron               bool
	HasPostgres           bool
	HasRedis              bool
	HasA2A                bool
	HasTelemetry          bool
	CustomEvalOnly        bool
	EvalGroup             bool
	PackDigest            string
	PackWheelsDir         string
	PackWheels            []packbinary.WheelEntry
	PackRequirements      []string
	PackExtensionProjects []string
	// rootDocument is the agent's decoded pyproject.toml, read once per plan.
	rootDocument map[string]any
}

// capabilityFingerprintBytes encodes detected optional extra flags for cache and lock digests.
func (p runtimeDependencyPlan) capabilityFingerprintBytes() []byte {
	return []byte{
		0,
		byte(boolByte(p.HasMCP)),
		byte(boolByte(p.HasCron)),
		byte(boolByte(p.HasPostgres)),
		byte(boolByte(p.HasRedis)),
		byte(boolByte(p.HasA2A)),
		byte(boolByte(p.HasTelemetry)),
	}
}

// attachEmbeddedPackPlan binds pack-owned wheels, requirements, and extension projects to a dependency plan.
func attachEmbeddedPackPlan(plan *runtimeDependencyPlan, embedded *packbinary.LoadedPack) {
	if embedded == nil {
		return
	}
	plan.PackDigest = embedded.Manifest.Digest
	if len(embedded.Manifest.Wheels) > 0 {
		plan.PackWheelsDir = embedded.WheelsDir()
		plan.PackWheels = append([]packbinary.WheelEntry{}, embedded.Manifest.Wheels...)
	}
	plan.PackRequirements = append([]string{}, embedded.Manifest.Requirements...)
	plan.PackExtensionProjects = embedded.ExtensionProjectFiles()
}

// inspectRuntimeDependencyPlan joins declared dependencies without guessing a
// queue backend before Python storage factories are loaded.
func inspectRuntimeDependencyPlan(bundle engine.Bundle) (runtimeDependencyPlan, error) {
	rootProject := filepath.Join(bundle.Directory, bundle.Config.Spec.Runtime.DependencyFile)
	document, err := readProjectDocument(rootProject, "agent")
	if err != nil {
		return runtimeDependencyPlan{}, err
	}
	if _, err := projectDocumentRequirements(document, "agent"); err != nil {
		return runtimeDependencyPlan{}, err
	}
	_, projectFiles, err := extensionRuntimeRequirements(bundle.Directory)
	if err != nil {
		return runtimeDependencyPlan{}, err
	}
	_, err = hasAuthoredTasks(bundle.Directory)
	if err != nil {
		return runtimeDependencyPlan{}, err
	}
	hasMCP, err := hasProjectMCP(bundle.Directory)
	if err != nil {
		return runtimeDependencyPlan{}, err
	}
	features, err := detectOptionalRuntimeFeatures(bundle, document, projectFiles)
	if err != nil {
		return runtimeDependencyPlan{}, err
	}
	return runtimeDependencyPlan{
		ProjectFiles: append([]string{rootProject}, projectFiles...),
		HasMCP:       hasMCP,
		HasCron:      features.HasCron,
		HasPostgres:  features.HasPostgres,
		HasRedis:     features.HasRedis,
		HasA2A:       features.HasA2A,
		HasTelemetry: features.HasTelemetry,
		rootDocument: document,
	}, nil
}

// hasProjectMCP combines authored agents with package-contributed MCP clients.
func hasProjectMCP(root string) (bool, error) {
	found, err := hasAuthoredMCP(root)
	if err != nil || found {
		return found, err
	}
	// Scan canonical Agent Plugin and Harnest Extension directories for declarative or Python MCP usage.
	for _, folder := range []string{"agent-plugins", "extensions"} {
		found, err := hasPackagedMCP(filepath.Join(root, folder))
		if err != nil || found {
			return found, err
		}
	}
	return false, nil
}

// readProjectDocument reads and decodes one pyproject.toml, naming its owner in errors.
func readProjectDocument(path, owner string) (map[string]any, error) {
	contents, err := readRegularDependencyFile(path)
	if err != nil {
		return nil, fmt.Errorf("read %s pyproject.toml: %w", owner, err)
	}
	var document map[string]any
	if err := toml.Unmarshal(contents, &document); err != nil {
		return nil, fmt.Errorf("parse %s pyproject.toml: %w", owner, err)
	}
	return document, nil
}

// projectRuntimeRequirements reads only static PEP 621 runtime dependencies.
func projectRuntimeRequirements(path, owner string) ([]string, error) {
	document, err := readProjectDocument(path, owner)
	if err != nil {
		return nil, err
	}
	return projectDocumentRequirements(document, owner)
}

// projectDocumentRequirements validates the static dependency list of a decoded project.
func projectDocumentRequirements(document map[string]any, owner string) ([]string, error) {
	project := tomlTable(document["project"])
	if len(project) == 0 {
		return nil, fmt.Errorf("%s pyproject.toml must define a PEP 621 [project] table", owner)
	}
	dynamic, err := strictStringList(project["dynamic"], "[project].dynamic", true)
	if err != nil {
		return nil, fmt.Errorf("%s pyproject.toml: %w", owner, err)
	}
	if containsString(dynamic, "dependencies") {
		return nil, fmt.Errorf("%s dependencies must be static PEP 621 metadata", owner)
	}
	dependencies, err := strictStringList(project["dependencies"], "[project].dependencies", true)
	if err != nil {
		return nil, fmt.Errorf("%s pyproject.toml: %w", owner, err)
	}
	return dependencies, nil
}

// extensionRuntimeRequirements collects only canonical executable extensions.
func extensionRuntimeRequirements(root string) ([]string, []string, error) {
	requirements, projects, err := packageRuntimeRequirements(filepath.Join(root, "extensions"))
	if err != nil {
		return nil, nil, err
	}
	sort.Strings(projects)
	return requirements, projects, nil
}

// packageRuntimeRequirements inspects canonical manifest-bearing packages.
func packageRuntimeRequirements(directory string) ([]string, []string, error) {
	entries, err := optionalRegularDirectoryEntries(directory)
	if err != nil {
		return nil, nil, err
	}
	var requirements, projects []string
	for _, entry := range entries {
		if strings.HasPrefix(entry.Name(), ".") || strings.HasPrefix(entry.Name(), "_") {
			continue
		}
		if !entry.IsDir() {
			continue // Legacy lifecycle files are validated by the Python layout resolver.
		}
		values, project, found, projectErr := extensionRuntimeProject(directory, entry)
		if projectErr != nil {
			return nil, nil, projectErr
		}
		if !found {
			continue
		}
		requirements = append(requirements, values...)
		projects = append(projects, project)
	}
	sort.Strings(projects)
	return requirements, projects, nil
}

// extensionRuntimeProject resolves one manifest-owned optional dependency file.
func extensionRuntimeProject(
	directory string, entry os.DirEntry,
) ([]string, string, bool, error) {
	extensionDirectory := filepath.Join(directory, entry.Name())
	if !entry.IsDir() {
		return nil, "", false, fmt.Errorf("extension path must be a directory: %s", extensionDirectory)
	}
	manifest := filepath.Join(extensionDirectory, "extension.yaml")
	found, err := regularDependencyPathExists(manifest, "extension manifest")
	if err != nil || !found {
		return nil, "", false, err
	}
	project := filepath.Join(extensionDirectory, "pyproject.toml")
	found, err = regularDependencyPathExists(project, "extension pyproject.toml")
	if err != nil || !found {
		return nil, "", false, err
	}
	values, err := projectRuntimeRequirements(project, "extension "+entry.Name())
	return values, project, true, err
}

// regularDependencyPathExists distinguishes an absent optional file from I/O failure.
func regularDependencyPathExists(path, label string) (bool, error) {
	info, err := os.Lstat(path)
	if os.IsNotExist(err) {
		return false, nil
	} else if err != nil {
		return false, fmt.Errorf("inspect %s: %w", label, err)
	}
	if !info.Mode().IsRegular() {
		return false, fmt.Errorf("%s must be a regular file, not a symlink or directory: %s", label, path)
	}
	return true, nil
}

// hasAuthoredTasks mirrors Python's public tasks/*.py discovery without imports.
func hasAuthoredTasks(root string) (bool, error) {
	directory := filepath.Join(root, "tasks")
	entries, err := optionalRegularDirectoryEntries(directory)
	if err != nil {
		return false, err
	}
	for _, entry := range entries {
		name := entry.Name()
		if strings.HasPrefix(name, ".") || strings.HasPrefix(name, "_") {
			continue
		}
		if entry.Type()&os.ModeSymlink != 0 || !entry.Type().IsRegular() || filepath.Ext(name) != ".py" {
			return false, fmt.Errorf("unexpected resource in tasks directory: %s\n\nWhat Harnest expects: real Python (.py) files directly inside tasks/, with one declared task per file; links and subfolders are not supported.\nHow to fix: put each task in its own .py file. Move notes, backups, and unused examples outside tasks/ or give them an _ prefix, such as _notes.md. A link must be replaced by a real file, not just renamed", filepath.Join(directory, name))
		}
		return true, nil
	}
	return false, nil
}

// hasAuthoredMCP follows only agent-owned subagent folders for MCP capability use.
func hasAuthoredMCP(root string) (bool, error) {
	found, err := hasActivePythonResource(filepath.Join(root, "mcp"))
	if err != nil || found {
		return found, err
	}
	return hasSubagentMCP(filepath.Join(root, "subagents"))
}

// hasSubagentMCP traverses folder agents while allowing flat agents without owned resources.
func hasSubagentMCP(subagents string) (bool, error) {
	entries, err := optionalRegularDirectoryEntries(subagents)
	if err != nil {
		return false, err
	}
	for _, entry := range entries {
		if strings.HasPrefix(entry.Name(), ".") || strings.HasPrefix(entry.Name(), "_") {
			continue
		}
		path := filepath.Join(subagents, entry.Name())
		folder, err := subagentDependencyFolder(entry, path)
		if err != nil {
			return false, err
		}
		if !folder {
			continue
		}
		found, err := hasAuthoredMCP(path)
		if err != nil || found {
			return found, err
		}
	}
	return false, nil
}

// subagentDependencyFolder preserves both authored layouts without following links.
func subagentDependencyFolder(entry os.DirEntry, path string) (bool, error) {
	// Flat subagents are emitted by harnest add and cannot own nested MCP folders.
	if entry.Type().IsRegular() && filepath.Ext(entry.Name()) == ".py" {
		return false, nil
	}
	if entry.Type()&os.ModeSymlink != 0 || !entry.IsDir() {
		return false, fmt.Errorf("subagent dependency path must be a regular directory or Python file: %s", path)
	}
	return true, nil
}

// hasActivePythonResource recognizes one direct convention folder without imports.
func hasActivePythonResource(directory string) (bool, error) {
	entries, err := optionalRegularDirectoryEntries(directory)
	if err != nil {
		return false, err
	}
	for _, entry := range entries {
		name := entry.Name()
		if strings.HasPrefix(name, ".") || strings.HasPrefix(name, "_") {
			continue
		}
		if entry.Type()&os.ModeSymlink != 0 || !entry.Type().IsRegular() || filepath.Ext(name) != ".py" {
			return false, fmt.Errorf("unexpected resource in mcp directory: %s", filepath.Join(directory, name))
		}
		return true, nil
	}
	return false, nil
}

// hasPackagedMCP recognizes declarative Agent Plugins and extension content.
func hasPackagedMCP(directory string) (bool, error) {
	entries, err := optionalRegularDirectoryEntries(directory)
	if err != nil {
		return false, err
	}
	for _, entry := range entries {
		if strings.HasPrefix(entry.Name(), ".") || strings.HasPrefix(entry.Name(), "_") {
			continue
		}
		if !entry.IsDir() {
			continue
		}
		packageRoot := filepath.Join(directory, entry.Name())
		found, err := packageUsesMCP(packageRoot)
		if err != nil || found {
			return found, err
		}
	}
	return false, nil
}

// packageUsesMCP checks only manifest-owned paths that activate MCP behavior.
func packageUsesMCP(root string) (bool, error) {
	manifest, err := regularDependencyPathExists(filepath.Join(root, "mcp.json"), "Agent Plugin MCP manifest")
	if err != nil || manifest {
		return manifest, err
	}
	return hasActivePythonResource(filepath.Join(root, "mcp"))
}

// optionalRegularDirectoryEntries rejects symlink roots before bounded discovery.
func optionalRegularDirectoryEntries(path string) ([]os.DirEntry, error) {
	info, err := os.Lstat(path)
	if os.IsNotExist(err) {
		return nil, nil
	}
	if err != nil {
		return nil, fmt.Errorf("inspect optional runtime directory %s: %w", path, err)
	}
	if info.Mode()&os.ModeSymlink != 0 || !info.IsDir() {
		return nil, fmt.Errorf("runtime dependency path must be a regular directory: %s", path)
	}
	return os.ReadDir(path)
}

// readRegularDependencyFile prevents dependency metadata from escaping the bundle.
func readRegularDependencyFile(path string) ([]byte, error) {
	info, err := os.Lstat(path)
	if err != nil {
		return nil, err
	}
	if info.Mode()&os.ModeSymlink != 0 || !info.Mode().IsRegular() {
		return nil, fmt.Errorf("dependency file must be regular: %s", path)
	}
	if info.Size() > maxDependencyFileBytes {
		return nil, fmt.Errorf(
			"dependency file exceeds %d bytes: %s", maxDependencyFileBytes, path,
		)
	}
	return os.ReadFile(path)
}

// strictStringList rejects TOML shapes that could otherwise hide dependencies.
func strictStringList(value any, label string, optional bool) ([]string, error) {
	if value == nil && optional {
		return nil, nil
	}
	items, ok := value.([]any)
	if !ok {
		return nil, fmt.Errorf("%s must be a list of strings", label)
	}
	result := make([]string, 0, len(items))
	for _, item := range items {
		text, ok := item.(string)
		if !ok || strings.TrimSpace(text) == "" {
			return nil, fmt.Errorf("%s must contain only non-empty strings", label)
		}
		result = append(result, text)
	}
	return result, nil
}

func containsString(values []string, expected string) bool {
	for _, value := range values {
		if value == expected {
			return true
		}
	}
	return false
}

// replaceRegularFile atomically replaces generated dependency state without following links.
func replaceRegularFile(path string, contents []byte) error {
	return replaceRegularFileMode(path, contents, 0o600)
}

// replaceRegularFileMode applies final permissions before the atomic publication rename.
func replaceRegularFileMode(path string, contents []byte, mode os.FileMode) error {
	directory := filepath.Dir(path)
	temporary, err := os.CreateTemp(directory, ".harnest-dependencies-*")
	if err != nil {
		return err
	}
	temporaryPath := temporary.Name()
	removeTemporary := true
	defer func() {
		_ = temporary.Close()
		if removeTemporary {
			_ = os.Remove(temporaryPath)
		}
	}()
	if _, err := temporary.Write(contents); err != nil {
		return err
	}
	if err := temporary.Chmod(mode); err != nil {
		return err
	}
	if err := temporary.Close(); err != nil {
		return err
	}
	if err := os.Rename(temporaryPath, path); err != nil {
		return err
	}
	removeTemporary = false
	return nil
}

// hasEvalDependencyGroup leaves package metadata and nested group expansion to uv.
func hasEvalDependencyGroup(document map[string]any) bool {
	_, present := tomlTable(document["dependency-groups"])["eval"]
	return present
}
