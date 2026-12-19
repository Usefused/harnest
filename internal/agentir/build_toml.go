// Package agentir parses and discovers polyglot tools/<name>/build.toml manifests for Fused bundles.
package agentir

import (
	"bytes"
	"fmt"
	"io/fs"
	"os"
	"path/filepath"
	"slices"
	"sort"
	"strings"

	"github.com/pelletier/go-toml/v2"
)

// BuildManifest declares how Fused compiles and runs a polyglot tool in tools/.
type BuildManifest struct {
	Build       []string       `toml:"build"`
	Artifact    string         `toml:"artifact"`
	Command     []string       `toml:"command"`
	Mode        string         `toml:"mode"`
	Runtime     string         `toml:"runtime"`
	SourceDir   string         `toml:"source_dir"`
	Name        string         `toml:"name"`
	Description string         `toml:"description"`
	InputSchema map[string]any `toml:"input_schema"`
}

// DiscoveredBuildUnit pairs a validated build.toml manifest with its resolved bundle location.
type DiscoveredBuildUnit struct {
	ID           string
	ManifestPath string
	WorkDir      string
	RelDir       string
	Manifest     BuildManifest
}

// LoadBuildManifest reads, decodes, normalizes, and validates one build.toml manifest file.
func LoadBuildManifest(path string) (BuildManifest, error) {
	raw, err := os.ReadFile(path)
	if err != nil {
		return BuildManifest{}, fmt.Errorf("read %s: %w", path, err)
	}
	var manifest BuildManifest
	dec := toml.NewDecoder(bytes.NewReader(raw))
	dec.DisallowUnknownFields()
	if err := dec.Decode(&manifest); err != nil {
		return BuildManifest{}, fmt.Errorf("parse %s: %w", path, err)
	}
	if err := NormalizeAndValidateBuildManifest(&manifest); err != nil {
		return BuildManifest{}, fmt.Errorf("invalid %s: %w", path, err)
	}
	return manifest, nil
}

// NormalizeAndValidateBuildManifest applies runtime/mode/command defaults and enforces safe path and token invariants.
func NormalizeAndValidateBuildManifest(m *BuildManifest) error {
	m.Artifact = strings.TrimSpace(m.Artifact)
	// Require a relative artifact path so Fused knows which compiled output to bundle.
	if m.Artifact == "" || !isSafeRelativeUnitPath(m.Artifact) {
		return fmt.Errorf("artifact %q must be a relative path inside the tool directory", m.Artifact)
	}
	m.SourceDir = strings.TrimSpace(m.SourceDir)
	// Keep optional source_dir contained inside the tool directory.
	if m.SourceDir != "" && !isSafeRelativeUnitPath(m.SourceDir) {
		return fmt.Errorf("source_dir %q must be a relative path inside the tool directory", m.SourceDir)
	}
	if err := validateBuildTokens("build", m.Build); err != nil {
		return err
	}
	if err := normalizeBuildRuntimeAndMode(m); err != nil {
		return err
	}
	return normalizeBuildCommand(m)
}

// normalizeBuildRuntimeAndMode sets default runtime (wasm for .wasm artifacts, else process_unit) and execution mode.
func normalizeBuildRuntimeAndMode(m *BuildManifest) error {
	m.Runtime = strings.ToLower(strings.TrimSpace(m.Runtime))
	// Infer WASM runtime automatically when artifact ends in .wasm unless overridden.
	if m.Runtime == "" {
		if strings.HasSuffix(strings.ToLower(m.Artifact), ".wasm") {
			m.Runtime = "wasm"
		} else {
			m.Runtime = "process_unit"
		}
	}
	if m.Runtime != "process_unit" && m.Runtime != "wasm" {
		return fmt.Errorf("unsupported runtime %q (expected process_unit or wasm)", m.Runtime)
	}
	m.Mode = strings.ToLower(strings.TrimSpace(m.Mode))
	if m.Mode == "" {
		m.Mode = "exec"
	}
	if m.Mode != "exec" && m.Mode != "serve" {
		return fmt.Errorf("unsupported mode %q (expected exec or serve)", m.Mode)
	}
	return nil
}

// normalizeBuildCommand defaults process_unit command to ["{artifact}"] and enforces placeholder presence.
func normalizeBuildCommand(m *BuildManifest) error {
	// WASM artifacts execute in-process via wazero and do not use a subprocess command.
	if m.Runtime == "wasm" {
		return nil
	}
	if len(m.Command) == 0 {
		m.Command = []string{"{artifact}"}
		return nil
	}
	if err := validateBuildTokens("command", m.Command); err != nil {
		return err
	}
	// Require {artifact} so Fused can relocate the packaged artifact inside standalone executables.
	if !slices.Contains(m.Command, "{artifact}") {
		return fmt.Errorf("command must include a separate {artifact} token")
	}
	return nil
}

