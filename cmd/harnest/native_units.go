// Compiles built-in Node units and config.yaml spec.units.<lang> programs, runs protocol describe, and registers them into agent-ir.json.
package main

import (
	"bytes"
	"context"
	"fmt"
	"io"
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"slices"
	"sort"
	"strings"
	"time"

	"harnest.dev/harnest/engine"
	"harnest.dev/harnest/internal/agentir"
	"harnest.dev/harnest/internal/goruntime/procunit"
)

const (
	// unitBuildTimeout caps one compiled-unit build command.
	unitBuildTimeout = 5 * time.Minute
	// maxBuildErrorTail bounds compiler output surfaced in build errors.
	maxBuildErrorTail = 2000
	// defaultUnitTimeoutSeconds mirrors v0.5.1 compiled unit timeout default.
	defaultUnitTimeoutSeconds = 60
)

var (
	unitFolders = []struct {
		folder string
		kind   string
	}{
		{"tools", "tool"},
		{"tasks", "task"},
		{"cron", "cron"},
		{"lifecycle", "hook"},
	}
	unitNamePattern = regexp.MustCompile(`^[a-z][a-z0-9_]*$`)
)

// discoveredUnitFile represents one single-file Go or Node unit in tools/, tasks/, cron/, or lifecycle/.
type discoveredUnitFile struct {
	name             string
	kind             string
	folder           string
	path             string
	relPath          string
	variable         string
	doc              string
	hasDefaultExport bool
}

// compileNativeBuildUnits compiles built-in Node units and custom spec.units.<lang> programs into output and updates doc.
func (a *application) compileNativeBuildUnits(
	ctx context.Context,
	bundle engine.Bundle,
	output string,
	doc *agentir.Document,
	irPath string,
) error {
	rootID := resolveNativeRootAgentID(doc)
	changed := false

	rootBuilt, err := compileDirectoryUnits(ctx, bundle.Directory, output, doc, rootID, "", bundle.Config.Spec.Units)
	if err != nil {
		return err
	}
	changed = changed || rootBuilt

	subBuilt, err := compileSubagentUnits(ctx, bundle.Directory, output, doc)
	if err != nil {
		return err
	}
	changed = changed || subBuilt

	// Every unit is known now, so a step that names a missing hook is an error.
	if err := doc.ValidateDeep(); err != nil {
		return err
	}
	// Rewrite agent-ir.json only when compiled units added tools to the document.
	if !changed {
		return nil
	}
	return writeIRFile(doc, irPath)
}

// compileDirectoryUnits builds built-in Node units, WASM modules, and custom spec.units programs for one agent directory.
func compileDirectoryUnits(
	ctx context.Context,
	dir string,
	output string,
	doc *agentir.Document,
	agentID string,
	slugPrefix string,
	configured engine.CompiledUnits,
) (bool, error) {
	builtins, err := compileBuiltinUnits(ctx, dir, output, doc, agentID, slugPrefix, configured)
	if err != nil {
		return false, err
	}
	wasmBuilt, err := discoverPrebuiltWasmUnits(dir, output, doc, agentID)
	if err != nil {
		return false, err
	}
	customBuilt, err := buildCustomSpecUnits(ctx, dir, output, doc, agentID, slugPrefix, configured)
	if err != nil {
		return false, err
	}
	return builtins || wasmBuilt || customBuilt, nil
}

// compileBuiltinUnits builds Node single-file units for native bundles (Go folder units compile natively into native_go).
func compileBuiltinUnits(
	ctx context.Context,
	dir string,
	output string,
	doc *agentir.Document,
	agentID string,
	slugPrefix string,
	configured engine.CompiledUnits,
) (bool, error) {
	nodeBuilt := false
	// Skip root Node unit bundling when compileAndEmitNodeApp already produced compiled_units/node/units.mjs.
	alreadyBundledNode := slugPrefix == "" && fileExists(filepath.Join(output, "compiled_units", "node", "units.mjs"))
	// Use the built-in Node builder unless spec.units.node supplies a custom artifact override.
	if !alreadyBundledNode && !hasCustomArtifact(configured, "node") {
		built, err := buildBuiltinNodeUnits(ctx, dir, output, doc, agentID, slugPrefix, configured["node"])
		if err != nil {
			return false, err
		}
		nodeBuilt = built
	}
	return nodeBuilt, nil
}

