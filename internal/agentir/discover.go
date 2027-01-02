// Package agentir provides standard folder auto-discovery for Harnest by Fused native bundles.
package agentir

import (
	"bytes"
	"encoding/json"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"sort"
	"strings"

	"gopkg.in/yaml.v3"

	harnestpy "harnest.dev/harnest/sdk/python/harnest"

	"harnest.dev/harnest/internal/pythonhost"
)

const (
	agentPluginSchemaURL = "https://agent-plugins.org/schemas/1.0.0/plugin.schema.json"
	maxPluginJSONBytes   = 1024 * 1024
)

var agentPluginNamePattern = regexp.MustCompile(`^[a-z0-9](?:[a-z0-9.-]*[a-z0-9])?$`)

// InspectedPythonUnits holds unit specifications returned by `python -m harnest.sdk describe <dir>`.
type InspectedPythonUnits struct {
	Tools map[string]ToolSpec     `json:"tools,omitempty"`
	Tasks map[string]TaskSpec     `json:"tasks,omitempty"`
	Crons map[string]CronSpec     `json:"crons,omitempty"`
	Hooks map[string]HookUnitSpec `json:"hooks,omitempty"`
}

// InspectPythonUnits inspects public Python unit files inside a bundle directory; tests may override this hook.
var InspectPythonUnits = inspectPythonUnitsSubprocess

// discoverBundleResources populates instructions, plugins, data models, units, skills, MCP, and subagents from standard folders.
func discoverBundleResources(doc *Document, baseDir string) error {
	// Skip filesystem discovery when decoding standalone YAML bytes without a bundle directory.
	if strings.TrimSpace(baseDir) == "" {
		return nil
	}
	absBase, err := canonicalBaseDir(baseDir)
	if err != nil {
		return err
	}
	ensureDiscoveryMaps(doc)
	rootID := resolveRootAgentID(doc)
	attachRootInstructions(doc, rootID, absBase)
	return runBundleScanners(doc, rootID, absBase)
}

// runBundleScanners executes each folder scanner in deterministic dependency order.
func runBundleScanners(doc *Document, rootID, absBase string) error {
	scanners := []func() error{
		func() error { return validateAgentPluginManifests(absBase) },
		func() error { return discoverDataModels(doc, absBase) },
		func() error { return discoverSkills(doc, rootID, absBase) },
		func() error { return discoverMCPServers(doc, rootID, absBase) },
		func() error { return discoverPythonUnits(doc, rootID, absBase) },
		func() error { return discoverSubagents(doc, rootID, absBase) },
		func() error { return discoverExtensions(doc, rootID, absBase) },
	}
	for _, scan := range scanners {
		// Abort bundle loading on the first scanner validation error.
		if err := scan(); err != nil {
			return err
		}
	}
	return nil
}

// ensureDiscoveryMaps initializes nil IR maps before inserting discovered folder resources.
func ensureDiscoveryMaps(doc *Document) {
	if doc.Models == nil {
		doc.Models = make(map[string]ModelSpec)
	}
	if doc.Agents == nil {
		doc.Agents = make(map[string]AgentSpec)
	}
	if doc.Tools == nil {
		doc.Tools = make(map[string]ToolSpec)
	}
	if doc.MCPServers == nil {
		doc.MCPServers = make(map[string]MCPServerSpec)
	}
	if doc.Skills == nil {
		doc.Skills = make(map[string]SkillSpec)
	}
}

// canonicalBaseDir returns the symlink-resolved absolute directory path for containment checks.
func canonicalBaseDir(baseDir string) (string, error) {
	abs, err := filepath.Abs(baseDir)
	if err != nil {
		return "", err
	}
	resolved, err := filepath.EvalSymlinks(abs)
	if err != nil {
		return "", err
	}
	return resolved, nil
}

// resolveContainedEntry ensures a candidate path stays inside absBase after symlink resolution.
func resolveContainedEntry(absBase, candidate string) (string, bool) {
	resolved, err := filepath.EvalSymlinks(candidate)
	if err != nil {
		return "", false
	}
	rel, err := filepath.Rel(absBase, resolved)
	if err != nil || rel == ".." || strings.HasPrefix(rel, ".."+string(filepath.Separator)) {
		return "", false
	}
	return resolved, true
}

// resolveRootAgentID selects the single or entrypoint agent that receives auto-discovered bundle resources.
func resolveRootAgentID(doc *Document) string {
	// Prefer the declared entrypoint agent when present in doc.Agents.
	if doc.Entrypoint.Kind == "agent" {
		if _, ok := doc.Agents[doc.Entrypoint.ID]; ok {
			return doc.Entrypoint.ID
		}
	}
	// Select the sole declared agent when the document defines only one agent.
	if len(doc.Agents) == 1 {
		for id := range doc.Agents {
			return id
		}
	}
	// Fall back to an agent matching metadata.name when multiple agents exist.
	if _, ok := doc.Agents[doc.Metadata.Name]; ok {
		return doc.Metadata.Name
	}
	return ""
}

// attachRootInstructions binds sibling instructions.md to the root agent when no instruction is set.
func attachRootInstructions(doc *Document, rootID, absBase string) {
	if rootID == "" {
		return
	}
	agent := doc.Agents[rootID]
	// Preserve explicit inline or file instructions already set on the root agent.
	if agent.Instruction != nil && (hasNonEmpty(agent.Instruction.Inline) || hasNonEmpty(agent.Instruction.File)) {
		return
	}
	if spec := siblingInstructionsSpec(absBase); spec != nil {
		agent.Instruction = spec
		doc.Agents[rootID] = agent
	}
}

// hasNonEmpty reports whether a nullable string pointer holds non-whitespace text.
func hasNonEmpty(val *string) bool {
	return val != nil && strings.TrimSpace(*val) != ""
}

// isPublicEntryName excludes dotfiles and underscore-prefixed guide/private files.
func isPublicEntryName(name string) bool {
	return name != "" && !strings.HasPrefix(name, ".") && !strings.HasPrefix(name, "_")
}

// appendUnique appends id to slice only when absent, preserving existing order.
func appendUnique(slice []string, id string) []string {
	for _, existing := range slice {
		if existing == id {
			return slice
		}
	}
	return append(slice, id)
}

// validateAgentPluginManifests checks every agent-plugins/<name>/plugin.json manifest when present.
func validateAgentPluginManifests(absBase string) error {
	pluginsDir, ok := resolveContainedEntry(absBase, filepath.Join(absBase, "agent-plugins"))
	if !ok {
		return nil
	}
	entries, err := os.ReadDir(pluginsDir)
	if err != nil {
		return nil
	}
	for _, entry := range entries {
		if !entry.IsDir() || !isPublicEntryName(entry.Name()) {
			continue
		}
		if err := validateSinglePluginManifest(absBase, filepath.Join(pluginsDir, entry.Name()), entry.Name()); err != nil {
			return err
		}
	}
	return nil
}

