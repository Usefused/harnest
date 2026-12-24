// Generates the lifecycle files for background work: the models it uses and the features built on them.
package main

import (
	"fmt"
	"os/exec"
	"strings"

	"harnest.dev/harnest/internal/agentir"
	"harnest.dev/harnest/internal/unitscaffold"
)

// skillsImprovementOptions fills in lifecycle/skills_improvement. The zero value is not valid; use defaultSkillsImprovement.
type skillsImprovementOptions struct {
	Runs int
	// SameTools groups runs by tool order, which needs no decision model.
	SameTools      bool
	RequireOutcome bool
	// Approval is empty for the default, a person's approval.
	Approval string
}

// defaultSkillsImprovement is what `harnest init` generates.
func defaultSkillsImprovement() skillsImprovementOptions {
	return skillsImprovementOptions{Runs: agentir.DefaultSkillRuns}
}

// backgroundFileLanguage returns the template and file extension for a project language. Go is the default.
func backgroundFileLanguage(lang string) (template, extension string) {
	switch lang {
	case "python":
		return ".py", ".py"
	case "ts", "js":
		return ".js", "." + lang
	default:
		return ".go", ".go"
	}
}

// renderBackgroundModels returns lifecycle/models in the given language.
func renderBackgroundModels(lang string) string {
	template, _ := backgroundFileLanguage(lang)
	return unitscaffold.Render("lifecycle/models"+template+".tmpl", nil)
}

// renderSkillsImprovement returns lifecycle/skills_improvement in the given language.
func renderSkillsImprovement(lang string, opts skillsImprovementOptions) string {
	template, _ := backgroundFileLanguage(lang)
	return unitscaffold.Render("lifecycle/skills_improvement"+template+".tmpl", map[string]any{
		"Runs": opts.Runs, "SameTools": opts.SameTools, "RequireOutcome": opts.RequireOutcome, "Approval": opts.Approval,
	})
}

// addBackgroundFiles adds the default lifecycle files to a new project.
func addBackgroundFiles(files map[string]string, name, lang string) {
	_, extension := backgroundFileLanguage(lang)
	files["lifecycle/models"+extension] = renderBackgroundModels(lang)
	files["lifecycle/skills_improvement"+extension] = renderSkillsImprovement(lang, defaultSkillsImprovement())
	// A project without a language flag still compiles its Go lifecycle files, so it needs a module.
	if _, exists := files["go.mod"]; extension == ".go" && !exists {
		files["go.mod"] = unitscaffold.Render("add/go.mod.tmpl", map[string]any{"Module": packageName(name)})
	}
}

// builtinLifecycleSource returns the generated version of a well-known lifecycle file, for `harnest add lifecycle`.
func builtinLifecycleSource(name, lang string) (string, bool) {
	switch strings.ReplaceAll(name, "-", "_") {
	case "models":
		return renderBackgroundModels(lang), true
	case agentir.FeatureSkillsImprovement:
		return renderSkillsImprovement(lang, defaultSkillsImprovement()), true
	default:
		return "", false
	}
}

// missingGoNotice explains why a new project will not compile yet when Go is not installed.
func missingGoNotice(lang string, profile scaffoldProfile) string {
	if _, extension := backgroundFileLanguage(lang); extension != ".go" || profile == scaffoldMinimalProfile {
		return ""
	}
	if _, err := exec.LookPath("go"); err == nil {
		return ""
	}
	return fmt.Sprintln("Go 1.22 or newer is not on PATH, and the files in lifecycle/ need it. Install Go, or start again with --lang py.")
}
