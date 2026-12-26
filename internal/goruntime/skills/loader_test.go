// Package skills implements progressive-disclosure loading and path-safe resource access for SKILL.md bundles.
package skills

import (
	"context"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"harnest.dev/harnest/internal/agentir"
	"harnest.dev/harnest/internal/goruntime/contract"
)

// TestProgressiveDisclosureAndTraversal verifies frontmatter parsing, summaries, on-demand loading, and path traversal rejection.
func TestProgressiveDisclosureAndTraversal(t *testing.T) {
	tmp := t.TempDir()
	skillDir := filepath.Join(tmp, "skills", "triage")
	if err := os.MkdirAll(filepath.Join(skillDir, "refs"), 0o755); err != nil {
		t.Fatalf("mkdir: %v", err)
	}
	md := "---\nname: triage\ndescription: Frontmatter desc\n---\n\n# Triage Guide\n\nFollow steps.\n"
	if err := os.WriteFile(filepath.Join(skillDir, "SKILL.md"), []byte(md), 0o644); err != nil {
		t.Fatalf("write SKILL.md: %v", err)
	}
	if err := os.WriteFile(filepath.Join(skillDir, "refs", "runbook.txt"), []byte("step 1: check logs"), 0o644); err != nil {
		t.Fatalf("write resource: %v", err)
	}

	loader, err := NewLoader(tmp, map[string]agentir.SkillSpec{
		"triage": {
			Name:        "triage",
			Description: "Incident triage workflow",
			Path:        "skills/triage",
			Resources:   []string{"refs/runbook.txt"},
		},
	})
	if err != nil {
		t.Fatalf("NewLoader failed: %v", err)
	}

	assertSummariesAndPrompt(t, loader)
	assertLoadedSkillAndResource(t, loader)
	assertTraversalRejected(t, tmp, skillDir, loader)
}

// assertSummariesAndPrompt checks concise summary index generation without full body leakage.
func assertSummariesAndPrompt(t *testing.T, loader *Loader) {
	t.Helper()
	sums := loader.Summaries(context.Background(), []string{"triage"})
	if len(sums) != 1 || sums[0].Description != "Incident triage workflow" {
		t.Fatalf("unexpected summaries: %+v", sums)
	}
	prompt := loader.IndexPrompt(context.Background(), []string{"triage"})
	if !strings.Contains(prompt, "triage: Incident triage workflow") || strings.Contains(prompt, "# Triage Guide") {
		t.Fatalf("unexpected index prompt: %q", prompt)
	}
}

// assertLoadedSkillAndResource verifies full SKILL.md body, frontmatter, and resource loading.
func assertLoadedSkillAndResource(t *testing.T, loader *Loader) {
	t.Helper()
	loaded, err := loader.Load(context.Background(), "triage")
	if err != nil {
		t.Fatalf("Load failed: %v", err)
	}
	if loaded.Frontmatter["name"] != "triage" || !strings.Contains(loaded.Body, "# Triage Guide") {
		t.Fatalf("unexpected loaded skill: %+v", loaded)
	}
	if loaded.Resources["refs/runbook.txt"] != "step 1: check logs" {
		t.Fatalf("unexpected loaded resource: %+v", loaded.Resources)
	}
	resText, err := loader.ReadResource("triage", "refs/runbook.txt")
	if err != nil || resText != "step 1: check logs" {
		t.Fatalf("ReadResource failed: %q err=%v", resText, err)
	}
}

// assertTraversalRejected ensures escaping paths and symlinks are blocked.
func assertTraversalRejected(t *testing.T, tmp, skillDir string, loader *Loader) {
	t.Helper()
	if _, err := NewLoader(tmp, map[string]agentir.SkillSpec{
		"bad": {Name: "bad", Path: "../outside"},
	}); err == nil {
		t.Fatalf("expected skill path traversal error")
	}
	if _, err := NewLoader(tmp, map[string]agentir.SkillSpec{
		"badres": {Name: "badres", Path: "skills/triage", Resources: []string{"../../etc/passwd"}},
	}); err == nil {
		t.Fatalf("expected resource path traversal error")
	}
	if _, err := loader.ReadResource("triage", "../secret.txt"); err == nil {
		t.Fatalf("expected ReadResource traversal rejection")
	}
	outside := filepath.Join(tmp, "secret.txt")
	_ = os.WriteFile(outside, []byte("top-secret"), 0o644)
	linkPath := filepath.Join(skillDir, "refs", "leak.txt")
	if err := os.Symlink(outside, linkPath); err == nil {
		if _, err := safeJoinUnder(skillDir, "refs/leak.txt"); err == nil {
			t.Fatalf("expected symlink escape rejection")
		}
	}
	// Verify absolute escaping skill paths and SKILL.md symlink swaps are rejected.
	outsideSkill := filepath.Join(t.TempDir(), "evil-skill")
	_ = os.MkdirAll(outsideSkill, 0o755)
	_ = os.WriteFile(filepath.Join(outsideSkill, "SKILL.md"), []byte("evil"), 0o644)
	if _, err := NewLoader(tmp, map[string]agentir.SkillSpec{
		"abs_evil": {Name: "abs_evil", Path: outsideSkill},
	}); err == nil {
		t.Fatalf("expected absolute escaping skill path rejection")
	}
	mdLinkDir := filepath.Join(tmp, "skills", "symlinked")
	_ = os.MkdirAll(mdLinkDir, 0o755)
	if err := os.Symlink(filepath.Join(outsideSkill, "SKILL.md"), filepath.Join(mdLinkDir, "SKILL.md")); err == nil {
		if _, err := NewLoader(tmp, map[string]agentir.SkillSpec{
			"sym_evil": {Name: "sym_evil", Path: "skills/symlinked"},
		}); err == nil {
			t.Fatalf("expected SKILL.md symlink escape rejection")
		}
	}
}

