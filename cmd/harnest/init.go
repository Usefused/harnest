// `harnest init`: creates a native Harnest loop agent (zero-code YAML/Markdown or --lang go).
package main

import (
	"fmt"
	"os"
	"path/filepath"
	"regexp"
	"sort"
	"strings"

	"github.com/spf13/cobra"

	"harnest.dev/harnest/internal/frameworks"
	"harnest.dev/harnest/internal/governance"
	"harnest.dev/harnest/internal/packengine"
)

var scaffoldNamePattern = regexp.MustCompile(`^[a-z][a-z0-9-]{0,62}$`)

type scaffoldProfile string

const (
	scaffoldGuidedProfile  scaffoldProfile = "guided"
	scaffoldMinimalProfile scaffoldProfile = "minimal"
	scaffoldExampleProfile scaffoldProfile = "example"
)

// newInitCommand exposes guided, minimal, and example native Harnest scaffold profiles with optional packs.
func (a *application) newInitCommand() *cobra.Command {
	var framework string
	var language string
	var example bool
	var minimal bool
	var pack bool
	var rawOptions []string
	var dryRun bool
	command := &cobra.Command{
		Use:   "init [directory]",
		Short: "Create a native Harnest loop agent",
		Args:  cobra.MaximumNArgs(1),
		RunE: func(command *cobra.Command, arguments []string) error {
			return a.runInitWithPacks(command, arguments, framework, language, example, minimal, pack, rawOptions, dryRun)
		},
	}
	command.Flags().StringVar(&framework, "framework", frameworks.LoopName, "agent runtime engine (built-in: "+frameworks.LoopName+")")
	command.Flags().StringVar(&language, "lang", "", "language of the agent and its lifecycle files: go, python, or ts (omit for config.yaml + instructions.md with Go lifecycle files)")
	command.Flags().BoolVar(&example, "example", false, "include starter skills, plugin, evalset, and _example snippets")
	command.Flags().BoolVar(&minimal, "minimal", false, "create only files required to validate and run the agent")
	// Company CLIs never create packs.
	if a.embeddedPack == nil {
		command.Flags().BoolVar(&pack, "pack", false, "create an agent that other agents are made from; compiling it gives a company CLI")
	}
	command.Flags().StringArrayVar(&rawOptions, "option", nil, "pack option in key=value form (repeatable)")
	command.Flags().BoolVar(&dryRun, "dry-run", false, "preview pack changes without writing files")
	command.MarkFlagsMutuallyExclusive("example", "minimal")
	return command
}

// initDirectory defaults omitted init destination arguments to the current directory.
func initDirectory(arguments []string) string {
	// Default to cwd when no directory argument was provided.
	if len(arguments) == 0 {
		return "."
	}
	return arguments[0]
}

// runInit validates the target directory, framework, and starter language before writing files.
func (a *application) runInit(
	command *cobra.Command, arguments []string, framework, language string, example, minimal bool,
) error {
	return a.runInitWithPacks(command, arguments, framework, language, example, minimal, false, nil, false)
}

// runInitWithPacks scaffolds a native agent and applies any active pack.go Initialize plans.
func (a *application) runInitWithPacks(
	command *cobra.Command,
	arguments []string,
	framework, language string,
	example, minimal bool,
	pack bool,
	rawOptions []string,
	dryRun bool,
) error {
	// Reject legacy Python frameworks with clear guidance pointing to the harnest-python branch.
	if err := frameworks.ValidateEngineSelection(strings.TrimSpace(framework), ""); err != nil {
		return err
	}
	lang, err := validateInitLanguage(language)
	if err != nil {
		return err
	}
	opts, err := parsePackOptionFlags(rawOptions)
	if err != nil {
		return err
	}
	absolute, err := filepath.Abs(initDirectory(arguments))
	if err != nil {
		return fmt.Errorf("resolve scaffold directory: %w", err)
	}
	name, err := deploymentName(filepath.Base(filepath.Clean(absolute)))
	if err != nil {
		return err
	}
	profile := scaffoldProfileForFlags(minimal, example)
	activePacks := a.prependEmbeddedPack(nil)
	if dryRun {
		return previewInitWithPacks(command, name, lang, profile, activePacks, opts)
	}
	if err := createNativeStarterScaffoldWithLanguage(absolute, name, lang, profile); err != nil {
		return err
	}
	if err := applyInitPacks(command, absolute, name, activePacks, opts, false); err != nil {
		return err
	}
	fmt.Fprintf(
		command.OutOrStdout(),
		"Initialized native agent %s in %s\nBefore the first model call, set OPENAI_BASE_URL and OPENAI_MODEL in your shell or config.yaml.\n",
		name, absolute,
	)
	a.warnWithoutGo(command, lang, profile)
	if pack {
		return finishPackAgent(command, absolute)
	}
	return nil
}

