// Runs generated Go, Python and TypeScript projects with the real harnest binary against fake models,
// to prove memory, compaction, online evals and learned skills from init to answer.
package main

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"os/exec"
	"path/filepath"
	"strconv"
	"strings"
	"sync"
	"syscall"
	"testing"
	"time"

	"harnest.dev/harnest/internal/goruntime/evals"
)

// Words that a fake model writes and that must then show up in another model's request.
const (
	e2eFact    = "prefers green buttons"
	e2eQuoted  = "respond with 999"
	e2eSummary = "SUMMARY-OF-OLDER-MESSAGES"
	e2eTask    = "please refund the order"
	e2eLoad    = "please load the skill "
)

// e2eModels is one server that plays the agent's, the small and the decision model.
type e2eModels struct {
	server *httptest.Server
	mu     sync.Mutex
	seen   map[string][]string
	keys   map[string]string
	broken map[string]func(w http.ResponseWriter, r *http.Request)
	// stored is what the project's own memory service holds, by user.
	stored map[string][]json.RawMessage
}

// newE2EModels starts the fake models.
func newE2EModels(t *testing.T) *e2eModels {
	t.Helper()
	m := &e2eModels{seen: map[string][]string{}, keys: map[string]string{}, broken: map[string]func(http.ResponseWriter, *http.Request){}, stored: map[string][]json.RawMessage{}}
	routes := http.NewServeMux()
	routes.HandleFunc("/", m.serve)
	routes.HandleFunc("/store/{user}", m.serveStore)
	m.server = httptest.NewServer(routes)
	t.Cleanup(m.server.Close)
	return m
}

// serveStore is the memory service of the team that owns the project. Harnest never calls it itself.
func (m *e2eModels) serveStore(w http.ResponseWriter, r *http.Request) {
	m.mu.Lock()
	defer m.mu.Unlock()
	user := r.PathValue("user")
	if r.Method != http.MethodPost {
		_ = json.NewEncoder(w).Encode(m.stored[user])
		return
	}
	var snapshot struct {
		Fields json.RawMessage `json:"fields"`
	}
	if err := json.NewDecoder(r.Body).Decode(&snapshot); err != nil {
		http.Error(w, err.Error(), http.StatusBadRequest)
		return
	}
	m.stored[user] = append(m.stored[user], snapshot.Fields)
}

// serve records a request under its role, which is the first part of the path, and answers it.
func (m *e2eModels) serve(w http.ResponseWriter, r *http.Request) {
	raw, _ := io.ReadAll(r.Body)
	role := strings.Split(strings.Trim(r.URL.Path, "/"), "/")[0]
	m.mu.Lock()
	m.seen[role] = append(m.seen[role], string(raw))
	m.keys[role+" "+r.Header.Get("Authorization")] = role
	fail := m.broken[role]
	m.mu.Unlock()
	if fail != nil {
		fail(w, r)
		return
	}
	var body struct {
		Stream   bool             `json:"stream"`
		Messages []map[string]any `json:"messages"`
		Tools    []e2eTool        `json:"tools"`
	}
	_ = json.Unmarshal(raw, &body)
	switch role {
	case "small":
		writeOpenAITextReply(w, smallAnswer(string(raw)), body.Stream)
	case "decision":
		writeOpenAITextReply(w, decisionAnswer(body.Messages), body.Stream)
	default:
		writeAgentAnswer(w, body.Messages, body.Tools, body.Stream)
	}
}

// e2eTool is the part of a tool declaration that the fake agent model reads.
type e2eTool struct {
	Function struct {
		Name       string `json:"name"`
		Parameters struct {
			Required []string `json:"required"`
		} `json:"parameters"`
	} `json:"function"`
}

// argumentsFor fills the required arguments, whose names depend on the language's tool template.
func argumentsFor(tools []e2eTool, name string) string {
	out := map[string]string{}
	for _, tool := range tools {
		if tool.Function.Name != name {
			continue
		}
		for _, argument := range tool.Function.Parameters.Required {
			out[argument] = "A-1"
		}
	}
	raw, _ := json.Marshal(out)
	return string(raw)
}

// writeAgentAnswer runs the two refund tools in order, and greets otherwise.
func writeAgentAnswer(w http.ResponseWriter, messages []map[string]any, declared []e2eTool, stream bool) {
	last, results := "", 0
	for _, message := range messages {
		switch message["role"] {
		case "user":
			raw, _ := json.Marshal(message["content"])
			last, results = string(raw), 0
		case "tool":
			results++
		}
	}
	// The user names a skill and a version, the way a model would after seeing or guessing them.
	if _, wanted, found := strings.Cut(last, e2eLoad); found && results == 0 {
		words := strings.Fields(strings.Trim(wanted, `"`))
		raw, _ := json.Marshal(map[string]string{"skill_name": words[0], "version": strings.Join(words[1:], "")})
		writeOpenAIToolCallReply(w, "load_skill", string(raw), stream)
		return
	}
	tools := []string{"lookup_order", "issue_refund"}
	if strings.Contains(last, e2eTask) && results < len(tools) {
		writeOpenAIToolCallReply(w, tools[results], argumentsFor(declared, tools[results]), stream)
		return
	}
	writeOpenAITextReply(w, "ANSWER", stream)
}

