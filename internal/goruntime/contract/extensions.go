// File extensions.go defines lifecycle and capability contracts for runtime extensions.
package contract

import "context"

// ExtensionContext carries runtime identity and correlation metadata passed to an extension.
type ExtensionContext struct {
	Name      string         `json:"name"`
	SessionID string         `json:"session_id,omitempty"`
	RunID     string         `json:"run_id,omitempty"`
	Metadata  map[string]any `json:"metadata,omitempty"`
	Principal Principal      `json:"principal,omitempty"`
}

// ExtensionStartContext carries startup configuration and declared capabilities for an extension.
type ExtensionStartContext struct {
	ExtensionContext
	Config       map[string]any `json:"config,omitempty"`
	Capabilities []string       `json:"capabilities,omitempty"`
	WorkDir      string         `json:"work_dir,omitempty"`
}

// ExtensionRuntime manages an extension's start/stop lifecycle and capability queries.
type ExtensionRuntime interface {
	Name() string
	Capabilities() []string
	HasCapability(capability string) bool
	Start(ctx context.Context, startCtx ExtensionStartContext) error
	Stop(ctx context.Context) error
}
