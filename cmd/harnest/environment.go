// `harnest env` and the managed per-agent Python environments that every command runs in.

package main

import (
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"strings"

	"github.com/spf13/cobra"

	"harnest.dev/harnest/engine"
	"harnest.dev/harnest/internal/pysource"
	"harnest.dev/harnest/internal/runtimewheel"
)

const environmentStateFile = "environment.json"

var releaseVersionPattern = regexp.MustCompile(`^v?[0-9]+\.[0-9]+\.[0-9]+(?:\.dev[0-9]+)?(?:[-+].+)?$`)

type environmentState struct {
	Fingerprint string `json:"fingerprint"`
	Directory   string `json:"directory"`
}

func (a *application) newEnvironmentCommand() *cobra.Command {
	command := &cobra.Command{
		Use:   "env",
		Short: "Manage an isolated Python environment for an agent, pack, or extension",
	}
	command.AddCommand(a.newEnvironmentSyncCommand())
	return command
}

// newEnvironmentSyncCommand publishes the selected runtime and editor pointers for agents, packs, or extensions.
func (a *application) newEnvironmentSyncCommand() *cobra.Command {
	var frozen bool
	var profileValue string
	var frameworkValue string
	command := &cobra.Command{
		Use:   "sync [PROJECT_DIR]",
		Short: "Synchronize a managed Python environment for an agent, pack, or extension",
		Args:  cobra.MaximumNArgs(1),
		RunE: func(command *cobra.Command, arguments []string) error {
			targetDir := "."
			// Default to the current working directory when the caller omits PROJECT_DIR.
			if len(arguments) == 1 {
				targetDir = arguments[0]
			}
			targetKind, resolvedDir, err := detectEnvironmentTarget(targetDir)
			if err != nil {
				return err
			}
			// Handle pack and standalone extension workspaces without requiring an agent config.yaml.
			if targetKind != authoringTargetAgent {
				return a.runAuthoringEnvironmentSync(
					command, targetKind, resolvedDir, frameworkValue, frozen, command.Flags().Changed("profile"),
				)
			}
			// Reject --framework on agents because config.yaml is the single source of truth for agent frameworks.
			if strings.TrimSpace(frameworkValue) != "" {
				return fmt.Errorf("--framework is only supported for pack or standalone extension directories")
			}
			return a.runAgentEnvironmentSync(command, targetDir, profileValue, frozen)
		},
	}
	command.Flags().BoolVar(
		&frozen,
		"frozen",
		false,
		"require an existing current profile lock without updating it (agent projects only)",
	)
	command.Flags().StringVar(
		&profileValue,
		"profile",
		string(runtimeEnvironmentProfile),
		"dependency profile: runtime, compile, development, or eval (agent projects only)",
	)
	command.Flags().StringVar(
		&frameworkValue,
		"framework",
		"",
		"framework extras to install for pack or extension authoring: all, adk, or langgraph",
	)
	return command
}

// syncWrittenAgent runs the same non-frozen runtime sync after a successful init or upgrade.
// Keep the written project on failure so a transient install error can be retried in place.
func (a *application) syncWrittenAgent(command *cobra.Command, directory string, asJSON bool) error {
	// Source builds can scaffold and migrate without a release wheel. Published builds,
	// including release snapshots, must report missing or broken runtime assets.
	if !releaseVersionPattern.MatchString(a.version) {
		if _, err := a.system.embeddedWheel(a.version); err != nil {
			if !isNativeProjectRoot(directory) {
				fmt.Fprintln(command.ErrOrStderr(), "Skipping automatic environment sync in a source build without a matching runtime wheel.")
			}
			return nil
		}
	}
	if asJSON {
		// The pack planner already wrote its single JSON document to stdout.
		defer command.SetOut(command.OutOrStdout())
		command.SetOut(command.ErrOrStderr())
	}
	if err := a.runAgentEnvironmentSync(command, directory, string(runtimeEnvironmentProfile), false); err != nil {
		return fmt.Errorf("project files saved, but runtime sync failed: %w (retry with %s env sync %q)", err, a.cliName(), directory)
	}
	return nil
}

