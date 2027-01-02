// Shows the workflow of an agent on the canvas and saves changes to it in the root agent file.
package studio

import (
	"errors"
	"fmt"
	"net/http"
	"path"
	"regexp"
	"slices"
	"strings"

	"harnest.dev/harnest/internal/agentir"
	"harnest.dev/harnest/internal/studio/workflow"
)

// graphView is the workflow of a project. Without one, Convertible tells whether Studio can create it.
type graphView struct {
	Available   bool            `json:"available"`
	Convertible bool            `json:"convertible"`
	Reason      string          `json:"reason"`
	Revision    string          `json:"revision"`
	Nodes       []workflow.Step `json:"nodes"`
	Edges       []workflow.Edge `json:"edges"`
	// Candidates are subagents that are not steps yet.
	Candidates []string `json:"candidates"`
}

// describeGraph reads the workflow from the root agent file.
func describeGraph(root string, files []string) graphView {
	view := graphView{Nodes: []workflow.Step{}, Edges: []workflow.Edge{}, Candidates: []string{}}
	document, err := readSource(root, rootAgentFile(files))
	if err != nil {
		view.Reason = err.Error()
		return view
	}
	view.Revision = document.Revision
	flow, err := workflow.Read(document.Path, document.Text)
	if errors.Is(err, workflow.ErrNoGraph) {
		_, err = workflow.Convert(document.Path, document.Text)
		view.Convertible = err == nil
	}
	if err != nil {
		view.Reason = err.Error()
	}
	if flow == nil {
		return view
	}
	view.Available, view.Nodes, view.Edges = true, flow.Steps, flow.Edges
	view.Candidates = stepCandidates(root, files, flow)
	return view
}

// stepCandidates lists the subagents of the root agent that no step uses.
func stepCandidates(root string, files []string, flow *workflow.Workflow) []string {
	names := []string{}
	for _, agent := range findAgents(root, files) {
		used := slices.ContainsFunc(flow.Steps, func(step workflow.Step) bool { return step.Reference == agent.Name })
		if agent.Folder == "subagents/"+agent.Name+"/" && !used {
			names = append(names, agent.Name)
		}
	}
	return names
}

type graphRequest struct {
	Project  string          `json:"project"`
	Revision string          `json:"revision"`
	Edges    []workflow.Edge `json:"edges"`
	Kind     string          `json:"kind"`
	Name     string          `json:"name"`
	After    string          `json:"after"`
}

// connectSteps replaces the connections of the workflow.
func (s *Server) connectSteps(_ *http.Request, body graphRequest) (any, error) {
	return s.editGraph(body, func(flow *workflow.Workflow) (string, error) { return flow.SetEdges(body.Edges) })
}

var stepPattern = regexp.MustCompile(`^[a-z][a-z0-9_]{0,62}$`)

// addStep adds a subagent, or a join that waits for all its connections, after another step.
func (s *Server) addStep(_ *http.Request, body graphRequest) (any, error) {
	step := workflow.Step{ID: strings.ReplaceAll(body.Name, "-", "_"), Kind: body.Kind, Reference: body.Name}
	if !stepPattern.MatchString(step.ID) {
		return nil, invalid("Use a name with lowercase letters, digits and _ that starts with a letter.")
	}
	return s.editGraph(body, func(flow *workflow.Workflow) (string, error) {
		switch body.Kind {
		case workflow.KindJoin:
			step.Reference = ""
		case workflow.KindAgent:
			root, err := s.resolveProjectDir(body.Project)
			if err != nil {
				return "", err
			}
			if !slices.Contains(stepCandidates(root, listProjectFiles(root), flow), body.Name) {
				return "", invalid("Choose a subagent that is not a step yet.")
			}
		default:
			return "", invalid("A step is a subagent or a join.")
		}
		return flow.AddStep(step, body.After)
	})
}

// removeStep removes a step and its connections. The subagent behind it stays in the project.
func (s *Server) removeStep(_ *http.Request, body graphRequest) (any, error) {
	return s.editGraph(body, func(flow *workflow.Workflow) (string, error) { return flow.RemoveStep(body.Name) })
}

// editGraph changes the root agent file if the user saw its current version and the result is a valid graph.
func (s *Server) editGraph(body graphRequest, edit func(*workflow.Workflow) (string, error)) (any, error) {
	return s.editRoot(body, func(document sourceDocument) (string, error) {
		flow, err := workflow.Read(document.Path, document.Text)
		if err != nil {
			return "", err
		}
		return edit(flow)
	})
}

