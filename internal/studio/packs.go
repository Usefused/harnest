// Offers the resources of company packs: the catalog, bundles, and guidance for Build with AI.
package studio

import (
	"fmt"
	"net/http"
	"slices"
	"strings"
)

const maxPackSelection = 64

// packItem is a resource as the browser and the builder model see it.
type packItem struct {
	ID           string `json:"id"`
	Kind         string `json:"kind"`
	Title        string `json:"title"`
	Description  string `json:"description"`
	Pack         string `json:"pack"`
	Version      string `json:"version"`
	CreatesAgent bool   `json:"creates_agent"`
}

// packCatalog lists the resources of all packs in launch order.
func (s *Server) packCatalog() []packItem {
	items := []packItem{}
	for _, pack := range s.packs {
		for _, resource := range pack.Resources {
			items = append(items, packItem{
				ID: resource.ID, Kind: resource.Kind, Title: resource.Title, Description: resource.Description,
				Pack: pack.Name, Version: pack.Version, CreatesAgent: s.createsAgent(resource.ID),
			})
		}
	}
	return items
}

// createsAgent reports whether a resource contains a template, directly or in a bundle.
func (s *Server) createsAgent(id string) bool {
	selected, err := s.expandPackResources([]string{id})
	return err == nil && slices.ContainsFunc(selected, func(resource packResource) bool { return resource.Kind == "template" })
}

// listPacks returns the loaded packs and their resources.
func (s *Server) listPacks(*http.Request) (any, error) {
	packs := []map[string]any{}
	for _, pack := range s.packs {
		entry := map[string]any{"name": pack.Name, "version": pack.Version, "title": pack.Title, "resource_count": len(pack.Resources)}
		if pack.Governance != nil {
			entry["governance"] = pack.Governance
		}
		packs = append(packs, entry)
	}
	return map[string]any{"packs": packs, "resources": s.packCatalog()}, nil
}

// findPackResource returns a resource and the pack it belongs to.
func (s *Server) findPackResource(id string) (*loadedPack, packResource, bool) {
	for _, pack := range s.packs {
		for _, resource := range pack.Resources {
			if resource.ID == id {
				return pack, resource, true
			}
		}
	}
	return nil, packResource{}, false
}

// expandPackResources replaces bundles by their members, in the order the pack declares them.
func (s *Server) expandPackResources(ids []string) ([]packResource, error) {
	ordered := []packResource{}
	for _, id := range ids {
		if err := s.expandPackResource(id, nil, &ordered); err != nil {
			return nil, err
		}
	}
	return ordered, nil
}

// expandPackResource adds the included resources before the one that includes them.
func (s *Server) expandPackResource(id string, path []string, ordered *[]packResource) error {
	pack, resource, ok := s.findPackResource(id)
	switch {
	case !ok:
		return invalid("No loaded pack has a resource %q.", id)
	case slices.Contains(path, id):
		return invalid("The pack resource %q includes itself.", id)
	case len(*ordered) >= maxPackSelection:
		return invalid("Select at most %d pack resources at once.", maxPackSelection)
	case slices.ContainsFunc(*ordered, func(other packResource) bool { return other.ID == id }):
		return nil
	}
	for _, child := range resource.Includes {
		// A name without a pack means a resource of the same pack.
		if !strings.Contains(child, "/") {
			child = pack.Name + "/" + child
		}
		if err := s.expandPackResource(child, append(slices.Clone(path), id), ordered); err != nil {
			return err
		}
	}
	*ordered = append(*ordered, resource)
	return nil
}

// checkPackResources finds broken bundles when Studio starts, not when a user selects them.
func (s *Server) checkPackResources() error {
	for _, pack := range s.packs {
		for _, resource := range pack.Resources {
			if _, err := s.expandPackResources([]string{resource.ID}); err != nil {
				return fmt.Errorf("pack %s: %w", pack.Name, err)
			}
		}
	}
	return nil
}

// packGuidance returns the documents that teach the builder model company conventions.
func (s *Server) packGuidance() ([]sourceDocument, error) {
	documents := []sourceDocument{}
	for _, pack := range s.packs {
		for _, resource := range pack.Resources {
			if resource.Kind != "builder-skill" {
				continue
			}
			files, err := readPackFiles(pack, resource)
			if err != nil {
				return nil, err
			}
			for _, file := range files {
				documents = append(documents, sourceDocument{Path: resource.ID + "/" + file.Path, Text: file.Text})
			}
		}
	}
	return documents, nil
}

// readPackFiles reads the files of a resource in the order of their destination.
func readPackFiles(pack *loadedPack, resource packResource) ([]sourceDocument, error) {
	files := []sourceDocument{}
	for destination, source := range resource.Files {
		target, err := safeJoin(pack.Dir, source)
		if err != nil {
			return nil, err
		}
		raw, err := readBoundedRegularFile(target)
		if err != nil {
			return nil, fmt.Errorf("read %s from pack %s: %w", source, pack.Name, err)
		}
		files = append(files, sourceDocument{Path: destination, Text: string(raw)})
	}
	slices.SortFunc(files, func(a, b sourceDocument) int { return strings.Compare(a.Path, b.Path) })
	return files, nil
}
