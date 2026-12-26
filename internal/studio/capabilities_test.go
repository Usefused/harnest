// Tests changes to the parts of an agent: creating, moving, deleting, restoring and configuring them.
package studio

import (
	"os"
	"path/filepath"
	"strings"
	"testing"
)

// TestCreateComponentWritesAFileOnce covers the kinds that Studio writes itself.
func TestCreateComponentWritesAFileOnce(t *testing.T) {
	srv, project := newTestStudio(t)
	for kind, path := range map[string]string{
		"skill": "skills/order-help/SKILL.md", "plugin": "agent-plugins/order-help/plugin.json", "sandbox": "sandbox/order_help.yaml",
	} {
		body := map[string]any{"project": "alpha", "kind": kind, "name": "order-help"}
		if created := call(t, srv, "POST", "/api/component", body, 200); created["path"] != path || readTestFile(t, project, path) == "" {
			t.Errorf("%s: got %v, want %s", kind, created["path"], path)
		}
		call(t, srv, "POST", "/api/component", body, 409)
	}
	call(t, srv, "POST", "/api/component", map[string]any{"project": "alpha", "kind": "skill", "name": "../x"}, 422)
}

// TestDeleteAndRestoreAFolder removes a complete skill, survives a restart and puts everything back.
func TestDeleteAndRestoreAFolder(t *testing.T) {
	srv, project := newTestStudio(t)
	writeTestProjectFile(t, project, "skills/triage/SKILL.md", "---\nname: triage\n---\n")
	writeTestProjectFile(t, project, "skills/triage/data.bin", "\x00\x01")
	writeTestProjectFile(t, project, "agent.go", "package agent\n\nvar skill = \"triage\"\n")
	request := map[string]any{"project": "alpha", "path": "skills/triage/"}
	plan := call(t, srv, "POST", "/api/capabilities/delete-preview", request, 200)
	if len(plan["files"].([]any)) != 2 || plan["references"].([]any)[0] != "agent.go" {
		t.Fatalf("unexpected plan: %v", plan)
	}
	request["revision"] = "stale"
	call(t, srv, "POST", "/api/capabilities/delete", request, 409)
	request["revision"] = plan["revision"]
	call(t, srv, "POST", "/api/capabilities/delete", request, 200)
	if _, err := os.Stat(filepath.Join(project, "skills/triage")); !os.IsNotExist(err) {
		t.Fatal("the skill is still there")
	}
	restarted, err := New(Config{Workspace: filepath.Dir(project)})
	if err != nil {
		t.Fatal(err)
	}
	items := call(t, restarted, "GET", "/api/capabilities/deleted?project=alpha", nil, 200)["items"].([]any)
	restore := map[string]any{"project": "alpha", "identity": items[0].(map[string]any)["identity"]}
	writeTestProjectFile(t, project, "skills/triage/SKILL.md", "new\n")
	// Something new at the old place must not be overwritten.
	call(t, restarted, "POST", "/api/capabilities/restore", restore, 409)
	if err := os.RemoveAll(filepath.Join(project, "skills/triage")); err != nil {
		t.Fatal(err)
	}
	call(t, restarted, "POST", "/api/capabilities/restore", restore, 200)
	if readTestFile(t, project, "skills/triage/data.bin") != "\x00\x01" {
		t.Fatal("the restored folder is incomplete")
	}
}

// TestDeleteProtectsTheCore refuses the agent's own files and whole categories.
func TestDeleteProtectsTheCore(t *testing.T) {
	srv, project := newTestStudio(t)
	writeTestProjectFile(t, project, "tools/a.go", "package tools\n")
	for _, path := range []string{"agent.go", "config.yaml", "tools", "tools/", "tests/evals", "../alpha/tools/a.go", "lib/../agent.go"} {
		call(t, srv, "POST", "/api/capabilities/delete-preview", map[string]any{"project": "alpha", "path": path}, 422)
	}
}

// ownershipMove sends a move with the project's current revision.
func ownershipMove(t *testing.T, srv *Server, owner string, status int, resources ...string) map[string]any {
	t.Helper()
	owned := call(t, srv, "GET", "/api/project?project=alpha", nil, 200)["ownership"].(map[string]any)
	return call(t, srv, "PUT", "/api/ownership", map[string]any{
		"project": "alpha", "resources": resources, "owner": owner, "revision": owned["revision"],
	}, status)
}

