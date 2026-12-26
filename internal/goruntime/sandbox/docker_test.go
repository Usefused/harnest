// Package sandbox tests DockerExecutor flag enforcement, canonical statuses, network policy, scratch limits, and Registry grants.
package sandbox

import (
	"context"
	"encoding/base64"
	"errors"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"harnest.dev/harnest/internal/agentir"
	"harnest.dev/harnest/internal/goruntime/contract"
)

// TestDockerExecutorFlagsFilesAndLimits verifies budget/network/scratch flags, staging/collection, and canonical succeeded status.
func TestDockerExecutorFlagsFilesAndLimits(t *testing.T) {
	cpu := 0.5
	mem := int64(256 * 1024 * 1024)
	pids := 64
	scratch := int64(1024)
	maxOut := int64(64)
	netPol := "off"
	timeout := 10
	img := "alpine:3.20"

	var gotArgs []string
	exec := NewDockerExecutor(map[string]agentir.SandboxSpec{
		"iso": {
			Name:           "iso",
			Provider:       "docker",
			Image:          &img,
			NetworkPolicy:  &netPol,
			TimeoutSeconds: &timeout,
			MaxOutputBytes: &maxOut,
			Budget:         &agentir.SandboxBudgetSpec{CPU: &cpu, MemoryBytes: &mem, PIDs: &pids, ScratchBytes: &scratch},
		},
	}, func(_ context.Context, name string, args []string) (CommandResult, error) {
		if name != "docker" {
			t.Fatalf("expected docker command, got %q", name)
		}
		gotArgs = append([]string(nil), args...)
		// Locate mounted scratch dir and emit a generated output file.
		workDir := extractMountedDir(args)
		_ = os.WriteFile(filepath.Join(workDir, "result.txt"), []byte("created"), 0o600)
		return CommandResult{ExitCode: 0, Stdout: []byte("0123456789"), Stderr: []byte("err")}, nil
	})

	res, err := exec.Run(context.Background(), contract.SandboxRunRequest{
		Name:  "iso",
		Code:  "echo hi",
		Files: []contract.SandboxFile{{Name: "in.txt", ContentBase64: base64.StdEncoding.EncodeToString([]byte("hello"))}},
	})
	if err != nil {
		t.Fatalf("Run failed: %v", err)
	}
	assertDockerResultAndFlags(t, res, gotArgs)
	// Oversized input files exceeding ScratchBytes must fail closed before executing docker.
	big := base64.StdEncoding.EncodeToString(make([]byte, 2048))
	if _, err := exec.Run(context.Background(), contract.SandboxRunRequest{
		Name:  "iso",
		Files: []contract.SandboxFile{{Name: "big.bin", ContentBase64: big}},
	}); err == nil {
		t.Fatalf("expected ScratchBytes rejection for oversized staged files")
	}
}

// extractMountedDir parses the host path from the --volume <host>:/work docker flag.
func extractMountedDir(args []string) string {
	for i := 0; i+1 < len(args); i++ {
		if args[i] == "--volume" {
			return strings.TrimSuffix(args[i+1], ":/work")
		}
	}
	return ""
}

// assertDockerResultAndFlags validates canonical succeeded status, collected output file, and hardened docker arguments.
func assertDockerResultAndFlags(t *testing.T, res contract.SandboxRunResult, args []string) {
	t.Helper()
	if res.Status != contract.SandboxStatusSucceeded || res.Stdout != "0123456789" {
		t.Fatalf("expected succeeded result, got %+v", res)
	}
	if len(res.Files) != 1 || res.Files[0].Name != "result.txt" {
		t.Fatalf("expected only newly created result.txt, got %+v", res.Files)
	}
	joined := strings.Join(args, " ")
	for _, want := range []string{"--network none", "--cpus 0.5", "--memory 268435456", "--pids-limit 64", "--tmpfs /tmp:rw,noexec,nosuid,size=1024", "alpine:3.20"} {
		if !strings.Contains(joined, want) {
			t.Fatalf("missing flag %q in %q", want, joined)
		}
	}
}

