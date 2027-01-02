// Tests bundle discovery, strict YAML decoding, deployment plans, symlinks, digests, and Cron validation.
package engine

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"sort"
	"strings"
	"sync"
	"testing"
)

// TestLoadBundleIgnoresDeploymentSections drops retired fields without retaining policy.
func TestLoadBundleIgnoresDeploymentSections(t *testing.T) {
	for _, testCase := range []struct {
		name, fields string
	}{
		{"resources-null", "  resources: null\n"},
		{"resources-empty", "  resources: {}\n"},
		{"resources-limits", "  resources:\n    cpu: 500m\n    memory: 512Mi\n"},
		{"resources-invalid", "  resources: {cpu: invalid, memory: -1}\n"},
		{"scaling-null", "  scaling: null\n"},
		{"scaling-empty", "  scaling: {}\n"},
		{"scaling-invalid", "  scaling: ignored\n"},
	} {
		t.Run(testCase.name, func(t *testing.T) {
			directory := writeAgent(t, t.TempDir(), "removed-fields", true)
			path := filepath.Join(directory, "config.yaml")
			original, err := os.ReadFile(path)
			if err != nil {
				t.Fatal(err)
			}
			mustWrite(t, path, string(original)+testCase.fields)
			bundle, err := LoadBundle(directory)
			if err != nil {
				t.Fatal(err)
			}
			data, err := json.Marshal(bundle.Config.Spec)
			if err != nil {
				t.Fatal(err)
			}
			// Ensure retired sections never leak into the decoded spec.
			if strings.Contains(string(data), "resources") || strings.Contains(string(data), "scaling") {
				t.Fatalf("retired settings retained in effective config: %s", data)
			}
		})
	}
}

// TestIgnoredDeploymentFieldsDoNotRelaxStrictYAML preserves active config validation.
func TestIgnoredDeploymentFieldsDoNotRelaxStrictYAML(t *testing.T) {
	for _, fields := range []string{
		"  resources: {}\n  typo: true\n",
		"  resources: {}\n  resources: {}\n",
		"  scaling: {}\n  interfaces: {cli: true, typo: true}\n",
	} {
		directory := writeAgent(t, t.TempDir(), "strict", true)
		path := filepath.Join(directory, "config.yaml")
		original, err := os.ReadFile(path)
		if err != nil {
			t.Fatal(err)
		}
		mustWrite(t, path, string(original)+fields)
		// Require strict decoding to reject unknown keys even alongside ignored sections.
		if _, err := LoadBundle(directory); err == nil {
			t.Fatalf("expected strict validation for %q", fields)
		}
	}
}

// TestIgnoredDeploymentFieldsPreserveEnvironment keeps authored scalar spelling intact.
func TestIgnoredDeploymentFieldsPreserveEnvironment(t *testing.T) {
	directory := writeAgent(t, t.TempDir(), "preserved", true)
	path := filepath.Join(directory, "config.yaml")
	original, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	mustWrite(t, path, string(original)+"  <<: {resources: [ignored], scaling: null}\n  environment:\n    DECIMAL: 1.00\n    EXPONENT: 1e3\n")
	bundle, err := LoadBundle(directory)
	if err != nil {
		t.Fatal(err)
	}
	// Verify numeric-looking strings keep their exact YAML spelling.
	if bundle.Config.Spec.Environment["DECIMAL"] != "1.00" || bundle.Config.Spec.Environment["EXPONENT"] != "1e3" {
		t.Fatalf("authored environment changed: %#v", bundle.Config.Spec.Environment)
	}
}

// TestDiscoverLoadsEnabledBundlesInStableOrder confirms enabled agents sort deterministically with propagated labels.
func TestDiscoverLoadsEnabledBundlesInStableOrder(t *testing.T) {
	project := t.TempDir()
	writeAgent(t, project, "zeta", true)
	writeAgent(t, project, "alpha", true)
	writeAgent(t, project, "disabled", false)
	plan := testPlan(project)
	plan.Labels = map[string]string{"environment": "test"}

	bundles, err := Discover(plan)
	if err != nil {
		t.Fatal(err)
	}
	// Confirm disabled bundles are excluded and enabled ones sort alphabetically.
	if len(bundles) != 2 || bundles[0].Config.Metadata.Name != "alpha" || bundles[1].Config.Metadata.Name != "zeta" {
		t.Fatalf("unexpected discovered bundles: %#v", bundles)
	}
	// Confirm each discovered bundle carries a SHA-256 digest and plan labels.
	if len(bundles[0].Digest) != len("sha256:")+64 || bundles[0].Labels["environment"] != "test" {
		t.Fatalf("unexpected digest/labels: digest=%q labels=%v", bundles[0].Digest, bundles[0].Labels)
	}
}