// runAgentEnvironmentSync executes the locked agent profile sync and publishes IDE pointers.
func (a *application) runAgentEnvironmentSync(
	command *cobra.Command, targetDir, profileValue string, frozen bool,
) error {
	profile, err := parseEnvironmentProfile(profileValue)
	if err != nil {
		return err
	}
	bundle, err := loadAgentBundle(targetDir)
	if err != nil {
		return err
	}
	// Native agents can use standard-library workers without a Python dependency project.
	if isNativeGoBundle(bundle) && (bundle.Config.Spec.Runtime.Packaging == "none" || bundle.Config.Spec.Runtime.DependencyFile == "") {
		fmt.Fprintf(command.OutOrStdout(), "Native Go bundle %s requires no managed Python environment.\n", bundle.Config.Metadata.Name)
		return nil
	}
	fmt.Fprintf(command.ErrOrStderr(), "Syncing %s dependencies for %s...\n", profile, bundle.Config.Metadata.Name)
	selection, err := a.syncAgentEnvironment(command, bundle, profile, frozen)
	if err != nil {
		return err
	}
	defer pruneAgentEnvironments(bundle.Directory)
	fmt.Fprintf(command.OutOrStdout(), "Agent environment ready: %s\n", selection.Executable)
	publishIDEEnvironmentPointers(command, bundle.Directory, selection.Executable)
	return nil
}

// runAuthoringEnvironmentSync validates pack/extension flags, syncs the authoring venv, and updates editor links.
func (a *application) runAuthoringEnvironmentSync(
	command *cobra.Command,
	targetKind authoringEnvironmentKind,
	resolvedDir, frameworkValue string,
	frozen, profileChanged bool,
) error {
	// Reject agent-only lock flags so callers do not assume a lockfile was verified.
	if frozen {
		return fmt.Errorf("--frozen is only supported for agent projects with a committed lockfile")
	}
	// Reject explicit agent profile overrides because authoring environments install dev/IDE extras directly.
	if profileChanged {
		return fmt.Errorf("--profile is only supported for agent projects")
	}
	selection, err := a.syncAuthoringEnvironment(command, targetKind, resolvedDir, frameworkValue)
	if err != nil {
		return err
	}
	label := "Pack"
	// Tailor the status prefix to match whether a pack or standalone extension was synced.
	if targetKind == authoringTargetExtension {
		label = "Extension"
	}
	fmt.Fprintf(command.OutOrStdout(), "%s environment ready: %s\n", label, selection.Executable)
	publishIDEEnvironmentPointers(command, resolvedDir, selection.Executable)
	return nil
}

// agentPython leases the selected interpreter before another command can replace it.
func (a *application) agentPython(
	command *cobra.Command, bundle engine.Bundle, profile environmentProfile,
) (pythonSelection, error) {
	selection, err := a.prepareAgentEnvironment(command, bundle, profile, false, true)
	if err == nil {
		return selection, nil
	}
	var busy *environmentBusyError
	if errors.As(err, &busy) {
		return pythonSelection{}, err
	}
	if releaseVersionPattern.MatchString(a.version) {
		return pythonSelection{}, err
	}
	// Source builds intentionally lack release-embedded assets. Falling back
	// keeps contributor workflows usable without weakening released binaries.
	return a.resolvePython()
}

// syncAgentEnvironment synchronizes a profile into its reusable environment.
func (a *application) syncAgentEnvironment(
	command *cobra.Command,
	bundle engine.Bundle,
	profile environmentProfile,
	frozen bool,
) (pythonSelection, error) {
	return a.prepareAgentEnvironment(command, bundle, profile, frozen, false)
}

// prepareAgentEnvironment serializes cache selection, replacement, migration, and leasing.
func (a *application) prepareAgentEnvironment(
	command *cobra.Command, bundle engine.Bundle, profile environmentProfile, frozen, lease bool,
) (pythonSelection, error) {
	if err := validateAgentDependencyPolicyWithPack(bundle, a.embeddedPack); err != nil {
		return pythonSelection{}, err
	}
	plan, err := inspectProfileDependencyPlan(bundle, profile)
	if err != nil {
		return pythonSelection{}, err
	}
	attachEmbeddedPackPlan(&plan, a.embeddedPack)
	wheel, err := a.system.embeddedWheel(a.version)
	if err != nil {
		return pythonSelection{}, fmt.Errorf("load embedded Harnest wheel: %w", err)
	}
	return a.selectAgentEnvironment(command, bundle, profile, frozen, lease, wheel, plan)
}

