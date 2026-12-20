// `harnest mcp`: inspects MCP tools, resources, and prompts natively in Go or via the Python runtime.
package main

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"sort"
	"strings"

	"github.com/spf13/cobra"
	"harnest.dev/harnest/engine"
	"harnest.dev/harnest/internal/agentir"
	"harnest.dev/harnest/internal/goruntime/contract"
	goruntimemcp "harnest.dev/harnest/internal/goruntime/mcp"
)

// mcpOperationFlags holds CLI options shared across `harnest mcp inspect|read|prompt`.
type mcpOperationFlags struct {
	project    string
	server     string
	jsonOutput bool
	promptArgs []string
	catalog    string
	cursor     string
}

// nativeMCPInspection summarizes the tools, resources, and prompts discovered on one native MCP server.
type nativeMCPInspection struct {
	Server    string                  `json:"server"`
	Transport string                  `json:"transport"`
	Tools     []contract.ToolSchema   `json:"tools"`
	Resources []goruntimemcp.Resource `json:"resources"`
	Prompts   []goruntimemcp.Prompt   `json:"prompts"`
}

// newMCPCommand inspects authored connections without compiling or invoking a model.
func (a *application) newMCPCommand() *cobra.Command {
	command := &cobra.Command{Use: "mcp", Short: "Discover MCP tools, resources, and prompts"}
	command.AddCommand(
		a.newMCPOperation("inspect [CLIENT]", cobra.MaximumNArgs(1)),
		a.newMCPOperation("read [CLIENT] URI", cobra.RangeArgs(1, 2)),
		a.newMCPOperation("prompt [CLIENT] NAME", cobra.RangeArgs(1, 2)),
	)
	return command
}

// newMCPOperation binds flags and dispatches MCP queries to the native Go client or Python runtime.
func (a *application) newMCPOperation(use string, validator cobra.PositionalArgs) *cobra.Command {
	var opts mcpOperationFlags
	command := &cobra.Command{
		Use:   use,
		Short: "Query a configured MCP connection",
		Args:  validator,
		RunE: func(command *cobra.Command, arguments []string) error {
			bundle, err := loadAgentBundle(opts.project)
			// Fail before dialing remote transports if the project root has no valid bundle config.
			if err != nil {
				return err
			}
			// Execute MCP discovery, resource reads, and prompt rendering natively in Go for Harnest bundles.
			if isNativeGoBundle(bundle) {
				return a.runNativeMCPOperation(command, bundle, opts, arguments)
			}
			return a.runPythonMCPOperation(command, bundle, opts, arguments)
		},
	}
	bindMCPOperationFlags(command, &opts)
	return command
}

// bindMCPOperationFlags attaches shared and subcommand-specific flags to an MCP operation command.
func bindMCPOperationFlags(command *cobra.Command, opts *mcpOperationFlags) {
	command.Flags().StringVar(&opts.project, "project", ".", "agent directory (default: current folder)")
	command.Flags().StringVar(&opts.server, "server", "", "configured MCP server ID")
	command.Flags().BoolVar(&opts.jsonOutput, "json", false, "emit compact machine-readable JSON")
	// Expose repeatable key=value template arguments only on `mcp prompt`.
	if command.Name() == "prompt" {
		command.Flags().StringArrayVar(&opts.promptArgs, "arg", nil, "prompt argument key=value (repeatable)")
	}
	// Expose catalog and pagination cursor filtering only on `mcp inspect`.
	if command.Name() == "inspect" {
		command.Flags().StringVar(&opts.catalog, "catalog", "", "list one catalog: tools, resources, resource-templates, or prompts")
		command.Flags().StringVar(&opts.cursor, "cursor", "", "nextCursor from the selected catalog")
	}
}

