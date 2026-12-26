// Reads the packs that Studio starts with: their resources, builder settings, governance summary and UI.
package studio

import (
	"fmt"
	"os"
	"path/filepath"
	"sort"
	"strings"

	"gopkg.in/yaml.v3"

	"harnest.dev/harnest/internal/governance"
)

type packResource struct {
	ID          string            `yaml:"id" json:"id"`
	Kind        string            `yaml:"kind" json:"kind"`
	Title       string            `yaml:"title" json:"title"`
	Description string            `yaml:"description,omitempty" json:"description,omitempty"`
	Files       map[string]string `yaml:"files,omitempty" json:"files,omitempty"`
	Includes    []string          `yaml:"includes,omitempty" json:"includes,omitempty"`
	Config      yaml.Node         `yaml:"config,omitempty" json:"-"`
	Pack        string            `yaml:"-" json:"pack"`
}

type packYAMLFile struct {
	APIVersion  string `yaml:"apiVersion"`
	Name        string `yaml:"name"`
	Version     string `yaml:"version"`
	Title       string `yaml:"title"`
	Description string `yaml:"description,omitempty"`
	Studio      struct {
		UI        *uiManifest     `yaml:"ui,omitempty"`
		Resources []packResource  `yaml:"resources,omitempty"`
		Builder   builderDefaults `yaml:"builder,omitempty"`
	} `yaml:"studio,omitempty"`
}

type loadedPack struct {
	Name       string
	Version    string
	Title      string
	Dir        string
	Resources  []packResource
	Builder    builderDefaults
	Governance *governance.Summary
}

// loadPacksAndUI loads the embedded fused-studio default UI pack plus any configured --pack folders.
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
	return s.checkPackResources()
}

// attachExternalPack validates one --pack directory and registers its UI and resources.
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
	// Reject duplicate pack identities across default and --pack flags.
	if seen[mf.Name] {
		return fmt.Errorf("duplicate pack name %q", mf.Name)
	}
	seen[mf.Name] = true
	pack, err := buildLoadedPack(mf, abs)
	if err != nil {
		return err
	}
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
func buildLoadedPack(mf packYAMLFile, abs string) (*loadedPack, error) {
	resources := make([]packResource, 0, len(mf.Studio.Resources))
	for _, r := range mf.Studio.Resources {
		r.Pack = mf.Name
		if !strings.Contains(r.ID, "/") {
			r.ID = mf.Name + "/" + r.ID
		}
		resources = append(resources, r)
	}
	builder := mf.Studio.Builder
	// A pack names its certificates relative to its own folder.
	if builder.CABundle != "" {
		bundle, err := safeJoin(abs, builder.CABundle)
		if err != nil {
			return nil, fmt.Errorf("pack %s studio.builder.ca_bundle: %w", mf.Name, err)
		}
		builder.CABundle = bundle
	}
	return &loadedPack{Name: mf.Name, Version: mf.Version, Title: mf.Title, Dir: abs, Resources: resources, Builder: builder}, nil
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