// validateBuildTokens ensures every argument token is non-empty and single-line without shell injection characters.
func validateBuildTokens(field string, tokens []string) error {
	for _, tok := range tokens {
		if tok == "" || strings.ContainsAny(tok, "\x00\r\n") {
			return fmt.Errorf("%s arguments must be non-empty single-line strings", field)
		}
	}
	return nil
}

// isSafeRelativeUnitPath checks that value is a portable slash-separated relative path without escapes or dotfiles.
func isSafeRelativeUnitPath(value string) bool {
	if value == "." || !fs.ValidPath(value) || strings.ContainsAny(value, "\\:\x00\r\n") {
		return false
	}
	for _, part := range strings.Split(value, "/") {
		// Reject dot-segments or hidden folders to keep packaged artifacts clean and portable.
		if strings.HasPrefix(part, ".") || part == "node_modules" {
			return false
		}
	}
	return true
}

// DiscoverToolBuildManifests finds tools/build.toml and tools/<name>/build.toml inside baseDir safely.
func DiscoverToolBuildManifests(baseDir string) ([]DiscoveredBuildUnit, error) {
	if strings.TrimSpace(baseDir) == "" {
		return nil, nil
	}
	absBase, err := canonicalBaseDir(baseDir)
	if err != nil {
		return nil, err
	}
	toolsDir, ok := resolveContainedEntry(absBase, filepath.Join(absBase, "tools"))
	if !ok {
		return nil, nil
	}
	var units []DiscoveredBuildUnit
	if rootUnit, found, err := loadToolManifestAt(absBase, toolsDir, "tools", "tools"); err != nil {
		return nil, err
	} else if found {
		units = append(units, rootUnit)
	}
	subUnits, err := scanToolSubdirManifests(absBase, toolsDir)
	if err != nil {
		return nil, err
	}
	return append(units, subUnits...), nil
}

// scanToolSubdirManifests inspects immediate public subdirectories under tools/ for build.toml files.
func scanToolSubdirManifests(absBase, toolsDir string) ([]DiscoveredBuildUnit, error) {
	entries, err := os.ReadDir(toolsDir)
	if err != nil {
		return nil, nil
	}
	names := make([]string, 0, len(entries))
	for _, entry := range entries {
		// Skip non-directories and hidden or underscore-prefixed example folders.
		if !entry.IsDir() || !isPublicEntryName(entry.Name()) {
			continue
		}
		names = append(names, entry.Name())
	}
	sort.Strings(names)
	var units []DiscoveredBuildUnit
	for _, name := range names {
		subDir := filepath.Join(toolsDir, name)
		unit, found, err := loadToolManifestAt(absBase, subDir, name, "tools/"+name)
		if err != nil {
			return nil, err
		}
		if found {
			units = append(units, unit)
		}
	}
	return units, nil
}

// loadToolManifestAt loads and containment-checks build.toml inside dir when present.
func loadToolManifestAt(absBase, dir, id, relDir string) (DiscoveredBuildUnit, bool, error) {
	manifestCand := filepath.Join(dir, "build.toml")
	if _, err := os.Stat(manifestCand); err != nil {
		return DiscoveredBuildUnit{}, false, nil
	}
	resolvedManifest, ok := resolveContainedEntry(absBase, manifestCand)
	if !ok {
		return DiscoveredBuildUnit{}, false, nil
	}
	manifest, err := LoadBuildManifest(resolvedManifest)
	if err != nil {
		return DiscoveredBuildUnit{}, false, err
	}
	workDirCand := dir
	if manifest.SourceDir != "" {
		workDirCand = filepath.Join(dir, filepath.FromSlash(manifest.SourceDir))
	}
	resolvedWorkDir, ok := resolveContainedEntry(absBase, workDirCand)
	if !ok {
		return DiscoveredBuildUnit{}, false, fmt.Errorf("%s: work directory %q escapes bundle or does not exist", relDir, workDirCand)
	}
	return DiscoveredBuildUnit{
		ID:           id,
		ManifestPath: resolvedManifest,
		WorkDir:      resolvedWorkDir,
		RelDir:       relDir,
		Manifest:     manifest,
	}, true, nil
}
