// Merges Go App `--emit-ir` manifests with declarative bundle resources (instructions.md, skills/, mcp/, subagents/, extensions/).
package main

import (
	"fmt"
	"slices"
	"sort"
	"strings"

	"harnest.dev/harnest/cmd/harnest-agent/goappbridge"
	"harnest.dev/harnest/engine"
	"harnest.dev/harnest/internal/agentir"
	"harnest.dev/harnest/internal/goruntime/contract"
)

// mergeEmittedGoAppManifest merges manifest.IR with discovered bundle folder assets and capability runtime flags.
func mergeEmittedGoAppManifest(
	bundle engine.Bundle,
	hasRoot bool,
	manifest *emittedGoAppManifest,
	folderUnits []scopedGoFolderUnit,
) (*agentir.Document, error) {
	declDoc, err := agentir.LoadDeclarativeBundle(bundle.Directory, bundle.Config.Metadata.Name)
	// Propagate folder discovery or manifest validation errors when config.yaml + instructions.md/agent.go exist.
	if err != nil {
		return nil, err
	}
	var doc *agentir.Document
	// Keep declarative root synthesis for hook/extension-only Go apps; use Go root IR when agent.go exists.
	if !hasRoot {
		doc = mergeGoResourcesIntoDeclarativeDoc(declDoc, &manifest.IR)
	} else {
		doc = mergeDeclarativeResourcesIntoGoDoc(bundle, &manifest.IR, declDoc)
	}
	attachScopedFolderToolsToIR(doc, folderUnits)
	applyGoAppCapabilityRuntimeFlags(doc, manifest.Capabilities)
	return doc, nil
}

// mergeGoResourcesIntoDeclarativeDoc overlays Go extension/folder tools, tasks, crons, sandboxes, MCP servers, models, and subagents onto declDoc.
func mergeGoResourcesIntoDeclarativeDoc(declDoc, appDoc *agentir.Document) *agentir.Document {
	copyAbsentMapEntries(&declDoc.Models, appDoc.Models)
	copyAbsentMapEntries(&declDoc.Agents, appDoc.Agents)
	copyAbsentMapEntries(&declDoc.Tools, appDoc.Tools)
	copyAbsentMapEntries(&declDoc.Tasks, appDoc.Tasks)
	copyAbsentMapEntries(&declDoc.Crons, appDoc.Crons)
	copyAbsentMapEntries(&declDoc.Hooks, appDoc.Hooks)
	copyAbsentMapEntries(&declDoc.Sandboxes, appDoc.Sandboxes)
	copyAbsentMapEntries(&declDoc.MCPServers, appDoc.MCPServers)
	mergeBackgroundWork(declDoc, appDoc)
	mergeRuntimeHooksMap(&declDoc.Runtime.Hooks, appDoc.Runtime.Hooks)
	mergeGoExtensionsMap(declDoc, appDoc.Extensions)
	rootID := resolveNativeRootAgentID(declDoc)
	attachGoExtensionContributions(declDoc, rootID, appDoc.Extensions)
	return declDoc
}

// mergeBackgroundWork carries model roles, their models, and features between the parts of a project written in different languages.
func mergeBackgroundWork(dst, src *agentir.Document) {
	copyAbsentMapEntries(&dst.Runtime.ModelRoles, src.Runtime.ModelRoles)
	copyAbsentMapEntries(&dst.Runtime.Features, src.Runtime.Features)
	for _, id := range src.Runtime.ModelRoles {
		if _, exists := dst.Models[id]; !exists {
			copyModelIfPresent(dst, src, id)
		}
	}
}

// rejectDuplicateFeatures stops a project in which two lifecycle files, in different languages, own the same feature or model role.
func rejectDuplicateFeatures(a, b *agentir.Document) error {
	for name := range a.Runtime.Features {
		if _, both := b.Runtime.Features[name]; both {
			return fmt.Errorf("%s is registered by two files in lifecycle/; keep one", name)
		}
	}
	for role := range a.Runtime.ModelRoles {
		if _, both := b.Runtime.ModelRoles[role]; both {
			return fmt.Errorf("the %s model is registered by two files in lifecycle/; keep one", role)
		}
	}
	return nil
}

