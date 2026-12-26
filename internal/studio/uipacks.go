// Loads and serves the embedded default UI pack and optional trusted/framed external UI packs.
package studio

import (
	"crypto/sha256"
	"encoding/hex"
	"fmt"
	"io/fs"
	"net/http"
	"os"
	"path"
	"path/filepath"
	"sort"
	"strings"

	"gopkg.in/yaml.v3"

	"harnest.dev/harnest/internal/governance"
)

type uiContribution struct {
	ID          string   `yaml:"id" json:"id"`
	Slot        string   `yaml:"slot" json:"slot"`
	Entry       string   `yaml:"entry" json:"entry"`
	Mode        string   `yaml:"mode" json:"mode"`
	Title       string   `yaml:"title" json:"title"`
	Permissions []string `yaml:"permissions,omitempty" json:"permissions,omitempty"`
	Replaces    string   `yaml:"replaces,omitempty" json:"replaces,omitempty"`
	Base        string   `yaml:"-" json:"base"`
	Pack        string   `yaml:"-" json:"pack"`
}

type uiTheme struct {
	ID     string            `yaml:"id" json:"id"`
	Title  string            `yaml:"title" json:"title"`
	Tokens map[string]string `yaml:"tokens" json:"tokens"`
}

type uiLayout struct {
	ID     string   `yaml:"id" json:"id"`
	Title  string   `yaml:"title" json:"title"`
	Order  []string `yaml:"order" json:"order"`
	Hidden []string `yaml:"hidden" json:"hidden"`
}

type uiManifest struct {
	APIVersion    string           `yaml:"apiVersion"`
	Assets        []string         `yaml:"assets"`
	Styles        []string         `yaml:"styles"`
	Themes        []uiTheme        `yaml:"themes"`
	Layouts       []uiLayout       `yaml:"layouts"`
	Contributions []uiContribution `yaml:"contributions"`
}

type packResource struct {
	ID          string            `yaml:"id" json:"id"`
	Kind        string            `yaml:"kind" json:"kind"`
	Title       string            `yaml:"title" json:"title"`
	Description string            `yaml:"description,omitempty" json:"description,omitempty"`
	Files       map[string]string `yaml:"files,omitempty" json:"files,omitempty"`
	Includes    []string          `yaml:"includes,omitempty" json:"includes,omitempty"`
	Pack        string            `yaml:"-" json:"pack"`
}

type packYAMLFile struct {
	APIVersion  string `yaml:"apiVersion"`
	Name        string `yaml:"name"`
	Version     string `yaml:"version"`
	Title       string `yaml:"title"`
	Description string `yaml:"description,omitempty"`
	Studio      struct {
		UI        *uiManifest    `yaml:"ui,omitempty"`
		Resources []packResource `yaml:"resources,omitempty"`
	} `yaml:"studio,omitempty"`
}

type uiPack struct {
	Name          string
	Version       string
	Title         string
	Revision      string
	Trusted       bool
	Files         fs.FS
	AllowedAssets map[string]bool
	Styles        []string
	Themes        []uiTheme
	Layouts       []uiLayout
	Contributions []uiContribution
}

type loadedPack struct {
	Name       string
	Version    string
	Title      string
	Dir        string
	Resources  []packResource
	Governance *governance.Summary
}

// loadPacksAndUI loads the embedded fused-studio default UI pack plus any configured --ui-pack folders.
func (s *Server) loadPacksAndUI() error {
	defFS, err := defaultUIPackFS()
	if err != nil {
		return err
	}
	defPack, err := parseUIPackFS("fused-studio", defFS, true)
	if err != nil {
		return fmt.Errorf("load default Studio UI pack: %w", err)
	}
	s.defaultPack = defPack
	s.uiPacks = []*uiPack{defPack}
	trusted := make(map[string]bool, len(s.cfg.TrustedUIPacks))
	for _, name := range s.cfg.TrustedUIPacks {
		trusted[strings.TrimSpace(name)] = true
	}
	seen := map[string]bool{"fused-studio": true}
	for _, dir := range s.cfg.Packs {
		if err := s.attachExternalPack(dir, trusted, seen); err != nil {
			return err
		}
	}
	return nil
}

// attachExternalPack validates one --ui-pack directory and registers its UI and resources.
func (s *Server) attachExternalPack(dir string, trusted, seen map[string]bool) error {
	abs, err := filepath.Abs(dir)
	if err != nil {
		return err
	}
	raw, err := os.ReadFile(filepath.Join(abs, "pack.yaml"))
	if err != nil {
		return fmt.Errorf("read pack.yaml in %s: %w", abs, err)
	}
	var mf packYAMLFile
	if err := yaml.Unmarshal(raw, &mf); err != nil {
		return fmt.Errorf("parse pack.yaml in %s: %w", abs, err)
	}
	if mf.APIVersion != "harnest.dev/pack/v1" || strings.TrimSpace(mf.Name) == "" {
		return fmt.Errorf("pack %s requires apiVersion harnest.dev/pack/v1 and name", abs)
	}
	// Reject duplicate pack identities across default and --ui-pack flags.
	if seen[mf.Name] {
		return fmt.Errorf("duplicate pack name %q", mf.Name)
	}
	seen[mf.Name] = true
	pack := buildLoadedPack(mf, abs)
	pack.Governance = loadPackGovernanceSummary(abs)
	s.packs = append(s.packs, pack)
	if mf.Studio.UI != nil {
		ui, err := buildUIPack(mf, os.DirFS(abs), trusted[mf.Name])
		if err != nil {
			return err
		}
		s.uiPacks = append(s.uiPacks, ui)
	}
	return nil
}

