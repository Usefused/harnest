// Renders Go starter scaffolds for `harnest init --lang go`, `harnest add lifecycle`, and `harnest extensions init --lang go`.
package main

import (
	"fmt"
	"path/filepath"
	"strings"

	sdkgo "github.com/usefused/harnest/sdk/go"
	"harnest.dev/harnest/internal/agentscaffold"
	"harnest.dev/harnest/internal/pysource"
)

// renderNativeStarterConfigYAML renders config.yaml for zero-boilerplate native agents or Go agent.go bundles.
func renderNativeStarterConfigYAML(name, title, lang string) string {
	entrypointLine := ""
	// Declare spec.entrypoint only when scaffolding a programmatic Go agent.go root.
	if lang == "go" {
		entrypointLine = "  entrypoint: agent:RootAgent\n"
	}
	return fmt.Sprintf(`apiVersion: harnest.dev/v1alpha1
kind: Agent
metadata:
  name: %s
  displayName: %s
spec:
  framework:
    name: %s
%s  interfaces:
    cli: true
  # Set your OpenAI-compatible endpoint and model before making live calls.
  environment:
    OPENAI_MODEL: %s
    OPENAI_BASE_URL: %s
`, name, title, nativeFrameworkName, entrypointLine, agentscaffold.ExampleModel, agentscaffold.ExampleBaseURL)
}

// renderNativeStarterAgentCardYAML renders the default A2A 1.0 agent-card.yaml for native Harnest bundles.
func renderNativeStarterAgentCardYAML(name string) string {
	return fmt.Sprintf(`name: %s
description: Native Go Fused agent %s
version: 1.0.0
supportedInterfaces:
  - url: http://127.0.0.1:1907/a2a
    protocolBinding: JSONRPC
    protocolVersion: "1.0"
defaultInputModes: [text/plain]
defaultOutputModes: [text/plain]
skills:
  - id: default
    name: Default
    description: General assistance
    tags: [general]
`, name, name)
}

// addNativeGoRootFiles adds go.mod and agent.go to the init file map when --lang go is requested.
func addNativeGoRootFiles(files map[string]string, name string) {
	files["go.mod"] = pysource.Render("add/go.mod.tmpl", map[string]any{"Module": packageName(name)})
	files["agent.go"] = renderNativeStarterAgentGo(agentscaffold.Identifier(name))
}

// renderNativeStarterAgentGo emits the starter agent.go file exporting RootAgent.
func renderNativeStarterAgentGo(identifier string) string {
	return fmt.Sprintf(`// Root agent configuration for this Fused Harnest bundle.
package agent

import "github.com/usefused/harnest/sdk/go/harnest"

// RootAgent configures the root Harnest agent for this bundle.
var RootAgent = harnest.NewAgent(harnest.AgentConfig{
	Name:        %q,
	Model:       harnest.FromOpenAIEnvironment(),
	Description: "Helpful assistant.",
	History:     "session",
})
`, identifier)
}

// addNativeExampleAssetsForLanguage populates --example assets, adding Go tools, lifecycle, and extension samples for --lang go.
func addNativeExampleAssetsForLanguage(files map[string]string, agentName, lang string) {
	addNativeExampleAssets(files, agentName)
	// Leave non-Go example profiles with the inert _example.py and _example.yaml hints.
	if lang != "go" {
		return
	}
	delete(files, "tools/_example.py")
	files["tools/echo.go"] = renderNativeExampleEchoToolGo()
	files["lifecycle/starter.go"] = renderGoLifecycleSource("starter")
	files["extensions/_example/extension.yaml"] = extensionManifestScaffoldForLanguage("_example", "go", nil, nil)
	files["extensions/_example/extension.go"] = extensionGoScaffold("_example")
}

// renderNativeExampleEchoToolGo returns a starter Go tool for `harnest init --lang go --example`.
func renderNativeExampleEchoToolGo() string {
	return `// Echo starter tool for Fused Harnest bundles.
package tools

import "github.com/usefused/harnest/sdk/go/harnest"

// EchoInput carries a message string to echo back to the caller.
type EchoInput struct {
	Message string ` + "`json:\"message\" desc:\"Message to echo\"`" + `
}

// Echo returns the supplied message verbatim.
var Echo = harnest.NewTool(func(ctx *harnest.Ctx, in EchoInput) (any, error) {
	return map[string]string{"echo": in.Message}, nil
})
`
}