// validateSinglePluginManifest validates Agent Plugins 1.0 schema invariants for plugin.json if present.
func validateSinglePluginManifest(absBase, pluginDir, pluginName string) error {
	manifestPath, ok := resolveContainedEntry(absBase, filepath.Join(pluginDir, "plugin.json"))
	if !ok {
		return nil
	}
	info, err := os.Stat(manifestPath)
	if err != nil || !info.Mode().IsRegular() {
		return fmt.Errorf("agent-plugin %q: plugin.json must be a regular file", pluginName)
	}
	// Reject oversized manifests before decoding to guard against resource exhaustion.
	if info.Size() > maxPluginJSONBytes {
		return fmt.Errorf("agent-plugin %q: plugin.json exceeds 1 MiB limit", pluginName)
	}
	raw, err := os.ReadFile(manifestPath)
	if err != nil {
		return fmt.Errorf("agent-plugin %q: read plugin.json: %w", pluginName, err)
	}
	return verifyPluginManifestJSON(pluginName, raw)
}

// verifyPluginManifestJSON validates required $schema, name syntax, and optional metadata field types.
func verifyPluginManifestJSON(pluginName string, raw []byte) error {
	var obj map[string]any
	if err := json.Unmarshal(raw, &obj); err != nil {
		return fmt.Errorf("agent-plugin %q: invalid plugin.json: %w", pluginName, err)
	}
	if schema, _ := obj["$schema"].(string); schema != agentPluginSchemaURL {
		return fmt.Errorf("agent-plugin %q: plugin.json must declare $schema %s", pluginName, agentPluginSchemaURL)
	}
	name, _ := obj["name"].(string)
	if !isValidPluginName(name) {
		return fmt.Errorf("agent-plugin %q: invalid plugin name %q", pluginName, name)
	}
	return validatePluginMetadataFields(pluginName, obj)
}

// isValidPluginName enforces Agent Plugins 1.0 lowercase identifier rules.
func isValidPluginName(name string) bool {
	if len(name) < 1 || len(name) > 64 {
		return false
	}
	if strings.Contains(name, "--") || strings.Contains(name, "..") {
		return false
	}
	return agentPluginNamePattern.MatchString(name)
}

// validatePluginMetadataFields verifies string metadata fields and keywords/author shapes.
func validatePluginMetadataFields(pluginName string, obj map[string]any) error {
	for _, key := range []string{"version", "description", "homepage", "repository", "license"} {
		val, exists := obj[key]
		if !exists {
			continue
		}
		if _, ok := val.(string); !ok {
			return fmt.Errorf("agent-plugin %q: metadata field %q must be a string", pluginName, key)
		}
	}
	if kw, exists := obj["keywords"]; exists {
		if err := validateStringSliceJSON(pluginName, "keywords", kw); err != nil {
			return err
		}
	}
	if author, exists := obj["author"]; exists {
		if _, ok := author.(map[string]any); !ok {
			return fmt.Errorf("agent-plugin %q: author must be a JSON object", pluginName)
		}
	}
	return nil
}

// validateStringSliceJSON confirms a JSON array contains only string items.
func validateStringSliceJSON(pluginName, field string, raw any) error {
	items, ok := raw.([]any)
	if !ok {
		return fmt.Errorf("agent-plugin %q: %s must be an array of strings", pluginName, field)
	}
	for _, item := range items {
		if _, ok := item.(string); !ok {
			return fmt.Errorf("agent-plugin %q: %s must contain only strings", pluginName, field)
		}
	}
	return nil
}

// discoverDataModels scans models/*.schema.json into doc.DataModels.
func discoverDataModels(doc *Document, absBase string) error {
	entries, dir, ok := readContainedSubdir(absBase, "models")
	if !ok {
		return nil
	}
	for _, entry := range entries {
		if entry.IsDir() || !isPublicEntryName(entry.Name()) {
			continue
		}
		name, ok := dataModelStem(entry.Name())
		if !ok {
			continue
		}
		if err := registerDataModelFile(doc, absBase, filepath.Join(dir, entry.Name()), name, entry.Name()); err != nil {
			return err
		}
	}
	return nil
}

// dataModelStem strips .schema.json from a models/ filename. Data models are JSON Schema documents only.
func dataModelStem(filename string) (string, bool) {
	// Anything else in models/, such as Go structs or notes, is not a declared data model.
	if !strings.HasSuffix(strings.ToLower(filename), ".schema.json") {
		return "", false
	}
	return filename[:len(filename)-len(".schema.json")], true
}

// registerDataModelFile decodes one JSON Schema file into doc.DataModels.
func registerDataModelFile(doc *Document, absBase, path, name, filename string) error {
	if _, exists := doc.DataModels[name]; exists {
		return nil
	}
	resolved, ok := resolveContainedEntry(absBase, path)
	if !ok {
		return nil
	}
	var schema map[string]any
	if err := decodeJSONFile(resolved, &schema); err != nil {
		return fmt.Errorf("dataModel %s: %w", filename, err)
	}
	if doc.DataModels == nil {
		doc.DataModels = make(map[string]map[string]any)
	}
	doc.DataModels[name] = schema
	return nil
}

// readContainedSubdir lists directory entries when absBase/subdir exists inside absBase.
func readContainedSubdir(absBase, subdir string) ([]os.DirEntry, string, bool) {
	resolved, ok := resolveContainedEntry(absBase, filepath.Join(absBase, subdir))
	if !ok {
		return nil, "", false
	}
	entries, err := os.ReadDir(resolved)
	if err != nil {
		return nil, "", false
	}
	return entries, resolved, true
}

// decodeJSONFile reads a JSON document into target.
func decodeJSONFile(path string, target any) error {
	raw, err := os.ReadFile(path)
	if err != nil {
		return err
	}
	return json.Unmarshal(raw, target)
}

// decodeStrictYAMLFile reads and strictly decodes a YAML file into target. Only mcp/*.yaml connections use YAML.
func decodeStrictYAMLFile(path string, target any) error {
	raw, err := os.ReadFile(path)
	if err != nil {
		return err
	}
	dec := yaml.NewDecoder(bytes.NewReader(raw))
	// Reject unknown keys so a misspelled setting fails instead of being ignored.
	dec.KnownFields(true)
	return dec.Decode(target)
}

// discoverSkills scans skills/*/SKILL.md and agent-plugins/*/skills/*/SKILL.md directories.
func discoverSkills(doc *Document, rootID, absBase string) error {
	for _, skillsDir := range collectSkillRoots(absBase) {
		if err := scanSkillsDir(doc, rootID, absBase, skillsDir); err != nil {
			return err
		}
	}
	return nil
}

// collectSkillRoots lists standard skills/ and plugin skills/ directories contained in absBase.
func collectSkillRoots(absBase string) []string {
	roots := []string{}
	if dir, ok := resolveContainedEntry(absBase, filepath.Join(absBase, "skills")); ok {
		roots = append(roots, dir)
	}
	entries, pluginsDir, ok := readContainedSubdir(absBase, "agent-plugins")
	if !ok {
		return roots
	}
	for _, entry := range entries {
		if !entry.IsDir() || !isPublicEntryName(entry.Name()) {
			continue
		}
		if dir, ok := resolveContainedEntry(absBase, filepath.Join(pluginsDir, entry.Name(), "skills")); ok {
			roots = append(roots, dir)
		}
	}
	return roots
}

