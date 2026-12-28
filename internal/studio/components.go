// Creates the components that are plain files: skills, agent plugins, and sandboxes in Go projects.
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
	rel, text, err := componentSource(body.Kind, body.Name, s.projectLanguage(root))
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

// projectLanguage returns the language the project was created in, or "" when the CLI does not report one.
func (s *Server) projectLanguage(root string) string {
	// Tests and embedders may run Studio without the CLI's language detection.
	if s.cfg.Samples == nil {
		return ""
	}
	language, _ := s.cfg.Samples(root)
	return language
}

// componentSource returns the path and starter text of one kind.
func componentSource(kind, name, language string) (string, string, error) {
	switch kind {
	case "skill":
		return "skills/" + name + "/SKILL.md", fmt.Sprintf("---\nname: %s\ndescription: Complete %s requests with verified information.\n---\n\n"+
			"1. Identify the requested outcome.\n2. Use the available tools when needed.\n3. Return a clear, verified result.\n",
			name, strings.NewReplacer("_", " ", "-", " ").Replace(name)), nil
	case "plugin":
		return "agent-plugins/" + name + "/plugin.json", fmt.Sprintf("{\n  \"$schema\": \"https://agent-plugins.org/schemas/1.0.0/plugin.schema.json\",\n  \"name\": %q\n}\n", name), nil
	case "sandbox":
		return sandboxSource(name, language)
	default:
		return "", "", invalid("Studio cannot create %q. Add a source file instead.", kind)
	}
}

// sandboxSource writes a sandbox/ folder unit, which only Go projects can discover. Python and TypeScript projects
// declare sandboxes in their own source with configure_app or configureApp instead.
func sandboxSource(name, language string) (string, string, error) {
	// A Go file in another language's project would make it need the Go toolchain to build.
	if language != "" && language != "go" {
		return "", "", invalid("Sandboxes in sandbox/ are written in Go. In this project, declare one with configure_app(sandboxes=...) in Python or configureApp({ sandboxes }) in TypeScript.")
	}
	file := strings.ReplaceAll(name, "-", "_")
	ident := ""
	for _, part := range strings.Split(file, "_") {
		// Repeated underscores leave empty parts, which add nothing to the identifier.
		if part != "" {
			ident += strings.ToUpper(part[:1]) + part[1:]
		}
	}
	text := fmt.Sprintf("// Sandbox %s for this Fused Harnest bundle.\npackage sandbox\n\n"+
		"import \"github.com/usefused/harnest/sdk/go/harnest\"\n\n"+
		"// %s runs Python code in a Docker container without network access.\n"+
		"var %s = harnest.DockerSandbox(\"python:3.13-alpine\").\n\tLanguage(\"python\").\n\tNetworkNone().\n\tTimeoutSeconds(20)\n",
		file, ident, ident)
	return "sandbox/" + file + ".go", text, nil
}
