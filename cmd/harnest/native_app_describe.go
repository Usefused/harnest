// Lowers code-first Python (agent.py, lifecycle/*.py), TypeScript/JS (agent.ts, lifecycle/*.ts), and custom describe.app programs into agent-ir.json.
package main

import (
	"context"
	"encoding/json"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"strings"

	"harnest.dev/harnest/cmd/harnest-agent/goappbridge"
	"harnest.dev/harnest/engine"
	"harnest.dev/harnest/internal/agentir"
	"harnest.dev/harnest/internal/goruntime/procunit"
	"harnest.dev/harnest/internal/goruntime/pyunit"
	unitpy "harnest.dev/harnest/sdk/python/unit"
)

const pythonHarnestAliasInit = "\"\"\"Re-export Fused Python authoring and unit primitives under the `harnest` namespace.\"\"\"\nfrom unit import *  # noqa: F401,F403\nfrom unit import __all__  # noqa: F401\n"

// extractPythonUnitAndHarnestSDK writes sdk/python/unit plus the 3-line sdk/python/harnest alias package into sdkPythonRoot.
func extractPythonUnitAndHarnestSDK(sdkPythonRoot string) error {
	if err := unitpy.ExtractTo(filepath.Join(sdkPythonRoot, "unit")); err != nil {
		return err
	}
	aliasDir := filepath.Join(sdkPythonRoot, "harnest")
	if err := os.MkdirAll(aliasDir, 0o755); err != nil {
		return err
	}
	return os.WriteFile(filepath.Join(aliasDir, "__init__.py"), []byte(pythonHarnestAliasInit), 0o644)
}

// hasPythonAppOrLifecycle reports whether the bundle defines a Python root entrypoint or lifecycle/*.py hooks.
func hasPythonAppOrLifecycle(bundleDir, entry string, hasExplicit bool) bool {
	if isPythonRootEntrypoint(bundleDir, entry, hasExplicit) {
		return true
	}
	return hasPublicFilesWithExts(filepath.Join(bundleDir, "lifecycle"), ".py")
}

// hasNodeAppOrLifecycle reports whether the bundle defines a TS/JS root entrypoint or lifecycle/*.{ts,js} hooks.
func hasNodeAppOrLifecycle(bundleDir, entry string, hasExplicit bool) bool {
	if resolveNodeAppEntry(bundleDir, entry, hasExplicit) != "" {
		return true
	}
	return hasPublicFilesWithExts(filepath.Join(bundleDir, "lifecycle"), ".ts", ".js")
}

// resolveNodeAppEntry resolves an explicit module:symbol or default agent.ts/agent.js file path when present.
func resolveNodeAppEntry(bundleDir, entry string, hasExplicit bool) string {
	if hasExplicit {
		mod, _, ok := strings.Cut(strings.TrimSpace(entry), ":")
		if !ok || strings.TrimSpace(mod) == "" {
			return ""
		}
		base := filepath.Join(bundleDir, filepath.FromSlash(strings.ReplaceAll(strings.TrimSpace(mod), ".", "/")))
		for _, ext := range []string{".ts", ".js", ".mts", ".mjs"} {
			if fileExists(base + ext) {
				return base + ext
			}
		}
		return ""
	}
	for _, name := range []string{"agent.ts", "agent.js", "agent.mts", "agent.mjs"} {
		candidate := filepath.Join(bundleDir, name)
		if fileExists(candidate) {
			return candidate
		}
	}
	return ""
}

// hasPublicFilesWithExts reports whether dir contains at least one public regular file matching one of exts.
func hasPublicFilesWithExts(dir string, exts ...string) bool {
	entries, err := os.ReadDir(dir)
	if err != nil {
		return false
	}
	for _, entry := range entries {
		if entry.IsDir() || !isPublicUnitFilename(entry.Name()) {
			continue
		}
		ext := strings.ToLower(filepath.Ext(entry.Name()))
		for _, want := range exts {
			if ext == want {
				return true
			}
		}
	}
	return false
}

// compileAndEmitPythonApp probes agent.py and/or lifecycle/*.py via describe.app and merges with folder resources.
func (a *application) compileAndEmitPythonApp(
	ctx context.Context,
	bundle engine.Bundle,
	output, entry string,
	hasExplicit bool,
) (*agentir.Document, error) {
	sdkPyDir := filepath.Join(output, "sdk", "python")
	if err := extractPythonUnitAndHarnestSDK(sdkPyDir); err != nil {
		return nil, fmt.Errorf("extract embedded Python SDK: %w", err)
	}
	pyExe, err := pyunit.ResolvePython(agentir.PythonRuntimeSpec{Required: true, Packaging: "host"}, bundle.Directory)
	if err != nil {
		return nil, err
	}
	doc, err := agentir.LoadDeclarativeBundle(bundle.Directory, bundle.Config.Metadata.Name)
	if err != nil {
		return nil, err
	}
	extraEnv := map[string]string{
		"PYTHONPATH":              sdkPyDir + string(os.PathListSeparator) + bundle.Directory,
		"PYTHONDONTWRITEBYTECODE": "1",
	}
	targets := resolvePythonDescribeTargets(bundle.Directory, entry, hasExplicit)
	for _, target := range targets {
		if err := describeOnePythonTarget(ctx, pyExe, bundle.Directory, extraEnv, doc, target); err != nil {
			return nil, err
		}
	}
	doc.Runtime.Python = agentir.PythonRuntimeSpec{Required: true, Packaging: "host"}
	applyBundleMetadataOntoGoDoc(doc, bundle)
	return doc, nil
}

