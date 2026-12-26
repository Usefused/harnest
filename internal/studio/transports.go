// Changes the AG-UI setting in config.yaml and leaves every other character of the file as the author wrote it.
package studio

import (
	"fmt"
	"net/http"
	"strings"

	"gopkg.in/yaml.v3"
)

const transportFile = "config.yaml"

type transportChoice struct {
	Project string `json:"project"`
	AGUI    bool   `json:"agui"`
}

// readTransports returns the current setting. An environment reference stays a string.
func (s *Server) readTransports(r *http.Request) (any, error) {
	root, err := s.resolveProjectDir(r.URL.Query().Get("project"))
	if err != nil {
		return nil, err
	}
	document, err := readSource(root, transportFile)
	if err != nil {
		return nil, err
	}
	value, err := transportSetting(document.Text)
	if err != nil {
		return nil, err
	}
	return map[string]any{"agui": value, "path": transportFile}, nil
}

// previewTransports returns the change for review.
func (s *Server) previewTransports(_ *http.Request, body transportChoice) (any, error) {
	root, err := s.resolveProjectDir(body.Project)
	if err != nil {
		return nil, err
	}
	document, err := readSource(root, transportFile)
	if err != nil {
		return nil, err
	}
	updated, err := setTransport(document.Text, body.AGUI)
	if err != nil {
		return nil, err
	}
	summary := "Turn the AG-UI endpoint off."
	if body.AGUI {
		summary = "Turn on the AG-UI endpoint at POST /agui."
	}
	return map[string]any{
		"summary": summary,
		"files":   []proposedFile{{Path: transportFile, Before: document.Text, Text: updated, Revision: document.Revision}},
	}, nil
}

// transportSetting reads server.agui, which is on unless the project says otherwise.
func transportSetting(text string) (any, error) {
	var config struct {
		Server struct {
			AGUI any `yaml:"agui"`
		} `yaml:"server"`
	}
	if err := yaml.Unmarshal([]byte(text), &config); err != nil {
		return nil, invalid("Fix the YAML in config.yaml before changing transports.")
	}
	if config.Server.AGUI == nil {
		return true, nil
	}
	return config.Server.AGUI, nil
}

// setTransport edits the text in place and checks that only the setting changed.
func setTransport(text string, enabled bool) (string, error) {
	var document yaml.Node
	if err := yaml.Unmarshal([]byte(text), &document); err != nil || len(document.Content) == 0 {
		return "", invalid("Fix the YAML in config.yaml before changing transports.")
	}
	updated := spliceTransport(text, mappingValue(document.Content[0], "server"), fmt.Sprint(enabled))
	if value, err := transportSetting(updated); err != nil || value != enabled {
		return "", invalid("Change server.agui in config.yaml yourself. Its layout is too unusual to edit safely here.")
	}
	return updated, nil
}

// spliceTransport replaces the value, adds it to an existing server section, or adds the section.
func spliceTransport(text string, server *yaml.Node, value string) string {
	if server == nil || len(server.Content) == 0 {
		return strings.TrimRight(text, "\n") + "\nserver:\n  agui: " + value + "\n"
	}
	lines := strings.SplitAfter(text, "\n")
	if current := mappingValue(server, "agui"); current != nil {
		line, start := lines[current.Line-1], current.Column-1
		end := start + len(scalarToken(line[start:]))
		lines[current.Line-1] = line[:start] + value + line[end:]
		return strings.Join(lines, "")
	}
	first := server.Content[0]
	lines[first.Line-1] = strings.Repeat(" ", first.Column-1) + "agui: " + value + "\n" + lines[first.Line-1]
	return strings.Join(lines, "")
}

// scalarToken returns the written form of a value, up to a comment or the end of the line.
func scalarToken(rest string) string {
	rest = strings.TrimRight(rest, "\r\n")
	if before, _, found := strings.Cut(rest, " #"); found {
		rest = before
	}
	return strings.TrimRight(rest, " ")
}

// mappingValue returns the value of a key in a YAML mapping.
func mappingValue(node *yaml.Node, key string) *yaml.Node {
	if node == nil || node.Kind != yaml.MappingNode {
		return nil
	}
	for i := 0; i+1 < len(node.Content); i += 2 {
		if node.Content[i].Value == key {
			return node.Content[i+1]
		}
	}
	return nil
}
