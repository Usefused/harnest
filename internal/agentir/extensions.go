// Package agentir discovers, validates, topologically orders, and merges extensions/<name>/extension.yaml packages.
package agentir

import (
	"bytes"
	"crypto/sha256"
	"encoding/binary"
	"encoding/hex"
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"regexp"
	"sort"
	"strings"
	"unicode/utf8"

	"gopkg.in/yaml.v3"

	"harnest.dev/harnest/schemas"
)

const (
	extensionAPIVersion       = "harnest.dev/v1alpha1"
	extensionKind             = "Extension"
	maxExtensionManifestBytes = 1024 * 1024
)

var (
	extensionNamePattern     = regexp.MustCompile(`^[A-Za-z_][A-Za-z0-9_]*$`)
	extensionSemverPattern   = regexp.MustCompile(`^(0|[1-9][0-9]*)\.(0|[1-9][0-9]*)\.(0|[1-9][0-9]*)(?:-(?:0|[1-9][0-9]*|[0-9]*[A-Za-z-][0-9A-Za-z-]*)(?:\.(?:0|[1-9][0-9]*|[0-9]*[A-Za-z-][0-9A-Za-z-]*))*)?(?:\+[0-9A-Za-z-]+(?:\.[0-9A-Za-z-]+)*)?$`)
	contributionPathPattern  = regexp.MustCompile(`^[A-Za-z0-9][A-Za-z0-9_.-]*(?:/[A-Za-z0-9][A-Za-z0-9_.-]*)*$`)
	extensionContributionSet = []string{"lifecycle", "mcp", "skills", "subagents", "tools"}
	contentCapabilityByKind  = map[string]string{
		"mcp":       "content.mcp",
		"skills":    "content.skills",
		"subagents": "content.subagents",
		"tools":     "content.tools",
	}
	reservedContributionRoots = map[string]bool{
		"README.md":      true,
		"extension.py":   true,
		"extension.go":   true,
		"extension.ts":   true,
		"extension.yaml": true,
		"go.mod":         true,
		"go.sum":         true,
		"lib":            true,
		"pyproject.toml": true,
	}
	ignoredExtensionDirs = map[string]bool{
		".adk":          true,
		".git":          true,
		".harnest":      true,
		".mypy_cache":   true,
		".pytest_cache": true,
		".ruff_cache":   true,
		".venv":         true,
		"__pycache__":   true,
		"node_modules":  true,
		"venv":          true,
	}
	ignoredExtensionFiles = map[string]bool{
		".DS_Store":                true,
		"harnest-development.lock": true,
		"harnest-eval.lock":        true,
		"harnest-compile.lock":     true,
	}
)

// extensionManifestYAML models the closed extension.yaml manifest schema.
type extensionManifestYAML struct {
	APIVersion   string                    `yaml:"apiVersion"`
	Kind         string                    `yaml:"kind"`
	Metadata     *extensionMetadataYAML    `yaml:"metadata"`
	Runtime      *extensionRuntimeYAML     `yaml:"runtime"`
	Requires     *extensionRequiresYAML    `yaml:"requires"`
	Contributes  *extensionContributesYAML `yaml:"contributes"`
	Capabilities []string                  `yaml:"capabilities"`
}

// extensionMetadataYAML captures extension identity and semantic version fields.
type extensionMetadataYAML struct {
	Name    string `yaml:"name"`
	Version string `yaml:"version"`
}

// extensionRuntimeYAML captures optional language and closed entrypoint fields.
type extensionRuntimeYAML struct {
	Language   string `yaml:"language"`
	Entrypoint string `yaml:"entrypoint"`
}

// extensionRequiresYAML captures extension-to-extension dependencies.
type extensionRequiresYAML struct {
	Extensions []string `yaml:"extensions"`
}

// extensionContributesYAML captures optional package-relative contribution folders.
type extensionContributesYAML struct {
	Lifecycle *[]string `yaml:"lifecycle"`
	MCP       *[]string `yaml:"mcp"`
	Skills    *[]string `yaml:"skills"`
	Subagents *[]string `yaml:"subagents"`
	Tools     *[]string `yaml:"tools"`
}

// discoveredExtension holds validated identity, authority, and filesystem paths for one extension.
type discoveredExtension struct {
	Name         string
	Version      string
	Dir          string
	RelPath      string
	Language     string
	Entrypoint   string
	Digest       string
	Requires     []string
	Capabilities []string
	Contributes  map[string][]string
}

// toSpec converts a discoveredExtension into its canonical IR ExtensionSpec representation.
func (e discoveredExtension) toSpec() ExtensionSpec {
	return ExtensionSpec{
		Name:         e.Name,
		Version:      e.Version,
		Path:         e.RelPath,
		Language:     e.Language,
		Entrypoint:   e.Entrypoint,
		Digest:       e.Digest,
		Requires:     e.Requires,
		Capabilities: e.Capabilities,
		Contributes:  e.Contributes,
	}
}

// discoverExtensions validates, orders, and merges all extensions/<name>/extension.yaml packages into doc.
func discoverExtensions(doc *Document, rootID, absBase string) error {
	ordered, err := loadOrderedExtensions(absBase)
	// Surface manifest, capability, containment, or dependency graph errors immediately.
	if err != nil {
		return err
	}
	// Skip map allocation when the bundle declares no extensions.
	if len(ordered) == 0 {
		return nil
	}
	// Ensure doc.Extensions is initialized before populating discovered extension records.
	if doc.Extensions == nil {
		doc.Extensions = make(map[string]ExtensionSpec, len(ordered))
	}
	for _, ext := range ordered {
		doc.Extensions[ext.Name] = ext.toSpec()
		// Require Python runtime only when an extension executes Python or contributes Python units.
		if ext.Language == "python" {
			doc.Runtime.Python.Required = true
		}
		// Merge declared extension contributions in resolved topological dependency order.
		if err := mergeExtensionContributions(doc, rootID, absBase, ext); err != nil {
			return err
		}
	}
	return nil
}

// loadOrderedExtensions reads extensions/, validates casefold uniqueness, and sorts by topological dependencies.
func loadOrderedExtensions(baseDir string) ([]discoveredExtension, error) {
	absBase, err := canonicalBaseDir(baseDir)
	// Resolve symlinks on the root workspace directory first (e.g. macOS /var -> /private/var).
	if err != nil {
		return nil, err
	}
	extRoot := filepath.Join(absBase, "extensions")
	exists, err := verifyOptionalExtensionRoot(extRoot)
	// Return early when extensions/ is absent or fails symlink/directory checks.
	if err != nil || !exists {
		return nil, err
	}
	dirs, err := listExtensionDirs(extRoot)
	// Fail if extensions/ contains symlinks or stray non-directory files.
	if err != nil {
		return nil, err
	}
	loaded := make([]discoveredExtension, 0, len(dirs))
	for _, dir := range dirs {
		desc, err := loadOneExtensionDescriptor(absBase, dir)
		// Abort discovery on the first invalid extension package.
		if err != nil {
			return nil, err
		}
		loaded = append(loaded, desc)
	}
	// Reject extensions whose names collide on case-insensitive filesystems.
	if err := validateCasefoldExtensionNames(loaded); err != nil {
		return nil, err
	}
	return orderExtensionsByDependency(loaded)
}

