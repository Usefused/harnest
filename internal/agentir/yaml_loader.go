// Package agentir provides declarative agent.yaml loading and lowering into validated Document IR.
package agentir

import (
	"bytes"
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"strings"

	"gopkg.in/yaml.v3"
)

// declarativeModelInput accepts either a full ModelSpec mapping or a provider/model string shorthand.
type declarativeModelInput struct {
	Ref  string
	Spec *ModelSpec
}

// UnmarshalYAML decodes a model entry from either a string reference or a ModelSpec object.
func (m *declarativeModelInput) UnmarshalYAML(value *yaml.Node) error {
	// Support shorthand string syntax such as "openai/gpt-4o-mini" or a named model ID.
	if value.Kind == yaml.ScalarNode {
		var raw string
		if err := value.Decode(&raw); err != nil {
			return err
		}
		m.Ref = strings.TrimSpace(raw)
		return nil
	}
	var spec ModelSpec
	if err := decodeStrictNode(value, &spec); err != nil {
		return err
	}
	m.Spec = &spec
	return nil
}

// declarativeInstructionInput accepts either an inline string or an InstructionSpec mapping.
type declarativeInstructionInput struct {
	Spec *InstructionSpec
}

// UnmarshalYAML decodes an instruction from either plain scalar text or an {inline, file} object.
func (i *declarativeInstructionInput) UnmarshalYAML(value *yaml.Node) error {
	// Allow plain string instructions in simplified agent.yaml for zero-boilerplate authoring.
	if value.Kind == yaml.ScalarNode {
		var text string
		if err := value.Decode(&text); err != nil {
			return err
		}
		i.Spec = &InstructionSpec{Inline: &text}
		return nil
	}
	var spec InstructionSpec
	if err := decodeStrictNode(value, &spec); err != nil {
		return err
	}
	i.Spec = &spec
	return nil
}

// declarativeAgentInput mirrors AgentSpec while permitting scalar instruction and model shorthand.
type declarativeAgentInput struct {
	Name         string                       `yaml:"name"`
	Description  *string                      `yaml:"description,omitempty"`
	Instruction  *declarativeInstructionInput `yaml:"instruction,omitempty"`
	Model        *declarativeModelInput       `yaml:"model,omitempty"`
	History      string                       `yaml:"history,omitempty"`
	InputSchema  map[string]any               `yaml:"inputSchema,omitempty"`
	OutputSchema map[string]any               `yaml:"outputSchema,omitempty"`
	OutputKey    *string                      `yaml:"outputKey,omitempty"`
	Tools        []string                     `yaml:"tools,omitempty"`
	MCP          []string                     `yaml:"mcp,omitempty"`
	Skills       []string                     `yaml:"skills,omitempty"`
	Subagents    []string                     `yaml:"subagents,omitempty"`
	Hooks        map[string]string            `yaml:"hooks,omitempty"`
	Loop         *LoopSpec                    `yaml:"loop,omitempty"`
}

// declarativeAgentYAML captures the simplified zero-Python agent.yaml authoring schema.
type declarativeAgentYAML struct {
	Name          string                           `yaml:"name"`
	DisplayName   *string                          `yaml:"displayName,omitempty"`
	Description   *string                          `yaml:"description,omitempty"`
	Entrypoint    *Entrypoint                      `yaml:"entrypoint,omitempty"`
	Model         *declarativeModelInput           `yaml:"model,omitempty"`
	Models        map[string]ModelSpec             `yaml:"models,omitempty"`
	Agent         *declarativeAgentInput           `yaml:"agent,omitempty"`
	Agents        map[string]declarativeAgentInput `yaml:"agents,omitempty"`
	Graph         *GraphSpec                       `yaml:"graph,omitempty"`
	Graphs        map[string]GraphSpec             `yaml:"graphs,omitempty"`
	Tools         map[string]ToolSpec              `yaml:"tools,omitempty"`
	MCPServers    map[string]MCPServerSpec         `yaml:"mcpServers,omitempty"`
	Skills        map[string]SkillSpec             `yaml:"skills,omitempty"`
	ExternalLoops map[string]ExternalLoopSpec      `yaml:"externalLoops,omitempty"`
	Runtime       *RuntimeSpec                     `yaml:"runtime,omitempty"`
}

