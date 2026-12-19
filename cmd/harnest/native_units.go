// Compiles polyglot build.toml and spec.units tools, runs protocol describe, and registers them in agent-ir.json.
package main

import (
	"bytes"
	"context"
	"fmt"
	"io"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"sort"
	"strings"
	"time"

	"harnest.dev/harnest/engine"
	"harnest.dev/harnest/internal/agentir"
	"harnest.dev/harnest/internal/goruntime/procunit"
)

const (
	// unitBuildTimeout caps one build.toml compilation command to five minutes.
	unitBuildTimeout = 5 * time.Minute
	// maxBuildErrorTail bounds compiler stderr/stdout included in build failure diagnostics.
	maxBuildErrorTail = 2000
)

// buildUnitTarget pairs one discovered build manifest with the IR agent ID that owns its tools.
type buildUnitTarget struct {
	agentID string
	slug    string
	unit    agentir.DiscoveredBuildUnit
}

// compileNativeBuildUnits builds discovered tools/**/build.toml and spec.units entries and registers them into doc.
func (a *application) compileNativeBuildUnits(
	ctx context.Context,
	bundle engine.Bundle,
	output string,
	doc *agentir.Document,
	irPath string,
) error {
	targets, err := collectNativeBuildUnitTargets(bundle, doc)
	if err != nil {
		return err
	}
	// Skip compilation and IR rewrite when the bundle declares no build.toml or custom compiled units.
	if len(targets) == 0 {
		return nil
	}
	if doc.Tools == nil {
		doc.Tools = make(map[string]agentir.ToolSpec)
	}
	for _, target := range targets {
		if err := buildAndRegisterNativeUnit(ctx, output, doc, target); err != nil {
			return err
		}
	}
	if err := doc.ValidateDeep(); err != nil {
		return err
	}
	return writeIRFile(doc, irPath)
}

// collectNativeBuildUnitTargets gathers root build.toml, config spec.units, and subagent build.toml manifests.
func collectNativeBuildUnitTargets(bundle engine.Bundle, doc *agentir.Document) ([]buildUnitTarget, error) {
	rootID := resolveNativeRootAgentID(doc)
	var targets []buildUnitTarget

	rootManifests, err := agentir.DiscoverToolBuildManifests(bundle.Directory)
	if err != nil {
		return nil, err
	}
	for _, u := range rootManifests {
		targets = append(targets, buildUnitTarget{agentID: rootID, slug: u.ID, unit: u})
	}
	cfgTargets, err := collectConfigSpecUnitTargets(bundle, rootID)
	if err != nil {
		return nil, err
	}
	targets = append(targets, cfgTargets...)

	subTargets, err := collectSubagentBuildUnitTargets(bundle.Directory, doc)
	if err != nil {
		return nil, err
	}
	return append(targets, subTargets...), nil
}

// collectConfigSpecUnitTargets converts custom spec.units.<lang> entries with explicit artifacts into build targets.
func collectConfigSpecUnitTargets(bundle engine.Bundle, rootID string) ([]buildUnitTarget, error) {
	if len(bundle.Config.Spec.Units) == 0 {
		return nil, nil
	}
	names := make([]string, 0, len(bundle.Config.Spec.Units))
	for name := range bundle.Config.Spec.Units {
		names = append(names, name)
	}
	sort.Strings(names)
	var targets []buildUnitTarget
	for _, name := range names {
		settings := bundle.Config.Spec.Units[name]
		// Only custom unit programs declaring an artifact are compiled via the polyglot pipeline.
		if strings.TrimSpace(settings.Artifact) == "" {
			continue
		}
		target, err := buildTargetFromSpecUnit(bundle.Directory, rootID, name, settings)
		if err != nil {
			return nil, err
		}
		targets = append(targets, target)
	}
	return targets, nil
}

