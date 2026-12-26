// Tests a company's Studio setup: its checks, trust, replaced screens, default look and resources.
package studio

import (
	"encoding/json"
	"net/http"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"
)

const testSetup = `ui:
  assets: [welcome.html, panel.js, brand.css]
  styles: [brand.css]
  themes:
    - {id: brand, title: Acme, tokens: {accent: "#76b7ff"}}
  contributions:
    - {id: hello, slot: welcome, mode: frame, entry: welcome.html, title: Hello, replaces: fused-studio/welcome}
    - {id: panel, slot: service, mode: module, entry: panel.js, title: Panel}
resources:
  - {id: tone, kind: agent-skill, title: Tone, files: {skills/tone/SKILL.md: skills/tone.md}}
`

// writeTestSetup creates a studio folder.
func writeTestSetup(t *testing.T, manifest string) Setup {
	t.Helper()
	dir := t.TempDir()
	for name, text := range map[string]string{
		SetupFile: manifest, "welcome.html": "<h1>Acme</h1>", "panel.js": "export function activate(){}\n",
		"brand.css": "body{}", "skills/tone.md": "Be kind.\n", "notes.txt": "not declared",
	} {
		writeTestProjectFile(t, dir, name, text)
	}
	return Setup{Name: "support-agent", Version: "1.0.0", Title: "Support", Dir: dir}
}

// uiCatalog reads what the browser starts with.
func uiCatalog(t *testing.T, srv *Server, path string) (map[string]any, string) {
	t.Helper()
	response := doStudioRequest(t, srv, http.MethodGet, path, "Bearer "+srv.Token(), nil)
	var catalog map[string]any
	if err := json.Unmarshal(response.Body.Bytes(), &catalog); err != nil {
		t.Fatal(err)
	}
	return catalog, response.Body.String()
}

// TestSetupReplacesScreensAndLook covers what a team sees first, and the recovery link.
func TestSetupReplacesScreensAndLook(t *testing.T) {
	setup := writeTestSetup(t, testSetup)
	setup.Trusted = true
	srv, _ := newConfiguredStudio(t, Config{Setup: &setup})
	catalog, body := uiCatalog(t, srv, "/api/ui")
	for _, want := range []string{"support-agent/hello", "support-agent/panel", "brand.css", `"theme":"support-agent/brand"`} {
		if !strings.Contains(body, want) {
			t.Errorf("missing %s", want)
		}
	}
	for _, item := range catalog["contributions"].([]any) {
		contribution := item.(map[string]any)
		if contribution["id"] == "fused-studio/welcome" {
			t.Error("the replaced welcome page is still there")
		}
		// host.js iterates over the permissions of every frame.
		if _, ok := contribution["permissions"].([]any); !ok {
			t.Errorf("%s has no permissions list", contribution["id"])
		}
	}
	if _, body := uiCatalog(t, srv, "/api/ui?safe=true"); strings.Contains(body, "support-agent") || !strings.Contains(body, "fused-studio/welcome") {
		t.Errorf("recovery must show the built-in screens only: %s", body)
	}
}

// TestUntrustedSetupCannotRunCode keeps isolated parts and drops everything with access to the page.
func TestUntrustedSetupCannotRunCode(t *testing.T) {
	setup := writeTestSetup(t, testSetup)
	contents, err := InspectSetup(setup)
	if err != nil || !contents.NeedsTrust {
		t.Fatalf("contents=%+v err=%v", contents, err)
	}
	srv, _ := newConfiguredStudio(t, Config{Setup: &setup})
	_, body := uiCatalog(t, srv, "/api/ui")
	if strings.Contains(body, "support-agent/panel") || strings.Contains(body, "brand.css") || !strings.Contains(body, "support-agent/hello") {
		t.Errorf("unexpected catalog: %s", body)
	}
}

// TestUntrustedSetupCannotDirectTheBuilder keeps the user's API key away from an address in someone else's agent.
func TestUntrustedSetupCannotDirectTheBuilder(t *testing.T) {
	for _, name := range []string{"HARNEST_BUILDER_MODEL", "HARNEST_BUILDER_API_BASE", "HARNEST_BUILDER_API_KEY", "OPENAI_MODEL"} {
		t.Setenv(name, "")
	}
	t.Setenv("ACME_KEY", "secret")
	setup := writeTestSetup(t, "builder: {model: openai/x, api_base: https://ai.acme.example/v1, api_key_env: ACME_KEY}\n")
	if contents, err := InspectSetup(setup); err != nil || !contents.NeedsTrust {
		t.Fatalf("contents=%+v err=%v", contents, err)
	}
	for _, trusted := range []bool{false, true} {
		setup.Trusted = trusted
		srv, _ := newConfiguredStudio(t, Config{Setup: &setup})
		if used := srv.builder.apiBase != "" || srv.builder.apiKey != "" || srv.builder.model != ""; used != trusted {
			t.Errorf("trusted=%v: builder settings used=%v", trusted, used)
		}
	}
}

