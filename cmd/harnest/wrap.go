// `harnest wrap`: scaffolds a non-invasive config.yaml wrapping an existing ADK or LangGraph agent under Harnest governance.
package main

import (
	"fmt"
	"os"
	"path/filepath"
	"strings"

	"github.com/spf13/cobra"
)

// newWrapCommand registers `harnest wrap` to wrap an existing ADK or LangGraph directory without editing user Python code.
func (a *application) newWrapCommand() *cobra.Command {
	var framework, entrypoint, name string
	var commandArgs []string
	var force bool
	command := &cobra.Command{
		Use:   "wrap AGENT_DIR",
		Short: "Wrap an existing ADK or LangGraph agent under Harnest Pack governance over stdio",
		Args:  cobra.ExactArgs(1),
		RunE: func(cmd *cobra.Command, args []string) error {
			return runWrapCommand(cmd, args[0], framework, entrypoint, name, commandArgs, force)
		},
	}
	command.Flags().StringVar(&framework, "framework", "adk", "external framework: adk, langgraph, or custom")
	command.Flags().StringVar(&entrypoint, "entrypoint", "", "target module:symbol (e.g. my_agent.agent:root_agent)")
	command.Flags().StringVar(&name, "name", "", "DNS-label agent name (defaults to directory name)")
	command.Flags().StringSliceVar(&commandArgs, "command", nil, "explicit stdio command vector (optional for adk/langgraph)")
	command.Flags().BoolVar(&force, "force", false, "overwrite an existing config.yaml")
	return command
}

// runWrapCommand validates wrap flags and writes a minimal config.yaml declaring spec.adapter.
func runWrapCommand(cmd *cobra.Command, dir, framework, entrypoint, name string, commandArgs []string, force bool) error {
	fw, err := validateWrapFlags(framework, entrypoint, commandArgs)
	if err != nil {
		return err
	}
	agentName := resolveWrapAgentName(dir, name)
	if err := os.MkdirAll(dir, 0o755); err != nil {
		return err
	}
	return writeWrapFiles(cmd, dir, agentName, fw, strings.TrimSpace(entrypoint), commandArgs, force)
}

// validateWrapFlags checks supported frameworks and required entrypoint or command arguments.
func validateWrapFlags(framework, entrypoint string, commandArgs []string) (string, error) {
	fw := strings.ToLower(strings.TrimSpace(framework))
	if fw != "adk" && fw != "langgraph" && fw != "custom" {
		return "", fmt.Errorf("--framework must be adk, langgraph, or custom")
	}
	if (fw == "adk" || fw == "langgraph") && strings.TrimSpace(entrypoint) == "" && len(commandArgs) == 0 {
		return "", fmt.Errorf("--entrypoint or --command is required for framework %q", fw)
	}
	if fw == "custom" && len(commandArgs) == 0 {
		return "", fmt.Errorf("--command is required for framework %q", fw)
	}
	return fw, nil
}

// resolveWrapAgentName returns explicit name or normalizes the target directory basename.
func resolveWrapAgentName(dir, name string) string {
	if trimmed := strings.TrimSpace(name); trimmed != "" {
		return trimmed
	}
	return normalizeWrapName(filepath.Base(dir))
}

// writeWrapFiles writes config.yaml and a default agent-card.yaml when absent.
func writeWrapFiles(cmd *cobra.Command, dir, agentName, fw, entrypoint string, commandArgs []string, force bool) error {
	configPath := filepath.Join(dir, "config.yaml")
	// Protect existing authoring configs unless the operator explicitly opted into --force.
	if !force {
		if _, err := os.Stat(configPath); err == nil {
			return fmt.Errorf("%s already exists (pass --force to overwrite)", configPath)
		}
	}
	content := renderWrapConfigYAML(agentName, fw, entrypoint, commandArgs)
	if err := os.WriteFile(configPath, []byte(content), 0o644); err != nil {
		return err
	}
	cardPath := filepath.Join(dir, "agent-card.yaml")
	// Generate a minimal agent-card.yaml only when missing so wrapped repos pass engine.LoadBundle immediately.
	if _, err := os.Stat(cardPath); os.IsNotExist(err) {
		card := fmt.Sprintf("name: %s\ndescription: Wrapped %s agent governed by Harnest.\nversion: 0.1.0\ndefaultInputModes: [text]\ndefaultOutputModes: [text]\ncapabilities:\n  streaming: true\n", agentName, fw)
		if err := os.WriteFile(cardPath, []byte(card), 0o644); err != nil {
			return err
		}
	}
	fmt.Fprintf(cmd.OutOrStdout(), "Wrapped %s (%s) at %s\n", agentName, fw, configPath)
	fmt.Fprintf(cmd.OutOrStdout(), "Next: install %s in your Python env and run: harnest serve %s --pack ./your-pack\n", wrapperPackageHint(fw), dir)
	return nil
}

// normalizeWrapName converts a directory basename into a valid lowercase DNS-label agent name.
func normalizeWrapName(base string) string {
	lower := strings.ToLower(strings.TrimSpace(base))
	var b strings.Builder
	for _, r := range lower {
		if (r >= 'a' && r <= 'z') || (r >= '0' && r <= '9') {
			b.WriteRune(r)
		} else {
			b.WriteByte('-')
		}
	}
	out := strings.Trim(b.String(), "-")
	if out == "" || out[0] < 'a' || out[0] > 'z' {
		return "wrapped-agent"
	}
	return out
}

// renderWrapConfigYAML formats a clean declarative config.yaml using spec.adapter.
func renderWrapConfigYAML(name, framework, entrypoint string, commandArgs []string) string {
	var b strings.Builder
	fmt.Fprintf(&b, "apiVersion: harnest.dev/v1alpha1\nkind: Agent\nmetadata:\n  name: %s\nspec:\n  interfaces:\n    cli: true\n  adapter:\n    framework: %s\n", name, framework)
	if entrypoint != "" {
		fmt.Fprintf(&b, "    entrypoint: %s\n", entrypoint)
	}
	if len(commandArgs) > 0 {
		b.WriteString("    command:\n")
		for _, arg := range commandArgs {
			fmt.Fprintf(&b, "      - %q\n", arg)
		}
	}
	return b.String()
}

// wrapperPackageHint names the unified decoupled wrapper package extra for operator guidance.
func wrapperPackageHint(framework string) string {
	switch framework {
	case "adk":
		return "harnest-wrapper[adk]"
	case "langgraph":
		return "harnest-wrapper[langgraph]"
	default:
		return "your stdio LoopProtocol v1.1 command"
	}
}
