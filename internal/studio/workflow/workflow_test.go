// Tests that graphs are read from all SDKs, and that a change leaves everything else in the file alone.
package workflow

import (
	"errors"
	"reflect"
	"strings"
	"testing"
)

const goSource = `package agent

import sdk "github.com/usefused/harnest/sdk/go/harnest"

var triage = sdk.NewAgent(sdk.AgentConfig{Name: "triage_agent"})

// Not a graph: sdk.NewGraph(x)
var RootAgent = sdk.NewGraph(sdk.GraphConfig{
	Name: "support",
	Nodes: map[string]any{
		"triage": triage, // reads the request
		// Runs in parallel.
		"refunds": "refunds",
		"wait":    sdk.JoinNode(),
	},
	Edges: []sdk.GraphEdge{
		sdk.Edge(sdk.START, "triage"),
		sdk.Edge("triage", "refunds", "money"), // paid orders
		sdk.EdgeWithRoute("triage", "wait", true),
		{Source: "refunds", Target: "wait"},
	},
})
`

const pythonSource = `from harnest.sdk import Agent, Graph, START  # noqa

# Graph("commented") is not one.
triage = Agent(name="triage_agent", description="a ) b")

root_agent = (
    Graph("support")
    .add_agent("triage", triage)  # reads the request
    .add_agent("refunds", target="refunds")
    .add_join("wait")
    .add_edge(START, "triage")
    .add_edge("triage", "refunds", route="money")
    .add_edge("triage", "wait", route=True)
    .add_edge("refunds", "wait")
)
`

const pythonStatements = `from harnest.sdk import Agent, Graph

triage = Agent("triage_agent")
flow = Graph("support")
flow.add_agent("triage", triage)
flow.add_agent("refunds", "refunds").add_join("wait")
flow.add_edge("START", "triage")
flow.add_edge("triage", "refunds", route='money')
flow.add_edge("triage", "wait", route=True)
flow.add_edge("refunds", "wait")
app = flow
`

const nodeSource = `import { agent, graph, START } from "@harnest/sdk";

/* graph("commented") */
const triage = agent({ name: "triage_agent", description: ` + "`a ) ${1} b`" + ` });

export default graph({ name: "support" })
  .addAgent("triage", triage) // reads the request
  .addAgent("refunds", "refunds")
  .addJoin("wait")
  .addEdge(START, "triage")
  .addEdge("triage", "refunds", "money")
  .addEdge("triage", "wait", true)
  .addEdge("refunds", "wait");
`

var sources = map[string][2]string{
	"Go": {"agent.go", goSource}, "Python": {"agent.py", pythonSource}, "Python statements": {"agent.py", pythonStatements}, "TypeScript": {"agent.ts", nodeSource},
}

// read fails the test when a file has no readable graph.
func read(t *testing.T, file, text string) *Workflow {
	t.Helper()
	flow, err := Read(file, text)
	if err != nil {
		t.Fatalf("%v\n%s", err, text)
	}
	return flow
}

// shape returns the steps and edges without the details of a language.
func shape(flow *Workflow) ([]string, []Edge) {
	steps, edges := []string{}, []Edge{}
	for _, step := range flow.Steps {
		steps = append(steps, step.ID+" "+step.Kind+" "+step.Reference)
	}
	for _, edge := range flow.Edges {
		edge.origin = 0
		edges = append(edges, edge)
	}
	return steps, edges
}

// eachSource runs a test for every way to write the same graph.
func eachSource(t *testing.T, run func(t *testing.T, file, text string)) {
	t.Helper()
	for name, source := range sources {
		t.Run(name, func(t *testing.T) { run(t, source[0], source[1]) })
	}
}

// TestReadFindsTheSameGraphInEveryLanguage compares steps, references and routes.
func TestReadFindsTheSameGraphInEveryLanguage(t *testing.T) {
	eachSource(t, func(t *testing.T, file, text string) {
		steps, edges := shape(read(t, file, text))
		if want := []string{"triage agent triage_agent", "refunds agent refunds", "wait join "}; !reflect.DeepEqual(steps, want) {
			t.Errorf("steps: %q", steps)
		}
		want := []Edge{{Source: Start, Target: "triage"}, {Source: "triage", Target: "refunds", Route: "money"}, {Source: "triage", Target: "wait", Route: true}, {Source: "refunds", Target: "wait"}}
		if !reflect.DeepEqual(edges, want) {
			t.Errorf("edges: %+v", edges)
		}
	})
}

