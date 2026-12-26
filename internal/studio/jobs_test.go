// Tests the commands Studio builds and how it runs, limits and stops them.
package studio

import (
	"os"
	"path/filepath"
	"runtime"
	"slices"
	"strings"
	"testing"
	"time"
)

// fakeCLI writes a shell script that stands in for the Harnest binary.
func fakeCLI(t *testing.T, script string) string {
	t.Helper()
	if runtime.GOOS == "windows" {
		t.Skip("the fake command is a shell script")
	}
	path := filepath.Join(t.TempDir(), "harnest")
	if err := os.WriteFile(path, []byte("#!/bin/sh\n"+script), 0o755); err != nil {
		t.Fatal(err)
	}
	return path
}

// waitForJob returns a job once it has ended.
func waitForJob(t *testing.T, srv *Server, id string) jobRecord {
	t.Helper()
	for range 200 {
		if job, ok := srv.jobs.find(id); ok && job.ExitCode != nil {
			return job
		}
		time.Sleep(25 * time.Millisecond)
	}
	t.Fatal("the command did not end")
	return jobRecord{}
}

// TestSDKParityStudioInit ensures the command behind the Studio preview preserves every SDK.
func TestSDKParityStudioInit(t *testing.T) {
	srv, _ := newTestStudio(t)
	for _, language := range []string{"go", "python", "ts"} {
		args, project, _, err := srv.buildInitArgs(commandRequest{Name: "sample", Language: language, Profile: "minimal"})
		// Falling back to a declarative project loses the chosen SDK root.
		if err != nil || project != "sample" || !strings.HasSuffix(strings.Join(args, " "), " --lang "+language+" --minimal") {
			t.Fatalf("init %s: %v %v", language, args, err)
		}
	}
	for _, name := range []string{"", "../x", "Upper", "a/b"} {
		if _, _, _, err := srv.buildInitArgs(commandRequest{Name: name}); err == nil {
			t.Errorf("accepted the name %q", name)
		}
	}
	if _, _, _, err := srv.buildInitArgs(commandRequest{Name: "alpha"}); err == nil {
		t.Error("accepted the name of an existing agent")
	}
}

// TestAddUsesTheCommandLine maps the forms to `harnest add`, which knows the project's language.
func TestAddUsesTheCommandLine(t *testing.T) {
	dir := t.TempDir()
	for want, request := range map[string]commandRequest{
		"add tool find --project DIR":                                        {Kind: "tool", Name: "find"},
		"extensions init crm --project DIR":                                  {Kind: "extension", Name: "crm"},
		"add mcp crm --project DIR --url https://x --token-env T":            {Kind: "mcp", Name: "crm", URL: "https://x", TokenEnv: "T"},
		"add eval basic --project DIR --metric custom":                       {Kind: "eval", Name: "basic", Metric: "custom"},
		"add cron day --project DIR --schedule 0 9 * * *":                    {Kind: "cron", Name: "day", Schedule: "0 9 * * *"},
		"add cron day --project DIR --dynamic --task report --agent-managed": {Kind: "cron", Name: "day", Target: "task", Task: "report", AgentManaged: true},
		"add cron day --project DIR --dynamic --agent-turn":                  {Kind: "cron", Name: "day", Target: "prompt"},
		"add cron day --project DIR --dynamic":                               {Kind: "cron", Name: "day", Target: "function"},
	} {
		args, err := buildAddArgs(dir, request)
		if got := strings.ReplaceAll(strings.Join(args, " "), dir, "DIR"); err != nil || got != want {
			t.Errorf("got %q (%v), want %q", got, err, want)
		}
	}
	for _, request := range []commandRequest{{Kind: "skill", Name: "x"}, {Kind: "tool", Name: "--help"}, {Kind: "unknown", Name: "x"}} {
		if args, err := buildAddArgs(dir, request); err == nil {
			t.Errorf("accepted %v", args)
		}
	}
}