// TestDiscoverRejectsUnknownConfigFields ensures strict YAML decoding runs during discovery.
func TestDiscoverRejectsUnknownConfigFields(t *testing.T) {
	project := t.TempDir()
	directory := writeAgent(t, project, "broken", true)
	file, err := os.OpenFile(filepath.Join(directory, "config.yaml"), os.O_APPEND|os.O_WRONLY, 0)
	if err != nil {
		t.Fatal(err)
	}
	_, _ = file.WriteString("unknownField: true\n")
	_ = file.Close()
	if _, err := Discover(testPlan(project)); err == nil {
		t.Fatal("expected strict YAML error")
	}
}

// TestLoadBundleReadsExplicitCLIInterfaceOptIn verifies spec.interfaces.cli decodes accurately.
func TestLoadBundleReadsExplicitCLIInterfaceOptIn(t *testing.T) {
	directory := writeAgent(t, t.TempDir(), "cli-agent", true)
	file, err := os.OpenFile(filepath.Join(directory, "config.yaml"), os.O_APPEND|os.O_WRONLY, 0)
	if err != nil {
		t.Fatal(err)
	}
	_, _ = file.WriteString("  interfaces:\n    cli: true\n")
	_ = file.Close()
	bundle, err := LoadBundle(directory)
	if err != nil {
		t.Fatal(err)
	}
	if !bundle.Config.Spec.Interfaces.CLI {
		t.Fatal("CLI interface opt-in was not loaded")
	}
}

// TestLoadBundlePreservesA2ASecurityAndSignatureFields verifies optional A2A metadata round-trips intact.
func TestLoadBundlePreservesA2ASecurityAndSignatureFields(t *testing.T) {
	directory := writeAgent(t, t.TempDir(), "secure-agent", true)
	file, err := os.OpenFile(filepath.Join(directory, "agent-card.yaml"), os.O_APPEND|os.O_WRONLY, 0)
	if err != nil {
		t.Fatal(err)
	}
	_, _ = file.WriteString(`iconUrl: https://example.com/icon.png
securitySchemes:
  bearer:
    httpAuthSecurityScheme:
      scheme: bearer
securityRequirements:
  - schemes:
      bearer:
        list: []
signatures:
  - protected: header
    signature: value
`)
	_ = file.Close()
	bundle, err := LoadBundle(directory)
	if err != nil {
		t.Fatal(err)
	}
	if bundle.Card.IconURL == "" || bundle.Card.SecuritySchemes["bearer"] == nil || len(bundle.Card.SecurityRequirements) != 1 || len(bundle.Card.Signatures) != 1 {
		t.Fatalf("A2A discovery fields were not preserved: %#v", bundle.Card)
	}
}

// TestDeployAllCallsDeployerForEachAgent confirms concurrent deployment dispatches every discovered bundle.
func TestDeployAllCallsDeployerForEachAgent(t *testing.T) {
	t.Setenv("HARNEST_ENABLE_DEPLOYMENT", "true")
	project := t.TempDir()
	writeAgent(t, project, "alpha", true)
	writeAgent(t, project, "beta", true)
	deployer := &recordingDeployer{}
	if err := DeployAll(context.Background(), testPlan(project), deployer); err != nil {
		t.Fatal(err)
	}
	deployer.mu.Lock()
	defer deployer.mu.Unlock()
	if len(deployer.names) != 2 {
		t.Fatalf("deployed %v, want two agents", deployer.names)
	}
}

// TestDecodePlanRejectsUnknownFieldsAndTrailingJSON ensures strict DeploymentPlan parsing.
func TestDecodePlanRejectsUnknownFieldsAndTrailingJSON(t *testing.T) {
	badField := bytes.NewBufferString(`{"apiVersion":"harnest.dev/v1alpha1","kind":"DeploymentPlan","projectRoot":"/tmp","parallelism":1,"sources":[{"root":"agents"}],"surprise":true}`)
	if _, err := DecodePlan(badField); err == nil {
		t.Fatal("expected unknown field error")
	}
	trailing := bytes.NewBufferString(`{"apiVersion":"harnest.dev/v1alpha1","kind":"DeploymentPlan","projectRoot":"/tmp","parallelism":1,"sources":[{"root":"agents"}]} {}`)
	if _, err := DecodePlan(trailing); err == nil {
		t.Fatal("expected trailing JSON value error")
	}
}