// verifyOptionalExtensionRoot ensures extensions/ is a real non-symlink directory when present.
func verifyOptionalExtensionRoot(extRoot string) (bool, error) {
	info, err := os.Lstat(extRoot)
	// Treat an absent extensions/ directory as a valid bundle with zero extensions.
	if os.IsNotExist(err) {
		return false, nil
	}
	// Surface unexpected filesystem stat errors.
	if err != nil {
		return false, fmt.Errorf("inspect extensions directory %s: %w", extRoot, err)
	}
	// Reject symlinked extensions/ roots to keep bundle containment strict.
	if info.Mode()&os.ModeSymlink != 0 {
		return false, fmt.Errorf("extensions directory cannot be a symlink: %s", extRoot)
	}
	// Require extensions/ to be a directory rather than a regular file.
	if !info.IsDir() {
		return false, fmt.Errorf("extensions path must be a directory: %s", extRoot)
	}
	return true, nil
}

// listExtensionDirs enumerates direct package subdirectories under extRoot while rejecting symlinks and stray files.
func listExtensionDirs(extRoot string) ([]string, error) {
	entries, err := os.ReadDir(extRoot)
	// Fail closed if extensions/ cannot be listed.
	if err != nil {
		return nil, fmt.Errorf("read extensions directory %s: %w", extRoot, err)
	}
	dirs := make([]string, 0, len(entries))
	for _, entry := range entries {
		name := entry.Name()
		full := filepath.Join(extRoot, name)
		info, err := os.Lstat(full)
		// Reject entries that cannot be inspected safely via Lstat.
		if err != nil {
			return nil, fmt.Errorf("inspect extension entry %s: %w", full, err)
		}
		// Reject symlinked entries even if dot- or underscore-prefixed, matching extension_descriptors.py.
		if info.Mode()&os.ModeSymlink != 0 {
			return nil, fmt.Errorf("extension directory cannot be a symlink: %s", full)
		}
		// Ignore hidden dotfiles and underscore-prefixed guide files such as _README.md.
		if ignoredExtensionFiles[name] || !isPublicEntryName(name) {
			continue
		}
		// Reject unexpected loose files placed directly inside extensions/.
		if !info.IsDir() {
			return nil, fmt.Errorf("unexpected resource in extensions directory: %s", full)
		}
		dirs = append(dirs, full)
	}
	return dirs, nil
}

// loadOneExtensionDescriptor parses and validates one extensions/<name>/extension.yaml package.
func loadOneExtensionDescriptor(absBase, extDir string) (discoveredExtension, error) {
	folderName := filepath.Base(extDir)
	rawBytes, manifestPath, err := readRegularBoundedManifest(extDir, folderName)
	// Propagate missing, symlinked, oversized, or non-UTF-8 manifest errors.
	if err != nil {
		return discoveredExtension{}, err
	}
	manifest, err := decodeStrictExtensionManifest(manifestPath, rawBytes)
	// Propagate YAML syntax, duplicate-key, type, or unknown-field errors.
	if err != nil {
		return discoveredExtension{}, err
	}
	return buildValidatedExtension(absBase, extDir, folderName, manifest)
}

// readRegularBoundedManifest verifies extension.yaml is a contained regular UTF-8 file <= 1 MiB.
func readRegularBoundedManifest(extDir, folderName string) ([]byte, string, error) {
	manifestPath := filepath.Join(extDir, "extension.yaml")
	info, err := os.Lstat(manifestPath)
	// Require every public folder in extensions/ to carry an extension.yaml manifest.
	if os.IsNotExist(err) {
		return nil, "", fmt.Errorf("Harnest Extension %q needs extension.yaml", folderName)
	}
	// Surface unexpected Lstat errors.
	if err != nil {
		return nil, "", fmt.Errorf("inspect extension manifest %s: %w", manifestPath, err)
	}
	// Reject symlinked extension.yaml manifests before reading bytes.
	if info.Mode()&os.ModeSymlink != 0 {
		return nil, "", fmt.Errorf("Harnest Extension manifest cannot be a symlink: %s", manifestPath)
	}
	// Require a regular file rather than a directory or FIFO.
	if !info.Mode().IsRegular() {
		return nil, "", fmt.Errorf("Harnest Extension manifest must be a regular file: %s", manifestPath)
	}
	// Enforce the 1 MiB manifest size cap matching extension_descriptors.py.
	if info.Size() > maxExtensionManifestBytes {
		return nil, "", fmt.Errorf("Harnest Extension manifest exceeds %d bytes: %s", maxExtensionManifestBytes, manifestPath)
	}
	raw, err := os.ReadFile(manifestPath)
	// Surface read failures cleanly.
	if err != nil || !utf8.Valid(raw) {
		return nil, "", fmt.Errorf("cannot read UTF-8 Harnest Extension manifest %s", manifestPath)
	}
	return raw, manifestPath, nil
}

// decodeStrictExtensionManifest checks single-doc, unique string keys, strict YAML node types, and KnownFields.
func decodeStrictExtensionManifest(manifestPath string, raw []byte) (*extensionManifestYAML, error) {
	top, err := parseUniqueExtensionYAMLNode(manifestPath, raw)
	// Reject empty, multi-document, non-mapping, or duplicate-key YAML manifests.
	if err != nil {
		return nil, err
	}
	// Enforce strict YAML scalar/list types before Go struct coercion can mask floats or scalars.
	if err := verifyExtensionYAMLNodeTypes(top); err != nil {
		return nil, err
	}
	var manifest extensionManifestYAML
	dec := yaml.NewDecoder(bytes.NewReader(raw))
	dec.KnownFields(true)
	// Reject unknown manifest fields at every nesting level.
	if err := dec.Decode(&manifest); err != nil {
		return nil, fmt.Errorf("unknown or invalid Harnest Extension manifest fields in %s: %w", manifestPath, err)
	}
	return &manifest, nil
}

