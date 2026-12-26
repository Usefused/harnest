// Compiles an agent with `pack: true` into a company CLI, which creates agents but cannot run the original.
package main

import (
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"io/fs"
	"os"
	"path/filepath"
	"sort"
	"strings"

	"github.com/spf13/cobra"

	"harnest.dev/harnest/engine"
	"harnest.dev/harnest/internal/agentir"
	"harnest.dev/harnest/internal/packagent"
	"harnest.dev/harnest/internal/packbinary"
	"harnest.dev/harnest/internal/studio"
)

type packCompileOptions struct {
	entrypoint, format, baseBinary string
}

// validate rejects flags that describe a runnable agent.
func (o packCompileOptions) validate() error {
	for flag, set := range map[string]bool{"--format": o.format != "", "--entrypoint": o.entrypoint != ""} {
		if set {
			return fmt.Errorf("%s cannot be used here: config.yaml has pack: true, so this agent compiles to a company CLI", flag)
		}
	}
	return nil
}

// finishPackAgent adds `pack: true` to a config.yaml that init has just written and explains the next steps.
func finishPackAgent(command *cobra.Command, directory string, profile scaffoldProfile) error {
	path := filepath.Join(directory, "config.yaml")
	data, err := os.ReadFile(path)
	if err != nil {
		return err
	}
	marked := strings.Replace(string(data), "kind: Agent\n", "kind: Agent\npack: true\n", 1)
	if err := os.WriteFile(path, []byte(marked), 0o644); err != nil {
		return err
	}
	if profile != scaffoldMinimalProfile {
		setup := filepath.Join(directory, packbinary.StudioDirectory, studio.SetupFile)
		if err := os.MkdirAll(filepath.Dir(setup), 0o755); err != nil {
			return err
		}
		if err := os.WriteFile(setup, []byte(starterStudioSetup), 0o644); err != nil {
			return err
		}
	}
	fmt.Fprintln(command.OutOrStdout(), "This agent is a pack: test it with `harnest serve`, then create the company CLI with `harnest compile AGENT_DIR --output ./dist/acme`.")
	return nil
}

// compilePackAgent checks that the agent builds, then writes a company CLI that contains its files.
func (a *application) compilePackAgent(command *cobra.Command, bundle engine.Bundle, output string, options packCompileOptions) error {
	if err := a.checkPackCompile(bundle, options); err != nil {
		return err
	}
	name, err := companyCLIName(bundle, output)
	if err != nil {
		return err
	}
	studioFiles, err := packStudioFiles(bundle)
	if err != nil {
		return err
	}
	// Teams cannot fix the original, so it must build before it is shipped to them.
	doc, err := a.compileOriginalAgent(command, bundle)
	if err != nil {
		return err
	}
	stage, err := os.MkdirTemp("", "harnest-pack-agent-*")
	if err != nil {
		return err
	}
	defer os.RemoveAll(stage)
	base, err := a.loadPackBaseBinary(command.Context(), options.baseBinary)
	if err != nil {
		return err
	}
	if err := stageOriginalGoApp(command.Context(), bundle, base, stage); err != nil {
		return err
	}
	if err := stageStudio(bundle, studioFiles, stage); err != nil {
		return err
	}
	if err := stagePackAgent(bundle, doc, stage, name); err != nil {
		return err
	}
	return a.writeCompanyCLI(command, output, base, stage)
}

// writeCompanyCLI stamps the staged payload onto a Harnest executable and prints what to do with it.
func (a *application) writeCompanyCLI(command *cobra.Command, output string, base []byte, stage string) error {
	target, manifest, err := a.stampPackBinary(command, filepath.Dir(output), base, stage)
	if err != nil {
		return err
	}
	fmt.Fprintf(command.OutOrStdout(), "Built company CLI %s from %s %s\nNext: share it with your teams. They create an agent with `%s init my-agent`.\n",
		target, manifest.Name, manifest.Version, manifest.Command)
	return nil
}

// checkPackCompile refuses CLIs, flags and agents that cannot produce a pack.
func (a *application) checkPackCompile(bundle engine.Bundle, options packCompileOptions) error {
	// A company CLI only creates agents. Packs come from standard harnest.
	if a.embeddedPack != nil {
		return fmt.Errorf("%s cannot build packs; use harnest", a.cliName())
	}
	if err := options.validate(); err != nil {
		return err
	}
	origin, err := packagent.ReadOrigin(bundle.ProjectDir)
	if err != nil {
		return err
	}
	if origin != nil {
		return fmt.Errorf("an agent made from a pack cannot become one; remove pack: true from config.yaml or start from a new agent")
	}
	return nil
}

