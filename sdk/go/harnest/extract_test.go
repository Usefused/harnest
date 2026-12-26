// Offline compilation test verifying sdkgo.ExtractTo builds a standalone Go agent project with GOPROXY=off.
package harnest_test

import (
	"encoding/json"
	"os"
	"os/exec"
	"path/filepath"
	"testing"

	sdkgo "github.com/usefused/harnest/sdk/go"
	"github.com/usefused/harnest/sdk/go/harnest"
)

const sampleExtractedGoMod = `module example.com/offline-agent

go 1.22

require github.com/usefused/harnest/sdk/go v0.0.0

replace github.com/usefused/harnest/sdk/go => ./sdk
`

const sampleExtractedAgentMain = `// Sample standalone Go agent compiled completely offline against sdkgo.ExtractTo.
package main

import (
	"context"
	"os"

	"github.com/usefused/harnest/sdk/go/harnest"
	"github.com/usefused/harnest/sdk/go/unit"
)

type GreetInput struct {
	Name string ` + "`json:\"name\" desc:\"Person to greet\"`" + `
}

// main declares a sample offline Fused Harnest agent and invokes RunApp.
func main() {
	greet := harnest.Tool("greet_user", "Greet a user by name", func(_ *unit.Ctx, in GreetInput) (any, error) {
		return map[string]string{"greeting": "Hello, " + in.Name}, nil
	})
	harnest.BeforeModel(func(_ context.Context, _ harnest.ModelContext, req harnest.ModelCallRequest) (harnest.ModelCallRequest, error) {
		return req.AppendDirective("Stay polite."), nil
	})
	root := harnest.NewAgent(harnest.AgentConfig{
		Name:           "offline_greeter",
		Description:    "Offline compiled Fused Harnest agent",
		Instruction:    "Greet callers warmly.",
		Tools:          []*harnest.ToolDef{greet},
		SkillSelection: harnest.DecisionSkillSelector(1),
	})
	// Exit non-zero if --emit-ir or --serve-app reports an error.
	if err := harnest.RunApp(root, os.Args[1:]); err != nil {
		os.Exit(1)
	}
}
`

// TestExtractToOfflineGoBuild extracts sdkgo into a temp dir, compiles an agent project with GOPROXY=off, and runs --emit-ir.
func TestExtractToOfflineGoBuild(t *testing.T) {
	projectDir := t.TempDir()
	stageOfflineAgentProject(t, projectDir)

	binPath := filepath.Join(projectDir, "offline-agent")
	buildCmd := exec.Command("go", "build", "-o", binPath, ".")
	buildCmd.Dir = projectDir
	buildCmd.Env = append(os.Environ(), "GOPROXY=off", "GOSUMDB=off")
	// Compile with GOPROXY=off to guarantee zero external module downloads are needed.
	if out, err := buildCmd.CombinedOutput(); err != nil {
		t.Fatalf("offline go build failed: %v\n%s", err, string(out))
	}

	emitCmd := exec.Command(binPath, "--emit-ir")
	emitCmd.Dir = projectDir
	rawJSON, err := emitCmd.Output()
	// Verify compiled binary emits valid AppManifest JSON and exits 0.
	if err != nil {
		t.Fatalf("offline binary --emit-ir failed: %v", err)
	}
	assertOfflineEmittedManifest(t, rawJSON)
}

// stageOfflineAgentProject extracts sdkgo and writes sample go.mod and agent.go into projectDir.
func stageOfflineAgentProject(t *testing.T, projectDir string) {
	t.Helper()
	// Extract embedded go.mod, unit/*.go, and harnest/*.go into sdk subdirectory.
	if err := sdkgo.ExtractTo(filepath.Join(projectDir, "sdk")); err != nil {
		t.Fatalf("sdkgo.ExtractTo failed: %v", err)
	}
	// Write standalone go.mod pointing replace directive at ./sdk.
	if err := os.WriteFile(filepath.Join(projectDir, "go.mod"), []byte(sampleExtractedGoMod), 0644); err != nil {
		t.Fatalf("write go.mod: %v", err)
	}
	// Write sample agent.go source file.
	if err := os.WriteFile(filepath.Join(projectDir, "agent.go"), []byte(sampleExtractedAgentMain), 0644); err != nil {
		t.Fatalf("write agent.go: %v", err)
	}
}

// assertOfflineEmittedManifest verifies entrypoint, tool, and lifecycle capabilities emitted by the offline binary.
func assertOfflineEmittedManifest(t *testing.T, rawJSON []byte) {
	t.Helper()
	var manifest harnest.AppManifest
	// Require valid JSON AppManifest output.
	if err := json.Unmarshal(rawJSON, &manifest); err != nil {
		t.Fatalf("decode offline --emit-ir JSON: %v", err)
	}
	// Verify compiled entrypoint matches offline_greeter.
	if manifest.IR.Entrypoint == nil || manifest.IR.Entrypoint.ID != "offline_greeter" {
		t.Fatalf("unexpected offline entrypoint: %#v", manifest.IR.Entrypoint)
	}
	// Verify greet_user tool was lowered into IR.
	if _, hasTool := manifest.IR.Tools["greet_user"]; !hasTool {
		t.Fatalf("expected greet_user tool in offline IR: %#v", manifest.IR.Tools)
	}
	// Verify BeforeModel hook phase was advertised in capabilities.
	if len(manifest.Capabilities.Phases) != 1 || manifest.Capabilities.Phases[0] != harnest.PhaseBeforeModel {
		t.Fatalf("expected before_model phase capability, got %v", manifest.Capabilities.Phases)
	}
}