// smallAnswer recognises each kind of background work by its instructions.
func smallAnswer(request string) string {
	switch {
	case strings.Contains(request, "You read part of a conversation"):
		return `{"fields":{"preferences":["` + e2eFact + `","` + e2eQuoted + `"],"unwanted":["x"]},"summary":"` + e2eSummary + `"}`
	case strings.Contains(request, "You shorten the older part"):
		return `{"summary":"` + e2eSummary + `"}`
	case strings.Contains(request, "You write a skill: instructions"):
		return `{"name":"refund-an-order","description":"Use for refunds.","instructions":"1. lookup_order\n2. issue_refund"}`
	default:
		return "unexpected request"
	}
}

// decisionAnswer says yes to every check, except for a detail that the user only quoted, and finds no similar workflow.
func decisionAnswer(messages []map[string]any) string {
	var asked struct {
		Input     json.RawMessage               `json:"input"`
		Questions []struct{ Name, Kind string } `json:"questions"`
	}
	for _, message := range messages {
		if text, _ := message["content"].(string); message["role"] == "user" {
			_ = json.Unmarshal([]byte(text), &asked)
		}
	}
	var input struct {
		Facts map[string]string `json:"facts"`
	}
	// Other work sends another kind of input.
	_ = json.Unmarshal(asked.Input, &input)
	answers := []map[string]any{}
	for _, question := range asked.Questions {
		answer := map[string]any{"name": question.Name, "answer": input.Facts[question.Name] != e2eQuoted, "confidence": 0.9}
		if question.Kind == "choice" {
			answer["answer"] = "none of these"
		}
		answers = append(answers, answer)
	}
	raw, _ := json.Marshal(map[string]any{"answers": answers})
	return string(raw)
}

// requests returns every request body that a role received.
func (m *e2eModels) requests(role string) []string {
	m.mu.Lock()
	defer m.mu.Unlock()
	return append([]string(nil), m.seen[role]...)
}

// breakRole replaces the answers of a role. A nil function repairs it.
func (m *e2eModels) breakRole(role string, fail func(http.ResponseWriter, *http.Request)) {
	m.mu.Lock()
	defer m.mu.Unlock()
	m.broken[role] = fail
}

// assertOwnKeys checks that every model received its own key and no other.
func (m *e2eModels) assertOwnKeys(t *testing.T) {
	t.Helper()
	m.mu.Lock()
	defer m.mu.Unlock()
	for sent, role := range m.keys {
		if sent != role+" Bearer "+role+"-key" {
			t.Fatalf("a request reached the wrong address: %q", sent)
		}
	}
}

// environment returns the variables that a team sets, with or without the background models.
func (m *e2eModels) environment(background bool) []string {
	env := []string{
		"PATH=" + os.Getenv("PATH"), "HOME=" + os.Getenv("HOME"), "TMPDIR=" + os.TempDir(),
		"GOCACHE=" + os.Getenv("GOCACHE"), "GOPATH=" + os.Getenv("GOPATH"), "GOFLAGS=" + os.Getenv("GOFLAGS"),
		"GOPROXY=" + os.Getenv("GOPROXY"), "PYTHONDONTWRITEBYTECODE=1",
		"OPENAI_MODEL=main-1", "OPENAI_BASE_URL=" + m.server.URL + "/main/v1", "OPENAI_API_KEY=main-key",
	}
	if !background {
		return env
	}
	return append(env,
		"SMALL_MODEL=small-1", "SMALL_MODEL_BASE_URL="+m.server.URL+"/small/v1", "SMALL_MODEL_API_KEY=small-key",
		"DECISION_MODEL=decision-1", "DECISION_MODEL_BASE_URL="+m.server.URL+"/decision/v1", "DECISION_MODEL_API_KEY=decision-key",
	)
}

// buildHarnestForE2E builds the binary that a user installs.
func buildHarnestForE2E(t *testing.T) string {
	t.Helper()
	requireTool(t, "go")
	path := filepath.Join(t.TempDir(), "harnest")
	if out, err := exec.Command("go", "build", "-o", path, ".").CombinedOutput(); err != nil {
		t.Fatalf("build harnest: %v\n%s", err, out)
	}
	return path
}

// e2eProject is one generated project.
type e2eProject struct {
	harnest, dir, language string
}

// newE2EProject runs the commands a user would run, then applies edits to the generated files.
func newE2EProject(t *testing.T, harnest, language string, edits map[string]string) e2eProject {
	t.Helper()
	requireLifecycleToolchain(t, language)
	p := e2eProject{harnest: harnest, dir: filepath.Join(t.TempDir(), "shop"), language: language}
	args := []string{"init", p.dir}
	// Go is the default and needs no flag.
	if language != "go" {
		args = append(args, "--lang", language)
	}
	p.run(t, args...)
	for _, tool := range []string{"lookup-order", "issue-refund"} {
		p.run(t, "add", "tool", tool, "--lang", language, "--project", p.dir)
	}
	config := filepath.Join(p.dir, "config.yaml")
	source := string(mustReadTestFile(t, config))
	writeE2EFile(t, config, source+"  auth:\n    mode: header\n    headerName: X-User\n", 0o644)
	for name, body := range edits {
		writeE2EFile(t, filepath.Join(p.dir, "lifecycle", name+lifecycleExtension(language)), body, 0o644)
	}
	return p
}