// TestOwnershipMovesCapabilities moves tools, skills and subagents, also into nested agents.
func TestOwnershipMovesCapabilities(t *testing.T) {
	srv, project := newTestStudio(t)
	const billing, refunds = "subagents/billing/instructions.md", "subagents/refunds/instructions.md"
	for _, path := range []string{billing, refunds, "tools/lookup.go", "skills/triage/SKILL.md"} {
		writeTestProjectFile(t, project, path, "x\n")
	}
	ownershipMove(t, srv, billing, 200, "tools/lookup.go", "skills/triage", "subagents/refunds")
	for _, path := range []string{"tools/lookup.go", "skills/triage/SKILL.md", "subagents/refunds/instructions.md"} {
		if readTestFile(t, project, "subagents/billing/"+path) == "" || readTestFile(t, project, path) != "" {
			t.Errorf("%s did not move", path)
		}
	}
	// A subagent cannot take its own parent.
	ownershipMove(t, srv, "subagents/billing/"+refunds, 422, "subagents/billing")
	ownershipMove(t, srv, "agent.go", 200, "subagents/billing/"+strings.TrimSuffix(refunds, "/instructions.md"))
}

// TestOwnershipNeverOverwritesOrBreaksSource refuses occupied places, relative imports, stale views and fixed folders.
func TestOwnershipNeverOverwritesOrBreaksSource(t *testing.T) {
	srv, project := newTestStudio(t)
	const child = "subagents/billing/instructions.md"
	for path, text := range map[string]string{
		child: "x\n", "tools/a.go": "package tools\n", "subagents/billing/tools/a.go": "package tools // other\n",
		"tools/b.ts": "import {x} from './x';\n", "extensions/crm/extension.yaml": "x: 1\n",
	} {
		writeTestProjectFile(t, project, path, text)
	}
	ownershipMove(t, srv, child, 409, "tools/a.go")
	ownershipMove(t, srv, child, 422, "tools/b.ts")
	ownershipMove(t, srv, child, 422, "extensions/crm")
	ownershipMove(t, srv, "agent.go", 409, "tools/b.ts")
	ownershipMove(t, srv, "tools/a.go", 422, "tools/b.ts")
	stale := map[string]any{"project": "alpha", "resources": []string{"tools/a.go"}, "owner": child, "revision": "old"}
	call(t, srv, "POST", "/api/ownership/preview", stale, 409)
	if readTestFile(t, project, "subagents/billing/tools/a.go") != "package tools // other\n" {
		t.Fatal("a file was overwritten")
	}
}

// TestTransportChangeKeepsTheFile edits one value and leaves comments and layout alone.
func TestTransportChangeKeepsTheFile(t *testing.T) {
	for name, texts := range map[string][2]string{
		"missing section": {"a: 1 # keep\n", "a: 1 # keep\nserver:\n  agui: false\n"},
		"other setting":   {"server:\n    port: 1 # keep\n", "server:\n    agui: false\n    port: 1 # keep\n"},
		"existing value":  {"server:\n  agui: true # why\n  port: 1\n", "server:\n  agui: false # why\n  port: 1\n"},
		"environment":     {"server:\n  agui: \"${AGUI}\"\n", "server:\n  agui: false\n"},
		"inline section":  {"server: {agui: true, port: 1}\n", ""},
	} {
		updated, err := setTransport(texts[0], false)
		if updated != texts[1] || (err != nil) != (texts[1] == "") {
			t.Errorf("%s: got %q, %v", name, updated, err)
		}
	}
	if value, err := transportSetting("a: 1\n"); err != nil || value != true {
		t.Errorf("AG-UI is on by default, got %v %v", value, err)
	}
}

// TestExtensionsStayVisibleWhenBroken lists valid manifests with their details and marks invalid ones.
func TestExtensionsStayVisibleWhenBroken(t *testing.T) {
	srv, project := newTestStudio(t)
	writeTestProjectFile(t, project, "extensions/crm/extension.yaml", "metadata: {name: crm, version: 1.2.0}\ncapabilities: [tools.crm]\n")
	writeTestProjectFile(t, project, "extensions/crm/extension.go", "package crm\n")
	writeTestProjectFile(t, project, "extensions/bad/extension.yaml", "a: [\n")
	list := call(t, srv, "GET", "/api/extensions?project=alpha", nil, 200)["extensions"].([]any)
	bad, good := list[0].(map[string]any), list[1].(map[string]any)
	if bad["error"] == "" || good["version"] != "1.2.0" || len(good["files"].([]any)) != 2 || len(good["capabilities"].([]any)) != 1 {
		t.Fatalf("unexpected extensions: %v", list)
	}
}