// buildTargetFromSpecUnit validates and adapts one config.yaml spec.units entry into a buildUnitTarget.
func buildTargetFromSpecUnit(bundleDir, rootID, name string, settings engine.CompiledUnitProcess) (buildUnitTarget, error) {
	manifest := agentir.BuildManifest{
		Build:     settings.Build,
		Artifact:  settings.Artifact,
		Command:   settings.Command,
		Mode:      settings.Mode,
		SourceDir: settings.SourceDir,
	}
	if err := agentir.NormalizeAndValidateBuildManifest(&manifest); err != nil {
		return buildUnitTarget{}, fmt.Errorf("spec.units.%s: %w", name, err)
	}
	workDir := bundleDir
	if manifest.SourceDir != "" {
		workDir = filepath.Join(bundleDir, filepath.FromSlash(manifest.SourceDir))
	}
	return buildUnitTarget{
		agentID: rootID,
		slug:    "spec_" + name,
		unit: agentir.DiscoveredBuildUnit{
			ID:       name,
			WorkDir:  workDir,
			RelDir:   "spec.units." + name,
			Manifest: manifest,
		},
	}, nil
}

// collectSubagentBuildUnitTargets discovers tools/**/build.toml inside subagents/<name> directories.
func collectSubagentBuildUnitTargets(bundleDir string, doc *agentir.Document) ([]buildUnitTarget, error) {
	subRoot := filepath.Join(bundleDir, "subagents")
	entries, err := os.ReadDir(subRoot)
	if err != nil {
		return nil, nil
	}
	var targets []buildUnitTarget
	for _, entry := range entries {
		if !entry.IsDir() || strings.HasPrefix(entry.Name(), ".") || strings.HasPrefix(entry.Name(), "_") {
			continue
		}
		subName := entry.Name()
		// Attach subagent tools only when the subagent was registered in doc.Agents.
		if _, exists := doc.Agents[subName]; !exists {
			continue
		}
		found, err := agentir.DiscoverToolBuildManifests(filepath.Join(subRoot, subName))
		if err != nil {
			return nil, err
		}
		for _, u := range found {
			targets = append(targets, buildUnitTarget{
				agentID: subName,
				slug:    "subagent_" + subName + "_" + u.ID,
				unit:    u,
			})
		}
	}
	return targets, nil
}

// resolveNativeRootAgentID returns the entrypoint or sole agent ID that owns root-level tools.
func resolveNativeRootAgentID(doc *agentir.Document) string {
	if doc.Entrypoint.Kind == "agent" {
		if _, ok := doc.Agents[doc.Entrypoint.ID]; ok {
			return doc.Entrypoint.ID
		}
	}
	if len(doc.Agents) == 1 {
		for id := range doc.Agents {
			return id
		}
	}
	return ""
}

// buildAndRegisterNativeUnit compiles one target, packages its artifact under compiled_units/, and wires IR tools.
func buildAndRegisterNativeUnit(ctx context.Context, output string, doc *agentir.Document, target buildUnitTarget) error {
	relArtifact, err := materializeBuildArtifact(ctx, output, target)
	if err != nil {
		return err
	}
	// Register .wasm targets directly for in-process wazero execution without protocol describe.
	if target.unit.Manifest.Runtime == "wasm" {
		registerCompiledWasmTool(doc, target, relArtifact)
		return nil
	}
	cmd := expandUnitCommand(target.unit.Manifest.Command, relArtifact)
	descriptors, err := procunit.Describe(ctx, cmd, output, nil)
	if err != nil {
		return fmt.Errorf("describe compiled unit %s: %w", target.unit.RelDir, err)
	}
	registerDescribedUnitTools(doc, target, cmd, descriptors)
	return nil
}

