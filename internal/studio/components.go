// Creates the components that are plain files in every language: skills, agent plugins and sandboxes.
package studio

import (
	"fmt"
	"net/http"
	"regexp"
	"strings"
)

var (
	componentNamePattern = regexp.MustCompile(`^[a-z][a-z0-9_-]{0,62}$`)
	agentNamePattern     = regexp.MustCompile(`^[a-z][a-z0-9-]{0,62}$`)
)

type componentRequest struct {
	Project string `json:"project"`
	Kind    string `json:"kind"`
	Name    string `json:"name"`
}

// createComponent writes a starter file and never replaces an existing one.
func (s *Server) createComponent(_ *http.Request, body componentRequest) (any, error) {
	root, err := s.resolveProjectDir(body.Project)
	if err != nil {
		return nil, err
	}
	if !componentNamePattern.MatchString(body.Name) {
		return nil, invalid("Use a name with lowercase letters, digits, - or _ that starts with a letter.")
	}
	rel, text, err := componentSource(body.Kind, body.Name)
	if err != nil {
		return nil, err
	}
	current, err := readSource(root, rel)
	if err != nil {
		return nil, err
	}
	if current.Revision != "" {
		return nil, conflict("%s already exists.", rel)
	}
	if _, err := applyChanges(root, []sourceDocument{{Path: rel, Text: text}}); err != nil {
		return nil, err
	}
	return map[string]any{"path": rel, "kind": body.Kind, "name": body.Name}, nil
}

// componentSource returns the path and starter text of one kind.
func componentSource(kind, name string) (string, string, error) {
	switch kind {
	case "skill":
		return "skills/" + name + "/SKILL.md", fmt.Sprintf("---\nname: %s\ndescription: Complete %s requests with verified information.\n---\n\n"+
			"1. Identify the requested outcome.\n2. Use the available tools when needed.\n3. Return a clear, verified result.\n",
			name, strings.NewReplacer("_", " ", "-", " ").Replace(name)), nil
	case "plugin":
		return "agent-plugins/" + name + "/plugin.json", fmt.Sprintf("{\n  \"$schema\": \"https://agent-plugins.org/schemas/1.0.0/plugin.schema.json\",\n  \"name\": %q\n}\n", name), nil
	case "sandbox":
		file := strings.ReplaceAll(name, "-", "_")
		return "sandbox/" + file + ".yaml", "provider: docker\nlanguage: python\nimage: python:3.13-alpine\nnetworkPolicy: none\ntimeoutSeconds: 20\n", nil
	default:
		return "", "", invalid("Studio cannot create %q. Add a source file instead.", kind)
	}
}