// TestJobsReportHowACommandEnded covers success, failure, one command at a time, and a stop that reaches children.
func TestJobsReportHowACommandEnded(t *testing.T) {
	marker := filepath.Join(t.TempDir(), "still-running")
	srv, _ := newConfiguredStudio(t, Config{CLIBinary: fakeCLI(t, `case "$1" in
  test) echo tested;;
  compile) echo broken >&2; exit 3;;
  units) (sleep 1; touch "`+marker+`") & wait;;
esac
`)})
	run := func(action string, status int) string {
		id, _ := call(t, srv, "POST", "/api/command", map[string]any{"project": "alpha", "action": action}, status)["id"].(string)
		return id
	}
	if job := waitForJob(t, srv, run("test", 200)); job.Status != "succeeded" || job.Output != "tested\n" {
		t.Fatalf("unexpected success: %+v", job)
	}
	if job := waitForJob(t, srv, run("compile", 200)); job.Status != "failed" || *job.ExitCode != 3 || job.Output != "broken\n" {
		t.Fatalf("unexpected failure: %+v", job)
	}
	id := run("sync", 200)
	run("test", 409)
	if stopped := call(t, srv, "POST", "/api/jobs/"+id+"/stop", nil, 200); stopped["status"] != "stopped" {
		t.Fatalf("unexpected stop: %v", stopped)
	}
	time.Sleep(1200 * time.Millisecond)
	if _, err := os.Stat(marker); err == nil {
		t.Fatal("a child process survived the stop")
	}
}

// TestJobsReceiveCredentialsWithoutShowingThem passes a saved token to the command and hides it in the output.
func TestJobsReceiveCredentialsWithoutShowingThem(t *testing.T) {
	srv, project := newConfiguredStudio(t, Config{CLIBinary: fakeCLI(t, `[ "$CRM_MCP_TOKEN" = "s3cret-value" ] && echo "token $CRM_MCP_TOKEN"`)})
	if err := saveBinding(project, "CRM_MCP_TOKEN", "s3cret-value"); err != nil {
		t.Fatal(err)
	}
	started := call(t, srv, "POST", "/api/command", map[string]any{"project": "alpha", "action": "test"}, 200)
	if job := waitForJob(t, srv, started["id"].(string)); job.Status != "succeeded" || job.Output != "token [redacted]\n" {
		t.Fatalf("unexpected output: %+v", job)
	}
}

// TestJobHistoryStaysBounded forgets old commands and keeps running ones.
func TestJobHistoryStaysBounded(t *testing.T) {
	manager := newJobManager(nil)
	for _, id := range strings.Fields("run a b c d e f g h i j k l m n o p q r s t u v w x y z") {
		status := "succeeded"
		if id == "run" {
			status = "running"
		}
		manager.order = append(manager.order, id)
		manager.jobs[id] = &job{record: jobRecord{ID: id, Status: status}}
	}
	manager.prune()
	if len(manager.jobs) != maxFinishedJobs || !slices.Contains(manager.order, "run") || slices.Contains(manager.order, "a") {
		t.Fatalf("unexpected history: %v", manager.order)
	}
	var output tailBuffer
	_, _ = output.Write([]byte(strings.Repeat("a", 3*maxJobOutputBytes) + "end"))
	if text := output.String(); len(text) != maxJobOutputBytes || !strings.HasSuffix(text, "end") {
		t.Fatalf("the output has %d bytes", len(text))
	}
}

// TestEvaluationMetricsComeFromTheCommandLine keeps the list equal to what `harnest add eval` accepts.
func TestEvaluationMetricsComeFromTheCommandLine(t *testing.T) {
	srv, _ := newConfiguredStudio(t, Config{CLIBinary: fakeCLI(t, `[ "$*" = "add eval --list-metrics" ] && echo '[{"id":"custom","label":"Custom","backend":"code"}]'`)})
	metrics := call(t, srv, "GET", "/api/evaluation-metrics", nil, 200)["metrics"].([]any)
	if len(metrics) != 1 || metrics[0].(map[string]any)["id"] != "custom" {
		t.Fatalf("unexpected metrics: %v", metrics)
	}
}

// TestStudioOfACompanyCLI leaves out what the original decides: the language, profile, instructions, hooks and extensions.
func TestStudioOfACompanyCLI(t *testing.T) {
	srv, _ := newConfiguredStudio(t, Config{AgentPack: true})
	args, _, _, err := srv.buildInitArgs(commandRequest{Name: "sales", Language: "python", Profile: "minimal"})
	if err != nil || len(args) != 2 || args[0] != "init" {
		t.Fatalf("args=%v err=%v", args, err)
	}
	workspace := call(t, srv, "GET", "/api/workspace", nil, 200)
	if workspace["cli"].(map[string]any)["agent_pack"] != true {
		t.Error("the form must not ask for a language")
	}
	for _, item := range workspace["catalog"].([]any) {
		if kind := item.(map[string]any)["kind"]; kind == "instructions" || kind == "lifecycle" || kind == "extension" {
			t.Errorf("a team cannot add a %v", kind)
		}
	}
}