// TestDockerExecutorCanonicalStatuses verifies output_limit_exceeded, failed, timed_out, cancelled, and traversal rejection.
func TestDockerExecutorCanonicalStatuses(t *testing.T) {
	maxOut := int64(5)
	timeout := 1
	exec := NewDockerExecutor(map[string]agentir.SandboxSpec{
		"cap":  {Name: "cap", MaxOutputBytes: &maxOut},
		"fail": {Name: "fail"},
		"t":    {Name: "t", TimeoutSeconds: &timeout},
	}, fakeStatusRunner)
	assertTraversalAndOutputLimit(t, exec)
	assertFailureTimeoutAndCancel(t, exec)
}

// fakeStatusRunner simulates overflow, exit-code failure, and blocking timeout/cancel commands.
func fakeStatusRunner(ctx context.Context, _ string, args []string) (CommandResult, error) {
	switch args[len(args)-1] {
	case "overflow":
		return CommandResult{ExitCode: 0, Stdout: []byte("0123456789")}, nil
	case "fail":
		return CommandResult{ExitCode: 2, Stderr: []byte("boom")}, nil
	default:
		select {
		case <-ctx.Done():
			return CommandResult{}, ctx.Err()
		case <-time.After(5 * time.Second):
			return CommandResult{}, nil
		}
	}
}

// assertTraversalAndOutputLimit checks traversal rejection and output_limit_exceeded status.
func assertTraversalAndOutputLimit(t *testing.T, exec *DockerExecutor) {
	t.Helper()
	if _, err := exec.Run(context.Background(), contract.SandboxRunRequest{
		Name:  "t",
		Files: []contract.SandboxFile{{Name: "../escape.txt", ContentBase64: "YQ=="}},
	}); err == nil {
		t.Fatalf("expected traversal rejection")
	}
	if res, err := exec.Run(context.Background(), contract.SandboxRunRequest{Name: "cap", Code: "overflow"}); err == nil || res.Status != contract.SandboxStatusOutputLimitExceeded {
		t.Fatalf("expected output_limit_exceeded without truncation, got %+v err=%v", res, err)
	}
}

// assertFailureTimeoutAndCancel checks failed, timed_out, and cancelled canonical statuses.
func assertFailureTimeoutAndCancel(t *testing.T, exec *DockerExecutor) {
	t.Helper()
	if res, err := exec.Run(context.Background(), contract.SandboxRunRequest{Name: "fail", Code: "fail"}); err != nil || res.Status != contract.SandboxStatusFailed || res.ExitCode != 2 {
		t.Fatalf("expected failed exit 2, got %+v err=%v", res, err)
	}
	if res, err := exec.Run(context.Background(), contract.SandboxRunRequest{Name: "t", Code: "sleep 5"}); err == nil || res.Status != contract.SandboxStatusTimedOut {
		t.Fatalf("expected timed_out status, got %+v err=%v", res, err)
	}
	cancelCtx, cancel := context.WithCancel(context.Background())
	cancel()
	if res, err := exec.Run(cancelCtx, contract.SandboxRunRequest{Name: "t", Code: "sleep 5"}); err == nil || res.Status != contract.SandboxStatusCancelled {
		t.Fatalf("expected cancelled status, got %+v err=%v", res, err)
	}
}