// lines returns the lines that only one of two texts contains, in order. The end of a chain can move to another line.
func lines(before, after string) (removed, added []string) {
	before, after = strings.ReplaceAll(before, ";", ""), strings.ReplaceAll(after, ";", "")
	count := map[string]int{}
	for _, line := range strings.Split(after, "\n") {
		count[strings.TrimSpace(line)]++
	}
	for _, line := range strings.Split(before, "\n") {
		if line = strings.TrimSpace(line); count[line] == 0 {
			removed = append(removed, line)
		} else {
			count[line]--
		}
	}
	for _, line := range strings.Split(after, "\n") {
		if line = strings.TrimSpace(line); count[line] > 0 {
			added, count[line] = append(added, line), count[line]-1
		}
	}
	return removed, added
}

// TestSetEdgesChangesOnlyTheConnections replaces one edge and keeps comments, routes and all other lines.
func TestSetEdgesChangesOnlyTheConnections(t *testing.T) {
	eachSource(t, func(t *testing.T, file, text string) {
		flow := read(t, file, text)
		if same, err := flow.SetEdges(flow.Edges); err != nil || same != text {
			t.Fatalf("the same edges changed the file: %v\n%s", err, same)
		}
		_, edges := shape(flow)
		edges[1].Route = "refund \"now\""
		changed, err := flow.SetEdges(edges)
		if err != nil {
			t.Fatal(err)
		}
		if removed, added := lines(text, changed); len(removed) != 1 || len(added) != 1 || !strings.Contains(removed[0], "money") {
			t.Fatalf("removed %q, added %q", removed, added)
		}
		if again := read(t, file, strings.ReplaceAll(changed, `refund \"now\"`, "later")); again.Edges[3].Route != "later" {
			t.Fatalf("unexpected edges %+v in\n%s", again.Edges, changed)
		}
	})
}

// TestStepsCanBeAddedAndRemoved goes back to the original graph.
func TestStepsCanBeAddedAndRemoved(t *testing.T) {
	eachSource(t, func(t *testing.T, file, text string) {
		added, err := read(t, file, text).AddStep(Step{ID: "billing", Kind: KindAgent, Reference: "billing"}, "wait")
		if err != nil {
			t.Fatal(err)
		}
		flow := read(t, file, added)
		steps, edges := shape(flow)
		if steps[3] != "billing agent billing" || edges[4] != (Edge{Source: "wait", Target: "billing"}) {
			t.Fatalf("unexpected graph %q %+v in\n%s", steps, edges, added)
		}
		if removed, _ := lines(text, added); len(removed) != 0 {
			t.Fatalf("adding a step removed %q", removed)
		}
		removed, err := flow.RemoveStep("billing")
		if err != nil || removed != text {
			t.Fatalf("%v\n%s", err, removed)
		}
		if _, err := flow.AddStep(Step{ID: "billing", Kind: KindJoin}, "wait"); err == nil {
			t.Error("accepted a second step with the same name")
		}
		if without, err := read(t, file, text).RemoveStep("refunds"); err != nil || strings.Contains(without, "refunds") {
			t.Errorf("%v\n%s", err, without)
		}
	})
}

// TestComputedGraphsStayInSource refuses what a change could break.
func TestComputedGraphsStayInSource(t *testing.T) {
	for name, source := range map[string][2]string{
		"Go nodes from a function": {"agent.go", "package a\nvar RootAgent = harnest.NewGraph(harnest.GraphConfig{Nodes: nodes()})\n"},
		"Go step name":             {"agent.go", "package a\nvar RootAgent = harnest.NewGraph(harnest.GraphConfig{Nodes: map[string]any{name: x}})\n"},
		"Go edges from a variable": {"agent.go", "package a\nvar RootAgent = harnest.NewGraph(harnest.GraphConfig{Nodes: map[string]any{\"a\": x}, Edges: edges})\n"},
		"two graphs":               {"agent.py", "a = Graph('a')\nb = Graph('b')\n"},
		"a loop":                   {"agent.py", "g = Graph('a')\nfor x in y:\n    g.add_agent(x, x)\n"},
		"a function":               {"agent.py", "def build():\n    return Graph('a')\n"},
		"a variable name":          {"agent.py", "g = Graph('a').add_edge(START, first)\n"},
		"a nested TypeScript call": {"agent.ts", "const g = graph({ name: 'a' });\n[1].forEach(() => { g.addJoin('x'); });\nexport default g;\n"},
	} {
		if flow, err := Read(source[0], source[1]); err == nil || errors.Is(err, ErrNoGraph) {
			t.Errorf("%s: %+v %v", name, flow, err)
		}
	}
	for _, text := range []string{"class Graph(Base): pass\n", "# Graph('a')\n", "x = 'Graph()'\n", "x = other.Graph('a')\n"} {
		if _, err := Read("agent.py", text); !errors.Is(err, ErrNoGraph) {
			t.Errorf("%q: %v", text, err)
		}
	}
}