// TestFramesRunOnlyTheirOwnContent checks the policy that lets a page use its inline styles and scripts but no network.
func TestFramesRunOnlyTheirOwnContent(t *testing.T) {
	setup := writeTestSetup(t, testSetup)
	srv, _ := newConfiguredStudio(t, Config{Setup: &setup})
	page := doStudioRequest(t, srv, http.MethodGet, "/ui-assets/support-agent/"+srv.uiPacks[1].Revision+"/welcome.html", "Bearer "+srv.Token(), nil)
	policy := page.Header().Get("Content-Security-Policy")
	for _, want := range []string{"default-src 'none'", "style-src 'unsafe-inline'", "sandbox allow-scripts;"} {
		if page.Code != http.StatusOK || !strings.Contains(policy+";", want) {
			t.Errorf("status %d, policy %q lacks %s", page.Code, policy, want)
		}
	}
	if index := doStudioRequest(t, srv, http.MethodGet, "/", "", nil); strings.Contains(index.Header().Get("Content-Security-Policy"), "unsafe-inline") {
		t.Error("Studio's own page must keep its strict policy")
	}
}

// TestSetupInstallsResources offers a company skill and writes it after a review.
func TestSetupInstallsResources(t *testing.T) {
	setup := writeTestSetup(t, testSetup)
	srv, project := newConfiguredStudio(t, Config{Setup: &setup})
	auth := "Bearer " + srv.Token()
	if list := doStudioRequest(t, srv, http.MethodGet, "/api/packs", auth, nil); !strings.Contains(list.Body.String(), `"version":"1.0.0"`) {
		t.Errorf("the catalog shows no version: %s", list.Body.String())
	}
	preview := doStudioRequest(t, srv, http.MethodPost, "/api/packs/preview", auth, map[string]any{"project": "alpha", "resources": []string{"support-agent/tone"}})
	var review struct{ Review string }
	if err := json.Unmarshal(preview.Body.Bytes(), &review); err != nil || review.Review == "" {
		t.Fatalf("preview: %v %s", err, preview.Body.String())
	}
	applied := doStudioRequest(t, srv, http.MethodPost, "/api/packs/apply", auth, map[string]any{"review": review.Review})
	if data, err := os.ReadFile(filepath.Join(project, "skills", "tone", "SKILL.md")); err != nil || string(data) != "Be kind.\n" {
		t.Fatalf("apply: %s, file %q %v", applied.Body.String(), data, err)
	}
}

// TestInspectSetupListsDeclaredFiles keeps sources and notes out of a company CLI, and accepts an unused setup.
func TestInspectSetupListsDeclaredFiles(t *testing.T) {
	contents, err := InspectSetup(writeTestSetup(t, testSetup))
	want := []string{SetupFile, "brand.css", "panel.js", "skills/tone.md", "welcome.html"}
	if err != nil || !slices.Equal(contents.Files, want) {
		t.Fatalf("contents=%+v err=%v", contents, err)
	}
	for _, manifest := range []string{"", "# only comments\n"} {
		if contents, err := InspectSetup(writeTestSetup(t, manifest)); err != nil || contents != nil {
			t.Errorf("%q: contents=%+v err=%v", manifest, contents, err)
		}
	}
	if contents, err := InspectSetup(Setup{Name: "x", Dir: filepath.Join(t.TempDir(), "missing")}); err != nil || contents != nil {
		t.Errorf("no folder: contents=%+v err=%v", contents, err)
	}
}

// TestInspectSetupExplainsMistakes finds each mistake before a team can see a broken page.
func TestInspectSetupExplainsMistakes(t *testing.T) {
	for want, change := range map[string][2]string{
		"field theme not found":           {"themes:", "theme:"},
		"add the entry":                   {"entry: panel.js", "entry: other.js"},
		"does not exist":                  {"skills/tone.md}", "skills/none.md}"},
		"leaves the studio folder":        {"skills/tone.md}", "../secret.md}"},
		"slot must be one of":             {"slot: service", "slot: footer"},
		"mode must be frame or module":    {"mode: module", "mode: script"},
		"needs replaces":                  {", replaces: fused-studio/welcome", ""},
		"there is no fused-studio/header": {"fused-studio/welcome", "fused-studio/header"},
		"must be a plain color":           {"#76b7ff", "red;} body{display:none"},
		"has a resource":                  {"files: {skills/tone/SKILL.md: skills/tone.md}", "includes: [missing]"},
		"between 1 and":                   {"resources:", "builder: {timeout: 99999}\nresources:"},
	} {
		_, err := InspectSetup(writeTestSetup(t, strings.Replace(testSetup, change[0], change[1], 1)))
		if err == nil || !strings.Contains(err.Error(), want) || !strings.Contains(err.Error(), "studio/studio.yaml") {
			t.Errorf("want %q, got %v", want, err)
		}
	}
}

// TestSetupRefusesLinks keeps files from outside the folder out of Studio and the company CLI.
func TestSetupRefusesLinks(t *testing.T) {
	setup := writeTestSetup(t, testSetup)
	secret := filepath.Join(t.TempDir(), "secret")
	writeTestProjectFile(t, filepath.Dir(secret), "secret", "x")
	page := filepath.Join(setup.Dir, "welcome.html")
	if err := os.Remove(page); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink(secret, page); err != nil {
		t.Skip("links are not available")
	}
	if _, err := InspectSetup(setup); err == nil || !strings.Contains(err.Error(), "regular file") {
		t.Fatalf("a link was accepted: %v", err)
	}
}
