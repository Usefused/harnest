// Tests that repeated workflows become skills the same way whether lifecycle/ is written in Go, Python or TypeScript.
package main

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"reflect"
	"slices"
	"strings"
	"sync"
	"testing"
	"time"

	"harnest.dev/harnest/internal/agentir"
	"harnest.dev/harnest/internal/goruntime"
	"harnest.dev/harnest/internal/goruntime/contract"
	"harnest.dev/harnest/internal/goruntime/skills"
	"harnest.dev/harnest/internal/unitscaffold"
)

// improvementLanguages lists the language of every lifecycle file in a scenario.
var improvementLanguages = []string{"go", "python", "ts"}

// customImprovement replaces the last step and wraps the first, in each language.
var customImprovement = map[string]string{
	"go": `package lifecycle

import (
	"context"
	"encoding/json"
	"os"
	"strings"

	"github.com/usefused/harnest/sdk/go/harnest"
)

func init() {
	harnest.RegisterSkillsImprovement(harnest.SkillsImprovementConfig{
		Capture: func(ctx context.Context, run harnest.WorkflowRun) (*harnest.Workflow, error) {
			if strings.Contains(run.Request, "test order") {
				return nil, nil
			}
			return harnest.CaptureWorkflow(ctx, run)
		},
		Decide: harnest.SameToolSequence(2),
		OnProposal: func(_ context.Context, p harnest.SkillProposal) error {
			raw, _ := json.Marshal(p)
			return os.WriteFile(os.Getenv("PROPOSAL_FILE"), raw, 0o600)
		},
	})
}
`,
	"python": `import json
import os

from harnest import capture_workflow, register_skills_improvement, same_tool_sequence


async def capture(ctx, run):
    if "test order" in run["request"]:
        return None
    return await capture_workflow(ctx, run)


def save(ctx, proposal):
    with open(os.environ["PROPOSAL_FILE"], "w") as out:
        json.dump(proposal, out)


register_skills_improvement(capture=capture, decide=same_tool_sequence(2), on_proposal=save)
`,
	"ts": `import { writeFileSync } from "node:fs";
import { captureWorkflow, registerSkillsImprovement, sameToolSequence } from "@harnest/unit";

registerSkillsImprovement({
  capture: async (ctx, run) => (run.request.includes("test order") ? null : captureWorkflow(ctx, run)),
  decide: sameToolSequence(2),
  onProposal: (_ctx, proposal) => writeFileSync(process.env.PROPOSAL_FILE as string, JSON.stringify(proposal)),
});
`,
}

const improvementTools = `from unit import tool

@tool
def find_order(order_id: str) -> dict:
    """Find an order."""
    return {"order_id": order_id, "status": "delivered"}

@tool
def refund_order(order_id: str) -> dict:
    """Refund an order."""
    if order_id == "broken":
        raise ValueError("payment service is down")
    return {"refunded": order_id}
`

// improvementServer plays the agent's model and both background models, and records what each was sent.
type improvementServer struct {
	*httptest.Server
	mu       sync.Mutex
	requests map[string][]string
	keys     map[string]string
}

// startImprovementServer answers by model name, so a test sees exactly which model did which work.
func startImprovementServer(t *testing.T) *improvementServer {
	t.Helper()
	s := &improvementServer{requests: map[string][]string{}, keys: map[string]string{}}
	s.Server = httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		var body struct {
			Model    string           `json:"model"`
			Stream   bool             `json:"stream"`
			Messages []map[string]any `json:"messages"`
		}
		_ = json.NewDecoder(r.Body).Decode(&body)
		raw, _ := json.Marshal(body.Messages)
		s.mu.Lock()
		s.requests[body.Model] = append(s.requests[body.Model], string(raw))
		s.keys[body.Model] = r.Header.Get("Authorization")
		s.mu.Unlock()
		switch body.Model {
		case "decision-model":
			writeOpenAITextReply(w, decisionAnswer(body.Messages), body.Stream)
		case "small-model":
			writeOpenAITextReply(w, `{"name": "Refund An Order", "description": "Use when a customer wants their money back.", "instructions": "1. Call find_order.\n2. Call refund_order."}`, body.Stream)
		default:
			writeAgentReply(w, body.Messages, body.Stream)
		}
	}))
	t.Cleanup(s.Close)
	return s
}

