// `harnest add`: the parent command, `add mcp`, and the shared scaffolds behind each `harnest add <kind> NAME`.

package main

import (
	"fmt"
	"net/url"
	"os"
	"path/filepath"
	"regexp"
	"strings"

	"github.com/spf13/cobra"

	"harnest.dev/harnest/engine"
)

var agentResourceNamePattern = regexp.MustCompile(`^[a-z][a-z0-9_-]{0,62}$`)
var environmentVariableNamePattern = regexp.MustCompile(`^[A-Z_][A-Z0-9_]*$`)
var httpHeaderNamePattern = regexp.MustCompile("^[!#$%&'*+.^_`|~0-9A-Za-z-]+$")

var pythonReservedNames = map[string]bool{
	"and": true, "as": true, "assert": true, "async": true, "await": true,
	"break": true, "class": true, "continue": true, "def": true, "del": true,
	"elif": true, "else": true, "except": true, "finally": true, "for": true,
	"from": true, "global": true, "if": true, "import": true, "in": true,
	"is": true, "lambda": true, "nonlocal": true, "not": true, "or": true,
	"pass": true, "raise": true, "return": true, "try": true, "while": true,
	"with": true, "yield": true,
}

type agentResourceScaffold struct {
	Kind        string
	Directory   string
	Description string
	ManagedOnly bool
	Source      func(string) string
	Next        func(string) string
	// Extension is the source file suffix; empty means Python (.py).
	Extension string
}

// fileExtension returns the scaffold's source suffix, defaulting to Python.
func (s agentResourceScaffold) fileExtension() string {
	// Treat an unset extension as the default Python scaffold suffix.
	if s.Extension == "" {
		return ".py"
	}
	return s.Extension
}

type addMCPOptions struct {
	Project     string
	URL         string
	Transport   string
	TokenEnv    string
	TokenHeader string
	TokenPrefix string
	OAuth       bool
	OAuthScopes []string
}

// newAddCommand groups incremental resource scaffolds for minimal agents.
func (a *application) newAddCommand() *cobra.Command {
	command := &cobra.Command{
		Use:   "add",
		Short: "Add one capability to an existing Harnest agent",
		Long: `Add one named, compiler-valid resource without replacing authored files.

New files use the language chosen with harnest init --lang.

Start with harnest init <agent> --minimal, then add only the capabilities the
agent needs. Harnest recreates a deleted optional folder when required. Use the
dedicated extensions, agent-plugins, and skills commands for packaged resources.`,
	}
	for _, scaffold := range agentResourceScaffolds() {
		command.AddCommand(a.newAddResourceCommand(scaffold))
	}
	command.AddCommand(a.newAddMCPCommand())
	command.AddCommand(a.newAddEvalCommand())
	command.AddCommand(a.newAddCronCommand())
	return command
}

// newAddMCPCommand scaffolds one remote connection without accepting secret values.
func (a *application) newAddMCPCommand() *cobra.Command {
	options := addMCPOptions{}
	command := &cobra.Command{
		Use:   "mcp NAME",
		Short: "Add a remote MCP client connection",
		Long: `Add a Streamable HTTP or legacy SSE MCP connection to a managed agent.

The command stores only an environment-variable reference, never a token value.
Choose the destination header and token prefix to match the server's auth scheme.`,
		Example: `  harnest add mcp catalog --url https://mcp.example.com/mcp --token-env CATALOG_MCP_TOKEN
  harnest add mcp internal --url https://mcp.example.com/mcp --token-env INTERNAL_KEY --token-header X-API-Key --token-prefix=
  harnest add mcp github --url https://api.githubcopilot.com/mcp/ --oauth --oauth-scope repo`,
		Args: cobra.ExactArgs(1),
		RunE: func(command *cobra.Command, arguments []string) error {
			// Reject invalid URL, transport, token-env, or OAuth combinations before writing YAML.
			if err := options.validate(
				command.Flags().Changed("token-header"),
				command.Flags().Changed("token-prefix"),
			); err != nil {
				return err
			}
			created, normalized, err := addMCPResource(
				options, arguments[0],
			)
			if err != nil {
				return err
			}
			fmt.Fprintf(command.OutOrStdout(), "Added mcp %q at %s\n", normalized, created)
			printAddMCPNextStep(command, options, normalized)
			return nil
		},
	}
	flags := command.Flags()
	flags.StringVar(&options.Project, "project", ".", "Harnest agent root containing config.yaml")
	flags.StringVar(&options.URL, "url", "", "remote MCP server URL")
	flags.StringVar(&options.Transport, "transport", "streamable-http", "HTTP transport: streamable-http or sse")
	flags.StringVar(&options.TokenEnv, "token-env", "", "environment variable containing the token")
	flags.StringVar(&options.TokenHeader, "token-header", "Authorization", "HTTP header that receives the token")
	flags.StringVar(&options.TokenPrefix, "token-prefix", "Bearer ", "text placed before the token; use --token-prefix= for a raw token")
	flags.BoolVar(&options.OAuth, "oauth", false, "enable per-user OAuth 2.1 authorization-code + PKCE flow")
	flags.StringArrayVar(&options.OAuthScopes, "oauth-scope", nil, "OAuth scope to request (repeatable; requires --oauth)")
	return command
}