// scanSkillsDir loads each public skill subdirectory containing a SKILL.md manifest.
func scanSkillsDir(doc *Document, rootID, absBase, skillsDir string) error {
	entries, err := os.ReadDir(skillsDir)
	if err != nil {
		return nil
	}
	for _, entry := range entries {
		if !entry.IsDir() || !isPublicEntryName(entry.Name()) {
			continue
		}
		if err := registerSkillDir(doc, rootID, absBase, filepath.Join(skillsDir, entry.Name()), entry.Name()); err != nil {
			return err
		}
	}
	return nil
}

// registerSkillDir parses SKILL.md frontmatter and companion resources without overriding explicit YAML entries.
func registerSkillDir(doc *Document, rootID, absBase, skillDir, folderName string) error {
	resolvedDir, ok := resolveContainedEntry(absBase, skillDir)
	if !ok {
		return nil
	}
	mdPath, ok := resolveContainedEntry(absBase, filepath.Join(resolvedDir, "SKILL.md"))
	if !ok {
		return nil
	}
	raw, err := os.ReadFile(mdPath)
	if err != nil {
		return nil
	}
	name, desc := parseSkillFrontmatter(string(raw), folderName)
	id := folderName
	if name != "" {
		id = name
	}
	// Preserve explicit YAML skill definitions while still ensuring discovery order is deterministic.
	if _, exists := doc.Skills[id]; !exists {
		relMD, err := filepath.Rel(absBase, mdPath)
		if err != nil {
			return err
		}
		doc.Skills[id] = SkillSpec{
			Name:        id,
			Description: desc,
			Path:        filepath.ToSlash(relMD),
			Resources:   collectSkillResources(absBase, resolvedDir),
		}
	}
	attachAgentSkill(doc, rootID, id)
	return nil
}

// parseSkillFrontmatter extracts optional YAML frontmatter name and description fields from SKILL.md.
func parseSkillFrontmatter(content, fallbackName string) (string, string) {
	trimmed := strings.TrimPrefix(content, "\uFEFF")
	if !strings.HasPrefix(trimmed, "---\n") && !strings.HasPrefix(trimmed, "---\r\n") {
		return fallbackName, ""
	}
	rest := trimmed[4:]
	endIdx := strings.Index(rest, "\n---")
	if endIdx < 0 {
		return fallbackName, ""
	}
	var fm struct {
		Name        string `yaml:"name"`
		Description string `yaml:"description"`
	}
	if err := yaml.Unmarshal([]byte(rest[:endIdx]), &fm); err != nil {
		return fallbackName, ""
	}
	name := strings.TrimSpace(fm.Name)
	if name == "" {
		name = fallbackName
	}
	return name, strings.TrimSpace(fm.Description)
}

// collectSkillResources lists public companion files inside a skill directory excluding SKILL.md.
func collectSkillResources(absBase, skillDir string) []string {
	var resources []string
	_ = filepath.WalkDir(skillDir, func(path string, entry os.DirEntry, walkErr error) error {
		if walkErr != nil {
			return nil
		}
		if entry.IsDir() {
			if path != skillDir && !isPublicEntryName(entry.Name()) {
				return filepath.SkipDir
			}
			return nil
		}
		if !isPublicEntryName(entry.Name()) || entry.Name() == "SKILL.md" {
			return nil
		}
		resolved, ok := resolveContainedEntry(absBase, path)
		if !ok {
			return nil
		}
		// Store resource paths relative to the skill directory because runtime skill loaders join resources onto skillDir.
		if rel, err := filepath.Rel(skillDir, resolved); err == nil {
			resources = append(resources, filepath.ToSlash(rel))
		}
		return nil
	})
	sort.Strings(resources)
	return resources
}

// attachAgentSkill appends a discovered skill ID to the root agent without duplication.
func attachAgentSkill(doc *Document, rootID, skillID string) {
	if rootID == "" {
		return
	}
	agent := doc.Agents[rootID]
	agent.Skills = appendUnique(agent.Skills, skillID)
	doc.Agents[rootID] = agent
}

// discoverMCPServers scans mcp/*.{yaml,yml,json} and agent-plugins/*/mcp.json declarations.
func discoverMCPServers(doc *Document, rootID, absBase string) error {
	if err := scanMCPDir(doc, rootID, absBase); err != nil {
		return err
	}
	return scanPluginMCPFiles(doc, rootID, absBase)
}

// scanMCPDir loads each public YAML or JSON MCP server spec keyed by filename stem.
func scanMCPDir(doc *Document, rootID, absBase string) error {
	entries, resolvedDir, ok := readContainedSubdir(absBase, "mcp")
	if !ok {
		return nil
	}
	for _, entry := range entries {
		if entry.IsDir() || !isPublicEntryName(entry.Name()) {
			continue
		}
		if err := registerMCPFile(doc, rootID, absBase, filepath.Join(resolvedDir, entry.Name()), entry.Name()); err != nil {
			return err
		}
	}
	return nil
}

// registerMCPFile decodes one mcp/<name>.{yaml,yml,json} file into doc.MCPServers if not explicitly set.
func registerMCPFile(doc *Document, rootID, absBase, path, filename string) error {
	ext := strings.ToLower(filepath.Ext(filename))
	if ext != ".yaml" && ext != ".yml" && ext != ".json" {
		return nil
	}
	resolved, ok := resolveContainedEntry(absBase, path)
	if !ok {
		return nil
	}
	id := strings.TrimSuffix(filename, filepath.Ext(filename))
	if _, exists := doc.MCPServers[id]; !exists {
		spec, err := decodeMCPServerFile(resolved, ext)
		if err != nil {
			return fmt.Errorf("mcp %s: %w", filename, err)
		}
		doc.MCPServers[id] = spec
	}
	attachAgentMCP(doc, rootID, id)
	return nil
}

// mcpFileEntry extends MCPServerSpec decoding with the short openapi YAML/JSON alias used in mcp/*.yaml.
type mcpFileEntry struct {
	MCPServerSpec `yaml:",inline"`
	OpenAPI       *string `json:"openapi,omitempty" yaml:"openapi,omitempty"`
}

// decodeMCPServerFile parses either YAML or JSON into a canonical MCPServerSpec.
func decodeMCPServerFile(path, ext string) (MCPServerSpec, error) {
	var entry mcpFileEntry
	if ext == ".json" {
		raw, err := os.ReadFile(path)
		if err != nil {
			return MCPServerSpec{}, err
		}
		dec := json.NewDecoder(bytes.NewReader(raw))
		dec.DisallowUnknownFields()
		if err := dec.Decode(&entry); err != nil {
			return MCPServerSpec{}, err
		}
	} else {
		if err := decodeStrictYAMLFile(path, &entry); err != nil {
			return MCPServerSpec{}, err
		}
	}
	return normalizeMCPFileEntry(entry)
}