// selectAgentEnvironment holds the project lock through publication and lease acquisition.
func (a *application) selectAgentEnvironment(
	command *cobra.Command, bundle engine.Bundle, profile environmentProfile, frozen, lease bool,
	wheel runtimewheel.Artifact, plan runtimeDependencyPlan,
) (pythonSelection, error) {
	paths, err := inspectEnvironmentPaths(bundle, profile)
	if err != nil {
		return pythonSelection{}, err
	}
	unlock, err := lockEnvironment(paths.lock)
	if err != nil {
		return pythonSelection{}, err
	}
	defer unlock()
	selection, err := a.resolveProfileLocked(command, bundle, wheel, paths, plan, profile, frozen)
	if err != nil {
		return pythonSelection{}, err
	}
	if err := migrateAgentEnvironments(bundle.Directory, selection); err != nil {
		return pythonSelection{}, err
	}
	if lease {
		return leaseAgentPythonLocked(bundle.Directory, selection)
	}
	return selection, nil
}

// reuseOrRepairAgentEnvironment checks that external package tools have not removed the CLI.
func (a *application) reuseOrRepairAgentEnvironment(
	command *cobra.Command, bundle engine.Bundle, wheel runtimewheel.Artifact,
	paths environmentPaths, plan runtimeDependencyPlan, profile environmentProfile, frozen bool,
) (pythonSelection, error) {
	// A preceding switch may have rewritten both locks while we waited for the project lock.
	fingerprint, err := environmentFingerprint(bundle, wheel, plan, profile)
	if err != nil {
		return pythonSelection{}, err
	}
	selection, found := cachedAgentPython(paths, fingerprint)
	if found && slotMatches(profile.directoryName(), filepath.Base(filepath.Dir(filepath.Dir(selection.Executable)))) {
		available, err := a.agentCLIAvailable(command, selection.Executable)
		if err != nil {
			return pythonSelection{}, err
		}
		if available {
			return selection, nil
		}
		// The inputs still match; restore the published versions without resolving new ones.
		frozen = true
	}
	return a.installAgentEnvironment(command, bundle, wheel, paths, plan, profile, frozen)
}

// agentCLIAvailable distinguishes a missing module from a failure to execute the probe.
func (a *application) agentCLIAvailable(command *cobra.Command, python string) (bool, error) {
	// -I excludes the current checkout, PYTHONPATH and user-installed packages.
	probe := pysource.File("probes/harnest_cli_available.py")
	err := a.system.commandContext(command.Context(), python, "-I", "-c", probe).Run()
	if err == nil {
		return true, nil
	}
	var exit *exec.ExitError
	if errors.As(err, &exit) && exit.ExitCode() == 42 {
		return false, nil
	}
	return false, fmt.Errorf("inspect Harnest CLI in %s: %w", python, err)
}

type environmentPaths struct {
	root, state, lock string
	preservePublished bool
}

func inspectEnvironmentPaths(
	bundle engine.Bundle, profile environmentProfile,
) (environmentPaths, error) {
	root := filepath.Join(bundle.Directory, ".harnest")
	if err := ensureRegularEnvironmentDirectory(root); err != nil {
		return environmentPaths{}, err
	}
	environments := filepath.Join(root, "environments")
	if err := ensureRegularEnvironmentDirectory(environments); err != nil {
		return environmentPaths{}, err
	}
	return environmentPaths{
		root:  root,
		state: filepath.Join(root, profile.stateFile()),
		lock:  filepath.Join(root, "environment.lock"),
	}, nil
}

func ensureRegularEnvironmentDirectory(path string) error {
	info, err := os.Lstat(path)
	if os.IsNotExist(err) {
		if err := os.MkdirAll(path, 0o755); err != nil {
			return fmt.Errorf("create agent environment directory %s: %w", path, err)
		}
		return nil
	}
	if err != nil {
		return fmt.Errorf("inspect agent environment directory %s: %w", path, err)
	}
	if info.Mode()&os.ModeSymlink != 0 || !info.IsDir() {
		return fmt.Errorf("agent environment path must be a regular directory: %s", path)
	}
	return nil
}