// materializeBuildArtifact builds in an isolated staging copy and copies the artifact into output/compiled_units/.
func materializeBuildArtifact(ctx context.Context, output string, target buildUnitTarget) (string, error) {
	manifest := target.unit.Manifest
	destRel := filepath.ToSlash(filepath.Join("compiled_units", target.slug, filepath.Base(filepath.FromSlash(manifest.Artifact))))
	destAbs := filepath.Join(output, filepath.FromSlash(destRel))

	// Copy prebuilt artifacts directly without staging a full directory copy when build is omitted.
	if len(manifest.Build) == 0 {
		srcAbs, err := verifySafeUnitArtifact(target.unit.WorkDir, manifest.Artifact)
		if err != nil {
			return "", fmt.Errorf("%s: %w", target.unit.RelDir, err)
		}
		return destRel, copyExecutableArtifact(srcAbs, destAbs)
	}

	stageDir, err := os.MkdirTemp("", "harnest-unit-build-*")
	if err != nil {
		return "", fmt.Errorf("create unit build staging dir: %w", err)
	}
	defer os.RemoveAll(stageDir)

	skipArtifact := filepath.Join(target.unit.WorkDir, filepath.FromSlash(manifest.Artifact))
	if err := copyUnitBuildTree(target.unit.WorkDir, stageDir, skipArtifact); err != nil {
		return "", fmt.Errorf("stage %s: %w", target.unit.RelDir, err)
	}
	if err := runUnitBuildCommand(ctx, stageDir, target.unit.RelDir, manifest.Build); err != nil {
		return "", err
	}
	builtAbs, err := verifySafeUnitArtifact(stageDir, manifest.Artifact)
	if err != nil {
		return "", fmt.Errorf("%s build succeeded but %w", target.unit.RelDir, err)
	}
	return destRel, copyExecutableArtifact(builtAbs, destAbs)
}

// copyUnitBuildTree copies source files for compilation while excluding VCS/cache dirs, symlinks, and stale artifacts.
func copyUnitBuildTree(srcDir, dstDir, skipPath string) error {
	entries, err := os.ReadDir(srcDir)
	if err != nil {
		return err
	}
	if err := os.MkdirAll(dstDir, 0755); err != nil {
		return err
	}
	for _, entry := range entries {
		srcPath := filepath.Join(srcDir, entry.Name())
		// Skip stale build outputs, symlinks, and VCS/virtual-env caches during isolated staging.
		if srcPath == skipPath || isSkippedBuildEntry(entry) {
			continue
		}
		dstPath := filepath.Join(dstDir, entry.Name())
		if entry.IsDir() {
			if err := copyUnitBuildTree(srcPath, dstPath, skipPath); err != nil {
				return err
			}
			continue
		}
		if err := copyPlainUnitFile(srcPath, dstPath); err != nil {
			return err
		}
	}
	return nil
}

// isSkippedBuildEntry reports whether a directory entry should be excluded from an isolated unit build copy.
func isSkippedBuildEntry(entry os.DirEntry) bool {
	if entry.Type()&os.ModeSymlink != 0 {
		return true
	}
	switch entry.Name() {
	case ".git", ".harnest", ".venv", "__pycache__", ".pytest_cache", "compiled_units":
		return true
	}
	return false
}

// copyPlainUnitFile copies one regular source file into the isolated build staging directory.
func copyPlainUnitFile(srcPath, dstPath string) error {
	info, err := os.Lstat(srcPath)
	if err != nil || !info.Mode().IsRegular() {
		return err
	}
	in, err := os.Open(srcPath)
	if err != nil {
		return err
	}
	defer in.Close()
	out, err := os.OpenFile(dstPath, os.O_CREATE|os.O_WRONLY|os.O_TRUNC, info.Mode().Perm()&0777)
	if err != nil {
		return err
	}
	if _, err := io.Copy(out, in); err != nil {
		_ = out.Close()
		return err
	}
	return out.Close()
}

// runUnitBuildCommand executes a build.toml command directly (without a shell) using a clean secret-free environment.
func runUnitBuildCommand(ctx context.Context, workDir, label string, argv []string) error {
	buildCtx, cancel := context.WithTimeout(ctx, unitBuildTimeout)
	defer cancel()
	cmd := exec.CommandContext(buildCtx, argv[0], argv[1:]...)
	cmd.Dir = workDir
	cmd.Env = cleanUnitBuildEnv()
	var stdout, stderr bytes.Buffer
	cmd.Stdout = &stdout
	cmd.Stderr = &stderr
	if err := cmd.Run(); err != nil {
		detail := tailString(stderr.String(), maxBuildErrorTail)
		if detail == "" {
			detail = tailString(stdout.String(), maxBuildErrorTail)
		}
		return fmt.Errorf("build %s (%s) failed: %w\n%s", label, strings.Join(argv, " "), err, detail)
	}
	return nil
}

