// Package agentir provides zero-YAML native bundle synthesis from config.yaml and standard folders.
package agentir

import (
	"fmt"
	"os"
	"path/filepath"
	"strings"

	"gopkg.in/yaml.v3"
)

// LoadDeclarativeBundle synthesizes and validates an IR Document from config.yaml, instructions.md (or agent.go), and standard folders.
func LoadDeclarativeBundle(bundleDir, fallbackName string) (*Document, error) {
	absBase, err := canonicalBaseDir(bundleDir)
	// Fail closed if the bundle root directory cannot be resolved cleanly.
	if err != nil {
		return nil, fmt.Errorf("resolve bundle directory %s: %w", bundleDir, err)
	}
	// Stop before building an agent that silently lost its hooks.
	if err := rejectRetiredHooksFolders(absBase); err != nil {
		return nil, err
	}
	resolvedName := strings.TrimSpace(fallbackName)
	// Default empty fallback names to the canonical directory basename.
	if resolvedName == "" {
		resolvedName = filepath.Base(absBase)
	}
	return loadZeroYAMLNativeBundle(absBase, resolvedName)
}

// loadZeroYAMLNativeBundle builds a single-agent IR Document from config.yaml + instructions.md (or a code-first root) and discovered folders.
func loadZeroYAMLNativeBundle(absBase, fallbackName string) (*Document, error) {
	cfgPath := filepath.Join(absBase, "config.yaml")
	hasInst := isRegularFile(filepath.Join(absBase, "instructions.md"))
	hasCodeRoot := hasNativeCodeRoot(absBase, cfgPath)
	// Require config.yaml plus either instructions.md (zero-code) or a code-first/custom root.
	if !isRegularFile(cfgPath) || (!hasInst && !hasCodeRoot) {
		return nil, fmt.Errorf("bundle %s requires config.yaml and instructions.md (or agent.go, agent.py, agent.ts, or spec.units)", absBase)
	}
	meta, learning := readBundleConfigMetadataAndLearning(cfgPath, fallbackName)
	doc := &Document{
		APIVersion: APIVersion,
		Metadata:   meta,
		Models:     map[string]ModelSpec{"default": envBackedDefaultModel()},
		Agents: map[string]AgentSpec{
			meta.Name: {
				Name:        meta.Name,
				Description: meta.Description,
				Instruction: siblingInstructionsSpec(absBase),
				Model:       "default",
				History:     "session",
			},
		},
		Entrypoint: Entrypoint{Kind: "agent", ID: meta.Name},
		Runtime:    RuntimeSpec{Learning: learning},
	}
	return finalizeDeclarativeDocument(doc, absBase)
}

// hasNativeCodeRoot reports whether absBase defines a code-first Go/Python/TS root or custom spec.units entry.
func hasNativeCodeRoot(absBase, cfgPath string) bool {
	for _, name := range []string{"agent.go", "agent.py", "agent.ts", "agent.js", "agent.mts", "agent.mjs"} {
		if isRegularFile(filepath.Join(absBase, name)) {
			return true
		}
	}
	raw, err := os.ReadFile(cfgPath)
	if err != nil {
		return false
	}
	var cfg struct {
		Spec struct {
			Entrypoint string         `yaml:"entrypoint"`
			Units      map[string]any `yaml:"units"`
		} `yaml:"spec"`
	}
	if yaml.Unmarshal(raw, &cfg) != nil {
		return false
	}
	if mod, _, ok := strings.Cut(strings.TrimSpace(cfg.Spec.Entrypoint), ":"); ok && mod != "" {
		relMod := filepath.FromSlash(strings.ReplaceAll(strings.TrimSpace(mod), ".", "/"))
		for _, ext := range []string{".go", ".py", ".ts", ".js", ".mts", ".mjs"} {
			if isRegularFile(filepath.Join(absBase, relMod+ext)) {
				return true
			}
		}
	}
	return len(cfg.Spec.Units) > 0
}