// TestNetworkPolicyAndValidateDestination verifies allowlist host/port/block-private rules and docker arg generation.
func TestNetworkPolicyAndValidateDestination(t *testing.T) {
	blockPrivate := true
	spec := agentir.SandboxSpec{
		Name: "net",
		Network: &agentir.SandboxNetworkPolicySpec{
			Mode:                 contract.SandboxNetworkAllowlist,
			AllowedHosts:         []string{"api.example.com"},
			AllowedPorts:         []int{443},
			BlockPrivateNetworks: &blockPrivate,
		},
	}
	pol, err := ToContractNetworkPolicy(spec)
	if err != nil {
		t.Fatalf("ToContractNetworkPolicy failed: %v", err)
	}
	if err := ValidateDestination(pol, "api.example.com", 443); err != nil {
		t.Fatalf("expected allowed destination, got %v", err)
	}
	if err := ValidateDestination(pol, "api.example.com", 80); err == nil {
		t.Fatalf("expected disallowed port denied")
	}
	if err := ValidateDestination(pol, "evil.example.com", 443); err == nil {
		t.Fatalf("expected disallowed host denied")
	}
	if err := ValidateDestination(pol, "169.254.169.254", 80); err == nil {
		t.Fatalf("expected metadata IP blocked")
	}
	if err := ValidateDestination(pol, "127.0.0.1", 443); err == nil {
		t.Fatalf("expected loopback IP blocked")
	}
	args := strings.Join(buildDockerArgs(spec, pol, "/tmp/w", "echo 1"), " ")
	for _, want := range []string{"--network none", "HARNEST_SANDBOX_NETWORK_MODE=allowlist", "HARNEST_SANDBOX_ALLOWED_HOSTS=api.example.com", "HARNEST_SANDBOX_ALLOWED_PORTS=443", "HARNEST_SANDBOX_BLOCK_PRIVATE=true"} {
		if !strings.Contains(args, want) {
			t.Fatalf("expected %q in docker args %q", want, args)
		}
	}
	// Wildcard hosts must be rejected during conversion.
	badSpec := agentir.SandboxSpec{
		Name:    "bad",
		Network: &agentir.SandboxNetworkPolicySpec{Mode: contract.SandboxNetworkAllowlist, AllowedHosts: []string{"*.example.com"}},
	}
	if _, err := ToContractNetworkPolicy(badSpec); err == nil {
		t.Fatalf("expected wildcard host rejection")
	}
}

// TestSandboxRegistryNonInheritingGrants verifies explicit per-agent sandbox grants without parent inheritance.
func TestSandboxRegistryNonInheritingGrants(t *testing.T) {
	reg := NewRegistry()
	exec := NewDockerExecutor(map[string]agentir.SandboxSpec{
		"alpha": {Name: "alpha"},
		"beta":  {Name: "beta"},
	}, func(_ context.Context, _ string, _ []string) (CommandResult, error) {
		return CommandResult{ExitCode: 0, Stdout: []byte("ok")}, nil
	})
	_ = reg.RegisterProfile("alpha", exec)
	_ = reg.RegisterProfile("beta", exec)
	reg.GrantAgent("parent", []string{"alpha", "beta"})
	reg.GrantAgent("child", []string{"alpha"})

	if res, err := reg.RunForAgent(context.Background(), "child", contract.SandboxRunRequest{Name: "alpha"}); err != nil || res.Status != contract.SandboxStatusSucceeded {
		t.Fatalf("expected child allowed alpha, got %+v err=%v", res, err)
	}
	if _, err := reg.RunForAgent(context.Background(), "child", contract.SandboxRunRequest{Name: "beta"}); !errors.Is(err, ErrSandboxAccessDenied) {
		t.Fatalf("expected child denied beta, got %v", err)
	}
	if _, err := reg.RunForAgent(context.Background(), "ungranted", contract.SandboxRunRequest{Name: "alpha"}); !errors.Is(err, ErrSandboxAccessDenied) {
		t.Fatalf("expected ungranted agent denied alpha, got %v", err)
	}
	assertRegistryGrantHelpers(t, reg)
}

