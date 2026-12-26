// Creates, loads, shows and upgrades the agents that teams make with a company CLI.
package main

import (
	"crypto/sha256"
	"encoding/hex"
	"fmt"
	"io/fs"
	"os"
	"path/filepath"
	"strings"
	"sync"

	"github.com/spf13/cobra"
	"gopkg.in/yaml.v3"

	"harnest.dev/harnest/engine"
	"harnest.dev/harnest/internal/agentir"
	"harnest.dev/harnest/internal/agentscaffold"
	"harnest.dev/harnest/internal/packagent"
	"harnest.dev/harnest/internal/packbinary"
	"harnest.dev/harnest/internal/packengine"
)

// combinedAgents holds complete agents for the life of this process, because their content must not reach the team's folder.
var combinedAgents struct {
	sync.Mutex
	root string
}

// removeCombinedAgents deletes the temporary copies before the process ends.
func removeCombinedAgents() {
	combinedAgents.Lock()
	defer combinedAgents.Unlock()
	if combinedAgents.root != "" {
		_ = os.RemoveAll(combinedAgents.root)
		combinedAgents.root = ""
	}
}

// agentPack returns the original agent inside this CLI, or nil in standard harnest and in CLIs built from a pack.yaml.
func (a *application) agentPack() *packbinary.LoadedPack {
	if a.embeddedPack != nil && a.embeddedPack.Manifest.Agent {
		return a.embeddedPack
	}
	return nil
}

// packLabel names a pack in messages.
func packLabel(name, version string) string {
	return strings.TrimSpace(name + " " + version)
}

// lockedAgentPack returns the pack that an agent was made from. Only those packs have a digest in the lock.
func lockedAgentPack(lock *packengine.LockFile) (string, packengine.PackLockEntry, bool) {
	for name, entry := range lock.Packs {
		if entry.Digest != "" {
			return name, entry, true
		}
	}
	return "", packengine.PackLockEntry{}, false
}

// resolveAgentSource gives every command the complete agent when project was made from a pack.
func (a *application) resolveAgentSource(project string) (string, error) {
	combinedAgents.Lock()
	complete := combinedAgents.root != "" && pathWithinDirectory(combinedAgents.root, project)
	combinedAgents.Unlock()
	if complete {
		return project, nil
	}
	lock, err := packengine.ReadLock(project)
	if err != nil {
		return "", err
	}
	name, entry, found := lockedAgentPack(lock)
	if !found {
		return project, nil
	}
	if err := a.matchAgentPack(name, entry); err != nil {
		return "", err
	}
	if entry.Digest != a.agentPack().Manifest.AgentDigest {
		current := a.agentPack().Manifest
		contains := packLabel(current.Name, current.Version)
		// The author changed the original without raising its version.
		if current.Version == entry.Version {
			contains = "changed content under the same version"
		}
		return "", fmt.Errorf("this agent uses %s, but this %s contains %s; run `%s upgrade` in the agent folder to move to it",
			packLabel(name, entry.Version), a.cliName(), contains, a.cliName())
	}
	return a.combineAgent(project)
}

// matchAgentPack requires the CLI that contains the pack an agent was made from.
func (a *application) matchAgentPack(name string, entry packengine.PackLockEntry) error {
	pack := a.agentPack()
	if pack != nil && pack.Manifest.Name == name {
		return nil
	}
	return fmt.Errorf("this agent is made from pack %s; use the %s command instead of %s", packLabel(name, entry.Version), entry.Command, a.cliName())
}

// combineAgent writes the complete agent to a temporary folder, or reuses it while neither side has changed.
func (a *application) combineAgent(project string) (string, error) {
	manifest := a.agentPack().Manifest
	digest, err := engine.BundleDigest(project)
	if err != nil {
		return "", err
	}
	combinedAgents.Lock()
	defer combinedAgents.Unlock()
	if combinedAgents.root == "" {
		root, err := os.MkdirTemp("", "harnest-agent-*")
		if err != nil {
			return "", err
		}
		combinedAgents.root = evalSymlinksOrAbs(root)
	}
	key := sha256.Sum256([]byte(project + "\x00" + manifest.AgentDigest + "\x00" + digest))
	target := filepath.Join(combinedAgents.root, hex.EncodeToString(key[:8]))
	if isDirectory(target) {
		return target, nil
	}
	staged, err := os.MkdirTemp(combinedAgents.root, "new-*")
	if err != nil {
		return "", err
	}
	err = packagent.Compose(packagent.Options{
		Pack: packLabel(manifest.Name, manifest.Version), Base: a.embeddedPack.AgentDir(), Project: project, Dest: staged,
	})
	if err != nil {
		_ = os.RemoveAll(staged)
		return "", err
	}
	linkInstalledPackages(project, staged)
	return target, os.Rename(staged, target)
}

