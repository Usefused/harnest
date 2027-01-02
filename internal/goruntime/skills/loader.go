// Package skills implements progressive-disclosure loading and path-safe resource access for SKILL.md bundles.
package skills

import (
	"context"
	"fmt"
	"os"
	"path/filepath"
	"sort"
	"strings"
	"sync"

	"gopkg.in/yaml.v3"

	"harnest.dev/harnest/internal/agentir"
	"harnest.dev/harnest/internal/goruntime/contract"
)

// Summary exposes only a skill's name, description, and declared resource names for initial prompt indexing.
type Summary struct {
	Name        string   `json:"name"`
	Description string   `json:"description"`
	Resources   []string `json:"resources,omitempty"`
}

// LoadedSkill contains the full parsed markdown body and declared resource contents loaded on demand.
type LoadedSkill struct {
	Summary
	Frontmatter map[string]any    `json:"frontmatter,omitempty"`
	Body        string            `json:"body"`
	Resources   map[string]string `json:"resources,omitempty"`
}

// registeredSkill binds an IR SkillSpec to its validated skill directory and SKILL.md path.
type registeredSkill struct {
	spec     agentir.SkillSpec
	skillDir string
	mdPath   string
	declared map[string]struct{}
}

// Loader manages progressive-disclosure skills resolved from filesystem bundles and pluggable SkillSources.
type Loader struct {
	baseDir     string
	skills      map[string]registeredSkill
	mu          sync.RWMutex
	sources     map[string]contract.SkillSource
	sourceOrder []string
}

// NewLoader indexes declared IR skills without reading full markdown bodies until requested.
func NewLoader(baseDir string, specs map[string]agentir.SkillSpec) (*Loader, error) {
	absBase, err := filepath.Abs(baseDir)
	// Surface invalid base directory paths immediately.
	if err != nil {
		return nil, fmt.Errorf("resolve skills base dir: %w", err)
	}
	loader := &Loader{
		baseDir: absBase,
		skills:  make(map[string]registeredSkill, len(specs)),
		sources: make(map[string]contract.SkillSource),
	}
	for id, spec := range specs {
		entry, err := registerSkill(absBase, id, spec)
		// Fail fast if any declared skill has an invalid or escaping path.
		if err != nil {
			return nil, err
		}
		loader.skills[entry.spec.Name] = entry
		// Also register by IR map key when it differs from spec.Name.
		if id != "" && id != entry.spec.Name {
			loader.skills[id] = entry
		}
	}
	return loader, nil
}

// registerSkill resolves a SkillSpec path safely and normalizes its declared resource set.
func registerSkill(absBase, id string, spec agentir.SkillSpec) (registeredSkill, error) {
	name := spec.Name
	// Fall back to map key when SkillSpec.Name is omitted.
	if name == "" {
		name = id
	}
	spec.Name = name
	skillDir, mdPath, err := resolveSkillLocation(absBase, spec.Path)
	// Reject skill locations that escape baseDir or are empty.
	if err != nil {
		return registeredSkill{}, fmt.Errorf("skill %q: %w", name, err)
	}
	declared := make(map[string]struct{}, len(spec.Resources))
	for _, res := range spec.Resources {
		// Validate each declared resource relative path upfront so index listings stay trustworthy.
		if _, err := safeJoinUnder(skillDir, res); err != nil {
			return registeredSkill{}, fmt.Errorf("skill %q resource %q: %w", name, res, err)
		}
		declared[res] = struct{}{}
	}
	return registeredSkill{
		spec:     spec,
		skillDir: skillDir,
		mdPath:   mdPath,
		declared: declared,
	}, nil
}

// resolveSkillLocation maps a relative or contained absolute skill path to its root directory and SKILL.md file.
func resolveSkillLocation(absBase, rawPath string) (string, string, error) {
	// Reject blank skill paths before joining paths.
	if strings.TrimSpace(rawPath) == "" {
		return "", "", fmt.Errorf("path must be non-empty")
	}
	target := filepath.Clean(rawPath)
	// Resolve relative skill paths under the bundle base directory.
	if !filepath.IsAbs(target) {
		var err error
		target, err = safeJoinUnder(absBase, target)
		if err != nil {
			return "", "", err
		}
	} else {
		// Enforce lexical and symlink containment for absolute skill paths as well.
		if err := ensureContained(absBase, target); err != nil {
			return "", "", err
		}
		if err := checkSymlinkContainment(absBase, target); err != nil {
			return "", "", err
		}
	}
	skillDir, mdPath := deriveSkillPaths(target)
	// Verify the resolved SKILL.md path also remains contained within absBase.
	if err := checkSymlinkContainment(absBase, mdPath); err != nil {
		return "", "", err
	}
	return skillDir, mdPath, nil
}

