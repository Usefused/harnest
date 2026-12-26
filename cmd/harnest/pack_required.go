// Keeps an agent tied to the packs it was created with: records governance packs and refuses to build without them.
package main

import (
	"fmt"
	"sort"
	"strings"

	"github.com/spf13/cobra"

	"harnest.dev/harnest/internal/governance"
	"harnest.dev/harnest/internal/packengine"
)

// requireLockedPacks fails when harnest-packs.lock names a pack that is neither embedded nor passed with --governance.
func (a *application) requireLockedPacks(agentDir string, packs []string) error {
	lock, err := packengine.ReadLock(agentDir)
	// An unreadable lock may hide a required pack, so it must stop the build too.
	if err != nil {
		return err
	}
	// Agents created without a pack need no further checks.
	if len(lock.Packs) == 0 {
		return nil
	}
	loaded, err := governance.LoadPacks(a.prependEmbeddedPack(packs))
	if err != nil {
		return err
	}
	missing := missingLockedPacks(lock, loaded)
	if len(missing) == 0 {
		return nil
	}
	return fmt.Errorf(
		"this agent needs pack %s, named in %s; use the company CLI built from it or pass --governance with its folder",
		strings.Join(missing, ", "), packengine.LockFilename,
	)
}

// missingLockedPacks lists locked packs, as "name version", that are absent from loaded.
func missingLockedPacks(lock *packengine.LockFile, loaded []*governance.LoadedPack) []string {
	present := make(map[string]bool, len(loaded))
	for _, pack := range loaded {
		present[pack.Manifest.Name] = true
	}
	var missing []string
	for name, entry := range lock.Packs {
		// resolveAgentSource has already checked the exact content of a pack with a digest.
		if entry.Digest != "" {
			continue
		}
		// Only the name is compared: a newer pack may build an agent that has not been upgraded yet.
		if !present[name] {
			missing = append(missing, strings.TrimSpace(name+" "+entry.Version))
		}
	}
	sort.Strings(missing)
	return missing
}

// recordGovernancePack adds a pack that changes no project files to the lock, so later builds still require it.
// It reports false for packs without governance, because an agent works the same without them.
func recordGovernancePack(
	command *cobra.Command, agentDir string, loaded *governance.LoadedPack, schemaVersion int, opts map[string]string, dryRun bool,
) (bool, error) {
	if loaded.Manifest.Governance == nil {
		return false, nil
	}
	name, version := loaded.Manifest.Name, loaded.Manifest.Version
	if _, err := packengine.ApplyOperations(agentDir, name, version, schemaVersion, opts, nil, dryRun); err != nil {
		return false, err
	}
	verb := "Recorded"
	// A preview must not claim that the lock was written.
	if dryRun {
		verb = "Would record"
	}
	fmt.Fprintf(command.OutOrStdout(), "%s pack %s %s in %s\n", verb, name, version, packengine.LockFilename)
	return true, nil
}
