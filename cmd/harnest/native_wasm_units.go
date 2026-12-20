// Discovers prebuilt .wasm unit modules, stages spec.units.<lang> WASM targets, and registers non-tool descriptors in agent-ir.
package main

import (
	"fmt"
	"os"
	"path/filepath"
	"slices"
	"sort"
	"strings"

	"harnest.dev/harnest/internal/agentir"
	"harnest.dev/harnest/internal/goruntime/procunit"
)

// discoverPrebuiltWasmUnits registers prebuilt *.wasm files in tools/, tasks/, cron/, and hooks/ into doc.
func discoverPrebuiltWasmUnits(agentDir, output string, doc *agentir.Document, agentID string) (bool, error) {
	changed := false
	for _, spec := range unitFolders {
		built, err := registerWasmFolder(agentDir, output, doc, agentID, spec.folder, spec.kind)
		if err != nil {
			return false, err
		}
		changed = changed || built
	}
	return changed, nil
}

// registerWasmFolder scans one unit folder for public *.wasm files, copies them to output, and registers them in doc.
func registerWasmFolder(agentDir, output string, doc *agentir.Document, agentID, folder, kind string) (bool, error) {
	srcDir := filepath.Join(agentDir, folder)
	entries, err := os.ReadDir(srcDir)
	if err != nil {
		return false, nil
	}
	sort.Slice(entries, func(i, j int) bool { return entries[i].Name() < entries[j].Name() })
	changed := false
	for _, entry := range entries {
		if !isWasmUnitEntry(entry) {
			continue
		}
		if err := stageAndRegisterWasmFile(filepath.Join(srcDir, entry.Name()), output, doc, agentID, folder, kind, entry.Name()); err != nil {
			return false, err
		}
		changed = true
	}
	return changed, nil
}

// isWasmUnitEntry reports whether entry is a public regular *.wasm file.
func isWasmUnitEntry(entry os.DirEntry) bool {
	if entry.IsDir() || entry.Type()&os.ModeSymlink != 0 {
		return false
	}
	name := entry.Name()
	return isPublicUnitFilename(name) && strings.EqualFold(filepath.Ext(name), ".wasm")
}

// stageAndRegisterWasmFile copies one .wasm file into output/compiled_units/wasm and wires its IR spec.
func stageAndRegisterWasmFile(srcPath, output string, doc *agentir.Document, agentID, folder, kind, filename string) error {
	stem := strings.TrimSuffix(filename, filepath.Ext(filename))
	if !unitNamePattern.MatchString(stem) {
		return fmt.Errorf("%s/%s: wasm unit filename must be snake_case", folder, filename)
	}
	relModule := filepath.ToSlash(filepath.Join("compiled_units", "wasm", folder, filename))
	dstAbs := filepath.Join(output, filepath.FromSlash(relModule))
	if err := copyPlainUnitFileSafe(srcPath, dstAbs); err != nil {
		return fmt.Errorf("stage wasm unit %s/%s: %w", folder, filename, err)
	}
	runtimeSpec := agentir.ToolRuntimeSpec{Kind: "wasm", Module: &relModule}
	registerWasmUnitByKind(doc, agentID, kind, stem, runtimeSpec, defaultUnitTimeoutSeconds)
	return nil
}

// copyPlainUnitFileSafe ensures dst parent directories exist before copying srcPath.
func copyPlainUnitFileSafe(srcPath, dstPath string) error {
	if err := os.MkdirAll(filepath.Dir(dstPath), 0755); err != nil {
		return err
	}
	return copyPlainUnitFile(srcPath, dstPath)
}

// registerWasmUnitByKind inserts a WASM runtime spec into doc.Tools, doc.Tasks, doc.Crons, or doc.Hooks.
func registerWasmUnitByKind(doc *agentir.Document, agentID, kind, name string, rt agentir.ToolRuntimeSpec, timeout int) {
	timeoutVal := timeout
	switch kind {
	case "task":
		ensureTaskMap(doc)
		doc.Tasks[name] = agentir.TaskSpec{Name: name, Runtime: rt, TimeoutSeconds: &timeoutVal}
	case "cron":
		ensureCronMap(doc)
		rtCopy := rt
		doc.Crons[name] = agentir.CronSpec{Name: name, Runtime: &rtCopy, TimeoutSeconds: &timeoutVal}
	case "hook":
		ensureHookMap(doc)
		doc.Hooks[name] = agentir.HookUnitSpec{Name: name, Runtime: rt, TimeoutSeconds: &timeoutVal}
	default:
		ensureToolMap(doc)
		toolKey := chooseCompiledToolKey(doc, agentID, name)
		opts := &agentir.ToolOptionsSpec{TimeoutSeconds: &timeoutVal}
		doc.Tools[toolKey] = agentir.ToolSpec{Name: name, Runtime: rt, Options: opts}
		attachCompiledToolToAgent(doc, agentID, toolKey)
	}
}

// registerDescribedUnit routes a protocol v1 unit descriptor into Tools, Tasks, Crons, or Hooks.
func registerDescribedUnit(
	doc *agentir.Document,
	agentID string,
	cmd []string,
	mode string,
	defaultTimeout int,
	desc procunit.UnitDescriptor,
) error {
	switch desc.Kind {
	case "", "tool":
		return registerOneDescribedTool(doc, agentID, cmd, mode, defaultTimeout, desc)
	case "task":
		registerDescribedTask(doc, cmd, mode, defaultTimeout, desc)
		return nil
	case "cron":
		registerDescribedCron(doc, cmd, mode, defaultTimeout, desc)
		return nil
	case "hook":
		registerDescribedHook(doc, cmd, mode, defaultTimeout, desc)
		return nil
	default:
		return fmt.Errorf("unsupported unit descriptor kind %q for %q", desc.Kind, desc.Name)
	}
}