// environmentFingerprint invalidates cached environments when committed dependency pins change.
func environmentFingerprint(
	bundle engine.Bundle,
	wheel runtimewheel.Artifact,
	plan runtimeDependencyPlan,
	profile environmentProfile,
) (string, error) {
	digest := sha256.New()
	for _, value := range []string{
		bundle.Config.Spec.Runtime.Version,
		bundle.Config.Spec.Framework.Name,
		bundle.Config.Spec.Framework.EffectiveMode(),
		string(profile),
		wheel.Name,
	} {
		digest.Write([]byte(value))
		digest.Write([]byte{0})
	}
	// Only plugin selections add a value, so default-framework fingerprints are unchanged.
	if pkg := bundle.Config.Spec.Framework.Package; pkg != "" {
		digest.Write([]byte("\x00framework-package\x00" + pkg))
	}
	digest.Write(wheel.Contents)
	if plan.CustomEvalOnly {
		digest.Write([]byte("\x00eval-without-adk"))
	}
	for _, requirement := range plan.CompileRequirements {
		digest.Write([]byte("\x00compile:" + requirement))
	}
	if plan.PackDigest != "" {
		digest.Write([]byte("\x00pack:" + plan.PackDigest))
	}
	for _, path := range plan.ProjectFiles {
		if err := hashEnvironmentDependencyInput(digest, bundle.Directory, path, false); err != nil {
			return "", err
		}
	}
	for _, path := range []string{
		filepath.Join(bundle.Directory, "harnest.lock"),
		filepath.Join(bundle.Directory, profile.requirementsLockFile()),
	} {
		if err := hashEnvironmentDependencyInput(digest, bundle.Directory, path, true); err != nil {
			return "", err
		}
	}
	// Task backends belong to declared project dependencies. Adding task code
	// or changing a storage factory must not inject a queue library into a lock.
	digest.Write(plan.capabilityFingerprintBytes())
	return hex.EncodeToString(digest.Sum(nil)), nil
}

// hashEnvironmentDependencyInput binds both location and bounded file contents.
func hashEnvironmentDependencyInput(
	digest interface{ Write([]byte) (int, error) }, root, file string, optional bool,
) error {
	relative, err := filepath.Rel(root, file)
	if err != nil {
		return fmt.Errorf("resolve agent dependency input %s: %w", file, err)
	}
	contents, err := readRegularDependencyFile(file)
	if optional && os.IsNotExist(err) {
		digest.Write([]byte(filepath.ToSlash(relative)))
		digest.Write([]byte{0, 0})
		return nil
	}
	if err != nil {
		return fmt.Errorf("read agent dependency input %s: %w", relative, err)
	}
	digest.Write([]byte(filepath.ToSlash(relative)))
	digest.Write([]byte{0})
	digest.Write(contents)
	digest.Write([]byte{0})
	return nil
}

func boolByte(value bool) int {
	if value {
		return 1
	}
	return 0
}

func cachedAgentPython(
	paths environmentPaths, fingerprint string,
) (pythonSelection, bool) {
	if info, err := os.Lstat(paths.state); err != nil || info.Mode()&os.ModeSymlink != 0 {
		return pythonSelection{}, false
	}
	contents, err := os.ReadFile(paths.state)
	if err != nil {
		return pythonSelection{}, false
	}
	var state environmentState
	if json.Unmarshal(contents, &state) != nil || state.Fingerprint != fingerprint {
		return pythonSelection{}, false
	}
	directory, ok := containedEnvironmentDirectory(paths.root, state.Directory)
	if !ok {
		return pythonSelection{}, false
	}
	python := runtimePythonPath(directory)
	if info, err := os.Stat(python); err != nil || !info.Mode().IsRegular() {
		return pythonSelection{}, false
	}
	return pythonSelection{Executable: python, Source: "agent environment"}, true
}

func containedEnvironmentDirectory(root, relative string) (string, bool) {
	if filepath.IsAbs(relative) {
		return "", false
	}
	directory := filepath.Join(root, filepath.Clean(filepath.FromSlash(relative)))
	contained, err := filepath.Rel(root, directory)
	if err != nil || contained == ".." || strings.HasPrefix(contained, ".."+string(os.PathSeparator)) {
		return "", false
	}
	info, err := os.Lstat(directory)
	if err != nil || info.Mode()&os.ModeSymlink != 0 || !info.IsDir() {
		return "", false
	}
	return directory, true
}

