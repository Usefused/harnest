// Package main tests cron scaffolds for fixed schedules and opt-in dynamic targets.
package main

import (
	"os"
	"path/filepath"
	"strings"
	"testing"

	"harnest.dev/harnest/internal/agentir"
)

// TestAddCronRejectsInvalidSchedulesBeforeWriting preserves source on invalid input.
func TestAddCronRejectsInvalidSchedulesBeforeWriting(t *testing.T) {
	root := filepath.Join(t.TempDir(), "cron-agent")
	if _, _, err := executeForTest(t, defaultSystem(), "init", root, "--lang", "py", "--minimal"); err != nil {
		t.Fatal(err)
	}
	for _, flags := range [][]string{
		{"--agent-managed"}, {"--agent-turn"}, {"--task", "send"}, {"--dynamic", "--agent-turn", "--task", "send"},
		{"--schedule", "60 9 * * *"}, {"--schedule", "0 9 * *"},
		{"--schedule", "0 9 * * MON"}, {"--schedule", "0 9 * * *", "--dynamic"},
	} {
		args := append([]string{"add", "cron", "daily-report", "--project", root}, flags...)
		if _, _, err := executeForTest(t, defaultSystem(), args...); err == nil {
			t.Fatalf("accepted %v", flags)
		}
	}
	if _, err := os.Stat(filepath.Join(root, "cron")); !os.IsNotExist(err) {
		t.Fatalf("invalid input created cron directory: %v", err)
	}
	if _, _, err := executeForTest(t, defaultSystem(), "add", "cron", "daily-report", "--project", root, "--schedule", "0 9 * * *"); err != nil {
		t.Fatal(err)
	}
	path := filepath.Join(root, "cron", "daily_report.py")
	before := string(mustReadTestFile(t, path))
	if !strings.Contains(before, "from harnest.sdk import cron") {
		t.Fatalf("expected stdlib unit import in %s:\n%s", path, before)
	}
	if _, _, err := executeForTest(t, defaultSystem(), "add", "cron", "daily-report", "--project", root); err == nil || !strings.Contains(err.Error(), "already exists") {
		t.Fatalf("expected duplicate refusal, got %v", err)
	}
	if after := string(mustReadTestFile(t, path)); after != before {
		t.Fatal("duplicate overwrote authored source")
	}
	assertDynamicPythonCronScaffold(t)
}

// TestAddCronTargets declares task and agent-turn targets in each project language and compiles them into the IR.
func TestAddCronTargets(t *testing.T) {
	for _, tc := range []struct {
		lang, turnFile, taskFile string
		initArgs                 []string
	}{
		{"go", "cron/reminder.go", "cron/daily.go", []string{"--minimal"}},
		{"python", "lifecycle/reminder.py", "lifecycle/daily.py", []string{"--lang", "py", "--minimal"}},
		{"ts", "lifecycle/reminder.ts", "lifecycle/daily.ts", []string{"--lang", "ts", "--minimal"}},
	} {
		t.Run(tc.lang, func(t *testing.T) {
			requireLifecycleToolchain(t, tc.lang)
			// TypeScript targets are bundled with esbuild like every other TypeScript file.
			if tc.lang == "ts" {
				requireNodeToolchain(t)
			}
			project := initProjectForTest(t, "agent", tc.initArgs...)
			// A task target schedules an existing task, so the project needs one.
			runCLICommand(t, "add", "task", "send", "--project", project)
			runCLICommand(t, "add", "cron", "reminder", "--dynamic", "--agent-turn", "--agent-managed", "--project", project)
			runCLICommand(t, "add", "cron", "daily", "--dynamic", "--task", "send", "--project", project)
			assertFilesExist(t, project, []string{tc.turnFile, tc.taskFile})
			// No target may still be written as a YAML file.
			assertForbiddenFilesAbsent(t, project, []string{"cron/reminder.yaml", "cron/daily.yaml"})
			t.Setenv("OPENAI_BASE_URL", "http://127.0.0.1:1")
			t.Setenv("OPENAI_MODEL", "test")
			doc, _ := compileMixedBundle(t, project)
			assertCronTarget(t, doc.Crons["reminder"], true, "", true)
			assertCronTarget(t, doc.Crons["daily"], false, "send", false)
		})
	}
}

// assertCronTarget checks that a compiled target is dynamic, has no fixed schedule, and keeps only the opted-in capabilities.
func assertCronTarget(t *testing.T, cron agentir.CronSpec, agentTurn bool, task string, managed bool) {
	t.Helper()
	// A target runs only when a tool schedules it, so it must never carry a fixed expression.
	gotTask := ""
	// A missing task pointer means the target runs agent turns.
	if cron.Task != nil {
		gotTask = *cron.Task
	}
	if !cron.Dynamic || cron.Schedule != "" || cron.AgentTurn != agentTurn || gotTask != task || cron.AgentManaged != managed {
		t.Fatalf("unexpected cron target: %+v", cron)
	}
}

// assertDynamicPythonCronScaffold verifies --dynamic creates a schedule-less Python cron template.
func assertDynamicPythonCronScaffold(t *testing.T) {
	t.Helper()
	dynamicRoot := filepath.Join(t.TempDir(), "dynamic-cron-agent")
	if _, _, err := executeForTest(t, defaultSystem(), "init", dynamicRoot, "--lang", "py", "--minimal"); err != nil {
		t.Fatal(err)
	}
	if _, _, err := executeForTest(t, defaultSystem(), "add", "cron", "reminder", "--project", dynamicRoot, "--dynamic"); err != nil {
		t.Fatal(err)
	}
	dynSource := string(mustReadTestFile(t, filepath.Join(dynamicRoot, "cron", "reminder.py")))
	// Explicitly opt into runtime creation without enabling generic model access.
	if !strings.Contains(dynSource, "dynamic=True") || strings.Contains(dynSource, "agent_managed=True") || strings.Contains(dynSource, "schedule=") {
		t.Fatalf("unexpected dynamic cron template:\n%s", dynSource)
	}
}
