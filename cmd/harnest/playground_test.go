package main

import (
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"
)

// withoutPlaygroundArgument verifies the transient CLI handoff before comparing HTTP flags.
func withoutPlaygroundArgument(t *testing.T, call string) string {
	t.Helper()
	args := strings.Split(call, "\t")
	index := slices.Index(args, "--playground-assets")
	if index < 0 || index+1 >= len(args) {
		t.Fatalf("missing playground argument: %s", call)
	}
	if _, err := os.Stat(args[index+1]); !os.IsNotExist(err) {
		t.Fatalf("serve did not release playground assets: %v", err)
	}
	args = append(args[:index], args[index+2:]...)
	// Local dev `harnest serve` also forwards --playground when unconfigured in config.yaml.
	if flagIndex := slices.Index(args, "--playground"); flagIndex >= 0 {
		args = append(args[:flagIndex], args[flagIndex+1:]...)
	}
	return strings.Join(args, "\t")
}

// TestPlaygroundAssetsAreCLIOwnedAndEphemeral keeps eval assets but excludes the retired Studio UI.
func TestPlaygroundAssetsAreCLIOwnedAndEphemeral(t *testing.T) {
	directory, cleanup, err := stagePlayground()
	if err != nil {
		t.Fatal(err)
	}
	defer cleanup()
	for _, name := range []string{"index.html", "playground.css", "playground.js", "builder.js", "builder.css", "selects.js", "selects.css", "markdown.js", "markdown-it.min.js"} {
		if _, err := os.Stat(filepath.Join(directory, name)); err != nil {
			t.Fatal(err)
		}
	}
	for _, name := range []string{"studio.js", "studio.css"} {
		if _, err := os.Stat(filepath.Join(directory, name)); !os.IsNotExist(err) {
			t.Fatalf("retired Studio asset was staged: %s (%v)", name, err)
		}
	}
	args := (serveOptions{playgroundAssets: directory}).arguments("agent")
	if index := slices.Index(args, "--playground-assets"); index < 0 || args[index+1] != directory {
		t.Fatalf("missing CLI asset handoff: %v", args)
	}
	cleanup()
	if _, err := os.Stat(directory); !os.IsNotExist(err) {
		t.Fatalf("playground assets survived CLI shutdown: %v", err)
	}
}

// TestAuthoringWorkspaceIsExplicit verifies the separate source handoff used by reload.
func TestAuthoringWorkspaceIsExplicit(t *testing.T) {
	ordinary := (serveOptions{playgroundAssets: "assets"}).arguments("agent")
	if slices.Contains(ordinary, "--authoring-root") {
		t.Fatal("ordinary launch gained source write authority")
	}
	development := (serveOptions{reload: true, authoringRoot: "/tmp/source", playgroundAssets: "assets"}).arguments("agent")
	index := slices.Index(development, "--authoring-root")
	if index < 0 || development[index+1] != "/tmp/source" {
		t.Fatalf("missing authoring handoff: %v", development)
	}
}

// TestDevPlaygroundFlagFollowsOverridesAndDefaults checks local dev vs explicit Playground flags.
func TestDevPlaygroundFlagFollowsOverridesAndDefaults(t *testing.T) {
	devDefault := (serveOptions{playgroundAssets: "assets", devPlaygroundDefault: true}).arguments("agent")
	if !slices.Contains(devDefault, "--playground") {
		t.Fatalf("expected --playground for unconfigured local dev: %v", devDefault)
	}
	configured := (serveOptions{playgroundAssets: "assets", devPlaygroundDefault: false}).arguments("agent")
	if slices.Contains(configured, "--playground") || slices.Contains(configured, "--no-playground") {
		t.Fatalf("explicit config must control playground without CLI override: %v", configured)
	}
	disabled := (serveOptions{
		playgroundAssets:     "assets",
		devPlaygroundDefault: true,
		playground:           false,
		overrides:            serveOverrides{playground: true},
	}).arguments("agent")
	if !slices.Contains(disabled, "--no-playground") {
		t.Fatalf("expected --no-playground when explicitly disabled: %v", disabled)
	}
}
