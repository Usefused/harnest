// Deletes one capability after a review that shows every file it removes and who may still use it.
package studio

import (
	"io/fs"
	"net/http"
	"os"
	"path"
	"path/filepath"
	"regexp"
	"slices"
	"strings"
)

// capabilityFolders lists the folders whose contents can be deleted as a capability.
var capabilityFolders = []string{
	"tools", "subagents", "mcp", "skills", "agent-plugins", "extensions", "sandbox", "tasks", "cron", "lifecycle", "models", "lib", "tests",
}

// packageFiles names the file that stands for a complete folder. Deleting it deletes the folder.
var packageFiles = map[string][]string{
	"skills":        {"SKILL.md"},
	"agent-plugins": {"plugin.json"},
	"extensions":    {"extension.yaml"},
	"subagents":     append(slices.Clone(rootAgentFiles), "instructions.md", "config.yaml"),
}

type deletionRequest struct {
	Project  string `json:"project"`
	Path     string `json:"path"`
	Revision string `json:"revision"`
}

type deletionPlan struct {
	Path       string   `json:"path"`
	Files      []string `json:"files"`
	References []string `json:"references"`
	Revision   string   `json:"revision"`
}

// previewDeletion returns what a deletion would remove.
func (s *Server) previewDeletion(_ *http.Request, body deletionRequest) (any, error) {
	root, err := s.resolveProjectDir(body.Project)
	if err != nil {
		return nil, err
	}
	return planDeletion(root, body.Path)
}

// deleteCapability moves the reviewed files to the recovery folder. It purges nothing.
func (s *Server) deleteCapability(_ *http.Request, body deletionRequest) (any, error) {
	root, err := s.resolveProjectDir(body.Project)
	if err != nil {
		return nil, err
	}
	if err := s.jobs.ensureStopped(body.Project); err != nil {
		return nil, err
	}
	plan, err := planDeletion(root, body.Path)
	if err != nil {
		return nil, err
	}
	if plan.Revision != body.Revision {
		return nil, conflict("This capability changed. Review the deletion again.")
	}
	return archiveCapability(root, plan)
}

// planDeletion lists the files of a capability and the source that mentions its name.
func planDeletion(root, requested string) (deletionPlan, error) {
	rel, err := capabilityPath(requested)
	if err != nil {
		return deletionPlan{}, err
	}
	target, err := projectPath(root, rel)
	if err != nil {
		return deletionPlan{}, err
	}
	if _, err := os.Lstat(target); err != nil {
		return deletionPlan{}, conflict("%s is no longer there. Refresh the project.", rel)
	}
	digest, err := contentDigest(target)
	if err != nil {
		return deletionPlan{}, err
	}
	plan := deletionPlan{Path: rel, Files: filesBelow(root, target)}
	plan.References = findReferences(root, rel, plan.Files)
	plan.Revision = sha256Hex([]byte(strings.Join(append([]string{rel, digest}, plan.References...), "\n")))
	return plan, nil
}

// capabilityPath expands the main file of a package to its folder and refuses core files and whole categories.
func capabilityPath(requested string) (string, error) {
	rel := path.Clean(strings.TrimSuffix(requested, "/"))
	parts := strings.Split(rel, "/")
	if len(parts) < 2 || !slices.Contains(capabilityFolders, parts[0]) {
		return "", invalid("Choose a capability. Core files and whole categories stay.")
	}
	if len(parts) >= 3 && slices.Contains(packageFiles[parts[len(parts)-3]], parts[len(parts)-1]) {
		rel = path.Dir(rel)
	}
	if slices.Contains(capabilityFolders, path.Base(rel)) || rel == "tests/evals" || rel == "tests/unit" || rel == "tests/smoke" {
		return "", invalid("Choose one capability in this category.")
	}
	return rel, nil
}

// filesBelow lists every file the deletion removes, including binary and hidden ones.
func filesBelow(root, target string) []string {
	files := []string{}
	_ = filepath.WalkDir(target, func(p string, entry fs.DirEntry, err error) error {
		if err != nil || entry.IsDir() {
			return nil
		}
		if rel, err := filepath.Rel(root, p); err == nil {
			files = append(files, filepath.ToSlash(rel))
		}
		return nil
	})
	return files
}

// findReferences returns the files that contain the capability's name, in snake_case or as a Go name.
func findReferences(root, rel string, removed []string) []string {
	name := strings.TrimSuffix(path.Base(rel), path.Ext(rel))
	exported := ""
	for _, part := range strings.FieldsFunc(name, func(r rune) bool { return r == '_' || r == '-' }) {
		exported += strings.ToUpper(part[:1]) + part[1:]
	}
	pattern := regexp.MustCompile(`(^|\W)(` + regexp.QuoteMeta(name) + `|` + regexp.QuoteMeta(exported) + `)(\W|$)`)
	found := []string{}
	for _, file := range listProjectFiles(root) {
		if slices.Contains(removed, file) || path.Ext(file) == ".md" || path.Ext(file) == ".lock" {
			continue
		}
		document, err := readSource(root, file)
		if err == nil && pattern.MatchString(document.Text) {
			found = append(found, file)
		}
	}
	return found
}