// previewInitWithPacks stages initialization in a temporary folder so --dry-run never touches the target directory.
func previewInitWithPacks(
	command *cobra.Command, name, lang string, profile scaffoldProfile, packDirs []string, opts map[string]string,
) error {
	stage, err := os.MkdirTemp("", "harnest-init-dry-run-*")
	if err != nil {
		return err
	}
	defer os.RemoveAll(stage)
	if err := createNativeStarterScaffoldWithLanguage(stage, name, lang, profile); err != nil {
		return err
	}
	return applyInitPacks(command, stage, name, packDirs, opts, true)
}

// applyInitPacks executes Initialize hooks for every active pack containing pack.go and records governance-only packs.
func applyInitPacks(
	command *cobra.Command, targetDir, agentName string, packDirs []string, opts map[string]string, dryRun bool,
) error {
	for _, packDir := range packDirs {
		loaded, err := governance.LoadPack(packDir)
		if err != nil {
			return err
		}
		// A pack without pack.go has no files to add, but its rules must still follow the agent.
		if !packengine.HasPackGo(packDir) {
			if _, err := recordGovernancePack(command, targetDir, loaded, 0, nil, dryRun); err != nil {
				return err
			}
			continue
		}
		resp, err := packengine.PlanInit(command.Context(), packDir, packengine.PlanRequest{AgentName: agentName, Options: opts})
		if err != nil {
			return err
		}
		plan, err := packengine.ApplyOperations(targetDir, loaded.Manifest.Name, loaded.Manifest.Version, resp.SchemaVersion, opts, resp.Operations, dryRun)
		if err != nil {
			return err
		}
		printPackPlanSummary(command, loaded.Manifest.Name, 0, resp.SchemaVersion, plan, dryRun)
	}
	return nil
}

// validateInitLanguage normalizes --lang to empty (zero-code), "go", "python", or "ts".
func validateInitLanguage(language string) (string, error) {
	switch strings.ToLower(strings.TrimSpace(language)) {
	case "":
		return "", nil
	case "go":
		return "go", nil
	case "python", "py":
		return "python", nil
	case "ts", "typescript", "js", "javascript":
		return "ts", nil
	default:
		return "", fmt.Errorf("--lang must be go, python, or ts (or omitted for zero-code native agents), got %q", language)
	}
}

// scaffoldProfileForFlags converts mutually exclusive CLI flags into a scaffold profile.
func scaffoldProfileForFlags(minimal, example bool) scaffoldProfile {
	// Prefer minimal output when --minimal is requested.
	if minimal {
		return scaffoldMinimalProfile
	}
	// Include inert examples and starter assets when --example is requested.
	if example {
		return scaffoldExampleProfile
	}
	return scaffoldGuidedProfile
}

