// Tests how a pack agent's studio folder reaches Studio: from the author's folder and from the company CLI.
package main

import (
	"bytes"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/spf13/cobra"

	"harnest.dev/harnest/internal/packagent"
	"harnest.dev/harnest/internal/packbinary"
	"harnest.dev/harnest/internal/studio"
)

const companyScreens = `ui:
  assets: [welcome.html, panel.js]
  contributions:
    - {id: hello, slot: welcome, mode: frame, entry: welcome.html, title: Hello, replaces: fused-studio/welcome}
    - {id: panel, slot: service, mode: module, entry: panel.js, title: Panel}
`

// addCompanyScreens gives an original agent a setup, next to files that must stay with its author.
func addCompanyScreens(t *testing.T, original string) string {
	t.Helper()
	dir := filepath.Join(original, "studio")
	for name, text := range map[string]string{
		"studio.yaml": companyScreens, "welcome.html": "<h1>Acme</h1>", "panel.js": "export function activate(){}\n",
		"src/panel.tsx": "// source", "node_modules/react/index.js": "// package",
	} {
		writePackFixtureFile(t, filepath.Join(dir, filepath.FromSlash(name)), text)
	}
	return dir
}

// findStudioSetup returns what `studio` would load and what it prints.
func findStudioSetup(sys system, workspace string, trust bool) (*studio.Setup, string) {
	var stderr bytes.Buffer
	command := &cobra.Command{}
	command.SetErr(&stderr)
	app := &application{system: sys, embeddedPack: sys.embeddedPack}
	return app.studioSetup(command, workspace, trust), stderr.String()
}

// expectNoStudioSetup fails unless Studio would start without company screens and print only the wanted text.
func expectNoStudioSetup(t *testing.T, sys system, workspace, want string) {
	t.Helper()
	if setup, output := findStudioSetup(sys, workspace, true); setup != nil || !strings.Contains(output, want) || (want == "" && output != "") {
		t.Fatalf("setup=%+v output=%q", setup, output)
	}
}

// TestCompanyCLIBringsItsStudio proves that teams get the screens in any folder, without a flag or an upgrade of their agents.
func TestCompanyCLIBringsItsStudio(t *testing.T) {
	original := writeOriginalAgent(t)
	plain := compileCompanyCLI(t, original)
	expectNoStudioSetup(t, plain, t.TempDir(), "")
	addCompanyScreens(t, original)
	acme := compileCompanyCLI(t, original)
	setup, output := findStudioSetup(acme, t.TempDir(), false)
	if setup == nil || !setup.Trusted || setup.Name != "support-agent" || output != "" {
		t.Fatalf("setup=%+v output=%q", setup, output)
	}
	for _, folder := range []string{
		filepath.Join(setup.Dir, "src"), filepath.Join(setup.Dir, "node_modules"),
		filepath.Join(acme.embeddedPack.AgentDir(), packbinary.StudioDirectory),
	} {
		if isDirectory(folder) {
			t.Errorf("the company CLI contains %s", folder)
		}
	}
	if plain.embeddedPack.Manifest.AgentDigest != acme.embeddedPack.Manifest.AgentDigest {
		t.Error("new screens would ask teams to upgrade their agents")
	}
	expectFailure(t, acme, []string{"unknown flag: --trust-ui"}, "studio", "--trust-ui")
}

// TestAuthorTriesTheScreensFirst covers `harnest studio` in the folder of a pack agent.
func TestAuthorTriesTheScreensFirst(t *testing.T) {
	original := writeOriginalAgent(t)
	dir := addCompanyScreens(t, original)
	setup, output := findStudioSetup(defaultSystem(), original, false)
	if setup == nil || setup.Trusted || !strings.Contains(output, "--trust-ui") {
		t.Fatalf("setup=%+v output=%q", setup, output)
	}
	if setup, output = findStudioSetup(defaultSystem(), original, true); setup == nil || !setup.Trusted || output != "" {
		t.Fatalf("setup=%+v output=%q", setup, output)
	}
	// A mistake must not keep the author out of Studio, but must stop a company CLI.
	overwriteFile(t, filepath.Join(dir, "studio.yaml"), strings.Replace(companyScreens, "entry: panel.js", "entry: missing.js", 1))
	expectNoStudioSetup(t, defaultSystem(), original, "missing.js")
	expectFailure(t, defaultSystem(), []string{"studio/studio.yaml", "missing.js"}, "compile", original, "--output", filepath.Join(t.TempDir(), "acme"))
	// Only a pack has screens.
	config := filepath.Join(original, "config.yaml")
	data, err := os.ReadFile(config)
	if err != nil {
		t.Fatal(err)
	}
	overwriteFile(t, config, strings.Replace(string(data), "pack: true\n", "", 1))
	expectNoStudioSetup(t, defaultSystem(), original, "")
}

