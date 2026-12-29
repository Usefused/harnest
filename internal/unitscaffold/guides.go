// Renders _README.md folder guides from embedded Markdown templates scoped to the project language.
package unitscaffold

import "fmt"

// folderGuideTemplates maps each optional agent directory to its embedded _README.md template.
var folderGuideTemplates = []struct {
	folder   string
	template string
}{
	{"lib", "guides/lib.md.tmpl"},
	{"tools", "guides/tools.md.tmpl"},
	{"tasks", "guides/tasks.md.tmpl"},
	{"cron", "guides/cron.md.tmpl"},
	{"lifecycle", "guides/lifecycle.md.tmpl"},
	{"sandbox", "guides/sandbox.md.tmpl"},
	{"extensions", "guides/extensions.md.tmpl"},
	{"mcp", "guides/mcp.md.tmpl"},
	{"agent-plugins", "guides/agent_plugins.md.tmpl"},
	{"skills", "guides/skills.md.tmpl"},
	{"subagents", "guides/subagents.md.tmpl"},
	{"tests/unit", "guides/tests_unit.md.tmpl"},
	{"tests/smoke", "guides/tests_smoke.md.tmpl"},
	{"tests/evals", "guides/tests_evals.md.tmpl"},
}

// GuideFolders returns the ordered list of relative agent directories that receive _README.md guides.
func GuideFolders() []string {
	folders := make([]string, 0, len(folderGuideTemplates))
	for _, entry := range folderGuideTemplates {
		folders = append(folders, entry.folder)
	}
	return folders
}

// WriteFolderGuides populates files with `<folder>/_README.md` guides tailored to lang ("", "go", "python", or "ts").
func WriteFolderGuides(files map[string]string, lang string) {
	ctx := guideContext(lang)
	for _, entry := range folderGuideTemplates {
		files[entry.folder+"/_README.md"] = Render(entry.template, ctx)
	}
}

// WriteSelectedFolderGuides populates files with `<folder>/_README.md` guides only for the requested folders.
func WriteSelectedFolderGuides(files map[string]string, folders []string, lang string) {
	ctx := guideContext(lang)
	selected := make(map[string]bool, len(folders))
	for _, folder := range folders {
		selected[folder] = true
	}
	for _, entry := range folderGuideTemplates {
		// Emit only guides whose directory belongs to the active scaffold profile.
		if !selected[entry.folder] {
			continue
		}
		files[entry.folder+"/_README.md"] = Render(entry.template, ctx)
	}
}

// RenderFolderGuide renders one folder's _README.md template for lang ("", "go", "python", or "ts").
func RenderFolderGuide(folder, lang string) string {
	for _, entry := range folderGuideTemplates {
		// Match the requested relative agent folder against the canonical guide registry.
		if entry.folder == folder {
			return Render(entry.template, guideContext(lang))
		}
	}
	panic(fmt.Sprintf("unitscaffold: unknown guide folder %q", folder))
}

// guideContext constructs template flags so guide templates branch cleanly without repeating language predicates.
func guideContext(lang string) map[string]any {
	// Normalize common CLI aliases so direct callers and CLI scaffolds render identical output.
	switch lang {
	case "py":
		lang = "python"
	case "typescript", "js", "javascript":
		lang = "ts"
	}
	polyglot := lang == ""
	return map[string]any{
		"Lang":     lang,
		"Polyglot": polyglot,
		"Go":       lang == "go",
		"Python":   lang == "python",
		"TS":       lang == "ts",
		"ShowGo":   polyglot || lang == "go",
		"ShowPy":   polyglot || lang == "python",
		"ShowTS":   polyglot || lang == "ts",
	}
}