// writeAgentReply makes the agent find an order, refund it, then answer. The request's last word is the order.
func writeAgentReply(w http.ResponseWriter, messages []map[string]any, stream bool) {
	results, order := 0, ""
	for _, msg := range messages {
		switch msg["role"] {
		case "user":
			words := strings.Fields(fmt.Sprint(msg["content"]))
			results, order = 0, words[len(words)-1]
		case "tool":
			results++
		}
	}
	args, _ := json.Marshal(map[string]string{"order_id": order})
	switch results {
	case 0:
		writeOpenAIToolCallReply(w, "find_order", string(args), stream)
	case 1:
		writeOpenAIToolCallReply(w, "refund_order", string(args), stream)
	default:
		writeOpenAITextReply(w, "Refunded.", stream)
	}
}

// sent returns every request a model received.
func (s *improvementServer) sent(model string) []string {
	s.mu.Lock()
	defer s.mu.Unlock()
	return append([]string(nil), s.requests[model]...)
}

// improvementProject is one agent with lifecycle files in one language.
type improvementProject struct {
	dir  string
	lang string
	log  *bytes.Buffer
}

// newImprovementProject writes the project that init generates for a language, plus two tools.
func newImprovementProject(t *testing.T, lang, baseURL string) improvementProject {
	t.Helper()
	// Tools are Python in every scenario, so only the lifecycle language changes.
	t.Setenv("HARNEST_PYTHON", findTestPython(t))
	t.Setenv("PYTHONDONTWRITEBYTECODE", "1")
	if lang == "ts" {
		requireNodeToolchain(t)
	}
	dir := t.TempDir()
	writePolyglotAgentCardAndConfig(t, dir, "refund-agent", baseURL, "  storage:\n    skills:\n      kind: sqlite\n")
	writeE2EFile(t, filepath.Join(dir, "instructions.md"), "Help with orders.", 0o644)
	writeE2EFile(t, filepath.Join(dir, "tools", "orders.py"), improvementTools, 0o644)
	project := improvementProject{dir: dir, lang: lang, log: &bytes.Buffer{}}
	for _, name := range []string{"models", agentir.FeatureSkillsImprovement} {
		writeE2EFile(t, project.lifecyclePath(name), renderLifecycleDefault(name, lang), 0o644)
	}
	// Go lifecycle files need a module.
	if lang == "go" {
		writeE2EFile(t, filepath.Join(dir, "go.mod"), unitscaffold.Render("add/go.mod.tmpl", map[string]any{"Module": "refund-agent"}), 0o644)
	}
	// The steps fail silently for the user, so a failed test needs what they logged.
	t.Cleanup(func() {
		if t.Failed() {
			t.Log(project.log.String())
		}
	})
	return project
}

// lifecyclePath returns a lifecycle file of the project's language.
func (p improvementProject) lifecyclePath(name string) string {
	return filepath.Join(p.dir, "lifecycle", name+lifecycleExtension(p.lang))
}

// setBackgroundModels switches both background models on, with keys of their own.
func setBackgroundModels(t *testing.T, baseURL string) {
	t.Helper()
	for prefix, model := range map[string]string{"SMALL_MODEL": "small-model", "DECISION_MODEL": "decision-model"} {
		t.Setenv(prefix, model)
		t.Setenv(prefix+"_BASE_URL", baseURL)
		t.Setenv(prefix+"_API_KEY", model+"-key")
	}
}

// start compiles the project and runs it with its own database and log.
func (p improvementProject) start(t *testing.T) (*agentir.Document, *goruntime.WiredRuntime) {
	t.Helper()
	return compileMixedBundleWith(t, p.dir, goruntime.BuildOptions{
		StateDir: p.dir,
		Logger:   slog.New(slog.NewTextHandler(p.log, nil)),
	})
}