// assertRegistryGrantHelpers checks HasGrant, AllowedForAgent, unknown profile errors, and grant replacement.
func assertRegistryGrantHelpers(t *testing.T, reg *Registry) {
	t.Helper()
	if !reg.HasGrant("child", "alpha") || reg.HasGrant("child", "beta") {
		t.Fatalf("unexpected HasGrant results for child")
	}
	if allowed := reg.AllowedForAgent("parent"); len(allowed) != 2 || allowed[0] != "alpha" || allowed[1] != "beta" {
		t.Fatalf("unexpected AllowedForAgent(parent): %v", allowed)
	}
	// Granted profile missing from registry must return ErrUnknownSandbox.
	reg.GrantAgent("ghost", []string{"missing"})
	if _, err := reg.RunForAgent(context.Background(), "ghost", contract.SandboxRunRequest{Name: "missing"}); !errors.Is(err, ErrUnknownSandbox) {
		t.Fatalf("expected ErrUnknownSandbox for unregistered granted profile, got %v", err)
	}
	// Overwriting grants removes previously allowed profiles.
	reg.GrantAgent("child", []string{"beta"})
	if reg.HasGrant("child", "alpha") || !reg.HasGrant("child", "beta") {
		t.Fatalf("expected GrantAgent to replace previous grants")
	}
}

// TestDockerExecutorEdgeCases verifies stderr overflow, exact output limit boundary, mid-flight cancel, timeout tightening, and cumulative scratch bytes.
func TestDockerExecutorEdgeCases(t *testing.T) {
	maxOut := int64(5)
	timeout := 5
	scratch := int64(10)
	exec := NewDockerExecutor(map[string]agentir.SandboxSpec{
		"edge": {Name: "edge", MaxOutputBytes: &maxOut, TimeoutSeconds: &timeout, Budget: &agentir.SandboxBudgetSpec{ScratchBytes: &scratch}},
	}, fakeEdgeRunner)

	// Exact maxOutputBytes boundary must succeed.
	if res, err := exec.Run(context.Background(), contract.SandboxRunRequest{Name: "edge", Code: "exact"}); err != nil || res.Status != contract.SandboxStatusSucceeded {
		t.Fatalf("expected exact output limit to succeed, got %+v err=%v", res, err)
	}
	// Stderr exceeding maxOutputBytes must report output_limit_exceeded.
	if res, err := exec.Run(context.Background(), contract.SandboxRunRequest{Name: "edge", Code: "stderr-over"}); err == nil || res.Status != contract.SandboxStatusOutputLimitExceeded {
		t.Fatalf("expected stderr output_limit_exceeded, got %+v err=%v", res, err)
	}
	// Request timeout smaller than spec cap must tighten deadline to timed_out.
	if res, err := exec.Run(context.Background(), contract.SandboxRunRequest{Name: "edge", Code: "block", TimeoutSeconds: 1}); err == nil || res.Status != contract.SandboxStatusTimedOut {
		t.Fatalf("expected tightened timeout timed_out, got %+v err=%v", res, err)
	}
	// Runner-returned cancellation error must classify as cancelled even mid-flight.
	if res, err := exec.Run(context.Background(), contract.SandboxRunRequest{Name: "edge", Code: "cancel-err"}); err == nil || res.Status != contract.SandboxStatusCancelled {
		t.Fatalf("expected runner cancel error classified as cancelled, got %+v err=%v", res, err)
	}
	// Two files individually under ScratchBytes whose sum exceeds it must fail closed.
	sixBytes := base64.StdEncoding.EncodeToString([]byte("123456"))
	if _, err := exec.Run(context.Background(), contract.SandboxRunRequest{
		Name: "edge",
		Files: []contract.SandboxFile{
			{Name: "a.txt", ContentBase64: sixBytes},
			{Name: "b.txt", ContentBase64: sixBytes},
		},
	}); err == nil {
		t.Fatalf("expected cumulative ScratchBytes overflow rejected")
	}
}

// fakeEdgeRunner simulates exact output boundary, stderr overflow, blocking deadline, and direct runner cancellation.
func fakeEdgeRunner(ctx context.Context, _ string, args []string) (CommandResult, error) {
	switch args[len(args)-1] {
	case "exact":
		return CommandResult{ExitCode: 0, Stdout: []byte("12345"), Stderr: []byte("abcde")}, nil
	case "stderr-over":
		return CommandResult{ExitCode: 0, Stderr: []byte("123456")}, nil
	case "cancel-err":
		return CommandResult{}, context.Canceled
	default:
		<-ctx.Done()
		return CommandResult{}, ctx.Err()
	}
}