// runPythonMCPOperation preserves existing Python CLI forwarding for non-native frameworks.
func (a *application) runPythonMCPOperation(
	command *cobra.Command,
	bundle engine.Bundle,
	opts mcpOperationFlags,
	arguments []string,
) error {
	forwarded, err := resolvePythonMCPArguments(command.Name(), opts.server, arguments)
	// Enforce exact client and target identifiers before launching a Python interpreter.
	if err != nil {
		return err
	}
	python, err := a.agentPython(command, bundle, runtimeEnvironmentProfile)
	// Propagate Python environment resolution failures directly.
	if err != nil {
		return err
	}
	defer python.releaseLease()
	args := buildPythonMCPCLIArgs(command.Name(), bundle, opts, forwarded)
	return runPythonCLI(command.Context(), a, python, args, configuredEnvironment(bundle), command.InOrStdin(), command.OutOrStdout(), command.ErrOrStderr())
}

// resolvePythonMCPArguments normalizes optional --server and positional arguments into Python CLI positional order.
func resolvePythonMCPArguments(operation, serverFlag string, arguments []string) ([]string, error) {
	trimmedServer := strings.TrimSpace(serverFlag)
	// Inspect requires a single CLIENT argument on Python bundles.
	if operation == "inspect" {
		clientName, err := resolveSingleServerTarget(trimmedServer, arguments)
		// Reject missing or conflicting server identifiers on Python inspect calls.
		if err != nil || clientName == "" {
			if err != nil {
				return nil, err
			}
			return nil, fmt.Errorf("mcp inspect requires CLIENT or --server")
		}
		return []string{clientName}, nil
	}
	clientName, identifier, err := resolveServerAndIdentifier(trimmedServer, arguments, nil)
	// Surface missing CLIENT or conflicting --server flags on read/prompt calls.
	if err != nil {
		return nil, err
	}
	return []string{clientName, identifier}, nil
}

// buildPythonMCPCLIArgs assembles the argv slice forwarded to `python -m harnest.cli mcp ...`.
func buildPythonMCPCLIArgs(operation string, bundle engine.Bundle, opts mcpOperationFlags, forwarded []string) []string {
	args := append([]string{"mcp", operation}, forwarded...)
	args = append(args, "--project", bundle.Directory, "--framework", bundle.Config.Spec.Framework.Name)
	// Forward compact JSON toggle when requested.
	if opts.jsonOutput {
		args = append(args, "--json")
	}
	for _, value := range opts.promptArgs {
		args = append(args, "--arg", value)
	}
	// Forward catalog filter when non-empty.
	if opts.catalog != "" {
		args = append(args, "--catalog", opts.catalog)
	}
	// Forward pagination cursor when non-empty.
	if opts.cursor != "" {
		args = append(args, "--cursor", opts.cursor)
	}
	return args
}

// runNativeMCPOperation loads declared MCP servers from a native Go bundle and executes inspect, read, or prompt live.
func (a *application) runNativeMCPOperation(
	command *cobra.Command,
	bundle engine.Bundle,
	opts mcpOperationFlags,
	arguments []string,
) error {
	// Validate --cursor pairing up front matching v0.5.1 mcp_cli.py rules.
	if opts.cursor != "" && opts.catalog == "" {
		return fmt.Errorf("--cursor requires --catalog")
	}
	servers, err := a.loadNativeMCPServers(command, bundle)
	// Surface declarative YAML or MCP manifest discovery errors before connecting.
	if err != nil {
		return err
	}
	var payload any
	// Dispatch the requested MCP subcommand against the discovered server table.
	switch command.Name() {
	case "inspect":
		payload, err = executeNativeMCPInspect(command.Context(), servers, opts, arguments)
	case "read":
		payload, err = executeNativeMCPRead(command.Context(), servers, opts, arguments)
	case "prompt":
		payload, err = executeNativeMCPPrompt(command.Context(), servers, opts, arguments)
	default:
		return fmt.Errorf("unsupported mcp operation %q", command.Name())
	}
	// Propagate connection, JSON-RPC, or validation failures without writing partial output.
	if err != nil {
		return err
	}
	return writeNativeMCPJSON(command.OutOrStdout(), payload, opts.jsonOutput)
}