// ask runs one turn in its own session and fails the test when the user does not get an answer.
func ask(t *testing.T, rt *goruntime.WiredRuntime, id, input string) {
	t.Helper()
	askAs(t, rt, "", id, input)
}

// askAs does the same for a user who signed in.
func askAs(t *testing.T, rt *goruntime.WiredRuntime, user, id, input string) {
	t.Helper()
	res, err := rt.Entrypoint.Run(context.Background(), contract.RunRequest{
		RunID: "run-" + id, SessionID: "session-" + id, Input: input, Principal: contract.Principal{UserID: user},
	}, nil)
	if err != nil || res.Status != contract.StatusDone {
		t.Fatalf("run %s: status=%s error=%s %v", id, res.Status, res.ErrorMessage, err)
	}
}

// waitFor polls because the steps run after the answer, in the background.
func waitFor(t *testing.T, what string, done func() bool) {
	t.Helper()
	for deadline := time.Now().Add(20 * time.Second); time.Now().Before(deadline); time.Sleep(20 * time.Millisecond) {
		if done() {
			return
		}
	}
	t.Fatalf("timed out waiting for %s", what)
}

// proposals returns the stored skills.
func proposals(t *testing.T, rt *goruntime.WiredRuntime) []skills.SkillCandidate {
	t.Helper()
	items, err := rt.SkillReview().List(context.Background())
	if err != nil {
		t.Fatal(err)
	}
	return items
}

// TestSkillsImprovementCompilesTheSame proves the language of lifecycle/ does not change the compiled feature.
func TestSkillsImprovementCompilesTheSame(t *testing.T) {
	var first *agentir.Document
	for _, lang := range improvementLanguages {
		t.Run(lang, func(t *testing.T) {
			doc, _ := newImprovementProject(t, lang, "http://127.0.0.1:1").start(t)
			if first == nil {
				first = doc
			}
			if len(doc.Runtime.Features[agentir.FeatureSkillsImprovement].Steps) != 4 {
				t.Fatalf("the feature is missing from the document: %+v", doc.Runtime.Features)
			}
			if !reflect.DeepEqual(first.Runtime.Features, doc.Runtime.Features) || !reflect.DeepEqual(first.Runtime.ModelRoles, doc.Runtime.ModelRoles) {
				t.Fatalf("documents differ:\n%+v %+v\n%+v %+v", first.Runtime.Features, first.Runtime.ModelRoles, doc.Runtime.Features, doc.Runtime.ModelRoles)
			}
			for _, id := range []string{"small", "decision"} {
				if doc.Models[id].Model != "" {
					t.Errorf("%s model must stay unset until its variable is: %+v", id, doc.Models[id])
				}
			}
		})
	}
}

// TestSkillScopeCompilesTheSame edits the generated scope in each language, and stops a scope that does not exist.
func TestSkillScopeCompilesTheSame(t *testing.T) {
	for _, lang := range improvementLanguages {
		t.Run(lang, func(t *testing.T) {
			project := newImprovementProject(t, lang, "http://127.0.0.1:1")
			path := project.lifecyclePath("skills_improvement")
			writeE2EFile(t, path, renderSkillsImprovement(lang, skillsImprovementOptions{Runs: 2, Scope: agentir.ScopeUser}), 0o644)
			doc, _ := project.start(t)
			if got := doc.Runtime.Features[agentir.FeatureSkillsImprovement].Settings; !reflect.DeepEqual(got, map[string]any{"scope": "user"}) {
				t.Errorf("settings: %v", got)
			}
			source := strings.NewReplacer("harnest.ScopeUser,", `"team",`, `"user",`, `"team",`).Replace(string(mustReadTestFile(t, path)))
			writeE2EFile(t, path, source, 0o644)
			if err := compileProjectForError(t, project.dir); err == nil || !strings.Contains(err.Error(), "scope: must be agent or user") {
				t.Errorf("expected the unknown scope to be named, got %v", err)
			}
		})
	}
}