type pythonDescribeTarget struct {
	spec       string
	modulePath string
}

// resolvePythonDescribeTargets lists the root Python module target (if present) and the lifecycle/ folder (if populated).
func resolvePythonDescribeTargets(bundleDir, entry string, hasExplicit bool) []pythonDescribeTarget {
	var out []pythonDescribeTarget
	if hasExplicit && isPythonRootEntrypoint(bundleDir, entry, true) {
		mod, sym, _ := strings.Cut(strings.TrimSpace(entry), ":")
		relPy := filepath.ToSlash(strings.ReplaceAll(strings.TrimSpace(mod), ".", "/")) + ".py"
		spec := relPy
		if strings.TrimSpace(sym) != "" {
			spec = relPy + ":" + strings.TrimSpace(sym)
		}
		out = append(out, pythonDescribeTarget{spec: spec, modulePath: relPy})
	} else if fileExists(filepath.Join(bundleDir, "agent.py")) {
		out = append(out, pythonDescribeTarget{spec: "agent.py", modulePath: "agent.py"})
	}
	if hasPublicFilesWithExts(filepath.Join(bundleDir, "lifecycle"), ".py") {
		out = append(out, pythonDescribeTarget{spec: "lifecycle", modulePath: "lifecycle"})
	}
	return out
}

// describeOnePythonTarget runs describe.app on one Python module/folder target and registers its units and app IR.
func describeOnePythonTarget(
	ctx context.Context,
	pyExe, bundleDir string,
	extraEnv map[string]string,
	doc *agentir.Document,
	target pythonDescribeTarget,
) error {
	descriptors, appRaw, err := procunit.DescribeApp(ctx, []string{pyExe, "-m", "unit", target.spec}, bundleDir, extraEnv)
	if err != nil {
		return fmt.Errorf("describe Python app (%s): %w", target.spec, err)
	}
	if hasNonNullAppDescription(appRaw) {
		if _, err := applyDescribedAppOverlay(doc, appRaw); err != nil {
			return fmt.Errorf("describe.app Python (%s): %w", target.spec, err)
		}
	}
	for _, desc := range descriptors {
		registerPythonDescribedUnit(doc, target.modulePath, desc)
	}
	return nil
}

// registerPythonDescribedUnit wires one Python unit descriptor (tool, task, cron, or hook) into doc using python_unit runtime.
func registerPythonDescribedUnit(doc *agentir.Document, modulePath string, desc procunit.UnitDescriptor) {
	mod, sym := modulePath, desc.Name
	rt := agentir.ToolRuntimeSpec{Kind: "python_unit", Module: &mod, Symbol: &sym}
	descPtr := nonEmptyPtr(desc.Description)
	switch desc.Kind {
	case "", "tool":
		ensureToolMap(doc)
		doc.Tools[desc.Name] = agentir.ToolSpec{
			Name: desc.Name, Description: descPtr, InputSchema: desc.InputSchema,
			Options: mapDescriptorToolOptions(desc, 0), Runtime: rt,
		}
	case "task":
		ensureTaskMap(doc)
		doc.Tasks[desc.Name] = agentir.TaskSpec{
			Name: desc.Name, Description: descPtr, InputSchema: desc.InputSchema,
			Queue: desc.OptionString("queue"), Durable: desc.OptionBool("durable"),
			TimeoutSeconds: positiveIntPtr(resolveUnitTimeout(desc, 0)), Runtime: rt,
		}
	case "cron":
		if doc.Crons == nil {
			doc.Crons = make(map[string]agentir.CronSpec)
		}
		rtCopy := rt
		doc.Crons[desc.Name] = agentir.CronSpec{
			Name: desc.Name, Description: descPtr, Schedule: desc.OptionString("schedule"),
			Queue: desc.OptionString("queue"), Durable: desc.OptionBool("durable"),
			TimeoutSeconds: positiveIntPtr(resolveUnitTimeout(desc, 0)), Runtime: &rtCopy,
		}
	case "hook":
		if doc.Hooks == nil {
			doc.Hooks = make(map[string]agentir.HookUnitSpec)
		}
		doc.Hooks[desc.Name] = agentir.HookUnitSpec{
			Name: desc.Name, Description: descPtr,
			TimeoutSeconds: positiveIntPtr(resolveUnitTimeout(desc, 0)), Runtime: rt,
		}
	}
}

// positiveIntPtr returns a pointer to n when n > 0, or nil otherwise.
func positiveIntPtr(n int) *int {
	if n <= 0 {
		return nil
	}
	return &n
}

