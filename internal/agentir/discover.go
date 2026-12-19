// Package agentir provides declarative agent.yaml folder auto-discovery for Fused native bundles.
package agentir

import (
	"bytes"
	"encoding/json"
	"fmt"
	"os"
	"path/filepath"
	"regexp"
	"sort"
	"strings"

	"gopkg.in/yaml.v3"
)

var (
	pyDefPattern       = regexp.MustCompile(`^(?:async\s+)?def\s+([A-Za-z][A-Za-z0-9_]*)\s*\(([^)]*)\)\s*(?:->\s*[^:]+)?:\s*$`)
	pyDocstringPattern = regexp.MustCompile(`^\s*(?:"""([^"]*)"""|'''([^']*)''')`)
	pyOpenDocPattern   = regexp.MustCompile(`^\s*(?:"""|''')(.*)$`)
)

// discoverBundleResources populates instructions, skills, MCP servers, tools, and subagents from standard folders.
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
	if err := discoverSkills(doc, rootID, absBase); err != nil {
		return err
	}
	if err := discoverMCPServers(doc, rootID, absBase); err != nil {
		return err
	}
	if err := discoverTools(doc, rootID, absBase); err != nil {
		return err
	}
	return discoverSubagents(doc, rootID, absBase)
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
	if len(doc.Agents) == 1 {
		for id := range doc.Agents {
			return id
		}
	}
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
	// Preserve explicit inline or file instructions configured in agent.yaml.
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

