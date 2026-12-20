// Package sandbox implements a pure-Go Docker sandbox executor honoring IR SandboxSpec limits and file staging.
package sandbox

import (
	"bytes"
	"context"
	"encoding/base64"
	"errors"
	"fmt"
	"io/fs"
	"os"
	"os/exec"
	"path/filepath"
	"strconv"
	"strings"
	"sync/atomic"
	"time"

	"harnest.dev/harnest/internal/agentir"
	"harnest.dev/harnest/internal/goruntime/contract"
)

const (
	defaultSandboxImage   = "python:3.12-slim"
	defaultTimeoutSeconds = 30
	defaultMaxOutputBytes = 1024 * 1024
)

// CommandResult captures stdout, stderr, and exit code produced by a CommandRunner invocation.
type CommandResult struct {
	ExitCode int
	Stdout   []byte
	Stderr   []byte
}

// CommandRunner executes a container CLI invocation; injectable for deterministic unit tests.
type CommandRunner func(ctx context.Context, name string, args []string) (CommandResult, error)

// DockerExecutor implements contract.SandboxExecutor using docker run with IR-enforced limits.
type DockerExecutor struct {
	specs  map[string]agentir.SandboxSpec
	runner CommandRunner
}

// NewDockerExecutor creates a DockerExecutor for the declared SandboxSpec map and optional custom runner.
func NewDockerExecutor(specs map[string]agentir.SandboxSpec, runner CommandRunner) *DockerExecutor {
	copied := make(map[string]agentir.SandboxSpec, len(specs))
	for k, v := range specs {
		copied[k] = v
	}
	// Default to invoking the local docker binary when tests do not supply a fake runner.
	if runner == nil {
		runner = defaultCommandRunner
	}
	return &DockerExecutor{specs: copied, runner: runner}
}

var dockerNameSeq atomic.Uint64

// Run executes req.Code inside a temporary scratch directory mounted into the named sandbox profile.
func (e *DockerExecutor) Run(ctx context.Context, req contract.SandboxRunRequest) (contract.SandboxRunResult, error) {
	spec, ok := e.specs[req.Name]
	// Reject invocations referencing an undeclared sandbox profile.
	if !ok {
		return contract.SandboxRunResult{}, fmt.Errorf("unknown sandbox profile %q", req.Name)
	}
	// Validate structured network policy before creating scratch directories or running docker.
	netPol, err := ToContractNetworkPolicy(spec)
	if err != nil {
		return contract.SandboxRunResult{}, err
	}
	workDir, err := os.MkdirTemp("", "harnest-sandbox-*")
	if err != nil {
		return contract.SandboxRunResult{}, fmt.Errorf("create sandbox scratch dir: %w", err)
	}
	defer os.RemoveAll(workDir)

	staged, err := stageInputFiles(workDir, req.Files, scratchByteLimit(spec.Budget))
	if err != nil {
		return contract.SandboxRunResult{}, err
	}
	timeout := effectiveTimeout(spec, req.TimeoutSeconds)
	runCtx, cancel := context.WithTimeout(ctx, timeout)
	defer cancel()

	containerName := fmt.Sprintf("harnest-sbx-%d-%d", time.Now().UnixNano(), dockerNameSeq.Add(1))
	args := insertContainerName(buildDockerArgs(spec, netPol, workDir, req.Code), containerName)
	// Start an embedded egress proxy when allowlist or private-network blocking requires enforcement.
	if netPol.Mode == contract.SandboxNetworkAllowlist || (netPol.Mode == contract.SandboxNetworkUnrestricted && netPol.BlockPrivateNetworks) {
		proxy, proxyErr := startEgressProxy(netPol)
		if proxyErr != nil {
			return contract.SandboxRunResult{}, proxyErr
		}
		defer proxy.Close()
		args = injectProxyEnvArgs(args, proxy.URL())
	}
	cmdRes, err := e.runner(runCtx, "docker", args)
	// Force-remove the named container on timeout or cancellation so orphaned processes do not linger.
	if runCtx.Err() != nil {
		cleanupCtx, cleanupCancel := context.WithTimeout(context.Background(), 5*time.Second)
		_, _ = e.runner(cleanupCtx, "docker", []string{"rm", "-f", containerName})
		cleanupCancel()
	}
	return finalizeRunResult(spec, workDir, staged, cmdRes, runCtx.Err(), err)
}

// insertContainerName inserts "--name <containerName>" immediately after "run --rm" in docker arguments.
func insertContainerName(args []string, containerName string) []string {
	if strings.TrimSpace(containerName) == "" || len(args) < 2 {
		return args
	}
	out := make([]string, 0, len(args)+2)
	out = append(out, args[:2]...)
	out = append(out, "--name", containerName)
	out = append(out, args[2:]...)
	return out
}

// scratchByteLimit returns the configured scratch byte cap or 0 when unrestricted.
func scratchByteLimit(budget *agentir.SandboxBudgetSpec) int64 {
	if budget != nil && budget.ScratchBytes != nil && *budget.ScratchBytes > 0 {
		return *budget.ScratchBytes
	}
	return 0
}