// TestRepeatedWorkflowBecomesASkill follows the default steps from the first run to a skill the agent can load.
func TestRepeatedWorkflowBecomesASkill(t *testing.T) {
	for _, lang := range improvementLanguages {
		t.Run(lang, func(t *testing.T) {
			server := startImprovementServer(t)
			setBackgroundModels(t, server.URL)
			project := newImprovementProject(t, lang, server.URL)
			lowerRunsThreshold(t, project)
			_, rt := project.start(t)
			ask(t, rt, "1", "Please refund order A1")
			ask(t, rt, "2", "I want my money back for A2")
			waitFor(t, "a proposal", func() bool { return len(proposals(t, rt)) == 1 })
			assertRefundProposal(t, proposals(t, rt)[0])
			assertBackgroundRequests(t, server)
			// The group already has a proposal, so another run must not add a second one.
			ask(t, rt, "3", "Refund order A3")
			waitFor(t, "the third run", func() bool { return groupCount(t, rt) == 3 })
			assertApprovedSkillReachesAgent(t, server, project, rt)
		})
	}
}

// lowerRunsThreshold edits the generated file the way a user would.
func lowerRunsThreshold(t *testing.T, p improvementProject) {
	t.Helper()
	path := p.lifecyclePath("skills_improvement")
	raw, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	edited := strings.Replace(string(raw), "(5)", "(2)", 1)
	if edited == string(raw) {
		t.Fatal("the generated file no longer shows the number of runs")
	}
	writeE2EFile(t, path, edited, 0o644)
}

// groupCount returns how many runs the only group has.
func groupCount(t *testing.T, rt *goruntime.WiredRuntime) int {
	t.Helper()
	groups, err := rt.SkillReview().Groups(context.Background())
	if err != nil || len(groups) != 1 {
		t.Fatalf("expected one group, got %+v %v", groups, err)
	}
	return groups[0].Count
}

// assertRefundProposal checks the draft and the evidence stored with it.
func assertRefundProposal(t *testing.T, got skills.SkillCandidate) {
	t.Helper()
	// Background jobs may finish in any order.
	slices.Sort(got.Evidence)
	if got.Name != "refund-an-order" || got.Status != skills.CandidateDraft || !strings.Contains(got.Instructions, "find_order") {
		t.Errorf("unexpected proposal: %+v", got)
	}
	if !reflect.DeepEqual(got.Tools, []string{"find_order", "refund_order"}) || !reflect.DeepEqual(got.Evidence, []string{"run-1", "run-2"}) {
		t.Errorf("unexpected evidence: %+v", got)
	}
}

// assertBackgroundRequests checks each model got only its own work and key.
func assertBackgroundRequests(t *testing.T, server *improvementServer) {
	t.Helper()
	if len(server.sent("decision-model")) == 0 || len(server.sent("small-model")) != 1 {
		t.Fatalf("decision=%d small=%d", len(server.sent("decision-model")), len(server.sent("small-model")))
	}
	if draft := server.sent("small-model")[0]; !strings.Contains(draft, "money back for A2") || strings.Contains(draft, "session-2") {
		t.Errorf("the draft request should hold the runs' text and no session ids: %s", draft)
	}
	server.mu.Lock()
	defer server.mu.Unlock()
	if server.keys["small-model"] != "Bearer small-model-key" || server.keys["decision-model"] != "Bearer decision-model-key" {
		t.Errorf("background models must use their own keys: %v", server.keys)
	}
}