// normalizeMCPFileEntry resolves the short openapi alias and defaults transport to "openapi" when omitted.
func normalizeMCPFileEntry(entry mcpFileEntry) (MCPServerSpec, error) {
	spec := entry.MCPServerSpec
	alias := strings.TrimSpace(derefString(entry.OpenAPI))
	canon := strings.TrimSpace(derefString(spec.OpenAPISpec))
	// Reject conflicting declarations when both openapi and openApiSpec are specified.
	if alias != "" && canon != "" && alias != canon {
		return MCPServerSpec{}, fmt.Errorf("conflicting openapi (%q) and openApiSpec (%q)", alias, canon)
	}
	if canon == "" && alias != "" {
		spec.OpenAPISpec = &alias
		canon = alias
	}
	// Reject upward traversal for local relative OpenAPI spec paths while allowing URLs.
	if err := validateRelativeOpenAPIPath(canon); err != nil {
		return MCPServerSpec{}, err
	}
	// Infer the openapi transport when a spec path is supplied without an explicit transport.
	if canon != "" && strings.TrimSpace(spec.Transport) == "" {
		spec.Transport = "openapi"
	}
	return spec, nil
}

// validateRelativeOpenAPIPath rejects local relative OpenAPI paths that escape the bundle root.
func validateRelativeOpenAPIPath(specPath string) error {
	if specPath == "" || strings.Contains(specPath, "://") || filepath.IsAbs(specPath) {
		return nil
	}
	cleaned := filepath.Clean(specPath)
	if cleaned == ".." || strings.HasPrefix(cleaned, ".."+string(filepath.Separator)) {
		return fmt.Errorf("openapi spec path %q escapes bundle root", specPath)
	}
	return nil
}

// scanPluginMCPFiles imports {"mcpServers": {...}} maps from agent-plugins/*/mcp.json.
func scanPluginMCPFiles(doc *Document, rootID, absBase string) error {
	entries, pluginsDir, ok := readContainedSubdir(absBase, "agent-plugins")
	if !ok {
		return nil
	}
	for _, entry := range entries {
		if !entry.IsDir() || !isPublicEntryName(entry.Name()) {
			continue
		}
		if err := loadPluginMCPJSON(doc, rootID, absBase, entry.Name(), filepath.Join(pluginsDir, entry.Name(), "mcp.json")); err != nil {
			return err
		}
	}
	return nil
}

// pluginMCPServerEntry extends MCPServerSpec decoding with Agent Plugins 1.0 transport and command+args aliases.
type pluginMCPServerEntry struct {
	MCPServerSpec
	Type       string          `json:"type,omitempty"`
	RawCommand json.RawMessage `json:"command,omitempty"`
	Args       []string        `json:"args,omitempty"`
}

// normalizePluginMCPEntry maps Agent Plugins 1.0 type/transport and command+args forms onto canonical IR fields.
func normalizePluginMCPEntry(entry pluginMCPServerEntry) MCPServerSpec {
	spec := entry.MCPServerSpec
	raw := strings.TrimSpace(spec.Transport)
	// Fall back to Agent Plugins 1.0 "type" when explicit IR "transport" is omitted.
	if raw == "" {
		raw = entry.Type
	}
	spec.Transport = mapPluginMCPTransport(raw)
	spec.Command = decodePluginCommand(entry.RawCommand, entry.Args)
	return spec
}

// decodePluginCommand combines either a string command or string-slice command with optional args.
func decodePluginCommand(raw json.RawMessage, args []string) []string {
	trimmed := bytes.TrimSpace(raw)
	if len(trimmed) == 0 || bytes.Equal(trimmed, []byte("null")) {
		return nil
	}
	// Accept Agent Plugins 1.0 scalar "command" paired with separate "args".
	if trimmed[0] == '"' {
		var bin string
		if err := json.Unmarshal(trimmed, &bin); err != nil || strings.TrimSpace(bin) == "" {
			return nil
		}
		out := make([]string, 0, 1+len(args))
		out = append(out, bin)
		return append(out, args...)
	}
	var parts []string
	if err := json.Unmarshal(trimmed, &parts); err != nil {
		return nil
	}
	// Append separate args if present alongside an array command.
	if len(args) > 0 {
		parts = append(parts, args...)
	}
	return parts
}

// mapPluginMCPTransport converts Agent Plugins 1.0 transport labels to canonical IR values.
func mapPluginMCPTransport(rawType string) string {
	switch strings.ToLower(strings.TrimSpace(rawType)) {
	case "streamable-http", "streamable_http":
		return "streamable_http"
	case "sse":
		return "sse"
	case "stdio":
		return "stdio"
	default:
		return strings.TrimSpace(rawType)
	}
}

// loadPluginMCPJSON merges one Agent Plugins 1.0 mcp.json file into doc.MCPServers, warning and skipping invalid files.
func loadPluginMCPJSON(doc *Document, rootID, absBase, pluginName, path string) error {
	resolved, ok := resolveContainedEntry(absBase, path)
	if !ok {
		return nil
	}
	raw, err := os.ReadFile(resolved)
	if err != nil {
		return nil
	}
	var payload struct {
		MCPServers map[string]pluginMCPServerEntry `json:"mcpServers"`
	}
	// Warn and skip malformed plugin mcp.json instead of aborting the entire bundle load.
	if err := json.Unmarshal(raw, &payload); err != nil {
		fmt.Fprintf(os.Stderr, "warning: skipping invalid plugin MCP config %s: %v\n", path, err)
		return nil
	}
	pluginRoot := filepath.Dir(resolved)
	registerPluginMCPServers(doc, rootID, pluginName, pluginRoot, path, payload.MCPServers)
	return nil
}

// registerPluginMCPServers validates, substitutes plugin path variables, and attaches decoded plugin MCP entries in sorted order.
func registerPluginMCPServers(doc *Document, rootID, pluginName, pluginRoot, path string, entries map[string]pluginMCPServerEntry) {
	keys := make([]string, 0, len(entries))
	for k := range entries {
		keys = append(keys, k)
	}
	sort.Strings(keys)
	dataDir := pluginDataDir(pluginRoot, pluginName)
	for _, id := range keys {
		spec := normalizePluginMCPEntry(entries[id])
		// Expand plugin root/data placeholders on stdio MCP configs so spawned commands find bundled assets.
		if spec.Transport == "stdio" {
			spec = expandPluginStdioVars(spec, pluginRoot, dataDir)
		}
		// Warn and skip invalid server entries rather than failing the whole bundle load.
		if err := validateMCPServer(id, spec); err != nil {
			fmt.Fprintf(os.Stderr, "warning: skipping invalid plugin MCP server %q in %s: %v\n", id, path, err)
			continue
		}
		// Preserve explicit mcp/*.yaml or prior declarations with the same ID.
		if _, exists := doc.MCPServers[id]; !exists {
			doc.MCPServers[id] = spec
		}
		attachAgentMCP(doc, rootID, id)
	}
}

// pluginDataDir resolves and creates a plugin's persistent data directory from HARNEST_PLUGIN_DATA_DIR or ~/.local/share/harnest/agent-plugins/<name>.
func pluginDataDir(pluginRoot, pluginName string) string {
	dir := resolvePluginDataDirPath(pluginRoot, pluginName)
	// Ensure persistent plugin storage exists before spawning stdio MCP servers.
	if err := os.MkdirAll(dir, 0o700); err != nil {
		fmt.Fprintf(os.Stderr, "warning: could not create plugin data dir %s: %v\n", dir, err)
	}
	return dir
}