// readBundleConfigMetadataAndLearning reads metadata and optional spec.learning.skills from config.yaml with fallbackName.
func readBundleConfigMetadataAndLearning(cfgPath, fallbackName string) (Metadata, *LearningRuntimeSpec) {
	meta := Metadata{Name: fallbackName}
	raw, err := os.ReadFile(cfgPath)
	// Fall back to caller-supplied name if config.yaml cannot be read.
	if err != nil {
		return meta, nil
	}
	var cfg struct {
		Metadata struct {
			Name        string  `yaml:"name"`
			DisplayName *string `yaml:"displayName"`
		} `yaml:"metadata"`
		Spec struct {
			Learning *struct {
				Skills any `yaml:"skills"`
			} `yaml:"learning"`
		} `yaml:"spec"`
	}
	// Ignore partial YAML syntax errors here so full config decoders report canonical messages.
	if err := yaml.Unmarshal(raw, &cfg); err != nil {
		return meta, nil
	}
	// Prefer explicit metadata.name from config.yaml when non-empty.
	if strings.TrimSpace(cfg.Metadata.Name) != "" {
		meta.Name = strings.TrimSpace(cfg.Metadata.Name)
	}
	meta.DisplayName = cfg.Metadata.DisplayName
	var learning *LearningRuntimeSpec
	// Parse optional spec.learning.skills shortcut or structured policy when present.
	if cfg.Spec.Learning != nil {
		learning = parseLearningSkillsConfig(cfg.Spec.Learning.Skills)
	}
	return meta, learning
}

// parseLearningSkillsConfig converts a config.yaml spec.learning.skills boolean or mapping into LearningRuntimeSpec.
func parseLearningSkillsConfig(raw any) *LearningRuntimeSpec {
	// Support boolean shortcut (true enables skills; false explicitly turns mode off).
	if enabled, ok := raw.(bool); ok {
		mode := ""
		if !enabled {
			mode = "off"
		}
		return &LearningRuntimeSpec{SkillsEnabled: enabled, Mode: mode}
	}
	fields, ok := raw.(map[string]any)
	// Ignore nil or non-mapping values so full config validators report schema issues.
	if !ok {
		return nil
	}
	return decodeLearningSkillsMap(fields)
}

// decodeLearningSkillsMap maps structured spec.learning.skills YAML fields into a LearningRuntimeSpec.
func decodeLearningSkillsMap(fields map[string]any) *LearningRuntimeSpec {
	spec := &LearningRuntimeSpec{}
	if v, ok := fields["mode"].(string); ok {
		spec.Mode = strings.TrimSpace(v)
	}
	if v, ok := fields["enabled"].(bool); ok {
		spec.SkillsEnabled = v
	} else if spec.Mode != "" {
		// Derive SkillsEnabled from mode when enabled is omitted.
		spec.SkillsEnabled = spec.Mode != "off"
	}
	applyLearningIntFields(spec, fields)
	applyLearningMetaFields(spec, fields)
	return spec
}

// applyLearningIntFields copies optional integer and threshold fields from a learning skills YAML map.
func applyLearningIntFields(spec *LearningRuntimeSpec, fields map[string]any) {
	if n, ok := yamlIntPtr(fields["minPatternCount"]); ok {
		spec.MinPatternCount = n
	}
	if n, ok := yamlIntPtr(fields["maxVersions"]); ok {
		spec.MaxVersions = n
	}
	if n, ok := yamlIntPtr(fields["maxStepsPerRun"]); ok {
		spec.MaxStepsPerRun = n
	}
	if n, ok := yamlIntPtr(fields["minSuccessfulRuns"]); ok && *n > 0 {
		spec.MinSuccessfulRuns = *n
	}
	if f, ok := yamlFloatPtr(fields["evalPassThreshold"]); ok {
		spec.EvalPassThreshold = f
	}
}

// applyLearningMetaFields copies optional string and boolean metadata fields from a learning skills YAML map.
func applyLearningMetaFields(spec *LearningRuntimeSpec, fields map[string]any) {
	if v, ok := fields["requireOutcome"].(bool); ok {
		spec.RequireOutcome = v
	}
	if v, ok := fields["scope"].(string); ok {
		spec.Scope = strings.TrimSpace(v)
	}
	if v, ok := fields["approval"].(string); ok {
		spec.Approval = strings.TrimSpace(v)
	}
	if v, ok := fields["evaluation"].(string); ok {
		spec.Evaluation = strings.TrimSpace(v)
	}
}

// yamlIntPtr extracts an optional integer pointer from decoded YAML scalar types.
func yamlIntPtr(raw any) (*int, bool) {
	switch v := raw.(type) {
	case int:
		n := v
		return &n, true
	case int64:
		n := int(v)
		return &n, true
	default:
		return nil, false
	}
}

