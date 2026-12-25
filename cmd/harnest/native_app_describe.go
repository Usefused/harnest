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
	harnestpy "harnest.dev/harnest/sdk/python/harnest"
	unitpy "harnest.dev/harnest/sdk/python/unit"
)

// extractPythonUnitAndHarnestSDK writes sdk/python/unit plus the native-only sdk/python/harnest package (omitting adk/langgraph shims).
func extractPythonUnitAndHarnestSDK(sdkPythonRoot string) error {
	if err := unitpy.ExtractTo(filepath.Join(sdkPythonRoot, "unit")); err != nil {
		return err
	}
	return harnestpy.ExtractNativeOnlyTo(filepath.Join(sdkPythonRoot, "harnest"))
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

// overlayPythonApp probes agent.py and/or lifecycle/*.py via describe.app and merges them onto doc.
func overlayPythonApp(
	ctx context.Context,
	bundle engine.Bundle,
	output string,
	doc *agentir.Document,
	targets []pythonDescribeTarget,
) error {
	sdkPyDir := filepath.Join(output, "sdk", "python")
	if err := extractPythonUnitAndHarnestSDK(sdkPyDir); err != nil {
		return fmt.Errorf("extract embedded Python SDK: %w", err)
	}
	pyExe, err := pyunit.ResolvePython(agentir.PythonRuntimeSpec{Required: true, Packaging: "host"}, bundle.Directory)
	if err != nil {
		return err
	}
	extraEnv := map[string]string{
		"PYTHONPATH":              sdkPyDir + string(os.PathListSeparator) + bundle.Directory,
		"PYTHONDONTWRITEBYTECODE": "1",
	}
	for _, target := range targets {
		if err := describeOnePythonTarget(ctx, pyExe, bundle.Directory, extraEnv, doc, target); err != nil {
			return err
		}
	}
	doc.Runtime.Python = agentir.PythonRuntimeSpec{Required: true, Packaging: "host"}
	applyBundleMetadataOntoGoDoc(doc, bundle)
	return nil
}

type pythonDescribeTarget struct {
	spec       string
	modulePath string
}

// resolvePythonDescribeTargets lists the root Python module target (when Python owns the root) and the lifecycle/ folder (if populated).
func resolvePythonDescribeTargets(bundleDir, entry string, hasExplicit, ownsRoot bool) []pythonDescribeTarget {
	var out []pythonDescribeTarget
	// Never load an agent.py that sits beside a root agent written in another language.
	if ownsRoot && hasExplicit && isPythonRootEntrypoint(bundleDir, entry, true) {
		mod, sym, _ := strings.Cut(strings.TrimSpace(entry), ":")
		relPy := filepath.ToSlash(strings.ReplaceAll(strings.TrimSpace(mod), ".", "/")) + ".py"
		spec := relPy
		if strings.TrimSpace(sym) != "" {
			spec = relPy + ":" + strings.TrimSpace(sym)
		}
		out = append(out, pythonDescribeTarget{spec: spec, modulePath: relPy})
	} else if ownsRoot && fileExists(filepath.Join(bundleDir, "agent.py")) {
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
			Dynamic: desc.OptionBool("dynamic"), AgentManaged: desc.OptionBool("agent_managed"),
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

// overlayNodeApp bundles agent.ts/agent.js + folder units via esbuild, probes describe.app once, and merges the result onto doc.
func overlayNodeApp(
	ctx context.Context,
	bundle engine.Bundle,
	output, entry string,
	hasExplicit bool,
	doc *agentir.Document,
) error {
	if _, err := exec.LookPath("node"); err != nil {
		return fmt.Errorf("JavaScript and TypeScript agents require Node.js 18 or newer on PATH")
	}
	esbuildBin, err := findEsbuildBinary(bundle.Directory)
	if err != nil {
		return err
	}
	files, err := discoverNodeUnitFiles(bundle.Directory)
	if err != nil {
		return err
	}
	appEntry := resolveNodeAppEntry(bundle.Directory, entry, hasExplicit)
	bundleRel, err := bundleNodeUnits(ctx, esbuildBin, bundle.Directory, output, "node", files, appEntry)
	if err != nil {
		return err
	}
	settings := bundle.Config.Spec.Units["node"]
	mode := effectiveUnitMode(settings.Mode, "serve")
	timeout := effectiveUnitTimeout(settings.TimeoutSeconds)
	rootID := resolveNativeRootAgentID(doc)
	if err := describeAndRegisterUnitProgram(ctx, output, doc, rootID, "Node app", []string{"node", bundleRel}, mode, timeout); err != nil {
		return err
	}
	attachNodeFolderTools(doc, files)
	applyBundleMetadataOntoGoDoc(doc, bundle)
	return nil
}

// attachNodeFolderTools gives the root agent every file in tools/, as in Go and Python projects. Tools that are defined
// elsewhere, such as for a single subagent, stay with the agents that name them.
func attachNodeFolderTools(doc *agentir.Document, files []discoveredUnitFile) {
	rootID := resolveNativeRootAgentID(doc)
	for _, file := range files {
		if _, exists := doc.Tools[file.name]; exists && file.kind == "tool" {
			attachCompiledToolToAgent(doc, rootID, file.name)
		}
	}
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
	appDoc, err := decodeAppIR(cleanBytes)
	if err != nil {
		return false, err
	}
	// Strip placeholder unit maps from appDoc so the sibling `describe.units` array registers them with their actual worker runtime.
	appDoc.Tools = nil
	appDoc.Tasks = nil
	appDoc.Crons = nil
	appDoc.Hooks = nil
	if err := checkAuthoredConflicts(doc, appDoc); err != nil {
		return false, err
	}
	hasRoot := appDoc.Entrypoint.Kind != "" && appDoc.Entrypoint.ID != ""
	// Overlay root Agent/Graph apps onto folder assets, or overlay hook-only lifecycle modules onto declarative roots.
	if hasRoot {
		syntheticBundle := engine.Bundle{Config: engine.AgentConfig{Metadata: engine.AgentMetadata{Name: doc.Metadata.Name}}}
		merged := mergeDeclarativeResourcesIntoGoDoc(syntheticBundle, appDoc, doc)
		carryRuntimeFeatureFlags(&merged.Runtime, doc.Runtime)
		*doc = *merged
	} else {
		merged := mergeGoResourcesIntoDeclarativeDoc(doc, appDoc)
		*doc = *merged
	}
	applyGoAppCapabilityRuntimeFlags(doc, caps)
	return hasRoot, nil
}

// carryRuntimeFeatureFlags keeps features switched on by Go hooks when a root agent in another language replaces the document.
func carryRuntimeFeatureFlags(dst *agentir.RuntimeSpec, src agentir.RuntimeSpec) {
	dst.Server.Feedback = dst.Server.Feedback || src.Server.Feedback
	dst.Server.OnlineEval = dst.Server.OnlineEval || src.Server.OnlineEval
	dst.Telemetry.Enabled = dst.Telemetry.Enabled || src.Telemetry.Enabled
}