// compileSubagentUnits builds single-file Node and WASM units declared inside subagents/<name> folders.
func compileSubagentUnits(ctx context.Context, bundleDir, output string, doc *agentir.Document) (bool, error) {
	subRoot := filepath.Join(bundleDir, "subagents")
	entries, err := os.ReadDir(subRoot)
	if err != nil {
		return false, nil
	}
	changed := false
	for _, entry := range entries {
		if !entry.IsDir() || strings.HasPrefix(entry.Name(), ".") || strings.HasPrefix(entry.Name(), "_") {
			continue
		}
		subName := entry.Name()
		if _, exists := doc.Agents[subName]; !exists {
			continue
		}
		built, err := compileDirectoryUnits(ctx, filepath.Join(subRoot, subName), output, doc, subName, "subagent_"+subName+"_", nil)
		if err != nil {
			return false, err
		}
		changed = changed || built
	}
	return changed, nil
}

// hasCustomArtifact reports whether spec.units.<lang> declares a user-owned artifact override.
func hasCustomArtifact(configured engine.CompiledUnits, lang string) bool {
	settings, ok := configured[lang]
	return ok && strings.TrimSpace(settings.Artifact) != ""
}

// buildCustomSpecUnits builds every active config.yaml spec.units.<lang> program declaring an artifact.
func buildCustomSpecUnits(
	ctx context.Context,
	dir string,
	output string,
	doc *agentir.Document,
	agentID string,
	slugPrefix string,
	configured engine.CompiledUnits,
) (bool, error) {
	if len(configured) == 0 {
		return false, nil
	}
	names := make([]string, 0, len(configured))
	for name := range configured {
		names = append(names, name)
	}
	sort.Strings(names)
	changed := false
	for _, lang := range names {
		settings := configured[lang]
		if strings.TrimSpace(settings.Artifact) == "" || !isCustomUnitActive(dir, lang, settings) {
			continue
		}
		destRel := filepath.ToSlash(filepath.Join("compiled_units", slugPrefix+lang, filepath.Base(filepath.FromSlash(settings.Artifact))))
		// Skip custom units already built and described during compileCustomSpecApp.
		if slugPrefix == "" && fileExists(filepath.Join(output, filepath.FromSlash(destRel))) {
			continue
		}
		if err := buildOneCustomSpecUnit(ctx, dir, output, doc, agentID, slugPrefix+lang, lang, settings); err != nil {
			return false, err
		}
		changed = true
	}
	return changed, nil
}

// isCustomUnitActive matches v0.5.1 activation rules for config.yaml spec.units.<lang> entries.
func isCustomUnitActive(root, lang string, settings engine.CompiledUnitProcess) bool {
	if strings.TrimSpace(settings.SourceDir) != "" {
		info, err := os.Stat(filepath.Join(root, filepath.FromSlash(settings.SourceDir)))
		return err == nil && info.IsDir()
	}
	if len(settings.Build) == 0 {
		return true
	}
	suffixes := customUnitSuffixes(lang, settings)
	return hasCandidateUnitFiles(root, suffixes)
}

// customUnitSuffixes resolves source extensions owned by a custom spec.units.<lang> entry.
func customUnitSuffixes(lang string, settings engine.CompiledUnitProcess) []string {
	if len(settings.Suffixes) > 0 {
		return settings.Suffixes
	}
	switch lang {
	case "go":
		return []string{".go"}
	case "node":
		return []string{".ts", ".js"}
	default:
		return []string{"." + lang}
	}
}

