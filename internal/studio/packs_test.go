// Tests company resources: bundles, profiles, new agents and builder settings.
package studio

import (
	"os"
	"path/filepath"
	"strings"
	"testing"
)

const testPack = `builder: {model: openai/company, api_base: https://ai.acme.example/v1, api_key_env: ACME_KEY, timeout: 60, max_tokens: 900}
resources:
  - {id: base, kind: template, title: Base, files: {config.yaml: config.yaml, instructions.md: guide.md}}
  - {id: kind, kind: agent-skill, title: Kind, files: {skills/kind/SKILL.md: guide.md}}
  - {id: prod, kind: profile, title: Production, config: {server: {agui: false}}}
  - {id: all, kind: bundle, title: All, includes: [base, kind, acme/prod]}
  - {id: rules, kind: builder-skill, title: Rules, files: {rules.md: guide.md}}
`

// writeTestPack creates a studio folder.
func writeTestPack(t *testing.T, manifest string) string {
	t.Helper()
	dir := t.TempDir()
	writeTestProjectFile(t, dir, SetupFile, manifest)
	writeTestProjectFile(t, dir, "config.yaml", testConfig)
	writeTestProjectFile(t, dir, "guide.md", "Be kind.\n")
	return dir
}

// applyTestPack reviews and applies resources, and returns the result of the review.
func applyTestPack(t *testing.T, srv *Server, selection map[string]any) map[string]any {
	t.Helper()
	review := call(t, srv, "POST", "/api/packs/preview", selection, 200)
	call(t, srv, "POST", "/api/packs/apply", map[string]any{"review": review["review"]}, 200)
	// A review works once.
	call(t, srv, "POST", "/api/packs/apply", map[string]any{"review": review["review"]}, 409)
	return review
}

// TestPackInstallsIntoAnAgent shows only changes and keeps the comments of config.yaml.
func TestPackInstallsIntoAnAgent(t *testing.T) {
	srv, project := newTestStudio(t, writeTestPack(t, testPack))
	writeTestProjectFile(t, project, "config.yaml", testConfig+"server:\n  port: 1 # keep\n")
	selection := map[string]any{"project": "alpha", "resources": []string{"acme/kind", "acme/prod"}}
	applyTestPack(t, srv, selection)
	config := readTestFile(t, project, "config.yaml")
	if !strings.Contains(config, "port: 1 # keep") || !strings.Contains(config, "agui: false") || readTestFile(t, project, "skills/kind/SKILL.md") == "" {
		t.Fatalf("unexpected project:\n%s", config)
	}
	if again := call(t, srv, "POST", "/api/packs/preview", selection, 200); again["kind"] != "message" || len(again["files"].([]any)) != 0 {
		t.Fatalf("an installed resource has nothing to change: %v", again)
	}
}

// TestPackRecordsWhatItInstalled writes the version and digests to the lock, and protects local edits in an upgrade.
func TestPackRecordsWhatItInstalled(t *testing.T) {
	pack := writeTestPack(t, testPack)
	srv, project := newTestStudio(t, pack)
	selection := map[string]any{"project": "alpha", "resources": []string{"acme/kind", "acme/prod"}}
	applyTestPack(t, srv, selection)
	lock, err := readInstallLock(project)
	if err != nil || lock.Resources["acme/kind"].Version != "1.0.0" || lock.Resources["acme/kind"].Files["skills/kind/SKILL.md"] != sha256Hex([]byte("Be kind.\n")) {
		t.Fatalf("unexpected lock: %+v %v", lock, err)
	}
	writeTestProjectFile(t, pack, "guide.md", "Be kinder.\n")
	applyTestPack(t, srv, selection)
	writeTestProjectFile(t, project, "skills/kind/SKILL.md", "Mine.\n")
	call(t, srv, "POST", "/api/packs/preview", selection, 409)
	// A damaged record no longer tells which files are local edits.
	writeTestProjectFile(t, project, "harnest-studio.lock", "resources: [")
	if message := call(t, srv, "POST", "/api/packs/preview", selection, 409)["detail"]; !strings.Contains(message.(string), "damaged") {
		t.Fatalf("unexpected message: %v", message)
	}
}

// TestPackCreatesAnAgent writes a bundle into a new folder and never into an existing one.
func TestPackCreatesAnAgent(t *testing.T) {
	srv, project := newTestStudio(t, writeTestPack(t, testPack))
	workspace := filepath.Dir(project)
	selection := map[string]any{"resources": []string{"acme/all"}, "directory": workspace, "name": "beta"}
	applyTestPack(t, srv, selection)
	if !strings.Contains(readTestFile(t, workspace, "beta/config.yaml"), "agui: false") || readTestFile(t, workspace, "beta/skills/kind/SKILL.md") == "" {
		t.Fatal("the new agent is incomplete")
	}
	call(t, srv, "POST", "/api/packs/preview", selection, 409)
	entries, err := os.ReadDir(workspace)
	if err != nil || len(entries) != 2 {
		t.Fatalf("temporary folders were left behind: %v %v", entries, err)
	}
	for _, item := range call(t, srv, "GET", "/api/packs", nil, 200)["resources"].([]any) {
		resource := item.(map[string]any)
		if creates := resource["id"] == "acme/base" || resource["id"] == "acme/all"; resource["creates_agent"] != creates {
			t.Errorf("unexpected creates_agent: %v", resource)
		}
	}
}

// TestPackErrorsStopTheStart reports broken bundles and settings before a user can select them.
func TestPackErrorsStopTheStart(t *testing.T) {
	for want, change := range map[string][2]string{
		"includes itself": {"includes: [base, kind, acme/prod]", "includes: [all]"},
		"no loaded pack":  {"includes: [base, kind, acme/prod]", "includes: [missing]"},
		"between 1 and":   {"timeout: 60", "timeout: 99999"},
		"without cred":    {"https://ai.acme.example/v1", "https://user:pw@ai.acme.example/v1"},
		"leaves the":      {"timeout: 60", "ca_bundle: ../secret.pem"},
	} {
		_, err := New(Config{Workspace: t.TempDir(), Setup: companySetup(writeTestPack(t, strings.Replace(testPack, change[0], change[1], 1)))})
		if err == nil || !strings.Contains(strings.ToLower(err.Error()), want) {
			t.Errorf("want %q, got %v", want, err)
		}
	}
}

// TestDefaultUIPackIsComplete serves every module that another module of the UI imports.
func TestDefaultUIPackIsComplete(t *testing.T) {
	srv, _ := newTestStudio(t)
	files, err := defaultUIPackFS()
	if err != nil {
		t.Fatal(err)
	}
	for asset := range srv.defaultPack.AllowedAssets {
		file, err := files.Open(asset)
		if err != nil {
			t.Errorf("%s is declared but missing", asset)
			continue
		}
		_ = file.Close()
	}
	entries, err := os.ReadDir("assets/ui_packs/default/assets")
	if err != nil {
		t.Fatal(err)
	}
	for _, entry := range entries {
		if !srv.defaultPack.AllowedAssets["assets/"+entry.Name()] {
			t.Errorf("%s is not declared in studio.yaml", entry.Name())
		}
	}
}