// registerDescribedTask inserts one described task unit into doc.Tasks.
func registerDescribedTask(doc *agentir.Document, cmd []string, mode string, defaultTimeout int, desc procunit.UnitDescriptor) {
	ensureTaskMap(doc)
	spec := agentir.TaskSpec{
		Name:        desc.Name,
		InputSchema: desc.InputSchema,
		Queue:       desc.OptionString("queue"),
		Durable:     desc.OptionBool("durable"),
		Runtime:     makeProcessUnitRuntime(desc.Name, mode, cmd),
	}
	if text := strings.TrimSpace(desc.Description); text != "" {
		spec.Description = &text
	}
	if retries := desc.OptionInt("max_retries"); retries > 0 {
		spec.MaxRetries = &retries
	}
	if timeout := effectiveDescriptorTimeout(desc, defaultTimeout); timeout > 0 {
		spec.TimeoutSeconds = &timeout
	}
	doc.Tasks[desc.Name] = spec
}

// registerDescribedCron inserts one described cron unit into doc.Crons.
func registerDescribedCron(doc *agentir.Document, cmd []string, mode string, defaultTimeout int, desc procunit.UnitDescriptor) {
	ensureCronMap(doc)
	rt := makeProcessUnitRuntime(desc.Name, mode, cmd)
	spec := agentir.CronSpec{
		Name:     desc.Name,
		Schedule: desc.OptionString("schedule"),
		Queue:    desc.OptionString("queue"),
		Durable:  desc.OptionBool("durable"),
		Runtime:  &rt,
	}
	if text := strings.TrimSpace(desc.Description); text != "" {
		spec.Description = &text
	}
	if task := desc.OptionString("task"); task != "" {
		spec.Task = &task
	}
	if retries := desc.OptionInt("max_retries"); retries > 0 {
		spec.MaxRetries = &retries
	}
	if timeout := effectiveDescriptorTimeout(desc, defaultTimeout); timeout > 0 {
		spec.TimeoutSeconds = &timeout
	}
	doc.Crons[desc.Name] = spec
}

// registerDescribedHook inserts one described lifecycle hook unit into doc.Hooks.
func registerDescribedHook(doc *agentir.Document, cmd []string, mode string, defaultTimeout int, desc procunit.UnitDescriptor) {
	ensureHookMap(doc)
	spec := agentir.HookUnitSpec{
		Name:    desc.Name,
		Runtime: makeProcessUnitRuntime(desc.Name, mode, cmd),
	}
	if text := strings.TrimSpace(desc.Description); text != "" {
		spec.Description = &text
	}
	if timeout := effectiveDescriptorTimeout(desc, defaultTimeout); timeout > 0 {
		spec.TimeoutSeconds = &timeout
	}
	doc.Hooks[desc.Name] = spec
}

// makeProcessUnitRuntime constructs a ToolRuntimeSpec targeting a compiled process unit binary.
func makeProcessUnitRuntime(symbol, mode string, cmd []string) agentir.ToolRuntimeSpec {
	sym := symbol
	entryMode := mode
	return agentir.ToolRuntimeSpec{
		Kind:       "process_unit",
		Symbol:     &sym,
		Entrypoint: &entryMode,
		Command:    append([]string(nil), cmd...),
	}
}

// effectiveDescriptorTimeout prefers per-unit descriptor timeout over language default timeout.
func effectiveDescriptorTimeout(desc procunit.UnitDescriptor, fallback int) int {
	if timeout := desc.OptionInt("timeout_seconds"); timeout > 0 {
		return timeout
	}
	return fallback
}

// ensureToolMap initializes doc.Tools lazily before inserting entries.
func ensureToolMap(doc *agentir.Document) {
	if doc.Tools == nil {
		doc.Tools = make(map[string]agentir.ToolSpec)
	}
}

// ensureTaskMap initializes doc.Tasks lazily before inserting entries.
func ensureTaskMap(doc *agentir.Document) {
	if doc.Tasks == nil {
		doc.Tasks = make(map[string]agentir.TaskSpec)
	}
}

// ensureCronMap initializes doc.Crons lazily before inserting entries.
func ensureCronMap(doc *agentir.Document) {
	if doc.Crons == nil {
		doc.Crons = make(map[string]agentir.CronSpec)
	}
}

// ensureHookMap initializes doc.Hooks lazily before inserting entries.
func ensureHookMap(doc *agentir.Document) {
	if doc.Hooks == nil {
		doc.Hooks = make(map[string]agentir.HookUnitSpec)
	}
}

// registerCustomWasmUnit stages a spec.units.<lang> artifact configured with target: wasm directly as a WASM unit.
func registerCustomWasmUnit(doc *agentir.Document, agentID, lang, relArtifact string, timeout int) {
	name := strings.TrimSuffix(filepath.Base(relArtifact), filepath.Ext(relArtifact))
	// Fall back to the language key when the artifact filename is empty or non-identifier.
	if !unitNamePattern.MatchString(name) {
		name = strings.ReplaceAll(lang, "-", "_")
	}
	rt := agentir.ToolRuntimeSpec{Kind: "wasm", Module: &relArtifact}
	registerWasmUnitByKind(doc, agentID, "tool", name, rt, timeout)
}

// hasExistingUnitTool reports whether agent already attaches toolKey to avoid duplicate registration.
func hasExistingUnitTool(agent agentir.AgentSpec, toolKey string) bool {
	return slices.Contains(agent.Tools, toolKey)
}