// mergeDeclarativeResourcesIntoGoDoc merges config.yaml metadata, agent-card.yaml, instructions.md, and folder assets onto appDoc.
func mergeDeclarativeResourcesIntoGoDoc(
	bundle engine.Bundle,
	appDoc, declDoc *agentir.Document,
) *agentir.Document {
	appDoc.APIVersion = agentir.APIVersion
	applyBundleMetadataOntoGoDoc(appDoc, bundle)
	// Attach sibling agent-card.yaml discovered by LoadDeclarativeBundle when appDoc has none.
	if appDoc.Runtime.AgentCard == nil && declDoc.Runtime.AgentCard != nil {
		appDoc.Runtime.AgentCard = declDoc.Runtime.AgentCard
	}
	// Preserve Python requirement flags if Python unit files or extensions also exist in the bundle.
	if declDoc.Runtime.Python.Required {
		appDoc.Runtime.Python = declDoc.Runtime.Python
	}
	copyAbsentMapEntries(&appDoc.DataModels, declDoc.DataModels)
	copyAbsentMapEntries(&appDoc.Sandboxes, declDoc.Sandboxes)
	copyAbsentMapEntries(&appDoc.Hooks, declDoc.Hooks)
	copyAbsentMapEntries(&appDoc.Tasks, declDoc.Tasks)
	copyAbsentMapEntries(&appDoc.Crons, declDoc.Crons)
	copyAbsentMapEntries(&appDoc.MCPServers, declDoc.MCPServers)
	copyAbsentMapEntries(&appDoc.Tools, declDoc.Tools)
	mergeBackgroundWork(appDoc, declDoc)
	mergeRuntimeHooksMap(&appDoc.Runtime.Hooks, declDoc.Runtime.Hooks)
	mergeDiscoveredSkillsIntoGoDoc(appDoc, declDoc.Skills)
	mergeGoExtensionsMap(appDoc, declDoc.Extensions)

	rootID := resolveNativeRootAgentID(appDoc)
	declRootID := resolveNativeRootAgentID(declDoc)
	mergeDiscoveredSubagentsIntoGoDoc(appDoc, rootID, declDoc, declRootID)
	mergeDeclarativeRootAgentFields(appDoc, rootID, declDoc, declRootID)
	attachGoExtensionContributions(appDoc, rootID, appDoc.Extensions)
	return appDoc
}

// applyBundleMetadataOntoGoDoc aligns IR metadata.name and displayName with config.yaml while keeping authored description.
func applyBundleMetadataOntoGoDoc(doc *agentir.Document, bundle engine.Bundle) {
	// Keep config.yaml metadata.name authoritative for /agent and build reports.
	if strings.TrimSpace(bundle.Config.Metadata.Name) != "" {
		doc.Metadata.Name = strings.TrimSpace(bundle.Config.Metadata.Name)
	}
	// Populate metadata.displayName from config.yaml when set.
	if disp := strings.TrimSpace(bundle.Config.Metadata.DisplayName); disp != "" && doc.Metadata.DisplayName == nil {
		doc.Metadata.DisplayName = &disp
	}
	// Normalize empty runtime packaging to "none" when Python is unused.
	if doc.Runtime.Python.Packaging == "" && !doc.Runtime.Python.Required {
		doc.Runtime.Python.Packaging = "none"
	}
}

// mergeDiscoveredSkillsIntoGoDoc replaces placeholder skill stubs with discovered SKILL.md specs including companion resources.
func mergeDiscoveredSkillsIntoGoDoc(appDoc *agentir.Document, declSkills map[string]agentir.SkillSpec) {
	// Skip allocation when no filesystem skills were discovered.
	if len(declSkills) == 0 {
		return
	}
	if appDoc.Skills == nil {
		appDoc.Skills = make(map[string]agentir.SkillSpec, len(declSkills))
	}
	for id, spec := range declSkills {
		existing, ok := appDoc.Skills[id]
		// Prefer filesystem SKILL.md specs when absent or when appDoc only had a synthetic placeholder without resources.
		if !ok || (existing.Description == "" && len(existing.Resources) == 0) {
			appDoc.Skills[id] = spec
		}
	}
}

// mergeGoExtensionsMap merges extension manifests while retaining filesystem digests and contributes maps.
func mergeGoExtensionsMap(dst *agentir.Document, incoming map[string]agentir.ExtensionSpec) {
	// Skip when incoming extension map is empty.
	if len(incoming) == 0 {
		return
	}
	if dst.Extensions == nil {
		dst.Extensions = make(map[string]agentir.ExtensionSpec, len(incoming))
	}
	for id, spec := range incoming {
		cur, exists := dst.Extensions[id]
		if !exists {
			dst.Extensions[id] = spec
			continue
		}
		dst.Extensions[id] = combineExtensionSpecs(cur, spec)
	}
}