// resolvePluginDataDirPath computes the target directory path for plugin data without side effects.
func resolvePluginDataDirPath(pluginRoot, pluginName string) string {
	// Prefer the operator-configured plugin data root when HARNEST_PLUGIN_DATA_DIR is set.
	if base := strings.TrimSpace(os.Getenv("HARNEST_PLUGIN_DATA_DIR")); base != "" {
		return filepath.Join(base, pluginName)
	}
	// Default to ~/.local/share/harnest/agent-plugins/<plugin-name> per Agent Plugins 1.0 convention.
	if home, err := os.UserHomeDir(); err == nil && strings.TrimSpace(home) != "" {
		return filepath.Join(home, ".local", "share", "harnest", "agent-plugins", pluginName)
	}
	return filepath.Join(pluginRoot, ".data")
}

// expandPluginStdioVars substitutes ${PLUGIN_ROOT}, ${PLUGIN_DATA}, and ${HARNEST_PLUGIN_DATA_DIR} and resolves ./ paths in stdio MCP configs.
func expandPluginStdioVars(spec MCPServerSpec, pluginRoot, pluginData string) MCPServerSpec {
	replacer := strings.NewReplacer(
		"${PLUGIN_ROOT}", pluginRoot,
		"${PLUGIN_DATA}", pluginData,
		"${HARNEST_PLUGIN_DATA_DIR}", pluginData,
	)
	if len(spec.Command) > 0 {
		cmd := make([]string, len(spec.Command))
		for i, part := range spec.Command {
			cmd[i] = expandPluginPath(replacer.Replace(part), pluginRoot)
		}
		spec.Command = cmd
	}
	if spec.Cwd != nil {
		expanded := expandPluginPath(replacer.Replace(*spec.Cwd), pluginRoot)
		spec.Cwd = &expanded
	}
	if len(spec.Env) > 0 {
		env := make(map[string]string, len(spec.Env))
		for k, v := range spec.Env {
			env[k] = replacer.Replace(v)
		}
		spec.Env = env
	}
	return spec
}

// expandPluginPath resolves leading "./" relative paths against pluginRoot while leaving other tokens unchanged.
func expandPluginPath(val, pluginRoot string) string {
	// Resolve plugin-relative script or working-directory paths against the discovered plugin root.
	if strings.HasPrefix(val, "./") {
		return filepath.Join(pluginRoot, val)
	}
	return val
}

// attachAgentMCP appends a discovered MCP server ID to the root agent without duplication.
func attachAgentMCP(doc *Document, rootID, mcpID string) {
	if rootID == "" {
		return
	}
	agent := doc.Agents[rootID]
	agent.MCP = appendUnique(agent.MCP, mcpID)
	doc.Agents[rootID] = agent
}

// discoverPythonUnits inspects tools/*.py, tasks/*.py, cron/*.py, and lifecycle/*.py via host Python only when present.
func discoverPythonUnits(doc *Document, rootID, absBase string) error {
	// Never invoke Python for pure declarative Go/YAML/Node bundles.
	if !hasPublicPythonUnits(absBase) {
		return nil
	}
	inspected, err := InspectPythonUnits(absBase)
	if err != nil {
		return err
	}
	mergeInspectedPythonUnits(doc, rootID, inspected)
	return nil
}

// hasPublicPythonUnits reports whether any public .py unit file exists under tools/, tasks/, cron/, or lifecycle/.
func hasPublicPythonUnits(absBase string) bool {
	for _, subdir := range []string{"tools", "tasks", "cron", "lifecycle"} {
		entries, _, ok := readContainedSubdir(absBase, subdir)
		if !ok {
			continue
		}
		for _, entry := range entries {
			if !entry.IsDir() && isPublicEntryName(entry.Name()) && strings.ToLower(filepath.Ext(entry.Name())) == ".py" {
				return true
			}
		}
	}
	return false
}

// mergeInspectedPythonUnits inserts Python-inspected tools, tasks, crons, and hooks without overriding existing declarations.
func mergeInspectedPythonUnits(doc *Document, rootID string, inspected *InspectedPythonUnits) {
	if inspected == nil {
		return
	}
	for _, id := range sortedToolKeys(inspected.Tools) {
		if _, exists := doc.Tools[id]; !exists {
			doc.Tools[id] = inspected.Tools[id]
		}
		attachAgentTool(doc, rootID, id)
	}
	mergeMapIfAbsent(&doc.Tasks, inspected.Tasks)
	mergeMapIfAbsent(&doc.Crons, inspected.Crons)
	mergeMapIfAbsent(&doc.Hooks, inspected.Hooks)
}

// mergeMapIfAbsent initializes dst when needed and copies entries whose keys are absent.
func mergeMapIfAbsent[V any](dst *map[string]V, src map[string]V) {
	if len(src) == 0 {
		return
	}
	if *dst == nil {
		*dst = make(map[string]V, len(src))
	}
	for k, v := range src {
		if _, exists := (*dst)[k]; !exists {
			(*dst)[k] = v
		}
	}
}

// sortedToolKeys returns tool map keys in deterministic lexicographical order.
func sortedToolKeys(m map[string]ToolSpec) []string {
	keys := make([]string, 0, len(m))
	for k := range m {
		keys = append(keys, k)
	}
	sort.Strings(keys)
	return keys
}

// pythonUnitDescribeEnvelope matches the JSON payload emitted by `python -m harnest.sdk describe <dir>`.
type pythonUnitDescribeEnvelope struct {
	Describe struct {
		Units []pythonUnitDescriptor `json:"units"`
	} `json:"describe"`
}

// pythonUnitDescriptor represents one AST-discovered unit entry from the embedded Python unit SDK.
type pythonUnitDescriptor struct {
	UnitDescriptor
	Decorators []string `json:"decorators"`
	File       string   `json:"file"`
}

// inspectPythonUnitsSubprocess extracts the embedded harnest.sdk package and runs `python -m harnest.sdk describe <dir>`.
func inspectPythonUnitsSubprocess(absBase string) (*InspectedPythonUnits, error) {
	pyExe, err := resolvePythonExecutable(absBase)
	if err != nil {
		return nil, err
	}
	tmpDir, err := os.MkdirTemp("", "harnest-unit-describe-*")
	if err != nil {
		return nil, fmt.Errorf("create temp directory for Python unit inspector: %w", err)
	}
	defer os.RemoveAll(tmpDir)
	// Extract only harnest/sdk into tmpDir so describe runs without an installed Harnest package or the runtime modules.
	if err := harnestpy.ExtractSDKTo(filepath.Join(tmpDir, "harnest")); err != nil {
		return nil, fmt.Errorf("extract embedded Python SDK: %w", err)
	}
	cmd := exec.Command(pyExe, "-m", "harnest.sdk", "describe", absBase)
	cmd.Env = prependPythonPathEnv(os.Environ(), tmpDir)
	var stdout, stderr bytes.Buffer
	cmd.Stdout = &stdout
	cmd.Stderr = &stderr
	if err := cmd.Run(); err != nil {
		detail := strings.TrimSpace(stderr.String())
		// Fall back to the process exit error when stderr is empty.
		if detail == "" {
			detail = err.Error()
		}
		return nil, fmt.Errorf("inspect Python units in %s using %s: %s", absBase, pyExe, detail)
	}
	var env pythonUnitDescribeEnvelope
	if err := json.Unmarshal(stdout.Bytes(), &env); err != nil {
		return nil, fmt.Errorf("decode Python unit inspection output for %s: %w", absBase, err)
	}
	return mapDescribedPythonUnits(env.Describe.Units)
}