// TestInlineStepsKeepTheirCode refuses to delete an agent that exists only inside the graph.
func TestInlineStepsKeepTheirCode(t *testing.T) {
	for file, text := range map[string]string{
		"agent.go": "package a\n\nvar RootAgent = harnest.NewGraph(harnest.GraphConfig{Nodes: map[string]any{\"a\": harnest.NewAgent(harnest.AgentConfig{Name: \"x\"}), \"b\": \"b\"}})\n",
		"agent.py": "root_agent = Graph('g').add_agent('a', Agent(name='x')).add_agent('b', 'b')\n",
		"agent.ts": "export default graph({ name: 'g' }).addAgent('a', agent({ name: 'x' })).addAgent('b', 'b');\n",
	} {
		flow := read(t, file, text)
		if !flow.Steps[0].Inline || flow.Steps[0].Reference != "x" {
			t.Errorf("%s: %+v", file, flow.Steps)
		}
		if _, err := flow.RemoveStep("a"); err == nil {
			t.Errorf("%s: deleted the definition of an agent", file)
		}
		// These graphs are written on one line and have no edges yet.
		linked, err := flow.SetEdges([]Edge{{Source: Start, Target: "a"}, {Source: "a", Target: "b"}, {Source: "b", Target: End}})
		if err != nil {
			t.Fatal(err)
		}
		if _, edges := shape(read(t, file, linked)); len(edges) != 3 {
			t.Errorf("%s: %+v in\n%s", file, edges, linked)
		}
	}
}

// TestConvertKeepsTheAgent turns the files of `harnest init`, and some variations, into workflows.
func TestConvertKeepsTheAgent(t *testing.T) {
	for name, source := range map[string][2]string{
		"Go":               {"agent.go", "package agent\n\nimport \"github.com/usefused/harnest/sdk/go/harnest\"\n\n// RootAgent configures the agent.\nvar RootAgent = harnest.NewAgent(harnest.AgentConfig{\n\tName: \"shop\", // keep\n})\n"},
		"Python":           {"agent.py", "\"\"\"Docs.\"\"\"\n\nfrom harnest.sdk import Agent  # keep\n\nroot_agent = Agent(\n    name=\"shop\",\n    description=\"\"\"a\n  b\"\"\",\n)\n\n@root_agent.x\ndef f(): pass\n"},
		"Python brackets":  {"agent.py", "from harnest.sdk import (\n    Agent,\n    tool,\n)\n\napp = Agent(\"shop\")\n"},
		"TypeScript":       {"agent.ts", "import { agent } from \"@harnest/sdk\";\n\nexport default agent({\n  name: \"shop\", // keep\n});\n"},
		"TypeScript const": {"agent.ts", "import { agent, s } from \"@harnest/sdk\";\nconst shop = agent({ name: \"shop\" });\nexport default shop;\n"},
	} {
		converted, err := Convert(source[0], source[1])
		if err != nil {
			t.Errorf("%s: %v", name, err)
			continue
		}
		steps, edges := shape(read(t, source[0], converted))
		if len(steps) != 1 || steps[0] != "respond agent shop" || len(edges) != 1 {
			t.Errorf("%s: %q %+v in\n%s", name, steps, edges, converted)
		}
		if strings.Contains(source[1], "keep") && !strings.Contains(converted, "keep") {
			t.Errorf("%s lost a comment:\n%s", name, converted)
		}
		if _, err := Convert(source[0], converted); err == nil {
			t.Errorf("%s: converted a workflow again", name)
		}
	}
}

// TestConvertRefusesUnclearRoots leaves files alone that it cannot restructure safely.
func TestConvertRefusesUnclearRoots(t *testing.T) {
	for file, texts := range map[string][]string{
		"agent.go":    {"package a\nvar RootAgent = build()\n", "package a\nvar RootAgent = harnest.NewAgent(harnest.AgentConfig{})\n", "package a\nfunc"},
		"agent.py":    {"root_agent = build()\n", "from harnest.sdk import Agent\nroot_agent = Agent(name=NAME)\n", "import harnest\nroot_agent = Agent('a')\n", "from harnest.sdk import Agent\nroot_agent = Agent('a').x()\n"},
		"agent.ts":    {"export default build();\n", "import { agent } from '@harnest/sdk';\nexport default agent({});\n"},
		"config.yaml": {"kind: Agent\n"},
	} {
		for _, text := range texts {
			if converted, err := Convert(file, text); err == nil {
				t.Errorf("converted %q to\n%s", text, converted)
			}
		}
	}
}