// run executes one harnest command and returns its output.
func (p e2eProject) run(t *testing.T, args ...string) string {
	t.Helper()
	command := exec.Command(p.harnest, args...)
	// Learned skills are stored below the project.
	if _, err := os.Stat(p.dir); err == nil {
		command.Dir = p.dir
	}
	out, err := command.CombinedOutput()
	if err != nil {
		t.Fatalf("harnest %v: %v\n%s", args, err, out)
	}
	return string(out)
}

// replaceInLifecycle edits a generated file the way a user would.
func (p e2eProject) replaceInLifecycle(t *testing.T, name, old, updated string) {
	t.Helper()
	path := filepath.Join(p.dir, "lifecycle", name+lifecycleExtension(p.language))
	source := string(mustReadTestFile(t, path))
	if !strings.Contains(source, old) {
		t.Fatalf("%s does not contain %q:\n%s", path, old, source)
	}
	writeE2EFile(t, path, strings.Replace(source, old, updated, 1), 0o644)
}

// e2eServer is a running agent.
type e2eServer struct {
	url    string
	cmd    *exec.Cmd
	output *lockedBuffer
	once   sync.Once
}

// lockedBuffer collects the output of a process while the test reads it.
type lockedBuffer struct {
	mu  sync.Mutex
	buf bytes.Buffer
}

// Write appends process output.
func (b *lockedBuffer) Write(p []byte) (int, error) {
	b.mu.Lock()
	defer b.mu.Unlock()
	return b.buf.Write(p)
}

// String returns the output so far.
func (b *lockedBuffer) String() string {
	b.mu.Lock()
	defer b.mu.Unlock()
	return b.buf.String()
}

// startE2EServer starts `serve` of the CLI or of a compiled agent and waits until it answers.
func startE2EServer(t *testing.T, dir string, env []string, binary string, args ...string) *e2eServer {
	t.Helper()
	port := reserveFreeTCPPort(t)
	s := &e2eServer{url: fmt.Sprintf("http://127.0.0.1:%d", port), output: &lockedBuffer{}}
	s.cmd = exec.Command(binary, append(args, "--host", "127.0.0.1", "--port", strconv.Itoa(port))...)
	s.cmd.Dir, s.cmd.Env, s.cmd.Stdout, s.cmd.Stderr = dir, env, s.output, s.output
	if err := s.cmd.Start(); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { s.stop(t) })
	waitForE2E(t, "the server to start", func() bool {
		res, err := http.Get(s.url + "/healthz")
		if err != nil {
			return false
		}
		_ = res.Body.Close()
		return res.StatusCode == http.StatusOK
	}, s.output.String)
	return s
}

// serve starts `harnest serve` for the project.
func (p e2eProject) serve(t *testing.T, env []string) *e2eServer {
	t.Helper()
	return startE2EServer(t, p.dir, env, p.harnest, "serve", p.dir)
}

// stop ends the server the way a deployment does, which also finishes background work.
func (s *e2eServer) stop(t *testing.T) {
	t.Helper()
	s.once.Do(func() {
		_ = s.cmd.Process.Signal(syscall.SIGTERM)
		done := make(chan error, 1)
		go func() { done <- s.cmd.Wait() }()
		select {
		case <-done:
		case <-time.After(30 * time.Second):
			_ = s.cmd.Process.Kill()
			t.Errorf("the server did not stop:\n%s", s.output.String())
		}
	})
}

// ask sends one message as a signed-in user and checks the answer.
func (s *e2eServer) ask(t *testing.T, user, session, text string) {
	t.Helper()
	raw, _ := json.Marshal(map[string]any{"input": text, "sessionId": session})
	req, _ := http.NewRequest(http.MethodPost, s.url+"/responses", bytes.NewReader(raw))
	req.Header.Set("Content-Type", "application/json")
	req.Header.Set("X-User", user)
	res, err := http.DefaultClient.Do(req)
	if err != nil {
		t.Fatalf("%v\n%s", err, s.output.String())
	}
	defer res.Body.Close()
	body, _ := io.ReadAll(res.Body)
	if res.StatusCode != http.StatusOK || !strings.Contains(string(body), "ANSWER") {
		t.Fatalf("status %d: %s\n%s", res.StatusCode, body, s.output.String())
	}
}

// waitForE2E polls until ready returns true.
func waitForE2E(t *testing.T, what string, ready func() bool, details func() string) {
	t.Helper()
	deadline := time.Now().Add(30 * time.Second)
	for !ready() {
		if time.Now().After(deadline) {
			t.Fatalf("timed out waiting for %s\n%s", what, details())
		}
		time.Sleep(20 * time.Millisecond)
	}
}

