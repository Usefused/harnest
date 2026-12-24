// Scaffolds native Go bundle resources (mcp/*.yaml, subagents/*/instructions.md, lifecycle hooks, and yaml/wasm units).
package main

import (
	"fmt"
	"os"
	"path/filepath"
	"strings"

	"github.com/spf13/cobra"
	"harnest.dev/harnest/engine"
	"harnest.dev/harnest/internal/unitscaffold"
)

// isNativeProjectRoot reports whether project points to a valid Harnest loop bundle.
func isNativeProjectRoot(project string) bool {
	_, err := engine.LoadBundle(project)
	return err == nil
}

// resolveDefaultUnitLanguage keeps explicit --lang flags intact and auto-detects the default language for native projects.
func resolveDefaultUnitLanguage(command *cobra.Command, project, language string) string {
	// Always honor an explicit --lang flag or keep the Python default for non-native bundles.
	if command.Flags().Changed("lang") || !isNativeProjectRoot(project) {
		return language
	}
	return detectNativeProjectUnitLanguage(project)
}

// detectNativeProjectUnitLanguage selects python, ts, or go from existing project manifests in a native bundle.
func detectNativeProjectUnitLanguage(project string) string {
	// Default to Python when the project already authors agent.py or pyproject.toml.
	if fileExists(filepath.Join(project, "agent.py")) || fileExists(filepath.Join(project, "pyproject.toml")) {
		return "python"
	}
	// Default to TypeScript when package.json is present without an authored go.mod.
	if fileExists(filepath.Join(project, "package.json")) && !fileExists(filepath.Join(project, "go.mod")) {
		return "ts"
	}
	return "go"
}

// addNativeMCPResource writes a declarative mcp/<name>.yaml file for native Go bundles.
func addNativeMCPResource(options addMCPOptions, requestedName string) (string, string, error) {
	scaffold := agentResourceScaffold{
		Kind:        "mcp",
		Directory:   "mcp",
		ManagedOnly: true,
		Extension:   ".yaml",
		Source: func(string) string {
			return nativeMCPYAMLSource(options)
		},
	}
	return addAgentResource(options.Project, requestedName, scaffold)
}

// nativeMCPYAMLSource renders a secret-free declarative MCP YAML config with env placeholders.
func nativeMCPYAMLSource(options addMCPOptions) string {
	transport := strings.ReplaceAll(options.Transport, "-", "_")
	var b strings.Builder
	fmt.Fprintf(&b, "transport: %s\n", transport)
	fmt.Fprintf(&b, "url: %s\n", options.URL)
	if options.TokenEnv != "" {
		b.WriteString("headersEnv:\n")
		fmt.Fprintf(&b, "  %s: %q\n", options.TokenHeader, options.TokenPrefix+"${"+options.TokenEnv+"}")
	}
	b.WriteString("allowTools: []\ndenyTools: []\n")
	return b.String()
}

// addNativeSubagentResource creates subagents/<name>/instructions.md for native Go bundles.
func addNativeSubagentResource(project, requestedName string) (string, string, error) {
	root, err := validatedAgentProject(project)
	// Reject invalid or non-bundle project directories before creating folders.
	if err != nil {
		return "", "", err
	}
	name, err := normalizedAgentResourceName(requestedName)
	// Enforce safe snake_case subagent directory names.
	if err != nil {
		return "", "", err
	}
	subDir := filepath.Join(root, "subagents", name)
	if err := os.MkdirAll(subDir, 0o755); err != nil {
		return "", "", fmt.Errorf("create subagent directory %s: %w", subDir, err)
	}
	instrPath := filepath.Join(subDir, "instructions.md")
	instrMD := fmt.Sprintf("Handle delegated tasks for %s concisely and accurately.\n", name)
	if err := createScaffoldFile(instrPath, instrMD); err != nil {
		return "", "", err
	}
	return instrPath, name, nil
}

