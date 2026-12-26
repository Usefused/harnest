// `harnest run`: sends one message to a native Harnest agent and prints the reply.
package main

import (
	"fmt"
	"io"
	"os"
	"strings"

	"github.com/spf13/cobra"

	"harnest.dev/harnest/engine"
)

const maxRunMessageBytes = 4 * 1024 * 1024

// newRunCommand invokes a compiled native agent locally without introducing an HTTP boundary.
func (a *application) newRunCommand() *cobra.Command {
	var session string
	var output string
	var packs []string
	command := &cobra.Command{
		Use:   "run AGENT_DIR [MESSAGE]",
		Short: "Compile an agent and invoke it locally",
		Args:  cobra.RangeArgs(1, 2),
		RunE: func(command *cobra.Command, arguments []string) error {
			message, err := resolveRunMessage(arguments[1:], command.InOrStdin())
			if err != nil {
				return err
			}
			options := runOptions{session: session, output: output, packs: packs}
			if err := options.validate(command.Flags().Changed("session")); err != nil {
				return err
			}
			bundle, err := loadAgentBundle(arguments[0])
			if err != nil {
				return err
			}
			// Enforce explicit opt-in before exposing local CLI invocation.
			if !bundle.Config.Spec.Interfaces.CLI {
				return fmt.Errorf("agent CLI is disabled; set spec.interfaces.cli: true in config.yaml")
			}
			return a.runBundle(command, bundle, message, options)
		},
	}
	command.Flags().StringVar(&session, "session", "", "persistent session identifier")
	command.Flags().StringVar(&output, "output", "text", "output format: text, json, or ndjson")
	command.Flags().StringSliceVar(&packs, "governance", nil, "folder with company rules and hooks that the agent cannot relax (repeatable)")
	return command
}

type runOptions struct {
	session string
	output  string
	packs   []string
}

// validate rejects ambiguous session or format values before compilation begins.
func (o runOptions) validate(sessionChanged bool) error {
	// Reject an explicit empty --session flag so session identity stays unambiguous.
	if sessionChanged && strings.TrimSpace(o.session) == "" {
		return fmt.Errorf("--session cannot be empty")
	}
	switch o.output {
	case "text", "json", "ndjson":
		return nil
	default:
		return fmt.Errorf("--output must be text, json, or ndjson")
	}
}

// resolveRunMessage accepts exactly one input source while treating terminal stdin as absent.
func resolveRunMessage(positional []string, stdin io.Reader) (string, error) {
	// Fall back to stdin when no positional prompt argument was supplied.
	if len(positional) == 0 {
		return readRequiredRunMessage(stdin)
	}
	message := positional[0]
	// Reject blank positional messages rather than calling the model with empty input.
	if strings.TrimSpace(message) == "" {
		return "", fmt.Errorf("MESSAGE cannot be empty")
	}
	provided, err := stdinHasRunMessage(stdin)
	if err != nil {
		return "", err
	}
	// Disallow combining positional MESSAGE with redirected file input.
	if provided {
		return "", fmt.Errorf("MESSAGE and stdin are mutually exclusive")
	}
	return message, nil
}

// stdinHasRunMessage inspects only regular files so open CI pipes never block.
func stdinHasRunMessage(stdin io.Reader) (bool, error) {
	if file, ok := stdin.(*os.File); ok {
		info, err := file.Stat()
		if err != nil {
			return false, fmt.Errorf("inspect stdin: %w", err)
		}
		// Ignore non-regular stdin streams (pipes/TTYs) when a positional message was provided.
		if !info.Mode().IsRegular() {
			return false, nil
		}
	}
	contents, err := readBoundedRunMessage(stdin)
	if err != nil {
		return false, fmt.Errorf("read MESSAGE from stdin: %w", err)
	}
	return strings.TrimSpace(string(contents)) != "", nil
}

// readRequiredRunMessage normalizes the conventional trailing newline from shell pipes.
func readRequiredRunMessage(stdin io.Reader) (string, error) {
	contents, err := readBoundedRunMessage(stdin)
	if err != nil {
		return "", fmt.Errorf("read MESSAGE from stdin: %w", err)
	}
	message := string(contents)
	// Require non-whitespace input when no positional prompt argument was supplied.
	if strings.TrimSpace(message) == "" {
		return "", fmt.Errorf("MESSAGE is required as an argument or on stdin")
	}
	message = strings.TrimSuffix(message, "\n")
	return strings.TrimSuffix(message, "\r"), nil
}

// readBoundedRunMessage caps local prompt input at 4 MiB.
func readBoundedRunMessage(stdin io.Reader) ([]byte, error) {
	contents, err := io.ReadAll(io.LimitReader(stdin, maxRunMessageBytes+1))
	if err != nil {
		return nil, err
	}
	// Fail fast before allocating unbounded prompt strings.
	if len(contents) > maxRunMessageBytes {
		return nil, fmt.Errorf("MESSAGE exceeds the 4 MiB limit")
	}
	return contents, nil
}

// runBundle executes a native Harnest loop bundle directly in-process.
func (a *application) runBundle(command *cobra.Command, bundle engine.Bundle, message string, options runOptions) error {
	return a.runNativeBundle(command, bundle, message, options)
}