// assertApprovedSkillReachesAgent approves from the CLI, restarts, and checks the agent is offered the skill.
func assertApprovedSkillReachesAgent(t *testing.T, server *improvementServer, p improvementProject, rt *goruntime.WiredRuntime) {
	t.Helper()
	items := proposals(t, rt)
	if len(items) != 1 {
		t.Fatalf("expected one proposal, got %+v", items)
	}
	if _, _, err := executeForTest(t, defaultSystem(), "skills", "learning", "approve", items[0].Version, "--project", p.dir); err != nil {
		t.Fatalf("approve: %v", err)
	}
	_, restarted := p.start(t)
	ask(t, restarted, "4", "Refund order A4")
	assertOfferedSkill(t, server)
}

// releaseRules replace the generated last step with a rule of the project's own. The Go one is the example in the guide.
var releaseRules = map[string]*strings.Replacer{
	"go": strings.NewReplacer("OnProposal: harnest.SaveProposal,", guideExample("OnProposal: func(ctx context.Context, p harnest.SkillProposal)"),
		`import "github.com/usefused/harnest/sdk/go/harnest"`, "import (\n\t\"context\"\n\n\t\"github.com/usefused/harnest/sdk/go/harnest\"\n)"),
	"python": strings.NewReplacer("on_proposal=save_proposal,", "on_proposal=release,", "    save_proposal,\n)", `    decide,
    predicate,
    release_skill,
    save_proposal,
)

async def release(ctx, proposal):
    answers = await decide(ctx, proposal, predicate("read_only", "Does this skill only read?"))
    step = release_skill if answers["read_only"]["predicate"] else save_proposal
    await step(ctx, proposal)
`),
	"ts": strings.NewReplacer("onProposal: saveProposal,", `onProposal: async (ctx, proposal) => {
    const answers = await decide(ctx, proposal, predicate("read_only", "Does this skill only read?"));
    await (answers.read_only.predicate ? releaseSkill : saveProposal)(ctx, proposal);
  },`, "  saveProposal,\n}", "  decide,\n  predicate,\n  releaseSkill,\n  saveProposal,\n}"),
}

// factRules replace the generated Capture and Decide with a reason of the project's own. The Go one is the example in the guide.
var factRules = map[string]*strings.Replacer{
	"go": strings.NewReplacer("Capture: harnest.CaptureWorkflow,", guideExample("Capture: func(ctx context.Context, run harnest.WorkflowRun)"), "Decide: harnest.DecideSkill(5),", "",
		`import "github.com/usefused/harnest/sdk/go/harnest"`, `import (
	"context"
	"strings"

	"github.com/usefused/harnest/sdk/go/harnest"
)

func teamOf(user string) string { return strings.Split(user, "-")[0] }`),
	"python": strings.NewReplacer("capture=capture_workflow,", "capture=capture,", "decide=decide_skill(5),", "decide=decide,", "    save_proposal,\n)", `    save_proposal,
)

async def capture(ctx, run):
    flow = await capture_workflow(ctx, run)
    if flow:
        flow["facts"] = {"team": run["user_id"].split("-")[0]}
    return flow

async def decide(ctx, data):
    decision = await decide_skill(5)(ctx, data)
    runs = [run for group in data["groups"] if group["name"] == decision["group"] for run in group["runs"]]
    decision["create"] = len({run["facts"]["team"] for run in [*runs, data["workflow"]]}) >= 3
    return decision
`),
	"ts": strings.NewReplacer("capture: captureWorkflow,", `capture: async (ctx, run) => {
    const flow = await captureWorkflow(ctx, run);
    return flow && { ...flow, facts: { team: run.user_id.split("-")[0] } };
  },`, "decide: decideSkill(5),", `decide: async (ctx, input) => {
    const decision = await decideSkill(5)(ctx, input);
    const runs = input.groups.filter((group) => group.name === decision.group).flatMap((group) => group.runs);
    return { ...decision, create: new Set([...runs, input.workflow].map((run) => run.facts.team)).size >= 3 };
  },`),
}