// prependPythonPathEnv prepends dir to PYTHONPATH so the extracted unit SDK shadows nothing unexpected.
func prependPythonPathEnv(baseEnv []string, dir string) []string {
	out := make([]string, 0, len(baseEnv)+1)
	found := false
	for _, entry := range baseEnv {
		if strings.HasPrefix(entry, "PYTHONPATH=") {
			existing := strings.TrimPrefix(entry, "PYTHONPATH=")
			// Keep existing PYTHONPATH entries after our temp directory when non-empty.
			if existing != "" {
				out = append(out, "PYTHONPATH="+dir+string(os.PathListSeparator)+existing)
			} else {
				out = append(out, "PYTHONPATH="+dir)
			}
			found = true
			continue
		}
		out = append(out, entry)
	}
	// Add PYTHONPATH when the parent process did not already define it.
	if !found {
		out = append(out, "PYTHONPATH="+dir)
	}
	return out
}

// mapDescribedPythonUnits converts unit SDK AST descriptors into agentir InspectedPythonUnits maps.
func mapDescribedPythonUnits(units []pythonUnitDescriptor) (*InspectedPythonUnits, error) {
	out := &InspectedPythonUnits{
		Tools: map[string]ToolSpec{},
		Tasks: map[string]TaskSpec{},
		Crons: map[string]CronSpec{},
		Hooks: map[string]HookUnitSpec{},
	}
	for _, u := range units {
		// Skip incomplete descriptors lacking a unit name or source file path.
		if strings.TrimSpace(u.Name) == "" || strings.TrimSpace(u.File) == "" {
			continue
		}
		// Enforce filename-stem == symbol for undecorated Python units so auto-discovery matches v0.5.1 rules.
		if len(u.Decorators) == 0 {
			stem := strings.TrimSuffix(filepath.Base(u.File), ".py")
			// Lifecycle files register their functions as steps and hooks, so other names are helpers.
			if strings.HasPrefix(filepath.ToSlash(u.File), "lifecycle/") && stem != u.Name {
				continue
			}
			if stem != "__init__" && stem != u.Name {
				return nil, fmt.Errorf("Python unit %s exports %q but filename stem is %q", u.File, u.Name, stem)
			}
		}
		insertDescribedPythonUnit(out, u)
	}
	return out, nil
}

// insertDescribedPythonUnit inserts a single AST-discovered Python unit into the matching kind map.
func insertDescribedPythonUnit(out *InspectedPythonUnits, u pythonUnitDescriptor) {
	file := u.File
	mod := pythonModuleFromFile(file)
	sym := u.Name
	rt := ToolRuntimeSpec{Kind: "python_unit", Module: &mod, Symbol: &sym, Entrypoint: &file}
	// Static Python discovery follows the same lowering rules as live unit descriptions.
	switch u.Kind {
	case "tool":
		out.Tools[u.Name] = ToolSpec{Name: u.Name, Description: u.description(), InputSchema: u.InputSchema,
			OutputSchema: u.OutputSchema, Runtime: rt, Options: u.ToolOptions(0)}
	case "task":
		out.Tasks[u.Name] = u.TaskSpec(rt, 0)
	case "cron":
		out.Crons[u.Name] = u.CronSpec(rt, 0)
	case "hook":
		out.Hooks[u.Name] = HookUnitSpec{Name: u.Name, Description: u.description(), Runtime: rt, TimeoutSeconds: u.timeout(0)}
	}
}

// pythonModuleFromFile converts a relative Python unit path (e.g. tools/foo.py) into a dotted module name.
func pythonModuleFromFile(relFile string) string {
	trimmed := strings.TrimSuffix(filepath.ToSlash(strings.TrimSpace(relFile)), ".py")
	trimmed = strings.TrimSuffix(trimmed, "/__init__")
	return strings.ReplaceAll(trimmed, "/", ".")
}

// resolvePythonExecutable selects HARNEST_PYTHON, local .venv Python, or a supported Python on PATH.
func resolvePythonExecutable(absBase string) (string, error) {
	// Respect explicit user/CI override first.
	if envPy := strings.TrimSpace(os.Getenv("HARNEST_PYTHON")); envPy != "" {
		return envPy, nil
	}
	// Check bundle-local venv before walking up from the current working directory.
	if py := findVenvPython(absBase); py != "" {
		return py, nil
	}
	if cwd, err := os.Getwd(); err == nil {
		if py := findVenvPythonWalkingUp(cwd, 6); py != "" {
			return py, nil
		}
	}
	path, err := pythonhost.Find()
	if err != nil {
		return "", fmt.Errorf("Python unit files found in %s: %w", absBase, err)
	}
	return path, nil
}

// findVenvPython returns <dir>/.venv/bin/python when it exists as a regular file.
func findVenvPython(dir string) string {
	candidate := filepath.Join(dir, ".venv", "bin", "python")
	if info, err := os.Stat(candidate); err == nil && !info.IsDir() {
		return candidate
	}
	return ""
}

// findVenvPythonWalkingUp searches up to maxLevels parent directories for a .venv/bin/python.
func findVenvPythonWalkingUp(start string, maxLevels int) string {
	cur := start
	for i := 0; i < maxLevels; i++ {
		if py := findVenvPython(cur); py != "" {
			return py
		}
		parent := filepath.Dir(cur)
		if parent == cur {
			break
		}
		cur = parent
	}
	return ""
}

// attachAgentTool appends a discovered tool ID to the root agent without duplication.
func attachAgentTool(doc *Document, rootID, toolID string) {
	if rootID == "" {
		return
	}
	agent := doc.Agents[rootID]
	agent.Tools = appendUnique(agent.Tools, toolID)
	doc.Agents[rootID] = agent
}

// discoverSubagents loads subagents/<name>/instructions.md folders and subagents/<name>.{go,py} files.
func discoverSubagents(doc *Document, rootID, absBase string) error {
	subDir, ok := resolveContainedEntry(absBase, filepath.Join(absBase, "subagents"))
	// Return cleanly when the bundle has no subagents/ folder.
	if !ok {
		return nil
	}
	return discoverSubagentsInDir(doc, rootID, absBase, subDir)
}

