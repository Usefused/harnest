// Conformance and edge-case tests for describe.app and protocol negotiation in sdk/go/internal/unit.
package unit_test

import (
	"bufio"
	"bytes"
	"encoding/json"
	"errors"
	"io"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"

	"github.com/usefused/harnest/sdk/go/internal/unit"
)

type appCaseSuite struct {
	Name  string            `json:"name"`
	Env   map[string]string `json:"env"`
	Cases []conformanceCase `json:"cases"`
}

// TestAppCasesConformance runs every suite in sdk/protocol/conformance/app_cases.json in exec and serve modes.
func TestAppCasesConformance(t *testing.T) {
	binary := buildConformanceBinary(t)
	suites := loadAppSuites(t)
	for _, suite := range suites {
		t.Run(suite.Name, func(t *testing.T) {
			runAppSuite(t, binary, suite)
		})
	}
}

// buildConformanceBinary compiles ../../conformance into a temporary executable.
func buildConformanceBinary(t *testing.T) string {
	t.Helper()
	binary := filepath.Join(t.TempDir(), "conformance")
	build := exec.Command("go", "build", "-o", binary, "../../conformance")
	// Fail immediately if the conformance binary fails to compile.
	if output, err := build.CombinedOutput(); err != nil {
		t.Fatalf("build conformance binary: %v\n%s", err, output)
	}
	return binary
}

// loadAppSuites reads and decodes sdk/protocol/conformance/app_cases.json.
func loadAppSuites(t *testing.T) []appCaseSuite {
	t.Helper()
	raw, err := os.ReadFile("../../../protocol/conformance/app_cases.json")
	// Fail when the shared fixture file cannot be read.
	if err != nil {
		t.Fatalf("read app_cases.json: %v", err)
	}
	var doc struct {
		Suites []appCaseSuite `json:"suites"`
	}
	// Fail when fixture JSON is malformed.
	if err := json.Unmarshal(raw, &doc); err != nil {
		t.Fatalf("decode app_cases.json: %v", err)
	}
	return doc.Suites
}

// runAppSuite runs every case of suite in both exec (one process per case) and serve modes.
func runAppSuite(t *testing.T, binary string, suite appCaseSuite) {
	t.Helper()
	for _, item := range suite.Cases {
		t.Run("exec/"+item.Name, func(t *testing.T) {
			responses := exchangeWithEnv(t, binary, "exec", suite.Env, []conformanceCase{item})
			assertMatches(t, responses[requestID(item)], item.Expect)
		})
	}
	t.Run("serve", func(t *testing.T) {
		responses := exchangeWithEnv(t, binary, "serve", suite.Env, suite.Cases)
		for _, item := range suite.Cases {
			assertMatches(t, responses[requestID(item)], item.Expect)
		}
	})
}

// exchangeWithEnv is like exchange but applies suite-specific environment variables.
func exchangeWithEnv(t *testing.T, binary, mode string, extra map[string]string, cases []conformanceCase) map[string]any {
	t.Helper()
	command := exec.Command(binary)
	env := append(os.Environ(), "HARNEST_UNIT_MODE="+mode)
	for key, value := range extra {
		env = append(env, key+"="+value)
	}
	command.Env = env
	stdin, _ := command.StdinPipe()
	stdout, _ := command.StdoutPipe()
	command.Stderr = io.Discard
	// Surface launch errors before writing requests.
	if err := command.Start(); err != nil {
		t.Fatal(err)
	}
	for index := range cases {
		// Write all requests up front so serve mode exercises concurrent dispatch.
		_, _ = stdin.Write(append(compact(t, cases[index].Request), '\n'))
	}
	responses := readResponses(t, stdout, stdin, len(cases))
	// Require clean process exit after stdin closes.
	if err := command.Wait(); err != nil {
		t.Fatalf("%s mode exited with %v", mode, err)
	}
	return responses
}

// readResponses collects expected final responses by id and closes stdin once all arrive.
func readResponses(t *testing.T, stdout io.Reader, stdin io.Closer, wantCount int) map[string]any {
	t.Helper()
	responses := map[string]any{}
	scanner := bufio.NewScanner(stdout)
	for scanner.Scan() {
		message := decodeLine(t, scanner.Bytes()).(map[string]any)
		id, _ := message["id"].(string)
		responses[id] = message
		// Close stdin once every request received its response so the worker exits cleanly.
		if len(responses) == wantCount {
			_ = stdin.Close()
		}
	}
	return responses
}

// TestDescribeAppProviderFailures checks error, panic, non-JSON, and nil provider outcomes.
func TestDescribeAppProviderFailures(t *testing.T) {
	cases := []struct {
		name     string
		provider func() (any, error)
		wantKind string
		wantNull bool
	}{
		{
			name:     "error",
			provider: func() (any, error) { return nil, errors.New("boom") },
			wantKind: unit.KindAppDescription,
		},
		{
			name:     "panic",
			provider: func() (any, error) { panic("kapow") },
			wantKind: unit.KindAppDescription,
		},
		{
			name:     "unserialisable",
			provider: func() (any, error) { return make(chan int), nil },
			wantKind: unit.KindAppDescription,
		},
		{
			name:     "nil value",
			provider: func() (any, error) { return nil, nil },
			wantNull: true,
		},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			assertProviderCase(t, tc.provider, tc.wantKind, tc.wantNull)
		})
	}
}

// assertProviderCase sends one describe.app request through unit.Serve and checks its envelope.
func assertProviderCase(t *testing.T, provider func() (any, error), wantKind string, wantNull bool) {
	t.Helper()
	var out bytes.Buffer
	in := strings.NewReader(`{"v":1,"id":"p-1","op":"describe.app"}` + "\n")
	// Fail immediately if Serve reports a transport error.
	if err := unit.Serve(in, &out, []unit.Option{unit.WithAppDescription(provider)}); err != nil {
		t.Fatalf("Serve failed: %v", err)
	}
	msg := decodeLine(t, out.Bytes()).(map[string]any)
	// Verify nil provider results map to literal JSON null under describe.app.
	if wantNull {
		desc := msg["describe"].(map[string]any)
		val, exists := desc["app"]
		if !exists || val != nil {
			t.Fatalf("expected explicit app: null, got %v", out.String())
		}
		return
	}
	failed, ok := msg["failed"].(map[string]any)
	// Verify failing providers return failed.kind=app_description_failed and retryable=false.
	if !ok || failed["kind"] != wantKind || failed["retryable"] != false {
		t.Fatalf("expected failed kind %q, got %v", wantKind, out.String())
	}
}

// TestPlainDescribeOmitsAppKey verifies plain describe stays backwards-compatible without an app field.
func TestPlainDescribeOmitsAppKey(t *testing.T) {
	var out bytes.Buffer
	in := strings.NewReader(`{"v":1,"id":"d-1","op":"describe"}` + "\n")
	provider := func() (any, error) { return map[string]any{"apiVersion": "harnest.dev/ir/v1"}, nil }
	// Fail immediately if Serve reports a transport error.
	if err := unit.Serve(in, &out, []unit.Option{unit.WithAppDescription(provider)}); err != nil {
		t.Fatalf("Serve failed: %v", err)
	}
	msg := decodeLine(t, out.Bytes()).(map[string]any)
	desc := msg["describe"].(map[string]any)
	// Plain describe must omit app even when a provider is registered.
	if _, exists := desc["app"]; exists {
		t.Fatalf("plain describe must omit app key, got %v", out.String())
	}
}