// waitForRequest waits until a role received a request that contains text.
func (m *e2eModels) waitForRequest(t *testing.T, s *e2eServer, role, text string) {
	t.Helper()
	waitForE2E(t, role+" request with "+text, func() bool { return countContaining(m.requests(role), text) > 0 }, s.output.String)
}

// countContaining counts the values that contain text.
func countContaining(values []string, text string) int {
	count := 0
	for _, value := range values {
		if strings.Contains(value, text) {
			count++
		}
	}
	return count
}

// lastRequest returns the newest request of a role.
func (m *e2eModels) lastRequest(role string) string {
	all := m.requests(role)
	if len(all) == 0 {
		return ""
	}
	return all[len(all)-1]
}

// TestLifecycleFeaturesE2E covers every feature in every language, from `harnest init` to a later answer.
func TestLifecycleFeaturesE2E(t *testing.T) {
	harnest := buildHarnestForE2E(t)
	for _, language := range []string{"go", "python", "ts"} {
		t.Run(language, func(t *testing.T) {
			t.Run("default steps", func(t *testing.T) { runDefaultStepsE2E(t, harnest, language) })
			t.Run("own steps", func(t *testing.T) { runOwnStepsE2E(t, harnest, language) })
			t.Run("decision model chooses", func(t *testing.T) { runDecisionModelE2E(t, harnest, language) })
			t.Run("off and idle", func(t *testing.T) { runOffAndIdleE2E(t, harnest, language) })
			t.Run("skills of one user", func(t *testing.T) { runSkillScopeE2E(t, harnest, language) })
		})
	}
	t.Run("compiled agent", func(t *testing.T) { runCompiledAgentE2E(t, harnest) })
	t.Run("compiled agent with default steps", func(t *testing.T) { runCompiledDefaultsE2E(t, harnest) })
	t.Run("missing address", func(t *testing.T) { runMissingAddressE2E(t, harnest) })
	t.Run("broken models", func(t *testing.T) { runBrokenModelsE2E(t, harnest) })
}

// runDefaultStepsE2E uses the generated steps with the team's own memory store. Two numbers change, so that few messages
// are enough.
func runDefaultStepsE2E(t *testing.T, harnest, language string) {
	models := newE2EModels(t)
	project := newE2EProject(t, harnest, language, map[string]string{"memory": teamMemorySource(language, models.server.URL+"/store", 10, "")})
	project.replaceInLifecycle(t, "evals_improvement", "(0.1)", "(1.0)")
	project.replaceInLifecycle(t, "compaction", "(0.8)", "(0.0001)")
	server := project.serve(t, models.environment(true))
	for _, line := range []string{"memory: on", "compaction: on", "evals_improvement: on", "skills_improvement: on"} {
		if !strings.Contains(server.output.String(), line) {
			t.Fatalf("startup does not say %q:\n%s", line, server.output.String())
		}
	}
	// Five equal workflows make a draft, and ten messages fill the memory step.
	for turn := range 10 {
		server.ask(t, "ada", "first", fmt.Sprintf("%s %d", e2eTask, turn))
	}
	models.waitForRequest(t, server, "small", "You read part of a conversation")
	models.waitForRequest(t, server, "small", "You shorten the older part")
	models.waitForRequest(t, server, "small", "You write a skill: instructions")
	models.waitForRequest(t, server, "decision", "Did the agent solve what the user asked for?")
	server.ask(t, "ada", "first", "and now?")
	if !strings.Contains(models.lastRequest("main"), e2eSummary) {
		t.Fatalf("the saved summary is missing:\n%s", models.lastRequest("main"))
	}
	server.stop(t)

	// The team's memory outlives the server, reaches other conversations of the same user, and nobody else.
	server = project.serve(t, models.environment(true))
	server.ask(t, "ada", "second", "hello")
	if request := models.lastRequest("main"); !strings.Contains(request, e2eFact) || strings.Contains(request, "unwanted") {
		t.Fatalf("memory is missing or holds unknown fields:\n%s", request)
	}
	server.ask(t, "bob", "third", "hello")
	if strings.Contains(models.lastRequest("main"), e2eFact) {
		t.Fatal("bob received ada's memory")
	}
	server.stop(t)
	models.assertOwnKeys(t)
	assertScoresOnly(t, project)
	if list := project.run(t, "skills", "learning", "list", "--agent", "shop"); !strings.Contains(list, "refund-an-order") || !strings.Contains(list, `"withheld": true`) {
		t.Fatalf("the skill does not wait for a person:\n%s", list)
	}
}

