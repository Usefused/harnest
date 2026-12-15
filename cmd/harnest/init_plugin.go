// harnest init for plugin frameworks: shared scaffold, package install, then the plugin's own starter files.

package main

import (
	"bytes"
	"encoding/json"
	"fmt"
	"os"
	"path/filepath"
	"strings"

	"github.com/spf13/cobra"
	"harnest.dev/harnest/internal/agentscaffold"
	"harnest.dev/harnest/internal/frameworks"
)

// initPluginFramework scaffolds an agent for a plugin framework. A plugin's
// starter files ship in its package, which only its environment can import, so
// init writes Harnest's shared files and a config.yaml naming the framework and
// package, syncs the runtime environment (installing the package and recording
// its metadata in harnest.lock), then adds the plugin's scaffold with the same
// profile rules defaults use. Any failure removes everything init created.
func (a *application) initPluginFramework(
	command *cobra.Command, absolute, name string, selection initSelection, profile scaffoldProfile,
) (returnErr error) {
	if err := frameworks.ValidateSelection(selection.framework, selection.frameworkPackage); err != nil {
		return fmt.Errorf("--framework and --framework-package: %w", err)
	}
	_, statErr := os.Lstat(absolute)
	existed := statErr == nil
	includeOptional := profile != scaffoldMinimalProfile
	initial := pluginScaffoldFiles(name, selection, profile, renderedFrameworkScaffold(nil))
	if err := writeNewScaffold(absolute, initial, includeOptional); err != nil {
		return err
	}
	defer func() {
		if returnErr != nil {
			removeFailedScaffold(absolute, existed)
		}
	}()
	final, err := a.pluginScaffoldAfterSync(command, absolute, name, selection, profile)
	if err != nil {
		return err
	}
	if err := applyScaffoldUpdate(absolute, initial, final); err != nil {
		return err
	}
	fmt.Fprintf(
		command.OutOrStdout(),
		"Initialized %s %s agent %s in %s\nBefore the first model call, set OPENAI_BASE_URL and OPENAI_MODEL in your shell or config.yaml.\n",
		profile, selection.framework, name, absolute,
	)
	return nil
}

// pluginScaffoldAfterSync installs the plugin into the new agent's environment
// and returns the complete scaffold including the plugin's starter files.
func (a *application) pluginScaffoldAfterSync(
	command *cobra.Command, absolute, name string, selection initSelection, profile scaffoldProfile,
) (map[string]string, error) {
	raw, err := a.loadPluginScaffold(command, absolute, selection.framework)
	if err != nil {
		return nil, err
	}
	rendered, err := renderPluginScaffold(raw, agentscaffold.Identifier(name))
	if err != nil {
		return nil, err
	}
	// Advanced mode hands agent.py to the framework; without the plugin's own
	// file the shared managed agent.py would silently be the wrong kind.
	if _, ok := rendered["advanced"]["agent.py"]; selection.mode == "advanced" && !ok {
		return nil, fmt.Errorf("plugin framework %s ships no advanced scaffold (scaffold/advanced/agent.py); use --mode managed", selection.framework)
	}
	return pluginScaffoldFiles(name, selection, profile, renderedFrameworkScaffold(rendered)), nil
}

// pluginScaffoldFiles builds the scaffold for a plugin framework from the given
// starter/advanced source and records the plugin package in config.yaml.
func pluginScaffoldFiles(
	name string, selection initSelection, profile scaffoldProfile, source frameworkScaffoldSource,
) map[string]string {
	files := scaffoldFilesFromSource(name, selection.framework, selection.mode, profile, source)
	files["config.yaml"] = withFrameworkPackage(files["config.yaml"], selection.framework, selection.frameworkPackage)
	return files
}

// withFrameworkPackage adds spec.framework.package after the framework name.
// The requirement is written as a JSON string, which YAML reads verbatim, so
// characters such as ">" or "," never change its meaning.
func withFrameworkPackage(config, framework, pkg string) string {
	var encoded bytes.Buffer
	encoder := json.NewEncoder(&encoded)
	// Keep ">" and "<" readable; JSON's HTML escaping is irrelevant to YAML.
	encoder.SetEscapeHTML(false)
	_ = encoder.Encode(pkg)
	nameLine := "  framework:\n    name: " + framework + "\n"
	return strings.Replace(config, nameLine, nameLine+"    package: "+strings.TrimSpace(encoded.String())+"\n", 1)
}

// loadPluginScaffold syncs the agent's runtime environment, which installs the
// plugin package, then asks that environment for the plugin's raw scaffold files.
func (a *application) loadPluginScaffold(command *cobra.Command, directory, framework string) (map[string]string, error) {
	bundle, err := loadAgentBundle(directory)
	if err != nil {
		return nil, err
	}
	selection, err := a.syncAgentEnvironment(command, bundle, runtimeEnvironmentProfile, false)
	if err != nil {
		return nil, fmt.Errorf("install plugin framework %s: %w", framework, err)
	}
	defer pruneAgentEnvironments(bundle.Directory)
	process := a.system.commandContext(command.Context(), selection.Executable, "-m", "harnest.frameworks", "scaffold", framework)
	process.Dir = bundle.Directory
	var stdout bytes.Buffer
	process.Stdout, process.Stderr = &stdout, command.ErrOrStderr()
	if err := process.Run(); err != nil {
		return nil, fmt.Errorf("read the %s scaffold from its package: %w", framework, err)
	}
	var payload struct {
		Files map[string]string `json:"files"`
	}
	decoder := json.NewDecoder(&stdout)
	decoder.DisallowUnknownFields()
	if err := decoder.Decode(&payload); err != nil {
		return nil, fmt.Errorf("decode the %s scaffold: %w", framework, err)
	}
	return payload.Files, nil
}

// applyScaffoldUpdate turns the files written before the plugin was installed
// into the final scaffold: it writes new or changed files and removes files the
// final scaffold no longer has. Every path here was written by this init.
func applyScaffoldUpdate(root string, initial, final map[string]string) error {
	for relative, content := range final {
		if previous, ok := initial[relative]; ok && previous == content {
			continue
		}
		path := filepath.Join(root, filepath.FromSlash(relative))
		if err := os.MkdirAll(filepath.Dir(path), 0o755); err != nil {
			return fmt.Errorf("create scaffold directory %s: %w", filepath.Dir(path), err)
		}
		if err := os.WriteFile(path, []byte(content), 0o644); err != nil {
			return fmt.Errorf("write scaffold file %s: %w", path, err)
		}
	}
	for relative := range initial {
		if _, ok := final[relative]; !ok {
			if err := os.Remove(filepath.Join(root, filepath.FromSlash(relative))); err != nil {
				return fmt.Errorf("remove replaced scaffold file %s: %w", relative, err)
			}
		}
	}
	return nil
}

// removeFailedScaffold undoes a plugin init that failed after files were
// written. init only proceeds into an absent or empty directory, so removing
// the directory (or, if it already existed, everything inside it) removes only
// what init created, including the environment the sync built.
func removeFailedScaffold(directory string, existed bool) {
	if !existed {
		_ = os.RemoveAll(directory)
		return
	}
	entries, err := os.ReadDir(directory)
	if err != nil {
		return
	}
	for _, entry := range entries {
		_ = os.RemoveAll(filepath.Join(directory, entry.Name()))
	}
}