// parseUniqueExtensionYAMLNode parses a single YAML document mapping and rejects duplicate or non-string keys.
func parseUniqueExtensionYAMLNode(manifestPath string, raw []byte) (*yaml.Node, error) {
	// Reject empty manifests immediately.
	if strings.TrimSpace(string(raw)) == "" {
		return nil, fmt.Errorf("Harnest Extension manifest must contain a YAML mapping: %s", manifestPath)
	}
	dec := yaml.NewDecoder(bytes.NewReader(raw))
	var docNode yaml.Node
	// Fail on malformed YAML syntax.
	if err := dec.Decode(&docNode); err != nil {
		return nil, fmt.Errorf("decode Harnest Extension manifest %s: %w", manifestPath, err)
	}
	var trailing yaml.Node
	// Reject multi-document YAML streams so one manifest declares exactly one extension.
	if err := dec.Decode(&trailing); !errors.Is(err, io.EOF) {
		return nil, fmt.Errorf("Harnest Extension manifest must contain exactly one YAML document: %s", manifestPath)
	}
	// Require a top-level mapping node.
	if len(docNode.Content) == 0 || docNode.Content[0].Kind != yaml.MappingNode {
		return nil, fmt.Errorf("Harnest Extension manifest must be a mapping: %s", manifestPath)
	}
	// Reject duplicate or non-string mapping keys recursively across the entire AST.
	if err := checkUniqueExtensionMappingKeys(&docNode); err != nil {
		return nil, err
	}
	return docNode.Content[0], nil
}

// checkUniqueExtensionMappingKeys recursively verifies every YAML mapping uses unique string keys.
func checkUniqueExtensionMappingKeys(node *yaml.Node) error {
	// Check mapping keys at the current level before visiting nested values.
	if node.Kind == yaml.MappingNode {
		if err := verifyUniqueStringMapping(node); err != nil {
			return err
		}
	}
	for _, child := range node.Content {
		// Propagate duplicate-key errors from nested mappings or sequence elements.
		if err := checkUniqueExtensionMappingKeys(child); err != nil {
			return err
		}
	}
	return nil
}

// verifyUniqueStringMapping rejects non-string or repeated keys inside a single yaml.MappingNode.
func verifyUniqueStringMapping(mapping *yaml.Node) error {
	seen := make(map[string]bool, len(mapping.Content)/2)
	for i := 0; i+1 < len(mapping.Content); i += 2 {
		keyNode := mapping.Content[i]
		// Require plain string keys rather than numbers, booleans, or complex keys.
		if keyNode.Kind != yaml.ScalarNode || keyNode.Tag != "!!str" {
			return fmt.Errorf("Harnest Extension manifest mapping keys must be strings")
		}
		// Reject duplicate keys before YAML decoding can silently overwrite values.
		if seen[keyNode.Value] {
			return fmt.Errorf("duplicate Harnest Extension manifest key: %s", keyNode.Value)
		}
		seen[keyNode.Value] = true
	}
	return nil
}

// verifyExtensionYAMLNodeTypes ensures strings and string lists are not coerced from YAML numbers or scalars.
func verifyExtensionYAMLNodeTypes(top *yaml.Node) error {
	// Check metadata.name and metadata.version scalar string tags when metadata is present.
	if meta := lookupMappingChild(top, "metadata"); meta != nil {
		if err := requireMappingFieldsAreStrings(meta, "metadata", "name", "version"); err != nil {
			return err
		}
	}
	// Check runtime.language and runtime.entrypoint scalar string tags when runtime is present.
	if rt := lookupMappingChild(top, "runtime"); rt != nil {
		if err := requireMappingFieldsAreStrings(rt, "runtime", "language", "entrypoint"); err != nil {
			return err
		}
	}
	// Require capabilities, when present, to be a YAML sequence of strings.
	if err := requireOptionalStringSequence(top, "capabilities", "capabilities"); err != nil {
		return err
	}
	// Require requires.extensions, when present, to be a YAML sequence of strings.
	if req := lookupMappingChild(top, "requires"); req != nil {
		if err := requireOptionalStringSequence(req, "extensions", "requires.extensions"); err != nil {
			return err
		}
	}
	return verifyContributesYAMLNodeTypes(lookupMappingChild(top, "contributes"))
}

// verifyContributesYAMLNodeTypes ensures contributes (when present) is a non-empty mapping of string sequences.
func verifyContributesYAMLNodeTypes(contrib *yaml.Node) error {
	// Allow omitted contributes sections.
	if contrib == nil || (contrib.Kind == yaml.ScalarNode && contrib.Tag == "!!null") {
		return nil
	}
	// Require contributes to be a non-empty YAML mapping.
	if contrib.Kind != yaml.MappingNode || len(contrib.Content) == 0 {
		return fmt.Errorf("contributes must declare at least one contribution path")
	}
	for _, kind := range extensionContributionSet {
		// Verify each declared contribution kind holds a sequence of string paths.
		if err := requireOptionalStringSequence(contrib, kind, "contributes."+kind); err != nil {
			return err
		}
	}
	return nil
}

// lookupMappingChild finds the value node for key inside a yaml.MappingNode, or returns nil.
func lookupMappingChild(mapping *yaml.Node, key string) *yaml.Node {
	// Ignore non-mapping nodes safely.
	if mapping == nil || mapping.Kind != yaml.MappingNode {
		return nil
	}
	for i := 0; i+1 < len(mapping.Content); i += 2 {
		// Return the paired value node on exact key match.
		if mapping.Content[i].Value == key {
			return mapping.Content[i+1]
		}
	}
	return nil
}

// requireMappingFieldsAreStrings rejects non-string YAML scalars (such as version: 1.2) on named child fields.
func requireMappingFieldsAreStrings(node *yaml.Node, prefix string, keys ...string) error {
	// Require the section itself to be a YAML mapping.
	if node.Kind != yaml.MappingNode {
		return fmt.Errorf("%s must be a mapping", prefix)
	}
	for _, key := range keys {
		val := lookupMappingChild(node, key)
		// Enforce !!str tag whenever the field is present so floats/booleans are not coerced.
		if val != nil && (val.Kind != yaml.ScalarNode || val.Tag != "!!str" || strings.TrimSpace(val.Value) == "") {
			return fmt.Errorf("%s.%s must be a non-empty string", prefix, key)
		}
	}
	return nil
}

// requireOptionalStringSequence checks that mapping[key], when present and non-null, is a sequence of non-empty strings.
func requireOptionalStringSequence(mapping *yaml.Node, key, label string) error {
	val := lookupMappingChild(mapping, key)
	// Allow omitted or explicit null optional lists.
	if val == nil || (val.Kind == yaml.ScalarNode && val.Tag == "!!null") {
		return nil
	}
	// Reject scalar or mapping values where a YAML sequence is required.
	if val.Kind != yaml.SequenceNode {
		return fmt.Errorf("%s must be a list of strings", label)
	}
	for _, elem := range val.Content {
		// Require every list element to be a non-empty YAML string scalar.
		if elem.Kind != yaml.ScalarNode || elem.Tag != "!!str" || strings.TrimSpace(elem.Value) == "" {
			return fmt.Errorf("%s items must be non-empty strings", label)
		}
	}
	return nil
}

