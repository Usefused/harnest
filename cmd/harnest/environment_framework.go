// Records the agent's framework version in harnest.lock and checks that the installed version matches.

package main

import (
	"fmt"
	"os"
	"path/filepath"
	"regexp"

	"github.com/spf13/cobra"
	"gopkg.in/yaml.v3"
	"harnest.dev/harnest/engine"
	"harnest.dev/harnest/internal/frameworks"
)

var lockedFrameworkVersion = regexp.MustCompile(`^[0-9][A-Za-z0-9.!+_-]*$`)

type projectFrameworkPin struct {
	Name         string                  `yaml:"name"`
	Distribution string                  `yaml:"distribution"`
	Version      string                  `yaml:"version"`
	Plugin       *projectFrameworkPlugin `yaml:"plugin"`
}

// projectFrameworkPlugin is what a plugin framework's adapter declared, which
// harnest.project_lock records because the CLI cannot read framework.json itself.
type projectFrameworkPlugin struct {
	DisplayName   string                    `yaml:"display_name"`
	Capabilities  []string                  `yaml:"capabilities"`
	DoctorModules []frameworks.DoctorModule `yaml:"doctor_modules"`
}

// lockedFrameworkRequirement constrains environment creation before any framework is installed.
func lockedFrameworkRequirement(bundle engine.Bundle) (string, error) {
	// Native Python authoring uses the SDK embedded in the current CLI release.
	if isNativeGoBundle(bundle) {
		return "", nil
	}
	pin, err := readProjectFrameworkPin(bundle.Directory)
	if err != nil || pin == nil || pin.Name != bundle.Config.Spec.Framework.Name {
		return "", err
	}
	return pin.Distribution + "==" + pin.Version, nil
}

// readProjectFrameworkPin reads and validates the framework pin of an agent's
// harnest.lock; a missing lock or a lock without a pin yields nil.
func readProjectFrameworkPin(directory string) (*projectFrameworkPin, error) {
	path := filepath.Join(directory, "harnest.lock")
	info, err := os.Lstat(path)
	if os.IsNotExist(err) {
		return nil, nil
	}
	if err != nil {
		return nil, err
	}
	if !info.Mode().IsRegular() || info.Size() > 65536 {
		return nil, fmt.Errorf("harnest.lock must be a regular file of at most 64KiB")
	}
	data, err := os.ReadFile(path)
	if err != nil {
		return nil, err
	}
	return parseFrameworkPin(data)
}

// parseFrameworkRequirement permits an intentional framework switch but never an arbitrary package.
func parseFrameworkRequirement(data []byte, framework string) (string, error) {
	pin, err := parseFrameworkPin(data)
	if err != nil || pin == nil || pin.Name != framework {
		return "", err
	}
	return pin.Distribution + "==" + pin.Version, nil
}

// parseFrameworkPin decodes and validates the framework pin of a harnest.lock document.
func parseFrameworkPin(data []byte) (*projectFrameworkPin, error) {
	var lock struct {
		Framework *projectFrameworkPin `yaml:"framework"`
	}
	if err := yaml.Unmarshal(data, &lock); err != nil {
		return nil, fmt.Errorf("parse harnest.lock: %w", err)
	}
	pin := lock.Framework
	if pin != nil && !validFrameworkPin(*pin) {
		return nil, fmt.Errorf("invalid resolved framework in harnest.lock")
	}
	return pin, nil
}

// validFrameworkPin accepts a default framework only with its catalogue
// distribution and no plugin metadata. A plugin's distribution comes from its
// adapter's framework.json, which only Python can read; Python checked it when
// it wrote the lock.
func validFrameworkPin(pin projectFrameworkPin) bool {
	if !lockedFrameworkVersion.MatchString(pin.Version) {
		return false
	}
	if selected, known := frameworks.Lookup(pin.Name); known {
		return pin.Distribution == selected.Distribution && pin.Plugin == nil
	}
	if !frameworks.ValidPluginName(pin.Name) || !frameworks.ValidDistribution(pin.Distribution) {
		return false
	}
	return pin.Plugin == nil || validPluginMetadata(pin)
}

// validPluginMetadata checks recorded plugin metadata with the same rules the
// CLI applies when it later uses it.
func validPluginMetadata(pin projectFrameworkPin) bool {
	_, err := frameworks.Plugin(pin.Name, pin.Distribution, pin.Plugin.DisplayName, pin.Plugin.Capabilities, pin.Plugin.DoctorModules)
	return err == nil
}

// frameworkMetadataForBundle returns the agent's framework metadata: the
// embedded catalogue for a default framework, or for a plugin the metadata
// harnest env sync recorded in harnest.lock after installing its package.
func frameworkMetadataForBundle(bundle engine.Bundle) (frameworks.Framework, error) {
	name := bundle.Config.Spec.Framework.Name
	// Return synthetic metadata for the built-in Go loop engine without requiring harnest.lock.
	if frameworks.IsLoop(name) {
		return frameworks.Framework{Name: frameworks.LoopName, DisplayName: "Fused Native Go Runtime"}, nil
	}
	if selected, known := frameworks.Lookup(name); known {
		return selected, nil
	}
	pin, err := readProjectFrameworkPin(bundle.Directory)
	if err != nil {
		return frameworks.Framework{}, err
	}
	if pin == nil || pin.Name != name || pin.Plugin == nil {
		return frameworks.Framework{}, fmt.Errorf(
			"plugin framework %q has no recorded metadata in harnest.lock yet; run harnest env sync %s first",
			name, bundle.Directory,
		)
	}
	return frameworks.Plugin(pin.Name, pin.Distribution, pin.Plugin.DisplayName, pin.Plugin.Capabilities, pin.Plugin.DoctorModules)
}

// recordFrameworkResolution reads metadata from the actual installed project interpreter.
func (a *application) recordFrameworkResolution(command *cobra.Command, bundle engine.Bundle, staged stagedAgentEnvironment, frozen bool) error {
	// Loop engine projects do not record a Python framework pin in harnest.lock.
	if isNativeGoBundle(bundle) {
		return nil
	}
	args := []string{"-m", "harnest.project_lock", bundle.Directory, bundle.Config.Spec.Framework.Name}
	// Preserve frozen verification mode when checking an already-locked agent environment.
	if frozen {
		args = append(args, "--frozen")
	}
	// Pin execution to bundle.Directory so project lock recording never fails when invoked from an unlinked shell CWD.
	if err := a.runRuntimeCommandInDirectory(command, bundle.Directory, staged.environment, staged.python, args...); err != nil {
		return fmt.Errorf("record resolved framework in harnest.lock: %w", err)
	}
	return nil
}

// verifyAndRecordFramework refuses an environment with incompatible transitive dependencies.
func (a *application) verifyAndRecordFramework(command *cobra.Command, bundle engine.Bundle, staged stagedAgentEnvironment, frozen bool) error {
	// Pin uv pip check to bundle.Directory so dependency verification does not depend on the caller's shell CWD.
	if err := a.runRuntimeCommandInDirectory(command, bundle.Directory, staged.environment, staged.uvPath, "pip", "check", "--python", staged.python); err != nil {
		return fmt.Errorf("verify resolved dependency compatibility: %w", err)
	}
	return a.recordFrameworkResolution(command, bundle, staged, frozen)
}
