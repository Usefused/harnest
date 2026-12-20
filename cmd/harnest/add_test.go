package main

import (
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"testing"
)

// TestAddResourcesBuildsUpMinimalAgent exercises every incremental scaffold.
func TestAddResourcesBuildsUpMinimalAgent(t *testing.T) {
	root := filepath.Join(t.TempDir(), "incremental-agent")
	if _, _, err := executeForTest(t, defaultSystem(), "init", root, "--minimal"); err != nil {
		t.Fatal(err)
	}
	cases := []struct {
		kind     string
		name     string
		path     string
		expected string
		extra    []string
	}{
		{"tool", "customer-lookup", "tools/customer_lookup.py", "from unit import tool", []string{"--lang", "python"}},
		{"subagent", "researcher", "subagents/researcher/instructions.md", "researcher", nil},
		{"task", "prepare-report", "tasks/prepare_report.py", "from unit import task", []string{"--lang", "python"}},
		{"cron", "daily-report", "cron/daily_report.py", "from unit import cron", []string{"--lang", "python", "--schedule", "0 9 * * *"}},
		{"lifecycle", "audit", "lifecycle/audit.go", "package lifecycle", nil},
	}
	for _, item := range cases {
		t.Run(item.kind, func(t *testing.T) {
			args := append([]string{"add", item.kind, item.name, "--project", root}, item.extra...)
			stdout, _, err := executeForTest(t, defaultSystem(), args...)
			if err != nil {
				t.Fatal(err)
			}
			if !strings.Contains(stdout, "Added "+item.kind) {
				t.Fatalf("unexpected add output: %q", stdout)
			}
			source := string(mustReadTestFile(t, filepath.Join(root, item.path)))
			if !strings.Contains(source, item.expected) {
				t.Fatalf("generated %s is missing %q:\n%s", item.path, item.expected, source)
			}
		})
	}

	_, _, err := executeForTest(
		t, defaultSystem(), "add", "tool", "customer-lookup", "--project", root,
	)
	if err == nil || !strings.Contains(err.Error(), "already exists") {
		t.Fatalf("expected duplicate resource error, got %v", err)
	}
}

// TestAddMCPScaffoldsAuthChoices validates secure remote-client generation and flags.
func TestAddMCPScaffoldsAuthChoices(t *testing.T) {
	root := filepath.Join(t.TempDir(), "mcp-agent")
	if _, _, err := executeForTest(t, defaultSystem(), "init", root, "--minimal"); err != nil {
		t.Fatal(err)
	}
	stdout, _, err := executeForTest(
		t, defaultSystem(), "add", "mcp", "orders", "--project", root,
		"--url", "http://127.0.0.1:28081/mcp/orders",
		"--token-env", "ORDERS_MCP_TOKEN",
	)
	if err != nil {
		t.Fatal(err)
	}
	assertContainsAll(t, "default MCP output", stdout, []string{
		`Added mcp "orders"`, "export ORDERS_MCP_TOKEN", "harnest test .",
	})
	orders := string(mustReadTestFile(t, filepath.Join(root, "mcp", "orders.yaml")))
	assertContainsAll(t, "default MCP source", orders, []string{
		"transport: streamable_http",
		"http://127.0.0.1:28081/mcp/orders",
		"headersEnv:",
		`Authorization: "Bearer ${ORDERS_MCP_TOKEN}"`,
	})

	_, _, err = executeForTest(
		t, defaultSystem(), "add", "mcp", "internal", "--project", root,
		"--url", "https://mcp.example.com/events", "--transport", "sse",
		"--token-env", "INTERNAL_KEY", "--token-header", "X-API-Key",
		"--token-prefix=",
	)
	if err != nil {
		t.Fatal(err)
	}
	internal := string(mustReadTestFile(t, filepath.Join(root, "mcp", "internal.yaml")))
	assertContainsAll(t, "custom MCP source", internal, []string{
		"transport: sse", `X-API-Key: "${INTERNAL_KEY}"`,
	})

	_, _, err = executeForTest(
		t, defaultSystem(), "add", "mcp", "public", "--project", root,
		"--url", "https://mcp.example.com/public",
	)
	if err != nil {
		t.Fatal(err)
	}
	public := string(mustReadTestFile(t, filepath.Join(root, "mcp", "public.yaml")))
	if strings.Contains(public, "headers:") {
		t.Fatalf("unauthenticated MCP source unexpectedly contains headers:\n%s", public)
	}

	invalid := [][]string{
		{},
		{"--url", "ftp://mcp.example.com"},
		{"--url", "https://secret@mcp.example.com", "--token-env", "TOKEN"},
		{"--url", "https://mcp.example.com", "--transport", "websocket"},
		{"--url", "https://mcp.example.com", "--token-env", "actual-secret"},
		{"--url", "https://mcp.example.com", "--token-env", "TOKEN", "--token-header", "Bad Header"},
		{"--url", "https://mcp.example.com", "--token-header", "X-API-Key"},
	}
	for index, arguments := range invalid {
		command := []string{"add", "mcp", fmt.Sprintf("invalid-%d", index), "--project", root}
		command = append(command, arguments...)
		if _, _, err := executeForTest(t, defaultSystem(), command...); err == nil {
			t.Fatalf("invalid MCP arguments were accepted: %v", arguments)
		}
	}
}