// compileAndEmitNodeApp bundles agent.ts/agent.js + folder units via esbuild and probes describe.app once.
func (a *application) compileAndEmitNodeApp(
	ctx context.Context,
	bundle engine.Bundle,
	output, entry string,
	hasExplicit bool,
) (*agentir.Document, error) {
	if _, err := exec.LookPath("node"); err != nil {
		return nil, fmt.Errorf("JavaScript and TypeScript agents require Node.js 18 or newer on PATH")
	}
	esbuildBin, err := findEsbuildBinary(bundle.Directory)
	if err != nil {
		return nil, err
	}
	files, err := discoverNodeUnitFiles(bundle.Directory)
	if err != nil {
		return nil, err
	}
	appEntry := resolveNodeAppEntry(bundle.Directory, entry, hasExplicit)
	bundleRel, err := bundleNodeUnits(ctx, esbuildBin, bundle.Directory, output, "node", files, appEntry)
	if err != nil {
		return nil, err
	}
	doc, err := agentir.LoadDeclarativeBundle(bundle.Directory, bundle.Config.Metadata.Name)
	if err != nil {
		return nil, err
	}
	settings := bundle.Config.Spec.Units["node"]
	mode := effectiveUnitMode(settings.Mode, "serve")
	timeout := effectiveUnitTimeout(settings.TimeoutSeconds)
	rootID := resolveNativeRootAgentID(doc)
	if err := describeAndRegisterUnitProgram(ctx, output, doc, rootID, "Node app", []string{"node", bundleRel}, mode, timeout); err != nil {
		return nil, err
	}
	applyBundleMetadataOntoGoDoc(doc, bundle)
	return doc, nil
}

// compileCustomSpecApp builds custom spec.units.<lang> (e.g. Java) programs declaring root apps via describe.app.
func (a *application) compileCustomSpecApp(ctx context.Context, bundle engine.Bundle, output string) (*agentir.Document, error) {
	doc, err := agentir.LoadDeclarativeBundle(bundle.Directory, bundle.Config.Metadata.Name)
	if err != nil {
		return nil, err
	}
	// Clear the synthetic placeholder entrypoint so we require the custom binary to supply describe.app.
	doc.Entrypoint = agentir.Entrypoint{}
	doc.Agents = nil
	built, err := buildCustomSpecUnits(ctx, bundle.Directory, output, doc, "", "", bundle.Config.Spec.Units)
	if err != nil {
		return nil, err
	}
	if !built || doc.Entrypoint.Kind == "" {
		return nil, fmt.Errorf("custom spec.units bundle produced no describe.app entrypoint; add instructions.md, agent.go, agent.py, agent.ts, or implement describe.app")
	}
	applyBundleMetadataOntoGoDoc(doc, bundle)
	return doc, nil
}

// hasNonNullAppDescription reports whether a describe.app JSON payload contains a non-null app object.
func hasNonNullAppDescription(raw json.RawMessage) bool {
	trimmed := strings.TrimSpace(string(raw))
	return trimmed != "" && trimmed != "null"
}

// applyDescribedAppOverlay decodes a describe.app JSON payload and merges it with existing declarative resources on doc.
func applyDescribedAppOverlay(doc *agentir.Document, appRaw json.RawMessage) (bool, error) {
	var envelope map[string]json.RawMessage
	if err := json.Unmarshal(appRaw, &envelope); err != nil {
		return false, fmt.Errorf("decode app object: %w", err)
	}
	var caps goappbridge.Capabilities
	if rawCaps, ok := envelope["capabilities"]; ok {
		_ = json.Unmarshal(rawCaps, &caps)
		delete(envelope, "capabilities")
	}
	cleanBytes, err := json.Marshal(envelope)
	if err != nil {
		return false, err
	}
	var appDoc agentir.Document
	if err := json.Unmarshal(cleanBytes, &appDoc); err != nil {
		return false, fmt.Errorf("decode app IR fields: %w", err)
	}
	// Strip placeholder unit maps from appDoc so the sibling `describe.units` array registers them with their actual worker runtime.
	appDoc.Tools = nil
	appDoc.Tasks = nil
	appDoc.Crons = nil
	appDoc.Hooks = nil
	hasRoot := appDoc.Entrypoint.Kind != "" && appDoc.Entrypoint.ID != ""
	// Overlay root Agent/Graph apps onto folder assets, or overlay hook-only lifecycle modules onto declarative roots.
	if hasRoot {
		syntheticBundle := engine.Bundle{Config: engine.AgentConfig{Metadata: engine.AgentMetadata{Name: doc.Metadata.Name}}}
		merged := mergeDeclarativeResourcesIntoGoDoc(syntheticBundle, &appDoc, doc)
		*doc = *merged
	} else {
		merged := mergeGoResourcesIntoDeclarativeDoc(doc, &appDoc)
		*doc = *merged
	}
	applyGoAppCapabilityRuntimeFlags(doc, caps)
	return hasRoot, nil
}