// renderNativeGoFolderUnitSource renders a native Go tool, task, cron, or hook file importing sdk/go/harnest.
func renderNativeGoFolderUnitSource(kind, name, schedule string) string {
	ident := snakeToGoIdent(strings.ReplaceAll(name, "-", "_"))
	switch kind {
	case "task":
		return fmt.Sprintf(`// Task %s for this Fused Harnest bundle.
package tasks

import "github.com/usefused/harnest/sdk/go/harnest"

// %sInput carries the payload for %s.
type %sInput struct {
	Value string `+"`json:\"value\" desc:\"Task input value\"`"+`
}

// %s executes background work on the default queue.
var %s = harnest.NewTask(func(ctx *harnest.Ctx, in %sInput) (any, error) {
	return map[string]any{"status": "completed", "value": in.Value}, nil
})
`, name, ident, name, ident, ident, ident, ident)
	case "cron":
		return fmt.Sprintf(`// Scheduled job %s for this Fused Harnest bundle.
package cron

import "github.com/usefused/harnest/sdk/go/harnest"

// %s runs on its configured UTC cron schedule.
var %s = harnest.NewCron(%q, func(ctx *harnest.Ctx) (any, error) {
	return map[string]any{"status": "completed"}, nil
})
`, name, ident, ident, schedule)
	case "hook":
		return fmt.Sprintf(`// Private hook %s for this Fused Harnest bundle.
package hooks

import "github.com/usefused/harnest/sdk/go/harnest"

// %s handles private runtime hook invocations.
var %s = harnest.NewHookFunc(func(ctx *harnest.Ctx) (any, error) {
	return map[string]any{}, nil
})
`, name, ident, ident)
	default:
		return fmt.Sprintf(`// Tool %s for this Fused Harnest bundle.
package tools

import "github.com/usefused/harnest/sdk/go/harnest"

// %sInput carries the input arguments for %s.
type %sInput struct {
	Query string `+"`json:\"query\" desc:\"Input query\"`"+`
}

// %s handles model tool invocations.
var %s = harnest.NewTool(func(ctx *harnest.Ctx, in %sInput) (any, error) {
	return map[string]any{"result": in.Query}, nil
})
`, name, ident, name, ident, ident, ident, ident)
	}
}

// renderGoLifecycleSource emits a lifecycle/<name>.go file registering harnest.AfterAgent.
func renderGoLifecycleSource(name string) string {
	return fmt.Sprintf(`// Lifecycle hook %s for this Fused Harnest bundle.
package lifecycle

import (
	"context"

	"github.com/usefused/harnest/sdk/go/harnest"
)

func init() {
	// Register an observational post-invocation lifecycle hook on the default Harnest registry.
	harnest.AfterAgent(func(ctx context.Context, ac *harnest.AgentContext) error {
		return nil
	})
}
`, name)
}

// extensionGoScaffold emits extensions/<name>/extension.go registering a Go Harnest Extension.
func extensionGoScaffold(name string) string {
	return fmt.Sprintf(`// Application-local %s Harnest Extension for Fused.
package extension

import "github.com/usefused/harnest/sdk/go/harnest"

// Extension owns reusable capabilities, tools, MCP connections, or lifecycle hooks for %s.
var Extension = harnest.NewExtension(%q, "0.1.0")

func init() {
	// Register this extension with the process-wide Harnest app registry on import.
	harnest.RegisterExtension(Extension)
}
`, name, name, name)
}

// extractNativeGoSDKForInit extracts the embedded Go SDK into <directory>/.harnest/sdk/go during `harnest init --lang go`.
func extractNativeGoSDKForInit(directory string) error {
	return ensureNativeGoSDKExtracted(directory)
}

// ensureNativeGoSDKExtracted writes the embedded Go SDK into <root>/.harnest/sdk/go so gopls and offline builds succeed.
func ensureNativeGoSDKExtracted(root string) error {
	target := filepath.Join(root, ".harnest", "sdk", "go")
	// Propagate filesystem write errors if the embedded Go SDK cannot be materialized.
	if err := sdkgo.ExtractTo(target); err != nil {
		return fmt.Errorf("extract Go SDK into %s: %w", target, err)
	}
	return nil
}

// ensureNativeGoProjectManifestAndSDK creates go.mod when absent and extracts .harnest/sdk/go into root.
func ensureNativeGoProjectManifestAndSDK(root string) error {
	_, err := ensureFiles(root, map[string]string{"go.mod": "add/go.mod.tmpl"})
	// Abort before extracting SDK files if go.mod inspection or creation failed.
	if err != nil {
		return err
	}
	return ensureNativeGoSDKExtracted(root)
}