// editRoot saves a new version of the root agent file and names the steps that cannot run yet.
func (s *Server) editRoot(body graphRequest, edit func(sourceDocument) (string, error)) (any, error) {
	root, err := s.resolveProjectDir(body.Project)
	if err != nil {
		return nil, err
	}
	document, err := readSource(root, rootAgentFile(listProjectFiles(root)))
	if err != nil {
		return nil, err
	}
	if document.Revision != body.Revision {
		return nil, conflict("%s changed on disk. Refresh the project before you change its workflow.", document.Path)
	}
	text, err := edit(document)
	if err != nil {
		return nil, workflowProblem(err)
	}
	flow, err := workflow.Read(document.Path, text)
	if err != nil {
		return nil, workflowProblem(err)
	}
	graph := topology(flow)
	if err := agentir.CheckGraphEdges(graph); err != nil {
		return nil, workflowProblem(err)
	}
	saved, err := applyChanges(root, []sourceDocument{{Path: document.Path, Text: text, Revision: document.Revision}})
	if err != nil {
		return nil, err
	}
	return map[string]any{"files": saved, "unreachable": agentir.UnreachableNodes(graph)}, nil
}

// workflowProblem shows an error as something the user can correct.
func workflowProblem(err error) error {
	var known *requestError
	if errors.As(err, &known) {
		return err
	}
	text := strings.TrimPrefix(err.Error(), `graph "workflow": `)
	return invalid("%s%s.", strings.ToUpper(text[:1]), text[1:])
}

// topology describes the steps and edges in the form that the compiler checks.
func topology(flow *workflow.Workflow) agentir.GraphSpec {
	graph := agentir.GraphSpec{Name: "workflow", Nodes: map[string]agentir.GraphNodeSpec{}}
	for _, step := range flow.Steps {
		graph.Nodes[step.ID] = agentir.GraphNodeSpec{Kind: step.Kind}
	}
	for _, edge := range flow.Edges {
		item := agentir.GraphEdgeSpec{Source: edge.Source, Target: edge.Target}
		if edge.Route != nil {
			route := fmt.Sprint(edge.Route)
			item.Route = &route
		}
		graph.Edges = append(graph.Edges, item)
	}
	return graph
}

// convertToWorkflow makes the root agent the first step of a new workflow.
func (s *Server) convertToWorkflow(_ *http.Request, body graphRequest) (any, error) {
	root, err := s.resolveProjectDir(body.Project)
	if err != nil {
		return nil, err
	}
	if err := checkConvertible(root, listProjectFiles(root)); err != nil {
		return nil, err
	}
	return s.editRoot(body, func(document sourceDocument) (string, error) { return workflow.Convert(document.Path, document.Text) })
}

var goRootAgent = regexp.MustCompile(`\bRootAgent\b`)

// checkConvertible refuses projects in which other files need a single root agent.
func checkConvertible(root string, files []string) error {
	for _, file := range files {
		// Root files, Go schedule targets in cron/, and Python or TypeScript targets in lifecycle/ can need the single agent.
		if folder := path.Dir(file); (folder != "." && folder != "cron" && folder != "lifecycle") || file == "agent.go" {
			continue
		}
		document, err := readSource(root, file)
		if err != nil {
			return err
		}
		if err := needsSingleAgent(document); err != nil {
			return err
		}
	}
	return nil
}

// needsSingleAgent reports Go code that uses the root agent, and schedules that send it a prompt.
func needsSingleAgent(document sourceDocument) error {
	switch path.Ext(document.Path) {
	case ".go":
		if path.Dir(document.Path) == "." && goRootAgent.MatchString(document.Text) {
			return conflict("%s uses RootAgent. Create the workflow in the source, so that you can adapt this file as well.", document.Path)
		}
	}
	// Go declares schedule targets in cron/, Python and TypeScript in lifecycle/ through configure_app or configureApp.
	if dir := path.Dir(document.Path); (dir == "cron" || dir == "lifecycle") && agentTurnTarget.MatchString(document.Text) {
		return conflict("%s runs a prompt, which needs a single root agent. Delete this schedule before you create a workflow.", document.Path)
	}
	return nil
}

// agentTurnTarget matches the SDK calls and settings that declare a schedule target sending prompts to the root agent:
// harnest.NewAgentTurnCron() and harnest.AgentTurnCron in Go, "agent_turn": True in Python and agentTurn: true in TypeScript.
var agentTurnTarget = regexp.MustCompile(`AgentTurnCron\(|["']?agent_?[tT]urn["']?\s*[:=]\s*(True|true)\b`)
