// Tests `harnest studio` arguments and the units it adds to real projects (other server tests run in internal/studio).
package main

import (
	"bytes"
	"encoding/json"
	"maps"
	"net/http"
	"net/http/httptest"
	"path/filepath"
	"slices"
	"strings"
	"testing"
	"time"

	"harnest.dev/harnest/internal/studio"
)

// TestStudioWorkspaceValidation rejects out-of-range ports and non-existent workspace directories.
func TestStudioWorkspaceValidation(t *testing.T) {
	if _, err := studioWorkspace(t.TempDir(), 80); err == nil || !strings.Contains(err.Error(), "1024") {
		t.Fatalf("expected port range error, got %v", err)
	}
	missing := filepath.Join(t.TempDir(), "does-not-exist")
	if _, err := studioWorkspace(missing, 1940); err == nil {
		t.Fatal("expected missing workspace error")
	}
}

// studioComponents holds one request for every kind that Studio adds with a command.
var studioComponents = []map[string]any{
	{"kind": "tool", "name": "find-order"},
	{"kind": "subagent", "name": "refunds"},
	{"kind": "mcp", "name": "crm", "url": "https://mcp.example/crm", "token_env": "CRM_TOKEN"},
	{"kind": "extension", "name": "notes"},
	{"kind": "task", "name": "report"},
	{"kind": "cron", "name": "daily", "schedule": "0 9 * * *"},
	{"kind": "cron", "name": "later", "target": "task", "task": "report", "agent_managed": true},
	{"kind": "cron", "name": "ask", "target": "prompt"},
	{"kind": "lifecycle", "name": "audit"},
	{"kind": "eval", "name": "basic", "metric": "response_match_score"},
}

// TestStudioAddsComponentsInTheProjectLanguage adds every kind over Studio's API and compiles the result.
func TestStudioAddsComponentsInTheProjectLanguage(t *testing.T) {
	binary := buildHarnestForE2E(t)
	for language, extension := range map[string]string{"go": ".go", "python": ".py", "ts": ".ts"} {
		t.Run(language, func(t *testing.T) {
			requireLifecycleToolchain(t, language)
			project := initProjectForTest(t, "shop", "--lang", language, "--minimal")
			srv, err := studio.New(studio.Config{Workspace: project, CLIBinary: binary, Samples: studioSamples})
			if err != nil {
				t.Fatal(err)
			}
			t.Cleanup(func() { _ = srv.Close() })
			for _, component := range studioComponents {
				addInStudio(t, srv, component)
			}
			for _, unit := range []string{"tools/find_order", "tasks/report", "cron/daily"} {
				if !fileExists(filepath.Join(project, unit+extension)) {
					t.Errorf("%s%s is missing", unit, extension)
				}
			}
			t.Setenv("OPENAI_BASE_URL", "http://127.0.0.1:1")
			t.Setenv("OPENAI_MODEL", "test")
			t.Setenv("CRM_TOKEN", "test")
			compileProjectForTest(t, project)
		})
	}
}

// addInStudio adds a component to the workspace's own project and waits until its command succeeds.
func addInStudio(t *testing.T, srv *studio.Server, component map[string]any) {
	t.Helper()
	request := maps.Clone(component)
	request["action"], request["project"] = "add", "."
	var job struct{ ID, Status, Output string }
	callStudio(t, srv, http.MethodPost, "/api/command", request, &job)
	for job.Status == "running" {
		time.Sleep(50 * time.Millisecond)
		var list struct {
			Jobs []struct{ ID, Status, Output string }
		}
		callStudio(t, srv, http.MethodGet, "/api/jobs", nil, &list)
		for _, current := range list.Jobs {
			if current.ID == job.ID {
				job = current
			}
		}
	}
	if job.Status != "succeeded" {
		t.Fatalf("add %v: %s\n%s", component, job.Status, job.Output)
	}
}

// callStudio sends an authenticated request and decodes its answer.
func callStudio(t *testing.T, srv *studio.Server, method, path string, body, result any) {
	t.Helper()
	raw, err := json.Marshal(body)
	if err != nil {
		t.Fatal(err)
	}
	request := httptest.NewRequest(method, "http://127.0.0.1:1940"+path, bytes.NewReader(raw))
	request.Header.Set("Authorization", "Bearer "+srv.Token())
	recorder := httptest.NewRecorder()
	srv.Handler().ServeHTTP(recorder, request)
	if recorder.Code != http.StatusOK || json.Unmarshal(recorder.Body.Bytes(), result) != nil {
		t.Fatalf("%s %s: %d %s", method, path, recorder.Code, recorder.Body.String())
	}
}

// TestStudioWorkflowKeepsTheAgent turns a project into a workflow over Studio's API. The first step must keep the
// instructions and tools of the project, in every language.
func TestStudioWorkflowKeepsTheAgent(t *testing.T) {
	for _, language := range []string{"go", "python", "ts"} {
		t.Run(language, func(t *testing.T) {
			requireLifecycleToolchain(t, language)
			project := initProjectForTest(t, "shop", "--lang", language, "--minimal")
			runCLICommand(t, "add", "tool", "look", "--project", project)
			runCLICommand(t, "add", "subagent", "refunds", "--project", project)
			srv, err := studio.New(studio.Config{Workspace: project})
			if err != nil {
				t.Fatal(err)
			}
			t.Cleanup(func() { _ = srv.Close() })
			for _, change := range []map[string]any{{"path": "convert"}, {"path": "steps", "kind": "agent", "name": "refunds", "after": "respond"}} {
				var view struct{ Graph struct{ Revision string } }
				callStudio(t, srv, http.MethodGet, "/api/project?project=.", nil, &view)
				change["project"], change["revision"] = ".", view.Graph.Revision
				callStudio(t, srv, http.MethodPost, "/api/graph/"+change["path"].(string), change, &map[string]any{})
			}
			t.Setenv("OPENAI_BASE_URL", "http://127.0.0.1:1")
			t.Setenv("OPENAI_MODEL", "test")
			doc := compileProjectForTest(t, project)
			first := doc.Agents[doc.Entrypoint.ID]
			if doc.Entrypoint.Kind != "graph" || first.Instruction == nil || !slices.Contains(first.Tools, "look") {
				t.Errorf("the first step lost a part of the agent: %+v %+v", doc.Entrypoint, first)
			}
			if steps := doc.Graphs[doc.Entrypoint.ID].Nodes; len(steps) != 2 || steps["refunds"].Kind != "agent" {
				t.Errorf("unexpected steps: %+v", steps)
			}
		})
	}
}