// TestProjectsDecideWhatBecomesASkill lets each language wait for a third team. The number of runs does not matter.
func TestProjectsDecideWhatBecomesASkill(t *testing.T) {
	for _, lang := range improvementLanguages {
		t.Run(lang, func(t *testing.T) {
			server := startImprovementServer(t)
			setBackgroundModels(t, server.URL)
			project := newImprovementProject(t, lang, server.URL)
			path := project.lifecyclePath("skills_improvement")
			writeE2EFile(t, path, factRules[lang].Replace(string(mustReadTestFile(t, path))), 0o644)
			_, rt := project.start(t)
			for i, user := range []string{"north-1", "north-2", "north-1", "north-3", "north-1", "north-2", "south-1"} {
				askAs(t, rt, user, fmt.Sprint(i), fmt.Sprintf("Refund order A%d", i))
				waitFor(t, "the run to be counted", func() bool {
					groups, err := rt.SkillReview().Groups(context.Background())
					return err == nil && len(groups) == 1 && groups[0].Count == i+1
				})
			}
			if items := proposals(t, rt); len(items) != 0 {
				t.Fatalf("seven runs of two teams must not lead to a skill: %+v", items)
			}
			askAs(t, rt, "east-1", "last", "Refund order A8")
			waitFor(t, "a proposal", func() bool { return len(proposals(t, rt)) == 1 })
		})
	}
}

// guideExample returns the Go example in the lifecycle guide that starts with the given text.
func guideExample(start string) string {
	guide := nativeLifecycleFolderGuide()
	_, rest, _ := strings.Cut(guide, "\n"+start)
	body, _, _ := strings.Cut(rest, "\n```")
	return start + body
}

// TestSkillsReleasedByAProjectsRule lets each language ask the decision model and release the skill, without a person.
func TestSkillsReleasedByAProjectsRule(t *testing.T) {
	for _, lang := range improvementLanguages {
		t.Run(lang, func(t *testing.T) {
			server := startImprovementServer(t)
			setBackgroundModels(t, server.URL)
			project := newImprovementProject(t, lang, server.URL)
			lowerRunsThreshold(t, project)
			path := project.lifecyclePath("skills_improvement")
			writeE2EFile(t, path, releaseRules[lang].Replace(string(mustReadTestFile(t, path))), 0o644)
			_, rt := project.start(t)
			ask(t, rt, "1", "Please refund order A1")
			ask(t, rt, "2", "I want my money back for A2")
			waitFor(t, "a released skill", func() bool {
				items := proposals(t, rt)
				return len(items) == 1 && items[0].Status == skills.CandidateActive && !items[0].Withheld
			})
			asked := server.sent("decision-model")
			if last := asked[len(asked)-1]; !strings.Contains(last, "read_only") || !strings.Contains(last, "find_order") {
				t.Errorf("the rule did not send the draft to the decision model: %s", last)
			}
			ask(t, rt, "3", "Refund order A3")
			assertOfferedSkill(t, server)
		})
	}
}

// TestReleaseSkillCompilesTheSame chooses Harnest's release step by name in each language.
func TestReleaseSkillCompilesTheSame(t *testing.T) {
	for _, lang := range improvementLanguages {
		t.Run(lang, func(t *testing.T) {
			project := newImprovementProject(t, lang, "http://127.0.0.1:1")
			path := project.lifecyclePath("skills_improvement")
			source := strings.NewReplacer("harnest.SaveProposal", "harnest.ReleaseSkill", "save_proposal", "release_skill", "saveProposal", "releaseSkill").Replace(string(mustReadTestFile(t, path)))
			writeE2EFile(t, path, source, 0o644)
			doc, _ := project.start(t)
			want := agentir.StepSpec{Builtin: agentir.BuiltinReleaseSkill}
			if got := doc.Runtime.Features[agentir.FeatureSkillsImprovement].Steps["on_proposal"]; !reflect.DeepEqual(got, want) {
				t.Errorf("got %+v, want %+v", got, want)
			}
		})
	}
}

// assertOfferedSkill checks the agent's latest request.
func assertOfferedSkill(t *testing.T, server *improvementServer) {
	t.Helper()
	sent := server.sent("gpt-4o-mini")
	if last := sent[len(sent)-1]; !strings.Contains(last, "refund-an-order: Use when a customer wants their money back.") {
		t.Errorf("the skill was not offered to the agent: %s", last)
	}
}