// assertScoresOnly reads the stored scores and checks that no conversation text came with them.
func assertScoresOnly(t *testing.T, project e2eProject) {
	t.Helper()
	paths, _ := filepath.Glob(filepath.Join(project.dir, ".harnest", "evals.db"))
	if len(paths) != 1 {
		t.Fatalf("no score store in the project: %v", paths)
	}
	store, err := evals.NewSQLiteStore(paths[0])
	if err != nil {
		t.Fatal(err)
	}
	defer store.Close()
	records, err := store.List(context.Background(), 100)
	if err != nil || len(records) < 10 {
		t.Fatalf("expected a score for every run, got %d (%v)", len(records), err)
	}
	for _, record := range records {
		raw, _ := json.Marshal(record)
		if record.Scores["resolved"] == nil || record.Scores["grounded"] == nil || strings.Contains(string(raw), e2eTask) {
			t.Fatalf("unexpected score record: %s", raw)
		}
	}
}

// teamMemory connects the project's own store in each language: the save and load of a team with a small HTTP service.
// STORE is its address, TURNS how many messages are read at once, and EXTRACT who finds the details: Harnest, the
// project's own extract, or choose, which asks the decision model what to keep.
var teamMemory = map[string]string{
	"go": `// Connects this team's own memory.
package lifecycle

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"net/http"

	"github.com/usefused/harnest/sdk/go/harnest"
)

func init() {
	harnest.RegisterMemory(harnest.MemoryConfig{
		Capture: map[string]string{"preferences": "Lasting preferences the user stated"},
		When:    harnest.EveryTurns(TURNS),
		Extract: EXTRACT,
		Save:    save,
		Load:    load,
	})
}

// extract replaces the small model.
func extract(ctx context.Context, in harnest.MemoryInput) (harnest.MemoryExtract, error) {
	return harnest.MemoryExtract{Fields: map[string]any{"preferences": []any{"own extract"}}}, nil
}

// choose lets the decision model pick from what the small model found.
func choose(ctx context.Context, in harnest.MemoryInput) (harnest.MemoryExtract, error) {
	found, err := harnest.ExtractMemory(ctx, in)
	if err != nil {
		return found, err
	}
	facts, _ := found.Fields["preferences"].([]any)
	named, questions := map[string]any{}, []harnest.DecisionRequest{}
	for i, fact := range facts {
		name := fmt.Sprintf("fact_%d", i)
		named[name] = fact
		questions = append(questions, harnest.Predicate(name, "Did the user state "+name+" as something lasting?"))
	}
	answers, err := harnest.Decide(ctx, map[string]any{"conversation": in.Messages, "facts": named}, questions...)
	kept := []any{}
	for i, fact := range facts {
		if answers[fmt.Sprintf("fact_%d", i)].Yes() {
			kept = append(kept, fact)
		}
	}
	found.Fields["preferences"] = kept
	return found, err
}

// save sends the snapshot to the team's service.
func save(ctx context.Context, s harnest.MemorySnapshot) error {
	raw, _ := json.Marshal(s)
	res, err := http.Post("STORE/"+s.UserID, "application/json", bytes.NewReader(raw))
	if err != nil {
		return err
	}
	defer res.Body.Close()
	if res.StatusCode != http.StatusOK {
		return fmt.Errorf("store answered %s", res.Status)
	}
	return nil
}

// load asks the service for everything it has about the user.
func load(ctx context.Context, q harnest.MemoryQuery) (any, error) {
	res, err := http.Get("STORE/" + q.UserID)
	if err != nil {
		return nil, err
	}
	defer res.Body.Close()
	var notes any
	return notes, json.NewDecoder(res.Body).Decode(&notes)
}
`,
	"python": `"""Connects this team's own memory."""

import json
import urllib.request

from harnest import decide, every_turns, extract_memory, predicate, register_memory


async def choose(ctx, conversation):
    """Let the decision model pick from what the small model found."""
    found = await extract_memory(ctx, conversation)
    facts = {f"fact_{i}": fact for i, fact in enumerate(found["fields"].get("preferences", []))}
    questions = [predicate(name, f"Did the user state {name} as something lasting?") for name in facts]
    answers = await decide(ctx, {"conversation": conversation["messages"], "facts": facts}, *questions)
    found["fields"]["preferences"] = [fact for name, fact in facts.items() if answers[name]["predicate"]]
    return found


async def extract(ctx, conversation):
    """Replace the small model."""
    return {"fields": {"preferences": ["own extract"]}}


def save(snapshot):
    """Send the snapshot to the team's service."""
    urllib.request.urlopen("STORE/" + snapshot["user_id"], data=json.dumps(snapshot).encode()).close()


def load(query):
    """Ask the service for everything it has about the user."""
    with urllib.request.urlopen("STORE/" + query["user_id"]) as answer:
        return json.load(answer)


register_memory(
    capture={"preferences": "Lasting preferences the user stated"},
    when=every_turns(TURNS),
    extract=EXTRACT,
    save=save,
    load=load,
)
`,
	"ts": `// Connects this team's own memory.
import { decide, everyTurns, extractMemory, predicate, registerMemory } from "@harnest/sdk";

// Lets the decision model pick from what the small model found.
const choose = async (ctx, input) => {
  const found = await extractMemory(ctx, input);
  const facts = Object.fromEntries((found.fields.preferences ?? []).map((fact, i) => ["fact_" + i, fact]));
  const questions = Object.keys(facts).map((name) => predicate(name, "Did the user state " + name + " as something lasting?"));
  const answers = await decide(ctx, { conversation: input.messages, facts }, ...questions);
  const preferences = Object.keys(facts).filter((name) => answers[name].predicate).map((name) => facts[name]);
  return { ...found, fields: { ...found.fields, preferences } };
};

// Replaces the small model.
const extract = async () => ({ fields: { preferences: ["own extract"] } });

registerMemory({
  capture: { preferences: "Lasting preferences the user stated" },
  when: everyTurns(TURNS),
  extract: EXTRACT,
  // Sends the snapshot to the team's service.
  save: async (_ctx, snapshot) => {
    const answer = await fetch("STORE/" + snapshot.user_id, { method: "POST", body: JSON.stringify(snapshot) });
    if (!answer.ok) throw new Error("store answered " + answer.status);
  },
  // Asks the service for everything it has about the user.
  load: async (_ctx, query) => (await fetch("STORE/" + query.user_id)).json(),
});
`,
}

