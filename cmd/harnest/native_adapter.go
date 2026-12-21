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
	var cwdPtr *string
	if cwd != "" {
		cwdPtr = &cwd
	}
	agentID := bundle.Config.Metadata.Name
	var displayPtr *string
	if strings.TrimSpace(bundle.Config.Metadata.DisplayName) != "" {
		d := strings.TrimSpace(bundle.Config.Metadata.DisplayName)
		displayPtr = &d
	}
	return &agentir.Document{
		APIVersion: agentir.APIVersion,
		Metadata: agentir.Metadata{
			Name:        agentID,
			DisplayName: displayPtr,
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
					Cwd:     cwdPtr,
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
	entry := strings.TrimSpace(adapter.Entrypoint)
	fw := strings.ToLower(strings.TrimSpace(adapter.Framework))
	switch fw {
	case "adk", "langgraph":
		py := resolveAdapterPython(bundleDir, cwd)
		return []string{py, "-m", "harnest_wrapper", "--framework", fw, "--entrypoint", entry}, nil
	default:
		return nil, fmt.Errorf("spec.adapter.command is required for framework %q", adapter.Framework)
	}
}

// resolveAdapterPython prefers a project-local virtualenv Python before falling back to system python3.
func resolveAdapterPython(bundleDir, cwd string) string {
	roots := make([]string, 0, 2)
	// Check the adapter working directory first, then the bundle directory if distinct.
	if cwd != "" {
		roots = append(roots, cwd)
	}
	if bundleDir != "" && bundleDir != cwd {
		roots = append(roots, bundleDir)
	}
	relCandidates := []string{
		filepath.Join(".venv", "bin", "python"),
		filepath.Join(".venv", "bin", "python3"),
		filepath.Join("venv", "bin", "python"),
		filepath.Join("venv", "bin", "python3"),
		filepath.Join(".venv", "Scripts", "python.exe"),
		filepath.Join("venv", "Scripts", "python.exe"),
	}
	for _, root := range roots {
		for _, rel := range relCandidates {
			candidate := filepath.Join(root, rel)
			// Use the first existing virtualenv interpreter file so installed framework extras resolve automatically.
			if info, err := os.Stat(candidate); err == nil && !info.IsDir() {
				return candidate
			}
		}
	}
	return "python3"
}

// resolveAdapterCwd defaults wrapped adapter working directory to the absolute agent directory.
func resolveAdapterCwd(bundleDir, configured string) string {
	trimmed := strings.TrimSpace(configured)
	if trimmed == "" {
		abs, err := filepath.Abs(bundleDir)
		if err != nil {
			return bundleDir
		}
		return abs
	}
	if filepath.IsAbs(trimmed) {
		return trimmed
	}
	abs, err := filepath.Abs(filepath.Join(bundleDir, trimmed))
	if err != nil {
		return filepath.Join(bundleDir, trimmed)
	}
	return abs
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
	if err != nil {
		return err
	}
	if composed == nil {
		return nil
	}
	if err := governance.ApplyToDocument(ctx, doc, composed, stageDir); err != nil {
		return err
	}
	return doc.ValidateDeep()
}