// discoverSubagentsInDir scans dir for folder-based subagents (<name>/instructions.md) and flat <name>.{go,py} files.
func discoverSubagentsInDir(doc *Document, rootID, absBase, dir string) error {
	entries, err := os.ReadDir(dir)
	// Return cleanly if dir is absent or unreadable.
	if err != nil {
		return nil
	}
	for _, entry := range entries {
		// Skip dotfiles and underscore-prefixed guide/example entries.
		if !isPublicEntryName(entry.Name()) {
			continue
		}
		if err := dispatchSubagentEntry(doc, rootID, absBase, dir, entry); err != nil {
			return err
		}
	}
	return nil
}

// dispatchSubagentEntry handles folder-based subagents/<name>/ and single-file subagents/<name>.{go,py}.
func dispatchSubagentEntry(doc *Document, rootID, absBase, dir string, entry os.DirEntry) error {
	// Route subdirectories to recursive zero-YAML folder subagent composition.
	if entry.IsDir() {
		return registerSubagentDir(doc, rootID, absBase, filepath.Join(dir, entry.Name()), entry.Name())
	}
	// Ignore Go unit test files inside subagents/.
	if strings.HasSuffix(entry.Name(), "_test.go") {
		return nil
	}
	ext := strings.ToLower(filepath.Ext(entry.Name()))
	// Accept only .go and .py flat subagent source files.
	if ext != ".go" && ext != ".py" {
		return nil
	}
	return registerSubagentSourceFile(doc, rootID, absBase, filepath.Join(dir, entry.Name()), entry.Name(), ext)
}

// registerSubagentSourceFile registers a flat subagents/<name>.{go,py} subagent inheriting the root model.
func registerSubagentSourceFile(doc *Document, rootID, absBase, subPath, filename, ext string) error {
	resolved, ok := resolveContainedEntry(absBase, subPath)
	// Ignore symlink escapes or non-regular files.
	if !ok || !isRegularFile(resolved) {
		return nil
	}
	// Mark Python required when a flat Python subagent is present.
	if ext == ".py" {
		doc.Runtime.Python.Required = true
	}
	subName := strings.TrimSuffix(filename, filepath.Ext(filename))
	modelID := ensureSubagentParentModelID(doc, rootID)
	// Register the subagent spec without clobbering an explicit earlier definition.
	if _, exists := doc.Agents[subName]; !exists {
		doc.Agents[subName] = AgentSpec{
			Name:    subName,
			Model:   modelID,
			History: "session",
		}
	}
	attachSubagentToRoot(doc, rootID, subName)
	return nil
}

// registerSubagentDir composes a child subagent folder (instructions.md, agent.go, or agent.py) and merges its resources.
func registerSubagentDir(doc *Document, rootID, absBase, subDir, subName string) error {
	resolvedDir, ok := resolveContainedEntry(absBase, subDir)
	// Skip folders that resolve outside absBase.
	if !ok {
		return nil
	}
	hasInst := hasContainedRegularFile(absBase, filepath.Join(resolvedDir, "instructions.md"))
	hasGo := hasContainedRegularFile(absBase, filepath.Join(resolvedDir, "agent.go"))
	hasPy := hasContainedRegularFile(absBase, filepath.Join(resolvedDir, "agent.py"))
	// Ignore folders without instructions.md, agent.go, or agent.py (never load retired agent.yaml).
	if !hasInst && !hasGo && !hasPy {
		return nil
	}
	// Mark Python required when the subagent directory uses agent.py.
	if hasPy {
		doc.Runtime.Python.Required = true
	}
	subDoc, err := buildSynthesizedSubagentDoc(doc, rootID, resolvedDir, subName)
	// Surface nested resource discovery errors under the subagent name.
	if err != nil {
		return fmt.Errorf("subagent %s: %w", subName, err)
	}
	// Propagate Python requirement if the child subagent discovered Python tools or extensions.
	if subDoc.Runtime.Python.Required || documentUsesPython(subDoc) {
		doc.Runtime.Python.Required = true
	}
	mergeSubagentDoc(doc, rootID, absBase, resolvedDir, subName, subDoc)
	return nil
}

// hasContainedRegularFile reports whether candidate resolves inside absBase and is a non-symlink regular file.
func hasContainedRegularFile(absBase, candidate string) bool {
	// Reject symlinks before resolving containment.
	if !isRegularFile(candidate) {
		return false
	}
	_, ok := resolveContainedEntry(absBase, candidate)
	return ok
}

// ensureSubagentParentModelID returns the root agent's model ID, registering env-backed "default" if absent.
func ensureSubagentParentModelID(doc *Document, rootID string) string {
	// Reuse the root agent's model when available in doc.Models.
	if rootID != "" {
		if m := doc.Agents[rootID].Model; m != "" {
			return m
		}
	}
	// Fall back to the sole model or register the env-backed default model.
	if len(doc.Models) == 1 {
		for id := range doc.Models {
			return id
		}
	}
	// Ensure a default model exists when the parent defines zero or multiple models.
	if _, ok := doc.Models["default"]; !ok {
		doc.Models["default"] = envBackedDefaultModel()
	}
	return "default"
}

// buildSynthesizedSubagentDoc creates a child Document inheriting the parent model and discovers its local folders.
func buildSynthesizedSubagentDoc(parent *Document, rootID, resolvedDir, subName string) (*Document, error) {
	parentModelID := ensureSubagentParentModelID(parent, rootID)
	subDoc := &Document{
		APIVersion: APIVersion,
		Metadata:   Metadata{Name: subName},
		Models:     map[string]ModelSpec{parentModelID: parent.Models[parentModelID]},
		Agents: map[string]AgentSpec{
			subName: {
				Name:        subName,
				Instruction: siblingInstructionsSpec(resolvedDir),
				Model:       parentModelID,
				History:     "session",
			},
		},
		Entrypoint: Entrypoint{Kind: "agent", ID: subName},
	}
	ensureDiscoveryMaps(subDoc)
	// Discover child-local skills/, tools/, mcp/, sandbox/, and nested subagents/.
	if err := discoverBundleResources(subDoc, resolvedDir); err != nil {
		return nil, err
	}
	return subDoc, nil
}

// attachSubagentToRoot appends subName to the root agent's Subagents slice when rootID is non-empty.
func attachSubagentToRoot(doc *Document, rootID, subName string) {
	// Skip attachment when the parent document has no single root agent.
	if rootID == "" {
		return
	}
	root := doc.Agents[rootID]
	root.Subagents = appendUnique(root.Subagents, subName)
	doc.Agents[rootID] = root
}