// verifyOriginal refuses a build in which any part of the original was replaced, even from a file with another name.
func (a *application) verifyOriginal(bundle engine.Bundle, doc *agentir.Document) error {
	pack := a.agentPack()
	// Only an agent made from a pack is loaded from a combined copy.
	if pack == nil || bundle.ProjectDir == bundle.Directory {
		return nil
	}
	original, err := pack.OriginalIR()
	if err != nil {
		return err
	}
	return packagent.Verify(packLabel(pack.Manifest.Name, pack.Manifest.Version), original, doc)
}

// linkInstalledPackages lets the complete agent use the packages installed in the team's folder.
func linkInstalledPackages(project, combined string) {
	modules := filepath.Join(project, "node_modules")
	if isDirectory(modules) {
		// Without permission to create links, as on some Windows computers, a global esbuild still works.
		_ = os.Symlink(modules, filepath.Join(combined, "node_modules"))
	}
	if os.Getenv("HARNEST_PYTHON") != "" {
		return
	}
	for _, python := range []string{filepath.Join("bin", "python"), filepath.Join("Scripts", "python.exe")} {
		if path := filepath.Join(project, ".venv", python); fileExists(path) {
			_ = os.Setenv("HARNEST_PYTHON", path)
			return
		}
	}
}

// newAgentPackInitCommand replaces the standard init, because the original already decides language and content.
func (a *application) newAgentPackInitCommand() *cobra.Command {
	manifest := a.agentPack().Manifest
	return &cobra.Command{
		Use:   "init DIRECTORY",
		Short: fmt.Sprintf("Create an agent from %s", packLabel(manifest.Name, manifest.Version)),
		Args:  cobra.ExactArgs(1),
		RunE: func(command *cobra.Command, arguments []string) error {
			directory, err := filepath.Abs(arguments[0])
			if err != nil {
				return err
			}
			name, err := deploymentName(filepath.Base(directory))
			if err != nil {
				return err
			}
			if err := a.createAgentFromPack(directory, name); err != nil {
				return err
			}
			out := command.OutOrStdout()
			fmt.Fprintf(out, "Created agent %s from %s in %s\n", name, packLabel(manifest.Name, manifest.Version), directory)
			fmt.Fprintf(out, "The original stays inside %s. Add your own tools, skills and subagents to this folder.\n", a.cliName())
			fmt.Fprintf(out, "Next: %s serve %s\n", a.cliName(), arguments[0])
			// The original's Go files are built on this computer.
			if _, err := a.system.lookPath("go"); err != nil && hasNativeGoApp(a.embeddedPack.AgentDir()) {
				fmt.Fprintf(command.ErrOrStderr(), "Warning: %s contains Go code, and Go was not found on PATH. Install Go 1.22 or newer.\n", manifest.Name)
			}
			return nil
		},
	}
}

// createAgentFromPack writes the team's own files and checks that the result loads.
func (a *application) createAgentFromPack(directory, name string) error {
	pack := a.agentPack()
	card, err := renameAgentCard(filepath.Join(pack.AgentDir(), "agent-card.yaml"), name)
	if err != nil {
		return err
	}
	lock := &packengine.LockFile{Packs: map[string]packengine.PackLockEntry{pack.Manifest.Name: agentPackLockEntry(pack.Manifest)}}
	lockData, err := packengine.MarshalLock(lock)
	if err != nil {
		return err
	}
	files := map[string]string{
		"config.yaml":           renderAgentFromPackConfig(name, pack.Manifest.Name),
		"agent-card.yaml":       card,
		".gitignore":            starterGitignore,
		packengine.LockFilename: string(lockData),
	}
	// Teams install the original's packages themselves, so they need its package lists.
	for _, file := range packagent.DependencyFiles() {
		if data, err := os.ReadFile(filepath.Join(pack.AgentDir(), file)); err == nil {
			files[file] = string(data)
		}
	}
	if err := writeNewScaffold(directory, files, false); err != nil {
		return err
	}
	_, err = loadAgentBundle(directory)
	return err
}

// agentPackLockEntry pins an agent to the exact content of the pack it was made from.
func agentPackLockEntry(manifest packbinary.Manifest) packengine.PackLockEntry {
	return packengine.PackLockEntry{Version: manifest.Version, Command: manifest.Command, Digest: manifest.AgentDigest}
}

// renderAgentFromPackConfig writes only what belongs to the team.
func renderAgentFromPackConfig(name, pack string) string {
	return fmt.Sprintf(`apiVersion: harnest.dev/v1alpha1
kind: Agent
metadata:
  name: %s
  displayName: %s
# The other settings come from %s. Add the ones that it leaves empty here.
spec: {}
`, name, agentscaffold.Title(name), pack)
}

