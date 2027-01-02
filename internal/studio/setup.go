// Reads a company's Studio setup: the screens, themes and resources in the studio folder of a pack agent.
package studio

import (
	"bytes"
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"regexp"
	"slices"
	"strings"

	"gopkg.in/yaml.v3"
)

const (
	// SetupFile describes the setup inside the studio folder.
	SetupFile = "studio.yaml"
	// defaultUIName is the owner of the built-in screens, which a setup can replace.
	defaultUIName = "fused-studio"
)

// Setup is a company's version of Studio. Its name, version and title are those of the pack agent.
type Setup struct {
	Name    string
	Version string
	Title   string
	// Dir is the studio folder.
	Dir string
	// Trusted lets its screens run JavaScript with full access to Studio, and its settings direct the AI builder.
	Trusted bool
}

// SetupContents tells a caller what a valid setup needs.
type SetupContents struct {
	// Files are the declared files, relative to the studio folder, with SetupFile first.
	Files []string
	// NeedsTrust is set when parts of the setup only load for a trusted company.
	NeedsTrust bool
}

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

type setupYAML struct {
	UI        *uiManifest     `yaml:"ui,omitempty"`
	Resources []packResource  `yaml:"resources,omitempty"`
	Builder   builderDefaults `yaml:"builder,omitempty"`
}

type loadedPack struct {
	Name      string
	Version   string
	Title     string
	Dir       string
	Resources []packResource
	Builder   builderDefaults
}

var (
	uiSlots           = []string{"shell", "welcome", "workspace.tabs", "inspector.sections", "service"}
	uiRegions         = []string{"inspector", "sidebar", "workspace"}
	themeTokenPattern = regexp.MustCompile(`^[a-z][a-z0-9-]*$`)
)

// loadedSetup is a setup that passed every check.
type loadedSetup struct {
	contents SetupContents
	pack     *loadedPack
	ui       *uiPack
}

// InspectSetup checks a setup before Studio starts or a company CLI is built. It returns nil when there is no setup.
func InspectSetup(setup Setup) (*SetupContents, error) {
	loaded, err := loadSetup(setup)
	if err != nil || loaded == nil {
		return nil, err
	}
	return &loaded.contents, nil
}

// loadSetup reads and checks the studio folder. It returns nil when the folder has no setup.
func loadSetup(setup Setup) (*loadedSetup, error) {
	raw, err := os.ReadFile(filepath.Join(setup.Dir, SetupFile))
	if errors.Is(err, os.ErrNotExist) {
		return nil, nil
	}
	if err != nil {
		return nil, err
	}
	manifest, err := parseSetup(raw)
	if err != nil {
		return nil, setupError(err)
	}
	// `harnest init --pack` writes a file that has only comments.
	if manifest.UI == nil && len(manifest.Resources) == 0 && manifest.Builder == (builderDefaults{}) {
		return nil, nil
	}
	loaded := &loadedSetup{pack: buildLoadedPack(setup, manifest)}
	if manifest.UI != nil {
		if loaded.ui, err = loadSetupUI(setup, manifest.UI); err != nil {
			return nil, setupError(err)
		}
	}
	loaded.contents = setupContents(manifest)
	if err := loaded.check(setup.Dir); err != nil {
		return nil, setupError(err)
	}
	return loaded, nil
}

// check covers the files, the bundles of resources and the settings of the AI builder.
func (l *loadedSetup) check(dir string) error {
	for _, file := range l.contents.Files {
		if err := checkSetupFile(dir, file); err != nil {
			return err
		}
	}
	if err := (&Server{packs: []*loadedPack{l.pack}}).checkPackResources(); err != nil {
		return err
	}
	return l.pack.Builder.check()
}

// loadSetupUI checks all screens, then leaves out those that need more trust than the setup has.
func loadSetupUI(setup Setup, ui *uiManifest) (*uiPack, error) {
	if setup.Name == defaultUIName {
		return nil, fmt.Errorf("the name %s belongs to the built-in screens; rename the agent", defaultUIName)
	}
	if err := checkUI(ui); err != nil {
		return nil, err
	}
	builtIn, err := loadBuiltInUI()
	if err != nil {
		return nil, err
	}
	all := setup
	all.Trusted = true
	complete, err := buildUIPack(all, ui, os.DirFS(setup.Dir))
	if err != nil {
		return nil, err
	}
	if err := checkReplacements(builtIn, complete); err != nil {
		return nil, err
	}
	return buildUIPack(setup, ui, os.DirFS(setup.Dir))
}