// TestSkillsImprovementRunsUserSteps covers a wrapped capture and a replaced last step.
func TestSkillsImprovementRunsUserSteps(t *testing.T) {
	for _, lang := range improvementLanguages {
		t.Run(lang, func(t *testing.T) {
			server := startImprovementServer(t)
			setBackgroundModels(t, server.URL)
			target := filepath.Join(t.TempDir(), "proposal.json")
			t.Setenv("PROPOSAL_FILE", target)
			project := newImprovementProject(t, lang, server.URL)
			writeE2EFile(t, project.lifecyclePath("skills_improvement"), customImprovement[lang], 0o644)
			_, rt := project.start(t)
			ask(t, rt, "1", "Refund test order A1")
			ask(t, rt, "2", "Refund order A2")
			ask(t, rt, "3", "Refund order A3")
			var got struct {
				ID, Name, Group string
				Runs            []string
			}
			waitFor(t, "the user's last step", func() bool {
				raw, err := os.ReadFile(target)
				return err == nil && json.Unmarshal(raw, &got) == nil
			})
			// Background jobs may finish in any order.
			slices.Sort(got.Runs)
			// The first run was dropped by the user's own rule, the others by none of the built-in ones.
			if !reflect.DeepEqual(got.Runs, []string{"run-2", "run-3"}) || got.Name != "refund-an-order" || got.ID == "" {
				t.Errorf("unexpected proposal: %+v", got)
			}
			if items := proposals(t, rt); len(items) != 0 {
				t.Errorf("Harnest must not also save a proposal the user handled: %+v", items)
			}
			if n := len(server.sent("decision-model")); n != 0 {
				t.Errorf("SameToolSequence must not call the decision model, got %d calls", n)
			}
		})
	}
}

// TestSkillsImprovementOffAndIdle covers a deleted file and models that are not set.
func TestSkillsImprovementOffAndIdle(t *testing.T) {
	for _, lang := range improvementLanguages {
		t.Run(lang, func(t *testing.T) {
			server := startImprovementServer(t)
			project := newImprovementProject(t, lang, server.URL)
			_, idle := project.start(t)
			ask(t, idle, "1", "Refund order A1")
			_ = idle.Close()
			if status := idle.FeatureStatus(); len(status) != 1 || status[0] != "skills_improvement: idle (no decision model)" {
				t.Errorf("expected one line with the reason, got %q", status)
			}
			if err := os.Remove(project.lifecyclePath("skills_improvement")); err != nil {
				t.Fatal(err)
			}
			setBackgroundModels(t, server.URL)
			doc, off := project.start(t)
			ask(t, off, "2", "Refund order A2")
			_ = off.Close()
			if len(doc.Runtime.Features) != 0 || off.SkillReview() != nil {
				t.Errorf("deleting the file must turn the feature off: %+v", doc.Runtime.Features)
			}
			if len(server.sent("decision-model"))+len(server.sent("small-model")) != 0 {
				t.Error("no background model may be called while the feature is idle or off")
			}
		})
	}
}

// TestSkillsImprovementHasOneOwner stops a project where two languages register the feature.
func TestSkillsImprovementHasOneOwner(t *testing.T) {
	project := newImprovementProject(t, "go", "http://127.0.0.1:1")
	writeE2EFile(t, filepath.Join(project.dir, "lifecycle", "also_skills.py"), customImprovement["python"], 0o644)
	err := compileProjectForError(t, project.dir)
	if err == nil || !strings.Contains(err.Error(), "registered more than once") {
		t.Fatalf("expected the duplicate to be named, got %v", err)
	}
}