// LoadAgentYAML reads an agent.yaml file from disk, lowers it to IR, and validates it deeply.
func LoadAgentYAML(path string) (*Document, error) {
	return LoadAgentYAMLWithBaseDir(path, filepath.Dir(path))
}

// LoadAgentYAMLWithBaseDir reads an agent.yaml file and resolves sibling assets relative to baseDir.
func LoadAgentYAMLWithBaseDir(path, baseDir string) (*Document, error) {
	raw, err := os.ReadFile(path)
	// Surface file read failures with the target path.
	if err != nil {
		return nil, fmt.Errorf("read agent YAML %s: %w", path, err)
	}
	return DecodeAgentYAMLWithBaseDir(raw, baseDir)
}

// DecodeAgentYAML parses canonical IR YAML or simplified declarative agent.yaml bytes into a validated Document.
func DecodeAgentYAML(raw []byte) (*Document, error) {
	return DecodeAgentYAMLWithBaseDir(raw, "")
}

// DecodeAgentYAMLWithBaseDir parses agent.yaml bytes using baseDir to detect optional sibling instructions.md.
func DecodeAgentYAMLWithBaseDir(raw []byte, baseDir string) (*Document, error) {
	apiVersion, err := peekYAMLAPIVersion(raw)
	if err != nil {
		return nil, err
	}
	var doc *Document
	// Dispatch between canonical IR YAML and simplified declarative agent.yaml syntax.
	switch apiVersion {
	case APIVersion:
		doc, err = decodeCanonicalYAML(raw)
	case "":
		doc, err = decodeDeclarativeYAML(raw, baseDir)
	default:
		return nil, fmt.Errorf("unsupported agent.yaml apiVersion %q: expected %q", apiVersion, APIVersion)
	}
	if err != nil {
		return nil, err
	}
	// Populate deterministic digest when authoring YAML omitted it.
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

// peekYAMLAPIVersion reads the top-level apiVersion while rejecting multi-document YAML streams.
func peekYAMLAPIVersion(raw []byte) (string, error) {
	var top map[string]any
	decoder := yaml.NewDecoder(bytes.NewReader(raw))
	if err := decoder.Decode(&top); err != nil {
		return "", fmt.Errorf("decode agent YAML: %w", err)
	}
	var trailing any
	// Reject multi-document YAML streams to keep one file bound to one agent.
	if err := decoder.Decode(&trailing); !errors.Is(err, io.EOF) {
		if err == nil {
			return "", fmt.Errorf("decode agent YAML: multiple YAML documents are not allowed")
		}
		return "", fmt.Errorf("decode agent YAML: trailing data: %w", err)
	}
	if top == nil {
		return "", fmt.Errorf("decode agent YAML: document is empty")
	}
	ver, _ := top["apiVersion"].(string)
	return strings.TrimSpace(ver), nil
}

// decodeCanonicalYAML strictly decodes a full harnest.dev/ir/v1 YAML document.
func decodeCanonicalYAML(raw []byte) (*Document, error) {
	var doc Document
	decoder := yaml.NewDecoder(bytes.NewReader(raw))
	decoder.KnownFields(true)
	if err := decoder.Decode(&doc); err != nil {
		return nil, fmt.Errorf("decode canonical agent YAML: %w", err)
	}
	normalizeDocumentMaps(&doc)
	// Fill runtime.python defaults only when packaging was omitted in canonical YAML.
	if doc.Runtime.Python.Packaging == "" {
		applyPythonDefaults(&doc)
	}
	return &doc, nil
}

// decodeDeclarativeYAML strictly decodes simplified agent.yaml fields and lowers them to Document.
func decodeDeclarativeYAML(raw []byte, baseDir string) (*Document, error) {
	var decl declarativeAgentYAML
	decoder := yaml.NewDecoder(bytes.NewReader(raw))
	decoder.KnownFields(true)
	if err := decoder.Decode(&decl); err != nil {
		return nil, fmt.Errorf("decode declarative agent.yaml: %w", err)
	}
	doc := &Document{
		APIVersion: APIVersion,
		Metadata: Metadata{
			Name:        decl.Name,
			DisplayName: decl.DisplayName,
			Description: decl.Description,
		},
		Models:        cloneModels(decl.Models),
		Agents:        make(map[string]AgentSpec),
		Graphs:        cloneGraphs(decl.Graphs),
		Tools:         cloneTools(decl.Tools),
		MCPServers:    cloneSkillsOrTools(decl.MCPServers),
		Skills:        cloneSkillsOrTools(decl.Skills),
		ExternalLoops: cloneSkillsOrTools(decl.ExternalLoops),
	}
	defaultModelID := resolveDeclarativeModel(doc, decl.Model)
	lowerDeclarativeAgents(doc, &decl, defaultModelID, baseDir)
	lowerDeclarativeGraph(doc, &decl)
	normalizeDocumentMaps(doc)
	doc.Entrypoint = resolveDeclarativeEntrypoint(doc, &decl)
	if err := discoverBundleResources(doc, baseDir); err != nil {
		return nil, err
	}
	if decl.Runtime != nil {
		doc.Runtime = *decl.Runtime
	}
	applyPythonDefaults(doc)
	return doc, nil
}

// resolveDeclarativeModel registers the top-level shorthand model without clobbering models.default.
func resolveDeclarativeModel(doc *Document, input *declarativeModelInput) string {
	if input == nil {
		// Reuse a sole declared model when top-level model shorthand is omitted.
		if len(doc.Models) == 1 {
			for id := range doc.Models {
				return id
			}
		}
		return ""
	}
	if input.Spec != nil {
		return registerModelWithoutClobber(doc.Models, "default", *input.Spec)
	}
	// Reference an existing declared model ID when the scalar matches a key in models.
	if _, exists := doc.Models[input.Ref]; exists {
		return input.Ref
	}
	if input.Ref == "" {
		return ""
	}
	return registerModelWithoutClobber(doc.Models, "default", modelSpecFromShorthand(input.Ref))
}

// registerModelWithoutClobber inserts spec under preferred or a numbered variant to preserve existing keys.
func registerModelWithoutClobber(models map[string]ModelSpec, preferred string, spec ModelSpec) string {
	key := preferred
	// Keep appending an index until an unused key is found so explicit models.default stays intact.
	for n := 2; ; n++ {
		if _, exists := models[key]; !exists {
			models[key] = spec
			return key
		}
		key = fmt.Sprintf("%s_%d", preferred, n)
	}
}

// modelSpecFromShorthand expands a "provider/model" or bare model scalar into a canonical ModelSpec.
func modelSpecFromShorthand(qualified string) ModelSpec {
	provider, modelName, found := strings.Cut(qualified, "/")
	// Infer provider from well-known model prefixes when no slash separator is supplied.
	if !found {
		lower := strings.ToLower(qualified)
		switch {
		case strings.HasPrefix(lower, "claude"):
			provider = "anthropic"
		case strings.HasPrefix(lower, "gemini"):
			provider = "gemini"
		default:
			provider = "openai"
		}
		modelName = qualified
	}
	style, apiKeyEnv := providerDefaults(provider)
	return ModelSpec{
		Provider:  provider,
		Model:     modelName,
		APIStyle:  style,
		APIKeyEnv: &apiKeyEnv,
	}
}

// providerDefaults returns the default wire protocol and API key env var for a provider name.
func providerDefaults(provider string) (string, string) {
	// Match the native Go LLM client wire styles per provider family.
	switch strings.ToLower(provider) {
	case "anthropic":
		return "anthropic_messages", "ANTHROPIC_API_KEY"
	case "gemini", "google":
		return "gemini", "GEMINI_API_KEY"
	case "openai":
		return "responses", "OPENAI_API_KEY"
	default:
		return "chat_completions", "OPENAI_API_KEY"
	}
}

// lowerDeclarativeAgents converts plural and singular agent declarations into doc.Agents.
func lowerDeclarativeAgents(doc *Document, decl *declarativeAgentYAML, defaultModelID, baseDir string) {
	for id, rawAgent := range decl.Agents {
		doc.Agents[id] = convertAgentInput(doc, id, rawAgent, defaultModelID)
	}
	// Insert explicit singular agent block when present.
	if decl.Agent != nil {
		agentID := singleOrNamedKey(decl.Agent.Name, decl.Name)
		doc.Agents[agentID] = convertAgentInput(doc, agentID, *decl.Agent, defaultModelID)
		return
	}
	// Synthesize a default agent when model+name were given without an explicit agent, graph, or external loop.
	if shouldSynthesizeDefaultAgent(doc, decl, defaultModelID) {
		doc.Agents[decl.Name] = AgentSpec{
			Name:        decl.Name,
			Description: decl.Description,
			Instruction: siblingInstructionsSpec(baseDir),
			Model:       defaultModelID,
			History:     "session",
		}
	}
}

// siblingInstructionsSpec returns a file InstructionSpec when instructions.md exists in baseDir.
func siblingInstructionsSpec(baseDir string) *InstructionSpec {
	// Skip filesystem probing when YAML was decoded without a base directory.
	if baseDir == "" {
		return nil
	}
	info, err := os.Stat(filepath.Join(baseDir, "instructions.md"))
	if err != nil || !info.Mode().IsRegular() {
		return nil
	}
	instFile := "instructions.md"
	return &InstructionSpec{File: &instFile}
}

// shouldSynthesizeDefaultAgent reports whether top-level name and model shorthand define an implicit agent.
func shouldSynthesizeDefaultAgent(doc *Document, decl *declarativeAgentYAML, defaultModelID string) bool {
	// Skip synthesis when explicit graphs, agents, or external loops already define the entrypoint.
	if decl.Graph != nil || len(doc.Graphs) > 0 || len(doc.Agents) > 0 || len(doc.ExternalLoops) > 0 {
		return false
	}
	return defaultModelID != "" && decl.Name != ""
}

// convertAgentInput maps declarativeAgentInput fields into canonical AgentSpec.
func convertAgentInput(doc *Document, id string, in declarativeAgentInput, defaultModelID string) AgentSpec {
	name := in.Name
	if name == "" {
		name = id
	}
	modelID := resolveAgentModel(doc, id, in.Model, defaultModelID)
	var inst *InstructionSpec
	if in.Instruction != nil {
		inst = in.Instruction.Spec
	}
	return AgentSpec{
		Name:         name,
		Description:  in.Description,
		Instruction:  inst,
		Model:        modelID,
		History:      in.History,
		InputSchema:  in.InputSchema,
		OutputSchema: in.OutputSchema,
		OutputKey:    in.OutputKey,
		Tools:        in.Tools,
		MCP:          in.MCP,
		Skills:       in.Skills,
		Subagents:    in.Subagents,
		Hooks:        in.Hooks,
		Loop:         in.Loop,
	}
}

// resolveAgentModel resolves an agent's named model ref, inline ModelSpec, or provider/model shorthand.
func resolveAgentModel(doc *Document, agentID string, input *declarativeModelInput, defaultModelID string) string {
	// Fall back to the top-level default model when the agent omits model.
	if input == nil || (input.Spec == nil && input.Ref == "") {
		return defaultModelID
	}
	if input.Spec != nil {
		return registerModelWithoutClobber(doc.Models, agentID+"_model", *input.Spec)
	}
	// Preserve direct references to models declared in the top-level models map.
	if _, exists := doc.Models[input.Ref]; exists {
		return input.Ref
	}
	// Lower inline provider/model or known bare model names into doc.Models; keep unknown refs for validation errors.
	if isInlineModelShorthand(input.Ref) {
		return registerModelWithoutClobber(doc.Models, agentID+"_model", modelSpecFromShorthand(input.Ref))
	}
	return input.Ref
}

// isInlineModelShorthand reports whether a scalar model string represents an inline model rather than a map key.
func isInlineModelShorthand(ref string) bool {
	if strings.Contains(ref, "/") {
		return true
	}
	lower := strings.ToLower(ref)
	return strings.HasPrefix(lower, "claude") || strings.HasPrefix(lower, "gemini")
}

// lowerDeclarativeGraph inserts a singular top-level graph declaration into doc.Graphs.
func lowerDeclarativeGraph(doc *Document, decl *declarativeAgentYAML) {
	if decl.Graph == nil {
		return
	}
	graphID := decl.Graph.Name
	// Fall back to top-level name when graph.name is omitted.
	if graphID == "" {
		graphID = decl.Name
	}
	if graphID == "" {
		graphID = "default"
	}
	g := *decl.Graph
	g.Name = graphID
	doc.Graphs[graphID] = g
}

// resolveDeclarativeEntrypoint picks the explicit or inferred runnable entrypoint.
func resolveDeclarativeEntrypoint(doc *Document, decl *declarativeAgentYAML) Entrypoint {
	if decl.Entrypoint != nil {
		return *decl.Entrypoint
	}
	// Prefer explicit singular graph or agent blocks when both exist or one is primary.
	if decl.Graph != nil {
		return Entrypoint{Kind: "graph", ID: singleOrNamedKey(decl.Graph.Name, decl.Name)}
	}
	if decl.Agent != nil {
		return Entrypoint{Kind: "agent", ID: singleOrNamedKey(decl.Agent.Name, decl.Name)}
	}
	if len(doc.Graphs) == 1 {
		return Entrypoint{Kind: "graph", ID: onlyMapKey(doc.Graphs)}
	}
	if len(doc.Agents) == 1 {
		return Entrypoint{Kind: "agent", ID: onlyMapKey(doc.Agents)}
	}
	if len(doc.ExternalLoops) == 1 {
		return Entrypoint{Kind: "external_loop", ID: onlyMapKey(doc.ExternalLoops)}
	}
	return Entrypoint{}
}

// normalizeDocumentMaps fills missing Name fields from map keys across IR entity maps.
func normalizeDocumentMaps(doc *Document) {
	normalizeMapNames(doc.Agents, func(v AgentSpec) string { return v.Name }, func(v *AgentSpec, n string) { v.Name = n })
	normalizeMapNames(doc.Graphs, func(v GraphSpec) string { return v.Name }, func(v *GraphSpec, n string) { v.Name = n })
	normalizeMapNames(doc.Tools, func(v ToolSpec) string { return v.Name }, func(v *ToolSpec, n string) { v.Name = n })
	normalizeMapNames(doc.Skills, func(v SkillSpec) string { return v.Name }, func(v *SkillSpec, n string) { v.Name = n })
	normalizeMapNames(doc.ExternalLoops, func(v ExternalLoopSpec) string { return v.Name }, func(v *ExternalLoopSpec, n string) { v.Name = n })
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

// decodeStrictNode re-decodes a yaml.Node with KnownFields(true) into target.
func decodeStrictNode(node *yaml.Node, target any) error {
	raw, err := yaml.Marshal(node)
	if err != nil {
		return err
	}
	decoder := yaml.NewDecoder(bytes.NewReader(raw))
	decoder.KnownFields(true)
	return decoder.Decode(target)
}

// singleOrNamedKey returns primary when non-empty, otherwise fallback or "default".
func singleOrNamedKey(primary, fallback string) string {
	if primary != "" {
		return primary
	}
	if fallback != "" {
		return fallback
	}
	return "default"
}

// onlyMapKey returns the sole key of a single-entry map.
func onlyMapKey[V any](m map[string]V) string {
	for k := range m {
		return k
	}
	return ""
}

// cloneModels returns a non-nil shallow copy of models.
func cloneModels(m map[string]ModelSpec) map[string]ModelSpec {
	out := make(map[string]ModelSpec, len(m))
	for k, v := range m {
		out[k] = v
	}
	return out
}

// cloneGraphs returns a non-nil shallow copy of graphs.
func cloneGraphs(m map[string]GraphSpec) map[string]GraphSpec {
	out := make(map[string]GraphSpec, len(m))
	for k, v := range m {
		out[k] = v
	}
	return out
}

// cloneTools returns a non-nil shallow copy of tools.
func cloneTools(m map[string]ToolSpec) map[string]ToolSpec {
	out := make(map[string]ToolSpec, len(m))
	for k, v := range m {
		out[k] = v
	}
	return out
}

// cloneSkillsOrTools returns a shallow copy (or nil if empty) for optional IR maps.
func cloneSkillsOrTools[V any](m map[string]V) map[string]V {
	if len(m) == 0 {
		return nil
	}
	out := make(map[string]V, len(m))
	for k, v := range m {
		out[k] = v
	}
	return out
}