// deriveSkillPaths selects the skill root directory and SKILL.md file path from a validated target path.
func deriveSkillPaths(target string) (string, string) {
	info, err := os.Stat(target)
	// When target exists and is a directory, load SKILL.md inside it.
	if err == nil && info.IsDir() {
		return target, filepath.Join(target, "SKILL.md")
	}
	// When path ends with .md, treat its parent directory as the skill root.
	if strings.EqualFold(filepath.Ext(target), ".md") {
		return filepath.Dir(target), target
	}
	return target, filepath.Join(target, "SKILL.md")
}

// Summaries returns sorted concise metadata summaries for the requested skill names (or all when nil).
func (l *Loader) Summaries(ctx context.Context, names []string) []Summary {
	// Return empty slice safely when loader is nil.
	if l == nil {
		return nil
	}
	keys := l.selectKeys(names)
	out := make([]Summary, 0, len(keys))
	seen := make(map[string]struct{}, len(keys))
	for _, key := range keys {
		entry, ok := l.skills[key]
		// Skip unknown static skill IDs while deduplicating aliases.
		if !ok {
			continue
		}
		if _, dup := seen[entry.spec.Name]; dup {
			continue
		}
		seen[entry.spec.Name] = struct{}{}
		out = append(out, Summary{
			Name:        entry.spec.Name,
			Description: l.summaryDescription(entry),
			Resources:   append([]string(nil), entry.spec.Resources...),
		})
	}
	return l.appendSourceSummaries(ctx, names, out, seen)
}

// selectKeys returns deterministic sorted skill keys from explicit names or all registered skills.
func (l *Loader) selectKeys(names []string) []string {
	// When no explicit subset is passed, expose all registered skills sorted by key.
	if len(names) == 0 {
		keys := make([]string, 0, len(l.skills))
		for k := range l.skills {
			keys = append(keys, k)
		}
		sort.Strings(keys)
		return keys
	}
	return names
}

// summaryDescription prefers IR description and falls back to SKILL.md frontmatter description.
func (l *Loader) summaryDescription(entry registeredSkill) string {
	// Avoid disk reads when IR already carries the summary description.
	if strings.TrimSpace(entry.spec.Description) != "" {
		return entry.spec.Description
	}
	// Re-check symlink containment before reading SKILL.md in case files changed after registration.
	if err := checkSymlinkContainment(l.baseDir, entry.mdPath); err != nil {
		return ""
	}
	raw, err := os.ReadFile(entry.mdPath)
	// Return empty description gracefully if SKILL.md is unreadable at summary time.
	if err != nil {
		return ""
	}
	fm, _ := parseFrontmatter(string(raw))
	desc, _ := fm["description"].(string)
	return desc
}

// IndexPrompt formats a concise prompt section listing available skills for progressive disclosure.
func (l *Loader) IndexPrompt(ctx context.Context, names []string) string {
	summaries := l.Summaries(ctx, names)
	// Omit skill section entirely when no skills are attached.
	if len(summaries) == 0 {
		return ""
	}
	var b strings.Builder
	b.WriteString("Available skills (call load_skill with a skill name to read full instructions):\n")
	for _, s := range summaries {
		fmt.Fprintf(&b, "- %s: %s", s.Name, s.Description)
		if len(s.Resources) > 0 {
			fmt.Fprintf(&b, " (resources: %s)", strings.Join(s.Resources, ", "))
		}
		b.WriteByte('\n')
	}
	return strings.TrimRight(b.String(), "\n")
}

// Load reads and parses the full SKILL.md body and declared resources from filesystem skills or registered SkillSources.
func (l *Loader) Load(ctx context.Context, name string) (LoadedSkill, error) {
	// Guard against nil loader calls.
	if l == nil {
		return LoadedSkill{}, fmt.Errorf("skills loader is nil")
	}
	entry, ok := l.skills[name]
	// Fall back to registered dynamic SkillSources when name is not a static filesystem skill.
	if !ok {
		return l.loadFromSources(ctx, name, "")
	}
	// Re-validate SKILL.md containment right before reading to guard against post-init symlink swaps.
	if err := checkSymlinkContainment(l.baseDir, entry.mdPath); err != nil {
		return LoadedSkill{}, fmt.Errorf("read skill %q: %w", name, err)
	}
	raw, err := os.ReadFile(entry.mdPath)
	// Surface missing or unreadable SKILL.md files.
	if err != nil {
		return LoadedSkill{}, fmt.Errorf("read skill %q: %w", name, err)
	}
	fm, body := parseFrontmatter(string(raw))
	resMap, err := loadDeclaredResources(entry)
	// Surface any path-safety or resource-read failure.
	if err != nil {
		return LoadedSkill{}, err
	}
	desc := entry.spec.Description
	// Populate description from frontmatter if IR left it blank.
	if desc == "" {
		desc, _ = fm["description"].(string)
	}
	return LoadedSkill{
		Summary: Summary{
			Name:        entry.spec.Name,
			Description: desc,
			Resources:   append([]string(nil), entry.spec.Resources...),
		},
		Frontmatter: fm,
		Body:        body,
		Resources:   resMap,
	}, nil
}