// captureRefunds is a hook in another file that wraps Harnest's capture step.
var captureRefunds = map[string]string{
	"capture_refunds.py": `from harnest import capture_workflow, hook

@hook
async def capture_refunds(ctx, run):
    flow = await capture_workflow(ctx, run)
    return flow if flow and "A2" in run["request"] else None
`,
	"capture_refunds.ts": `import { captureWorkflow, hook } from "@harnest/unit";

export default hook({
  name: "capture_refunds",
  description: "Learns only from one order.",
  run: async (ctx, run) => (run.request.includes("A2") ? captureWorkflow(ctx, run) : null),
});
`,
}

// TestStepInAnotherLanguage keeps the generated Go file and names a hook in another language for one step.
func TestStepInAnotherLanguage(t *testing.T) {
	for file, source := range captureRefunds {
		t.Run(file, func(t *testing.T) {
			requireNodeToolchain(t)
			server := startImprovementServer(t)
			setBackgroundModels(t, server.URL)
			project := newImprovementProject(t, "go", server.URL)
			generated := renderSkillsImprovement("go", skillsImprovementOptions{Runs: 1, SameTools: true})
			generated = strings.Replace(generated, "Capture: harnest.CaptureWorkflow", `Units: map[string]string{"capture": "capture_refunds"}`, 1)
			writeE2EFile(t, project.lifecyclePath("skills_improvement"), generated, 0o644)
			if err := compileProjectForError(t, project.dir); err == nil || !strings.Contains(err.Error(), `unknown hook unit "capture_refunds"`) {
				t.Fatalf("a missing hook must stop the compile, got %v", err)
			}
			writeE2EFile(t, filepath.Join(project.dir, "lifecycle", file), source, 0o644)
			_, rt := project.start(t)
			ask(t, rt, "1", "Refund order A1")
			ask(t, rt, "2", "Refund order A2")
			waitFor(t, "the proposal", func() bool { return len(proposals(t, rt)) == 1 })
			if got := proposals(t, rt)[0].Evidence; !reflect.DeepEqual(got, []string{"run-2"}) {
				t.Errorf("the hook did not choose the run: %v", got)
			}
		})
	}
}

// TestToolsSteerSkillsImprovement covers what a tool can say about its own run, and a tool that fails.
func TestToolsSteerSkillsImprovement(t *testing.T) {
	server := startImprovementServer(t)
	setBackgroundModels(t, server.URL)
	project := newImprovementProject(t, "go", server.URL)
	writeE2EFile(t, project.lifecyclePath("skills_improvement"), renderSkillsImprovement("go", skillsImprovementOptions{Runs: 2, SameTools: true}), 0o644)
	writeE2EFile(t, filepath.Join(project.dir, "tools", "orders.py"), `from unit import tool

@tool
async def find_order(ctx, order_id: str) -> dict:
    """Find an order."""
    if order_id == "wrong":
        await ctx.skills.record_outcome(False)
    if order_id == "ask":
        await ctx.skills.propose("refunds", "Customers ask for this every day")
    return {"order_id": order_id}

@tool
def refund_order(order_id: str) -> dict:
    """Refund an order."""
    if order_id == "broken":
        raise ValueError("payment service is down")
    return {"refunded": order_id}
`, 0o644)
	_, rt := project.start(t)
	for _, order := range []string{"wrong", "broken", "fine"} {
		ask(t, rt, order, "Refund order "+order)
	}
	ask(t, rt, "ask", "Refund order ask")
	waitFor(t, "the requested proposal", func() bool { return len(proposals(t, rt)) == 1 })
	got := proposals(t, rt)[0]
	if !got.Nominated || !reflect.DeepEqual(got.Evidence, []string{"run-ask"}) {
		t.Errorf("the tool's request must be drafted from its own run: %+v", got)
	}
	groups, err := rt.SkillReview().Groups(context.Background())
	if err != nil || len(groups) != 2 {
		t.Fatalf("expected the counted group and the requested one, got %+v %v", groups, err)
	}
	for _, group := range groups {
		if group.Count != 1 {
			t.Errorf("a run that failed or was marked unsuccessful was counted: %+v", group)
		}
	}
}
