// Package agentlauncher selects the optional Go code linked into one executable from its final IR.
package agentlauncher

import (
	"fmt"
	"sort"
	"strings"

	"harnest.dev/harnest/internal/agentir"
	"harnest.dev/harnest/internal/goruntime/llm"
)

// Plan keys are compiler-owned identifiers, never author-supplied strings.
type Plan map[string]bool

// modelStyles returns the model protocols the agents and their background work speak.
func modelStyles(doc *agentir.Document) map[string]bool {
	styles := make(map[string]bool)
	for _, agent := range doc.Agents {
		styles[doc.Models[agent.Model].APIStyle] = true
	}
	for _, id := range doc.Runtime.ModelRoles {
		styles[doc.Models[id].APIStyle] = true
	}
	return styles
}

// ForDocument includes the transitive requirements of every server-side unit and storage slot.
func ForDocument(doc *agentir.Document) Plan {
	server, storage := doc.Runtime.Server, doc.Runtime.Storage
	kinds := doc.UnitKinds()
	stores := storageKinds(storage)
	models := modelStyles(doc)
	_, improvesSkills := doc.Runtime.Features[agentir.FeatureSkillsImprovement]
	return Plan{
		"Graphs":          len(doc.Graphs) > 0,
		"Skills":          len(doc.Skills) > 0 || improvesSkills || anyAgentUsesSkills(doc),
		"Sandboxes":       len(doc.Sandboxes) > 0,
		"RemoteAgents":    len(doc.RemoteAgents) > 0,
		"Work":            len(doc.Tasks)+len(doc.Crons) > 0,
		"MCP":             len(doc.MCPServers) > 0 || server.Playground,
		"SQLite":          stores["sqlite"],
		"Postgres":        stores["postgres"] || stores["postgresql"],
		"Redis":           stores["redis"],
		"PythonUnit":      kinds["python_unit"],
		"ProcessUnit":     kinds["process_unit"],
		"HTTPUnit":        kinds["http"],
		"WASM":            kinds["wasm"],
		"Playground":      server.Playground,
		"Live":            server.Live,
		"A2A":             server.A2A,
		"AGUI":            server.AGUI,
		"OpenAPI":         server.OpenAPI,
		"Feedback":        server.Feedback || storage.Feedback != nil || server.Playground,
		"OnlineEval":      server.OnlineEval || storage.Evals != nil || server.Playground,
		"ExportTelemetry": doc.Runtime.Telemetry.Enabled,
		"Responses":       models[llm.APIStyleResponses],
		"ChatCompletions": models[llm.APIStyleChatCompletions],
		"Anthropic":       models[llm.APIStyleAnthropicMessages],
		"Gemini":          models[llm.APIStyleGemini],
	}
}

// storageKinds includes auxiliary and named stores even when sessions use memory.
func storageKinds(s agentir.StorageRuntimeSpec) map[string]bool {
	kinds := make(map[string]bool)
	for _, spec := range []*agentir.StorageBackendSpec{s.Sessions, s.Durability, s.Assets, s.Memory, s.Feedback, s.Evals} {
		if spec != nil {
			kinds[strings.ToLower(strings.TrimSpace(spec.Kind))] = true
		}
	}
	for _, spec := range s.Custom {
		kinds[strings.ToLower(strings.TrimSpace(spec.Kind))] = true
	}
	return kinds
}

// names fixes the order of generated code and build tags for reproducible builds.
func (p Plan) names() []string {
	names := make([]string, 0, len(p))
	for k := range p {
		names = append(names, k)
	}
	sort.Strings(names)
	return names
}

// source generates only boolean declarations from the closed capability inventory.
func (p Plan) source() []byte {
	var b strings.Builder
	b.WriteString("package nativefeatures\nconst NativeOnly = true\n")
	for _, name := range p.names() {
		fmt.Fprintf(&b, "const %s = %t\n", name, p[name])
	}
	return []byte(b.String())
}

// anyAgentUsesSkills reports whether any declared agent attaches static skills or configures dynamic SkillSelection.
func anyAgentUsesSkills(doc *agentir.Document) bool {
	// Guard against nil IR documents defensively.
	if doc == nil {
		return false
	}
	for _, agent := range doc.Agents {
		// Enable the skills subsystem whenever an agent references skills or a selector.
		if len(agent.Skills) > 0 || agent.SkillSelection != nil {
			return true
		}
	}
	return false
}
