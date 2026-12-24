// Package skills provides pluggable contract.SkillSource registration and unified skill/resource resolution.
package skills

import (
	"context"
	"fmt"
	"strings"

	"harnest.dev/harnest/internal/goruntime/contract"
)

const maxSkillSourcePages = 20

// RegisterSource attaches a named dynamic contract.SkillSource provider onto the Loader.
func (l *Loader) RegisterSource(name string, src contract.SkillSource) {
	trimmed := strings.TrimSpace(name)
	// Ignore nil receivers, blank provider names, or nil sources defensively.
	if l == nil || trimmed == "" || src == nil {
		return
	}
	l.mu.Lock()
	defer l.mu.Unlock()
	// Track registration order on first insertion for deterministic summary merging and lookup.
	if _, exists := l.sources[trimmed]; !exists {
		l.sourceOrder = append(l.sourceOrder, trimmed)
	}
	l.sources[trimmed] = src
}

// HasSources reports whether at least one pluggable SkillSource is registered on the Loader.
func (l *Loader) HasSources() bool {
	// Guard against nil loader pointers when skills are not configured.
	if l == nil {
		return false
	}
	l.mu.RLock()
	defer l.mu.RUnlock()
	return len(l.sources) > 0
}

// orderedSources returns a thread-safe snapshot of registered SkillSources in deterministic registration order.
func (l *Loader) orderedSources() []contract.SkillSource {
	// Return empty slice safely when loader is nil.
	if l == nil {
		return nil
	}
	l.mu.RLock()
	defer l.mu.RUnlock()
	out := make([]contract.SkillSource, 0, len(l.sourceOrder))
	for _, name := range l.sourceOrder {
		// Retain non-nil sources in registration order.
		if src := l.sources[name]; src != nil {
			out = append(out, src)
		}
	}
	return out
}

// AgentSummaries returns the static IR skills declared by agentSkills merged with all dynamic SkillSource descriptors.
func (l *Loader) AgentSummaries(ctx context.Context, agentSkills []string) []Summary {
	// Guard against nil loaders.
	if l == nil {
		return nil
	}
	var out []Summary
	seen := make(map[string]struct{})
	// Include static filesystem skills only when explicitly attached to this agent in IR.
	if len(agentSkills) > 0 {
		for _, s := range l.Summaries(ctx, agentSkills) {
			seen[s.Name] = struct{}{}
			out = append(out, s)
		}
	}
	return l.appendSourceSummaries(ctx, nil, out, seen)
}

// AgentIndexPrompt formats the progressive-disclosure prompt section for an agent's static and dynamic skills.
func (l *Loader) AgentIndexPrompt(ctx context.Context, agentSkills []string) string {
	return formatSummariesPrompt(l.AgentSummaries(ctx, agentSkills))
}

// FormatPrompt formats an explicit slice of skill Summaries into the canonical progressive-disclosure prompt block.
func FormatPrompt(summaries []Summary) string {
	return formatSummariesPrompt(summaries)
}

// formatSummariesPrompt renders a slice of skill Summaries without re-querying underlying skill sources.
func formatSummariesPrompt(summaries []Summary) string {
	// Omit the skill prompt block completely when no summaries are active.
	if len(summaries) == 0 {
		return ""
	}
	var b strings.Builder
	b.WriteString("Available skills (call load_skill with a skill name to read full instructions):\n")
	for _, s := range summaries {
		fmt.Fprintf(&b, "- %s: %s", s.Name, s.Description)
		// Advertise declared supporting resource paths so models know when to call load_skill_resource.
		if len(s.Resources) > 0 {
			fmt.Fprintf(&b, " (resources: %s)", strings.Join(s.Resources, ", "))
		}
		b.WriteByte('\n')
	}
	return strings.TrimRight(b.String(), "\n")
}

// appendSourceSummaries merges descriptors from registered SkillSources filtered by optional names.
func (l *Loader) appendSourceSummaries(ctx context.Context, names []string, out []Summary, seen map[string]struct{}) []Summary {
	sources := l.orderedSources()
	// Fast-path return when no pluggable SkillSources are attached.
	if len(sources) == 0 {
		return out
	}
	allow := buildSkillFilterSet(names)
	for _, src := range sources {
		for _, desc := range listAllSourceDescriptors(ctx, src) {
			key := canonicalDescriptorKey(desc)
			// Skip blank descriptors, duplicates, or entries outside an explicit name filter.
			if key == "" || !matchesSkillFilter(desc, allow) {
				continue
			}
			if _, dup := seen[key]; dup {
				continue
			}
			seen[key] = struct{}{}
			out = append(out, Summary{
				Name:        key,
				Description: desc.Description,
				Resources:   append([]string(nil), desc.Resources...),
			})
		}
	}
	return out
}

// buildSkillFilterSet constructs a lookup set of requested skill names, treating "*" or empty slice as unfiltered.
func buildSkillFilterSet(names []string) map[string]struct{} {
	// Empty filter lists select all dynamic descriptors.
	if len(names) == 0 {
		return nil
	}
	set := make(map[string]struct{}, len(names))
	for _, n := range names {
		// A wildcard entry disables name filtering so all dynamic skills are exposed.
		if n == "*" {
			return nil
		}
		set[n] = struct{}{}
	}
	return set
}

// matchesSkillFilter reports whether desc matches an optional requested skill ID/name set.
func matchesSkillFilter(desc contract.SkillDescriptor, allow map[string]struct{}) bool {
	// Permit all descriptors when no explicit allowlist is active.
	if len(allow) == 0 {
		return true
	}
	_, matchID := allow[desc.ID]
	_, matchName := allow[desc.Name]
	return matchID || matchName
}