// TestAddResourceDefaultsToCurrentAgent protects the documented agent-root workflow.
func TestAddResourceDefaultsToCurrentAgent(t *testing.T) {
	root := filepath.Join(t.TempDir(), "current-agent")
	if _, _, err := executeForTest(t, defaultSystem(), "init", root, "--minimal"); err != nil {
		t.Fatal(err)
	}
	t.Chdir(root)
	if _, _, err := executeForTest(t, defaultSystem(), "add", "tool", "lookup"); err != nil {
		t.Fatal(err)
	}
	source := string(mustReadTestFile(t, filepath.Join(root, "tools", "lookup.go")))
	if !strings.Contains(source, "harnest.NewTool(") {
		t.Fatalf("generated Go tool uses a stale API:\n%s", source)
	}
	if _, _, err := executeForTest(t, defaultSystem(), "add", "tool", "py_lookup", "--lang", "python"); err != nil {
		t.Fatal(err)
	}
	pySource := string(mustReadTestFile(t, filepath.Join(root, "tools", "py_lookup.py")))
	if !strings.Contains(pySource, "from unit import tool") {
		t.Fatalf("generated Python tool uses a stale public import:\n%s", pySource)
	}
}

// TestAddResourceRejectsUnsafeNamesAndLinkedDirectories protects project scope.
func TestAddResourceRejectsUnsafeNamesAndLinkedDirectories(t *testing.T) {
	root := filepath.Join(t.TempDir(), "safe-agent")
	if _, _, err := executeForTest(t, defaultSystem(), "init", root, "--minimal"); err != nil {
		t.Fatal(err)
	}
	for _, name := range []string{"../escape", "Class", "for"} {
		if _, _, err := executeForTest(
			t, defaultSystem(), "add", "tool", name, "--project", root,
		); err == nil {
			t.Fatalf("unsafe resource name %q was accepted", name)
		}
	}
	external := t.TempDir()
	if err := os.Symlink(external, filepath.Join(root, "tools")); err != nil {
		t.Fatal(err)
	}
	_, _, err := executeForTest(
		t, defaultSystem(), "add", "tool", "safe", "--project", root,
	)
	if err == nil || !strings.Contains(err.Error(), "symlink") {
		t.Fatalf("expected linked directory error, got %v", err)
	}
}

// TestAddResourceHonorsFrameworkOwnership rejects retired Python frameworks and modes.
func TestAddResourceHonorsFrameworkOwnership(t *testing.T) {
	advanced := filepath.Join(t.TempDir(), "advanced-agent")
	if _, _, err := executeForTest(
		t, defaultSystem(), "init", advanced, "--minimal", "--mode", "advanced",
	); err == nil {
		t.Fatal("expected --mode advanced to be rejected in pure-Go Harnest Loop")
	}

	langgraph := filepath.Join(t.TempDir(), "langgraph-agent")
	if _, _, err := executeForTest(
		t, defaultSystem(), "init", langgraph, "--minimal", "--framework", "langgraph",
	); err == nil {
		t.Fatal("expected --framework langgraph to be rejected in pure-Go Harnest Loop")
	}
}