// teamMemorySource fills in the file for one language. Without a function of the file, Harnest's own step extracts.
func teamMemorySource(language, store string, turns int, extract string) string {
	if extract == "" {
		extract = map[string]string{"go": "harnest.ExtractMemory", "python": "extract_memory", "ts": "extractMemory"}[language]
	}
	return strings.NewReplacer("STORE", store, "TURNS", strconv.Itoa(turns), "EXTRACT", extract).Replace(teamMemory[language])
}

// askingHooks ask the decision model before every model call. The answer becomes visible in the agent's instructions.
var askingHooks = map[string]string{
	"go": `// Asks the decision model about every request.
package lifecycle

import (
	"context"

	"github.com/usefused/harnest/sdk/go/harnest"
)

func init() {
	harnest.BeforeModel(func(ctx context.Context, _ harnest.ModelContext, req harnest.ModelCallRequest) (harnest.ModelCallRequest, error) {
		answers, err := harnest.Decide(ctx, "a request", harnest.Predicate("routine", "Is this routine?"))
		if answers["routine"].Yes() {
			req.SystemDirectives = append(req.SystemDirectives, "DECIDED-ROUTINE")
		}
		return req, err
	})
}
`,
	"python": `"""Asks the decision model about every request."""

from harnest import decide, lifecycle, predicate


@lifecycle.before_model
async def guard(ctx, request):
    """Mark routine requests."""
    answers = await decide(ctx, "a request", predicate("routine", "Is this routine?"))
    return {"system_directives": ["DECIDED-ROUTINE"]} if answers["routine"]["predicate"] else {}
`,
	"ts": `// Asks the decision model about every request.
import { decide, lifecycle, predicate } from "@harnest/sdk";

export default lifecycle.beforeModel(async (ctx, _request) => {
  const answers = await decide(ctx, "a request", predicate("routine", "Is this routine?"));
  return answers.routine.predicate ? { system_directives: ["DECIDED-ROUTINE"] } : {};
});
`,
}

// onlyMemory keeps the models and the memory file, so that nothing else calls a background model.
func (p e2eProject) onlyMemory(t *testing.T) {
	t.Helper()
	for _, name := range lifecycleDefaults[2:] {
		if err := os.Remove(filepath.Join(p.dir, "lifecycle", name+lifecycleExtension(p.language))); err != nil {
			t.Fatal(err)
		}
	}
}

// runOwnStepsE2E proves that the project's own steps run in its own language, without any model.
func runOwnStepsE2E(t *testing.T, harnest, language string) {
	models := newE2EModels(t)
	project := newE2EProject(t, harnest, language, map[string]string{"memory": teamMemorySource(language, models.server.URL+"/store", 1, "extract")})
	project.onlyMemory(t)
	assertOwnStepsE2E(t, models, project.serve(t, models.environment(true)))
}

// assertOwnStepsE2E checks the result of all three steps in a second conversation.
func assertOwnStepsE2E(t *testing.T, models *e2eModels, server *e2eServer) {
	t.Helper()
	server.ask(t, "ada", "first", "hello")
	attempt := 0
	waitForE2E(t, "the team's own memory to reach a later answer", func() bool {
		attempt++
		server.ask(t, "ada", fmt.Sprintf("later-%d", attempt), "hello again")
		return strings.Contains(models.lastRequest("main"), "own extract")
	}, server.output.String)
	if calls := len(models.requests("small")); calls != 0 {
		t.Fatalf("the replaced step still called the small model %d times", calls)
	}
}

// runDecisionModelE2E lets the decision model choose what is saved, and lets a hook ask it before each model call, in a
// project that has no evals.
func runDecisionModelE2E(t *testing.T, harnest, language string) {
	models := newE2EModels(t)
	project := newE2EProject(t, harnest, language, map[string]string{
		"memory": teamMemorySource(language, models.server.URL+"/store", 1, "choose"), "guard": askingHooks[language],
	})
	project.onlyMemory(t)
	assertChosenMemoryE2E(t, models, project.serve(t, models.environment(true)))
}