// combineExtensionSpecs overlays rich manifest fields (digest, capabilities, contributes) across Go and YAML extension records.
func combineExtensionSpecs(primary, secondary agentir.ExtensionSpec) agentir.ExtensionSpec {
	out := primary
	// Prefer secondary digest, language, entrypoint, and capabilities when primary lacked extension.yaml metadata.
	if out.Digest == "" && secondary.Digest != "" {
		out.Digest = secondary.Digest
	}
	if out.Language == "" {
		out.Language = secondary.Language
	}
	if out.Entrypoint == "" {
		out.Entrypoint = secondary.Entrypoint
	}
	if len(out.Capabilities) == 0 && len(secondary.Capabilities) > 0 {
		out.Capabilities = append([]string(nil), secondary.Capabilities...)
	}
	if len(secondary.Contributes) > 0 {
		if out.Contributes == nil {
			out.Contributes = make(map[string][]string, len(secondary.Contributes))
		}
		for k, vals := range secondary.Contributes {
			out.Contributes[k] = appendUniqueStrings(out.Contributes[k], vals...)
		}
	}
	return out
}

// mergeDiscoveredSubagentsIntoGoDoc copies subagents discovered under subagents/ into appDoc, inheriting the Go root model.
func mergeDiscoveredSubagentsIntoGoDoc(appDoc *agentir.Document, rootID string, declDoc *agentir.Document, declRootID string) {
	declRoot, ok := declDoc.Agents[declRootID]
	// Return early when declarative discovery found no subagents.
	if !ok || len(declRoot.Subagents) == 0 {
		return
	}
	rootModelID := resolveFallbackModelID(appDoc, rootID)
	for _, subID := range declRoot.Subagents {
		subSpec, exists := declDoc.Agents[subID]
		if !exists {
			continue
		}
		// Remap synthesized "default" model references to the Go root agent's configured model when "default" is absent.
		if _, hasModel := appDoc.Models[subSpec.Model]; !hasModel && rootModelID != "" {
			subSpec.Model = rootModelID
		} else if _, hasModel := appDoc.Models[subSpec.Model]; !hasModel {
			copyModelIfPresent(appDoc, declDoc, subSpec.Model)
		}
		if appDoc.Agents == nil {
			appDoc.Agents = make(map[string]agentir.AgentSpec)
		}
		if _, already := appDoc.Agents[subID]; !already {
			appDoc.Agents[subID] = subSpec
		}
	}
}

// resolveFallbackModelID selects the Go root agent's model ID or the sole model in appDoc.Models.
func resolveFallbackModelID(appDoc *agentir.Document, rootID string) string {
	if rootID != "" {
		if m := appDoc.Agents[rootID].Model; m != "" {
			return m
		}
	}
	for id := range appDoc.Models {
		return id
	}
	return ""
}

// copyModelIfPresent copies modelID from src.Models to dst.Models when present in src.
func copyModelIfPresent(dst, src *agentir.Document, modelID string) {
	spec, ok := src.Models[modelID]
	if !ok {
		return
	}
	if dst.Models == nil {
		dst.Models = make(map[string]agentir.ModelSpec)
	}
	dst.Models[modelID] = spec
}

// mergeDeclarativeRootAgentFields attaches instructions.md and auto-discovered skills/MCP/tools/subagents/sandboxes to appDoc's root agent.
func mergeDeclarativeRootAgentFields(appDoc *agentir.Document, rootID string, declDoc *agentir.Document, declRootID string) {
	// Graph entrypoints own explicit node wiring and do not receive single-agent root attachments.
	if rootID == "" || declRootID == "" {
		return
	}
	root, ok := appDoc.Agents[rootID]
	declRoot, declOK := declDoc.Agents[declRootID]
	if !ok || !declOK {
		return
	}
	// Inherit instructions.md automatically when RootAgent omitted inline Instruction and InstructionFile.
	if !hasConfiguredInstruction(root.Instruction) && hasConfiguredInstruction(declRoot.Instruction) {
		root.Instruction = declRoot.Instruction
	}
	root.Skills = appendUniqueStrings(root.Skills, declRoot.Skills...)
	root.MCP = appendUniqueStrings(root.MCP, declRoot.MCP...)
	root.Tools = appendUniqueStrings(root.Tools, declRoot.Tools...)
	root.Subagents = appendUniqueStrings(root.Subagents, filterSelfAgent(rootID, declRoot.Subagents)...)
	root.Sandboxes = appendUniqueStrings(root.Sandboxes, declRoot.Sandboxes...)
	appDoc.Agents[rootID] = root
}

