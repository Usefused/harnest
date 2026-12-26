// Gives Harnest Studio the company screens and resources from the studio folder of a pack agent.
package main

import (
	"fmt"
	"os"
	"path/filepath"

	"github.com/spf13/cobra"
	"gopkg.in/yaml.v3"

	"harnest.dev/harnest/engine"
	"harnest.dev/harnest/internal/packagent"
	"harnest.dev/harnest/internal/packbinary"
	"harnest.dev/harnest/internal/studio"
)

// starterStudioSetup shows the parts of a setup. It changes nothing until its author removes the comments.
const starterStudioSetup = `# What teams see when they run Studio with your company CLI, for example ` + "`acme studio`" + `.
# Try it with ` + "`harnest studio`" + ` in this agent's folder. Restart Studio after a change.
# All files are relative to this folder. Remove the # from the parts you need.

# ui:
#   # List every file that the screens use.
#   assets: [welcome.html]
#   themes:
#     - id: brand
#       title: Our brand
#       tokens: {accent: "#76b7ff", accent-ink: "#081729"}
#   contributions:
#     # An isolated page that replaces the start page.
#     - id: welcome
#       title: Welcome
#       slot: welcome
#       mode: frame
#       entry: welcome.html
#       replaces: fused-studio/welcome

# # Ready-made files that teams can add to their agents from Studio.
# resources:
#   - id: tone
#     kind: agent-skill
#     title: Tone of voice
#     files: {skills/tone/SKILL.md: skills/tone.md}
#   # A template starts a new agent: this original, with these files added.
#   - id: retail
#     kind: template
#     title: Retail agent
#     files: {skills/returns/SKILL.md: skills/returns.md}
`

// studioSetup finds the setup for this CLI: the one inside a company CLI, or the one its author is working on.
func (a *application) studioSetup(command *cobra.Command, workspace string, trust bool) *studio.Setup {
	setup := authorStudioSetup(workspace)
	if pack := a.embeddedPack; pack != nil {
		// Teams already run code from this CLI, so its screens need no further permission.
		setup, trust = companyStudioSetup(pack), true
	}
	if setup == nil {
		return nil
	}
	setup.Trusted = trust
	contents, err := studio.InspectSetup(*setup)
	if err != nil {
		// The author needs Studio to fix the agent, so a mistake must not keep it closed.
		fmt.Fprintf(command.ErrOrStderr(), "Started without your company's screens and resources: %v\n", err)
		return nil
	}
	if contents == nil {
		return nil
	}
	if contents.NeedsTrust && !trust {
		fmt.Fprintf(command.ErrOrStderr(), "Some parts of studio/%s need your trust: JavaScript, stylesheets or AI builder settings. Start Studio with --trust-ui to use them.\n", studio.SetupFile)
	}
	return setup
}

// companyStudioSetup describes the setup inside a company CLI.
func companyStudioSetup(pack *packbinary.LoadedPack) *studio.Setup {
	manifest := pack.Manifest
	return &studio.Setup{Name: manifest.Name, Version: manifest.Version, Title: manifest.Title, Dir: pack.StudioDir()}
}

// authorStudioSetup describes the setup of the pack agent in the workspace, or returns nil for anything else.
func authorStudioSetup(workspace string) *studio.Setup {
	var config struct {
		Pack     bool `yaml:"pack"`
		Metadata struct {
			Name        string `yaml:"name"`
			DisplayName string `yaml:"displayName"`
		} `yaml:"metadata"`
	}
	var card struct {
		Version string `yaml:"version"`
	}
	// Studio must also open an agent that does not load, so this reads only what it needs.
	if !readYAMLFile(filepath.Join(workspace, "config.yaml"), &config) || !config.Pack {
		return nil
	}
	_ = readYAMLFile(filepath.Join(workspace, "agent-card.yaml"), &card)
	return &studio.Setup{
		Name: config.Metadata.Name, Version: card.Version, Title: packTitle(config.Metadata.DisplayName, config.Metadata.Name),
		Dir: filepath.Join(workspace, packbinary.StudioDirectory),
	}
}

// readYAMLFile reports whether the file could be read into target.
func readYAMLFile(path string, target any) bool {
	data, err := os.ReadFile(path)
	return err == nil && yaml.Unmarshal(data, target) == nil
}

// packTitle prefers the name that people read.
func packTitle(displayName, name string) string {
	if displayName != "" {
		return displayName
	}
	return name
}

// packStudioFiles checks the setup and lists the files that a company CLI needs. The list is empty without a setup.
func packStudioFiles(bundle engine.Bundle) ([]string, error) {
	contents, err := studio.InspectSetup(studio.Setup{
		Name: bundle.Config.Metadata.Name, Dir: filepath.Join(bundle.ProjectDir, packbinary.StudioDirectory),
	})
	if err != nil || contents == nil {
		return nil, err
	}
	return contents.Files, nil
}

// stageStudio copies only declared files, because the folder may also hold sources and installed packages.
func stageStudio(bundle engine.Bundle, files []string, stage string) error {
	// The copy inside the original goes, so that new screens do not ask teams to upgrade their agents.
	inAgent := filepath.Join(stage, packbinary.AgentDirectory, packbinary.StudioDirectory)
	if fileExists(filepath.Join(inAgent, studio.SetupFile)) {
		if err := os.RemoveAll(inAgent); err != nil {
			return err
		}
	}
	for _, file := range files {
		data, err := os.ReadFile(filepath.Join(bundle.ProjectDir, packbinary.StudioDirectory, filepath.FromSlash(file)))
		if err != nil {
			return err
		}
		target := filepath.Join(stage, packbinary.StudioDirectory, filepath.FromSlash(file))
		if err := os.MkdirAll(filepath.Dir(target), 0o755); err != nil {
			return err
		}
		if err := os.WriteFile(target, data, 0o644); err != nil {
			return err
		}
	}
	return nil
}

// checkStudioResources adds every template and resource to a new agent and combines it with the staged original.
func checkStudioResources(pack *packbinary.LoadedPack) error {
	start := func(directory, name string) error { return writeAgentFromPack(pack, directory, name) }
	return studio.CheckResources(*companyStudioSetup(pack), start, func(directory string) error {
		combined, err := os.MkdirTemp("", "harnest-studio-check-*")
		if err != nil {
			return err
		}
		defer os.RemoveAll(combined)
		err = packagent.Compose(packagent.Options{
			Pack: originOf(pack.Manifest).Label(), Base: pack.AgentDir(), Project: directory, Dest: combined,
		})
		if err != nil {
			return err
		}
		// Without the lock the complete agent loads here, which finds settings that are not valid.
		if err := os.Remove(filepath.Join(combined, packagent.LockFile)); err != nil {
			return err
		}
		_, err = loadAgentBundle(combined)
		return err
	})
}

// studioAgentStarter lets Studio start agents from the original. Standard Harnest has none.
func (a *application) studioAgentStarter() func(directory, name string) error {
	if a.embeddedPack == nil {
		return nil
	}
	return func(directory, name string) error { return writeAgentFromPack(a.embeddedPack, directory, name) }
}