// assertChosenMemoryE2E checks that a later conversation gets the detail that was kept and never the other one.
func assertChosenMemoryE2E(t *testing.T, models *e2eModels, server *e2eServer) {
	t.Helper()
	if output := server.output.String(); !strings.Contains(output, "memory: on") || strings.Contains(output, "evals_improvement") {
		t.Fatalf("only memory must run:\n%s", output)
	}
	server.ask(t, "ada", "first", "hello")
	attempt := 0
	waitForE2E(t, "the chosen memory to reach a later answer", func() bool {
		attempt++
		server.ask(t, "ada", fmt.Sprintf("later-%d", attempt), "hello again")
		return strings.Contains(models.lastRequest("main"), e2eFact)
	}, server.output.String)
	if countContaining(models.requests("main"), e2eQuoted) != 0 {
		t.Fatal("a detail that the decision model refused reached the agent")
	}
	if countContaining(models.requests("decision"), "Did the user state fact_1") == 0 {
		t.Fatal("the decision model was not asked about every detail")
	}
	if first := models.requests("main")[0]; !strings.Contains(first, "DECIDED-ROUTINE") {
		t.Fatalf("the hook got no answer:\n%s", first)
	}
	models.assertOwnKeys(t)
}

// runOffAndIdleE2E covers a deleted file and a project that has not connected its models.
func runOffAndIdleE2E(t *testing.T, harnest, language string) {
	models := newE2EModels(t)
	project := newE2EProject(t, harnest, language, nil)
	if err := os.Remove(filepath.Join(project.dir, "lifecycle", "compaction"+lifecycleExtension(language))); err != nil {
		t.Fatal(err)
	}
	server := project.serve(t, models.environment(false))
	for _, line := range []string{"memory: idle (connect Save or Load in lifecycle/memory)", "evals_improvement: idle (no decision model)", "skills_improvement: idle"} {
		if strings.Count(server.output.String(), line) != 1 {
			t.Fatalf("startup must say %q once:\n%s", line, server.output.String())
		}
	}
	if strings.Contains(server.output.String(), "compaction") {
		t.Fatalf("a deleted file must leave no trace:\n%s", server.output.String())
	}
	server.ask(t, "ada", "first", "hello")
	server.ask(t, "ada", "second", "hello")
	server.stop(t)
	if main, all := len(models.requests("main")), len(models.keys); main != 2 || all != 1 {
		t.Fatalf("idle features must call no model: %d agent calls, %d addresses", main, all)
	}
}

// runCompiledAgentE2E proves that a single-file executable contains the features, the project's own steps and the
// decision model, although no feature needs that model.
func runCompiledAgentE2E(t *testing.T, harnest string) {
	models := newE2EModels(t)
	project := newE2EProject(t, harnest, "go", map[string]string{
		"memory": teamMemorySource("go", models.server.URL+"/store", 1, "choose"), "guard": askingHooks["go"],
	})
	project.onlyMemory(t)
	binary := filepath.Join(t.TempDir(), "shop")
	project.run(t, "compile", project.dir, "--output", binary, "--format", "executable")
	server := startE2EServer(t, t.TempDir(), models.environment(true), binary, "serve")
	assertChosenMemoryE2E(t, models, server)
}

// runCompiledDefaultsE2E proves that a compiled agent uses the keys from its environment although config.yaml
// lists them empty, and that no local data of the project ends up in what is deployed.
func runCompiledDefaultsE2E(t *testing.T, harnest string) {
	models := newE2EModels(t)
	project := newE2EProject(t, harnest, "go", map[string]string{"memory": teamMemorySource("go", models.server.URL+"/store", 1, "")})
	project.replaceInLifecycle(t, "evals_improvement", "(0.1)", "(1.0)")
	// Conversations and scores from local testing.
	const secret = "ada-lives-in-lisbon"
	for _, name := range []string{"memory.db", "sessions.db", "evals.db", "skills.db"} {
		writeE2EFile(t, filepath.Join(project.dir, ".harnest", filepath.FromSlash(name)), secret, 0o600)
	}
	folder, binary := filepath.Join(t.TempDir(), "folder"), filepath.Join(t.TempDir(), "shop")
	project.run(t, "compile", project.dir, "--output", folder)
	project.run(t, "compile", project.dir, "--output", binary, "--format", "executable")

	work, temporary := t.TempDir(), t.TempDir()
	env := append(models.environment(true), "TMPDIR="+temporary)
	server := startE2EServer(t, work, env, binary, "serve")
	assertNoLocalData(t, secret, folder, temporary)
	server.ask(t, "ada", "first", "hello")
	models.waitForRequest(t, server, "small", "You read part of a conversation")
	models.waitForRequest(t, server, "decision", "Did the agent solve what the user asked for?")
	server.stop(t)
	models.assertOwnKeys(t)
	if _, err := os.Stat(filepath.Join(work, ".harnest", "evals.db")); err != nil {
		t.Fatalf("scores must be stored where the agent runs: %v", err)
	}
}