// loadNativeMCPServers discovers MCPServerSpec declarations from mcp/*, agent-plugins/*/mcp.json, agent.go, or agent.py.
func (a *application) loadNativeMCPServers(command *cobra.Command, bundle engine.Bundle) (map[string]agentir.MCPServerSpec, error) {
	applyBundleEnvDefaults(bundle.Config.Spec.Environment)
	hasExplicit := strings.TrimSpace(bundle.Config.Spec.Entrypoint) != ""
	// Synthesize zero-code single-agent documents directly when instructions.md is present without agent.go or agent.py.
	if shouldUseDeclarativeBundle(bundle, hasExplicit) {
		doc, err := agentir.LoadDeclarativeBundle(bundle.Directory, bundle.Config.Metadata.Name)
		// Propagate bundle synthesis errors before dialing MCP servers.
		if err != nil {
			return nil, err
		}
		return doc.MCPServers, nil
	}
	return a.emitHybridNativeMCPServers(command, bundle)
}

// emitHybridNativeMCPServers falls back to full IR emission when a native bundle uses a Go or Python entrypoint.
func (a *application) emitHybridNativeMCPServers(command *cobra.Command, bundle engine.Bundle) (map[string]agentir.MCPServerSpec, error) {
	tmpDir, err := os.MkdirTemp("", "harnest-mcp-ir-*")
	// Abort if a temporary directory cannot be allocated for IR inspection.
	if err != nil {
		return nil, err
	}
	defer os.RemoveAll(tmpDir)
	doc, err := a.emitBundleIR(command, bundle, tmpDir, filepath.Join(tmpDir, "agent-ir.json"), "")
	// Propagate Go app or Python IR emission errors cleanly.
	if err != nil {
		return nil, err
	}
	return doc.MCPServers, nil
}

// executeNativeMCPInspect connects to one or all configured MCP servers and collects discovered capabilities.
func executeNativeMCPInspect(
	ctx context.Context,
	servers map[string]agentir.MCPServerSpec,
	opts mcpOperationFlags,
	arguments []string,
) (any, error) {
	target, err := resolveSingleServerTarget(strings.TrimSpace(opts.server), arguments)
	// Reject conflicting --server and positional CLIENT arguments.
	if err != nil {
		return nil, err
	}
	// Inspect the requested server directly when explicitly named on the command line.
	if target != "" {
		spec, err := lookupConfiguredMCPServer(servers, target)
		// Report unknown MCP server names before opening connections.
		if err != nil {
			return nil, err
		}
		return inspectConnectedMCPServer(ctx, target, spec, opts.catalog)
	}
	return inspectAllConfiguredMCPServers(ctx, servers, opts.catalog)
}

// inspectAllConfiguredMCPServers inspects a sole server directly or returns a deterministic list across multiple servers.
func inspectAllConfiguredMCPServers(
	ctx context.Context,
	servers map[string]agentir.MCPServerSpec,
	catalog string,
) (any, error) {
	// Guide the user clearly when no MCP server is declared in the project or mcp/.
	if len(servers) == 0 {
		return nil, fmt.Errorf("no MCP servers configured in project")
	}
	ids := sortedMCPServerIDs(servers)
	// Unwrap single-server projects so `harnest mcp inspect` matches `harnest mcp inspect <id>`.
	if len(ids) == 1 {
		return inspectConnectedMCPServer(ctx, ids[0], servers[ids[0]], catalog)
	}
	results := make([]any, 0, len(ids))
	for _, id := range ids {
		item, err := inspectConnectedMCPServer(ctx, id, servers[id], catalog)
		// Stop immediately if any configured server fails handshake or discovery.
		if err != nil {
			return nil, err
		}
		results = append(results, item)
	}
	return map[string]any{"servers": results}, nil
}