// syncIDEEnvironmentLink exposes the selected managed runtime at the editor-standard .venv path.
func syncIDEEnvironmentLink(projectRoot, python string) (string, error) {
	managedRoot := filepath.Join(projectRoot, ".harnest", "environments")
	environment := filepath.Dir(filepath.Dir(python))
	if runtimePythonPath(environment) != python || !pathWithinDirectory(managedRoot, environment) {
		return "", fmt.Errorf("managed Python is outside the agent environment store: %s", python)
	}
	info, err := os.Lstat(environment)
	if err != nil || info.Mode()&os.ModeSymlink != 0 || !info.IsDir() {
		return "", fmt.Errorf("managed Python environment is unavailable: %s", environment)
	}
	idePath := filepath.Join(projectRoot, ".venv")
	available, err := ideEnvironmentPathAvailable(idePath, managedRoot)
	if err != nil {
		return "", err
	}
	if !available {
		return "", fmt.Errorf(
			"%s is not managed by Harnest; select %s manually",
			idePath,
			python,
		)
	}
	target, err := filepath.Rel(projectRoot, environment)
	if err != nil {
		return "", fmt.Errorf("resolve IDE environment target: %w", err)
	}
	if err := replaceIDEEnvironmentLink(idePath, target); err != nil {
		return "", err
	}
	return idePath, nil
}

// ideEnvironmentPathAvailable allows creation or replacement only for Harnest-owned links.
func ideEnvironmentPathAvailable(path, managedRoot string) (bool, error) {
	info, err := os.Lstat(path)
	if os.IsNotExist(err) {
		return true, nil
	}
	if err != nil {
		return false, fmt.Errorf("inspect IDE environment %s: %w", path, err)
	}
	if info.Mode()&os.ModeSymlink == 0 {
		return false, nil
	}
	target, err := os.Readlink(path)
	if err != nil {
		return false, fmt.Errorf("inspect IDE environment link %s: %w", path, err)
	}
	if !filepath.IsAbs(target) {
		target = filepath.Join(filepath.Dir(path), target)
	}
	return pathWithinDirectory(managedRoot, target), nil
}

// pathWithinDirectory performs a lexical containment check without following user-owned links.
func pathWithinDirectory(root, candidate string) bool {
	relative, err := filepath.Rel(root, filepath.Clean(candidate))
	return err == nil && relative != "." && relative != ".." &&
		!strings.HasPrefix(relative, ".."+string(os.PathSeparator))
}

// replaceIDEEnvironmentLink publishes a relative link atomically beside the project path.
func replaceIDEEnvironmentLink(path, target string) error {
	temporary, err := os.CreateTemp(filepath.Dir(path), ".venv.harnest-*")
	if err != nil {
		return fmt.Errorf("prepare IDE environment link: %w", err)
	}
	temporaryPath := temporary.Name()
	if err := temporary.Close(); err != nil {
		_ = os.Remove(temporaryPath)
		return fmt.Errorf("close IDE environment link placeholder: %w", err)
	}
	if err := os.Remove(temporaryPath); err != nil {
		return fmt.Errorf("prepare IDE environment link target: %w", err)
	}
	defer os.Remove(temporaryPath)
	if err := os.Symlink(target, temporaryPath); err != nil {
		return fmt.Errorf("create IDE environment link: %w", err)
	}
	if err := os.Rename(temporaryPath, path); err != nil {
		return fmt.Errorf("publish IDE environment link: %w", err)
	}
	return nil
}

// lockEnvironment serializes environment publication, replacement, leases, and cleanup.
func lockEnvironment(path string) (func(), error) {
	if err := acquireLockDirectory(path); err != nil {
		return nil, err
	}
	pidPath := filepath.Join(path, "pid")
	// Record the owning PID so a future command can recover if this process is killed abruptly.
	_ = os.WriteFile(pidPath, []byte(fmt.Sprintf("%d\n", os.Getpid())), 0o600)
	return func() {
		_ = os.Remove(pidPath)
		_ = os.Remove(path)
	}, nil
}

// acquireLockDirectory creates the lock directory, reaping one owned by an exited process.
func acquireLockDirectory(path string) error {
	err := os.Mkdir(path, 0o755)
	if err == nil {
		return nil
	}
	if !os.IsExist(err) {
		return fmt.Errorf("lock agent environment: %w", err)
	}
	// Recover automatically when the previous lock holder died without running cleanup.
	if reapStaleLockDirectory(path) {
		if retryErr := os.Mkdir(path, 0o755); retryErr == nil {
			return nil
		}
	}
	return &environmentBusyError{message: fmt.Sprintf("another agent environment sync is in progress: %s", path)}
}