// yamlFloatPtr extracts an optional float64 pointer from decoded YAML numeric scalars.
func yamlFloatPtr(raw any) (*float64, bool) {
	switch v := raw.(type) {
	case float64:
		f := v
		return &f, true
	case int:
		f := float64(v)
		return &f, true
	case int64:
		f := float64(v)
		return &f, true
	default:
		return nil, false
	}
}

// isRegularFile reports whether path exists as a non-symlink regular file.
func isRegularFile(path string) bool {
	info, err := os.Lstat(path)
	return err == nil && info.Mode().IsRegular()
}

// siblingInstructionsSpec returns a file InstructionSpec when instructions.md exists as a regular file in baseDir.
func siblingInstructionsSpec(baseDir string) *InstructionSpec {
	// Skip filesystem probing when baseDir is empty or instructions.md is absent.
	if baseDir == "" || !isRegularFile(filepath.Join(baseDir, "instructions.md")) {
		return nil
	}
	instFile := "instructions.md"
	return &InstructionSpec{File: &instFile}
}

// envBackedDefaultModel matches v0.5.1 LiteLLMModel.from_openai_environment() using OPENAI_* environment variables.
func envBackedDefaultModel() ModelSpec {
	modelEnv := "OPENAI_MODEL"
	baseEnv := "OPENAI_BASE_URL"
	keyEnv := "OPENAI_API_KEY"
	return ModelSpec{
		Provider:   "openai_compatible",
		Model:      "gpt-4o",
		ModelEnv:   &modelEnv,
		BaseURLEnv: &baseEnv,
		APIKeyEnv:  &keyEnv,
		APIStyle:   "chat_completions",
	}
}

// finalizeDeclarativeDocument discovers bundle folders, loads agent-card.yaml, computes digest, and validates deeply.
func finalizeDeclarativeDocument(doc *Document, baseDir string) (*Document, error) {
	normalizeDocumentMaps(doc)
	// Discover models, sandboxes, hooks, tasks, crons, skills, MCP, tools, subagents, and extensions.
	if err := discoverBundleResources(doc, baseDir); err != nil {
		return nil, err
	}
	// Mark Python required when Python agent or lifecycle code exists, even before describe.app runs.
	if baseDir != "" && (hasPythonBundleRoot(baseDir, filepath.Join(baseDir, "config.yaml")) || hasPythonLifecycle(baseDir)) {
		doc.Runtime.Python.Required = true
	}
	applyPythonDefaults(doc)
	return finalizeDecodedDocument(doc, baseDir)
}

// hasPythonBundleRoot reports whether baseDir declares agent.py or a Python spec.entrypoint in config.yaml.
func hasPythonBundleRoot(baseDir, cfgPath string) bool {
	if isRegularFile(filepath.Join(baseDir, "agent.py")) {
		return true
	}
	raw, err := os.ReadFile(cfgPath)
	if err != nil {
		return false
	}
	var cfg struct {
		Spec struct {
			Entrypoint string `yaml:"entrypoint"`
		} `yaml:"spec"`
	}
	if yaml.Unmarshal(raw, &cfg) != nil {
		return false
	}
	mod, _, ok := strings.Cut(strings.TrimSpace(cfg.Spec.Entrypoint), ":")
	if !ok || strings.TrimSpace(mod) == "" {
		return false
	}
	relPy := filepath.FromSlash(strings.ReplaceAll(strings.TrimSpace(mod), ".", "/")) + ".py"
	return isRegularFile(filepath.Join(baseDir, relPy))
}

// hasPythonLifecycle reports whether lifecycle/ contains a public Python file.
func hasPythonLifecycle(baseDir string) bool {
	entries, dir, ok := readContainedSubdir(baseDir, "lifecycle")
	// A missing folder declares nothing.
	if !ok {
		return false
	}
	for _, entry := range entries {
		// Match the public files that the Python lifecycle compiler loads.
		if filepath.Ext(entry.Name()) == ".py" && isPublicEntryName(entry.Name()) && isRegularFile(filepath.Join(dir, entry.Name())) {
			return true
		}
	}
	return false
}

// finalizeDecodedDocument loads optional sibling agent-card.yaml, populates digest, and runs ValidateDeep.
func finalizeDecodedDocument(doc *Document, baseDir string) (*Document, error) {
	// Attach sibling agent-card.yaml into doc.Runtime.AgentCard when present on disk.
	if err := loadSiblingAgentCard(doc, baseDir); err != nil {
		return nil, err
	}
	// Populate deterministic digest when omitted.
	if doc.Digest == "" {
		digest, err := ComputeDigest(doc)
		if err != nil {
			return nil, err
		}
		doc.Digest = digest
	}
	// Enforce full structural, cross-reference, and graph invariants before returning.
	if err := doc.ValidateDeep(); err != nil {
		return nil, err
	}
	return doc, nil
}