// TestValidateDestinationModesAndPrivateNetworks verifies none, unrestricted, IPv6/RFC1918 blocking, and port bounds.
func TestValidateDestinationModesAndPrivateNetworks(t *testing.T) {
	if err := ValidateDestination(contract.SandboxNetworkPolicy{Mode: contract.SandboxNetworkNone}, "example.com", 443); err == nil {
		t.Fatalf("expected none mode to deny destination")
	}
	if err := ValidateDestination(contract.SandboxNetworkPolicy{Mode: contract.SandboxNetworkUnrestricted, BlockPrivateNetworks: true}, "::1", 443); err == nil {
		t.Fatalf("expected IPv6 loopback blocked")
	}
	if err := ValidateDestination(contract.SandboxNetworkPolicy{Mode: contract.SandboxNetworkUnrestricted, BlockPrivateNetworks: true}, "10.0.0.1", 443); err == nil {
		t.Fatalf("expected RFC1918 private IP blocked")
	}
	if err := ValidateDestination(contract.SandboxNetworkPolicy{Mode: contract.SandboxNetworkUnrestricted, BlockPrivateNetworks: false}, "127.0.0.1", 8080); err != nil {
		t.Fatalf("expected loopback allowed when BlockPrivateNetworks=false, got %v", err)
	}
	if err := ValidateDestination(contract.SandboxNetworkPolicy{Mode: contract.SandboxNetworkAllowlist, AllowedHosts: []string{"api.example.com"}}, "api.example.com", 8443); err != nil {
		t.Fatalf("expected any valid port allowed when AllowedPorts is empty, got %v", err)
	}
	if err := ValidateDestination(contract.SandboxNetworkPolicy{Mode: contract.SandboxNetworkUnrestricted}, "", 443); err == nil {
		t.Fatalf("expected empty host rejected")
	}
	if err := ValidateDestination(contract.SandboxNetworkPolicy{Mode: contract.SandboxNetworkUnrestricted}, "example.com", 70000); err == nil {
		t.Fatalf("expected out-of-range port rejected")
	}
}

// TestDockerExecutorNamedCleanupOnTimeoutOrCancel verifies --name is passed and docker rm -f runs on ctx cancellation/timeout.
func TestDockerExecutorNamedCleanupOnTimeoutOrCancel(t *testing.T) {
	var calls [][]string
	exec := NewDockerExecutor(map[string]agentir.SandboxSpec{
		"iso": {Name: "iso"},
	}, func(ctx context.Context, name string, args []string) (CommandResult, error) {
		calls = append(calls, append([]string{name}, args...))
		if len(args) > 0 && args[0] == "run" {
			return CommandResult{}, context.Canceled
		}
		return CommandResult{ExitCode: 0}, nil
	})
	cancelCtx, cancel := context.WithCancel(context.Background())
	cancel()
	res, err := exec.Run(cancelCtx, contract.SandboxRunRequest{Name: "iso", Code: "sleep 10"})
	if err == nil || res.Status != contract.SandboxStatusCancelled {
		t.Fatalf("expected cancelled result, got %+v err=%v", res, err)
	}
	if len(calls) != 2 {
		t.Fatalf("expected docker run + docker rm -f calls, got %v", calls)
	}
	containerName := extractFlagValue(calls[0], "--name")
	if !strings.HasPrefix(containerName, "harnest-sbx-") {
		t.Fatalf("expected harnest-sbx- container name, got %q in %v", containerName, calls[0])
	}
	wantRM := strings.Join([]string{"docker", "rm", "-f", containerName}, " ")
	if strings.Join(calls[1], " ") != wantRM {
		t.Fatalf("expected cleanup %q, got %v", wantRM, calls[1])
	}
}

// extractFlagValue returns the argument immediately following flag in args.
func extractFlagValue(args []string, flag string) string {
	for i := 0; i+1 < len(args); i++ {
		if args[i] == flag {
			return args[i+1]
		}
	}
	return ""
}
