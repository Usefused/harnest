// Tests that the language chosen with `harnest init --lang` decides what every add command writes.
package main

import (
	"io/fs"
	"path/filepath"
	"slices"
	"testing"
)

// addedFiles lists the project files that appeared since before, without generated SDKs.
func addedFiles(t *testing.T, project string, before []string) []string {
	t.Helper()
	var files []string
	err := filepath.WalkDir(project, func(path string, entry fs.DirEntry, err error) error {
		// Report unreadable folders instead of passing on an incomplete list.
		if err != nil {
			return err
		}
		if entry.IsDir() && entry.Name() == ".harnest" {
			return filepath.SkipDir
		}
		relative, err := filepath.Rel(project, path)
		if !entry.IsDir() && !slices.Contains(before, filepath.ToSlash(relative)) {
			files = append(files, filepath.ToSlash(relative))
		}
		return err
	})
	if err != nil {
		t.Fatal(err)
	}
	return files
}

// codeCommands holds each command that writes code and the path of its file without the extension.
var codeCommands = map[string][]string{
	"tools/lookup":                 {"add", "tool", "lookup"},
	"tasks/report":                 {"add", "task", "report"},
	"cron/digest":                  {"add", "cron", "digest"},
	"lifecycle/audit":              {"add", "lifecycle", "audit"},
	"lib/house_style":              {"add", "eval", "house-style", "--metric", "custom"},
	"extensions/billing/extension": {"extensions", "init", "billing"},
}

// TestEveryAddCommandIsCovered makes a new add command state whether it follows the project's language.
func TestEveryAddCommandIsCovered(t *testing.T) {
	// These kinds write YAML or Markdown, which no language changes.
	covered := []string{"mcp", "subagent"}
	for _, arguments := range codeCommands {
		covered = append(covered, arguments[1])
	}
	for _, command := range (&application{system: defaultSystem()}).newAddCommand().Commands() {
		if !slices.Contains(covered, command.Name()) {
			t.Errorf("harnest add %s is not covered: add it to codeCommands if it writes code", command.Name())
		}
	}
}

// TestEveryAddCommandFollowsTheProjectLanguage runs every command in projects of each language and compiles the result.
func TestEveryAddCommandFollowsTheProjectLanguage(t *testing.T) {
	for _, tc := range []struct {
		name, extension string
		initArgs        []string
	}{
		{"no flag", ".go", nil},
		{"no flag minimal", ".go", []string{"--minimal"}},
		{"go", ".go", []string{"--lang", "go"}},
		{"python", ".py", []string{"--lang", "py"}},
		{"python minimal", ".py", []string{"--lang", "py", "--minimal"}},
		{"typescript", ".ts", []string{"--lang", "ts"}},
		{"typescript minimal", ".ts", []string{"--lang", "ts", "--minimal"}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			requireLifecycleToolchain(t, map[string]string{".go": "go", ".py": "python", ".ts": "ts"}[tc.extension])
			project := initProjectForTest(t, "agent", tc.initArgs...)
			before := addedFiles(t, project, nil)
			for path, arguments := range codeCommands {
				runCLICommand(t, append(slices.Clone(arguments), "--project", project)...)
				assertFilesExist(t, project, []string{path + tc.extension})
			}
			assertOneLanguage(t, addedFiles(t, project, before), tc.extension)
			t.Setenv("OPENAI_BASE_URL", "http://127.0.0.1:1")
			t.Setenv("OPENAI_MODEL", "test")
			compileMixedBundle(t, project)
		})
	}
}

// assertOneLanguage fails on source or a Go manifest that belongs to another language than the project.
func assertOneLanguage(t *testing.T, files []string, projectExtension string) {
	t.Helper()
	for _, file := range files {
		extension := filepath.Ext(file)
		if slices.Contains([]string{".go", ".py", ".ts", ".js"}, extension) && extension != projectExtension {
			t.Errorf("unexpected %s in a %s project", file, projectExtension)
		}
		if file == "go.mod" && projectExtension != ".go" {
			t.Errorf("go.mod does not belong in a %s project", projectExtension)
		}
	}
}

// TestFilesInAnotherLanguageKeepTheProjectLanguage covers files that a team writes by hand, with their manifests.
func TestFilesInAnotherLanguageKeepTheProjectLanguage(t *testing.T) {
	for language, extension := range map[string]string{"go": ".go", "py": ".py", "ts": ".ts"} {
		t.Run(language, func(t *testing.T) {
			project := initProjectForTest(t, "agent", "--lang", language, "--minimal")
			for _, guest := range []string{"tools/a.go", "tools/b.py", "tools/c.ts", "pyproject.toml"} {
				writeTestFile(t, project, guest, "")
			}
			// Manifests of the project's own language already exist and must stay valid.
			if _, err := ensureFiles(project, map[string]string{"go.mod": "add/go.mod.tmpl", "package.json": "add/package.json.tmpl"}); err != nil {
				t.Fatal(err)
			}
			runCLICommand(t, "add", "tool", "next", "--project", project)
			assertFilesExist(t, project, []string{"tools/next" + extension})
		})
	}
}

// TestProjectLanguageReadsTheRootAgent covers projects that init did not write.
func TestProjectLanguageReadsTheRootAgent(t *testing.T) {
	for name, tc := range map[string]struct {
		entrypoint string
		files      []string
		want       string
	}{
		"renamed python root":          {"app.main:root", []string{"app/main.py", "go.mod", "package.json"}, "python"},
		"javascript root":              {"agent:default", []string{"agent.js", "package.json"}, "js"},
		"root without entrypoint":      {"", []string{"agent.py"}, "python"},
		"go project with pyproject":    {"", []string{"go.mod", "pyproject.toml"}, "go"},
		"declarative python manifest":  {"", []string{"pyproject.toml"}, "python"},
		"declarative node manifest":    {"", []string{"package.json"}, "ts"},
		"declarative without manifest": {"", nil, "go"},
	} {
		t.Run(name, func(t *testing.T) {
			project := t.TempDir()
			// spec.learning no longer loads, as in a project that still needs `harnest upgrade`.
			config := "spec:\n  learning:\n    skills: true\n"
			if tc.entrypoint != "" {
				config += "  entrypoint: " + tc.entrypoint + "\n"
			}
			writeTestFile(t, project, "config.yaml", config)
			for _, file := range tc.files {
				writeTestFile(t, project, file, "")
			}
			if got := projectLanguage(project); got != tc.want {
				t.Fatalf("got %s, want %s", got, tc.want)
			}
		})
	}
}

// TestAddDynamicCronInTypeScript covers the handler that only Python could scaffold before.
func TestAddDynamicCronInTypeScript(t *testing.T) {
	requireNodeToolchain(t)
	project := initProjectForTest(t, "agent", "--lang", "ts", "--minimal")
	runCLICommand(t, "add", "cron", "reminder", "--dynamic", "--agent-managed", "--project", project)
	t.Setenv("OPENAI_BASE_URL", "http://127.0.0.1:1")
	t.Setenv("OPENAI_MODEL", "test")
	doc, _ := compileMixedBundle(t, project)
	if cron := doc.Crons["reminder"]; !cron.Dynamic || !cron.AgentManaged || cron.Schedule != "" || cron.Runtime == nil {
		t.Fatalf("unexpected dynamic target: %+v", cron)
	}
}