// renameAgentCard starts the team's public card from the original's.
func renameAgentCard(path, name string) (string, error) {
	data, err := os.ReadFile(path)
	if err != nil {
		return "", err
	}
	var card yaml.Node
	if err := yaml.Unmarshal(data, &card); err != nil {
		return "", fmt.Errorf("parse agent-card.yaml of the pack: %w", err)
	}
	// The pack was validated when it was compiled, so the card is a mapping with a name.
	for i := 0; i+1 < len(card.Content[0].Content); i += 2 {
		if card.Content[0].Content[i].Value == "name" {
			card.Content[0].Content[i+1] = &yaml.Node{Kind: yaml.ScalarNode, Tag: "!!str", Value: name}
		}
	}
	encoded, err := yaml.Marshal(&card)
	return string(encoded), err
}

// upgradeAgentPack moves an agent to the pack inside this CLI. It reports false for agents without such a pack.
func (a *application) upgradeAgentPack(command *cobra.Command, directory string, dryRun bool) (bool, error) {
	lock, err := packengine.ReadLock(directory)
	if err != nil {
		return false, err
	}
	name, entry, found := lockedAgentPack(lock)
	if !found {
		return false, nil
	}
	if err := a.matchAgentPack(name, entry); err != nil {
		return true, err
	}
	manifest := a.agentPack().Manifest
	from, to := packLabel(name, entry.Version), packLabel(manifest.Name, manifest.Version)
	if entry.Digest == manifest.AgentDigest {
		fmt.Fprintf(command.OutOrStdout(), "This agent already uses %s\n", to)
		return true, nil
	}
	// The new version may contain a tool that the team also added. Find that before changing the lock.
	combined, err := a.combineAgent(evalSymlinksOrAbs(directory))
	if err != nil {
		return true, err
	}
	if _, err := loadAgentBundle(combined); err != nil {
		return true, err
	}
	if dryRun {
		fmt.Fprintf(command.OutOrStdout(), "Would upgrade this agent from %s to %s\n", from, to)
		return true, nil
	}
	lock.Packs[name] = agentPackLockEntry(manifest)
	if err := packengine.WriteLock(directory, lock); err != nil {
		return true, err
	}
	fmt.Fprintf(command.OutOrStdout(), "Upgraded this agent from %s to %s\n", from, to)
	return true, nil
}

// newShowCommand lets a team read the original that their agent runs, since it is not in their folder.
func (a *application) newShowCommand() *cobra.Command {
	return &cobra.Command{
		Use:   "show [AGENT_DIR] [FILE]",
		Short: "List the files of the complete agent and where each comes from, or print one",
		Args:  cobra.MaximumNArgs(2),
		RunE: func(command *cobra.Command, arguments []string) error {
			directory := "."
			if len(arguments) > 0 {
				directory = arguments[0]
			}
			bundle, err := loadAgentBundle(directory)
			if err != nil {
				return err
			}
			if len(arguments) == 2 {
				return printAgentFile(command, bundle.Directory, arguments[1])
			}
			return a.listAgentFiles(command, bundle)
		},
	}
}

// printAgentFile prints one file of the complete agent.
func printAgentFile(command *cobra.Command, root, name string) error {
	path := filepath.Join(root, filepath.FromSlash(name))
	if !pathWithinDirectory(root, path) {
		return fmt.Errorf("%s is outside the agent", name)
	}
	data, err := os.ReadFile(path)
	if os.IsNotExist(err) {
		return fmt.Errorf("the agent has no file %s", name)
	}
	if err != nil {
		return err
	}
	_, err = command.OutOrStdout().Write(data)
	return err
}

// listAgentFiles marks each file as coming from the pack, the team, or both.
func (a *application) listAgentFiles(command *cobra.Command, bundle engine.Bundle) error {
	pack := a.agentPack()
	return filepath.WalkDir(bundle.Directory, func(path string, entry fs.DirEntry, err error) error {
		if err != nil || !entry.Type().IsRegular() {
			return err
		}
		rel, err := filepath.Rel(bundle.Directory, path)
		if err != nil {
			return err
		}
		origin := bundle.Config.Metadata.Name
		inProject := fileExists(filepath.Join(bundle.ProjectDir, rel))
		if fileExists(filepath.Join(pack.AgentDir(), rel)) {
			origin = pack.Manifest.Name
			// config.yaml and go.mod combine both sides.
			if inProject {
				origin += " + " + bundle.Config.Metadata.Name
			}
		}
		_, err = fmt.Fprintf(command.OutOrStdout(), "%-32s %s\n", origin, filepath.ToSlash(rel))
		return err
	})
}
