// Describes an open agent: its files, its root agent, and which agent owns which capability.
package studio

import (
	"net/http"
	"slices"

	"harnest.dev/harnest/engine"
)

// rootAgentFiles lists the file names of a root agent. Without one of them config.yaml is the agent.
var rootAgentFiles = []string{"agent.go", "agent.py", "agent.ts", "agent.js", "agent.mts", "agent.mjs"}

// describeProject returns the project even when config.yaml is broken, so it can be repaired here.
func (s *Server) describeProject(r *http.Request) (any, error) {
	root, err := s.resolveProjectDir(r.URL.Query().Get("project"))
	if err != nil {
		return nil, err
	}
	files := listProjectFiles(root)
	owned, err := describeOwnership(root, files)
	if err != nil {
		return nil, err
	}
	framework := "harnest"
	if bundle, err := engine.LoadBundle(root); err == nil && bundle.Config.Spec.Framework.Name != "" {
		framework = bundle.Config.Spec.Framework.Name
	}
	language := ""
	if s.cfg.Samples != nil {
		language, _ = s.cfg.Samples(root)
	}
	return map[string]any{
		"language":  language,
		"id":        projectIDForDir(s.workspace, root),
		"path":      root,
		"root":      rootAgentFile(files),
		"files":     files,
		"graph":     describeGraph(root, files),
		"config":    map[string]any{"name": projectDisplayName(root), "framework": framework, "mode": "managed"},
		"ownership": owned,
	}, nil
}

// rootAgentFile returns the file that defines the agent.
func rootAgentFile(files []string) string {
	for _, file := range rootAgentFiles {
		if slices.Contains(files, file) {
			return file
		}
	}
	return "config.yaml"
}