// buildValidatedExtension validates schema invariants, capability gates, entrypoint files, and package digest.
func buildValidatedExtension(absBase, extDir, folderName string, m *extensionManifestYAML) (discoveredExtension, error) {
	// Enforce closed apiVersion and kind header values.
	if err := validateExtensionHeaderAndIdentity(folderName, m); err != nil {
		return discoveredExtension{}, err
	}
	lang, entrypoint, err := resolveAndVerifyExtensionRuntime(extDir, m.Runtime)
	// Propagate invalid runtime entrypoint/language or missing/symlinked entrypoint file errors.
	if err != nil {
		return discoveredExtension{}, err
	}
	requires, capabilities, err := parseRequiresAndCapabilities(m)
	// Propagate unknown or duplicate capabilities and invalid requires.extensions items.
	if err != nil {
		return discoveredExtension{}, err
	}
	contributes, err := parseAndValidateContributions(extDir, m.Contributes, capabilities)
	// Propagate reserved path, symlink, overlap, or missing capability-gate errors.
	if err != nil {
		return discoveredExtension{}, err
	}
	digest, err := computeExtensionDigest(extDir)
	// Propagate nested symlink or hashing errors inside the extension directory.
	if err != nil {
		return discoveredExtension{}, err
	}
	rel, _ := filepath.Rel(absBase, extDir)
	return discoveredExtension{
		Name:         m.Metadata.Name,
		Version:      m.Metadata.Version,
		Dir:          extDir,
		RelPath:      filepath.ToSlash(rel),
		Language:     lang,
		Entrypoint:   entrypoint,
		Digest:       digest,
		Requires:     requires,
		Capabilities: capabilities,
		Contributes:  contributes,
	}, nil
}

// validateExtensionHeaderAndIdentity checks apiVersion, kind, metadata.name, folder match, and semver version.
func validateExtensionHeaderAndIdentity(folderName string, m *extensionManifestYAML) error {
	// Require canonical apiVersion and Extension kind.
	if m.APIVersion != extensionAPIVersion || m.Kind != extensionKind {
		return fmt.Errorf("extension %q: unsupported apiVersion/kind %q/%q", folderName, m.APIVersion, m.Kind)
	}
	// Require metadata block with name and version.
	if m.Metadata == nil {
		return fmt.Errorf("extension %q: metadata is required", folderName)
	}
	// Validate identifier syntax on metadata.name.
	if !extensionNamePattern.MatchString(m.Metadata.Name) {
		return fmt.Errorf("extension %q: invalid metadata.name %q", folderName, m.Metadata.Name)
	}
	// Require metadata.name to match its enclosing directory name.
	if m.Metadata.Name != folderName {
		return fmt.Errorf("Harnest Extension metadata.name %q must match folder %q", m.Metadata.Name, folderName)
	}
	// Enforce strict semantic versioning on metadata.version.
	if !extensionSemverPattern.MatchString(m.Metadata.Version) {
		return fmt.Errorf("extension %q: metadata.version %q must be a valid semantic version", folderName, m.Metadata.Version)
	}
	return nil
}

// resolveAndVerifyExtensionRuntime validates runtime.language/entrypoint, infers Language, and verifies the entrypoint file.
func resolveAndVerifyExtensionRuntime(extDir string, rt *extensionRuntimeYAML) (string, string, error) {
	rawLang, rawEntry := "", ""
	// Extract optional language and entrypoint fields when runtime block is present.
	if rt != nil {
		rawLang = strings.TrimSpace(rt.Language)
		rawEntry = strings.TrimSpace(rt.Entrypoint)
	}
	// Only allow runtimes with a contained, known entrypoint.
	if rawLang != "" && rawLang != "go" && rawLang != "python" && rawLang != "typescript" {
		return "", "", fmt.Errorf("unsupported extension runtime.language %q", rawLang)
	}
	lang, entrypoint, err := inferExtensionLanguageAndEntrypoint(extDir, rawLang, rawEntry)
	// Reject unsupported entrypoints or language/entrypoint mismatches.
	if err != nil {
		return "", "", err
	}
	_, entryFile := ExtensionSource(entrypoint)
	// Verify the entrypoint source file exists as a contained regular non-symlink file.
	if err := verifyContainedRegularExtensionFile(extDir, entryFile); err != nil {
		return "", "", err
	}
	return lang, entrypoint, nil
}

// inferExtensionLanguageAndEntrypoint resolves a declared source or the legacy default.
func inferExtensionLanguageAndEntrypoint(extDir, rawLang, rawEntry string) (string, string, error) {
	// Explicit language selects a default. Preserve Python priority in ambiguous legacy folders.
	if rawEntry == "" {
		if rawLang == "" {
			rawLang = extensionSourceLanguage(extDir)
		}
		rawEntry = map[string]string{"go": "extension.go", "typescript": "extension.ts", "python": "extension:extension"}[rawLang]
	}
	lang, _ := ExtensionSource(rawEntry)
	if lang == "" {
		return "", "", fmt.Errorf("unsupported Harnest Extension entrypoint %q", rawEntry)
	}
	// A declared runtime cannot silently switch interpreters.
	if rawLang != "" && lang != rawLang {
		return "", "", fmt.Errorf("Harnest Extension runtime.language %q conflicts with entrypoint %q", rawLang, rawEntry)
	}
	return lang, rawEntry, nil
}

// ExtensionSource maps a closed manifest entrypoint to its runtime and package-local source.
func ExtensionSource(entry string) (string, string) {
	// Preserve the older Go symbol in projects that predate extension.go manifests.
	switch entry {
	case "extension.go", "extension:Extension":
		return "go", "extension.go"
	case "extension:extension":
		return "python", "extension.py"
	case "extension.ts":
		return "typescript", "extension.ts"
	default:
		return "", ""
	}
}

// extensionSourceLanguage chooses the first supported entry file in backwards-compatible order.
func extensionSourceLanguage(dir string) string {
	for _, item := range []struct{ file, lang string }{{"extension.py", "python"}, {"extension.go", "go"}, {"extension.ts", "typescript"}} {
		// Only regular files are allowed to influence runtime selection.
		if hasRegularNonSymlinkFile(dir, item.file) {
			return item.lang
		}
	}
	return "python"
}

// OrderedExtensionSpecs returns only validated package directories, in dependency order, for compiler inputs.
func OrderedExtensionSpecs(dir string) ([]ExtensionSpec, error) {
	extensions, err := loadOrderedExtensions(dir)
	// Do not expose unverified import paths to a bundler.
	if err != nil {
		return nil, err
	}
	specs := make([]ExtensionSpec, 0, len(extensions))
	for _, ext := range extensions {
		specs = append(specs, ext.toSpec())
	}
	return specs, nil
}

// hasRegularNonSymlinkFile reports whether dir/name exists as a regular non-symlink file.
func hasRegularNonSymlinkFile(dir, name string) bool {
	info, err := os.Lstat(filepath.Join(dir, name))
	return err == nil && info.Mode()&os.ModeSymlink == 0 && info.Mode().IsRegular()
}

