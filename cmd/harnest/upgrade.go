// `harnest upgrade`: updates the project layout and runs Go-authored pack.go schema migrations safely using harnest-packs.lock ownership checks.
package main

import (
	"context"
	"fmt"
	"path/filepath"
	"strings"

	"github.com/spf13/cobra"

	"harnest.dev/harnest/internal/governance"
	"harnest.dev/harnest/internal/packengine"
)

// newUpgradeCommand registers `harnest upgrade [AGENT_DIR]` to migrate agent projects with active packs.
func (a *application) newUpgradeCommand() *cobra.Command {
	var packs []string
	var rawOptions []string
	var dryRun bool
	command := &cobra.Command{
		Use:   "upgrade [AGENT_DIR]",
		Short: "Upgrade an agent project's layout and packs without overwriting user edits",
		Args:  cobra.MaximumNArgs(1),
		RunE: func(command *cobra.Command, args []string) error {
			targetDir := "."
			if len(args) == 1 {
				targetDir = args[0]
			}
			absDir, err := filepath.Abs(targetDir)
			if err != nil {
				return fmt.Errorf("resolve agent directory: %w", err)
			}
			opts, err := parsePackOptionFlags(rawOptions)
			if err != nil {
				return err
			}
			if handled, err := a.upgradeAgentPack(command, absDir, dryRun); handled || err != nil {
				return err
			}
			moved, err := upgradeProjectLayout(command, absDir, dryRun)
			if err != nil {
				return err
			}
			activePacks := a.prependEmbeddedPack(packs)
			// A layout change alone is a complete upgrade; otherwise a missing pack is likely a forgotten flag.
			if len(activePacks) == 0 && moved {
				return nil
			}
			if len(activePacks) == 0 {
				return fmt.Errorf("nothing to upgrade: the project layout is current; pass --governance PATH to attach or migrate a governance folder")
			}
			return a.runPackUpgrades(command, absDir, activePacks, opts, dryRun)
		},
	}
	command.Flags().StringSliceVar(&packs, "governance", nil, "governance folder to attach or migrate (repeatable)")
	command.Flags().StringArrayVar(&rawOptions, "option", nil, "pack option override in key=value form (repeatable)")
	command.Flags().BoolVar(&dryRun, "dry-run", false, "preview planned changes without writing files")
	return command
}

// upgradeProjectLayout applies every change to files Harnest itself defines and reports whether any was needed.
func upgradeProjectLayout(command *cobra.Command, agentDir string, dryRun bool) (bool, error) {
	moved, err := upgradeHooksFolders(command, agentDir, dryRun)
	if err != nil {
		return false, err
	}
	replaced, err := upgradeLearningConfig(command, agentDir, dryRun)
	return moved || replaced, err
}

// runPackUpgrades evaluates each active pack's lock schema version and applies pending migrations.
func (a *application) runPackUpgrades(
	command *cobra.Command, agentDir string, packDirs []string, overrideOpts map[string]string, dryRun bool,
) error {
	lock, err := packengine.ReadLock(agentDir)
	if err != nil {
		return err
	}
	agentName := filepath.Base(filepath.Clean(agentDir))
	for _, dir := range packDirs {
		if err := upgradeSinglePack(command, agentDir, agentName, dir, lock, overrideOpts, dryRun); err != nil {
			return err
		}
	}
	return nil
}