// TestTemplatesKeepTheOriginal starts an agent from a template in Studio and runs it with the original's content.
func TestTemplatesKeepTheOriginal(t *testing.T) {
	original := writeOriginalAgent(t)
	dir := filepath.Join(original, "studio")
	template := "resources:\n  - {id: retail, kind: template, title: Retail, files: {%s: page.md}}\n"
	writePackFixtureFile(t, filepath.Join(dir, "page.md"), "---\nname: returns\ndescription: Use for returns.\n---\nOffer a refund.\n")
	for file, want := range map[string]string{
		"instructions.md": "the root agent comes from the pack", "lifecycle/log.go": "only the pack can have lifecycle hooks",
		"tools/refund-order.py": "the pack already has tools/refund_order.go",
	} {
		writePackFixtureFile(t, filepath.Join(dir, "studio.yaml"), strings.Replace(template, "%s", file, 1))
		expectFailure(t, defaultSystem(), []string{"resource support-agent/retail", want}, "compile", original, "--output", filepath.Join(t.TempDir(), "acme"))
	}
	overwriteFile(t, filepath.Join(dir, "studio.yaml"), "resources:\n  - {id: prod, kind: profile, title: Production, config: {spec: {storage: {sessions: nowhere}}}}\n")
	expectFailure(t, defaultSystem(), []string{"resource support-agent/prod", "nowhere"}, "compile", original, "--output", filepath.Join(t.TempDir(), "acme"))
	overwriteFile(t, filepath.Join(dir, "studio.yaml"), strings.Replace(template, "%s", "skills/returns/SKILL.md", 1))
	acme := compileCompanyCLI(t, original)
	agent := createAgentInStudio(t, acme, "support-agent/retail")
	if origin, err := packagent.ReadOrigin(agent); err != nil || origin == nil || origin.Name != "support-agent" {
		t.Fatalf("origin=%+v err=%v", origin, err)
	}
	var requests strings.Builder
	t.Setenv("OPENAI_BASE_URL", recordingModel(t, &requests))
	t.Setenv("OPENAI_API_KEY", "test")
	if _, _, err := executeForTest(t, acme, "run", agent, "hi"); err != nil {
		t.Fatal(err)
	}
	assertContainsAll(t, "model request", requests.String(), []string{"ORIGINAL INSTRUCTIONS", "refund_order", "returns"})
}

// createAgentInStudio does what the browser does to start an agent from a template.
func createAgentInStudio(t *testing.T, acme system, template string) string {
	t.Helper()
	app := &application{system: acme, embeddedPack: acme.embeddedPack}
	setup, _ := findStudioSetup(acme, t.TempDir(), false)
	workspace := t.TempDir()
	server, err := studio.New(studio.Config{Workspace: workspace, AgentPack: true, Setup: setup, StartAgent: app.studioAgentStarter()})
	if err != nil {
		t.Fatal(err)
	}
	post := func(path string, body map[string]any) map[string]any {
		data, _ := json.Marshal(body)
		request := httptest.NewRequest(http.MethodPost, "http://127.0.0.1"+path, bytes.NewReader(data))
		request.Header.Set("Authorization", "Bearer "+server.Token())
		response := httptest.NewRecorder()
		server.Handler().ServeHTTP(response, request)
		var result map[string]any
		if err := json.Unmarshal(response.Body.Bytes(), &result); err != nil || response.Code != http.StatusOK {
			t.Fatalf("%s: %d %s", path, response.Code, response.Body.String())
		}
		return result
	}
	review := post("/api/packs/preview", map[string]any{"resources": []string{template}, "directory": workspace, "name": "sales"})
	post("/api/packs/apply", map[string]any{"review": review["review"]})
	return filepath.Join(workspace, "sales")
}

// TestStarterStudioSetupWorks checks the file that init writes, both as written and with its comments removed.
func TestStarterStudioSetupWorks(t *testing.T) {
	dir := filepath.Join(t.TempDir(), "support-agent")
	if _, _, err := executeForTest(t, defaultSystem(), "init", dir, "--pack"); err != nil {
		t.Fatal(err)
	}
	expectNoStudioSetup(t, defaultSystem(), dir, "")
	_, example, _ := strings.Cut(starterStudioSetup, "\n\n")
	overwriteFile(t, filepath.Join(dir, "studio", "studio.yaml"), strings.ReplaceAll("\n"+example, "\n# ", "\n"))
	writePackFixtureFile(t, filepath.Join(dir, "studio", "welcome.html"), "<h1>Hi</h1>")
	writePackFixtureFile(t, filepath.Join(dir, "studio", "skills", "tone.md"), "Be kind.")
	writePackFixtureFile(t, filepath.Join(dir, "studio", "skills", "returns.md"), "Offer a refund.")
	if setup, output := findStudioSetup(defaultSystem(), dir, false); setup == nil || output != "" {
		t.Fatalf("setup=%+v output=%q", setup, output)
	}
}