// verifyContainedRegularExtensionFile ensures dir/name is a non-symlink regular file contained within dir.
func verifyContainedRegularExtensionFile(extDir, filename string) error {
	candidate := filepath.Join(extDir, filename)
	info, err := os.Lstat(candidate)
	// Report missing entrypoint files clearly.
	if os.IsNotExist(err) {
		return fmt.Errorf("Harnest Extension entrypoint does not exist: %s", candidate)
	}
	// Fail closed on stat errors or symlinked entrypoint files.
	if err != nil || info.Mode()&os.ModeSymlink != 0 {
		return fmt.Errorf("Harnest Extension entrypoint cannot be a symlink: %s", candidate)
	}
	// Require a regular file and verify symlink-resolved containment inside extDir.
	if !info.Mode().IsRegular() {
		return fmt.Errorf("Harnest Extension entrypoint must be a regular file: %s", candidate)
	}
	if _, ok := resolveContainedEntry(extDir, candidate); !ok {
		return fmt.Errorf("Harnest Extension entrypoint escapes %s", extDir)
	}
	return nil
}

// parseRequiresAndCapabilities validates uniqueness and schema membership for requires.extensions and capabilities.
func parseRequiresAndCapabilities(m *extensionManifestYAML) ([]string, []string, error) {
	var requires []string
	// Validate optional requires.extensions identifiers and uniqueness.
	if m.Requires != nil && len(m.Requires.Extensions) > 0 {
		reqs, err := validateUniqueIdentifiers(m.Requires.Extensions, "Harnest Extension dependencies")
		if err != nil {
			return nil, nil, err
		}
		requires = reqs
	}
	caps, err := validateExtensionCapabilities(m.Capabilities)
	// Propagate duplicate or unknown capability errors.
	if err != nil {
		return nil, nil, err
	}
	return requires, caps, nil
}

// validateUniqueIdentifiers checks identifier pattern and uniqueness, returning a sorted slice.
func validateUniqueIdentifiers(items []string, label string) ([]string, error) {
	seen := make(map[string]bool, len(items))
	out := make([]string, 0, len(items))
	for _, item := range items {
		// Enforce identifier syntax matching schemas/extension.schema.json.
		if !extensionNamePattern.MatchString(item) {
			return nil, fmt.Errorf("invalid identifier %q in %s", item, label)
		}
		// Reject duplicate dependency entries.
		if seen[item] {
			return nil, fmt.Errorf("duplicate %s: %s", label, item)
		}
		seen[item] = true
		out = append(out, item)
	}
	sort.Strings(out)
	return out, nil
}

// validateExtensionCapabilities validates uniqueness and membership in schemas/extension.schema.json capabilities.
func validateExtensionCapabilities(items []string) ([]string, error) {
	// Return nil slice cleanly when no capabilities are declared.
	if len(items) == 0 {
		return nil, nil
	}
	seen := make(map[string]bool, len(items))
	var unknown []string
	out := make([]string, 0, len(items))
	for _, capName := range items {
		// Reject duplicate capability declarations.
		if seen[capName] {
			return nil, fmt.Errorf("duplicate Harnest Extension capabilities: %s", capName)
		}
		seen[capName] = true
		// Check membership against the embedded schemas/extension.schema.json enum.
		if !schemas.KnownExtensionCapability(capName) {
			unknown = append(unknown, capName)
			continue
		}
		out = append(out, capName)
	}
	// Report all unknown capabilities in deterministic sorted order.
	if len(unknown) > 0 {
		sort.Strings(unknown)
		return nil, fmt.Errorf("unknown Harnest Extension capabilities: %s", strings.Join(unknown, ", "))
	}
	sort.Strings(out)
	return out, nil
}

// declaredContribPath tracks one validated contribution kind and normalized relative path for overlap checks.
type declaredContribPath struct {
	kind string
	path string
}

// parseAndValidateContributions validates contribution paths, overlaps, directory existence, and capability gates.
func parseAndValidateContributions(extDir string, c *extensionContributesYAML, capabilities []string) (map[string][]string, error) {
	// Allow extensions that do not declare contributes.
	if c == nil {
		return nil, nil
	}
	rawByKind := map[string]*[]string{
		"lifecycle": c.Lifecycle, "mcp": c.MCP, "skills": c.Skills, "subagents": c.Subagents, "tools": c.Tools,
	}
	out := make(map[string][]string)
	var allDeclared []declaredContribPath
	for _, kind := range extensionContributionSet {
		ptr := rawByKind[kind]
		// Skip contribution surfaces omitted from the manifest.
		if ptr == nil {
			continue
		}
		cleanPaths, err := validateContributionKindPaths(extDir, kind, *ptr)
		// Propagate empty-list, reserved-root, traversal, duplicate, or missing-directory errors.
		if err != nil {
			return nil, err
		}
		out[kind] = cleanPaths
		for _, p := range cleanPaths {
			allDeclared = append(allDeclared, declaredContribPath{kind: kind, path: p})
		}
	}
	// Require at least one declared contribution surface when contributes is present.
	if len(out) == 0 {
		return nil, fmt.Errorf("contributes must declare at least one contribution path")
	}
	// Reject overlapping contribution trees across or within surfaces.
	if err := rejectOverlappingContributions(allDeclared); err != nil {
		return nil, err
	}
	return out, validateContributionCapabilityGates(out, capabilities)
}

// validateContributionKindPaths validates all paths under contributes.<kind> for syntax, containment, and uniqueness.
func validateContributionKindPaths(extDir, kind string, rawPaths []string) ([]string, error) {
	// Require at least one path whenever a contribution kind key is present.
	if len(rawPaths) == 0 {
		return nil, fmt.Errorf("contributes.%s must contain at least one path", kind)
	}
	seen := make(map[string]bool, len(rawPaths))
	out := make([]string, 0, len(rawPaths))
	for _, raw := range rawPaths {
		clean, err := validateSingleContributionPath(extDir, kind, raw)
		// Propagate unsafe, reserved, symlinked, or missing directory errors.
		if err != nil {
			return nil, err
		}
		// Reject duplicate normalized paths within the same contribution surface.
		if seen[clean] {
			return nil, fmt.Errorf("duplicate Harnest Extension contributes.%s path %q", kind, clean)
		}
		seen[clean] = true
		out = append(out, clean)
	}
	return out, nil
}

// validateSingleContributionPath verifies raw is a safe non-reserved relative path pointing to a real directory.
func validateSingleContributionPath(extDir, kind, raw string) (string, error) {
	clean := strings.TrimSuffix(strings.TrimSpace(raw), "/")
	// Check lexical path safety and reserved extension package root names first.
	if !isSafeContributionRelPath(clean) {
		return "", fmt.Errorf("contributes.%s path must be a safe package-relative directory: %q", kind, raw)
	}
	// Verify every path segment under extDir exists as a real non-symlink directory.
	if err := verifyNonSymlinkSubdirChain(extDir, strings.Split(clean, "/")); err != nil {
		return "", fmt.Errorf("contributes.%s path must be an existing regular directory: %q", kind, raw)
	}
	return clean, nil
}

