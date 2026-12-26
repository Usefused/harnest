// Writes the default lifecycle files: background models, memory, compaction, online evals and learned skills.
package main

import (
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"slices"
	"strings"

	"github.com/spf13/cobra"
	"harnest.dev/harnest/engine"
	"harnest.dev/harnest/internal/agentir"
	"harnest.dev/harnest/internal/unitscaffold"
)

// lifecycleDefaults names the lifecycle files that `harnest init` writes. Each file switches one feature on.
var lifecycleDefaults = []string{"models", "memory", "compaction", "evals_improvement", "skills_improvement"}

// lifecycleDefaultEnvironment connects the background models. An empty name keeps a model off.
const lifecycleDefaultEnvironment = `    # Optional: writes memory, summaries and skill drafts. Off until both values are set.
    SMALL_MODEL: ""
    SMALL_MODEL_BASE_URL: ""
    # Optional: scores finished runs and compares workflows. Off until both values are set.
    # Harnest never guesses an address, so conversations go only where you point them.
    DECISION_MODEL: ""
    DECISION_MODEL_BASE_URL: ""
    # Set the keys in your shell or secret store, never in this file.
    SMALL_MODEL_API_KEY: ""
    DECISION_MODEL_API_KEY: ""
`

// starterGitignore keeps user data and secrets out of version control. Teammates get the SDK in
// .harnest/ back with `harnest units sync`, and compiling does not need it.
const starterGitignore = `# Local data, such as conversations, and the generated SDK
.harnest/
.env
node_modules/
__pycache__/
`

// lifecycleDefaultStorage keeps scores and learned skills across restarts. Memory belongs to the project's own store.
const lifecycleDefaultStorage = `  storage:
    evals:
      kind: sqlite
    skills:
      kind: sqlite
`

// lifecycleDefaultLanguage returns the language of the default files. Go is the standard.
func lifecycleDefaultLanguage(lang string) string {
	if lang == "" {
		return "go"
	}
	return lang
}

// renderLifecycleDefault returns the source of one default file.
func renderLifecycleDefault(name, language string) string {
	if name == agentir.FeatureSkillsImprovement {
		return renderSkillsImprovement(language, skillsImprovementOptions{Runs: agentir.DefaultSkillRuns})
	}
	return unitscaffold.Render("lifecycle/"+name+lifecycleTemplateSuffix(language), map[string]any{})
}

// skillsImprovementOptions fills in lifecycle/skills_improvement.
type skillsImprovementOptions struct {
	Runs int
	// SameTools groups runs by tool order, which needs no decision model.
	SameTools      bool
	RequireOutcome bool
	// Approval is empty for the default, a person's approval.
	Approval string
	// Scope is empty for the default, sharing skills with everyone.
	Scope string
}

// renderSkillsImprovement returns the source of lifecycle/skills_improvement.
func renderSkillsImprovement(language string, opts skillsImprovementOptions) string {
	if opts.Scope == "" {
		opts.Scope = agentir.ScopeAgent
	}
	return unitscaffold.Render("lifecycle/skills_improvement"+lifecycleTemplateSuffix(language), map[string]any{
		"Runs": opts.Runs, "SameTools": opts.SameTools, "RequireOutcome": opts.RequireOutcome, "Approval": opts.Approval, "Scope": opts.Scope,
	})
}

// lifecycleTemplateSuffix maps a language to the ending of its templates.
func lifecycleTemplateSuffix(language string) string {
	switch language {
	case "python":
		return ".py.tmpl"
	case "ts", "js":
		return ".js.tmpl"
	default:
		return ".go.tmpl"
	}
}

// lifecycleExtension maps a language to the extension of its lifecycle files.
func lifecycleExtension(language string) string {
	switch language {
	case "python":
		return ".py"
	case "ts", "js":
		return "." + language
	default:
		return ".go"
	}
}