// hasCandidateUnitFiles reports whether tools/, tasks/, cron/, or lifecycle/ contains any public file matching suffixes.
func hasCandidateUnitFiles(root string, suffixes []string) bool {
	for _, spec := range unitFolders {
		entries, err := os.ReadDir(filepath.Join(root, spec.folder))
		if err != nil {
			continue
		}
		for _, entry := range entries {
			if entry.IsDir() || !isPublicUnitFilename(entry.Name()) {
				continue
			}
			if slices.Contains(suffixes, strings.ToLower(filepath.Ext(entry.Name()))) {
				return true
			}
		}
	}
	return false
}

// buildOneCustomSpecUnit stages, compiles, describes, and registers one custom spec.units.<lang> program.
func buildOneCustomSpecUnit(
	ctx context.Context,
	root string,
	output string,
	doc *agentir.Document,
	agentID string,
	slug string,
	lang string,
	settings engine.CompiledUnitProcess,
) error {
	relArtifact, err := materializeCustomArtifact(ctx, root, output, slug, lang, settings)
	if err != nil {
		return err
	}
	timeout := effectiveUnitTimeout(settings.TimeoutSeconds)
	// Register target: wasm artifacts directly in-process for wazero instead of executing them via procunit.Describe.
	if strings.EqualFold(strings.TrimSpace(settings.Target), "wasm") {
		registerCustomWasmUnit(doc, agentID, lang, relArtifact, timeout)
		return nil
	}
	template := settings.Command
	if len(template) == 0 {
		template = []string{"{artifact}"}
	}
	cmd := expandUnitCommand(template, relArtifact)
	mode := effectiveUnitMode(settings.Mode, "exec")
	return describeAndRegisterUnitProgram(ctx, output, doc, agentID, "spec.units."+lang, cmd, mode, timeout)
}

// materializeCustomArtifact builds a custom spec.units program in a secret-free temp copy and copies its artifact.
func materializeCustomArtifact(
	ctx context.Context,
	root string,
	output string,
	slug string,
	lang string,
	settings engine.CompiledUnitProcess,
) (string, error) {
	destRel := filepath.ToSlash(filepath.Join("compiled_units", slug, filepath.Base(filepath.FromSlash(settings.Artifact))))
	destAbs := filepath.Join(output, filepath.FromSlash(destRel))

	// Copy prebuilt artifacts directly when no build command is configured.
	if len(settings.Build) == 0 {
		srcAbs, err := verifySafeUnitArtifact(root, settings.Artifact)
		if err != nil {
			return "", fmt.Errorf("spec.units.%s: %w", lang, err)
		}
		return destRel, copyExecutableArtifact(srcAbs, destAbs)
	}
	stageDir, err := os.MkdirTemp("", "harnest-unit-build-*")
	if err != nil {
		return "", fmt.Errorf("create unit staging dir: %w", err)
	}
	defer os.RemoveAll(stageDir)

	skipArtifact := filepath.Join(root, filepath.FromSlash(settings.Artifact))
	if err := copyUnitBuildTree(root, stageDir, skipArtifact); err != nil {
		return "", fmt.Errorf("stage spec.units.%s: %w", lang, err)
	}
	if err := runUnitBuildCommand(ctx, stageDir, "spec.units."+lang, settings.Build); err != nil {
		return "", err
	}
	builtAbs, err := verifySafeUnitArtifact(stageDir, settings.Artifact)
	if err != nil {
		return "", fmt.Errorf("spec.units.%s build succeeded but %w", lang, err)
	}
	return destRel, copyExecutableArtifact(builtAbs, destAbs)
}