// loadPackGovernanceSummary returns a read-only governance summary when pack.yaml configures governance.
func loadPackGovernanceSummary(abs string) *governance.Summary {
	loaded, err := governance.LoadPack(abs)
	if err != nil || loaded.Manifest.Governance == nil {
		return nil
	}
	return summarizeLoadedPackGovernance(loaded)
}

// buildLoadedPack converts parsed pack YAML into Studio's catalog resource representation.
func buildLoadedPack(mf packYAMLFile, abs string) *loadedPack {
	resources := make([]packResource, 0, len(mf.Studio.Resources))
	for _, r := range mf.Studio.Resources {
		r.Pack = mf.Name
		if !strings.Contains(r.ID, "/") {
			r.ID = mf.Name + "/" + r.ID
		}
		resources = append(resources, r)
	}
	return &loadedPack{Name: mf.Name, Version: mf.Version, Title: mf.Title, Dir: abs, Resources: resources}
}

// summarizeLoadedPackGovernance builds a lightweight read-only governance badge payload for Studio.
func summarizeLoadedPackGovernance(p *governance.LoadedPack) *governance.Summary {
	g := p.Manifest.Governance
	if g == nil {
		return nil
	}
	enforcement := g.Enforcement
	if enforcement == "" {
		enforcement = "strict"
	}
	sum := &governance.Summary{
		Enforcement: enforcement,
		ToolRules:   countGovernanceToolRules(g),
		ModelRules:  countGovernanceModelRules(g),
	}
	if g.Auth != nil {
		sum.AuthMode = g.Auth.Mode
	}
	sum.HookCount, sum.HookKinds = summarizeGovernanceHooks(g.Hooks)
	return sum
}

// countGovernanceToolRules counts declarative allow, deny, and approval rules for a pack.
func countGovernanceToolRules(g *governance.GovernanceSpec) int {
	if g.Tools == nil {
		return 0
	}
	return len(g.Tools.Allow) + len(g.Tools.Deny) + len(g.Tools.RequireApproval)
}

// countGovernanceModelRules counts model/provider allowlists plus any token policy ceiling.
func countGovernanceModelRules(g *governance.GovernanceSpec) int {
	if g.Models == nil {
		return 0
	}
	n := len(g.Models.AllowedProviders) + len(g.Models.AllowedModels)
	if g.Models.TokenPolicy != nil {
		n++
	}
	return n
}

// summarizeGovernanceHooks counts pack hooks and returns sorted unique runtime kinds.
func summarizeGovernanceHooks(hooks map[string][]governance.PackHookSpec) (int, []string) {
	seen := map[string]bool{}
	count := 0
	for _, list := range hooks {
		for _, h := range list {
			count++
			if h.Kind != "" {
				seen[h.Kind] = true
			}
		}
	}
	kinds := make([]string, 0, len(seen))
	for k := range seen {
		kinds = append(kinds, k)
	}
	sort.Strings(kinds)
	return count, kinds
}

// parseUIPackFS reads pack.yaml from an fs.FS and constructs a validated uiPack.
func parseUIPackFS(expectedName string, fsys fs.FS, trusted bool) (*uiPack, error) {
	raw, err := fs.ReadFile(fsys, "pack.yaml")
	if err != nil {
		return nil, err
	}
	var mf packYAMLFile
	if err := yaml.Unmarshal(raw, &mf); err != nil {
		return nil, err
	}
	if mf.Studio.UI == nil || (expectedName != "" && mf.Name != expectedName) {
		return nil, fmt.Errorf("invalid Studio UI pack %q", expectedName)
	}
	return buildUIPack(mf, fsys, trusted)
}

// buildUIPack validates asset names, namespaces theme/layout/contribution IDs, and enforces module trust.
func buildUIPack(mf packYAMLFile, fsys fs.FS, trusted bool) (*uiPack, error) {
	ui := mf.Studio.UI
	allowed := make(map[string]bool, len(ui.Assets))
	h := sha256.New()
	for _, asset := range ui.Assets {
		clean, err := cleanRelativeAsset(asset)
		if err != nil {
			return nil, fmt.Errorf("pack %s asset %q: %w", mf.Name, asset, err)
		}
		allowed[clean] = true
		_, _ = h.Write([]byte(clean))
	}
	rev := hex.EncodeToString(h.Sum(nil))[:12]
	base := fmt.Sprintf("/ui-assets/%s/%s/", mf.Name, rev)
	themes := prefixThemes(mf.Name, ui.Themes)
	layouts := prefixLayouts(mf.Name, ui.Layouts)
	contributions, err := prefixContributions(mf.Name, base, ui.Contributions, trusted)
	if err != nil {
		return nil, err
	}
	styles := make([]string, 0, len(ui.Styles))
	for _, st := range ui.Styles {
		if clean, err := cleanRelativeAsset(st); err == nil && allowed[clean] {
			styles = append(styles, base+clean)
		}
	}
	return &uiPack{
		Name: mf.Name, Version: mf.Version, Title: mf.Title, Revision: rev, Trusted: trusted,
		Files: fsys, AllowedAssets: allowed, Styles: styles, Themes: themes, Layouts: layouts, Contributions: contributions,
	}, nil
}

