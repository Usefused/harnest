// Lists the components Studio can add or open. The palette and the builder model read the same list.
package studio

import "slices"

// catalogItem describes one component. Path opens a file, and Command adds the component with `harnest add`.
type catalogItem struct {
	Kind        string `json:"kind"`
	Title       string `json:"title"`
	Group       string `json:"group"`
	Description string `json:"description"`
	Path        string `json:"path"`
	Command     bool   `json:"command"`
}

var catalog = []catalogItem{
	{Kind: "agent", Title: "Agent", Group: "Core", Description: "The root agent, in the project's language or in config.yaml."},
	{Kind: "instructions", Title: "Instructions", Group: "Core", Description: "The agent's purpose, boundaries and voice.", Path: "instructions.md"},
	{Kind: "config", Title: "Project configuration", Group: "Core", Description: "Model environment, storage, sign-in and server settings.", Path: "config.yaml"},
	{Kind: "card", Title: "Agent card", Group: "Core", Description: "The agent's public identity and its A2A discovery.", Path: "agent-card.yaml"},
	{Kind: "dependencies", Title: "Dependencies", Group: "Core", Description: "The packages that the project's code uses."},

	{Kind: "tool", Title: "Agent tool", Group: "Capabilities", Description: "A function that the model can call.", Command: true},
	{Kind: "subagent", Title: "Subagent", Group: "Capabilities", Description: "An agent that takes over delegated work.", Command: true},
	{Kind: "mcp", Title: "MCP connection", Group: "Capabilities", Description: "Tools from an MCP server. Credentials stay in environment variables.", Command: true},
	{Kind: "skill", Title: "Agent skill", Group: "Capabilities", Description: "Guidance that the agent loads when a task needs it."},
	{Kind: "plugin", Title: "Agent plugin", Group: "Capabilities", Description: "A portable package of skills and MCP connections."},
	{Kind: "extension", Title: "Harnest extension", Group: "Capabilities", Description: "A reusable package of tools, connections and hooks.", Command: true},
	{Kind: "sandbox", Title: "Sandbox", Group: "Capabilities", Description: "An isolated Docker container for code that tools run."},

	{Kind: "task", Title: "Task", Group: "Runtime", Description: "Queued work with retries, outside the conversation.", Command: true},
	{Kind: "cron", Title: "Schedule", Group: "Runtime", Description: "A job on a fixed UTC schedule, or a target that code schedules.", Command: true},
	{Kind: "lifecycle", Title: "Lifecycle hook", Group: "Runtime", Description: "Observe or change what happens around a run.", Command: true},
	{Kind: "transports", Title: "AG-UI transport", Group: "Runtime", Description: "Stream chat, tool calls, state and approvals to a frontend."},

	{Kind: "eval", Title: "Evaluation", Group: "Quality", Description: "Test conversations with built-in or custom metrics.", Command: true},
	{Kind: "source", Title: "Source file", Group: "Code", Description: "Any other file, such as shared code, a data model or a test."},
}

// findCatalogItem returns the component of one kind.
func findCatalogItem(kind string) (catalogItem, bool) {
	for _, item := range catalog {
		if item.Kind == kind {
			return item, true
		}
	}
	return catalogItem{}, false
}

// components returns what this Studio can add. In a company CLI, only the original agent has instructions, hooks and extensions.
func (s *Server) components() []catalogItem {
	if !s.cfg.AgentPack {
		return catalog
	}
	return slices.DeleteFunc(slices.Clone(catalog), func(item catalogItem) bool {
		return slices.Contains([]string{"instructions", "lifecycle", "extension"}, item.Kind)
	})
}