// memorySkillSource implements contract.SkillSource with pagination for progressive-disclosure tests.
type memorySkillSource struct {
	pages map[string]contract.SkillPage
	docs  map[string]contract.SkillDocument
	res   map[string]contract.SkillResource
}

// ListSkills returns the configured SkillPage for cursor.
func (m *memorySkillSource) ListSkills(_ context.Context, _, cursor string, _ int) (contract.SkillPage, error) {
	page, ok := m.pages[cursor]
	// Return an empty page when an unknown cursor is requested.
	if !ok {
		return contract.SkillPage{}, nil
	}
	return page, nil
}

// LoadSkill resolves a skill document by ID.
func (m *memorySkillSource) LoadSkill(_ context.Context, id, _ string) (contract.SkillDocument, error) {
	doc, ok := m.docs[id]
	// Report an explicit error so Loader continues searching subsequent sources.
	if !ok {
		return contract.SkillDocument{}, fmt.Errorf("missing skill %q", id)
	}
	return doc, nil
}

// LoadSkillResource resolves a skill resource by "id:path".
func (m *memorySkillSource) LoadSkillResource(_ context.Context, id, path, version string) (contract.SkillResource, error) {
	item, ok := m.res[id+":"+path]
	// Report an explicit error when the requested resource does not exist.
	if !ok {
		return contract.SkillResource{}, fmt.Errorf("missing resource %s:%s", id, path)
	}
	item.Version = version
	return item, nil
}

// TestPluggableSkillSourceMergeAndLoad verifies RegisterSource merges paginated descriptors and routes LoadSkill/LoadSkillResource.
func TestPluggableSkillSourceMergeAndLoad(t *testing.T) {
	loader, err := NewLoader(t.TempDir(), nil)
	// Confirm empty filesystem specs initialize cleanly for purely dynamic SkillSource setups.
	if err != nil {
		t.Fatalf("NewLoader empty: %v", err)
	}
	src := &memorySkillSource{
		pages: map[string]contract.SkillPage{
			"":   {Items: []contract.SkillDescriptor{{ID: "dyn_billing", Name: "Billing", Description: "Billing workflow", Resources: []string{"policy.md"}}}, NextCursor: "p2"},
			"p2": {Items: []contract.SkillDescriptor{{ID: "dyn_security", Name: "Security", Description: "Security checks"}}},
		},
		docs: map[string]contract.SkillDocument{
			"dyn_billing": {
				Descriptor: contract.SkillDescriptor{ID: "dyn_billing", Name: "Billing", Description: "Billing workflow", Resources: []string{"policy.md"}},
				Content:    "---\nname: dyn_billing\n---\n\nAlways verify invoice IDs.",
			},
		},
		res: map[string]contract.SkillResource{
			"dyn_billing:policy.md": {SkillID: "dyn_billing", Path: "policy.md", Content: "Refund window: 30 days"},
		},
	}
	loader.RegisterSource("dynamic", src)
	assertDynamicSkillLoaderBehavior(t, loader)
}

// assertDynamicSkillLoaderBehavior checks AgentSummaries, IndexPrompt, Load, and LoadSkillResource.
func assertDynamicSkillLoaderBehavior(t *testing.T, loader *Loader) {
	t.Helper()
	if !loader.HasSources() {
		t.Fatalf("expected HasSources true")
	}
	sums := loader.AgentSummaries(context.Background(), nil)
	if len(sums) != 2 || sums[0].Name != "dyn_billing" || sums[1].Name != "dyn_security" {
		t.Fatalf("unexpected merged dynamic summaries: %+v", sums)
	}
	prompt := loader.AgentIndexPrompt(context.Background(), nil)
	if !strings.Contains(prompt, "dyn_billing: Billing workflow (resources: policy.md)") {
		t.Fatalf("unexpected dynamic index prompt: %q", prompt)
	}
	assertDynamicSkillReads(t, loader)
}

// assertDynamicSkillReads verifies on-demand Load and LoadSkillResource resolution from a registered SkillSource.
func assertDynamicSkillReads(t *testing.T, loader *Loader) {
	t.Helper()
	loaded, err := loader.Load(context.Background(), "dyn_billing")
	if err != nil || !strings.Contains(loaded.Body, "Always verify invoice IDs.") {
		t.Fatalf("unexpected Load from SkillSource: %+v err=%v", loaded, err)
	}
	res, err := loader.LoadSkillResource(context.Background(), "Billing", "policy.md", "v2")
	if err != nil || res.Content != "Refund window: 30 days" || res.Version != "v2" {
		t.Fatalf("unexpected LoadSkillResource by display name: %+v err=%v", res, err)
	}
}