// upgradeSinglePack migrates one pack directory when its current SchemaVersion exceeds the lock entry.
func upgradeSinglePack(
	command *cobra.Command,
	agentDir, agentName, packDir string,
	lock *packengine.LockFile,
	overrideOpts map[string]string,
	dryRun bool,
) error {
	loaded, err := governance.LoadPack(packDir)
	if err != nil {
		return err
	}
	entry, found := lock.Packs[loaded.Manifest.Name]
	// Packs without pack.go have no migrations, but a governance pack must be recorded once.
	if !packengine.HasPackGo(packDir) {
		if !found {
			_, err = recordGovernancePack(command, agentDir, loaded, 0, nil, dryRun)
		}
		return err
	}
	ctx := command.Context()
	desc, err := packengine.Describe(ctx, packDir)
	if err != nil {
		return err
	}
	opts := mergePackOptions(entry.Options, overrideOpts)
	// Schema 0 marks a pack recorded before it had a pack.go, so it was never initialized here.
	if !found || entry.SchemaVersion == 0 {
		return initMissingPackOnUpgrade(ctx, command, agentDir, agentName, loaded, desc, opts, dryRun)
	}
	if entry.SchemaVersion >= desc.SchemaVersion {
		fmt.Fprintf(command.OutOrStdout(), "Pack %s is up to date (schema %d)\n", loaded.Manifest.Name, entry.SchemaVersion)
		return nil
	}
	resp, err := packengine.PlanMigrate(ctx, packDir, entry.SchemaVersion, desc.SchemaVersion, packengine.PlanRequest{
		AgentName: agentName,
		Options:   opts,
	})
	if err != nil {
		return err
	}
	plan, err := packengine.ApplyOperations(agentDir, loaded.Manifest.Name, loaded.Manifest.Version, desc.SchemaVersion, opts, resp.Operations, dryRun)
	if err != nil {
		return err
	}
	printPackPlanSummary(command, loaded.Manifest.Name, entry.SchemaVersion, desc.SchemaVersion, plan, dryRun)
	return nil
}

// initMissingPackOnUpgrade initializes a newly attached pack that has not been recorded in harnest-packs.lock yet.
func initMissingPackOnUpgrade(
	ctx context.Context,
	command *cobra.Command,
	agentDir, agentName string,
	loaded *governance.LoadedPack,
	desc *packengine.PackDescription,
	opts map[string]string,
	dryRun bool,
) error {
	if !desc.HasInitialize {
		recorded, err := recordGovernancePack(command, agentDir, loaded, desc.SchemaVersion, opts, dryRun)
		if err != nil || recorded {
			return err
		}
		fmt.Fprintf(command.OutOrStdout(), "Pack %s has no initialize hook and no lock entry; skipping\n", loaded.Manifest.Name)
		return nil
	}
	resp, err := packengine.PlanInit(ctx, loaded.Dir, packengine.PlanRequest{AgentName: agentName, Options: opts})
	if err != nil {
		return err
	}
	plan, err := packengine.ApplyOperations(agentDir, loaded.Manifest.Name, loaded.Manifest.Version, desc.SchemaVersion, opts, resp.Operations, dryRun)
	if err != nil {
		return err
	}
	printPackPlanSummary(command, loaded.Manifest.Name, 0, desc.SchemaVersion, plan, dryRun)
	return nil
}

// parsePackOptionFlags parses repeated key=value CLI options into a map.
func parsePackOptionFlags(items []string) (map[string]string, error) {
	opts := make(map[string]string, len(items))
	for _, raw := range items {
		k, v, ok := strings.Cut(raw, "=")
		// Reject malformed flags missing '=' so typos fail loudly.
		if !ok || strings.TrimSpace(k) == "" {
			return nil, fmt.Errorf("--option must be key=value, got %q", raw)
		}
		opts[strings.TrimSpace(k)] = v
	}
	return opts, nil
}

// mergePackOptions overlays explicit CLI overrides onto persisted lockfile options.
func mergePackOptions(base, overrides map[string]string) map[string]string {
	merged := make(map[string]string, len(base)+len(overrides))
	for k, v := range base {
		merged[k] = v
	}
	for k, v := range overrides {
		merged[k] = v
	}
	return merged
}

// printPackPlanSummary writes a concise summary of changes, notes, and review warnings.
func printPackPlanSummary(
	command *cobra.Command, packName string, fromVer, toVer int, plan *packengine.ProjectPlan, dryRun bool,
) {
	mode := "Applied"
	if dryRun {
		mode = "Planned (dry-run)"
	}
	out := command.OutOrStdout()
	fmt.Fprintf(out, "%s pack %s (schema %d -> %d): %d change(s), %d review(s)\n", mode, packName, fromVer, toVer, len(plan.Changes), len(plan.Reviews))
	for _, c := range plan.Changes {
		fmt.Fprintf(out, "  %s %s\n", c.Kind, c.Path)
	}
	for _, note := range plan.Notes {
		fmt.Fprintf(out, "  NOTE %s\n", note)
	}
	for _, rev := range plan.Reviews {
		fmt.Fprintf(out, "  REVIEW %s\n", rev)
	}
}