// isSafeContributionRelPath checks POSIX relative syntax, traversal absence, and reserved root exclusions.
func isSafeContributionRelPath(clean string) bool {
	// Reject empty paths, Windows backslashes, or leading slashes.
	if clean == "" || strings.Contains(clean, "\\") || strings.HasPrefix(clean, "/") {
		return false
	}
	// Enforce clean alphanumeric segments without "." or ".." traversal.
	if !contributionPathPattern.MatchString(clean) {
		return false
	}
	first := strings.Split(clean, "/")[0]
	// Block reserved extension files/folders and hidden or underscore-prefixed roots.
	if reservedContributionRoots[first] || strings.HasPrefix(first, ".") || strings.HasPrefix(first, "_") {
		return false
	}
	return true
}

// verifyNonSymlinkSubdirChain checks that every segment in parts under root is a real non-symlink directory.
func verifyNonSymlinkSubdirChain(root string, parts []string) error {
	cur := root
	for _, part := range parts {
		cur = filepath.Join(cur, part)
		info, err := os.Lstat(cur)
		// Reject missing paths, symlinks, or regular files masquerading as contribution folders.
		if err != nil || info.Mode()&os.ModeSymlink != 0 || !info.IsDir() {
			return fmt.Errorf("invalid directory %s", cur)
		}
	}
	return nil
}

// rejectOverlappingContributions prevents one package subtree from being projected under multiple contribution kinds.
func rejectOverlappingContributions(items []declaredContribPath) error {
	for i := 0; i < len(items); i++ {
		for j := i + 1; j < len(items); j++ {
			// Check whether either path equals or is an ancestor directory of the other.
			if pathsOverlap(items[i].path, items[j].path) {
				return fmt.Errorf(
					"Harnest Extension contribution paths overlap: contributes.%s=%q and contributes.%s=%q",
					items[i].kind, items[i].path, items[j].kind, items[j].path,
				)
			}
		}
	}
	return nil
}

// pathsOverlap reports whether two normalized POSIX relative paths are identical or nested within one another.
func pathsOverlap(a, b string) bool {
	return a == b || strings.HasPrefix(a, b+"/") || strings.HasPrefix(b, a+"/")
}

// validateContributionCapabilityGates enforces required capabilities for mcp, skills, subagents, tools, and lifecycle.
func validateContributionCapabilityGates(contributes map[string][]string, capabilities []string) error {
	capSet := make(map[string]bool, len(capabilities))
	for _, c := range capabilities {
		capSet[c] = true
	}
	for _, kind := range extensionContributionSet {
		// Skip surfaces that were not declared in contributes.
		if len(contributes[kind]) == 0 {
			continue
		}
		// Enforce content.* capabilities for mcp, skills, subagents, and tools.
		if reqCap, isContent := contentCapabilityByKind[kind]; isContent {
			if !capSet[reqCap] {
				return fmt.Errorf("Harnest Extension must declare capability '%s' for contributes.%s", reqCap, kind)
			}
			continue
		}
		// Enforce runtime lifecycle/storage/routes/policy/sandbox/telemetry/framework capability for contributes.lifecycle.
		if kind == "lifecycle" && !hasLifecycleContributionCapability(capabilities) {
			return fmt.Errorf("Harnest Extension must declare a lifecycle.*, storage.*, http.routes, policy.output, sandbox.provider, telemetry.exporter, or framework.extension capability for contributes.lifecycle")
		}
	}
	return nil
}

// hasLifecycleContributionCapability reports whether capabilities grants authority to register lifecycle hooks or providers.
func hasLifecycleContributionCapability(capabilities []string) bool {
	for _, c := range capabilities {
		// Accept any lifecycle.* or storage.* capability domain.
		if strings.HasPrefix(c, "lifecycle.") || strings.HasPrefix(c, "storage.") {
			return true
		}
		// Accept runtime extension provider capabilities that bind through lifecycle factories.
		switch c {
		case "http.routes", "policy.output", "sandbox.provider", "telemetry.exporter", "framework.extension":
			return true
		}
	}
	return false
}

// computeExtensionDigest hashes all durable regular files in extDir with relative-path and byte-size framing.
func computeExtensionDigest(extDir string) (string, error) {
	files, err := collectExtensionDigestFiles(extDir)
	// Fail if any non-ignored symlink or special device file exists inside extDir.
	if err != nil {
		return "", err
	}
	h := sha256.New()
	var lenBuf [8]byte
	for _, rel := range files {
		relBytes := []byte(rel)
		binary.BigEndian.PutUint64(lenBuf[:], uint64(len(relBytes)))
		_, _ = h.Write(lenBuf[:])
		_, _ = h.Write(relBytes)
		// Hash file size and raw bytes identically to extension_digest in extension_descriptors.py.
		if err := writeFileToExtensionHash(h, filepath.Join(extDir, filepath.FromSlash(rel))); err != nil {
			return "", err
		}
	}
	return "sha256:" + hex.EncodeToString(h.Sum(nil)), nil
}

// collectExtensionDigestFiles walks extDir without following symlinks, rejecting symlinks and returning sorted POSIX paths.
func collectExtensionDigestFiles(extDir string) ([]string, error) {
	var files []string
	err := walkExtensionTreeNoSymlinks(extDir, "", &files)
	// Propagate symlink or non-regular file errors.
	if err != nil {
		return nil, err
	}
	sort.Strings(files)
	return files, nil
}

// walkExtensionTreeNoSymlinks recursively enumerates durable extension files while pruning ignored source directories.
func walkExtensionTreeNoSymlinks(root, relDir string, files *[]string) error {
	absDir := root
	// Join relative subdirectory when descending below the extension package root.
	if relDir != "" {
		absDir = filepath.Join(root, filepath.FromSlash(relDir))
	}
	entries, err := os.ReadDir(absDir)
	// Fail if any extension directory cannot be listed.
	if err != nil {
		return err
	}
	for _, entry := range entries {
		name := entry.Name()
		rel := name
		// Prefix nested relative paths using POSIX forward slashes.
		if relDir != "" {
			rel = relDir + "/" + name
		}
		// Skip ignored local cache, git, virtualenv, lock, and .env entries before Lstat checks.
		if isIgnoredExtensionSourceEntry(name) {
			continue
		}
		if err := inspectExtensionDigestEntry(root, rel, filepath.Join(absDir, name), files); err != nil {
			return err
		}
	}
	return nil
}

// isIgnoredExtensionSourceEntry matches source_tree.py ignored directories, lockfiles, and .env* files.
func isIgnoredExtensionSourceEntry(name string) bool {
	// Exclude ignored cache/venv directories, lockfiles, .DS_Store, and .env secrets.
	if ignoredExtensionDirs[name] || ignoredExtensionFiles[name] {
		return true
	}
	return name == ".env" || strings.HasPrefix(name, ".env.")
}

