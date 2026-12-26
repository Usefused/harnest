// Translates the actions of the browser into Harnest commands. The browser never sends a command line.
package studio

import (
	"context"
	"encoding/json"
	"net/http"
	"os"
	"os/exec"
	"path/filepath"
	"strconv"
	"strings"
	"time"
)

// commandRequest holds the choices of every action. Each action reads only its own.
type commandRequest struct {
	Action         string `json:"action"`
	Project        string `json:"project"`
	Name           string `json:"name"`
	Kind           string `json:"kind"`
	Directory      string `json:"directory"`
	Language       string `json:"language"`
	Profile        string `json:"profile"`
	EvalTrajectory string `json:"eval_trajectory"`
	Port           int    `json:"port"`
	Input          string `json:"input"`
	URL            string `json:"url"`
	TokenEnv       string `json:"token_env"`
	Metric         string `json:"metric"`
	Schedule       string `json:"schedule"`
	Target         string `json:"target"`
	Task           string `json:"task"`
	AgentManaged   bool   `json:"agent_managed"`
}

// buildCommandArgs returns the arguments, the project and whether the command keeps running.
func (s *Server) buildCommandArgs(body commandRequest) ([]string, string, bool, error) {
	if body.Action == "init" {
		return s.buildInitArgs(body)
	}
	dir, err := s.resolveProjectDir(body.Project)
	if err != nil {
		return nil, "", false, err
	}
	args, err := buildProjectArgs(dir, body)
	return args, body.Project, body.Action == "serve", err
}

// buildProjectArgs covers the actions that work on an existing project.
func buildProjectArgs(dir string, body commandRequest) ([]string, error) {
	switch body.Action {
	case "add":
		return buildAddArgs(dir, body)
	case "compile":
		return []string{"compile", dir, "--output", filepath.Join(dir, ".harnest", "build")}, nil
	case "test":
		return []string{"test", dir}, nil
	case "smoke":
		return []string{"test", dir, "--smoke"}, nil
	case "eval":
		return buildEvalArgs(dir, body.EvalTrajectory), nil
	case "sync":
		return []string{"units", "sync", "--project", dir}, nil
	case "run":
		return []string{"run", "--", dir, body.Input}, nil
	case "serve":
		return buildServeArgs(dir, body.Port)
	case "install-extension":
		return buildInstallArgs(dir, body.Name)
	default:
		return nil, invalid("Studio has no action %q.", body.Action)
	}
}

// buildInitArgs creates an agent in a new folder, in the language the user chose.
func (s *Server) buildInitArgs(body commandRequest) ([]string, string, bool, error) {
	parent := s.workspace
	if strings.TrimSpace(body.Directory) != "" {
		var err error
		if parent, err = selectedFolder(body.Directory); err != nil {
			return nil, "", false, err
		}
	}
	target, err := newAgentFolder(parent, body.Name)
	if err != nil {
		return nil, "", false, err
	}
	args := []string{"init", target}
	// A company CLI creates every agent from its original, which decides the language and content.
	if s.cfg.AgentPack {
		return args, s.registerProject(target), false, nil
	}
	if body.Language != "" && body.Language != "zero-code" {
		args = append(args, "--lang", body.Language)
	}
	if body.Profile == "minimal" || body.Profile == "example" {
		args = append(args, "--"+body.Profile)
	}
	return args, s.registerProject(target), false, nil
}

// newAgentFolder returns the folder of a new agent, which must not exist yet.
func newAgentFolder(parent, name string) (string, error) {
	if !agentNamePattern.MatchString(name) {
		return "", invalid("Use a name with lowercase letters, digits and hyphens that starts with a letter.")
	}
	target := filepath.Join(parent, name)
	if _, err := os.Lstat(target); err == nil {
		return "", conflict("%s already exists. Open it instead, or choose another name.", target)
	}
	return target, nil
}

// buildAddArgs uses the same command as the terminal, so Studio creates the same files in the project's language.
func buildAddArgs(dir string, body commandRequest) ([]string, error) {
	if item, ok := findCatalogItem(body.Kind); !ok || !item.Command {
		return nil, invalid("Studio cannot add %q with a command.", body.Kind)
	}
	if !componentNamePattern.MatchString(body.Name) {
		return nil, invalid("Use a name with lowercase letters, digits, - or _ that starts with a letter.")
	}
	if body.Kind == "extension" {
		return []string{"extensions", "init", body.Name, "--project", dir}, nil
	}
	args := []string{"add", body.Kind, body.Name, "--project", dir}
	switch body.Kind {
	case "mcp":
		args = append(args, "--url", body.URL)
		if body.TokenEnv != "" {
			args = append(args, "--token-env", body.TokenEnv)
		}
	case "eval":
		args = append(args, "--metric", body.Metric)
	case "cron":
		args = append(args, cronFlags(body)...)
	}
	return args, nil
}

// cronFlags turns the trigger that the user chose into the flags of `harnest add cron`.
func cronFlags(body commandRequest) []string {
	if body.Target == "" || body.Target == "schedule" {
		return []string{"--schedule", body.Schedule}
	}
	flags := []string{"--dynamic"}
	switch body.Target {
	case "task":
		flags = append(flags, "--task", body.Task)
	case "prompt":
		flags = append(flags, "--agent-turn")
	}
	if body.AgentManaged {
		flags = append(flags, "--agent-managed")
	}
	return flags
}

// buildEvalArgs runs the evaluations, optionally with exact tool calls.
func buildEvalArgs(dir, trajectory string) []string {
	args := []string{"test", dir, "--evals"}
	if trajectory == "strict" {
		args = append(args, "--eval-trajectory", "strict")
	}
	return args
}

// buildServeArgs serves the agent on this computer only.
func buildServeArgs(dir string, port int) ([]string, error) {
	if port < 1024 || port > 65535 {
		return nil, invalid("Choose a port between 1024 and 65535.")
	}
	return []string{"serve", dir, "--port", strconv.Itoa(port)}, nil
}

// buildInstallArgs copies an extension folder from this computer into the agent.
func buildInstallArgs(dir, source string) ([]string, error) {
	folder, err := selectedFolder(source)
	if err != nil {
		return nil, err
	}
	return []string{"extensions", "install", folder, "--project", dir}, nil
}

// evaluationMetrics asks the CLI for its metrics, so Studio offers exactly what `harnest add eval` accepts.
func (s *Server) evaluationMetrics(r *http.Request) (any, error) {
	bin, err := s.resolveCLIBinary()
	if err != nil {
		return nil, err
	}
	ctx, cancel := context.WithTimeout(r.Context(), 15*time.Second)
	defer cancel()
	output, err := exec.CommandContext(ctx, bin, "add", "eval", "--list-metrics").Output()
	if err != nil {
		return nil, upstream("Harnest could not list its evaluation metrics.")
	}
	var metrics []struct {
		ID      string `json:"id"`
		Label   string `json:"label"`
		Backend string `json:"backend"`
	}
	if err := json.Unmarshal(output, &metrics); err != nil {
		return nil, upstream("Harnest returned an unreadable list of evaluation metrics.")
	}
	return map[string]any{"metrics": metrics}, nil
}
