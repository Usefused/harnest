// Works out which agent owns which capability, and plans moves of capabilities between agents.
package studio

import (
	"net/http"
	"path"
	"regexp"
	"slices"
	"strings"
)

// ownerPattern matches the files that make a folder below subagents/ an agent.
var ownerPattern = regexp.MustCompile(`^((?:subagents/[a-z][a-z0-9_-]*/)+)(agent\.(?:go|py|ts|js|mts|mjs)|instructions\.md|config\.yaml)$`)

// ownedAgent is an agent that can own capabilities. Folder is empty for the root agent.
type ownedAgent struct {
	ID     string `json:"id"`
	Path   string `json:"path"`
	Name   string `json:"name"`
	Folder string `json:"folder"`
	Flat   bool   `json:"flat"`
}

// ownedResource is a file, or a complete folder such as a skill, that belongs to one agent.
type ownedResource struct {
	Path   string `json:"path"`
	Anchor string `json:"anchor,omitempty"`
	Kind   string `json:"kind"`
	Owner  string `json:"owner"`
	Name   string `json:"name"`
}

type ownership struct {
	Available bool            `json:"available"`
	Revision  string          `json:"revision"`
	Agents    []ownedAgent    `json:"agents"`
	Resources []ownedResource `json:"resources"`
}

// describeOwnership finds all agents and their tools, connections, skills and subagents.
func describeOwnership(root string, files []string) (ownership, error) {
	agents := findAgents(root, files)
	found := ownership{Available: true, Agents: agents, Resources: []ownedResource{}}
	for _, agent := range agents {
		found.Resources = append(found.Resources, agentResources(agent, files)...)
		if agent.Folder != "" {
			found.Resources = append(found.Resources, ownedResource{
				Path: strings.TrimSuffix(agent.Folder, "/"), Anchor: agent.ID, Kind: "subagent", Owner: parentAgent(agent, agents).ID, Name: agent.Name,
			})
		}
	}
	revision, err := ownershipRevision(root, files, found.Resources)
	found.Revision = revision
	return found, err
}

// findAgents returns the root agent and one agent for each folder that defines one.
func findAgents(root string, files []string) []ownedAgent {
	main := rootAgentFile(files)
	agents := []ownedAgent{{ID: main, Path: main, Name: projectDisplayName(root)}}
	seen := map[string]bool{}
	for _, name := range append(slices.Clone(rootAgentFiles), "instructions.md", "config.yaml") {
		for _, file := range files {
			match := ownerPattern.FindStringSubmatch(file)
			// Code decides over instructions when a folder has both.
			if match == nil || match[2] != name || seen[match[1]] {
				continue
			}
			seen[match[1]] = true
			agents = append(agents, ownedAgent{ID: file, Path: file, Name: path.Base(match[1]), Folder: match[1]})
		}
	}
	slices.SortStableFunc(agents[1:], func(a, b ownedAgent) int { return strings.Compare(a.Folder, b.Folder) })
	return agents
}

// parentAgent returns the closest agent above a subagent.
func parentAgent(agent ownedAgent, agents []ownedAgent) ownedAgent {
	parent := agents[0]
	for _, candidate := range agents {
		above := candidate.ID != agent.ID && strings.HasPrefix(agent.Folder, candidate.Folder+"subagents/")
		if above && len(candidate.Folder) > len(parent.Folder) {
			parent = candidate
		}
	}
	return parent
}

// agentResources lists what lies directly in an agent's own folders.
func agentResources(agent ownedAgent, files []string) []ownedResource {
	found := []ownedResource{}
	for _, file := range files {
		rel, own := strings.CutPrefix(file, agent.Folder)
		if !own {
			continue
		}
		if resource, ok := movableFile(strings.Split(rel, "/")); ok {
			resource.Path, resource.Owner = agent.Folder+resource.Path, agent.ID
			found = append(found, resource)
		}
	}
	return found
}

// movableFile recognizes a tool, a connection, or the main file of a skill, which stands for its folder.
func movableFile(parts []string) (ownedResource, bool) {
	// Files that start with an underscore are guides, not capabilities.
	if len(parts) < 2 || strings.HasPrefix(parts[1], "_") {
		return ownedResource{}, false
	}
	isUnit := len(parts) == 2 && (parts[0] == "tools" || parts[0] == "mcp")
	isSkill := len(parts) == 3 && parts[0] == "skills" && parts[2] == "SKILL.md"
	if !isUnit && !isSkill {
		return ownedResource{}, false
	}
	return ownedResource{
		Path: parts[0] + "/" + parts[1], Kind: strings.TrimSuffix(parts[0], "s"), Name: strings.TrimSuffix(parts[1], path.Ext(parts[1])),
	}, true
}