// describeAndRegisterUnitProgram probes a compiled unit program via protocol v1 describe.app (falling back to describe) and wires units and optional app IR into doc.
func describeAndRegisterUnitProgram(
	ctx context.Context,
	output string,
	doc *agentir.Document,
	agentID string,
	label string,
	cmd []string,
	mode string,
	defaultTimeout int,
) error {
	descriptors, appRaw, err := procunit.DescribeApp(ctx, cmd, output, nil)
	if err != nil {
		return fmt.Errorf("describe %s: %w", label, err)
	}
	attachAgentID := agentID
	// Overlay app-level Agents, Graphs, Models, and runtime.hooks when the worker answered describe.app.
	if hasNonNullAppDescription(appRaw) {
		hasRoot, mergeErr := applyDescribedAppOverlay(doc, appRaw)
		if mergeErr != nil {
			return fmt.Errorf("describe.app %s: %w", label, mergeErr)
		}
		// Keep explicit agent/graph tool lists authoritative when describe.app supplied a root entrypoint.
		if hasRoot {
			attachAgentID = ""
		}
	}
	ensureToolMap(doc)
	for _, desc := range descriptors {
		// Route tool, task, cron, and hook descriptors into their corresponding IR maps.
		if err := registerDescribedUnit(doc, attachAgentID, cmd, mode, defaultTimeout, desc); err != nil {
			return err
		}
	}
	return nil
}