// setupContents lists the declared files once each, so nothing else in the folder reaches a company CLI.
func setupContents(manifest setupYAML) SetupContents {
	var files []string
	contents := SetupContents{NeedsTrust: manifest.Builder != (builderDefaults{})}
	if ui := manifest.UI; ui != nil {
		files = append(files, ui.Assets...)
		contents.NeedsTrust = contents.NeedsTrust || len(ui.Styles) > 0 ||
			slices.ContainsFunc(ui.Contributions, func(item uiContribution) bool { return item.Mode == "module" })
	}
	for _, resource := range manifest.Resources {
		for _, source := range resource.Files {
			files = append(files, source)
		}
	}
	if bundle := manifest.Builder.CABundle; bundle != "" {
		files = append(files, bundle)
	}
	slices.Sort(files)
	contents.Files = append([]string{SetupFile}, slices.Compact(files)...)
	return contents
}

// setupError names the file to fix.
func setupError(err error) error {
	return fmt.Errorf("studio/%s: %w", SetupFile, err)
}

// parseSetup refuses unknown fields, so that a typing error does not silently drop a screen.
func parseSetup(raw []byte) (setupYAML, error) {
	var manifest setupYAML
	decoder := yaml.NewDecoder(bytes.NewReader(raw))
	decoder.KnownFields(true)
	if err := decoder.Decode(&manifest); err != nil && !errors.Is(err, io.EOF) {
		return setupYAML{}, err
	}
	return manifest, nil
}

// checkSetupFile requires a regular file inside the studio folder, also when folders on the way are links.
func checkSetupFile(dir, rel string) error {
	if _, err := cleanRelativeAsset(rel); err != nil {
		return fmt.Errorf("%q: %w", rel, err)
	}
	root, err := filepath.EvalSymlinks(dir)
	if err != nil {
		return err
	}
	target := filepath.Join(root, filepath.FromSlash(rel))
	resolved, err := filepath.EvalSymlinks(target)
	if err != nil {
		return fmt.Errorf("the file %s does not exist", rel)
	}
	if info, err := os.Stat(resolved); err != nil || resolved != target || !info.Mode().IsRegular() {
		return fmt.Errorf("%s must be a regular file, not a link or folder", rel)
	}
	return nil
}

// checkUI finds mistakes that would otherwise only show as a broken page in a team's browser.
func checkUI(ui *uiManifest) error {
	for _, style := range ui.Styles {
		if !slices.Contains(ui.Assets, style) {
			return fmt.Errorf("add the style %s to ui.assets", style)
		}
	}
	for _, theme := range ui.Themes {
		if err := checkTheme(theme); err != nil {
			return err
		}
	}
	for _, layout := range ui.Layouts {
		order := slices.Clone(layout.Order)
		slices.Sort(order)
		if !slices.Equal(order, uiRegions) {
			return fmt.Errorf("layout %s: order must list inspector, sidebar and workspace once each", layout.ID)
		}
	}
	for _, item := range ui.Contributions {
		if err := checkContribution(item, ui.Assets); err != nil {
			return fmt.Errorf("contribution %q: %w", item.ID, err)
		}
	}
	return nil
}

// checkTheme keeps token values literal, because they are written into a stylesheet.
func checkTheme(theme uiTheme) error {
	for name, value := range theme.Tokens {
		if !themeTokenPattern.MatchString(name) || strings.HasPrefix(name, "studio-") || strings.ContainsAny(value, ";{}()<>\\\n") {
			return fmt.Errorf("theme %s: %s must be a plain color, font or size", theme.ID, name)
		}
	}
	return nil
}

// checkContribution checks one screen without running it.
func checkContribution(item uiContribution, assets []string) error {
	switch {
	case item.ID == "" || strings.Contains(item.ID, "/"):
		return errors.New("needs an id without a slash")
	case !slices.Contains(uiSlots, item.Slot):
		return fmt.Errorf("slot must be one of %s", strings.Join(uiSlots, ", "))
	case item.Mode != "frame" && item.Mode != "module":
		return errors.New("mode must be frame or module")
	case item.Mode == "frame" && (item.Slot == "shell" || item.Slot == "service"):
		return fmt.Errorf("slot %s needs mode: module", item.Slot)
	case !slices.Contains(assets, item.Entry):
		return fmt.Errorf("add the entry %q to ui.assets", item.Entry)
	}
	return nil
}