// reapStaleLockDirectory removes an environment lock only when its recorded PID has exited.
func reapStaleLockDirectory(path string) bool {
	pid, ok := readLeasePID(filepath.Join(path, "pid"))
	// Preserve locks without a readable PID (legacy CLIs or newly racing creators).
	if !ok || processAlive(pid) {
		return false
	}
	_ = os.Remove(filepath.Join(path, "pid"))
	return os.Remove(path) == nil
}

// installAgentEnvironment publishes only after the complete runtime lock is installed and verified.
func (a *application) installAgentEnvironment(
	command *cobra.Command,
	bundle engine.Bundle,
	wheel runtimewheel.Artifact,
	paths environmentPaths,
	plan runtimeDependencyPlan,
	profile environmentProfile,
	frozen bool,
) (pythonSelection, error) {
	staged, cleanup, err := a.stageAgentEnvironment(
		bundle, wheel, paths, profile,
	)
	if err != nil {
		return pythonSelection{}, err
	}
	defer cleanup()
	if err := validateEnvironmentReplacement(bundle, wheel, plan, profile, frozen, paths, staged); err != nil {
		return pythonSelection{}, err
	}
	if err := a.createAgentVirtualEnvironment(command, bundle, staged); err != nil {
		return pythonSelection{}, err
	}
	document, err := a.prepareRuntimeLock(
		command, bundle, wheel, staged, plan, profile, frozen,
	)
	if err != nil {
		return pythonSelection{}, err
	}
	lock, cleanupLock, err := renderRuntimeLock(bundle, staged, plan, document)
	if err != nil {
		return pythonSelection{}, err
	}
	defer cleanupLock()
	if err := a.syncLockedRuntime(command, staged, lock); err != nil {
		return pythonSelection{}, err
	}
	if err := a.verifyAndRecordFramework(command, bundle, staged, frozen); err != nil {
		return pythonSelection{}, err
	}
	if !frozen {
		if err := publishResolvedRuntimeLock(bundle, wheel, plan, profile, document); err != nil {
			return pythonSelection{}, err
		}
	}
	return publishAgentEnvironment(bundle, wheel, paths, staged, plan, profile)
}

type stagedAgentEnvironment struct {
	directory, relative, python, uvPath, wheelPath string
	environment                                    []string
}

// stageAgentEnvironment stages installer assets while keeping the venv at its final path.
func (a *application) stageAgentEnvironment(
	bundle engine.Bundle,
	wheel runtimewheel.Artifact,
	paths environmentPaths,
	profile environmentProfile,
) (stagedAgentEnvironment, func(), error) {
	slot, err := replacementSlot(paths, profile.directoryName())
	if err != nil {
		return stagedAgentEnvironment{}, nil, err
	}
	relative := filepath.ToSlash(filepath.Join("environments", slot))
	directory := filepath.Join(paths.root, filepath.FromSlash(relative))
	if info, statErr := os.Lstat(directory); statErr == nil && info.Mode()&os.ModeSymlink != 0 {
		return stagedAgentEnvironment{}, nil, fmt.Errorf("agent environment cannot be a symlink: %s", directory)
	} else if statErr != nil && !os.IsNotExist(statErr) {
		return stagedAgentEnvironment{}, nil, fmt.Errorf("inspect agent environment: %w", statErr)
	}
	// Prefer a system-installed uv binary before falling back to the embedded uv artifact.
	uvPath, cleanupUV, err := a.resolveUV()
	if err != nil {
		return stagedAgentEnvironment{}, nil, fmt.Errorf("load uv: %w", err)
	}
	wheelPath, cleanupWheel, err := stageRuntimeWheel(wheel)
	if err != nil {
		cleanupUV()
		return stagedAgentEnvironment{}, nil, err
	}
	environment, err := a.agentEnvironmentVariables(bundle, directory)
	if err != nil {
		cleanupWheel()
		cleanupUV()
		return stagedAgentEnvironment{}, nil, err
	}
	cleanup := func() { cleanupWheel(); cleanupUV() }
	return stagedAgentEnvironment{
		directory:   directory,
		relative:    relative,
		python:      runtimePythonPath(directory),
		uvPath:      uvPath,
		wheelPath:   wheelPath,
		environment: environment,
	}, cleanup, nil
}