// mergeSubagentDoc rewrites subagent-local relative paths and merges resources into doc.
func mergeSubagentDoc(doc *Document, rootID, absBase, subDir, subName string, subDoc *Document) {
	relPrefix, err := filepath.Rel(absBase, subDir)
	// Guard against unexpected path relation errors.
	if err != nil {
		return
	}
	prefix := filepath.ToSlash(relPrefix)
	// Normalize current-directory marker "." to empty prefix.
	if prefix == "." {
		prefix = ""
	}
	subRootID := resolveRootAgentID(subDoc)
	// Guard against empty child documents.
	if subRootID == "" {
		return
	}
	mergeMapIfAbsent(&doc.Models, subDoc.Models)
	mergeMapIfAbsent(&doc.Sandboxes, subDoc.Sandboxes)
	subAgent := rebaseSubagentSpec(doc, subDoc, subDoc.Agents[subRootID], subName, prefix)
	// Merge discovered folder capabilities onto an existing code-first subagent instead of dropping them.
	mergeAgentIntoDoc(doc, subName, subAgent)
	// Propagate nested descendant folder subagents discovered under this subagent directory.
	descIDs := sortedAgentIDsExcluding(subDoc.Agents, subRootID)
	for _, descID := range descIDs {
		descAgent := rebaseSubagentSpec(doc, subDoc, subDoc.Agents[descID], descID, prefix)
		mergeAgentIntoDoc(doc, descID, descAgent)
	}
	attachSubagentToRoot(doc, rootID, subName)
}

// rebaseSubagentSpec rebases one child agent's instruction, skill, tool, and MCP references onto prefix.
func rebaseSubagentSpec(doc, subDoc *Document, agent AgentSpec, name, prefix string) AgentSpec {
	agent.Name = name
	prefixSubagentInstruction(&agent, prefix)
	agent.Skills = mergeSubagentSkills(doc, subDoc.Skills, agent.Skills, prefix)
	agent.Tools = mergeSubagentTools(doc, subDoc.Tools, agent.Tools, prefix)
	agent.MCP = mergeSubagentMCP(doc, subDoc.MCPServers, agent.MCP)
	return agent
}

// mergeAgentIntoDoc inserts agent into doc.Agents or merges folder capabilities onto an existing declaration.
func mergeAgentIntoDoc(doc *Document, name string, agent AgentSpec) {
	// Merge discovered folder capabilities onto an existing code-first subagent instead of clobbering it.
	if existing, exists := doc.Agents[name]; exists {
		existing.Tools = appendUniqueAll(existing.Tools, agent.Tools)
		existing.Skills = appendUniqueAll(existing.Skills, agent.Skills)
		existing.MCP = appendUniqueAll(existing.MCP, agent.MCP)
		existing.Sandboxes = appendUniqueAll(existing.Sandboxes, agent.Sandboxes)
		existing.Subagents = appendUniqueAll(existing.Subagents, agent.Subagents)
		doc.Agents[name] = existing
		return
	}
	doc.Agents[name] = agent
}

// sortedAgentIDsExcluding returns sorted map keys from agents omitting skipID for deterministic merging.
func sortedAgentIDsExcluding(agents map[string]AgentSpec, skipID string) []string {
	ids := make([]string, 0, len(agents))
	for id := range agents {
		// Skip the subagent root already merged under its folder name.
		if id == skipID {
			continue
		}
		ids = append(ids, id)
	}
	sort.Strings(ids)
	return ids
}

// appendUniqueAll appends every element of src into dst without introducing duplicates.
func appendUniqueAll(dst, src []string) []string {
	for _, item := range src {
		dst = appendUnique(dst, item)
	}
	return dst
}

// prefixSubagentInstruction rebases a child agent's relative instruction file path to the bundle root.
func prefixSubagentInstruction(agent *AgentSpec, prefix string) {
	if prefix == "" {
		return
	}
	if agent.Instruction != nil && hasNonEmpty(agent.Instruction.File) && !filepath.IsAbs(*agent.Instruction.File) {
		joined := filepath.ToSlash(filepath.Join(prefix, *agent.Instruction.File))
		agent.Instruction = &InstructionSpec{File: &joined}
	}
}

// mergeSubagentSkills rebases child skill paths relative to the bundle root and merges them without clobbering.
func mergeSubagentSkills(doc *Document, skills map[string]SkillSpec, refs []string, prefix string) []string {
	out := make([]string, 0, len(refs))
	for _, id := range refs {
		spec, ok := skills[id]
		if !ok {
			continue
		}
		key := id
		if prefix != "" {
			if _, exists := doc.Skills[key]; exists {
				key = strings.ReplaceAll(prefix, "/", "_") + "_" + id
			}
			spec.Path = filepath.ToSlash(filepath.Join(prefix, spec.Path))
			// Keep spec.Resources relative to spec.Path's skill directory rather than double-prefixing them.
		}
		spec.Name = key
		doc.Skills[key] = spec
		out = appendUnique(out, key)
	}
	return out
}

// mergeSubagentTools rebases child WASM/python_unit paths relative to the bundle root and merges tools without clobbering.
func mergeSubagentTools(doc *Document, tools map[string]ToolSpec, refs []string, prefix string) []string {
	out := make([]string, 0, len(refs))
	for _, id := range refs {
		spec, ok := tools[id]
		if !ok {
			continue
		}
		key := rebaseToolSpec(&spec, doc, id, prefix)
		doc.Tools[key] = spec
		out = appendUnique(out, key)
	}
	return out
}

// rebasePythonToolRuntime rebases relative Python module and entrypoint paths under a subagent folder prefix.
func rebasePythonToolRuntime(rt *ToolRuntimeSpec, prefix string) {
	if hasNonEmpty(rt.Module) {
		modPrefix := strings.ReplaceAll(prefix, "/", ".")
		// Prepend dotted subagent module path when not already prefixed.
		if !strings.HasPrefix(*rt.Module, modPrefix+".") {
			joined := modPrefix + "." + *rt.Module
			rt.Module = &joined
		}
	}
	// Rebase relative Python entrypoint paths onto the subagent folder so workers resolve the file from bundle root.
	if hasNonEmpty(rt.Entrypoint) && !filepath.IsAbs(*rt.Entrypoint) {
		cleanEntry := filepath.ToSlash(*rt.Entrypoint)
		if !strings.HasPrefix(cleanEntry, prefix+"/") {
			joined := filepath.ToSlash(filepath.Join(prefix, cleanEntry))
			rt.Entrypoint = &joined
		}
	}
}

// rebaseToolSpec rebases WASM module paths and Python module names when prefix is non-empty.
func rebaseToolSpec(spec *ToolSpec, doc *Document, id, prefix string) string {
	key := id
	if prefix == "" {
		return key
	}
	if _, exists := doc.Tools[key]; exists {
		key = strings.ReplaceAll(prefix, "/", "_") + "_" + id
	}
	if spec.Runtime.Kind == "wasm" && hasNonEmpty(spec.Runtime.Module) && !filepath.IsAbs(*spec.Runtime.Module) {
		joined := filepath.ToSlash(filepath.Join(prefix, *spec.Runtime.Module))
		spec.Runtime.Module = &joined
	}
	if spec.Runtime.Kind == "python_unit" {
		rebasePythonToolRuntime(&spec.Runtime, prefix)
	}
	return key
}

// mergeSubagentMCP merges child MCP declarations into the parent document without overwriting existing IDs.
func mergeSubagentMCP(doc *Document, servers map[string]MCPServerSpec, refs []string) []string {
	out := make([]string, 0, len(refs))
	for _, id := range refs {
		spec, ok := servers[id]
		if !ok {
			continue
		}
		if _, exists := doc.MCPServers[id]; !exists {
			doc.MCPServers[id] = spec
		}
		out = appendUnique(out, id)
	}
	return out
}