// loadSiblingAgentCard loads optional agent-card.yaml into doc.Runtime.AgentCard when present in baseDir.
func loadSiblingAgentCard(doc *Document, baseDir string) error {
	// Skip when baseDir is unset or runtime.agentCard was already populated.
	if strings.TrimSpace(baseDir) == "" || doc.Runtime.AgentCard != nil {
		return nil
	}
	absBase, err := canonicalBaseDir(baseDir)
	// Ignore unresolvable base directories safely.
	if err != nil {
		return nil
	}
	cardPath, ok := resolveContainedEntry(absBase, filepath.Join(absBase, "agent-card.yaml"))
	// Skip when agent-card.yaml is absent or resolves outside absBase.
	if !ok || !isRegularFile(cardPath) {
		return nil
	}
	raw, err := os.ReadFile(cardPath)
	// Surface unexpected read errors on an existing agent-card.yaml.
	if err != nil {
		return fmt.Errorf("read agent-card.yaml: %w", err)
	}
	var card map[string]any
	// Surface malformed YAML in agent-card.yaml.
	if err := yaml.Unmarshal(raw, &card); err != nil {
		return fmt.Errorf("decode agent-card.yaml: %w", err)
	}
	// Validate agent-card.yaml structure immediately so invalid cards fail at bundle load time.
	if err := validateAgentCard(card); err != nil {
		return err
	}
	doc.Runtime.AgentCard = card
	return nil
}

// normalizeDocumentMaps fills missing Name fields from map keys across IR entity maps.
func normalizeDocumentMaps(doc *Document) {
	normalizeMapNames(doc.Agents, func(v AgentSpec) string { return v.Name }, func(v *AgentSpec, n string) { v.Name = n })
	normalizeMapNames(doc.Graphs, func(v GraphSpec) string { return v.Name }, func(v *GraphSpec, n string) { v.Name = n })
	normalizeMapNames(doc.Tools, func(v ToolSpec) string { return v.Name }, func(v *ToolSpec, n string) { v.Name = n })
	normalizeMapNames(doc.Tasks, func(v TaskSpec) string { return v.Name }, func(v *TaskSpec, n string) { v.Name = n })
	normalizeMapNames(doc.Crons, func(v CronSpec) string { return v.Name }, func(v *CronSpec, n string) { v.Name = n })
	normalizeMapNames(doc.Hooks, func(v HookUnitSpec) string { return v.Name }, func(v *HookUnitSpec, n string) { v.Name = n })
	normalizeMapNames(doc.Sandboxes, func(v SandboxSpec) string { return v.Name }, func(v *SandboxSpec, n string) { v.Name = n })
	normalizeMapNames(doc.RemoteAgents, func(v RemoteAgentSpec) string { return v.Name }, func(v *RemoteAgentSpec, n string) { v.Name = n })
	normalizeMapNames(doc.Extensions, func(v ExtensionSpec) string { return v.Name }, func(v *ExtensionSpec, n string) { v.Name = n })
	normalizeMapNames(doc.Skills, func(v SkillSpec) string { return v.Name }, func(v *SkillSpec, n string) { v.Name = n })
}

// normalizeMapNames sets each map entry's Name to its map key when Name is empty.
func normalizeMapNames[V any](m map[string]V, getName func(V) string, setName func(*V, string)) {
	for id, entry := range m {
		// Propagate map key into empty Name fields so downstream validators see canonical IDs.
		if getName(entry) == "" {
			setName(&entry, id)
			m[id] = entry
		}
	}
}

// applyPythonDefaults computes runtime.python.required while preserving an explicit true value.
func applyPythonDefaults(doc *Document) {
	detected := documentUsesPython(doc)
	// Preserve an explicitly declared runtime.python.required=true even if no Python entity was detected.
	doc.Runtime.Python.Required = doc.Runtime.Python.Required || detected
	// Preserve an explicit packaging mode; otherwise choose "host" when Python is required or "none".
	if doc.Runtime.Python.Packaging == "" {
		if doc.Runtime.Python.Required {
			doc.Runtime.Python.Packaging = "host"
		} else {
			doc.Runtime.Python.Packaging = "none"
		}
	}
}
