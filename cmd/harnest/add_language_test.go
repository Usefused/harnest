// Tests the tool, task and cron files that `harnest add` writes in Go, TypeScript and JavaScript projects.

package main

import (
	"os"
	"path/filepath"
	"strings"
	"testing"
)

func TestAddGoUnitsScaffoldsFilesAndModule(t *testing.T) {
	root := filepath.Join(t.TempDir(), "Billing Agent")
	if _, _, err := executeForTest(t, defaultSystem(), "init", root, "--minimal"); err != nil {
		t.Fatal(err)
	}
	commands := [][]string{
		{"add", "tool", "fetch-invoice", "--project", root},
		{"add", "task", "archive_invoice", "--project", root},
		{"add", "cron", "weekly-digest", "--schedule", "0 8 * * 1", "--project", root},
	}
	for _, args := range commands {
		if _, _, err := executeForTest(t, defaultSystem(), args...); err != nil {
			t.Fatalf("%v: %v", args, err)
		}
	}
	expectations := map[string]string{
		"tools/fetch_invoice.go":   "var FetchInvoice = harnest.NewTool(",
		"tasks/archive_invoice.go": "var ArchiveInvoice = harnest.NewTask(",
		"cron/weekly_digest.go":    `var WeeklyDigest = harnest.NewCron("0 8 * * 1",`,
		"go.mod":                   "module billing-agent",
	}
	for relative, want := range expectations {
		if source := string(mustReadTestFile(t, filepath.Join(root, relative))); !strings.Contains(source, want) {
			t.Errorf("%s lacks %q:\n%s", relative, want, source)
		}
	}
}

func TestAddGoUnitsRefuseConflictsAndKeepGoMod(t *testing.T) {
	root := filepath.Join(t.TempDir(), "agent")
	if _, _, err := executeForTest(t, defaultSystem(), "init", root, "--minimal"); err != nil {
		t.Fatal(err)
	}
	authored := "module example.com/mine\n\ngo 1.23\n"
	if err := os.WriteFile(filepath.Join(root, "go.mod"), []byte(authored), 0o644); err != nil {
		t.Fatal(err)
	}
	if _, _, err := executeForTest(t, defaultSystem(), "add", "tool", "lookup", "--project", root); err != nil {
		t.Fatal(err)
	}
	failures := map[string][]string{
		"already exists": {"add", "tool", "lookup", "--project", root},
		"--task TASK_ID": {"add", "cron", "later", "--dynamic", "--project", root},
	}
	for want, args := range failures {
		if _, _, err := executeForTest(t, defaultSystem(), args...); err == nil || !strings.Contains(err.Error(), want) {
			t.Errorf("%v: expected %q, got %v", args, want, err)
		}
	}
	if _, _, err := executeForTest(t, defaultSystem(), "add", "tool", "other", "--project", root); err != nil {
		t.Fatal(err)
	}
	if got := string(mustReadTestFile(t, filepath.Join(root, "go.mod"))); got != authored {
		t.Fatalf("authored go.mod was rewritten:\n%s", got)
	}
}

func TestAddTypeScriptUnitsScaffoldFilesAndPackage(t *testing.T) {
	root := filepath.Join(t.TempDir(), "Help Desk")
	if _, _, err := executeForTest(t, defaultSystem(), "init", root, "--lang", "ts", "--minimal"); err != nil {
		t.Fatal(err)
	}
	commands := [][]string{
		{"add", "tool", "issue-credit", "--project", root},
		{"add", "task", "notify_customer", "--project", root},
		{"add", "cron", "daily-digest", "--schedule", "0 8 * * 1-5", "--project", root},
	}
	for _, args := range commands {
		if _, _, err := executeForTest(t, defaultSystem(), args...); err != nil {
			t.Fatalf("%v: %v", args, err)
		}
	}
	expectations := map[string]string{
		"tools/issue_credit.ts":    "export default tool({",
		"tasks/notify_customer.ts": "export default task({",
		"cron/daily_digest.ts":     `schedule: "0 8 * * 1-5"`,
		"package.json":             `"name": "help-desk"`,
		"tsconfig.json":            `"moduleResolution": "Bundler"`,
	}
	for relative, want := range expectations {
		if source := string(mustReadTestFile(t, filepath.Join(root, relative))); !strings.Contains(source, want) {
			t.Errorf("%s lacks %q:\n%s", relative, want, source)
		}
	}
	writeTestFile(t, root, "tools/lookup.go", "package tools\n")
	if _, _, err := executeForTest(t, defaultSystem(), "add", "tool", "lookup", "--project", root); err == nil || !strings.Contains(err.Error(), "already exists") {
		t.Fatalf("a name taken in another language must be refused, got %v", err)
	}
}