// attachGoExtensionContributions attaches tools, MCP servers, and subagents contributed by Go extensions onto the root agent.
func attachGoExtensionContributions(doc *agentir.Document, rootID string, exts map[string]agentir.ExtensionSpec) {
	// Skip when there is no single root agent or no extensions.
	if rootID == "" || len(exts) == 0 {
		return
	}
	root, ok := doc.Agents[rootID]
	if !ok {
		return
	}
	names := make([]string, 0, len(exts))
	for name := range exts {
		names = append(names, name)
	}
	sort.Strings(names)
	for _, name := range names {
		ext := exts[name]
		root.Tools = appendUniqueStrings(root.Tools, filterExistingKeys(doc.Tools, ext.Contributes["tools"])...)
		root.MCP = appendUniqueStrings(root.MCP, filterExistingKeys(doc.MCPServers, ext.Contributes["mcp"])...)
		root.Subagents = appendUniqueStrings(root.Subagents, filterSelfAgent(rootID, filterExistingKeys(doc.Agents, ext.Contributes["subagents"]))...)
	}
	doc.Agents[rootID] = root
}

// applyGoAppCapabilityRuntimeFlags enables feedback, onlineEval, and telemetry runtime flags required by Go App hooks/exporters.
func applyGoAppCapabilityRuntimeFlags(doc *agentir.Document, caps goappbridge.Capabilities) {
	// Enable feedback routes when Go code configured feedback or registered feedback lifecycle hooks.
	if (caps.FeedbackConfig != nil && caps.FeedbackConfig.Enabled) || hasAnyFeedbackPhase(caps.Phases) {
		doc.Runtime.Server.Feedback = true
	}
	// Enable online evaluation capture when Go code registered an OnlineEval scorer hook.
	if slices.Contains(caps.Phases, contract.PhaseOnlineEval) {
		doc.Runtime.Server.OnlineEval = true
	}
	// Enable telemetry recording when Go code registered a custom SpanExporter.
	if caps.TelemetryExporter {
		doc.Runtime.Telemetry.Enabled = true
	}
}

// hasAnyFeedbackPhase reports whether phases contains any feedback_* lifecycle hook phase.
func hasAnyFeedbackPhase(phases []string) bool {
	return slices.Contains(phases, contract.PhaseFeedbackConfigure) ||
		slices.Contains(phases, contract.PhaseFeedbackBefore) ||
		slices.Contains(phases, contract.PhaseFeedbackAfter) ||
		slices.Contains(phases, contract.PhaseFeedbackOnError)
}

// mergeRuntimeHooksMap appends missing phase hook bindings from src onto dst without duplicating unit refs.
func mergeRuntimeHooksMap(dst *map[string]agentir.HookList, src map[string]agentir.HookList) {
	if len(src) == 0 {
		return
	}
	if *dst == nil {
		*dst = make(map[string]agentir.HookList, len(src))
	}
	for phase, refs := range src {
		existing := (*dst)[phase]
		for _, ref := range refs {
			if !containsHookUnitRef(existing, ref.Unit) {
				existing = append(existing, ref)
			}
		}
		(*dst)[phase] = existing
	}
}

// containsHookUnitRef reports whether list already references unitName.
func containsHookUnitRef(list agentir.HookList, unitName string) bool {
	for _, item := range list {
		if item.Unit == unitName {
			return true
		}
	}
	return false
}

// hasConfiguredInstruction reports whether spec defines non-empty inline text or a file path.
func hasConfiguredInstruction(spec *agentir.InstructionSpec) bool {
	if spec == nil {
		return false
	}
	hasInline := spec.Inline != nil && strings.TrimSpace(*spec.Inline) != ""
	hasFile := spec.File != nil && strings.TrimSpace(*spec.File) != ""
	return hasInline || hasFile
}

// copyAbsentMapEntries copies entries from src into *dst without overwriting existing keys in *dst.
func copyAbsentMapEntries[V any](dst *map[string]V, src map[string]V) {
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

// filterExistingKeys retains only items that exist as keys in m.
func filterExistingKeys[V any](m map[string]V, items []string) []string {
	var out []string
	for _, item := range items {
		if _, ok := m[item]; ok {
			out = append(out, item)
		}
	}
	return out
}

// filterSelfAgent excludes rootID so an agent never attaches itself as its own subagent.
func filterSelfAgent(rootID string, ids []string) []string {
	var out []string
	for _, id := range ids {
		if id != rootID {
			out = append(out, id)
		}
	}
	return out
}

// appendUniqueStrings appends non-empty values to dst without duplicating existing entries.
func appendUniqueStrings(dst []string, values ...string) []string {
	for _, val := range values {
		trimmed := strings.TrimSpace(val)
		if trimmed == "" || slices.Contains(dst, trimmed) {
			continue
		}
		dst = append(dst, trimmed)
	}
	return dst
}