// discoverSkills scans skills/*/SKILL.md and agent-plugins/*/skills/*/SKILL.md directories.
func discoverSkills(doc *Document, rootID, absBase string) error {
	roots := collectSkillRoots(absBase)
	for _, skillsDir := range roots {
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
	pluginsDir, ok := resolveContainedEntry(absBase, filepath.Join(absBase, "agent-plugins"))
	if !ok {
		return roots
	}
	entries, err := os.ReadDir(pluginsDir)
	if err != nil {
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
		if rel, err := filepath.Rel(absBase, resolved); err == nil {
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
	if err := scanMCPDir(doc, rootID, absBase, filepath.Join(absBase, "mcp")); err != nil {
		return err
	}
	return scanPluginMCPFiles(doc, rootID, absBase)
}

// scanMCPDir loads each public YAML or JSON MCP server spec keyed by filename stem.
func scanMCPDir(doc *Document, rootID, absBase, mcpDir string) error {
	resolvedDir, ok := resolveContainedEntry(absBase, mcpDir)
	if !ok {
		return nil
	}
	entries, err := os.ReadDir(resolvedDir)
	if err != nil {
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

// decodeMCPServerFile parses either YAML or JSON into a canonical MCPServerSpec.
func decodeMCPServerFile(path, ext string) (MCPServerSpec, error) {
	raw, err := os.ReadFile(path)
	if err != nil {
		return MCPServerSpec{}, err
	}
	var spec MCPServerSpec
	if ext == ".json" {
		dec := json.NewDecoder(bytes.NewReader(raw))
		dec.DisallowUnknownFields()
		return spec, dec.Decode(&spec)
	}
	dec := yaml.NewDecoder(bytes.NewReader(raw))
	dec.KnownFields(true)
	return spec, dec.Decode(&spec)
}

// scanPluginMCPFiles imports {"mcpServers": {...}} maps from agent-plugins/*/mcp.json.
func scanPluginMCPFiles(doc *Document, rootID, absBase string) error {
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
		if err := loadPluginMCPJSON(doc, rootID, absBase, filepath.Join(pluginsDir, entry.Name(), "mcp.json")); err != nil {
			return err
		}
	}
	return nil
}

// loadPluginMCPJSON merges one Agent Plugins 1.0 mcp.json file into doc.MCPServers.
func loadPluginMCPJSON(doc *Document, rootID, absBase, path string) error {
	resolved, ok := resolveContainedEntry(absBase, path)
	if !ok {
		return nil
	}
	raw, err := os.ReadFile(resolved)
	if err != nil {
		return nil
	}
	var payload struct {
		MCPServers map[string]MCPServerSpec `json:"mcpServers"`
	}
	if err := json.Unmarshal(raw, &payload); err != nil {
		return fmt.Errorf("decode %s: %w", path, err)
	}
	keys := make([]string, 0, len(payload.MCPServers))
	for k := range payload.MCPServers {
		keys = append(keys, k)
	}
	sort.Strings(keys)
	for _, id := range keys {
		if _, exists := doc.MCPServers[id]; !exists {
			doc.MCPServers[id] = payload.MCPServers[id]
		}
		attachAgentMCP(doc, rootID, id)
	}
	return nil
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

// discoverTools scans units/*.wasm, tools/*.wasm, tools/*.{yaml,yml}, and tools/*.py.
func discoverTools(doc *Document, rootID, absBase string) error {
	wasmStems := map[string]bool{}
	for _, folder := range []string{"units", "tools"} {
		if err := scanWasmTools(doc, rootID, absBase, folder, wasmStems); err != nil {
			return err
		}
	}
	if err := scanYAMLTools(doc, rootID, absBase, wasmStems); err != nil {
		return err
	}
	return scanPythonTools(doc, rootID, absBase)
}

// scanWasmTools registers compiled .wasm tools and merges optional sibling metadata files.
func scanWasmTools(doc *Document, rootID, absBase, folder string, wasmStems map[string]bool) error {
	dir, ok := resolveContainedEntry(absBase, filepath.Join(absBase, folder))
	if !ok {
		return nil
	}
	entries, err := os.ReadDir(dir)
	if err != nil {
		return nil
	}
	for _, entry := range entries {
		if entry.IsDir() || !isPublicEntryName(entry.Name()) || strings.ToLower(filepath.Ext(entry.Name())) != ".wasm" {
			continue
		}
		stem := strings.TrimSuffix(entry.Name(), filepath.Ext(entry.Name()))
		wasmStems[folder+"/"+stem] = true
		registerWasmTool(doc, rootID, absBase, dir, folder, entry.Name(), stem)
	}
	return nil
}

// registerWasmTool adds a discovered WASM module tool unless explicit YAML already defined its ID.
func registerWasmTool(doc *Document, rootID, absBase, dir, folder, filename, stem string) {
	resolved, ok := resolveContainedEntry(absBase, filepath.Join(dir, filename))
	if !ok {
		return
	}
	if _, exists := doc.Tools[stem]; !exists {
		rel, err := filepath.Rel(absBase, resolved)
		if err != nil {
			return
		}
		modPath := filepath.ToSlash(rel)
		spec := ToolSpec{Name: stem, Runtime: ToolRuntimeSpec{Kind: "wasm", Module: &modPath}}
		applyWasmMetadataSibling(&spec, absBase, filepath.Join(dir, stem))
		doc.Tools[stem] = spec
	}
	attachAgentTool(doc, rootID, stem)
}

// applyWasmMetadataSibling overlays optional <stem>.yaml or <stem>.json metadata onto a discovered WASM tool.
func applyWasmMetadataSibling(spec *ToolSpec, absBase, stemPath string) {
	for _, ext := range []string{".yaml", ".yml", ".json"} {
		resolved, ok := resolveContainedEntry(absBase, stemPath+ext)
		if !ok {
			continue
		}
		meta, err := decodeToolMetadataFile(resolved, ext)
		if err != nil {
			continue
		}
		mergeToolMetadata(spec, meta)
		return
	}
}

// mergeToolMetadata copies optional description, schemas, and execution options from sidecar metadata.
func mergeToolMetadata(dst *ToolSpec, meta ToolSpec) {
	if meta.Name != "" {
		dst.Name = meta.Name
	}
	if meta.Description != nil {
		dst.Description = meta.Description
	}
	if meta.InputSchema != nil {
		dst.InputSchema = meta.InputSchema
	}
	if meta.OutputSchema != nil {
		dst.OutputSchema = meta.OutputSchema
	}
	if meta.Options != nil {
		dst.Options = meta.Options
	}
}

// scanYAMLTools registers standalone declarative tools/*.yaml tool definitions.
func scanYAMLTools(doc *Document, rootID, absBase string, wasmStems map[string]bool) error {
	dir, ok := resolveContainedEntry(absBase, filepath.Join(absBase, "tools"))
	if !ok {
		return nil
	}
	entries, err := os.ReadDir(dir)
	if err != nil {
		return nil
	}
	for _, entry := range entries {
		if err := maybeRegisterYAMLTool(doc, rootID, absBase, dir, entry, wasmStems); err != nil {
			return err
		}
	}
	return nil
}

// maybeRegisterYAMLTool decodes one tools/*.yaml file unless it serves as metadata for a sibling .wasm file.
func maybeRegisterYAMLTool(doc *Document, rootID, absBase, dir string, entry os.DirEntry, wasmStems map[string]bool) error {
	ext := strings.ToLower(filepath.Ext(entry.Name()))
	if entry.IsDir() || !isPublicEntryName(entry.Name()) || (ext != ".yaml" && ext != ".yml") {
		return nil
	}
	stem := strings.TrimSuffix(entry.Name(), filepath.Ext(entry.Name()))
	// Skip sidecar metadata files already merged onto a sibling .wasm tool.
	if wasmStems["tools/"+stem] {
		return nil
	}
	resolved, ok := resolveContainedEntry(absBase, filepath.Join(dir, entry.Name()))
	if !ok {
		return nil
	}
	if _, exists := doc.Tools[stem]; !exists {
		spec, err := decodeToolMetadataFile(resolved, ext)
		if err != nil {
			return fmt.Errorf("tool %s: %w", entry.Name(), err)
		}
		if spec.Name == "" {
			spec.Name = stem
		}
		doc.Tools[stem] = spec
	}
	attachAgentTool(doc, rootID, stem)
	return nil
}

// decodeToolMetadataFile parses one YAML or JSON tool specification file.
func decodeToolMetadataFile(path, ext string) (ToolSpec, error) {
	raw, err := os.ReadFile(path)
	if err != nil {
		return ToolSpec{}, err
	}
	var spec ToolSpec
	if ext == ".json" {
		return spec, json.Unmarshal(raw, &spec)
	}
	return spec, yaml.Unmarshal(raw, &spec)
}

// scanPythonTools inspects top-level public functions inside tools/*.py as python_unit tools.
func scanPythonTools(doc *Document, rootID, absBase string) error {
	dir, ok := resolveContainedEntry(absBase, filepath.Join(absBase, "tools"))
	if !ok {
		return nil
	}
	entries, err := os.ReadDir(dir)
	if err != nil {
		return nil
	}
	for _, entry := range entries {
		if entry.IsDir() || !isPublicEntryName(entry.Name()) || strings.ToLower(filepath.Ext(entry.Name())) != ".py" {
			continue
		}
		registerPythonToolFile(doc, rootID, absBase, filepath.Join(dir, entry.Name()), entry.Name())
	}
	return nil
}

// registerPythonToolFile registers each top-level public def/async def inside a tools/*.py file.
func registerPythonToolFile(doc *Document, rootID, absBase, path, filename string) {
	resolved, ok := resolveContainedEntry(absBase, path)
	if !ok {
		return
	}
	raw, err := os.ReadFile(resolved)
	if err != nil {
		return
	}
	stem := strings.TrimSuffix(filename, filepath.Ext(filename))
	modName := "tools." + stem
	for _, fn := range extractPythonFunctions(string(raw)) {
		if _, exists := doc.Tools[fn.name]; !exists {
			sym := fn.name
			mod := modName
			var desc *string
			if fn.doc != "" {
				d := fn.doc
				desc = &d
			}
			doc.Tools[fn.name] = ToolSpec{
				Name:        fn.name,
				Description: desc,
				InputSchema: fn.schema,
				Runtime:     ToolRuntimeSpec{Kind: "python_unit", Module: &mod, Symbol: &sym},
			}
		}
		attachAgentTool(doc, rootID, fn.name)
	}
}

type discoveredPyFunc struct {
	name   string
	doc    string
	schema map[string]any
}

// extractPythonFunctions finds top-level public function definitions, docstrings, and basic input schemas.
func extractPythonFunctions(source string) []discoveredPyFunc {
	lines := strings.Split(source, "\n")
	var out []discoveredPyFunc
	for i, line := range lines {
		match := pyDefPattern.FindStringSubmatch(line)
		if match == nil || strings.HasPrefix(match[1], "_") {
			continue
		}
		doc := ""
		if i+1 < len(lines) {
			doc = extractFirstDocstringLine(lines[i+1])
		}
		out = append(out, discoveredPyFunc{
			name:   match[1],
			doc:    doc,
			schema: parsePythonParamSchema(match[2]),
		})
	}
	return out
}

// extractFirstDocstringLine returns the opening summary line of a single- or multi-line docstring.
func extractFirstDocstringLine(line string) string {
	if m := pyDocstringPattern.FindStringSubmatch(line); m != nil {
		return strings.TrimSpace(m[1] + m[2])
	}
	if m := pyOpenDocPattern.FindStringSubmatch(line); m != nil {
		return strings.TrimSpace(m[1])
	}
	return ""
}

// parsePythonParamSchema converts annotated scalar/dict/list function parameters into a JSON Schema object.
func parsePythonParamSchema(params string) map[string]any {
	props := map[string]any{}
	var required []string
	for _, rawParam := range strings.Split(params, ",") {
		name, typ, hasDefault, ok := parseSinglePyParam(rawParam)
		if !ok {
			continue
		}
		props[name] = map[string]any{"type": typ}
		if !hasDefault {
			required = append(required, name)
		}
	}
	schema := map[string]any{"type": "object", "properties": props}
	if len(required) > 0 {
		schema["required"] = required
	}
	return schema
}

// parseSinglePyParam parses one parameter fragment, skipping context and *args/**kwargs markers.
func parseSinglePyParam(raw string) (string, string, bool, bool) {
	part := strings.TrimSpace(raw)
	if part == "" || part == "*" || part == "/" || strings.HasPrefix(part, "*") {
		return "", "", false, false
	}
	decl, _, hasDefault := strings.Cut(part, "=")
	name, ann, _ := strings.Cut(strings.TrimSpace(decl), ":")
	name = strings.TrimSpace(name)
	if name == "" || name == "ctx" || name == "self" || name == "cls" {
		return "", "", false, false
	}
	return name, pyAnnotationToJSONType(strings.TrimSpace(ann)), hasDefault, true
}

// pyAnnotationToJSONType maps common Python annotations onto JSON Schema primitive types.
func pyAnnotationToJSONType(ann string) string {
	switch strings.ToLower(strings.TrimSpace(ann)) {
	case "int":
		return "integer"
	case "float":
		return "number"
	case "bool":
		return "boolean"
	case "dict", "mapping":
		return "object"
	case "list", "tuple", "set":
		return "array"
	default:
		if strings.HasPrefix(strings.ToLower(ann), "dict[") {
			return "object"
		}
		if strings.HasPrefix(strings.ToLower(ann), "list[") {
			return "array"
		}
		return "string"
	}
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

// discoverSubagents loads subagents/<name>/agent.yaml bundles and attaches them to the root agent.
func discoverSubagents(doc *Document, rootID, absBase string) error {
	dir, ok := resolveContainedEntry(absBase, filepath.Join(absBase, "subagents"))
	if !ok {
		return nil
	}
	entries, err := os.ReadDir(dir)
	if err != nil {
		return nil
	}
	for _, entry := range entries {
		if !entry.IsDir() || !isPublicEntryName(entry.Name()) {
			continue
		}
		if err := registerSubagentDir(doc, rootID, absBase, filepath.Join(dir, entry.Name()), entry.Name()); err != nil {
			return err
		}
	}
	return nil
}

// registerSubagentDir loads one child agent.yaml, prefixes its relative paths, and merges its resources.
func registerSubagentDir(doc *Document, rootID, absBase, subDir, subName string) error {
	resolvedDir, ok := resolveContainedEntry(absBase, subDir)
	if !ok {
		return nil
	}
	subYAML, ok := resolveContainedEntry(absBase, filepath.Join(resolvedDir, "agent.yaml"))
	if !ok {
		return nil
	}
	raw, err := os.ReadFile(subYAML)
	if err != nil {
		return nil
	}
	subDoc, err := decodeSubagentYAML(raw, resolvedDir, doc, rootID)
	if err != nil {
		return fmt.Errorf("subagent %s: %w", subName, err)
	}
	mergeSubagentDoc(doc, rootID, absBase, resolvedDir, subName, subDoc)
	return nil
}

// decodeSubagentYAML parses a child agent.yaml inheriting the parent's default model when omitted.
func decodeSubagentYAML(raw []byte, subDir string, parent *Document, rootID string) (*Document, error) {
	subDoc, err := decodeDeclarativeYAML(raw, subDir)
	if err != nil {
		return nil, err
	}
	parentModelID := resolveParentModelID(parent, rootID)
	if parentModelID == "" {
		return subDoc, nil
	}
	ensureParentModel(subDoc, parent, parentModelID)
	// Synthesize a default child agent when subagent agent.yaml omits both agent: and model:.
	if len(subDoc.Agents) == 0 && len(subDoc.Graphs) == 0 && subDoc.Metadata.Name != "" {
		if err := synthesizeSubagentRoot(subDoc, subDir, parentModelID); err != nil {
			return nil, err
		}
		return subDoc, nil
	}
	fillMissingAgentModels(subDoc, parentModelID)
	return subDoc, nil
}

// resolveParentModelID returns the root agent's declared model ID when available.
func resolveParentModelID(parent *Document, rootID string) string {
	if rootID == "" {
		return ""
	}
	return parent.Agents[rootID].Model
}

// ensureParentModel copies the parent's default model spec into subDoc if missing.
func ensureParentModel(subDoc, parent *Document, parentModelID string) {
	if _, hasParent := subDoc.Models[parentModelID]; !hasParent {
		subDoc.Models[parentModelID] = parent.Models[parentModelID]
	}
}

// synthesizeSubagentRoot creates a default AgentSpec for a subagent folder and discovers its local resources.
func synthesizeSubagentRoot(subDoc *Document, subDir, parentModelID string) error {
	subDoc.Agents[subDoc.Metadata.Name] = AgentSpec{
		Name:        subDoc.Metadata.Name,
		Description: subDoc.Metadata.Description,
		Instruction: siblingInstructionsSpec(subDir),
		Model:       parentModelID,
		History:     "session",
	}
	subDoc.Entrypoint = Entrypoint{Kind: "agent", ID: subDoc.Metadata.Name}
	return discoverBundleResources(subDoc, subDir)
}

// fillMissingAgentModels assigns fallbackModelID to any subagent spec that omitted model.
func fillMissingAgentModels(subDoc *Document, fallbackModelID string) {
	for id, ag := range subDoc.Agents {
		if ag.Model == "" {
			ag.Model = fallbackModelID
			subDoc.Agents[id] = ag
		}
	}
}

// mergeSubagentDoc rewrites subagent-local relative paths and merges resources into doc.
func mergeSubagentDoc(doc *Document, rootID, absBase, subDir, subName string, subDoc *Document) {
	relPrefix, err := filepath.Rel(absBase, subDir)
	if err != nil {
		return
	}
	prefix := filepath.ToSlash(relPrefix)
	subRootID := resolveRootAgentID(subDoc)
	if subRootID == "" {
		return
	}
	for id, m := range subDoc.Models {
		if _, exists := doc.Models[id]; !exists {
			doc.Models[id] = m
		}
	}
	subAgent := subDoc.Agents[subRootID]
	subAgent.Name = subName
	prefixSubagentInstruction(&subAgent, prefix)
	subAgent.Skills = mergeSubagentSkills(doc, subDoc.Skills, subAgent.Skills, prefix)
	subAgent.Tools = mergeSubagentTools(doc, subDoc.Tools, subAgent.Tools, prefix)
	subAgent.MCP = mergeSubagentMCP(doc, subDoc.MCPServers, subAgent.MCP)
	if _, exists := doc.Agents[subName]; !exists {
		doc.Agents[subName] = subAgent
	}
	if rootID != "" {
		root := doc.Agents[rootID]
		root.Subagents = appendUnique(root.Subagents, subName)
		doc.Agents[rootID] = root
	}
}

// prefixSubagentInstruction rebases a child agent's relative instruction file path to the bundle root.
func prefixSubagentInstruction(agent *AgentSpec, prefix string) {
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
		if _, exists := doc.Skills[key]; exists {
			key = strings.ReplaceAll(prefix, "/", "_") + "_" + id
		}
		spec.Name = key
		spec.Path = filepath.ToSlash(filepath.Join(prefix, spec.Path))
		rebased := make([]string, 0, len(spec.Resources))
		for _, r := range spec.Resources {
			rebased = append(rebased, filepath.ToSlash(filepath.Join(prefix, r)))
		}
		spec.Resources = rebased
		doc.Skills[key] = spec
		out = appendUnique(out, key)
	}
	return out
}

// mergeSubagentTools rebases child WASM module paths relative to the bundle root and merges tools without clobbering.
func mergeSubagentTools(doc *Document, tools map[string]ToolSpec, refs []string, prefix string) []string {
	out := make([]string, 0, len(refs))
	for _, id := range refs {
		spec, ok := tools[id]
		if !ok {
			continue
		}
		key := id
		if _, exists := doc.Tools[key]; exists {
			key = strings.ReplaceAll(prefix, "/", "_") + "_" + id
		}
		if spec.Runtime.Kind == "wasm" && hasNonEmpty(spec.Runtime.Module) && !filepath.IsAbs(*spec.Runtime.Module) {
			joined := filepath.ToSlash(filepath.Join(prefix, *spec.Runtime.Module))
			spec.Runtime.Module = &joined
		}
		if spec.Runtime.Kind == "python_unit" && hasNonEmpty(spec.Runtime.Module) {
			modPrefix := strings.ReplaceAll(prefix, "/", ".")
			if !strings.HasPrefix(*spec.Runtime.Module, modPrefix+".") {
				joined := modPrefix + "." + *spec.Runtime.Module
				spec.Runtime.Module = &joined
			}
		}
		doc.Tools[key] = spec
		out = appendUnique(out, key)
	}
	return out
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