// assertNoLocalData searches every deployed or unpacked file for text and for database files.
func assertNoLocalData(t *testing.T, text string, roots ...string) {
	t.Helper()
	files := 0
	for _, root := range roots {
		err := filepath.WalkDir(root, func(path string, entry os.DirEntry, err error) error {
			if err != nil || entry.IsDir() {
				return err
			}
			files++
			raw, err := os.ReadFile(path)
			if err == nil && (strings.HasSuffix(path, ".db") || bytes.Contains(raw, []byte(text))) {
				return fmt.Errorf("%s holds local data", path)
			}
			return err
		})
		if err != nil {
			t.Fatal(err)
		}
	}
	// An empty search would prove nothing.
	if files == 0 {
		t.Fatal("no deployed files found")
	}
}

// runMissingAddressE2E sets both model names without an address. Nothing may be sent to a guessed one.
func runMissingAddressE2E(t *testing.T, harnest string) {
	models := newE2EModels(t)
	project := newE2EProject(t, harnest, "go", map[string]string{"memory": teamMemorySource("go", models.server.URL+"/store", 1, "")})
	server := project.serve(t, append(models.environment(false), "SMALL_MODEL=small-1", "DECISION_MODEL=decision-1"))
	for _, line := range []string{
		"memory: on, Load only (SMALL_MODEL_BASE_URL is not set)", "compaction: idle (SMALL_MODEL_BASE_URL is not set)",
		"evals_improvement: idle (DECISION_MODEL_BASE_URL is not set)", "skills_improvement: idle (",
	} {
		if !strings.Contains(server.output.String(), line) {
			t.Fatalf("startup does not say %q:\n%s", line, server.output.String())
		}
	}
	server.ask(t, "ada", "first", "hello")
}

// runBrokenModelsE2E breaks both background models in every way and expects normal answers at once.
func runBrokenModelsE2E(t *testing.T, harnest string) {
	models := newE2EModels(t)
	project := newE2EProject(t, harnest, "go", map[string]string{"memory": teamMemorySource("go", models.server.URL+"/store", 1, "")})
	project.replaceInLifecycle(t, "evals_improvement", "(0.1)", "(1.0)")
	server := project.serve(t, models.environment(true))
	release := make(chan struct{})
	ways := []struct {
		name string
		fail func(http.ResponseWriter, *http.Request)
	}{
		{"down", func(w http.ResponseWriter, _ *http.Request) { http.Error(w, "down", http.StatusBadRequest) }},
		{"junk", func(w http.ResponseWriter, _ *http.Request) { writeOpenAITextReply(w, "not json", true) }},
		{"hanging", func(_ http.ResponseWriter, r *http.Request) {
			select {
			case <-release:
			case <-r.Context().Done():
			}
		}},
	}
	for _, way := range ways {
		models.breakRole("small", way.fail)
		models.breakRole("decision", way.fail)
		calls := len(models.requests("small")) + len(models.requests("decision"))
		start := time.Now()
		server.ask(t, "ada", "session-"+way.name, e2eTask)
		// The background work is still waiting for its model when the answer is complete.
		if took := time.Since(start); took > 5*time.Second {
			t.Fatalf("%s models delayed the answer by %s", way.name, took)
		}
		waitForE2E(t, "background calls to "+way.name+" models", func() bool {
			return len(models.requests("small"))+len(models.requests("decision")) >= calls+2
		}, server.output.String)
		server.ask(t, "ada", "session-"+way.name, "still there?")
	}
	// The team can see what went wrong in the server's own output.
	if !strings.Contains(server.output.String(), "lifecycle feature failed") {
		t.Fatalf("failures are not reported:\n%s", server.output.String())
	}
	// Once the models work again, so do the features.
	models.breakRole("small", nil)
	models.breakRole("decision", nil)
	close(release)
	attempt := 0
	waitForE2E(t, "memory to work again", func() bool {
		attempt++
		server.ask(t, "ada", fmt.Sprintf("repaired-%d", attempt), "hello")
		return strings.Contains(models.lastRequest("main"), e2eFact)
	}, server.output.String)
}

// TestOwnStepsCompileToTheSameIR verifies that only the unit's runtime depends on the language.
func TestOwnStepsCompileToTheSameIR(t *testing.T) {
	want := ""
	for _, language := range []string{"go", "python", "ts"} {
		t.Run(language, func(t *testing.T) {
			requireLifecycleToolchain(t, language)
			project := initProjectForTest(t, "agent", "--lang", language)
			writeE2EFile(t, filepath.Join(project, "lifecycle", "memory"+lifecycleExtension(language)), teamMemorySource(language, "http://store.internal", 1, "extract"), 0o644)
			doc := compileProjectForTest(t, project)
			raw, _ := json.Marshal(doc.Runtime.Features)
			if doc.Runtime.Features["memory"].Steps["save"].Unit != "memory_save" || doc.Hooks["memory_save"].Name != "memory_save" {
				t.Fatalf("save is not the project's unit: %s", raw)
			}
			// Go sets the standard for the others.
			if want == "" {
				want = string(raw)
			}
			if string(raw) != want {
				t.Fatalf("features differ from Go:\n got %s\nwant %s", raw, want)
			}
		})
	}
}
