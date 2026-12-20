// Verifies Playground Builder, Studio, MCP, and Fused Connectors routes mounted on native `harnest serve` and `--reload`.
package main

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"
)

// TestNativeServeReloadBuilderStudioAndConnectors verifies Builder YAML form edits under `--reload` trigger a live reload.
func TestNativeServeReloadBuilderStudioAndConnectors(t *testing.T) {
	project := filepath.Join(t.TempDir(), "studio-reload-agent")
	if _, _, err := executeForTest(t, defaultSystem(), "init", project, "--framework", "harnest", "--minimal"); err != nil {
		t.Fatalf("init native project failed: %v", err)
	}
	cfgPath := filepath.Join(project, "config.yaml")
	origCfg := string(mustReadTestFile(t, cfgPath))
	// Prepend a header comment so comment-preserving config.yaml Builder form patching can be verified.
	if err := os.WriteFile(cfgPath, []byte("# Preserve top comment\n"+origCfg), 0o600); err != nil {
		t.Fatalf("write commented config.yaml: %v", err)
	}

	port := reserveFreeTCPPort(t)
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()

	var serveExited bool
	done := launchReloadServeForTest(ctx, t, project, port)
	defer waitForServeShutdown(t, cancel, done, &serveExited)

	base := fmt.Sprintf("http://127.0.0.1:%d", port)
	waitForServeHealth(t, base, done, &serveExited)
	gen1 := mustGetPlainText(t, base+"/_harnest/generation")

	assertStudioAndConnectorsAvailable(t, base, true)
	patchConfigDisplayNameViaBuilderForm(t, base)
	waitForGenerationRotation(t, base, gen1)
	assertPatchedConfigYAMLPreservedComment(t, cfgPath)
}

// launchReloadServeForTest runs `harnest serve <project> --reload --port <port>` in a background goroutine.
func launchReloadServeForTest(ctx context.Context, t *testing.T, project string, port int) <-chan error {
	t.Helper()
	done := make(chan error, 1)
	go func() {
		root := newRootCommand(defaultSystem(), "test")
		root.SetOut(io.Discard)
		root.SetErr(io.Discard)
		root.SetArgs([]string{"serve", project, "--reload", "--host", "127.0.0.1", "--port", fmt.Sprintf("%d", port)})
		done <- root.ExecuteContext(ctx)
	}()
	return done
}

// waitForServeShutdown cancels ctx and waits for the background `harnest serve` command to exit cleanly.
func waitForServeShutdown(t *testing.T, cancel context.CancelFunc, done <-chan error, exited *bool) {
	t.Helper()
	cancel()
	// Skip channel receive when an early startup failure already consumed the completion value.
	if *exited {
		return
	}
	select {
	case <-done:
		*exited = true
	case <-time.After(10 * time.Second):
		t.Fatal("timed out waiting for harnest serve --reload to exit")
	}
}

// waitForServeHealth polls GET /healthz until the loopback server accepts connections or done exits early.
func waitForServeHealth(t *testing.T, base string, done <-chan error, exited *bool) {
	t.Helper()
	deadline := time.Now().Add(15 * time.Second)
	for time.Now().Before(deadline) {
		select {
		case err := <-done:
			*exited = true
			t.Fatalf("harnest serve --reload exited early before /healthz: %v", err)
		default:
		}
		resp, err := http.Get(base + "/healthz")
		// Treat HTTP 200 on /healthz as ready for Playground API requests.
		if err == nil {
			_ = resp.Body.Close()
			if resp.StatusCode == http.StatusOK {
				return
			}
		}
		time.Sleep(50 * time.Millisecond)
	}
	t.Fatalf("server at %s never became healthy", base)
}

// mustGetPlainText fetches url and returns its trimmed UTF-8 body on HTTP 200.
func mustGetPlainText(t *testing.T, url string) string {
	t.Helper()
	resp, err := http.Get(url)
	// Fail immediately if the HTTP GET itself errors.
	if err != nil {
		t.Fatalf("GET %s failed: %v", url, err)
	}
	defer resp.Body.Close()
	raw, _ := io.ReadAll(resp.Body)
	// Require HTTP 200 OK before returning body text.
	if resp.StatusCode != http.StatusOK {
		t.Fatalf("GET %s returned %d: %s", url, resp.StatusCode, string(raw))
	}
	return strings.TrimSpace(string(raw))
}

