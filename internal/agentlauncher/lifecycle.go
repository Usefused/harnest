// Selects the lifecycle features that a project's code turns on, with everything they need.
package agentlauncher

import (
	"harnest.dev/harnest/internal/agentir"
	"harnest.dev/harnest/internal/goruntime/llm"
)

// ForDocument returns every capability that the document can use.
func ForDocument(doc *agentir.Document) Plan {
	p := planUnits(doc)
	declared := func(feature string) bool {
		_, ok := doc.Feature(feature)
		return ok
	}
	p["Lifecycle"] = len(doc.Runtime.Features) > 0
	p["Memory"] = declared(agentir.FeatureMemory)
	p["Compaction"] = declared(agentir.FeatureCompaction)
	p["EvalsImprovement"] = declared(agentir.FeatureEvalsImprovement)
	p["SkillsImprovement"] = declared(agentir.FeatureSkillsImprovement)
	p["DecisionModel"] = doc.Runtime.ModelRoles.ID(agentir.RoleDecision) != ""
	p.require("Work", p["Lifecycle"])
	p.require("Skills", p["SkillsImprovement"])
	p.require("OnlineEval", p["EvalsImprovement"])
	for _, role := range []string{agentir.RoleSmall, agentir.RoleDecision} {
		p.requireProtocol(doc.Models[doc.Runtime.ModelRoles.ID(role)].APIStyle)
	}
	return p
}

// require adds a capability when a lifecycle feature needs it, and never removes one.
func (p Plan) require(name string, needed bool) {
	p[name] = p[name] || needed
}

// requireProtocol adds a background model's protocol, which may differ from the agents' own.
func (p Plan) requireProtocol(style string) {
	p.require("Responses", style == llm.APIStyleResponses)
	p.require("ChatCompletions", style == llm.APIStyleChatCompletions)
	p.require("Anthropic", style == llm.APIStyleAnthropicMessages)
	p.require("Gemini", style == llm.APIStyleGemini)
}