// stageInputFiles decodes base64 input files into workDir while rejecting path traversal and scratch overflows.
func stageInputFiles(workDir string, files []contract.SandboxFile, maxScratchBytes int64) (map[string]struct{}, error) {
	staged := make(map[string]struct{}, len(files))
	var totalBytes int64
	for _, f := range files {
		cleanName, err := validateScratchFilename(f.Name)
		if err != nil {
			return nil, err
		}
		data, err := base64.StdEncoding.DecodeString(f.ContentBase64)
		if err != nil {
			return nil, fmt.Errorf("decode sandbox file %q: %w", f.Name, err)
		}
		totalBytes += int64(len(data))
		// Enforce ScratchBytes before writing files so oversized inputs fail closed.
		if maxScratchBytes > 0 && totalBytes > maxScratchBytes {
			return nil, fmt.Errorf("sandbox input files exceed scratch_bytes limit (%d)", maxScratchBytes)
		}
		target := filepath.Join(workDir, cleanName)
		if err := os.MkdirAll(filepath.Dir(target), 0o755); err != nil {
			return nil, err
		}
		if err := os.WriteFile(target, data, 0o600); err != nil {
			return nil, err
		}
		staged[cleanName] = struct{}{}
	}
	return staged, nil
}

// validateScratchFilename rejects empty, absolute, or upward-traversing filenames before staging.
func validateScratchFilename(name string) (string, error) {
	cleaned := filepath.Clean(strings.TrimSpace(name))
	if cleaned == "" || cleaned == "." || filepath.IsAbs(cleaned) || cleaned == ".." || strings.HasPrefix(cleaned, ".."+string(filepath.Separator)) {
		return "", fmt.Errorf("invalid sandbox filename %q", name)
	}
	return cleaned, nil
}

// buildDockerArgs constructs hardened docker run arguments reflecting structured network policy and budget flags.
func buildDockerArgs(spec agentir.SandboxSpec, netPol contract.SandboxNetworkPolicy, workDir, code string) []string {
	args := []string{
		"run", "--rm",
		"--volume", workDir + ":/work",
		"--workdir", "/work",
	}
	args = appendNetworkFlags(args, netPol)
	args = appendBudgetFlags(args, spec.Budget)
	image := defaultSandboxImage
	if spec.Image != nil && strings.TrimSpace(*spec.Image) != "" {
		image = strings.TrimSpace(*spec.Image)
	}
	interp, flag := sandboxInterpreter(spec.Language)
	return append(args, image, interp, flag, code)
}

// sandboxInterpreter maps SandboxSpec.Language to the container entrypoint interpreter, defaulting to sh -c.
func sandboxInterpreter(language *string) (string, string) {
	// Default to POSIX shell when no explicit language is declared.
	if language == nil {
		return "sh", "-c"
	}
	switch strings.ToLower(strings.TrimSpace(*language)) {
	case "python", "python3", "py":
		return "python3", "-c"
	default:
		return "sh", "-c"
	}
}

// injectProxyEnvArgs inserts HTTP_PROXY/HTTPS_PROXY flags right before the image/command positional arguments.
func injectProxyEnvArgs(args []string, proxyURL string) []string {
	// Guard against short argument slices missing image/command trailer.
	if proxyURL == "" || len(args) < 4 {
		return args
	}
	split := len(args) - 4
	out := make([]string, 0, len(args)+8)
	out = append(out, args[:split]...)
	out = append(out,
		"--env", "HTTP_PROXY="+proxyURL,
		"--env", "HTTPS_PROXY="+proxyURL,
		"--env", "http_proxy="+proxyURL,
		"--env", "https_proxy="+proxyURL,
	)
	out = append(out, args[split:]...)
	return out
}

// appendBudgetFlags adds CPU, memory, PID, and scratch tmpfs limits when declared in SandboxBudgetSpec.
func appendBudgetFlags(args []string, budget *agentir.SandboxBudgetSpec) []string {
	if budget == nil {
		return args
	}
	if budget.CPU != nil && *budget.CPU > 0 {
		args = append(args, "--cpus", strconv.FormatFloat(*budget.CPU, 'f', -1, 64))
	}
	if budget.MemoryBytes != nil && *budget.MemoryBytes > 0 {
		args = append(args, "--memory", strconv.FormatInt(*budget.MemoryBytes, 10))
	}
	if budget.PIDs != nil && *budget.PIDs > 0 {
		args = append(args, "--pids-limit", strconv.Itoa(*budget.PIDs))
	}
	if budget.ScratchBytes != nil && *budget.ScratchBytes > 0 {
		args = append(args, "--tmpfs", fmt.Sprintf("/tmp:rw,noexec,nosuid,size=%d", *budget.ScratchBytes))
	}
	return args
}

// effectiveTimeout resolves the execution deadline from spec and request override.
func effectiveTimeout(spec agentir.SandboxSpec, reqSeconds int) time.Duration {
	sec := defaultTimeoutSeconds
	if spec.TimeoutSeconds != nil && *spec.TimeoutSeconds > 0 {
		sec = *spec.TimeoutSeconds
	}
	// Allow callers to tighten timeout per run without exceeding the profile cap.
	if reqSeconds > 0 && reqSeconds < sec {
		sec = reqSeconds
	}
	return time.Duration(sec) * time.Second
}