// registerOneDescribedTool inserts one protocol v1 tool descriptor into doc.Tools and attaches it to agentID.
func registerOneDescribedTool(
	doc *agentir.Document,
	agentID string,
	cmd []string,
	mode string,
	defaultTimeout int,
	desc procunit.UnitDescriptor,
) error {
	toolKey := chooseCompiledToolKey(doc, agentID, desc.Name)
	// Reject duplicate tool names declared across Python and compiled languages for the same agent.
	if existing, exists := doc.Tools[toolKey]; exists && existing.Runtime.Kind != "process_unit" {
		return fmt.Errorf("duplicate tool name %q declared in both %s and compiled unit", desc.Name, existing.Runtime.Kind)
	}
	sym := desc.Name
	entryMode := mode
	spec := agentir.ToolSpec{
		Name:        desc.Name,
		InputSchema: desc.InputSchema,
		Options:     mapDescriptorToolOptions(desc, defaultTimeout),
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
	attachCompiledToolToAgent(doc, agentID, toolKey)
	return nil
}

// mapDescriptorToolOptions translates protocol v1 descriptor options and language timeout defaults into IR ToolOptionsSpec.
func mapDescriptorToolOptions(desc procunit.UnitDescriptor, defaultTimeout int) *agentir.ToolOptionsSpec {
	approval := desc.OptionString("approval")
	onDeny := desc.OptionString("on_deny")
	permission := desc.OptionString("permission")
	clientTool := desc.OptionBool("client_tool")
	privateInput := desc.OptionBool("private_input")
	durable := desc.OptionBool("durable")
	timeout := resolveUnitTimeout(desc, defaultTimeout)
	approvalTTL := desc.OptionInt("approval_timeout_seconds")
	clientTTL := desc.OptionInt("client_tool_timeout_seconds")
	// Omit the options object when no policy, wait TTL, or execution modifier is declared.
	if !hasDescriptorToolOptions(approval, onDeny, permission, clientTool, privateInput, durable, timeout, approvalTTL, clientTTL) {
		return nil
	}
	opts := &agentir.ToolOptionsSpec{
		Durable:      durable,
		ClientTool:   clientTool,
		PrivateInput: privateInput,
	}
	applyDescriptorStrings(opts, approval, onDeny, permission)
	applyDescriptorTimeouts(opts, timeout, approvalTTL, clientTTL)
	return opts
}

// resolveUnitTimeout picks the unit's explicit timeout or falls back to the language default.
func resolveUnitTimeout(desc procunit.UnitDescriptor, defaultTimeout int) int {
	timeout := desc.OptionInt("timeout_seconds")
	if timeout <= 0 && defaultTimeout > 0 {
		return defaultTimeout
	}
	return timeout
}

// hasDescriptorToolOptions reports whether any IR ToolOptionsSpec field should be serialized.
func hasDescriptorToolOptions(approval, onDeny, permission string, clientTool, privateInput, durable bool, timeout, approvalTTL, clientTTL int) bool {
	return approval != "" || onDeny != "" || permission != "" ||
		clientTool || privateInput || durable ||
		timeout > 0 || approvalTTL > 0 || clientTTL > 0
}

// applyDescriptorStrings copies non-empty approval, onDeny, and permission strings into opts.
func applyDescriptorStrings(opts *agentir.ToolOptionsSpec, approval, onDeny, permission string) {
	// Wrap scalar approval prompt strings in agentir.ApprovalSpec.
	if approval != "" {
		opts.Approval = agentir.StringApproval(approval)
	}
	if onDeny != "" {
		opts.OnDeny = &onDeny
	}
	if permission != "" {
		opts.Permission = &permission
	}
}

// applyDescriptorTimeouts copies positive execution, approval, and client-tool wait timeouts into opts.
func applyDescriptorTimeouts(opts *agentir.ToolOptionsSpec, timeout, approvalTTL, clientTTL int) {
	if timeout > 0 {
		opts.TimeoutSeconds = &timeout
	}
	if approvalTTL > 0 {
		opts.ApprovalTimeoutSeconds = &approvalTTL
	}
	if clientTTL > 0 {
		opts.ClientToolTimeoutSeconds = &clientTTL
	}
}

// resolveNativeRootAgentID returns the entrypoint or sole agent ID owning root-level tools.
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

// chooseCompiledToolKey avoids key collisions when a subagent defines a tool matching a root tool name.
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

// effectiveUnitMode returns the configured exec/serve mode or the language's default mode.
func effectiveUnitMode(configured, fallback string) string {
	if strings.EqualFold(strings.TrimSpace(configured), "serve") {
		return "serve"
	}
	if strings.EqualFold(strings.TrimSpace(configured), "exec") {
		return "exec"
	}
	return fallback
}

// effectiveUnitTimeout returns the configured timeout or defaultUnitTimeoutSeconds.
func effectiveUnitTimeout(configured int) int {
	if configured > 0 {
		return configured
	}
	return defaultUnitTimeoutSeconds
}

// isPublicUnitFilename filters out dotfiles and underscore-prefixed examples or helpers.
func isPublicUnitFilename(name string) bool {
	return name != "" && !strings.HasPrefix(name, ".") && !strings.HasPrefix(name, "_")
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

// copyUnitBuildTree copies source files into an isolated staging dir while skipping secrets, caches, symlinks, and stale artifacts.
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
		// Skip explicit artifacts, dotfiles/caches, and nested compiled bundle directories.
		if shouldSkipUnitBuildEntry(srcPath, skipPath, entry) {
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

// shouldSkipUnitBuildEntry reports whether one directory entry should be excluded when staging a custom unit build tree.
func shouldSkipUnitBuildEntry(srcPath, skipPath string, entry os.DirEntry) bool {
	// Exclude the configured output artifact path and standard hidden/cache entries.
	if srcPath == skipPath || isSkippedBuildEntry(entry) {
		return true
	}
	// Exclude previously compiled Harnest bundle directories nested inside the project tree.
	return entry.IsDir() && isCompiledBundleDir(srcPath)
}

// isSkippedBuildEntry excludes symlinks, dotfiles like .env, and VCS/cache directories from staging copies.
func isSkippedBuildEntry(entry os.DirEntry) bool {
	if entry.Type()&os.ModeSymlink != 0 {
		return true
	}
	name := entry.Name()
	// Leave behind .env files, .git, .harnest, .venv, caches, and previous compiled outputs.
	if strings.HasPrefix(name, ".") {
		return true
	}
	switch name {
	case "__pycache__", "node_modules", "compiled_units":
		return true
	}
	return false
}

// copyPlainUnitFile copies one regular file into the isolated build staging directory.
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

// runUnitBuildCommand executes a unit build command directly (without a shell) using a clean secret-free environment.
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

// copyExecutableArtifact writes a compiled artifact to dst with 0755/0644 permissions and no setuid bits.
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

// tailString returns the last maxLen bytes of trimmed text for concise error reporting.
func tailString(text string, maxLen int) string {
	trimmed := strings.TrimSpace(text)
	if len(trimmed) <= maxLen {
		return trimmed
	}
	return trimmed[len(trimmed)-maxLen:]
}