// inspectConnectedMCPServer dials one MCP server, ensures transport teardown via defer, and queries catalogs.
func inspectConnectedMCPServer(
	ctx context.Context,
	serverID string,
	spec agentir.MCPServerSpec,
	catalog string,
) (any, error) {
	client, err := goruntimemcp.Connect(ctx, serverID, spec, nil)
	// Surface handshake, auth header env, or initial tools/list failures.
	if err != nil {
		return nil, err
	}
	defer client.Close()
	// Return only the single requested catalog when --catalog is set.
	if strings.TrimSpace(catalog) != "" {
		return inspectSelectedMCPCatalog(ctx, client, strings.TrimSpace(catalog))
	}
	resources, err := listOptionalMCPResources(ctx, client)
	// Propagate non-32601 transport or server errors from resources/list.
	if err != nil {
		return nil, err
	}
	prompts, err := listOptionalMCPPrompts(ctx, client)
	// Propagate non-32601 transport or server errors from prompts/list.
	if err != nil {
		return nil, err
	}
	return nativeMCPInspection{
		Server:    serverID,
		Transport: spec.Transport,
		Tools:     nonNilToolSchemas(client.Tools()),
		Resources: resources,
		Prompts:   prompts,
	}, nil
}

// inspectSelectedMCPCatalog queries a single MCP catalog selected via --catalog.
func inspectSelectedMCPCatalog(ctx context.Context, client *goruntimemcp.Client, catalog string) (any, error) {
	// Dispatch according to the v0.5.1 --catalog choices.
	switch catalog {
	case "tools":
		return map[string]any{"tools": nonNilToolSchemas(client.Tools())}, nil
	case "resources":
		resources, err := listOptionalMCPResources(ctx, client)
		// Propagate transport or protocol errors from resources/list.
		if err != nil {
			return nil, err
		}
		return map[string]any{"resources": resources}, nil
	case "resource-templates":
		return map[string]any{"resourceTemplates": []any{}}, nil
	case "prompts":
		prompts, err := listOptionalMCPPrompts(ctx, client)
		// Propagate transport or protocol errors from prompts/list.
		if err != nil {
			return nil, err
		}
		return map[string]any{"prompts": prompts}, nil
	default:
		return nil, fmt.Errorf("unsupported --catalog %q: expected tools, resources, resource-templates, or prompts", catalog)
	}
}

// executeNativeMCPRead connects to the target MCP server and reads a resource URI via resources/read.
func executeNativeMCPRead(
	ctx context.Context,
	servers map[string]agentir.MCPServerSpec,
	opts mcpOperationFlags,
	arguments []string,
) (any, error) {
	serverID, uri, err := resolveServerAndIdentifier(strings.TrimSpace(opts.server), arguments, servers)
	// Reject ambiguous or missing server/URI arguments before connecting.
	if err != nil {
		return nil, err
	}
	spec, err := lookupConfiguredMCPServer(servers, serverID)
	// Report unknown MCP server names clearly.
	if err != nil {
		return nil, err
	}
	client, err := goruntimemcp.Connect(ctx, serverID, spec, nil)
	// Propagate transport or auth failures immediately.
	if err != nil {
		return nil, err
	}
	defer client.Close()
	contents, err := client.ReadResource(ctx, uri)
	// Surface resources/read RPC errors directly.
	if err != nil {
		return nil, err
	}
	// Normalize empty slice so JSON output encodes [] rather than null.
	if contents == nil {
		contents = []goruntimemcp.ResourceContent{}
	}
	return map[string]any{"contents": contents}, nil
}

