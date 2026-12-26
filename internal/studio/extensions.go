// Describes the extensions installed in an agent from their manifests, without running their code.
package studio

import (
	"net/http"
	"path"
	"strings"

	"gopkg.in/yaml.v3"
)

type extensionSummary struct {
	Name         string   `json:"name"`
	Version      string   `json:"version"`
	Capabilities []string `json:"capabilities"`
	Files        []string `json:"files"`
	Manifest     string   `json:"manifest"`
	Error        string   `json:"error"`
}

// listExtensions reads extensions/*/extension.yaml from disk every time, so edits show at once.
func (s *Server) listExtensions(r *http.Request) (any, error) {
	root, err := s.resolveProjectDir(r.URL.Query().Get("project"))
	if err != nil {
		return nil, err
	}
	files := listProjectFiles(root)
	found := []extensionSummary{}
	for _, file := range files {
		if match, _ := path.Match("extensions/*/extension.yaml", file); match && !strings.HasPrefix(file, "extensions/_") {
			found = append(found, summarizeExtension(root, file, files))
		}
	}
	return map[string]any{"extensions": found}, nil
}

// summarizeExtension keeps an extension with a broken manifest in the list, so it can be repaired.
func summarizeExtension(root, manifest string, files []string) extensionSummary {
	folder := path.Dir(manifest)
	item := extensionSummary{Name: path.Base(folder), Capabilities: []string{}, Files: []string{}, Manifest: manifest}
	for _, file := range files {
		if strings.HasPrefix(file, folder+"/") {
			item.Files = append(item.Files, file)
		}
	}
	var declared struct {
		Metadata struct {
			Name    string `yaml:"name"`
			Version string `yaml:"version"`
		} `yaml:"metadata"`
		Capabilities []string `yaml:"capabilities"`
	}
	document, err := readSource(root, manifest)
	if err != nil || yaml.Unmarshal([]byte(document.Text), &declared) != nil {
		item.Error = "The manifest is invalid. Open its configuration to repair it."
		return item
	}
	if declared.Metadata.Name != "" {
		item.Name = declared.Metadata.Name
	}
	item.Version = declared.Metadata.Version
	item.Capabilities = append(item.Capabilities, declared.Capabilities...)
	return item
}