// ReadResource reads a single resource file inside a skill directory or registered SkillSource.
func (l *Loader) ReadResource(skillName, relPath string) (string, error) {
	// Guard against nil loader calls.
	if l == nil {
		return "", fmt.Errorf("skills loader is nil")
	}
	entry, ok := l.skills[skillName]
	// Fall back to registered dynamic SkillSources when skillName is not a static filesystem skill.
	if !ok {
		res, err := l.loadResourceFromSources(context.Background(), skillName, relPath, "")
		if err != nil {
			return "", err
		}
		return res.Content, nil
	}
	// Reject undeclared resources when the skill declares an explicit resource allowlist.
	if len(entry.declared) > 0 {
		if _, allowed := entry.declared[relPath]; !allowed {
			return "", fmt.Errorf("resource %q is not declared in skill %q", relPath, skillName)
		}
	}
	fullPath, err := safeJoinUnder(entry.skillDir, relPath)
	// Enforce strict containment inside the skill directory.
	if err != nil {
		return "", err
	}
	raw, err := os.ReadFile(fullPath)
	// Surface read failures clearly.
	if err != nil {
		return "", fmt.Errorf("read skill resource %q: %w", relPath, err)
	}
	return string(raw), nil
}

// loadDeclaredResources reads every declared resource file safely inside the skill directory.
func loadDeclaredResources(entry registeredSkill) (map[string]string, error) {
	// Skip allocation when a skill has no declared auxiliary resources.
	if len(entry.spec.Resources) == 0 {
		return nil, nil
	}
	out := make(map[string]string, len(entry.spec.Resources))
	for _, rel := range entry.spec.Resources {
		target, err := safeJoinUnder(entry.skillDir, rel)
		// Reject any escaping path before touching the filesystem.
		if err != nil {
			return nil, err
		}
		raw, err := os.ReadFile(target)
		// Surface missing declared resources immediately.
		if err != nil {
			return nil, fmt.Errorf("read skill %q resource %q: %w", entry.spec.Name, rel, err)
		}
		out[rel] = string(raw)
	}
	return out, nil
}

// safeJoinUnder joins rel onto root and verifies the cleaned and symlink-resolved target stays within root.
func safeJoinUnder(root, rel string) (string, error) {
	// Reject blank or absolute relative paths immediately.
	if strings.TrimSpace(rel) == "" || filepath.IsAbs(rel) {
		return "", fmt.Errorf("invalid relative path %q", rel)
	}
	joined := filepath.Clean(filepath.Join(root, rel))
	if err := ensureContained(root, joined); err != nil {
		return "", err
	}
	if err := checkSymlinkContainment(root, joined); err != nil {
		return "", err
	}
	return joined, nil
}

// ensureContained verifies that target resides at or below root lexically.
func ensureContained(root, target string) error {
	rel, err := filepath.Rel(root, target)
	// Reject targets that fail relative comparison or traverse upward via "..".
	if err != nil || rel == ".." || strings.HasPrefix(rel, ".."+string(filepath.Separator)) {
		return fmt.Errorf("path %q escapes root %q", target, root)
	}
	return nil
}

// checkSymlinkContainment verifies an existing target's real path does not symlink outside root.
func checkSymlinkContainment(root, target string) error {
	realRoot, err := filepath.EvalSymlinks(root)
	// Skip symlink check when root directory does not exist yet on disk.
	if err != nil {
		return nil
	}
	realTarget, err := filepath.EvalSymlinks(target)
	// Skip target symlink check when target file does not exist yet.
	if err != nil {
		return nil
	}
	return ensureContained(realRoot, realTarget)
}

// parseFrontmatter splits optional YAML frontmatter delimited by --- from markdown body text.
func parseFrontmatter(content string) (map[string]any, string) {
	normalized := strings.ReplaceAll(content, "\r\n", "\n")
	// Return entire content as body when no leading YAML frontmatter fence is present.
	if !strings.HasPrefix(normalized, "---\n") {
		return nil, strings.TrimSpace(normalized)
	}
	rest := strings.TrimPrefix(normalized, "---\n")
	endIdx := strings.Index(rest, "\n---\n")
	fenceLen := 5
	// Handle frontmatter closed at EOF without trailing newline after closing fence.
	if endIdx < 0 && strings.HasSuffix(rest, "\n---") {
		endIdx = len(rest) - 4
		fenceLen = 4
	}
	// Treat unclosed frontmatter fence as plain markdown body.
	if endIdx < 0 {
		return nil, strings.TrimSpace(normalized)
	}
	var fm map[string]any
	_ = yaml.Unmarshal([]byte(rest[:endIdx]), &fm)
	body := strings.TrimSpace(rest[endIdx+fenceLen:])
	return fm, body
}