// effectiveMaxOutputBytes returns the configured stdout/stderr cap or a safe default.
func effectiveMaxOutputBytes(spec agentir.SandboxSpec) int64 {
	if spec.MaxOutputBytes != nil && *spec.MaxOutputBytes > 0 {
		return *spec.MaxOutputBytes
	}
	return defaultMaxOutputBytes
}

// finalizeRunResult enforces output caps, classifies canonical terminal statuses, and collects newly created files.
func finalizeRunResult(spec agentir.SandboxSpec, workDir string, staged map[string]struct{}, cmdRes CommandResult, ctxErr, runErr error) (contract.SandboxRunResult, error) {
	if res, done := classifyContextStatus(ctxErr); done {
		return res, ctxErr
	}
	// Also classify context errors surfaced directly by an injected runner when runCtx was not cancelled.
	if res, done := classifyContextStatus(runErr); done {
		return res, runErr
	}
	maxBytes := effectiveMaxOutputBytes(spec)
	// Fail explicitly on stdout/stderr overflow rather than silently truncating output.
	if exceedsOutputLimit(cmdRes, maxBytes) {
		return contract.SandboxRunResult{
			Status:   contract.SandboxStatusOutputLimitExceeded,
			ExitCode: cmdRes.ExitCode,
		}, fmt.Errorf("sandbox output exceeded maxOutputBytes (%d)", maxBytes)
	}
	stdout, stderr := string(cmdRes.Stdout), string(cmdRes.Stderr)
	if runErr != nil && cmdRes.ExitCode == 0 {
		return contract.SandboxRunResult{Status: contract.SandboxStatusFailed, ExitCode: -1, Stdout: stdout, Stderr: stderr}, runErr
	}
	outFiles, err := collectOutputFiles(workDir, staged)
	if err != nil {
		return contract.SandboxRunResult{}, err
	}
	status := contract.SandboxStatusSucceeded
	if cmdRes.ExitCode != 0 {
		status = contract.SandboxStatusFailed
	}
	return contract.SandboxRunResult{
		Status:   status,
		ExitCode: cmdRes.ExitCode,
		Stdout:   stdout,
		Stderr:   stderr,
		Files:    outFiles,
	}, nil
}

// classifyContextStatus maps deadline expiry and cancellation context errors to canonical statuses.
func classifyContextStatus(ctxErr error) (contract.SandboxRunResult, bool) {
	if errors.Is(ctxErr, context.DeadlineExceeded) {
		return contract.SandboxRunResult{Status: contract.SandboxStatusTimedOut, ExitCode: -1}, true
	}
	if errors.Is(ctxErr, context.Canceled) {
		return contract.SandboxRunResult{Status: contract.SandboxStatusCancelled, ExitCode: -1}, true
	}
	return contract.SandboxRunResult{}, false
}

// exceedsOutputLimit reports whether stdout or stderr exceeded maxBytes.
func exceedsOutputLimit(cmdRes CommandResult, maxBytes int64) bool {
	if maxBytes <= 0 {
		return false
	}
	return int64(len(cmdRes.Stdout)) > maxBytes || int64(len(cmdRes.Stderr)) > maxBytes
}

// collectOutputFiles reads files written inside workDir that were not part of the staged inputs.
func collectOutputFiles(workDir string, staged map[string]struct{}) ([]contract.SandboxFile, error) {
	var out []contract.SandboxFile
	err := filepath.WalkDir(workDir, func(path string, d fs.DirEntry, err error) error {
		if err != nil || d.IsDir() {
			return err
		}
		rel, err := filepath.Rel(workDir, path)
		if err != nil {
			return err
		}
		if _, wasInput := staged[rel]; wasInput {
			return nil
		}
		data, err := os.ReadFile(path)
		if err != nil {
			return err
		}
		out = append(out, contract.SandboxFile{
			Name:          filepath.ToSlash(rel),
			ContentBase64: base64.StdEncoding.EncodeToString(data),
		})
		return nil
	})
	return out, err
}

// defaultCommandRunner invokes the host docker CLI using exec.CommandContext.
func defaultCommandRunner(ctx context.Context, name string, args []string) (CommandResult, error) {
	cmd := exec.CommandContext(ctx, name, args...)
	var stdout, stderr bytes.Buffer
	cmd.Stdout = &stdout
	cmd.Stderr = &stderr
	err := cmd.Run()
	exitCode := 0
	if err != nil {
		var exitErr *exec.ExitError
		if errors.As(err, &exitErr) {
			exitCode = exitErr.ExitCode()
			return CommandResult{ExitCode: exitCode, Stdout: stdout.Bytes(), Stderr: stderr.Bytes()}, nil
		}
		return CommandResult{ExitCode: -1, Stdout: stdout.Bytes(), Stderr: stderr.Bytes()}, err
	}
	return CommandResult{ExitCode: exitCode, Stdout: stdout.Bytes(), Stderr: stderr.Bytes()}, nil
}