// createAgentVirtualEnvironment prepares an empty interpreter before the single locked sync.
func (a *application) createAgentVirtualEnvironment(
	command *cobra.Command,
	bundle engine.Bundle,
	staged stagedAgentEnvironment,
) error {
	arguments := []string{
		"venv",
		"--python", bundle.Config.Spec.Runtime.Version,
		// Prefer an existing compatible system Python before falling back to
		// a uv-managed download so hosts with Python 3.14 avoid redundant fetches.
		"--python-preference", "system",
		// Profiles share a stable path; clear packages left by the previous profile.
		"--clear",
		staged.directory,
	}
	workingDirectory := runtimeCommandWorkingDirectory(staged.directory, staged.uvPath)
	// Run uv outside staged.directory so --clear cannot unlink uv's CWD and stale shell CWDs never fail env sync.
	if err := a.runRuntimeCommandInDirectory(
		command, workingDirectory, staged.environment, staged.uvPath, arguments...,
	); err != nil {
		return fmt.Errorf("create agent virtual environment: %w", err)
	}
	return nil
}

// syncLockedRuntime makes the hash-verified lock the only installation source.
func (a *application) syncLockedRuntime(
	command *cobra.Command, staged stagedAgentEnvironment, lockPath string,
) error {
	workingDirectory := runtimeCommandWorkingDirectory(staged.directory, staged.uvPath)
	// Run uv pip sync in an existing managed directory so an unlinked caller shell CWD cannot abort sync.
	if err := a.runRuntimeCommandInDirectory(
		command,
		workingDirectory,
		staged.environment,
		staged.uvPath,
		withAdapterWheels(staged.wheelPath, "pip", "sync", "--python", staged.python, "--quiet", "--require-hashes", lockPath)...,
	); err != nil {
		return fmt.Errorf("synchronize locked runtime dependencies: %w", err)
	}
	return nil
}

func publishAgentEnvironment(
	bundle engine.Bundle,
	wheel runtimewheel.Artifact,
	paths environmentPaths,
	staged stagedAgentEnvironment,
	plan runtimeDependencyPlan,
	profile environmentProfile,
) (pythonSelection, error) {
	finalFingerprint, err := environmentFingerprint(bundle, wheel, plan, profile)
	if err != nil {
		return pythonSelection{}, err
	}
	if err := writeEnvironmentState(paths.state, environmentState{
		Fingerprint: finalFingerprint,
		Directory:   staged.relative,
	}); err != nil {
		return pythonSelection{}, err
	}
	return pythonSelection{Executable: staged.python, Source: "agent environment"}, nil
}

func (a *application) agentEnvironmentVariables(
	bundle engine.Bundle, directory string,
) ([]string, error) {
	runtimeDirectory, err := a.runtimeDirectory("")
	if err != nil {
		return nil, err
	}
	overrides := make(map[string]string, len(bundle.Config.Spec.Environment)+3)
	for key, value := range bundle.Config.Spec.Environment {
		overrides[key] = value
	}
	overrides["UV_PROJECT_ENVIRONMENT"] = directory
	overrides["UV_PYTHON_INSTALL_DIR"] = managedPythonDirectory(runtimeDirectory)
	return a.uvEnvironment(overrides), nil
}

func writeEnvironmentState(path string, state environmentState) error {
	contents, err := json.MarshalIndent(state, "", "  ")
	if err != nil {
		return fmt.Errorf("encode agent environment state: %w", err)
	}
	contents = append(contents, '\n')
	temporary := path + ".tmp"
	if err := os.WriteFile(temporary, contents, 0o644); err != nil {
		return fmt.Errorf("write agent environment state: %w", err)
	}
	if err := os.Rename(temporary, path); err != nil {
		_ = os.Remove(temporary)
		return fmt.Errorf("publish agent environment state: %w", err)
	}
	return nil
}

func environmentRelativePath(fingerprint string) string {
	// Virtual environments embed their creation path. Content-addressed final
	// directories allow safe replacement without relocating a prepared venv.
	return filepath.ToSlash(filepath.Join("environments", fingerprint[:16]))
}
