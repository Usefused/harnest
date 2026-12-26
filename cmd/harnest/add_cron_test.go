// Package main tests cron scaffolds for fixed schedules and opt-in dynamic targets.
package main

import (
	"os"
	"path/filepath"
	"strings"
	"testing"
)

// TestAddCronRejectsInvalidSchedulesBeforeWriting preserves source on invalid input.
func TestAddCronRejectsInvalidSchedulesBeforeWriting(t *testing.T) {
	root := filepath.Join(t.TempDir(), "cron-agent")
	if _, _, err := executeForTest(t, defaultSystem(), "init", root, "--minimal"); err != nil {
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
	if _, _, err := executeForTest(t, defaultSystem(), "add", "cron", "daily-report", "--project", root, "--lang", "python", "--schedule", "0 9 * * *"); err != nil {
		t.Fatal(err)
	}
	path := filepath.Join(root, "cron", "daily_report.py")
	before := string(mustReadTestFile(t, path))
	if !strings.Contains(before, "from unit import cron") {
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

// TestAddCronTargets scaffolds private handler aliases and opt-in agent turns without executable stubs.
func TestAddCronTargets(t *testing.T) {
	root := filepath.Join(t.TempDir(), "agent")
	// Create a real CLI project to verify the generated extension and access flags.
	if _, _, err := executeForTest(t, defaultSystem(), "init", root, "--minimal"); err != nil {
		t.Fatal(err)
	}
	for _, test := range []struct {
		name     string
		flags    []string
		expected string
	}{
		{"reminder", []string{"--agent-turn", "--agent-managed"}, "agentManaged: true\nagentTurn: true"},
		{"daily", []string{"--task", "send"}, "agentManaged: false\ntask: \"send\""},
	} {
		args := append([]string{"add", "cron", test.name, "--project", root, "--dynamic"}, test.flags...)
		// Test the public command, including resource naming and duplicate detection.
		if _, _, err := executeForTest(t, defaultSystem(), args...); err != nil {
			t.Fatal(err)
		}
		data := string(mustReadTestFile(t, filepath.Join(root, "cron", test.name+".yaml")))
		// A dynamic alias must contain no static expression.
		if !strings.Contains(data, "dynamic: true\n"+test.expected) || strings.Contains(data, "schedule:") {
			t.Fatalf("unexpected target: %s", data)
		}
	}
}

// assertDynamicPythonCronScaffold verifies --dynamic creates a schedule-less Python cron template.
func assertDynamicPythonCronScaffold(t *testing.T) {
	t.Helper()
	dynamicRoot := filepath.Join(t.TempDir(), "dynamic-cron-agent")
	if _, _, err := executeForTest(t, defaultSystem(), "init", dynamicRoot, "--minimal"); err != nil {
		t.Fatal(err)
	}
	if _, _, err := executeForTest(t, defaultSystem(), "add", "cron", "reminder", "--project", dynamicRoot, "--lang", "python", "--dynamic"); err != nil {
		t.Fatal(err)
	}
	dynSource := string(mustReadTestFile(t, filepath.Join(dynamicRoot, "cron", "reminder.py")))
	// Explicitly opt into runtime creation without enabling generic model access.
	if !strings.Contains(dynSource, "dynamic=True") || strings.Contains(dynSource, "agent_managed=True") || strings.Contains(dynSource, "schedule=") {
		t.Fatalf("unexpected dynamic cron template:\n%s", dynSource)
	}
}
