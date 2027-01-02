// File wave12c_test.go verifies Python interpreter selection and embedded egressProxy enforcement for DockerExecutor.
package sandbox

import (
	"context"
	"net/http"
	"net/url"
	"strings"
	"testing"

	"harnest.dev/harnest/internal/agentir"
	"harnest.dev/harnest/internal/goruntime/contract"
)

// TestDockerExecutorPythonLanguageAndProxyEnv verifies python3 -c selection and proxy env injection for allowlist mode.
func TestDockerExecutorPythonLanguageAndProxyEnv(t *testing.T) {
	var gotArgs []string
	pyLang := "python"
	exec := NewDockerExecutor(map[string]agentir.SandboxSpec{
		"py": {
			Name:     "py",
			Language: &pyLang,
			Network: &agentir.SandboxNetworkPolicySpec{
				Mode:         contract.SandboxNetworkAllowlist,
				AllowedHosts: []string{"api.example.com"},
				AllowedPorts: []int{443},
			},
		},
	}, func(_ context.Context, _ string, args []string) (CommandResult, error) {
		gotArgs = append([]string(nil), args...)
		return CommandResult{ExitCode: 0, Stdout: []byte("42")}, nil
	})
	res, err := exec.Run(context.Background(), contract.SandboxRunRequest{Name: "py", Code: "print(42)"})
	if err != nil || res.Stdout != "42" {
		t.Fatalf("Run failed: %+v err=%v", res, err)
	}
	joined := strings.Join(gotArgs, " ")
	if !strings.Contains(joined, "python3 -c print(42)") {
		t.Fatalf("expected python3 -c invocation, got %q", joined)
	}
	if !strings.Contains(joined, "HTTP_PROXY=http://127.0.0.1:") || !strings.Contains(joined, "HTTPS_PROXY=http://127.0.0.1:") {
		t.Fatalf("expected embedded egress proxy env injection, got %q", joined)
	}
}

// TestEgressProxyEnforcesAllowlistAndPrivateBlock verifies denied hosts and loopback destinations return HTTP 403.
func TestEgressProxyEnforcesAllowlistAndPrivateBlock(t *testing.T) {
	pol := contract.SandboxNetworkPolicy{
		Mode:                 contract.SandboxNetworkAllowlist,
		AllowedHosts:         []string{"api.example.com"},
		AllowedPorts:         []int{443},
		BlockPrivateNetworks: true,
	}
	proxy, err := startEgressProxy(pol)
	if err != nil {
		t.Fatalf("startEgressProxy: %v", err)
	}
	defer proxy.Close()
	proxyURL, _ := url.Parse(proxy.URL())
	hc := &http.Client{Transport: &http.Transport{Proxy: http.ProxyURL(proxyURL)}}
	for _, blocked := range []string{"http://evil.example.com/", "http://127.0.0.1:8080/"} {
		resp, reqErr := hc.Get(blocked)
		if reqErr == nil {
			_ = resp.Body.Close()
			if resp.StatusCode != http.StatusForbidden {
				t.Fatalf("expected 403 for %s, got %d", blocked, resp.StatusCode)
			}
		}
	}
}