// printAddMCPNextStep prints tailored post-scaffold guidance for OAuth, token-env, or public MCP connections.
func printAddMCPNextStep(command *cobra.Command, options addMCPOptions, name string) {
	// Point OAuth servers to the user-scoped start route rather than a shared env var.
	if options.OAuth {
		fmt.Fprintf(
			command.OutOrStdout(),
			"Next: run `harnest serve .` and authorize users via POST /mcp/%s/oauth/start\n",
			name,
		)
		return
	}
	// Public MCP servers need no exported credentials before running tests.
	if options.TokenEnv == "" {
		fmt.Fprintln(command.OutOrStdout(), "Next: run `harnest test .` from the agent folder")
		return
	}
	fmt.Fprintf(
		command.OutOrStdout(),
		"Next: export %s, then run `harnest test .` from the agent folder\n",
		options.TokenEnv,
	)
}

// validate rejects unsafe or ineffective remote MCP settings before filesystem writes.
func (options addMCPOptions) validate(headerChanged, prefixChanged bool) error {
	if err := validateRemoteMCPURL(options.URL); err != nil {
		return err
	}
	if options.Transport != "streamable-http" && options.Transport != "sse" {
		return fmt.Errorf("--transport must be streamable-http or sse")
	}
	// Validate OAuth flags and mutual exclusion with static bearer tokens before checking token flags.
	if err := options.validateOAuth(); err != nil {
		return err
	}
	return options.validateToken(headerChanged, prefixChanged)
}

// validateOAuth verifies OAuth scope syntax and rejects mixing per-user OAuth with static token-env credentials.
func (options addMCPOptions) validateOAuth() error {
	// Require --oauth whenever --oauth-scope is supplied so scopes are never silently ignored.
	if len(options.OAuthScopes) > 0 && !options.OAuth {
		return fmt.Errorf("--oauth-scope requires --oauth")
	}
	// Prevent combining per-user OAuth 2.1 with a shared static token-env header.
	if options.OAuth && options.TokenEnv != "" {
		return fmt.Errorf("--oauth cannot be combined with --token-env")
	}
	for _, scope := range options.OAuthScopes {
		// Reject blank scopes before rendering mcp/<name>.yaml.
		if strings.TrimSpace(scope) == "" {
			return fmt.Errorf("--oauth-scope entries must be non-empty")
		}
	}
	return nil
}

// validateToken keeps auth settings explicit while allowing public MCP servers.
func (options addMCPOptions) validateToken(headerChanged, prefixChanged bool) error {
	if options.TokenEnv == "" {
		if headerChanged || prefixChanged {
			return fmt.Errorf("--token-header and --token-prefix require --token-env")
		}
		return nil
	}
	if !environmentVariableNamePattern.MatchString(options.TokenEnv) {
		return fmt.Errorf("--token-env must name an uppercase environment variable")
	}
	if !httpHeaderNamePattern.MatchString(options.TokenHeader) {
		return fmt.Errorf("--token-header must be a valid HTTP header name")
	}
	if len(options.TokenPrefix) > 128 || strings.ContainsAny(options.TokenPrefix, "\r\n") {
		return fmt.Errorf("--token-prefix must be at most 128 characters without newlines")
	}
	return nil
}