// executeNativeMCPPrompt validates --arg pairs, connects to the target MCP server, and renders a prompt via prompts/get.
func executeNativeMCPPrompt(
	ctx context.Context,
	servers map[string]agentir.MCPServerSpec,
	opts mcpOperationFlags,
	arguments []string,
) (any, error) {
	parsedArgs, err := parseMCPPromptArguments(opts.promptArgs)
	// Reject malformed or duplicate --arg entries before opening network sockets.
	if err != nil {
		return nil, err
	}
	serverID, promptName, err := resolveServerAndIdentifier(strings.TrimSpace(opts.server), arguments, servers)
	// Reject ambiguous or missing server/prompt arguments.
	if err != nil {
		return nil, err
	}
	spec, err := lookupConfiguredMCPServer(servers, serverID)
	// Report unknown MCP server names clearly.
	if err != nil {
		return nil, err
	}
	client, err := goruntimemcp.Connect(ctx, serverID, spec, nil)
	// Propagate transport or auth failures immediately.
	if err != nil {
		return nil, err
	}
	defer client.Close()
	res, err := client.GetPrompt(ctx, promptName, parsedArgs)
	// Surface prompts/get RPC errors directly.
	if err != nil {
		return nil, err
	}
	// Normalize empty message slice so JSON output encodes [] rather than null.
	if res.Messages == nil {
		res.Messages = []goruntimemcp.PromptMessage{}
	}
	return res, nil
}

// parseMCPPromptArguments parses repeatable key=value flags while preserving embedded '=' characters in values.
func parseMCPPromptArguments(values []string) (map[string]any, error) {
	// Return nil when no prompt arguments were supplied so prompts/get omits empty maps cleanly.
	if len(values) == 0 {
		return nil, nil
	}
	parsed := make(map[string]any, len(values))
	for _, raw := range values {
		key, val, ok := strings.Cut(raw, "=")
		// Reject missing '=', empty keys, or duplicate keys matching v0.5.1 validation semantics.
		if !ok || key == "" {
			return nil, fmt.Errorf("each --arg must be a unique non-empty key=value")
		}
		// Refuse duplicate keys so prompt arguments remain unambiguous.
		if _, exists := parsed[key]; exists {
			return nil, fmt.Errorf("each --arg must be a unique non-empty key=value")
		}
		parsed[key] = val
	}
	return parsed, nil
}

// resolveSingleServerTarget reconciles optional --server and up to one positional CLIENT argument.
func resolveSingleServerTarget(serverFlag string, arguments []string) (string, error) {
	// Return --server directly when no positional CLIENT was given.
	if len(arguments) == 0 {
		return serverFlag, nil
	}
	positional := strings.TrimSpace(arguments[0])
	// Reject conflicting server names when both --server and positional CLIENT are supplied.
	if serverFlag != "" && serverFlag != positional {
		return "", fmt.Errorf("conflicting MCP server targets %q (--server) and %q (positional)", serverFlag, positional)
	}
	return positional, nil
}

// resolveServerAndIdentifier resolves (serverID, targetIdentifier) from 1 or 2 positional arguments plus optional --server.
func resolveServerAndIdentifier(
	serverFlag string,
	arguments []string,
	servers map[string]agentir.MCPServerSpec,
) (string, string, error) {
	// Two positional arguments supply CLIENT and URI/NAME explicitly.
	if len(arguments) == 2 {
		positionalServer := strings.TrimSpace(arguments[0])
		// Reject conflicting --server and positional CLIENT values.
		if serverFlag != "" && serverFlag != positionalServer {
			return "", "", fmt.Errorf("conflicting MCP server targets %q (--server) and %q (positional)", serverFlag, positionalServer)
		}
		return positionalServer, arguments[1], nil
	}
	// One positional argument supplies URI/NAME and uses --server or a sole configured native server.
	if serverFlag != "" {
		return serverFlag, arguments[0], nil
	}
	// Infer the server automatically when a native project configures exactly one MCP server.
	if len(servers) == 1 {
		ids := sortedMCPServerIDs(servers)
		return ids[0], arguments[0], nil
	}
	return "", "", fmt.Errorf("specify CLIENT positionally or via --server")
}

