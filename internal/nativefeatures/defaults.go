// Package nativefeatures keeps all capabilities available to the CLI and unmodified source builds.
package nativefeatures

// The executable builder replaces this file in a private build with constants
// from the final IR so unreachable code is eliminated before linking.
const (
	NativeOnly      = false
	HTTPUnit        = true
	Graphs          = true
	Skills          = true
	Sandboxes       = true
	RemoteAgents    = true
	Work            = true
	MCP             = true
	SQLite          = true
	Playground      = true
	Live            = true
	A2A             = true
	AGUI            = true
	OpenAPI         = true
	Feedback        = true
	OnlineEval      = true
	ExportTelemetry = true
	Responses       = true
	ChatCompletions = true
	Anthropic       = true
	Gemini          = true

	// Lifecycle features that a project's code turns on.
	Lifecycle         = true
	Memory            = true
	Compaction        = true
	EvalsImprovement  = true
	SkillsImprovement = true
	DecisionModel     = true
)