// cleanUnitBuildEnv passes standard OS and compiler toolchain variables while withholding agent secrets.
func cleanUnitBuildEnv() []string {
	allowed := []string{
		"PATH", "HOME", "TMPDIR", "TEMP", "TMP", "SYSTEMROOT",
		"LANG", "LC_ALL", "TZ",
		"GOCACHE", "GOPATH", "GOMODCACHE", "GOPROXY", "GOSUMDB", "GOTOOLCHAIN", "CGO_ENABLED",
		"CARGO_HOME", "RUSTUP_HOME", "NPM_CONFIG_CACHE", "NODE_PATH",
		"JAVA_HOME", "MAVEN_HOME", "GRADLE_USER_HOME",
		"HTTP_PROXY", "HTTPS_PROXY", "NO_PROXY", "SSL_CERT_FILE",
	}
	out := make([]string, 0, len(allowed)+1)
	for _, key := range allowed {
		if val, ok := os.LookupEnv(key); ok {
			out = append(out, key+"="+val)
		}
	}
	return append(out, "HARNEST_UNIT_MODE=exec")
}

// verifySafeUnitArtifact confirms artifact exists as a regular file inside workDir without symlink components.
func verifySafeUnitArtifact(workDir, relArtifact string) (string, error) {
	cur := workDir
	for _, part := range strings.Split(filepath.ToSlash(relArtifact), "/") {
		cur = filepath.Join(cur, part)
		info, err := os.Lstat(cur)
		if err != nil {
			return "", fmt.Errorf("artifact %q not found: %w", relArtifact, err)
		}
		if info.Mode()&os.ModeSymlink != 0 {
			return "", fmt.Errorf("artifact path %q cannot traverse symlinks", relArtifact)
		}
	}
	info, err := os.Stat(cur)
	if err != nil || !info.Mode().IsRegular() {
		return "", fmt.Errorf("artifact %q must be a regular file", relArtifact)
	}
	return cur, nil
}

// copyExecutableArtifact writes the compiled artifact to dst with 0755/0644 permissions and no setuid bits.
func copyExecutableArtifact(srcPath, dstPath string) error {
	info, err := os.Stat(srcPath)
	if err != nil {
		return err
	}
	if err := os.MkdirAll(filepath.Dir(dstPath), 0755); err != nil {
		return err
	}
	mode := os.FileMode(0644)
	if info.Mode()&0111 != 0 {
		mode = 0755
	}
	in, err := os.Open(srcPath)
	if err != nil {
		return err
	}
	defer in.Close()
	out, err := os.OpenFile(dstPath, os.O_CREATE|os.O_WRONLY|os.O_TRUNC, mode)
	if err != nil {
		return err
	}
	if _, err := io.Copy(out, in); err != nil {
		_ = out.Close()
		return err
	}
	if err := out.Chmod(mode); err != nil {
		_ = out.Close()
		return err
	}
	return out.Close()
}

// expandUnitCommand replaces {artifact} tokens with the bundle-relative compiled_units artifact path.
func expandUnitCommand(template []string, relArtifact string) []string {
	out := make([]string, len(template))
	for i, arg := range template {
		if arg == "{artifact}" {
			out[i] = relArtifact
		} else {
			out[i] = arg
		}
	}
	return out
}

