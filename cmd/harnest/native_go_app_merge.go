// Merges Go App `--emit-ir` manifests with declarative bundle resources (instructions.md, skills/, mcp/, subagents/, extensions/).
package main

import (
	"slices"
	"sort"
	"strings"

	"harnest.dev/harnest/engine"
	"harnest.dev/harnest/internal/agentir"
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
	if err := checkAuthoredConflicts(declDoc, &manifest.IR); err != nil {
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
	manifest.Capabilities.EnableServices(doc)
	return doc, nil
}

// mergeGoResourcesIntoDeclarativeDoc overlays code-first tools, tasks, crons, sandboxes, MCP servers, models, subagents, and runtime settings onto declDoc.
func mergeGoResourcesIntoDeclarativeDoc(declDoc, appDoc *agentir.Document) *agentir.Document {
	copyAbsentMapEntries(&declDoc.RemoteAgents, appDoc.RemoteAgents)
	copyAbsentMapEntries(&declDoc.DataModels, appDoc.DataModels)
	copyAbsentMapEntries(&declDoc.Skills, appDoc.Skills)
	copyAbsentMapEntries(&declDoc.Models, appDoc.Models)
	copyAbsentMapEntries(&declDoc.Agents, appDoc.Agents)
	copyAbsentMapEntries(&declDoc.Tools, appDoc.Tools)
	copyAbsentMapEntries(&declDoc.Tasks, appDoc.Tasks)
	copyAbsentMapEntries(&declDoc.Crons, appDoc.Crons)
	copyAbsentMapEntries(&declDoc.Hooks, appDoc.Hooks)
	copyAbsentMapEntries(&declDoc.Sandboxes, appDoc.Sandboxes)
	copyAbsentMapEntries(&declDoc.MCPServers, appDoc.MCPServers)
	mergeAuthoredRuntime(&declDoc.Runtime, appDoc.Runtime)
	mergeGoExtensionsMap(declDoc, appDoc.Extensions)
	rootID := resolveNativeRootAgentID(declDoc)
	attachGoExtensionContributions(declDoc, rootID, appDoc.Extensions)
	return declDoc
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
	copyAbsentMapEntries(&appDoc.RemoteAgents, declDoc.RemoteAgents)
	copyAbsentMapEntries(&appDoc.DataModels, declDoc.DataModels)
	copyAbsentMapEntries(&appDoc.Sandboxes, declDoc.Sandboxes)
	copyAbsentMapEntries(&appDoc.Hooks, declDoc.Hooks)
	copyAbsentMapEntries(&appDoc.Tasks, declDoc.Tasks)
	copyAbsentMapEntries(&appDoc.Crons, declDoc.Crons)
	copyAbsentMapEntries(&appDoc.MCPServers, declDoc.MCPServers)
	copyAbsentMapEntries(&appDoc.Tools, declDoc.Tools)
	mergeRuntimeHooksMap(&appDoc.Runtime.Hooks, declDoc.Runtime.Hooks)
	mergeLifecycleFeatures(&appDoc.Runtime, declDoc.Runtime)
	for _, role := range []string{agentir.RoleSmall, agentir.RoleDecision} {
		// A connection declared before the root app must keep its model.
		copyModelIfPresent(appDoc, declDoc, declDoc.Runtime.ModelRoles.ID(role))
	}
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
		if existing, already := appDoc.Agents[subID]; already {
			// Merge folder-discovered subagent capabilities onto an explicit code-first subagent declaration.
			existing.Tools = appendUniqueStrings(existing.Tools, subSpec.Tools...)
			existing.Skills = appendUniqueStrings(existing.Skills, subSpec.Skills...)
			existing.MCP = appendUniqueStrings(existing.MCP, subSpec.MCP...)
			existing.Sandboxes = appendUniqueStrings(existing.Sandboxes, subSpec.Sandboxes...)
			appDoc.Agents[subID] = existing
		} else {
			appDoc.Agents[subID] = subSpec
		}
	}
}

// backgroundRoleModelSet returns the set of model IDs assigned to background roles (small/decision).
func backgroundRoleModelSet(roles *agentir.ModelRolesSpec) map[string]bool {
	out := make(map[string]bool)
	// Return empty set when no explicit model roles are configured.
	if roles == nil {
		return out
	}
	if id := strings.TrimSpace(roles.Small); id != "" {
		out[id] = true
	}
	if id := strings.TrimSpace(roles.Decision); id != "" {
		out[id] = true
	}
	return out
}

// resolveFallbackModelID selects the Go root agent's model ID or a non-role configured model in appDoc.Models.
func resolveFallbackModelID(appDoc *agentir.Document, rootID string) string {
	if rootID != "" {
		if m := appDoc.Agents[rootID].Model; m != "" {
			return m
		}
	}
	// Exclude background role-only models (such as scaffolded "small" and "decision") so folder subagents inherit "default".
	roleModels := backgroundRoleModelSet(appDoc.Runtime.ModelRoles)
	if _, hasDefault := appDoc.Models["default"]; hasDefault && !roleModels["default"] {
		return "default"
	}
	ids := make([]string, 0, len(appDoc.Models))
	for id := range appDoc.Models {
		if !roleModels[id] {
			ids = append(ids, id)
		}
	}
	sort.Strings(ids)
	if len(ids) > 0 {
		return ids[0]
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