// inspectExtensionDigestEntry rejects symlinks and non-regular files, recursing into directories and recording regular files.
func inspectExtensionDigestEntry(root, rel, absPath string, files *[]string) error {
	info, err := os.Lstat(absPath)
	// Surface unexpected Lstat errors during package traversal.
	if err != nil {
		return err
	}
	// Reject symlinks anywhere inside an extension package tree.
	if info.Mode()&os.ModeSymlink != 0 {
		return fmt.Errorf("Harnest Extension resource cannot be a symlink: %s", absPath)
	}
	// Recurse into nested non-ignored directories.
	if info.IsDir() {
		return walkExtensionTreeNoSymlinks(root, rel, files)
	}
	// Reject FIFOs, sockets, or device nodes inside an extension package.
	if !info.Mode().IsRegular() {
		return fmt.Errorf("Harnest Extension resource must be a regular file: %s", absPath)
	}
	ext := strings.ToLower(filepath.Ext(absPath))
	// Omit Python bytecode artifacts (.pyc, .pyo) matching extension_descriptors.py.
	if ext == ".pyc" || ext == ".pyo" {
		return nil
	}
	*files = append(*files, rel)
	return nil
}

// writeFileToExtensionHash writes the 8-byte big-endian file size followed by raw file bytes into h.
func writeFileToExtensionHash(h io.Writer, absPath string) error {
	raw, err := os.ReadFile(absPath)
	// Surface unexpected file read errors during digest computation.
	if err != nil {
		return fmt.Errorf("hash extension resource %s: %w", absPath, err)
	}
	var sizeBuf [8]byte
	binary.BigEndian.PutUint64(sizeBuf[:], uint64(len(raw)))
	_, _ = h.Write(sizeBuf[:])
	_, _ = h.Write(raw)
	return nil
}

// validateCasefoldExtensionNames rejects extension names that collide under ASCII/Unicode case-folding.
func validateCasefoldExtensionNames(exts []discoveredExtension) error {
	seen := make(map[string]string, len(exts))
	for _, ext := range exts {
		folded := strings.ToLower(ext.Name)
		// Fail if an earlier extension already claimed the same case-folded identifier.
		if prev, exists := seen[folded]; exists {
			return fmt.Errorf("Harnest Extension name collision: %q and %q", prev, ext.Name)
		}
		seen[folded] = ext.Name
	}
	return nil
}

// orderExtensionsByDependency sorts extensions topologically with deterministic lexical tie-breaking (Kahn's algorithm).
func orderExtensionsByDependency(exts []discoveredExtension) ([]discoveredExtension, error) {
	byName := make(map[string]discoveredExtension, len(exts))
	for _, ext := range exts {
		byName[ext.Name] = ext
	}
	// Verify all required extension dependencies exist and no extension requires itself.
	if err := validateExtensionDependenciesExist(exts, byName); err != nil {
		return nil, err
	}
	dependents, remaining := buildExtensionDependencyGraph(exts)
	return runLexicalKahnExtensionSort(byName, dependents, remaining)
}

// validateExtensionDependenciesExist rejects self-dependencies and references to missing extensions.
func validateExtensionDependenciesExist(exts []discoveredExtension, byName map[string]discoveredExtension) error {
	for _, ext := range exts {
		var missing []string
		for _, req := range ext.Requires {
			// Reject immediate self-dependency before building graph indegrees.
			if req == ext.Name {
				return fmt.Errorf("Harnest Extension %q cannot require itself", ext.Name)
			}
			// Collect missing extension names so all absent dependencies are reported together.
			if _, ok := byName[req]; !ok {
				missing = append(missing, req)
			}
		}
		// Fail closed if any required extension is absent from extensions/.
		if len(missing) > 0 {
			sort.Strings(missing)
			return fmt.Errorf("Harnest Extension %q requires missing extensions: %s", ext.Name, strings.Join(missing, ", "))
		}
	}
	return nil
}

// buildExtensionDependencyGraph builds reverse dependency lists and initial indegree counts for Kahn's sort.
func buildExtensionDependencyGraph(exts []discoveredExtension) (map[string][]string, map[string]int) {
	dependents := make(map[string][]string, len(exts))
	remaining := make(map[string]int, len(exts))
	for _, ext := range exts {
		remaining[ext.Name] = len(ext.Requires)
		for _, req := range ext.Requires {
			dependents[req] = append(dependents[req], ext.Name)
		}
	}
	return dependents, remaining
}

// runLexicalKahnExtensionSort pops the lexicographically smallest ready extension at each step and detects cycles.
func runLexicalKahnExtensionSort(
	byName map[string]discoveredExtension,
	dependents map[string][]string,
	remaining map[string]int,
) ([]discoveredExtension, error) {
	ready := make([]string, 0, len(byName))
	for name, deg := range remaining {
		// Seed the ready queue with extensions that have zero unsatisfied dependencies.
		if deg == 0 {
			ready = append(ready, name)
		}
	}
	sort.Strings(ready)
	ordered := make([]discoveredExtension, 0, len(byName))
	for len(ready) > 0 {
		name := ready[0]
		ready = ready[1:]
		ordered = append(ordered, byName[name])
		for _, dep := range dependents[name] {
			remaining[dep]--
			// Enqueue dependent extension once all of its prerequisites have been emitted.
			if remaining[dep] == 0 {
				ready = append(ready, dep)
				sort.Strings(ready)
			}
		}
	}
	// Any remaining positive indegree indicates a dependency cycle among extensions.
	if len(ordered) != len(byName) {
		var cyclic []string
		for name, deg := range remaining {
			if deg > 0 {
				cyclic = append(cyclic, name)
			}
		}
		sort.Strings(cyclic)
		return nil, fmt.Errorf("Harnest Extension dependency cycle: %s", strings.Join(cyclic, ", "))
	}
	return ordered, nil
}

// mergeExtensionContributions projects an extension's contributed skills, mcp, tools, subagents, and lifecycle units into doc.
func mergeExtensionContributions(doc *Document, rootID, absBase string, ext discoveredExtension) error {
	// Merge agent-facing capabilities (skills, MCP servers, tools, and subagents) first.
	if err := mergeExtensionAgentContent(doc, rootID, absBase, ext); err != nil {
		return err
	}
	for _, rel := range ext.Contributes["lifecycle"] {
		// Project contributed lifecycle hook units without clobbering project-defined hooks.
		if err := mergeExtensionLifecycleDir(doc, absBase, ext.Name, filepath.Join(ext.Dir, filepath.FromSlash(rel))); err != nil {
			return err
		}
	}
	return nil
}

// mergeExtensionAgentContent merges contributed skills, MCP servers, tools, and subagents for one extension.
func mergeExtensionAgentContent(doc *Document, rootID, absBase string, ext discoveredExtension) error {
	kindLoaders := []struct {
		kind string
		fn   func(string) error
	}{
		{"skills", func(d string) error { return scanSkillsDir(doc, rootID, absBase, d) }},
		{"mcp", func(d string) error { return mergeExtensionMCPDir(doc, rootID, absBase, d) }},
		{"tools", func(d string) error { return mergeExtensionToolsDir(doc, rootID, absBase, d) }},
		{"subagents", func(d string) error { return discoverSubagentsInDir(doc, rootID, absBase, d) }},
	}
	for _, loader := range kindLoaders {
		for _, rel := range ext.Contributes[loader.kind] {
			// Invoke the resource scanner on each validated contribution directory.
			if err := loader.fn(filepath.Join(ext.Dir, filepath.FromSlash(rel))); err != nil {
				return err
			}
		}
	}
	return nil
}