// cleanRelativeAsset rejects absolute paths and traversal segments in UI pack manifests.
func cleanRelativeAsset(raw string) (string, error) {
	if raw == "" || strings.HasPrefix(raw, "/") || strings.Contains(raw, "\\") {
		return "", fmt.Errorf("must be a relative POSIX path")
	}
	cleaned := path.Clean(raw)
	if cleaned == "." || cleaned == ".." || strings.HasPrefix(cleaned, "../") {
		return "", fmt.Errorf("escapes pack root")
	}
	return cleaned, nil
}

// prefixThemes scopes theme identifiers with their owning pack name.
func prefixThemes(packName string, themes []uiTheme) []uiTheme {
	out := make([]uiTheme, 0, len(themes))
	for _, th := range themes {
		th.ID = packName + "/" + th.ID
		out = append(out, th)
	}
	return out
}

// prefixLayouts scopes layout identifiers with their owning pack name.
func prefixLayouts(packName string, layouts []uiLayout) []uiLayout {
	out := make([]uiLayout, 0, len(layouts))
	for _, lo := range layouts {
		lo.ID = packName + "/" + lo.ID
		out = append(out, lo)
	}
	return out
}

// prefixContributions enforces that untrusted external packs cannot load mode: module JavaScript.
func prefixContributions(packName, base string, items []uiContribution, trusted bool) ([]uiContribution, error) {
	out := make([]uiContribution, 0, len(items))
	for _, item := range items {
		// Block untrusted full-page module code unless the operator passed --trust-ui-pack.
		if item.Mode == "module" && !trusted {
			continue
		}
		item.ID = packName + "/" + item.ID
		item.Pack = packName
		item.Base = base
		out = append(out, item)
	}
	return out, nil
}

// handleUICatalog returns the composed Studio UI catalog, supporting ?safe=true recovery mode.
func (s *Server) handleUICatalog(w http.ResponseWriter, r *http.Request) {
	safe := strings.EqualFold(r.URL.Query().Get("safe"), "true") || r.URL.Query().Get("safe") == "1"
	packs := s.uiPacks
	// Safe mode restores only the built-in default pack while leaving backend packs untouched.
	if safe {
		packs = []*uiPack{s.defaultPack}
	}
	writeJSON(w, http.StatusOK, composeUICatalog(packs))
}

// composeUICatalog merges styles, themes, layouts, and contributions across active UI packs.
func composeUICatalog(packs []*uiPack) map[string]any {
	var styles []string
	var themes []uiTheme
	var layouts []uiLayout
	var contributions []uiContribution
	var summary []map[string]any
	for _, p := range packs {
		styles = append(styles, p.Styles...)
		themes = append(themes, p.Themes...)
		layouts = append(layouts, p.Layouts...)
		contributions = append(contributions, p.Contributions...)
		summary = append(summary, map[string]any{
			"name": p.Name, "version": p.Version, "title": p.Title, "trusted": p.Trusted,
		})
	}
	return map[string]any{
		"styles": styles, "themes": themes, "layouts": layouts, "contributions": contributions, "packs": summary,
	}
}

// handleUIAsset serves only manifest-declared assets from the matching UI pack revision.
func (s *Server) handleUIAsset(w http.ResponseWriter, r *http.Request) {
	identity := r.PathValue("identity")
	revision := r.PathValue("revision")
	rel, err := cleanRelativeAsset(r.PathValue("relative"))
	if err != nil {
		writeDetailError(w, http.StatusNotFound, "UI asset not found")
		return
	}
	pack := s.findUIPack(identity, revision)
	if pack == nil || !pack.AllowedAssets[rel] {
		writeDetailError(w, http.StatusNotFound, "UI asset not found")
		return
	}
	data, err := fs.ReadFile(pack.Files, rel)
	if err != nil {
		writeDetailError(w, http.StatusNotFound, "UI asset not found")
		return
	}
	w.Header().Set("Content-Type", contentTypeForAsset(rel))
	w.Header().Set("Cache-Control", "no-store")
	w.WriteHeader(http.StatusOK)
	_, _ = w.Write(data)
}

// findUIPack locates a loaded UI pack by exact name and revision digest.
func (s *Server) findUIPack(identity, revision string) *uiPack {
	for _, p := range s.uiPacks {
		if p.Name == identity && p.Revision == revision {
			return p
		}
	}
	return nil
}
