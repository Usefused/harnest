// Extension authoring builders and capability contribution registries for Harnest by Fused.
package harnest

import "strings"

// Extension bundles reusable tools, MCP servers, subagents, capabilities, and lifecycle hooks.
type Extension struct {
	name         string
	version      string
	path         string
	entrypoint   string
	requires     []string
	capabilities []string
	tools        []*ToolDef
	mcpServers   []*MCPServer
	subagents    []*Agent
	lifecycleFns []func(*Registry)
}

// NewExtension constructs a new Go Extension definition with name and semantic version.
func NewExtension(name, version string) *Extension {
	trimmedName := strings.TrimSpace(name)
	trimmedVer := strings.TrimSpace(version)
	// Default version to 0.1.0 when left blank so IR extension validation remains satisfied.
	if trimmedVer == "" {
		trimmedVer = "0.1.0"
	}
	return &Extension{
		name:    trimmedName,
		version: trimmedVer,
		path:    "extensions/" + trimmedName,
	}
}

// Name returns the extension's identifier.
func (e *Extension) Name() string {
	// Guard against nil receivers.
	if e == nil {
		return ""
	}
	return e.name
}

// Version returns the extension's version string.
func (e *Extension) Version() string {
	// Guard against nil receivers.
	if e == nil {
		return ""
	}
	return e.version
}

// Path overrides the relative project path reported in IR (defaults to "extensions/<name>").
func (e *Extension) Path(relPath string) *Extension {
	// Ignore nil receivers or empty overrides.
	if e == nil || strings.TrimSpace(relPath) == "" {
		return e
	}
	e.path = strings.TrimSpace(relPath)
	return e
}

// Entrypoint sets an optional entrypoint file/symbol metadata string on the extension descriptor.
func (e *Extension) Entrypoint(ep string) *Extension {
	// Guard against nil receivers.
	if e == nil {
		return nil
	}
	e.entrypoint = strings.TrimSpace(ep)
	return e
}

// Requires declares peer extension names that must be loaded before this extension activates.
func (e *Extension) Requires(extNames ...string) *Extension {
	// Guard against nil receivers.
	if e == nil {
		return nil
	}
	e.requires = appendUniqueNonEmpty(e.requires, extNames...)
	return e
}

// Capabilities declares capability tokens granted or implemented by this extension.
func (e *Extension) Capabilities(caps ...string) *Extension {
	// Guard against nil receivers.
	if e == nil {
		return nil
	}
	e.capabilities = appendUniqueNonEmpty(e.capabilities, caps...)
	return e
}

// ContributeTools attaches model-callable tools contributed by this extension and declares content.tools.
func (e *Extension) ContributeTools(tools ...*ToolDef) *Extension {
	// Guard against nil receivers.
	if e == nil {
		return nil
	}
	added := false
	for _, t := range tools {
		// Skip nil tool pointers defensively.
		if t != nil {
			e.tools = append(e.tools, t)
			added = true
		}
	}
	// Declare canonical content.tools automatically when contributing non-nil tools.
	if added {
		e.capabilities = appendUniqueNonEmpty(e.capabilities, "content.tools")
	}
	return e
}

// ContributeMCP attaches MCP server definitions contributed by this extension and declares content.mcp.
func (e *Extension) ContributeMCP(servers ...*MCPServer) *Extension {
	// Guard against nil receivers.
	if e == nil {
		return nil
	}
	added := false
	for _, s := range servers {
		// Skip nil server pointers defensively.
		if s != nil {
			e.mcpServers = append(e.mcpServers, s)
			added = true
		}
	}
	// Declare canonical content.mcp automatically when contributing non-nil MCP servers.
	if added {
		e.capabilities = appendUniqueNonEmpty(e.capabilities, "content.mcp")
	}
	return e
}

// ContributeSubagents attaches subagent definitions contributed by this extension and declares content.subagents.
func (e *Extension) ContributeSubagents(agents ...*Agent) *Extension {
	// Guard against nil receivers.
	if e == nil {
		return nil
	}
	added := false
	for _, a := range agents {
		// Skip nil agent pointers defensively.
		if a != nil {
			e.subagents = append(e.subagents, a)
			added = true
		}
	}
	// Declare canonical content.subagents automatically when contributing non-nil subagents.
	if added {
		e.capabilities = appendUniqueNonEmpty(e.capabilities, "content.subagents")
	}
	return e
}

// ContributeLifecycle attaches a callback that registers lifecycle hooks and providers when the extension is registered.
// It automatically declares "lifecycle.agent" unless the caller supplies explicit capability tokens.
func (e *Extension) ContributeLifecycle(fn func(*Registry), caps ...string) *Extension {
	// Guard against nil receivers or nil callbacks.
	if e == nil || fn == nil {
		return e
	}
	e.lifecycleFns = append(e.lifecycleFns, fn)
	// Declare caller-provided capability tokens when present, defaulting to canonical lifecycle.agent otherwise.
	if len(caps) > 0 {
		e.capabilities = appendUniqueNonEmpty(e.capabilities, caps...)
	} else {
		e.capabilities = appendUniqueNonEmpty(e.capabilities, "lifecycle.agent")
	}
	return e
}

// RegisterExtension registers ext and all of its contributed tools, MCP servers, subagents, and lifecycle hooks in DefaultRegistry.
func RegisterExtension(ext *Extension) {
	DefaultRegistry().RegisterExtension(ext)
}

// appendUniqueNonEmpty appends trimmed non-empty values to dst while avoiding duplicates.
func appendUniqueNonEmpty(dst []string, values ...string) []string {
	seen := make(map[string]struct{}, len(dst)+len(values))
	for _, existing := range dst {
		seen[existing] = struct{}{}
	}
	for _, raw := range values {
		val := strings.TrimSpace(raw)
		// Skip blank entries or values already present in dst.
		if val == "" {
			continue
		}
		// Skip duplicate values while preserving original insertion order.
		if _, exists := seen[val]; exists {
			continue
		}
		seen[val] = struct{}{}
		dst = append(dst, val)
	}
	return dst
}