// lookupConfiguredMCPServer fetches serverID from servers or returns a descriptive not-found error.
func lookupConfiguredMCPServer(servers map[string]agentir.MCPServerSpec, serverID string) (agentir.MCPServerSpec, error) {
	spec, ok := servers[serverID]
	// Guide the caller with available server IDs when the requested client does not exist.
	if !ok {
		if len(servers) == 0 {
			return agentir.MCPServerSpec{}, fmt.Errorf("configured MCP client %q not found (no MCP servers configured)", serverID)
		}
		return agentir.MCPServerSpec{}, fmt.Errorf(
			"configured MCP client %q not found (available: %s)",
			serverID,
			strings.Join(sortedMCPServerIDs(servers), ", "),
		)
	}
	return spec, nil
}

// sortedMCPServerIDs returns map keys in deterministic lexicographical order.
func sortedMCPServerIDs(servers map[string]agentir.MCPServerSpec) []string {
	ids := make([]string, 0, len(servers))
	for id := range servers {
		ids = append(ids, id)
	}
	sort.Strings(ids)
	return ids
}

// listOptionalMCPResources calls resources/list and treats JSON-RPC -32601 (method not found) as an empty catalog.
func listOptionalMCPResources(ctx context.Context, client *goruntimemcp.Client) ([]goruntimemcp.Resource, error) {
	resources, err := client.ListResources(ctx)
	// Servers without resource support return JSON-RPC -32601; treat as zero resources during inspection.
	if err != nil {
		if isMCPMethodNotFound(err) {
			return []goruntimemcp.Resource{}, nil
		}
		return nil, err
	}
	// Normalize nil slice to empty slice for consistent JSON array marshaling.
	if resources == nil {
		return []goruntimemcp.Resource{}, nil
	}
	return resources, nil
}

// listOptionalMCPPrompts calls prompts/list and treats JSON-RPC -32601 (method not found) as an empty catalog.
func listOptionalMCPPrompts(ctx context.Context, client *goruntimemcp.Client) ([]goruntimemcp.Prompt, error) {
	prompts, err := client.ListPrompts(ctx)
	// Servers without prompt support return JSON-RPC -32601; treat as zero prompts during inspection.
	if err != nil {
		if isMCPMethodNotFound(err) {
			return []goruntimemcp.Prompt{}, nil
		}
		return nil, err
	}
	// Normalize nil slice to empty slice for consistent JSON array marshaling.
	if prompts == nil {
		return []goruntimemcp.Prompt{}, nil
	}
	return prompts, nil
}

// isMCPMethodNotFound reports whether err represents a JSON-RPC 2.0 -32601 method-not-found error.
func isMCPMethodNotFound(err error) bool {
	return err != nil && strings.Contains(err.Error(), "mcp rpc error -32601:")
}

// nonNilToolSchemas normalizes a nil tool slice to an empty slice so JSON encodes [] instead of null.
func nonNilToolSchemas(tools []contract.ToolSchema) []contract.ToolSchema {
	// Return an empty non-nil slice when no tools were discovered.
	if tools == nil {
		return []contract.ToolSchema{}
	}
	return tools
}

// writeNativeMCPJSON formats value as compact JSON (--json) or readable 2-space indented JSON matching v0.5.1 mcp_cli.py.
func writeNativeMCPJSON(out io.Writer, value any, compact bool) error {
	var buf bytes.Buffer
	enc := json.NewEncoder(&buf)
	enc.SetEscapeHTML(false)
	// Pretty-print for interactive terminal output when --json was not passed.
	if !compact {
		enc.SetIndent("", "  ")
	}
	// Abort before writing to stdout if serialization fails.
	if err := enc.Encode(value); err != nil {
		return err
	}
	_, err := out.Write(buf.Bytes())
	return err
}
