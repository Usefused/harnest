// Installs pack resources: it prepares the changed files for review and applies them to an agent or a new folder.
package studio

import (
	"bytes"
	"net/http"
	"os"
	"path/filepath"
	"slices"
	"strings"

	"gopkg.in/yaml.v3"
)

type packSelection struct {
	Project   string   `json:"project"`
	Resources []string `json:"resources"`
	Directory string   `json:"directory"`
	Name      string   `json:"name"`
}

// packReview is an installation that waits for approval. Destination is set for a new agent.
type packReview struct {
	project     string
	destination string
	files       []proposedFile
}

// previewPack prepares an installation into the open agent, or a new agent from a template.
func (s *Server) previewPack(_ *http.Request, body packSelection) (any, error) {
	if body.Name == "" {
		return s.preparePack(body.Project, body.Resources)
	}
	parent, err := selectedFolder(body.Directory)
	if err != nil {
		return nil, err
	}
	destination, err := newAgentFolder(parent, body.Name)
	if err != nil {
		return nil, err
	}
	return s.reviewPack(packReview{destination: destination}, destination, body.Resources)
}

// preparePack prepares an installation into an existing agent. Build with AI uses it as well.
func (s *Server) preparePack(project string, resources []string) (map[string]any, error) {
	root, err := s.resolveProjectDir(project)
	if err != nil {
		return nil, err
	}
	return s.reviewPack(packReview{project: project}, root, resources)
}

// reviewPack collects the files and shows only those that change.
func (s *Server) reviewPack(review packReview, root string, ids []string) (map[string]any, error) {
	selected, err := s.expandPackResources(ids)
	if err != nil {
		return nil, err
	}
	files, err := s.packChanges(root, selected)
	if err != nil {
		return nil, err
	}
	if files, err = s.recordInstallation(root, selected, files); err != nil {
		return nil, err
	}
	names := []string{}
	for _, resource := range selected {
		names = append(names, resource.ID)
	}
	review.files = slices.DeleteFunc(files, func(file proposedFile) bool { return file.Revision != "" && file.Before == file.Text })
	result := map[string]any{"resources": names, "files": review.files, "summary": "Install " + strings.Join(ids, ", ") + "."}
	if len(review.files) == 0 {
		result["kind"], result["summary"] = "message", "These resources are already installed. Nothing needs to change."
		return result, nil
	}
	token, err := s.packReviews.remember(review)
	if err != nil {
		return nil, err
	}
	result["review"], result["pack_review"] = token, token
	return result, nil
}

// packChanges merges the files and configuration of all selected resources.
func (s *Server) packChanges(root string, selected []packResource) ([]proposedFile, error) {
	changes := []proposedFile{}
	for _, resource := range selected {
		if resource.Kind == "builder-skill" {
			continue
		}
		pack, _, _ := s.findPackResource(resource.ID)
		files, err := readPackFiles(pack, resource)
		if err != nil {
			return nil, err
		}
		for _, file := range files {
			if slices.ContainsFunc(changes, func(other proposedFile) bool { return other.Path == file.Path && other.Text != file.Text }) {
				return nil, invalid("Two selected resources bring a different %s.", file.Path)
			}
			if changes, err = stageChange(root, changes, file.Path, file.Text); err != nil {
				return nil, err
			}
		}
		if changes, err = mergePackConfig(root, changes, resource.Config); err != nil {
			return nil, err
		}
	}
	if len(changes) == 0 {
		return nil, invalid("Choose a resource with files. Builder guidance is already active.")
	}
	return changes, nil
}

// stageChange adds a file, or replaces the text that an earlier resource planned for it.
func stageChange(root string, changes []proposedFile, rel, text string) ([]proposedFile, error) {
	if index := slices.IndexFunc(changes, func(file proposedFile) bool { return file.Path == rel }); index >= 0 {
		changes[index].Text = text
		return changes, nil
	}
	change, err := propose(root, rel, text)
	if err != nil {
		return nil, err
	}
	return append(changes, change), nil
}