// TestDiscoverAndLoadRejectSymlinks verifies source directories and convention folders reject symlinks.
func TestDiscoverAndLoadRejectSymlinks(t *testing.T) {
	project := t.TempDir()
	external := t.TempDir()
	writeAgent(t, external, "outside", true)
	if err := os.Symlink(filepath.Join(external, "agents"), filepath.Join(project, "agents")); err != nil {
		t.Fatal(err)
	}
	if _, err := Discover(testPlan(project)); err == nil {
		t.Fatal("expected source symlink escape error")
	}

	directory := writeAgent(t, t.TempDir(), "unsafe-resources", true)
	skills := filepath.Join(directory, "skills")
	if err := os.MkdirAll(skills, 0o755); err != nil {
		t.Fatal(err)
	}
	extSkill := filepath.Join(t.TempDir(), "SKILL.md")
	mustWrite(t, extSkill, "External.\n")
	if err := os.Symlink(extSkill, filepath.Join(skills, "SKILL.md")); err != nil {
		t.Fatal(err)
	}
	if _, err := LoadBundle(directory); err == nil || !strings.Contains(err.Error(), "must not be a symlink") {
		t.Fatalf("got error %v, want resource symlink error", err)
	}
}

// TestLoadBundleRequiresNonEmptyInstructions checks zero-code bundles fail on missing or blank instructions.md.
func TestLoadBundleRequiresNonEmptyInstructions(t *testing.T) {
	for _, tc := range []struct {
		name string
		text *string
	}{
		{"missing", nil},
		{"empty", stringPointer(" \n\t")},
	} {
		t.Run(tc.name, func(t *testing.T) {
			dir := writeAgent(t, t.TempDir(), "instructions", true)
			path := filepath.Join(dir, "instructions.md")
			if tc.text == nil {
				_ = os.Remove(path)
			} else {
				mustWrite(t, path, *tc.text)
			}
			if _, err := LoadBundle(dir); err == nil || !strings.Contains(err.Error(), "instructions.md") {
				t.Fatalf("expected instructions.md error, got %v", err)
			}
		})
	}
}

// TestLoadBundleRejectsLegacyDirectoriesAndAdvancedMode ensures removed Python/legacy contracts fail clearly.
func TestLoadBundleRejectsLegacyDirectoriesAndAdvancedMode(t *testing.T) {
	dir := writeAgent(t, t.TempDir(), "legacy-mcp", true)
	if err := os.Mkdir(filepath.Join(dir, "mcp_servers"), 0o755); err != nil {
		t.Fatal(err)
	}
	if _, err := LoadBundle(dir); err == nil || !strings.Contains(err.Error(), "use mcp") {
		t.Fatalf("expected mcp migration error, got %v", err)
	}

	advDir := writeAgent(t, t.TempDir(), "advanced-mode", true)
	cfgPath := filepath.Join(advDir, "config.yaml")
	raw, _ := os.ReadFile(cfgPath)
	mustWrite(t, cfgPath, strings.Replace(string(raw), "mode: managed", "mode: advanced", 1))
	if _, err := LoadBundle(advDir); err == nil || !strings.Contains(err.Error(), "managed") {
		t.Fatalf("expected managed-only rejection, got %v", err)
	}
}

// TestBundleDigestTracksResourcesAndExcludesDevLocks verifies cache-invalidation boundaries for bundle digests.
func TestBundleDigestTracksResourcesAndExcludesDevLocks(t *testing.T) {
	dir := writeAgent(t, t.TempDir(), "resources", true)
	mustWrite(t, filepath.Join(dir, "skills", "support", "SKILL.md"), "First.\n")
	first, err := LoadBundle(dir)
	if err != nil {
		t.Fatal(err)
	}
	mustWrite(t, filepath.Join(dir, "skills", "support", "SKILL.md"), "Second.\n")
	second, err := LoadBundle(dir)
	if err != nil || first.Digest == second.Digest {
		t.Fatalf("expected skill edit to alter digest: err=%v", err)
	}
	mustWrite(t, filepath.Join(dir, "harnest-development.lock"), "dev\n")
	dev, err := LoadBundle(dir)
	if err != nil || dev.Digest != second.Digest {
		t.Fatalf("expected development lock to be excluded from digest: err=%v", err)
	}
}