// addLifecycleDefaults adds every default file, and the Go module that Go files need.
func addLifecycleDefaults(files map[string]string, name, lang string) {
	language := lifecycleDefaultLanguage(lang)
	for _, feature := range lifecycleDefaults {
		files["lifecycle/"+feature+lifecycleExtension(language)] = renderLifecycleDefault(feature, language)
	}
	// A project without agent.go has no module yet.
	if _, exists := files["go.mod"]; language == "go" && !exists {
		files["go.mod"] = unitscaffold.Render("add/go.mod.tmpl", map[string]any{"Module": packageName(name)})
	}
}

// lifecycleDefaultNext explains how to switch on a default file that was added again.
func lifecycleDefaultNext(project, name, language string) string {
	if name == "models" {
		return "set SMALL_MODEL and DECISION_MODEL, each with its _BASE_URL and _API_KEY; a model stays off until it has a name and an address"
	}
	// Without the models file the project may connect its models elsewhere, so this is only a hint.
	if !hasLifecycleFile(project, "models") {
		return "connect the background models with `harnest add lifecycle models`; the feature stays off without one"
	}
	if name == agentir.FeatureMemory {
		return "say what a memory is in lifecycle/memory" + lifecycleExtension(language) + " and connect your own Save and Load; Harnest stores no memory itself"
	}
	storage := projectStorage(project)
	if name == agentir.FeatureEvalsImprovement && storage.Evals == nil {
		return "set spec.storage.evals.kind to sqlite in config.yaml, or scores are lost on every restart"
	}
	if name == agentir.FeatureSkillsImprovement && storage.Skills == nil && storage.Sessions == nil {
		return "set spec.storage.skills.kind to sqlite in config.yaml, or skill drafts are lost on every restart"
	}
	return "edit the steps in lifecycle/" + name + lifecycleExtension(language) + " and run `harnest test .`"
}

// keepUserDataOutOfGit adds a .gitignore to a project without one, because the default files store what users said in
// .harnest/. A file that exists is the team's own, so Harnest only says what is missing.
func keepUserDataOutOfGit(out io.Writer, project string) error {
	path := filepath.Join(project, ".gitignore")
	current, err := os.ReadFile(path)
	if errors.Is(err, os.ErrNotExist) {
		if err := os.WriteFile(path, []byte(starterGitignore), 0o644); err != nil {
			return fmt.Errorf("write .gitignore: %w", err)
		}
		fmt.Fprintln(out, "Added .gitignore, so that stored conversations stay out of version control")
		return nil
	}
	if err != nil {
		return fmt.Errorf("read .gitignore: %w", err)
	}
	for _, line := range strings.Split(string(current), "\n") {
		if strings.Trim(strings.TrimSpace(line), "/*") == ".harnest" {
			return nil
		}
	}
	fmt.Fprintln(out, "Add .harnest/ to .gitignore: conversations are stored there")
	return nil
}

// hasLifecycleFile reports whether lifecycle/<name> exists in any language, since a project may mix them.
func hasLifecycleFile(project, name string) bool {
	for _, extension := range []string{".go", ".py", ".ts", ".js"} {
		if fileExists(filepath.Join(project, "lifecycle", name+extension)) {
			return true
		}
	}
	return false
}

// projectStorage returns the storage that a project configures.
func projectStorage(project string) engine.StorageSettings {
	bundle, err := engine.LoadBundle(project)
	// The file was just added to a valid project, so a failure here only costs a hint.
	if err != nil || bundle.Config.Spec.Storage == nil {
		return engine.StorageSettings{}
	}
	return *bundle.Config.Spec.Storage
}

// isLifecycleDefault reports whether name is one of the files that init writes.
func isLifecycleDefault(name string) bool {
	return slices.Contains(lifecycleDefaults, name)
}

// warnWithoutGo explains before the first build that Go files need the Go toolchain.
func (a *application) warnWithoutGo(command *cobra.Command, lang string, profile scaffoldProfile) {
	// Only a config-only project without lifecycle files, or another language, works without Go.
	if lang != "go" && (lang != "" || profile == scaffoldMinimalProfile) {
		return
	}
	if _, err := a.system.lookPath("go"); err == nil {
		return
	}
	fmt.Fprintln(command.ErrOrStderr(),
		"Warning: this project contains Go code, and Go was not found on PATH. Install Go 1.22 or newer, "+
			"or start again with --lang py for Python files, or with --minimal for a project without code.")
}
