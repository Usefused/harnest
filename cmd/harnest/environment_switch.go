// Reconciles managed environments and dependency locks after a project changes framework.
package main

import (
	"fmt"
	"os"
	"path/filepath"

	"github.com/spf13/cobra"

	"harnest.dev/harnest/engine"
	"harnest.dev/harnest/internal/runtimewheel"
)

// frameworkSwitchPending distinguishes a changed selection from a first install or unrelated dependency drift.
func frameworkSwitchPending(bundle engine.Bundle) (bool, error) {
	pin, err := readProjectFrameworkPin(bundle.Directory)
	return pin != nil && pin.Name != bundle.Config.Spec.Framework.Name, err
}

// resolveProfileLocked refreshes production first because all profiles share the framework pin.
func (a *application) resolveProfileLocked(
	command *cobra.Command, bundle engine.Bundle, wheel runtimewheel.Artifact,
	paths environmentPaths, plan runtimeDependencyPlan, profile environmentProfile, frozen bool,
) (pythonSelection, error) {
	changed, err := frameworkSwitchPending(bundle)
	if err != nil {
		return pythonSelection{}, err
	}
	if changed {
		if frozen {
			return pythonSelection{}, fmt.Errorf("%s dependency lock is stale after changing frameworks; retry without --frozen", profile)
		}
		selection, err := a.switchFrameworkLocked(command, bundle, wheel)
		if err != nil || profile == runtimeEnvironmentProfile {
			return selection, err
		}
	}
	return a.reuseOrRepairAgentEnvironment(command, bundle, wheel, paths, plan, profile, frozen)
}

// switchFrameworkLocked verifies the replacement in a different slot before retiring the previous installation.
func (a *application) switchFrameworkLocked(
	command *cobra.Command, bundle engine.Bundle, wheel runtimewheel.Artifact,
) (pythonSelection, error) {
	paths, err := inspectEnvironmentPaths(bundle, runtimeEnvironmentProfile)
	if err != nil {
		return pythonSelection{}, err
	}
	paths.preservePublished = true
	plan, err := inspectProfileDependencyPlan(bundle, runtimeEnvironmentProfile)
	if err != nil {
		return pythonSelection{}, err
	}
	attachEmbeddedPackPlan(&plan, a.embeddedPack)
	// Prune the failed candidate or the superseded installation, respecting live commands in either case.
	defer pruneAgentEnvironmentsLocked(bundle.Directory)
	selection, err := a.installAgentEnvironment(command, bundle, wheel, paths, plan, runtimeEnvironmentProfile, false)
	if err != nil {
		return pythonSelection{}, err
	}
	if err := retireFrameworkProfiles(bundle.Directory, paths.root, selection); err != nil {
		return pythonSelection{}, fmt.Errorf("retire previous framework dependencies: %w", err)
	}
	return selection, nil
}

// retireFrameworkProfiles invalidates the shared test slot and lazily regenerates optional locks on next use.
func retireFrameworkProfiles(project, root string, selection pythonSelection) error {
	// An editor link can keep an obsolete test environment alive even without a lease.
	if linkedIDEEnvironment(root) != "" {
		if _, err := syncIDEEnvironmentLink(project, selection.Executable); err != nil {
			return err
		}
	}
	followManagedVSCodeInterpreter(project, selection.Executable)
	state := filepath.Join(root, evalEnvironmentProfile.stateFile())
	if data, err := readRegularDependencyFile(state); err == nil && slotMatches("eval", environmentStateDirectory(data)) {
		if err := os.Remove(state); err != nil {
			return err
		}
	}
	return removeObsoleteProfileLocks(project)
}

// removeObsoleteProfileLocks removes only generated locks for optional profiles.
func removeObsoleteProfileLocks(project string) error {
	for _, profile := range environmentProfiles {
		if profile == runtimeEnvironmentProfile {
			continue
		}
		path := filepath.Join(project, profile.requirementsLockFile())
		// A matching filename alone does not make a user file or link a generated lock.
		data, err := readRegularDependencyFile(path)
		if err != nil {
			continue
		}
		if _, _, err := splitRuntimeLock(data); err == nil {
			if err := os.Remove(path); err != nil {
				return err
			}
		}
	}
	return nil
}