// canonicalDescriptorKey prefers SkillDescriptor.ID and falls back to SkillDescriptor.Name.
func canonicalDescriptorKey(desc contract.SkillDescriptor) string {
	// Prefer stable skill IDs so LoadSkill and LoadSkillResource receive the primary identifier.
	if strings.TrimSpace(desc.ID) != "" {
		return strings.TrimSpace(desc.ID)
	}
	return strings.TrimSpace(desc.Name)
}

// listAllSourceDescriptors pages through src.ListSkills up to maxSkillSourcePages.
func listAllSourceDescriptors(ctx context.Context, src contract.SkillSource) []contract.SkillDescriptor {
	var all []contract.SkillDescriptor
	cursor := ""
	for pageIdx := 0; pageIdx < maxSkillSourcePages; pageIdx++ {
		page, err := src.ListSkills(ctx, "", cursor, 100)
		// Stop paging gracefully on source error rather than failing prompt assembly.
		if err != nil {
			break
		}
		all = append(all, page.Items...)
		// Stop once the source indicates there are no further pages or repeats the same cursor.
		if page.NextCursor == "" || page.NextCursor == cursor {
			break
		}
		cursor = page.NextCursor
	}
	return all
}

// LoadSkill loads a skill document by ID/name and optional version across filesystem skills and registered SkillSources.
func (l *Loader) LoadSkill(ctx context.Context, id, version string) (contract.SkillDocument, error) {
	// Reject nil loaders cleanly.
	if l == nil {
		return contract.SkillDocument{}, fmt.Errorf("skills loader is nil")
	}
	// Prefer static filesystem skills when id matches a registered bundle skill.
	if _, ok := l.skills[id]; ok {
		loaded, err := l.Load(ctx, id)
		if err != nil {
			return contract.SkillDocument{}, err
		}
		return contract.SkillDocument{
			Descriptor: contract.SkillDescriptor{
				ID:          loaded.Name,
				Name:        loaded.Name,
				Description: loaded.Description,
				Resources:   loaded.ResourcesList(),
			},
			Content: loaded.Body,
		}, nil
	}
	return l.loadDocumentFromSources(ctx, id, version)
}

// ResourcesList returns a defensive copy of the Summary.Resources slice on LoadedSkill.
func (s LoadedSkill) ResourcesList() []string {
	return append([]string(nil), s.Summary.Resources...)
}

// LoadSkillResource reads a named supporting resource across filesystem skills and registered SkillSources.
func (l *Loader) LoadSkillResource(ctx context.Context, id, path, version string) (contract.SkillResource, error) {
	// Reject nil loaders cleanly.
	if l == nil {
		return contract.SkillResource{}, fmt.Errorf("skills loader is nil")
	}
	// Prefer static filesystem skills when id matches a registered bundle skill.
	if _, ok := l.skills[id]; ok {
		content, err := l.ReadResource(id, path)
		if err != nil {
			return contract.SkillResource{}, err
		}
		return contract.SkillResource{SkillID: id, Version: version, Path: path, Content: content}, nil
	}
	return l.loadResourceFromSources(ctx, id, path, version)
}

// loadFromSources resolves a skill from registered SkillSources and adapts it into LoadedSkill.
func (l *Loader) loadFromSources(ctx context.Context, id, version string) (LoadedSkill, error) {
	doc, err := l.loadDocumentFromSources(ctx, id, version)
	// Propagate not-found or provider errors directly.
	if err != nil {
		return LoadedSkill{}, err
	}
	fm, body := parseFrontmatter(doc.Content)
	key := canonicalDescriptorKey(doc.Descriptor)
	// Default key to the requested identifier if the provider omitted descriptor IDs.
	if key == "" {
		key = id
	}
	desc := doc.Descriptor.Description
	// Fall back to parsed frontmatter description when descriptor left it empty.
	if desc == "" {
		desc, _ = fm["description"].(string)
	}
	return LoadedSkill{
		Summary: Summary{
			Name:        key,
			Description: desc,
			Resources:   append([]string(nil), doc.Descriptor.Resources...),
		},
		Frontmatter: fm,
		Body:        body,
	}, nil
}

// loadDocumentFromSources queries registered SkillSources in order for id (or matching descriptor Name).
func (l *Loader) loadDocumentFromSources(ctx context.Context, id, version string) (contract.SkillDocument, error) {
	for _, src := range l.orderedSources() {
		resolvedID := resolveSourceSkillID(ctx, src, id)
		doc, err := src.LoadSkill(ctx, resolvedID, version)
		// Return the first matching skill document returned without error.
		if err == nil {
			return doc, nil
		}
	}
	return contract.SkillDocument{}, fmt.Errorf("unknown skill %q", id)
}

// loadResourceFromSources queries registered SkillSources in order for (id, path, version).
func (l *Loader) loadResourceFromSources(ctx context.Context, id, path, version string) (contract.SkillResource, error) {
	for _, src := range l.orderedSources() {
		resolvedID := resolveSourceSkillID(ctx, src, id)
		res, err := src.LoadSkillResource(ctx, resolvedID, path, version)
		// Return the first matching resource returned without error.
		if err == nil {
			return res, nil
		}
	}
	return contract.SkillResource{}, fmt.Errorf("unknown skill %q or resource %q", id, path)
}

// resolveSourceSkillID maps a human-readable skill Name to its canonical SkillDescriptor.ID when needed.
func resolveSourceSkillID(ctx context.Context, src contract.SkillSource, target string) string {
	for _, desc := range listAllSourceDescriptors(ctx, src) {
		// Exact ID match takes highest precedence.
		if desc.ID == target {
			return desc.ID
		}
		// Allow lookup by descriptor Name when callers pass the display name.
		if desc.Name == target && desc.ID != "" {
			return desc.ID
		}
	}
	return target
}