// deploymentName normalizes a directory base name into a valid lowercase kebab-case agent ID.
func deploymentName(base string) (string, error) {
	base = strings.ToLower(strings.TrimSpace(base))
	var builder strings.Builder
	lastHyphen := false
	for _, value := range base {
		// Preserve ASCII lowercase letters and digits verbatim.
		if value >= 'a' && value <= 'z' || value >= '0' && value <= '9' {
			builder.WriteRune(value)
			lastHyphen = false
			continue
		}
		// Collapse separator runs into single hyphens.
		if builder.Len() > 0 && !lastHyphen {
			builder.WriteByte('-')
			lastHyphen = true
		}
	}
	name := strings.Trim(builder.String(), "-")
	// Enforce DNS-label naming rules required by config.yaml metadata.name.
	if !scaffoldNamePattern.MatchString(name) {
		return "", fmt.Errorf(
			"directory name %q cannot form an agent name; use a kebab-case name beginning with a letter (maximum 63 characters)",
			base,
		)
	}
	return name, nil
}

// writeNewScaffold creates the destination directory (if needed) and writes every file atomically, refusing overwrites.
func writeNewScaffold(directory string, files map[string]string, includeOptional bool) error {
	if err := prepareScaffoldDirectory(directory); err != nil {
		return err
	}
	paths := make([]string, 0, len(files))
	for rel := range files {
		paths = append(paths, rel)
	}
	sort.Strings(paths)
	var created []string
	var createdDirs []string
	if includeOptional {
		for _, dir := range append([]string{"lib", "models", "tests/unit", "tests/smoke"}, managedResourceDirectories...) {
			full := filepath.Join(directory, filepath.FromSlash(dir))
			if err := os.MkdirAll(full, 0o755); err != nil {
				rollbackScaffold(created, createdDirs)
				return fmt.Errorf("create scaffold directory %s: %w", full, err)
			}
			createdDirs = append(createdDirs, full)
		}
	}
	for _, rel := range paths {
		target := filepath.Join(directory, filepath.FromSlash(rel))
		if err := os.MkdirAll(filepath.Dir(target), 0o755); err != nil {
			rollbackScaffold(created, createdDirs)
			return fmt.Errorf("create parent directory for %s: %w", rel, err)
		}
		if err := createScaffoldFile(target, files[rel]); err != nil {
			rollbackScaffold(created, createdDirs)
			return err
		}
		created = append(created, target)
	}
	return nil
}

// prepareScaffoldDirectory ensures directory exists and contains none of the target scaffold entries.
func prepareScaffoldDirectory(directory string) error {
	info, err := os.Stat(directory)
	// Create missing target directories automatically.
	if os.IsNotExist(err) {
		return os.MkdirAll(directory, 0o755)
	}
	if err != nil {
		return fmt.Errorf("inspect scaffold directory %s: %w", directory, err)
	}
	if !info.IsDir() {
		return fmt.Errorf("scaffold target %s is not a directory", directory)
	}
	entries, err := os.ReadDir(directory)
	if err != nil {
		return fmt.Errorf("read scaffold directory %s: %w", directory, err)
	}
	// Refuse initializing into a non-empty folder so existing user files are never clobbered.
	if len(entries) != 0 {
		return fmt.Errorf("scaffold directory %s is not empty", directory)
	}
	return nil
}

// createScaffoldFile writes contents exclusively so existing files are never overwritten.
func createScaffoldFile(path, contents string) error {
	file, err := os.OpenFile(path, os.O_CREATE|os.O_EXCL|os.O_WRONLY, 0o644)
	if err != nil {
		return fmt.Errorf("create %s: %w", path, err)
	}
	_, writeErr := file.WriteString(contents)
	closeErr := file.Close()
	if writeErr != nil {
		return fmt.Errorf("write %s: %w", path, writeErr)
	}
	if closeErr != nil {
		return fmt.Errorf("close %s: %w", path, closeErr)
	}
	return nil
}

// rollbackScaffold removes files and directories created before a scaffold write error.
func rollbackScaffold(files, dirs []string) {
	for i := len(files) - 1; i >= 0; i-- {
		_ = os.Remove(files[i])
	}
	for i := len(dirs) - 1; i >= 0; i-- {
		_ = os.Remove(dirs[i])
	}
}
