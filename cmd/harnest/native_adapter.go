// Synthesizes external_loop IR documents for spec.adapter bundles and applies pack governance policies and hooks.
package main

import (
	"context"
	"fmt"
	"os"
	"path/filepath"
	"strings"

	"harnest.dev/harnest/engine"
	"harnest.dev/harnest/internal/agentir"
	"harnest.dev/harnest/internal/governance"
)

// nonEmptyPtr returns a pointer to the trimmed string, or nil when empty.
func nonEmptyPtr(raw string) *string {
	trimmed := strings.TrimSpace(raw)
	if trimmed == "" {
		return nil
	}
	return &trimmed
}

// synthesizeAdapterIR builds a canonical agent-ir Document for a wrapped ADK, LangGraph, or custom stdio adapter.
func synthesizeAdapterIR(bundle engine.Bundle) (*agentir.Document, error) {
	adapter := bundle.Config.Spec.Adapter
	if adapter == nil {
		return nil, fmt.Errorf("missing spec.adapter configuration")
	}
	cwd := resolveAdapterCwd(bundle.Directory, adapter.Cwd)
	cmd, err := resolveAdapterCommand(bundle.Directory, cwd, adapter)
	if err != nil {
		return nil, err
	}
	agentID := bundle.Config.Metadata.Name
	return &agentir.Document{
		APIVersion: agentir.APIVersion,
		Metadata: agentir.Metadata{
			Name:        agentID,
			DisplayName: nonEmptyPtr(bundle.Config.Metadata.DisplayName),
		},
		Entrypoint: agentir.Entrypoint{Kind: "external_loop", ID: agentID},
		ExternalLoops: map[string]agentir.ExternalLoopSpec{
			agentID: {
				Name:               agentID,
				Framework:          strings.ToLower(strings.TrimSpace(adapter.Framework)),
				ExposeHarnessTools: adapter.ExposeHarnessTools,
				Transport: agentir.ExternalLoopTransportSpec{
					Kind:    "stdio",
					Command: cmd,
					Env:     adapter.Env,
					Cwd:     nonEmptyPtr(cwd),
				},
			},
		},
		Runtime: agentir.RuntimeSpec{
			Python: agentir.PythonRuntimeSpec{Required: true, Packaging: "host"},
		},
	}, nil
}

// resolveAdapterCommand uses explicit command or derives the unified harnest_wrapper CLI command.
func resolveAdapterCommand(bundleDir, cwd string, adapter *engine.AgentAdapter) ([]string, error) {
	// Respect explicit user-configured commands without rewriting the interpreter path.
	if len(adapter.Command) > 0 {
		return append([]string(nil), adapter.Command...), nil
	}
	fw := strings.ToLower(strings.TrimSpace(adapter.Framework))
	switch fw {
	case "adk", "langgraph":
		py := resolveAdapterPython(bundleDir, cwd)
		return []string{py, "-m", "harnest_wrapper", "--framework", fw, "--entrypoint", strings.TrimSpace(adapter.Entrypoint)}, nil
	default:
		return nil, fmt.Errorf("spec.adapter.command is required for framework %q", adapter.Framework)
	}
}

// resolveAdapterPython prefers a project-local virtualenv Python, then HARNEST_PYTHON, before system python3.
func resolveAdapterPython(bundleDir, cwd string) string {
	relPaths := []string{
		filepath.Join(".venv", "bin", "python"),
		filepath.Join(".venv", "bin", "python3"),
		filepath.Join("venv", "bin", "python"),
		filepath.Join("venv", "bin", "python3"),
		filepath.Join(".venv", "Scripts", "python.exe"),
		filepath.Join("venv", "Scripts", "python.exe"),
	}
	for _, root := range []string{cwd, bundleDir} {
		if root == "" {
			continue
		}
		for _, rel := range relPaths {
			candidate := filepath.Join(root, rel)
			// Select the first existing virtualenv interpreter so installed framework extras resolve automatically.
			if info, err := os.Stat(candidate); err == nil && !info.IsDir() {
				return candidate
			}
		}
	}
	// Honor HARNEST_PYTHON when no project-local virtualenv exists so non-default host interpreters work seamlessly.
	if envPy := strings.TrimSpace(os.Getenv("HARNEST_PYTHON")); envPy != "" {
		return envPy
	}
	return "python3"
}

// resolveAdapterCwd defaults wrapped adapter working directory to the absolute agent directory.
func resolveAdapterCwd(bundleDir, configured string) string {
	target := bundleDir
	if trimmed := strings.TrimSpace(configured); trimmed != "" {
		if filepath.IsAbs(trimmed) {
			return trimmed
		}
		target = filepath.Join(bundleDir, trimmed)
	}
	if abs, err := filepath.Abs(target); err == nil {
		return abs
	}
	return target
}

// applyGovernancePacks loads embedded + explicit --pack directories, composes them non-relaxably, and applies them to doc.
func (a *application) applyGovernancePacks(ctx context.Context, doc *agentir.Document, stageDir string, explicitPacks []string) error {
	packDirs := a.prependEmbeddedPack(explicitPacks)
	if len(packDirs) == 0 {
		return nil
	}
	loaded, err := governance.LoadPacks(packDirs)
	if err != nil {
		return err
	}
	composed, err := governance.Compose(loaded)
	if err != nil || composed == nil {
		return err
	}
	if err := governance.ApplyToDocument(ctx, doc, composed, stageDir); err != nil {
		return err
	}
	return doc.ValidateDeep()
}
