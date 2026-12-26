// Scaffolds native Go bundle resources (mcp/*.yaml, subagents/*/instructions.md, lifecycle hooks, and yaml/wasm units).
package main

import (
	"fmt"
	"os"
	"path/filepath"
	"strings"

	"harnest.dev/harnest/engine"
)

// isNativeProjectRoot reports whether project points to a valid Harnest loop bundle.
func isNativeProjectRoot(project string) bool {
	_, err := engine.LoadBundle(project)
	return err == nil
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