// registerCompiledWasmTool wires a build.toml .wasm artifact into doc.Tools and attaches it to the target agent.
func registerCompiledWasmTool(doc *agentir.Document, target buildUnitTarget, relArtifact string) {
	manifest := target.unit.Manifest
	name := strings.TrimSpace(manifest.Name)
	if name == "" {
		name = target.unit.ID
		if name == "tools" {
			base := filepath.Base(filepath.FromSlash(manifest.Artifact))
			name = strings.TrimSuffix(base, filepath.Ext(base))
		}
	}
	toolKey := chooseCompiledToolKey(doc, target.agentID, name)
	if _, exists := doc.Tools[toolKey]; !exists {
		mod := relArtifact
		spec := agentir.ToolSpec{
			Name:        name,
			InputSchema: manifest.InputSchema,
			Runtime:     agentir.ToolRuntimeSpec{Kind: "wasm", Module: &mod},
		}
		if desc := strings.TrimSpace(manifest.Description); desc != "" {
			spec.Description = &desc
		}
		doc.Tools[toolKey] = spec
	}
	attachCompiledToolToAgent(doc, target.agentID, toolKey)
}

// registerDescribedUnitTools converts protocol v1 describe units into process_unit ToolSpecs in doc.
func registerDescribedUnitTools(doc *agentir.Document, target buildUnitTarget, cmd []string, descriptors []procunit.UnitDescriptor) {
	mode := target.unit.Manifest.Mode
	for _, desc := range descriptors {
		// Expose only tool units as model-callable tools (tasks, cron jobs, and hooks are non-tool units).
		if desc.Kind != "" && desc.Kind != "tool" {
			continue
		}
		toolKey := chooseCompiledToolKey(doc, target.agentID, desc.Name)
		if _, exists := doc.Tools[toolKey]; !exists {
			sym := desc.Name
			entryMode := mode
			spec := agentir.ToolSpec{
				Name:        desc.Name,
				InputSchema: desc.InputSchema,
				Options:     mapDescriptorToolOptions(desc),
				Runtime: agentir.ToolRuntimeSpec{
					Kind:       "process_unit",
					Symbol:     &sym,
					Entrypoint: &entryMode,
					Command:    append([]string(nil), cmd...),
				},
			}
			if text := strings.TrimSpace(desc.Description); text != "" {
				spec.Description = &text
			}
			doc.Tools[toolKey] = spec
		}
		attachCompiledToolToAgent(doc, target.agentID, toolKey)
	}
}

// mapDescriptorToolOptions translates protocol v1 descriptor options into canonical IR ToolOptionsSpec.
func mapDescriptorToolOptions(desc procunit.UnitDescriptor) *agentir.ToolOptionsSpec {
	approval := desc.OptionString("approval")
	onDeny := desc.OptionString("on_deny")
	durable := desc.OptionBool("durable")
	timeout := desc.OptionInt("timeout_seconds")
	if approval == "" && onDeny == "" && !durable && timeout <= 0 {
		return nil
	}
	opts := &agentir.ToolOptionsSpec{Durable: durable}
	if approval != "" {
		opts.Approval = &approval
	}
	if onDeny != "" {
		opts.OnDeny = &onDeny
	}
	if timeout > 0 {
		opts.TimeoutSeconds = &timeout
	}
	return opts
}

// chooseCompiledToolKey avoids key collisions when a subagent defines a tool with the same name as a root tool.
func chooseCompiledToolKey(doc *agentir.Document, agentID, toolName string) string {
	rootID := resolveNativeRootAgentID(doc)
	if agentID != "" && agentID != rootID {
		if _, exists := doc.Tools[toolName]; exists {
			return agentID + "_" + toolName
		}
	}
	return toolName
}

// attachCompiledToolToAgent appends toolKey onto the target agent's Tools list without duplicates.
func attachCompiledToolToAgent(doc *agentir.Document, agentID, toolKey string) {
	if agentID == "" {
		return
	}
	agent, ok := doc.Agents[agentID]
	if !ok {
		return
	}
	if !slices.Contains(agent.Tools, toolKey) {
		agent.Tools = append(agent.Tools, toolKey)
		doc.Agents[agentID] = agent
	}
}

// tailString returns the last maxLen bytes of trimmed text for concise error reporting.
func tailString(text string, maxLen int) string {
	trimmed := strings.TrimSpace(text)
	if len(trimmed) <= maxLen {
		return trimmed
	}
	return trimmed[len(trimmed)-maxLen:]
}
