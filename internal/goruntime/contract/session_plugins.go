// File session_plugins.go carries validated per-session uploaded plugin skills and MCP tool bindings across turn contexts.
package contract

import "context"

// SessionSkill represents one parsed SKILL.md bundle uploaded inside a per-session plugin ZIP archive.
type SessionSkill struct {
	Name        string
	Description string
	Frontmatter map[string]any
	Body        string
	Resources   map[string]string
}

// SessionPluginTool binds one remote MCP tool discovered from a per-session uploaded plugin archive.
type SessionPluginTool struct {
	Schema   ToolSchema
	Executor ToolExecutor
}

// SessionPluginAttachment holds the skills and remote MCP tools scoped to one session's turns.
type SessionPluginAttachment struct {
	Skills []SessionSkill
	Tools  []SessionPluginTool
}

// sessionPluginsContextKey is the unexported context key carrying per-session plugin attachments.
type sessionPluginsContextKey struct{}

// WithSessionPlugins attaches per-session uploaded plugin skills and tools to ctx for turn execution.
func WithSessionPlugins(ctx context.Context, att *SessionPluginAttachment) context.Context {
	// Skip context wrapping when no per-session plugin skills or tools are attached.
	if att == nil || (len(att.Skills) == 0 && len(att.Tools) == 0) {
		return ctx
	}
	return context.WithValue(ctx, sessionPluginsContextKey{}, att)
}

// SessionPluginsFromContext returns the active per-session plugin attachment from ctx, or nil when absent.
func SessionPluginsFromContext(ctx context.Context) *SessionPluginAttachment {
	// Return nil safely when callers pass a nil context.
	if ctx == nil {
		return nil
	}
	att, _ := ctx.Value(sessionPluginsContextKey{}).(*SessionPluginAttachment)
	return att
}