// runAddLifecycleResource scaffolds lifecycle/<name>.{go,py,ts,js}, following the project's language unless --lang is given.
func runAddLifecycleResource(
	command *cobra.Command,
	scaffold agentResourceScaffold,
	project, language, requestedName string,
) error {
	// Match the project so a Python or TypeScript agent never receives an unexpected Go file.
	if !command.Flags().Changed("lang") {
		language = detectNativeProjectUnitLanguage(project)
	}
	chosen, err := lifecycleScaffoldForLanguage(scaffold, language)
	// Reject unsupported --lang selections before filesystem writes.
	if err != nil {
		return err
	}
	// Two names stand for files Harnest generates, so an older project can add them.
	if source, ok := builtinLifecycleSource(requestedName, language); ok {
		chosen.Source = func(string) string { return source }
		chosen.Next = func(string) string { return "set the models it names, then run `harnest test .`" }
	}
	created, normalized, err := addUnitResource(command.OutOrStdout(), project, requestedName, chosen)
	// Propagate validation or duplicate-file errors directly.
	if err != nil {
		return err
	}
	fmt.Fprintf(command.OutOrStdout(), "Added %s %q at %s\n", chosen.Kind, normalized, created)
	fmt.Fprintf(command.OutOrStdout(), "Next: %s\n", chosen.Next(normalized))
	return nil
}

// lifecycleScaffoldForLanguage selects the lifecycle template for go, python, ts, or js.
func lifecycleScaffoldForLanguage(scaffold agentResourceScaffold, language string) (agentResourceScaffold, error) {
	language = strings.ToLower(strings.TrimSpace(language))
	switch language {
	case "go":
		scaffold.Extension = ".go"
		scaffold.Source = renderGoLifecycleSource
		return scaffold, nil
	case "python":
		scaffold.Extension = ".py"
		scaffold.Source = func(name string) string {
			return unitscaffold.Render("add/lifecycle.py.tmpl", map[string]any{"Name": name})
		}
		return scaffold, nil
	case "ts", "js":
		return scaffoldForLanguage(scaffold, language)
	default:
		return agentResourceScaffold{}, fmt.Errorf("--lang for lifecycle must be go, python, ts, or js, got %q", language)
	}
}

// nativeScaffoldForProjectLanguage uses sdk/go/harnest Go scaffolds on native bundles while preserving sdk/go/unit for Python bundles.
func nativeScaffoldForProjectLanguage(
	project string,
	scaffold agentResourceScaffold,
	language, schedule string,
) (agentResourceScaffold, error) {
	if strings.EqualFold(strings.TrimSpace(language), "go") && isNativeProjectRoot(project) {
		kind := scaffold.Kind
		scaffold.Extension = ".go"
		scaffold.Source = func(name string) string {
			return renderNativeGoFolderUnitSource(kind, strings.ReplaceAll(name, "-", "_"), schedule)
		}
		scaffold.Next = func(string) string {
			return "run `harnest test .`; Go 1.22+ must be on PATH"
		}
		return scaffold, nil
	}
	return nativeScaffoldForLanguage(scaffold, language)
}

// nativeScaffoldForLanguage extends scaffoldForLanguage with declarative yaml and prebuilt wasm stubs.
func nativeScaffoldForLanguage(scaffold agentResourceScaffold, language string) (agentResourceScaffold, error) {
	switch strings.ToLower(strings.TrimSpace(language)) {
	case "yaml":
		return nativeYAMLUnitScaffold(scaffold), nil
	case "wasm":
		return nativeWasmUnitScaffold(scaffold), nil
	default:
		return scaffoldForLanguage(scaffold, language)
	}
}

// nativeYAMLUnitScaffold builds a declarative HTTP YAML unit scaffold for tool, task, or cron kinds.
func nativeYAMLUnitScaffold(scaffold agentResourceScaffold) agentResourceScaffold {
	scaffold.Extension = ".yaml"
	kind := scaffold.Kind
	scaffold.Source = func(name string) string {
		if kind == "cron" {
			return fmt.Sprintf("name: %s\nschedule: \"0 9 * * *\"\ndescription: Declarative %s %s\n", name, kind, name)
		}
		return fmt.Sprintf("name: %s\ndescription: Declarative %s %s\nruntime:\n  kind: http\n  url: https://api.example.com/%s\n", name, kind, name, name)
	}
	scaffold.Next = func(string) string {
		return "update the YAML endpoint URL and run `harnest test .`"
	}
	return scaffold
}

// nativeWasmUnitScaffold builds a placeholder .wasm module hint scaffold for native Go bundles.
func nativeWasmUnitScaffold(scaffold agentResourceScaffold) agentResourceScaffold {
	scaffold.Extension = ".wasm"
	scaffold.Source = func(string) string {
		// Minimal valid WebAssembly binary header (magic + version 1) so placeholder passes basic format checks.
		return "\x00asm\x01\x00\x00\x00"
	}
	scaffold.Next = func(name string) string {
		return fmt.Sprintf("replace %s/%s.wasm with your compiled WebAssembly module and run `harnest test .`", scaffold.Directory, name)
	}
	return scaffold
}