type assignment struct {
	Project   string   `json:"project"`
	Resources []string `json:"resources"`
	Owner     string   `json:"owner"`
	Revision  string   `json:"revision"`
}

// sourceMove is one file or folder that changes its place.
type sourceMove struct {
	From string `json:"from"`
	To   string `json:"to"`
}

// previewOwnership validates a move without changing any file.
func (s *Server) previewOwnership(_ *http.Request, body assignment) (any, error) {
	_, moves, err := s.planAssignment(body)
	if err != nil {
		return nil, err
	}
	return map[string]any{"moves": moves, "created": []string{}}, nil
}

// applyOwnership moves the capabilities after planning the move again on the current files.
func (s *Server) applyOwnership(_ *http.Request, body assignment) (any, error) {
	if err := s.jobs.ensureStopped(body.Project); err != nil {
		return nil, err
	}
	root, moves, err := s.planAssignment(body)
	if err != nil {
		return nil, err
	}
	if err := applyMoves(root, moves); err != nil {
		return nil, err
	}
	return map[string]any{"moves": moves, "created": []string{}}, nil
}

// planAssignment checks that the user saw the current project before it works out the moves.
func (s *Server) planAssignment(body assignment) (string, []sourceMove, error) {
	root, err := s.resolveProjectDir(body.Project)
	if err != nil {
		return "", nil, err
	}
	current, err := describeOwnership(root, listProjectFiles(root))
	if err != nil {
		return "", nil, err
	}
	if current.Revision != body.Revision {
		return "", nil, conflict("The project changed on disk. Refresh it before moving capabilities.")
	}
	moves, err := planMoves(current, body)
	if err != nil {
		return "", nil, err
	}
	return root, moves, checkMoves(root, moves)
}

// planMoves maps every selected capability to the same folder of its new owner.
func planMoves(current ownership, body assignment) ([]sourceMove, error) {
	index := slices.IndexFunc(current.Agents, func(agent ownedAgent) bool { return agent.ID == body.Owner })
	if index < 0 {
		return nil, invalid("Drop the connection on an agent. Other components cannot own capabilities.")
	}
	owner := current.Agents[index]
	if len(body.Resources) == 0 {
		return nil, invalid("Choose a capability to move.")
	}
	moves := []sourceMove{}
	for _, selected := range body.Resources {
		// A folder that moves takes its contents along.
		if slices.ContainsFunc(body.Resources, func(other string) bool { return strings.HasPrefix(selected, other+"/") }) {
			continue
		}
		resource, err := movableResource(current, selected, owner)
		if err != nil {
			return nil, err
		}
		to := owner.Folder + path.Base(path.Dir(resource.Path)) + "/" + path.Base(resource.Path)
		if slices.ContainsFunc(moves, func(other sourceMove) bool { return other.To == to }) {
			return nil, conflict("Two of these capabilities have the same name. Rename one of them first.")
		}
		moves = append(moves, sourceMove{From: resource.Path, To: to})
	}
	return moves, nil
}

// movableResource returns the capability if the owner may take it.
func movableResource(current ownership, selected string, owner ownedAgent) (ownedResource, error) {
	index := slices.IndexFunc(current.Resources, func(resource ownedResource) bool { return resource.Path == selected })
	if index < 0 {
		return ownedResource{}, invalid("%s", whyNotMovable(selected))
	}
	resource := current.Resources[index]
	switch {
	case resource.Kind == "subagent" && strings.HasPrefix(owner.Folder, resource.Path+"/"):
		return ownedResource{}, invalid("An agent cannot own itself or an agent above it.")
	case resource.Owner == owner.ID:
		return ownedResource{}, conflict("%s already belongs to that agent.", resource.Name)
	default:
		return resource, nil
	}
}

// whyNotMovable explains the folders that belong to the whole application.
func whyNotMovable(selected string) string {
	reasons := map[string]string{
		"extensions":    "Extensions belong to the whole application and stay with the root agent.",
		"agent-plugins": "Agent plugins belong to the whole application. Move a single skill or MCP connection instead.",
		"lifecycle":     "Lifecycle hooks belong to the whole application.",
		"tasks":         "Tasks belong to the whole application.",
		"cron":          "Schedules belong to the whole application.",
		"sandbox":       "Agents and tools choose a sandbox by name, so it stays where it is.",
	}
	if reason := reasons[strings.Split(selected, "/")[0]]; reason != "" {
		return reason
	}
	return "Only tools, MCP connections, skills and subagents can move to another agent."
}