// validateRemoteMCPURL permits explicit HTTP transports without embedded credentials.
func validateRemoteMCPURL(raw string) error {
	if raw == "" || raw != strings.TrimSpace(raw) {
		return fmt.Errorf("--url must be a non-empty HTTP or HTTPS URL")
	}
	parsed, err := url.ParseRequestURI(raw)
	if err != nil || parsed.Host == "" || (parsed.Scheme != "http" && parsed.Scheme != "https") {
		return fmt.Errorf("--url must be a valid HTTP or HTTPS URL")
	}
	if parsed.User != nil {
		return fmt.Errorf("--url must not contain credentials; use --token-env")
	}
	return nil
}

// addMCPResource writes a secret-free declarative mcp/<name>.yaml connection file.
func addMCPResource(options addMCPOptions, requestedName string) (string, string, error) {
	return addNativeMCPResource(options, requestedName)
}

// newAddResourceCommand binds shared project and collision policy to one kind.
func (a *application) newAddResourceCommand(
	scaffold agentResourceScaffold,
) *cobra.Command {
	var project string
	command := &cobra.Command{
		Use:   scaffold.Kind + " NAME",
		Short: scaffold.Description,
		Args:  cobra.ExactArgs(1),
		RunE: func(command *cobra.Command, arguments []string) error {
			return runAddResource(command, scaffold, project, arguments[0])
		},
	}
	command.Flags().StringVar(
		&project, "project", ".", "Harnest agent root containing config.yaml",
	)
	return command
}

// runAddResource dispatches subagent folders, lifecycle files, and tools or tasks in the project's language.
func runAddResource(
	command *cobra.Command,
	scaffold agentResourceScaffold,
	project, requestedName string,
) error {
	// Scaffold zero-YAML subagent folders (subagents/<name>/instructions.md) for native Go bundles.
	if scaffold.Kind == "subagent" && isNativeProjectRoot(project) {
		created, normalized, err := addNativeSubagentResource(project, requestedName)
		// Surface directory validation or collision errors before printing confirmation.
		if err != nil {
			return err
		}
		fmt.Fprintf(command.OutOrStdout(), "Added subagent %q at %s\n", normalized, created)
		fmt.Fprintf(command.OutOrStdout(), "Next: customize %s; the root agent discovers and attaches it automatically\n", created)
		return nil
	}
	// Lifecycle hooks have their own templates and next steps.
	if scaffold.Kind == "lifecycle" {
		return runAddLifecycleResource(command, scaffold, project, requestedName)
	}
	chosen := scaffold
	// A subagent folder outside a loadable project only reaches the project check below.
	if scaffold.Kind == "tool" || scaffold.Kind == "task" {
		chosen = unitScaffold(scaffold, projectLanguage(project), unitOptions{})
	}
	created, normalized, err := addUnitResource(command.OutOrStdout(), project, requestedName, chosen)
	// Propagate validation or duplicate-unit errors directly.
	if err != nil {
		return err
	}
	fmt.Fprintf(command.OutOrStdout(), "Added %s %q at %s\n", chosen.Kind, normalized, created)
	// Print language-specific or kind-specific next steps when provided.
	if chosen.Next != nil {
		fmt.Fprintf(command.OutOrStdout(), "Next: %s\n", chosen.Next(normalized))
	}
	return nil
}

// addAgentResource validates project ownership before creating one public file.
func addAgentResource(
	project, requestedName string,
	scaffold agentResourceScaffold,
) (string, string, error) {
	root, err := validatedAgentProject(project)
	if err != nil {
		return "", "", err
	}
	name, err := normalizedAgentResourceName(requestedName)
	if err != nil {
		return "", "", err
	}
	if err := validateAgentResourceCompatibility(root, scaffold); err != nil {
		return "", "", err
	}
	created, err := createAgentResourceFile(root, scaffold, name)
	if err != nil {
		return "", "", err
	}
	return created, name, nil
}

// normalizedAgentResourceName maps CLI kebab-case to one safe Python export.
func normalizedAgentResourceName(requested string) (string, error) {
	if requested != strings.TrimSpace(requested) || !agentResourceNamePattern.MatchString(requested) {
		return "", fmt.Errorf(
			"resource name %q must begin with a lowercase letter and contain only lowercase letters, numbers, hyphens, or underscores",
			requested,
		)
	}
	name := strings.ReplaceAll(requested, "-", "_")
	if pythonReservedNames[name] {
		return "", fmt.Errorf("resource name %q is reserved by Python", requested)
	}
	return name, nil
}

