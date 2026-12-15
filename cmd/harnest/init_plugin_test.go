// Tests harnest init for plugin frameworks against a faked environment sync.

package main

import (
	"context"
	"encoding/json"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"strings"
	"testing"
)

// pluginInitSystem fakes environment sync and answers the plugin scaffold
// query with files, as `python -m harnest.frameworks scaffold` would print them.
func pluginInitSystem(t *testing.T, files map[string]string) system {
	t.Helper()
	root := t.TempDir()
	t.Setenv("HARNEST_ENV_TEST_CALLS", filepath.Join(root, "calls.txt"))
	payload, err := json.Marshal(map[string]any{"files": files})
	if err != nil {
		t.Fatal(err)
	}
	sys := environmentTestSystem(t, root)
	sys.commandContext = func(ctx context.Context, name string, args ...string) *exec.Cmd {
		if slices.Contains(args, "harnest.frameworks") {
			return exec.CommandContext(ctx, "sh", "-c", `printf '%s' "$0"`, string(payload))
		}
		return exec.CommandContext(ctx, name, args...)
	}
	return sys
}

func TestInitPluginFrameworkWritesPackageAndPluginStarterFiles(t *testing.T) {
	sys := pluginInitSystem(t, map[string]string{
		"starter/crew/README.md.tmpl": "# crewai notes for {{.Name}}\n",
		"advanced/agent.py.tmpl":      "root_agent = '{{.Name}} crew'\n",
		"advanced/crew/tasks.yaml":    "tasks: []\n",
	})
	for _, mode := range []string{"managed", "advanced"} {
		t.Run(mode, func(t *testing.T) {
			agent := filepath.Join(t.TempDir(), "crew-agent")
			if _, _, err := executeForTest(
				t, sys, "init", agent, "--framework", "crewai",
				"--framework-package", "harnest-crewai>=0.1,<1", "--mode", mode,
			); err != nil {
				t.Fatal(err)
			}
			config := string(mustReadTestFile(t, filepath.Join(agent, "config.yaml")))
			if !strings.Contains(config, "    name: crewai\n    package: \"harnest-crewai>=0.1,<1\"\n") {
				t.Fatalf("config.yaml does not record the plugin package:\n%s", config)
			}
			notes := string(mustReadTestFile(t, filepath.Join(agent, "crew", "README.md")))
			if notes != "# crewai notes for crew_agent\n" {
				t.Fatalf("plugin starter file not applied: %q", notes)
			}
			agentSource := string(mustReadTestFile(t, filepath.Join(agent, "agent.py")))
			_, statErr := os.Stat(filepath.Join(agent, "crew", "tasks.yaml"))
			if advanced := mode == "advanced"; advanced != (agentSource == "root_agent = 'crew_agent crew'\n") || advanced != (statErr == nil) {
				t.Fatalf("%s mode wrote agent.py %q and crew/tasks.yaml err=%v", mode, agentSource, statErr)
			}
		})
	}
}

func TestInitPluginFrameworkRollsBackUnsafeScaffolds(t *testing.T) {
	for name, files := range map[string]map[string]string{
		"replaces config":          {"starter/config.yaml": "spec: {}\n"},
		"escapes the agent":        {"starter/../outside.py": "x = 1\n"},
		"unknown template field":   {"starter/notes.md.tmpl": "{{.Secret}}\n"},
		"no advanced agent module": {"starter/README.md": "hello\n"},
	} {
		t.Run(name, func(t *testing.T) {
			agent := filepath.Join(t.TempDir(), "crew-agent")
			_, _, err := executeForTest(
				t, pluginInitSystem(t, files), "init", agent, "--framework", "crewai",
				"--framework-package", "harnest-crewai", "--mode", "advanced",
			)
			if err == nil {
				t.Fatal("unsafe plugin scaffold was accepted")
			}
			if _, statErr := os.Lstat(agent); !os.IsNotExist(statErr) {
				t.Fatalf("failed init left %s behind (%v)", agent, statErr)
			}
		})
	}
}

func TestInitRejectsInvalidPluginSelections(t *testing.T) {
	for _, arguments := range [][]string{
		{"--framework", "crewai"},
		{"--framework", "adk", "--framework-package", "harnest-adk"},
		{"--framework", "crewai", "--framework-package", "--index-url=https://example.test"},
		{"--framework-package", "harnest-crewai", "--template", "harnest-template-example"},
	} {
		agent := filepath.Join(t.TempDir(), "crew-agent")
		command := append([]string{"init", agent}, arguments...)
		if _, _, err := executeForTest(t, defaultSystem(), command...); err == nil {
			t.Errorf("init %v succeeded", arguments)
		}
		if _, statErr := os.Lstat(agent); !os.IsNotExist(statErr) {
			t.Errorf("init %v wrote files before rejecting its flags", arguments)
		}
	}
}