// TestDeployAllValidationCancellationAndFailFast tests pipeline control flow invariants.
func TestDeployAllValidationCancellationAndFailFast(t *testing.T) {
	t.Setenv("HARNEST_ENABLE_DEPLOYMENT", "true")
	badPlan := testPlan(t.TempDir())
	badPlan.Parallelism = 0
	if err := DeployAll(context.Background(), badPlan, &recordingDeployer{}); err == nil || !strings.Contains(err.Error(), "parallelism") {
		t.Fatalf("expected parallelism error, got %v", err)
	}

	project := t.TempDir()
	writeAgent(t, project, "alpha", true)
	writeAgent(t, project, "beta", true)
	ctx, cancel := context.WithCancel(context.Background())
	cancel()
	if err := DeployAll(ctx, testPlan(project), &recordingDeployer{}); !errors.Is(err, context.Canceled) {
		t.Fatalf("expected context.Canceled, got %v", err)
	}

	plan := testPlan(project)
	plan.Parallelism = 1
	plan.FailFast = true
	failing := &failingDeployer{}
	if err := DeployAll(context.Background(), plan, failing); err == nil || !strings.Contains(err.Error(), "deploy alpha") {
		t.Fatalf("expected alpha failure, got %v", err)
	}
	if fmt.Sprint(failing.names) != "[alpha]" {
		t.Fatalf("expected fail-fast stop after alpha, got %v", failing.names)
	}
}

// TestValidateCronSchedule verifies five-column UTC cron schedule parsing.
func TestValidateCronSchedule(t *testing.T) {
	for _, valid := range []string{"* * * * *", "0 9 * * 1-5", "*/15 8-18 1,15 * 0"} {
		if err := ValidateCronSchedule(valid); err != nil {
			t.Errorf("expected valid cron %q, got %v", valid, err)
		}
	}
	for _, invalid := range []string{"", " 0 9 * * *", "0 9 * *", "60 9 * * *", "0 9 * * 8", "*/0 * * * *"} {
		if err := ValidateCronSchedule(invalid); err == nil {
			t.Errorf("expected invalid cron %q to fail", invalid)
		}
	}
}

// testPlan returns a single-source DeploymentPlan rooted at project.
func testPlan(project string) DeploymentPlan {
	return DeploymentPlan{
		APIVersion:  APIVersion,
		Kind:        "DeploymentPlan",
		ProjectRoot: project,
		Parallelism: 2,
		Sources:     []AgentSource{{Root: "agents"}},
	}
}

// writeAgent writes a valid zero-code Harnest loop agent fixture under project/agents/<name>.
func writeAgent(t *testing.T, project, name string, enabled bool) string {
	t.Helper()
	dir := filepath.Join(project, "agents", name)
	if err := os.MkdirAll(dir, 0o755); err != nil {
		t.Fatal(err)
	}
	mustWrite(t, filepath.Join(dir, "config.yaml"), fmt.Sprintf(`apiVersion: harnest.dev/v1alpha1
kind: Agent
metadata:
  name: %s
spec:
  enabled: %t
  framework:
    name: harnest
    mode: managed
`, name, enabled))
	mustWrite(t, filepath.Join(dir, "instructions.md"), "You are a helpful Fused assistant.\n")
	mustWrite(t, filepath.Join(dir, "agent-card.yaml"), fmt.Sprintf(`name: %s
description: Native Go Harnest agent.
version: 1.0.0
supportedInterfaces:
  - url: https://example.com/a2a
    protocolBinding: JSONRPC
    protocolVersion: "1.0"
capabilities:
  streaming: true
defaultInputModes: [text/plain]
defaultOutputModes: [text/plain]
skills:
  - id: answer
    name: Answer
    description: Answer questions.
    tags: [support]
`, name))
	return dir
}

// mustWrite writes contents to path, creating parent directories as needed.
func mustWrite(t *testing.T, path, contents string) {
	t.Helper()
	if err := os.MkdirAll(filepath.Dir(path), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(path, []byte(contents), 0o600); err != nil {
		t.Fatal(err)
	}
}

// stringPointer returns a pointer to value for optional test cases.
func stringPointer(value string) *string { return &value }

type recordingDeployer struct {
	mu    sync.Mutex
	names []string
}

// Deploy records the deployed agent name under mutex protection.
func (d *recordingDeployer) Deploy(_ context.Context, bundle Bundle) error {
	d.mu.Lock()
	defer d.mu.Unlock()
	d.names = append(d.names, bundle.Config.Metadata.Name)
	sort.Strings(d.names)
	return nil
}

type failingDeployer struct {
	mu    sync.Mutex
	names []string
}

// Deploy records the deployed agent name and returns a synthetic failure.
func (d *failingDeployer) Deploy(_ context.Context, bundle Bundle) error {
	d.mu.Lock()
	defer d.mu.Unlock()
	d.names = append(d.names, bundle.Config.Metadata.Name)
	return fmt.Errorf("boom")
}