// validateAgentResourceCompatibility prevents scaffolding ignored or invalid code.
func validateAgentResourceCompatibility(
	root string, scaffold agentResourceScaffold,
) error {
	bundle, err := engine.LoadBundle(root)
	if err != nil {
		return fmt.Errorf("load Harnest agent before adding %s: %w", scaffold.Kind, err)
	}
	mode := bundle.Config.Spec.Framework.EffectiveMode()
	if scaffold.ManagedOnly && mode != "managed" {
		return fmt.Errorf("harnest add %s requires managed mode", scaffold.Kind)
	}
	return nil
}

// createAgentResourceFile creates an absent optional directory without overwriting.
func createAgentResourceFile(
	root string, scaffold agentResourceScaffold, name string,
) (created string, returnErr error) {
	directory := filepath.Join(root, scaffold.Directory)
	createdDirectory, err := prepareAgentResourceDirectory(directory, scaffold.Directory)
	if err != nil {
		return "", err
	}
	if createdDirectory {
		defer func() {
			if returnErr != nil {
				_ = os.Remove(directory)
			}
		}()
	}
	destination := filepath.Join(directory, name+scaffold.fileExtension())
	// Prevent duplicate unit names across languages (e.g., refund.py and refund.go).
	if err := rejectExistingUnit(directory, scaffold.Kind, name); err != nil {
		return "", err
	}
	if err := createScaffoldFile(destination, scaffold.Source(name)); err != nil {
		return "", err
	}
	return destination, nil
}

// rejectExistingUnit refuses a name already taken in any unit language so one
// folder never defines colliding units across Python, Go, TypeScript, or JS.
func rejectExistingUnit(directory, kind, name string) error {
	for _, extension := range unitSourceExtensions {
		existing := filepath.Join(directory, name+extension)
		// Fail closed on any existing file or unexpected filesystem stat failure.
		if _, err := os.Lstat(existing); err == nil {
			return fmt.Errorf("%s %q already exists at %s", kind, name, existing)
		} else if !os.IsNotExist(err) {
			return fmt.Errorf("inspect %s destination: %w", kind, err)
		}
	}
	return nil
}

// prepareAgentResourceDirectory rejects linked roots before optional recreation.
func prepareAgentResourceDirectory(path, label string) (bool, error) {
	if err := validateLocalPackageRoot(path, label); err != nil {
		return false, err
	}
	if _, err := os.Lstat(path); err == nil {
		return false, nil
	} else if !os.IsNotExist(err) {
		return false, fmt.Errorf("inspect target %s directory: %w", label, err)
	}
	if err := os.Mkdir(path, 0o755); err != nil {
		return false, fmt.Errorf("create target %s directory: %w", label, err)
	}
	return true, nil
}

// agentResourceScaffolds defines the intentionally small incremental surface.
func agentResourceScaffolds() []agentResourceScaffold {
	return []agentResourceScaffold{
		{
			Kind: "tool", Directory: "tools", ManagedOnly: true,
			Description: "Add a managed model tool",
			Next: func(string) string {
				return "implement the tool body and run `harnest test .` from the agent folder"
			},
		},
		{
			Kind: "subagent", Directory: "subagents", ManagedOnly: true,
			Description: "Add a managed subagent folder",
			Source: func(name string) string {
				return fmt.Sprintf("Handle delegated tasks for %s concisely and accurately.\n", name)
			},
			Next: func(string) string {
				return "customize instructions.md; Harnest discovers and attaches it automatically"
			},
		},
		{
			Kind: "task", Directory: "tasks",
			Description: "Add a queued application task",
			Next: func(string) string {
				return "run `harnest test .` to validate the task unit"
			},
		},
		{
			Kind: "lifecycle", Directory: "lifecycle",
			Description: "Add an application lifecycle hook",
			Source:      renderGoLifecycleSource,
			Next: func(string) string {
				return "customize the lifecycle phase in lifecycle/ and run `harnest test .`"
			},
		},
	}
}
