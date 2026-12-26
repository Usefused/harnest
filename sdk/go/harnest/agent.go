// Managed agent, history compaction, and dynamic skill selector authoring types for Harnest by Fused.
package harnest

import "strings"

// Supported agent conversation history retention modes.
const (
	HistorySession = "session"
	HistoryTurn    = "turn"
	HistoryNone    = "none"
)

// CompactionConfig configures automatic conversation history compaction before hitting token caps.
type CompactionConfig struct {
	Enabled      bool    `json:"enabled"`
	TriggerRatio float64 `json:"triggerRatio"`
}

// SkillSelector configures dynamic progressive-disclosure skill filtering before model calls.
type SkillSelector struct {
	Instructions   string   `json:"instructions,omitempty"`
	TimeoutSeconds int      `json:"timeoutSeconds,omitempty"`
	Fallback       string   `json:"fallback,omitempty"`
	MaxCandidates  int      `json:"maxCandidates,omitempty"`
	Mode           string   `json:"mode,omitempty"`
	MaxSkills      int      `json:"maxSkills,omitempty"`
	Threshold      *float64 `json:"threshold,omitempty"`
}

// DecisionSkillSelector builds a decision-backed skill selector capped at maxSkills per turn.
func DecisionSkillSelector(maxSkills int) *SkillSelector {
	// Match Python DecisionSkillSelector default (3) when caller supplies zero or negative cap.
	if maxSkills <= 0 {
		maxSkills = 3
	}
	return &SkillSelector{
		Mode:      "decision",
		MaxSkills: maxSkills,
	}
}

// KeywordSkillSelector builds a lexical keyword-overlap skill selector capped at maxSkills per turn.
func KeywordSkillSelector(maxSkills int) *SkillSelector {
	// Default non-positive caps to 3 for predictable prompt budgets.
	if maxSkills <= 0 {
		maxSkills = 3
	}
	return &SkillSelector{
		Mode:      "keyword",
		MaxSkills: maxSkills,
	}
}

// WithThreshold sets an optional minimum relevance score in [0, 1] on a SkillSelector.
func (s *SkillSelector) WithThreshold(threshold float64) *SkillSelector {
	// Guard against nil receivers in fluent expressions.
	if s == nil {
		return nil
	}
	s.Threshold = Float64(threshold)
	return s
}

// HookRef selects a registered hook unit and controls its order within a phase.
type HookRef struct {
	Unit  string `json:"unit"`
	Order int    `json:"order,omitempty"`
}

// AgentConfig declares a Harnest agent's identity, instructions, model, tools, skills, and loop bounds.
type AgentConfig struct {
	Name               string
	Description        string
	Instruction        string
	InstructionFile    string
	Model              *Model
	History            string
	InputSchema        map[string]any
	OutputSchema       map[string]any
	OutputKey          string
	Hooks              map[string][]HookRef
	Tools              []*ToolDef
	MCP                []*MCPServer
	Skills             []string
	SkillSelection     *SkillSelector
	Subagents          []*Agent
	Sandboxes          []string
	Permissions        []string
	MaxSteps           int
	MaxTokens          int
	MaxToolConcurrency int
	DoomLoopThreshold  int
	Compaction         *CompactionConfig
	TokenPolicy        *TokenPolicy
	OutputPolicy       *OutputPolicy
}

// Agent represents a compiled Harnest turn-loop agent definition.
type Agent struct {
	cfg AgentConfig
}

// NewAgent constructs an Agent with normalized history and model defaults.
func NewAgent(cfg AgentConfig) *Agent {
	normalized := cfg
	normalized.Name = strings.TrimSpace(cfg.Name)
	// Default conversation history mode to "session" matching Python AgentDefinition.
	if strings.TrimSpace(normalized.History) == "" {
		normalized.History = HistorySession
	}
	// Default to canonical OpenAI environment model when caller omitted an explicit Model.
	if normalized.Model == nil {
		normalized.Model = FromOpenAIEnvironment()
	}
	return &Agent{cfg: normalized}
}

// Name returns the agent's authored identifier.
func (a *Agent) Name() string {
	// Guard against nil receivers.
	if a == nil {
		return ""
	}
	return a.cfg.Name
}

// Config returns the agent's normalized configuration.
func (a *Agent) Config() AgentConfig {
	// Return zero value safely on nil receivers.
	if a == nil {
		return AgentConfig{}
	}
	return a.cfg
}
