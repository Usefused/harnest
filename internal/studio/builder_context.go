// Collects what the builder model may see: selected source, project facts, documentation and samples.
package studio

import (
	"encoding/json"
	"io/fs"
	"path"
	"slices"
	"strings"
)

const maxBuilderContext = 160 * 1024

// firstGuide is always open, because it links to all other documents.
const firstGuide = "harnest-authoring/SKILL.md"

type fusedLookup struct {
	Query  discoveryQuery `json:"query"`
	Result any            `json:"result"`
}

// fusedContext tells the model what it can do with Fused.
type fusedContext struct {
	Connected        bool          `json:"connected"`
	DiscoveryAllowed bool          `json:"discovery_allowed"`
	Results          []fusedLookup `json:"results"`
}

// builderContext is the context object described in assets/builder/instructions.md.
type builderContext struct {
	Language           string             `json:"language"`
	Files              []sourceDocument   `json:"files"`
	ProjectFiles       []string           `json:"project_files"`
	AllowRelatedSource bool               `json:"allow_related_source"`
	Capabilities       []catalogItem      `json:"capabilities"`
	Samples            map[string]string  `json:"samples,omitempty"`
	Guides             []sourceDocument   `json:"guides"`
	AvailableGuides    []string           `json:"available_guides"`
	CompanyPacks       map[string]any     `json:"company_packs,omitempty"`
	Conversation       []conversationTurn `json:"conversation,omitempty"`
	Fused              fusedContext       `json:"fused"`
	Validation         string             `json:"validation,omitempty"`
}

// newBuilderContext reads the selected files and the first guide.
func (s *Server) newBuilderContext(root string, request builderRequest) (*builderContext, error) {
	context := &builderContext{
		ProjectFiles: listProjectFiles(root), Capabilities: s.components(), Conversation: request.History,
		AllowRelatedSource: request.AllowRelatedSource, AvailableGuides: listGuides(s.cfg.Guides), Files: []sourceDocument{}, Guides: []sourceDocument{},
		Fused: fusedContext{Connected: s.fused.connected(), DiscoveryAllowed: request.AllowFusedDiscovery, Results: []fusedLookup{}},
	}
	if s.cfg.Samples != nil {
		context.Language, context.Samples = s.cfg.Samples(root)
	}
	if err := context.addSource(root, request.Paths); err != nil {
		return nil, err
	}
	if slices.Contains(context.AvailableGuides, firstGuide) {
		if err := context.addGuides(s.cfg.Guides, []string{firstGuide}); err != nil {
			return nil, err
		}
	}
	if len(s.packs) == 0 {
		return context, nil
	}
	guidance, err := s.packGuidance()
	if err != nil {
		return nil, err
	}
	context.CompanyPacks = map[string]any{"resources": s.packCatalog(), "guidance": guidance}
	return context, nil
}

// addSource reads files that the model has not seen yet.
func (c *builderContext) addSource(root string, paths []string) error {
	for _, rel := range paths {
		if c.seen(rel) {
			continue
		}
		if len(c.Files) >= maxBuilderFiles {
			return invalid("The builder needs more than %d files. Select the relevant ones and try again.", maxBuilderFiles)
		}
		document, err := readSource(root, rel)
		if err != nil {
			return err
		}
		c.Files = append(c.Files, document)
	}
	return nil
}

// seen reports whether the model knows the content of a file.
func (c *builderContext) seen(rel string) bool {
	return slices.ContainsFunc(c.Files, func(file sourceDocument) bool { return file.Path == rel })
}

// addGuides opens documents from the list and ignores the ones that are open.
func (c *builderContext) addGuides(guides fs.FS, names []string) error {
	for _, name := range names {
		if slices.ContainsFunc(c.Guides, func(guide sourceDocument) bool { return guide.Path == name }) {
			continue
		}
		if !slices.Contains(c.AvailableGuides, name) {
			return invalid("There is no guide %q.", name)
		}
		raw, err := fs.ReadFile(guides, name)
		if err != nil {
			return err
		}
		c.Guides = append(c.Guides, sourceDocument{Path: name, Text: string(raw)})
	}
	return nil
}

// encode returns the message for the model and refuses one that is too large.
func (c *builderContext) encode(prompt string) (string, error) {
	raw, err := json.Marshal(map[string]any{"context": c, "request": prompt})
	if err != nil {
		return "", err
	}
	if len(raw) > maxBuilderContext {
		return "", invalid("Select fewer or smaller files. The builder can read %d KB at once.", maxBuilderContext/1024)
	}
	return string(raw), nil
}

// listGuides returns the names of all Markdown documents.
func listGuides(guides fs.FS) []string {
	names := []string{}
	if guides == nil {
		return names
	}
	_ = fs.WalkDir(guides, ".", func(name string, entry fs.DirEntry, err error) error {
		if err == nil && !entry.IsDir() && strings.EqualFold(path.Ext(name), ".md") {
			names = append(names, name)
		}
		return nil
	})
	return names
}