// mergePackConfig applies a profile to config.yaml and keeps the comments and all other settings.
func mergePackConfig(root string, changes []proposedFile, overlay yaml.Node) ([]proposedFile, error) {
	if overlay.Kind != yaml.MappingNode {
		return changes, nil
	}
	const rel = "config.yaml"
	current, err := readSource(root, rel)
	if err != nil {
		return nil, err
	}
	text := current.Text
	if index := slices.IndexFunc(changes, func(file proposedFile) bool { return file.Path == rel }); index >= 0 {
		text = changes[index].Text
	}
	var document yaml.Node
	if err := yaml.Unmarshal([]byte(text), &document); err != nil {
		return nil, invalid("Fix the YAML in config.yaml before you install this resource.")
	}
	if len(document.Content) == 0 {
		document = yaml.Node{Kind: yaml.DocumentNode, Content: []*yaml.Node{{Kind: yaml.MappingNode}}}
	}
	mergeMapping(document.Content[0], &overlay)
	var merged bytes.Buffer
	encoder := yaml.NewEncoder(&merged)
	encoder.SetIndent(2)
	if err := errorsFirst(encoder.Encode(&document), encoder.Close()); err != nil {
		return nil, err
	}
	return stageChange(root, changes, rel, merged.String())
}

// mergeMapping merges nested sections and replaces every other value.
func mergeMapping(target, overlay *yaml.Node) {
	for i := 0; i+1 < len(overlay.Content); i += 2 {
		key, value := overlay.Content[i], overlay.Content[i+1]
		current := mappingValue(target, key.Value)
		switch {
		case current == nil:
			target.Content = append(target.Content, key, value)
		case current.Kind == yaml.MappingNode && value.Kind == yaml.MappingNode:
			mergeMapping(current, value)
		default:
			*current = *value
		}
	}
}

type reviewRequest struct {
	Review string `json:"review"`
}

// applyPack writes exactly the files the user reviewed.
func (s *Server) applyPack(_ *http.Request, body reviewRequest) (any, error) {
	review, err := s.packReviews.find(body.Review)
	if err != nil {
		return nil, err
	}
	project, files := review.project, changedDocuments(review.files)
	if review.destination != "" {
		err = createFromTemplate(review.destination, files)
	} else {
		var root string
		if root, err = s.resolveProjectDir(project); err == nil {
			_, err = applyChanges(root, files)
		}
	}
	if err != nil {
		return nil, err
	}
	s.packReviews.forget(body.Review)
	if review.destination != "" {
		project = s.registerProject(review.destination)
	}
	paths := []string{}
	for _, file := range files {
		paths = append(paths, file.Path)
	}
	return map[string]any{"project": project, "files": paths}, nil
}

// changedDocuments drops the previous text, which only the review needs.
func changedDocuments(files []proposedFile) []sourceDocument {
	documents := make([]sourceDocument, 0, len(files))
	for _, file := range files {
		documents = append(documents, sourceDocument{Path: file.Path, Text: file.Text, Revision: file.Revision})
	}
	return documents
}

// createFromTemplate builds the agent in a hidden folder first, so a failure never leaves half an agent.
func createFromTemplate(destination string, files []sourceDocument) error {
	if !slices.ContainsFunc(files, func(file sourceDocument) bool { return file.Path == "config.yaml" }) {
		return invalid("This resource cannot start an agent, because it has no config.yaml.")
	}
	staging, err := os.MkdirTemp(filepath.Dir(destination), ".harnest-studio-*")
	if err != nil {
		return err
	}
	defer os.RemoveAll(staging)
	if _, err := applyChanges(staging, files); err != nil {
		return err
	}
	if err := os.Chmod(staging, 0o755); err != nil {
		return err
	}
	return renameExclusive(staging, destination)
}
