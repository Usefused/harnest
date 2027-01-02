// Serves the built-in Studio screens and those of a company setup.
package studio

import (
	"crypto/sha256"
	"encoding/hex"
	"fmt"
	"io/fs"
	"net/http"
	"path"
	"path/filepath"
	"slices"
	"strings"
)

// framePolicy lets a page use the styles and scripts written in it, but not the network, cookies or Studio itself.
// The sandbox also applies when someone opens the page outside its frame.
const framePolicy = "default-src 'none'; script-src 'unsafe-inline'; style-src 'unsafe-inline'; img-src data:; font-src data:; " +
	"base-uri 'none'; form-action 'none'; frame-ancestors 'self'; sandbox allow-scripts"

type uiContribution struct {
	ID          string   `yaml:"id" json:"id"`
	Slot        string   `yaml:"slot" json:"slot"`
	Entry       string   `yaml:"entry" json:"entry"`
	Mode        string   `yaml:"mode" json:"mode"`
	Title       string   `yaml:"title" json:"title"`
	Permissions []string `yaml:"permissions,omitempty" json:"permissions"`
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
	Assets        []string         `yaml:"assets"`
	Styles        []string         `yaml:"styles"`
	Themes        []uiTheme        `yaml:"themes"`
	Layouts       []uiLayout       `yaml:"layouts"`
	Contributions []uiContribution `yaml:"contributions"`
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

// loadBuiltInUI reads the screens that ship with Studio.
func loadBuiltInUI() (*uiPack, error) {
	files, err := defaultUIPackFS()
	if err != nil {
		return nil, err
	}
	raw, err := fs.ReadFile(files, SetupFile)
	if err != nil {
		return nil, err
	}
	manifest, err := parseSetup(raw)
	if err != nil {
		return nil, err
	}
	return buildUIPack(Setup{Name: defaultUIName, Version: "1.0.0", Title: "Harnest Studio by Fused", Trusted: true}, manifest.UI, files)
}

// loadUI loads the built-in screens, then the company setup if there is one.
func (s *Server) loadUI() error {
	builtIn, err := loadBuiltInUI()
	if err != nil {
		return fmt.Errorf("load the built-in Studio screens: %w", err)
	}
	s.defaultPack = builtIn
	s.uiPacks = []*uiPack{builtIn}
	if s.cfg.Setup == nil {
		return nil
	}
	loaded, err := loadSetup(*s.cfg.Setup)
	if err != nil || loaded == nil {
		return err
	}
	// The AI builder sends an API key and source code to the address in these settings.
	if !s.cfg.Setup.Trusted {
		loaded.pack.Builder = builderDefaults{}
	}
	s.packs = append(s.packs, loaded.pack)
	if loaded.ui != nil {
		s.uiPacks = append(s.uiPacks, loaded.ui)
	}
	return nil
}

// buildLoadedPack lists the resources under names that start with the name of the pack agent.
func buildLoadedPack(setup Setup, manifest setupYAML) *loadedPack {
	resources := make([]packResource, 0, len(manifest.Resources))
	for _, r := range manifest.Resources {
		r.Pack = setup.Name
		if !strings.Contains(r.ID, "/") {
			r.ID = setup.Name + "/" + r.ID
		}
		resources = append(resources, r)
	}
	builder := manifest.Builder
	if builder.CABundle != "" {
		builder.CABundle = filepath.Join(setup.Dir, filepath.FromSlash(builder.CABundle))
	}
	return &loadedPack{Name: setup.Name, Version: setup.Version, Title: setup.Title, Dir: setup.Dir, Resources: resources, Builder: builder}
}

// checkReplacements allows one owner for each built-in screen. A second shell or welcome page would show both.
func checkReplacements(builtIn, company *uiPack) error {
	owners := map[string]string{}
	for _, item := range company.Contributions {
		if item.Replaces == "" {
			if item.Slot == "shell" || item.Slot == "welcome" {
				return fmt.Errorf("contribution %s: slot %s needs replaces: %s/%s", item.ID, item.Slot, defaultUIName, item.Slot)
			}
			continue
		}
		known := slices.ContainsFunc(builtIn.Contributions, func(other uiContribution) bool {
			return other.ID == item.Replaces && other.Slot == item.Slot
		})
		if !known {
			return fmt.Errorf("contribution %s: there is no %s in slot %s to replace", item.ID, item.Replaces, item.Slot)
		}
		if owner := owners[item.Replaces]; owner != "" {
			return fmt.Errorf("%s and %s both replace %s", owner, item.ID, item.Replaces)
		}
		owners[item.Replaces] = item.ID
	}
	return nil
}

// buildUIPack validates asset names, namespaces theme/layout/contribution IDs, and enforces module trust.
func buildUIPack(setup Setup, ui *uiManifest, files fs.FS) (*uiPack, error) {
	allowed := make(map[string]bool, len(ui.Assets))
	h := sha256.New()
	for _, asset := range ui.Assets {
		clean, err := cleanRelativeAsset(asset)
		if err != nil {
			return nil, fmt.Errorf("asset %q: %w", asset, err)
		}
		allowed[clean] = true
		_, _ = h.Write([]byte(clean))
	}
	rev := hex.EncodeToString(h.Sum(nil))[:12]
	base := fmt.Sprintf("/ui-assets/%s/%s/", setup.Name, rev)
	themes := prefixThemes(setup.Name, ui.Themes)
	layouts := prefixLayouts(setup.Name, ui.Layouts)
	contributions, err := prefixContributions(setup.Name, base, ui.Contributions, setup.Trusted)
	if err != nil {
		return nil, err
	}
	styles := make([]string, 0, len(ui.Styles))
	for _, st := range ui.Styles {
		// Stylesheets change the whole page, so they need the same trust as modules.
		if clean, err := cleanRelativeAsset(st); err == nil && allowed[clean] && setup.Trusted {
			styles = append(styles, base+clean)
		}
	}
	return &uiPack{
		Name: setup.Name, Version: setup.Version, Title: setup.Title, Revision: rev, Trusted: setup.Trusted,
		Files: files, AllowedAssets: allowed, Styles: styles, Themes: themes, Layouts: layouts, Contributions: contributions,
	}, nil
}

// cleanRelativeAsset rejects absolute paths and traversal segments in UI pack manifests.
func cleanRelativeAsset(raw string) (string, error) {
	if raw == "" || strings.HasPrefix(raw, "/") || strings.Contains(raw, "\\") {
		return "", fmt.Errorf("must be a relative path with forward slashes")
	}
	cleaned := path.Clean(raw)
	if cleaned == "." || cleaned == ".." || strings.HasPrefix(cleaned, "../") {
		return "", fmt.Errorf("leaves the studio folder")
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

// prefixContributions leaves out mode: module screens of an untrusted setup.
func prefixContributions(packName, base string, items []uiContribution, trusted bool) ([]uiContribution, error) {
	out := make([]uiContribution, 0, len(items))
	for _, item := range items {
		// Block untrusted full-page module code unless the setup is trusted.
		if item.Mode == "module" && !trusted {
			continue
		}
		// The browser reads the list even when a frame needs no state.
		if item.Permissions == nil {
			item.Permissions = []string{}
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

// composeUICatalog merges the active UI packs. A later pack wins, so a company's look is the starting point.
func composeUICatalog(packs []*uiPack) map[string]any {
	styles, themes, layouts := []string{}, []uiTheme{}, []uiLayout{}
	contributions, summary := []uiContribution{}, []map[string]any{}
	replaced, defaults := map[string]bool{}, map[string]string{}
	for _, p := range packs {
		styles = append(styles, p.Styles...)
		themes = append(themes, p.Themes...)
		layouts = append(layouts, p.Layouts...)
		contributions = append(contributions, p.Contributions...)
		for _, item := range p.Contributions {
			replaced[item.Replaces] = true
		}
		if len(p.Themes) > 0 {
			defaults["theme"] = p.Themes[0].ID
		}
		if len(p.Layouts) > 0 {
			defaults["layout"] = p.Layouts[0].ID
		}
		summary = append(summary, map[string]any{
			"name": p.Name, "version": p.Version, "title": p.Title, "trusted": p.Trusted,
		})
	}
	contributions = slices.DeleteFunc(contributions, func(item uiContribution) bool { return replaced[item.ID] })
	return map[string]any{
		"styles": styles, "themes": themes, "layouts": layouts, "contributions": contributions, "packs": summary, "defaults": defaults,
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
	if path.Ext(rel) == ".html" {
		w.Header().Set("Content-Security-Policy", framePolicy)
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
