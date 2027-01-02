// Tests spec.rules in config.yaml: how it is read, checked and applied to a compiled agent.
package main

import (
	"os"
	"path/filepath"
	"strings"
	"testing"

	"harnest.dev/harnest/internal/agentir"
)

// writeAgentWithRules creates an agent whose config.yaml ends with the given rules.
func writeAgentWithRules(t *testing.T, rules string) string {
	t.Helper()
	dir := filepath.Join(t.TempDir(), "billing")
	if _, _, err := executeForTest(t, defaultSystem(), "init", dir, "--minimal"); err != nil {
		t.Fatal(err)
	}
	path := filepath.Join(dir, "config.yaml")
	config, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	overwriteFile(t, path, strings.TrimRight(string(config), "\n")+"\n  rules:\n"+rules)
	return dir
}

// TestRulesReachTheCompiledAgent checks both ways to write a tool rule.
func TestRulesReachTheCompiledAgent(t *testing.T) {
	dir := writeAgentWithRules(t, `    tools:
      deny:
        - wipe_*
        - tools: [close_company]
          message: Never
          onDeny: end_run
      requireApproval: [pay_invoice]
    models:
      allowedModels: ["*"]
      tokenBudget:
        maxTotalTokens: 1000
`)
	output := filepath.Join(t.TempDir(), "out")
	if _, _, err := executeForTest(t, defaultSystem(), "compile", dir, "--output", output, "--format", "directory"); err != nil {
		t.Fatal(err)
	}
	doc, err := agentir.LoadFile(filepath.Join(output, "agent-ir.json"))
	if err != nil {
		t.Fatal(err)
	}
	rules := doc.Runtime.Rules
	if rules == nil || len(rules.Tools.Deny) != 2 || rules.Tools.Deny[0].Tools[0] != "wipe_*" || rules.Tools.Deny[1].OnDeny != "end_run" ||
		rules.Tools.RequireApproval[0].Tools[0] != "pay_invoice" || *rules.Models.TokenBudget.MaxTotalTokens != 1000 {
		t.Fatalf("unexpected rules %+v", rules)
	}
}

// TestBrokenRulesAreReported checks that a mistake never becomes a rule that does nothing.
func TestBrokenRulesAreReported(t *testing.T) {
	for rules, want := range map[string]string{
		"    tools:\n      dney: [wipe_ledger]\n":                                 "dney",
		"    tools:\n      deny:\n        - tool: wipe_ledger\n":                  "field tool not found",
		"    tools:\n      deny:\n        - message: No\n":                        "needs at least one tool",
		"    tools:\n      deny:\n        - tools: [a]\n          onDeny: stop\n": "tell_model or end_run",
		"    tools:\n      allow: [\"[\"]\n":                                      "not a valid pattern",
		"    models:\n      tokenBudget:\n        maxTotalTokens: 0\n":            "more than 0",
		"    models:\n      allowedProviders: [company-*]\n":                      "not allowed by this agent's rules",
	} {
		expectFailure(t, defaultSystem(), []string{want}, "compile", writeAgentWithRules(t, rules), "--output", filepath.Join(t.TempDir(), "out"), "--format", "directory")
	}
}