// mergeExtensionMCPDir scans an extension's contributed MCP folder for YAML/JSON servers or Python MCP factories.
func mergeExtensionMCPDir(doc *Document, rootID, absBase, mcpDir string) error {
	entries, err := os.ReadDir(mcpDir)
	// Return cleanly if the contributed MCP folder is empty or unreadable.
	if err != nil {
		return nil
	}
	for _, entry := range entries {
		// Skip subdirectories and hidden or underscore-prefixed files.
		if entry.IsDir() || !isPublicEntryName(entry.Name()) {
			continue
		}
		// Mark Python runtime required when an extension contributes Python MCP factories.
		if strings.EqualFold(filepath.Ext(entry.Name()), ".py") {
			doc.Runtime.Python.Required = true
			continue
		}
		if err := registerMCPFile(doc, rootID, absBase, filepath.Join(mcpDir, entry.Name()), entry.Name()); err != nil {
			return err
		}
	}
	return nil
}

// mergeExtensionToolsDir merges YAML, Go, WASM, and Python tool units from an extension contribution directory.
func mergeExtensionToolsDir(doc *Document, rootID, absBase, toolsDir string) error {
	entries, err := os.ReadDir(toolsDir)
	// Return cleanly if the contributed tools directory cannot be listed.
	if err != nil {
		return nil
	}
	for _, entry := range entries {
		// Skip directories, hidden/private files, and Go test files.
		if entry.IsDir() || !isPublicEntryName(entry.Name()) || strings.HasSuffix(entry.Name(), "_test.go") {
			continue
		}
		if err := registerExtensionToolEntry(doc, rootID, absBase, toolsDir, entry); err != nil {
			return err
		}
	}
	return nil
}

// registerExtensionToolEntry registers one YAML, Go, WASM, or Python tool file from an extension tools folder.
func registerExtensionToolEntry(doc *Document, rootID, absBase, toolsDir string, entry os.DirEntry) error {
	ext := strings.ToLower(filepath.Ext(entry.Name()))
	// Delegate declarative .yaml/.yml tools to the shared YAML tool loader.
	if ext == ".yaml" || ext == ".yml" {
		return maybeRegisterYAMLTool(doc, rootID, absBase, toolsDir, entry)
	}
	rt, stem, ok := buildContributedUnitRuntime(doc, absBase, filepath.Join(toolsDir, entry.Name()), entry.Name())
	// Ignore non-unit auxiliary files inside the contributed directory.
	if !ok {
		return nil
	}
	// Preserve project-owned tools when a stem already exists in doc.Tools.
	if _, exists := doc.Tools[stem]; !exists {
		doc.Tools[stem] = ToolSpec{Name: stem, Runtime: rt}
	}
	attachAgentTool(doc, rootID, stem)
	return nil
}

// mergeExtensionLifecycleDir merges YAML, Go, WASM, and Python hook units from an extension lifecycle directory.
func mergeExtensionLifecycleDir(doc *Document, absBase, extName, lifecycleDir string) error {
	entries, err := os.ReadDir(lifecycleDir)
	// Return cleanly if the contributed lifecycle directory cannot be listed.
	if err != nil {
		return nil
	}
	for _, entry := range entries {
		// Skip directories, hidden/private files, and Go test files.
		if entry.IsDir() || !isPublicEntryName(entry.Name()) || strings.HasSuffix(entry.Name(), "_test.go") {
			continue
		}
		if err := registerExtensionLifecycleEntry(doc, absBase, extName, lifecycleDir, entry); err != nil {
			return err
		}
	}
	return nil
}

// registerExtensionLifecycleEntry registers one YAML, Go, WASM, or Python hook unit from an extension lifecycle folder.
func registerExtensionLifecycleEntry(doc *Document, absBase, extName, dir string, entry os.DirEntry) error {
	fullPath := filepath.Join(dir, entry.Name())
	// Handle declarative .yaml/.yml hook definitions first.
	if stem, valid := yamlFileStem(entry); valid {
		return registerYAMLHookFile(doc, absBase, fullPath, chooseHookKey(doc, extName, stem), entry.Name())
	}
	rt, stem, ok := buildContributedUnitRuntime(doc, absBase, fullPath, entry.Name())
	// Ignore non-unit helper files inside lifecycle/.
	if !ok {
		return nil
	}
	if doc.Hooks == nil {
		doc.Hooks = make(map[string]HookUnitSpec)
	}
	hookKey := chooseHookKey(doc, extName, stem)
	doc.Hooks[hookKey] = HookUnitSpec{Name: hookKey, Runtime: rt}
	return nil
}

// chooseHookKey keeps stem when unused, or namespaces with extName when another hook already claimed stem.
func chooseHookKey(doc *Document, extName, stem string) string {
	// Use bare stem when no earlier project or extension hook registered it.
	if _, exists := doc.Hooks[stem]; !exists {
		return stem
	}
	return extName + "_" + stem
}

// buildContributedUnitRuntime constructs a ToolRuntimeSpec for a Go, WASM, or Python unit file inside absBase.
func buildContributedUnitRuntime(doc *Document, absBase, absFile, filename string) (ToolRuntimeSpec, string, bool) {
	resolved, ok := resolveContainedEntry(absBase, absFile)
	// Skip files that fail containment verification.
	if !ok {
		return ToolRuntimeSpec{}, "", false
	}
	rel, err := filepath.Rel(absBase, resolved)
	// Skip files without a valid bundle-relative path.
	if err != nil {
		return ToolRuntimeSpec{}, "", false
	}
	relSlash := filepath.ToSlash(rel)
	ext := strings.ToLower(filepath.Ext(filename))
	stem := strings.TrimSuffix(filename, filepath.Ext(filename))
	// Build language-appropriate IR runtime bindings and mark Python required only for .py units.
	switch ext {
	case ".go":
		return ToolRuntimeSpec{Kind: "native_go", Symbol: &stem, Entrypoint: &relSlash}, stem, true
	case ".wasm":
		return ToolRuntimeSpec{Kind: "wasm", Module: &relSlash, Symbol: &stem}, stem, true
	case ".py":
		doc.Runtime.Python.Required = true
		pyMod := strings.ReplaceAll(strings.TrimSuffix(relSlash, ".py"), "/", ".")
		return ToolRuntimeSpec{Kind: "python_unit", Module: &pyMod, Symbol: &stem}, stem, true
	default:
		return ToolRuntimeSpec{}, "", false
	}
}