// mustGetJSON fetches url and decodes its JSON object response on HTTP 200.
func mustGetJSON(t *testing.T, url string) map[string]any {
	t.Helper()
	raw := mustGetPlainText(t, url)
	var out map[string]any
	// Fail if the endpoint returned malformed JSON.
	if err := json.Unmarshal([]byte(raw), &out); err != nil {
		t.Fatalf("decode JSON from %s: %v (raw=%s)", url, err, raw)
	}
	return out
}

// assertStudioAndConnectorsAvailable verifies `/_harnest/{authoring,studio,mcp,connectors}` respond with v0.5.1 shapes.
func assertStudioAndConnectorsAvailable(t *testing.T, base string, wantEditable bool) {
	t.Helper()
	auth := mustGetJSON(t, base+"/_harnest/authoring")
	// Confirm authoring availability matches whether `--reload` editing is enabled.
	if got, _ := auth["available"].(bool); got != wantEditable {
		t.Fatalf("expected authoring available=%v, got %+v", wantEditable, auth)
	}
	studio := mustGetJSON(t, base+"/_harnest/studio")
	// Confirm Studio reports the native Harnest framework projection.
	if studio["framework"] != "harnest" {
		t.Fatalf("expected studio framework=harnest, got %+v", studio)
	}
	_ = mustGetJSON(t, base+"/_harnest/mcp")
	conn := mustGetJSON(t, base+"/_harnest/connectors")
	// Confirm Connectors catalog returns boolean availability without 404.
	if _, ok := conn["available"].(bool); !ok {
		t.Fatalf("expected boolean available key from connectors catalog, got %+v", conn)
	}
}

// patchConfigDisplayNameViaBuilderForm reads `GET /_harnest/authoring/form` for `config.yaml` and saves an updated displayName.
func patchConfigDisplayNameViaBuilderForm(t *testing.T, base string) {
	t.Helper()
	form := mustGetJSON(t, base+"/_harnest/authoring/form?path=config.yaml&line=1")
	rev, _ := form["revision"].(string)
	// Require a non-empty sha256 revision token before submitting the form update.
	if rev == "" {
		t.Fatalf("expected non-empty revision from authoring/form, got %+v", form)
	}
	payload, _ := json.Marshal(map[string]any{
		"path":     "config.yaml",
		"line":     1,
		"revision": rev,
		"fields": map[string]any{
			"displayName": "Updated via Builder form.",
		},
	})
	req, err := http.NewRequest(http.MethodPut, base+"/_harnest/authoring/form", bytes.NewReader(payload))
	if err != nil {
		t.Fatalf("build PUT authoring/form request: %v", err)
	}
	req.Header.Set("Content-Type", "application/json")
	resp, err := http.DefaultClient.Do(req)
	if err != nil {
		t.Fatalf("PUT authoring/form failed: %v", err)
	}
	defer resp.Body.Close()
	raw, _ := io.ReadAll(resp.Body)
	// Require HTTP 200 OK on revision-matched Builder form save.
	if resp.StatusCode != http.StatusOK {
		t.Fatalf("PUT authoring/form returned %d: %s", resp.StatusCode, string(raw))
	}
}

// waitForGenerationRotation polls `/_harnest/generation` until `--reload` swaps in a new server generation.
func waitForGenerationRotation(t *testing.T, base, prevGen string) {
	t.Helper()
	deadline := time.Now().Add(15 * time.Second)
	for time.Now().Before(deadline) {
		resp, err := http.Get(base + "/_harnest/generation")
		// Ignore transient connection resets while the listener restarts across generations.
		if err == nil {
			raw, _ := io.ReadAll(resp.Body)
			_ = resp.Body.Close()
			cur := strings.TrimSpace(string(raw))
			if resp.StatusCode == http.StatusOK && cur != "" && cur != prevGen {
				return
			}
		}
		time.Sleep(100 * time.Millisecond)
	}
	t.Fatalf("expected reload generation to rotate away from %q", prevGen)
}

// assertPatchedConfigYAMLPreservedComment checks that `config.yaml` updated displayName while keeping comments and metadata.name.
func assertPatchedConfigYAMLPreservedComment(t *testing.T, path string) {
	t.Helper()
	text := string(mustReadTestFile(t, path))
	assertContainsAll(t, "patched config.yaml", text, []string{
		"# Preserve top comment",
		"displayName: Updated via Builder form.",
		"name: studio-reload-agent",
	})
}