// companyCLIName takes the command name from the output file and checks that the file can be written there.
func companyCLIName(bundle engine.Bundle, output string) (string, error) {
	name := strings.TrimSuffix(filepath.Base(output), ".exe")
	if !scaffoldNamePattern.MatchString(name) || name == "harnest" {
		return "", fmt.Errorf("the company CLI is named after --output, so %q must be a lowercase command name, such as ./dist/acme", name)
	}
	if isDirectory(output) {
		return "", fmt.Errorf("--output %s is a folder; name the company CLI file, such as %s", output, filepath.Join(output, "acme"))
	}
	return name, validateAgentBuildOutput(bundle, output)
}

// compileOriginalAgent builds the original in a temporary folder and returns its definition.
func (a *application) compileOriginalAgent(command *cobra.Command, bundle engine.Bundle) (*agentir.Document, error) {
	artifact, cleanup, err := compiledArtifactDirectory("", bundle.Config.Metadata.Name, "harnest-pack-check-")
	if err != nil {
		return nil, err
	}
	defer cleanup()
	return a.compileNativeBundleDirectory(command, bundle, artifact, "")
}

// stagePackAgent adds the agent's files, its compiled definition and a manifest to the payload of a company CLI.
func stagePackAgent(bundle engine.Bundle, doc *agentir.Document, stage, commandName string) error {
	agentDir := filepath.Join(stage, packbinary.AgentDirectory)
	// Hidden files, such as .env and local data in .harnest, stay on the author's computer.
	if err := copyTreeFiltered(bundle.Directory, agentDir, "", false); err != nil {
		return err
	}
	// Studio reads its own copy. Left out here, new screens do not ask teams to upgrade their agents.
	if fileExists(filepath.Join(agentDir, packbinary.StudioDirectory, studio.SetupFile)) {
		if err := os.RemoveAll(filepath.Join(agentDir, packbinary.StudioDirectory)); err != nil {
			return err
		}
	}
	agentDigest, err := computeDirDigest(agentDir)
	if err != nil {
		return err
	}
	if err := writeIRFile(doc, filepath.Join(stage, packbinary.OriginalIRFile)); err != nil {
		return err
	}
	digest, err := computeDirDigest(stage)
	if err != nil {
		return err
	}
	manifest, err := json.MarshalIndent(packbinary.Manifest{
		Format: packbinary.Format, Name: bundle.Config.Metadata.Name, Version: bundle.Card.Version,
		Title: packTitle(bundle.Config.Metadata.DisplayName, bundle.Config.Metadata.Name), Description: bundle.Card.Description, Command: commandName, Digest: digest, AgentDigest: agentDigest,
	}, "", "  ")
	if err != nil {
		return err
	}
	return os.WriteFile(filepath.Join(stage, packbinary.ManifestFile), append(manifest, '\n'), 0o600)
}

// computeDirDigest returns a deterministic SHA-256 hex digest over all regular files inside dir.
func computeDirDigest(dir string) (string, error) {
	var paths []string
	err := filepath.WalkDir(dir, func(path string, entry fs.DirEntry, walkErr error) error {
		if walkErr != nil {
			return walkErr
		}
		// Hash only regular files so directory timestamps do not drift the digest.
		if !entry.Type().IsRegular() {
			return nil
		}
		rel, err := filepath.Rel(dir, path)
		if err != nil {
			return err
		}
		paths = append(paths, filepath.ToSlash(rel))
		return nil
	})
	if err != nil {
		return "", err
	}
	sort.Strings(paths)
	h := sha256.New()
	for _, rel := range paths {
		data, err := os.ReadFile(filepath.Join(dir, filepath.FromSlash(rel)))
		if err != nil {
			return "", err
		}
		_, _ = h.Write([]byte(rel))
		_, _ = h.Write([]byte{0})
		_, _ = h.Write(data)
		_, _ = h.Write([]byte{0})
	}
	return hex.EncodeToString(h.Sum(nil)), nil
}
