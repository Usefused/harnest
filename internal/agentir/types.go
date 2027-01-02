// Package agentir defines the canonical Harnest agent-ir schema types, loader, and validator.
package agentir

import (
	"bytes"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"os"
	"strings"

	"gopkg.in/yaml.v3"
)

// APIVersion identifies the frozen canonical IR schema version.
const APIVersion = "harnest.dev/ir/v1"

// Document represents a compiled Harnest agent-ir.json artifact.
type Document struct {
	APIVersion   string                     `json:"apiVersion" yaml:"apiVersion"`
	Digest       string                     `json:"digest,omitempty" yaml:"digest,omitempty"`
	Metadata     Metadata                   `json:"metadata" yaml:"metadata"`
	Entrypoint   Entrypoint                 `json:"entrypoint" yaml:"entrypoint"`
	Models       map[string]ModelSpec       `json:"models,omitempty" yaml:"models,omitempty"`
	DataModels   map[string]map[string]any  `json:"dataModels,omitempty" yaml:"dataModels,omitempty"`
	Agents       map[string]AgentSpec       `json:"agents,omitempty" yaml:"agents,omitempty"`
	Graphs       map[string]GraphSpec       `json:"graphs,omitempty" yaml:"graphs,omitempty"`
	Tools        map[string]ToolSpec        `json:"tools,omitempty" yaml:"tools,omitempty"`
	Tasks        map[string]TaskSpec        `json:"tasks,omitempty" yaml:"tasks,omitempty"`
	Crons        map[string]CronSpec        `json:"crons,omitempty" yaml:"crons,omitempty"`
	Hooks        map[string]HookUnitSpec    `json:"hooks,omitempty" yaml:"hooks,omitempty"`
	Sandboxes    map[string]SandboxSpec     `json:"sandboxes,omitempty" yaml:"sandboxes,omitempty"`
	RemoteAgents map[string]RemoteAgentSpec `json:"remoteAgents,omitempty" yaml:"remoteAgents,omitempty"`
	Extensions   map[string]ExtensionSpec   `json:"extensions,omitempty" yaml:"extensions,omitempty"`
	MCPServers   map[string]MCPServerSpec   `json:"mcpServers,omitempty" yaml:"mcpServers,omitempty"`
	Skills       map[string]SkillSpec       `json:"skills,omitempty" yaml:"skills,omitempty"`
	Runtime      RuntimeSpec                `json:"runtime" yaml:"runtime"`

	// unbuiltTasks is true while tasks/ holds Go, Node or WASM files whose names only a build can tell.
	unbuiltTasks bool
}

// Metadata identifies the compiled agent bundle.
type Metadata struct {
	Name        string  `json:"name" yaml:"name"`
	DisplayName *string `json:"displayName,omitempty" yaml:"displayName,omitempty"`
	Description *string `json:"description,omitempty" yaml:"description,omitempty"`
}

// Entrypoint identifies the top-level runnable entity in the IR document.
type Entrypoint struct {
	Kind string `json:"kind" yaml:"kind"`
	ID   string `json:"id" yaml:"id"`
}

// ApprovalSpec preserves both human-readable approval prompts and selective tool policies.
type ApprovalSpec struct {
	Required bool     `json:"required,omitempty" yaml:"required,omitempty"`
	Message  *string  `json:"message,omitempty" yaml:"message,omitempty"`
	Tools    []string `json:"tools,omitempty" yaml:"tools,omitempty"`
	OnDeny   *string  `json:"onDeny,omitempty" yaml:"onDeny,omitempty"`
	// scalar records whether the author wrote a plain string prompt so marshaling stays concise.
	scalar bool
}

// StringApproval returns a pointer to an ApprovalSpec representing a required approval with prompt message.
func StringApproval(msg string) *ApprovalSpec {
	m := msg
	return &ApprovalSpec{Required: true, Message: &m, scalar: true}
}

// PromptMessage returns the configured approval prompt or fallback when unset.
func (a *ApprovalSpec) PromptMessage(fallback string) string {
	// Guard against nil approval specs or blank messages.
	if a == nil || a.Message == nil || strings.TrimSpace(*a.Message) == "" {
		return fallback
	}
	return strings.TrimSpace(*a.Message)
}

// RequiresApproval reports whether this approval spec gates tool invocation.
func (a *ApprovalSpec) RequiresApproval() bool {
	if a == nil {
		return false
	}
	// Legacy scalar strings like "always" or custom prompt text always require approval.
	return a.Required || a.scalar || a.Message != nil
}

// RequiresApprovalForTool reports whether approval applies to the given tool name.
func (a *ApprovalSpec) RequiresApprovalForTool(toolName string) bool {
	if !a.RequiresApproval() {
		return false
	}
	// An empty Tools list applies approval unconditionally to every tool on the target.
	if len(a.Tools) == 0 {
		return true
	}
	for _, candidate := range a.Tools {
		if candidate == toolName {
			return true
		}
	}
	return false
}

// MarshalJSON encodes scalar prompt approvals as strings and policy approvals as objects.
func (a ApprovalSpec) MarshalJSON() ([]byte, error) {
	// Preserve compact string form when no selective tool list or onDeny override is present.
	if a.scalar && a.Message != nil && len(a.Tools) == 0 && a.OnDeny == nil {
		return json.Marshal(*a.Message)
	}
	type plainApproval ApprovalSpec
	return json.Marshal(plainApproval(a))
}

// UnmarshalJSON decodes an approval spec from either a prompt string, null, or policy object.
func (a *ApprovalSpec) UnmarshalJSON(data []byte) error {
	trimmed := bytes.TrimSpace(data)
	if bytes.Equal(trimmed, []byte("null")) {
		*a = ApprovalSpec{}
		return nil
	}
	// Accept scalar prompt strings (matching sdk/protocol options.approval).
	if len(trimmed) > 0 && trimmed[0] == '"' {
		var msg string
		if err := json.Unmarshal(trimmed, &msg); err != nil {
			return err
		}
		*a = *StringApproval(msg)
		return nil
	}
	// Accept both camelCase onDeny and snake_case on_deny alongside canonical fields.
	var raw struct {
		Required    bool     `json:"required,omitempty"`
		Message     *string  `json:"message,omitempty"`
		Tools       []string `json:"tools,omitempty"`
		OnDeny      *string  `json:"onDeny,omitempty"`
		OnDenySnake *string  `json:"on_deny,omitempty"`
	}
	dec := json.NewDecoder(bytes.NewReader(trimmed))
	dec.DisallowUnknownFields()
	if err := dec.Decode(&raw); err != nil {
		return fmt.Errorf("decode approvalSpec: %w", err)
	}
	*a = ApprovalSpec{
		Required: raw.Required,
		Message:  raw.Message,
		Tools:    raw.Tools,
		OnDeny:   coalesceStringPtr(raw.OnDeny, raw.OnDenySnake),
	}
	return nil
}

// UnmarshalYAML decodes an approval spec from either a YAML scalar prompt or mapping object.
func (a *ApprovalSpec) UnmarshalYAML(value *yaml.Node) error {
	// Treat YAML null cleanly as zero value.
	if value.Kind == yaml.ScalarNode && value.Tag == "!!null" {
		*a = ApprovalSpec{}
		return nil
	}
	if value.Kind == yaml.ScalarNode {
		var msg string
		if err := value.Decode(&msg); err != nil {
			return err
		}
		*a = *StringApproval(msg)
		return nil
	}
	// Accept both camelCase onDeny and snake_case on_deny in YAML mappings.
	var raw struct {
		Required    bool     `yaml:"required,omitempty"`
		Message     *string  `yaml:"message,omitempty"`
		Tools       []string `yaml:"tools,omitempty"`
		OnDeny      *string  `yaml:"onDeny,omitempty"`
		OnDenySnake *string  `yaml:"on_deny,omitempty"`
	}
	if err := value.Decode(&raw); err != nil {
		return fmt.Errorf("decode approvalSpec YAML: %w", err)
	}
	*a = ApprovalSpec{
		Required: raw.Required,
		Message:  raw.Message,
		Tools:    raw.Tools,
		OnDeny:   coalesceStringPtr(raw.OnDeny, raw.OnDenySnake),
	}
	return nil
}

// coalesceStringPtr returns the first non-nil string pointer.
func coalesceStringPtr(first, second *string) *string {
	// Prefer the canonical camelCase field when both spellings are present.
	if first != nil {
		return first
	}
	return second
}

// HookRefSpec identifies one ordered lifecycle hook unit reference.
type HookRefSpec struct {
	Unit  string `json:"unit" yaml:"unit"`
	Order int    `json:"order,omitempty" yaml:"order,omitempty"`
}

// HookList accepts either a single hook unit string or an ordered slice of HookRefSpec entries.
type HookList []HookRefSpec

// UnmarshalJSON decodes either a single string unit ref or an array of string/{unit,order} refs.
func (h *HookList) UnmarshalJSON(data []byte) error {
	trimmed := bytes.TrimSpace(data)
	if len(trimmed) == 0 || bytes.Equal(trimmed, []byte("null")) {
		*h = nil
		return nil
	}
	// Accept legacy single-string hook bindings for backwards compatibility.
	if trimmed[0] == '"' {
		var unit string
		if err := json.Unmarshal(trimmed, &unit); err != nil {
			return err
		}
		*h = HookList{{Unit: unit}}
		return nil
	}
	var rawItems []json.RawMessage
	if err := json.Unmarshal(trimmed, &rawItems); err != nil {
		return fmt.Errorf("decode hooks list: %w", err)
	}
	out := make(HookList, 0, len(rawItems))
	for _, item := range rawItems {
		ref, err := decodeHookRefJSON(item)
		if err != nil {
			return err
		}
		out = append(out, ref)
	}
	*h = out
	return nil
}

// decodeHookRefJSON parses one element of a HookList from either a string or {unit, order} object.
func decodeHookRefJSON(raw json.RawMessage) (HookRefSpec, error) {
	trimmed := bytes.TrimSpace(raw)
	if len(trimmed) > 0 && trimmed[0] == '"' {
		var unit string
		if err := json.Unmarshal(trimmed, &unit); err != nil {
			return HookRefSpec{}, err
		}
		return HookRefSpec{Unit: unit}, nil
	}
	var ref HookRefSpec
	dec := json.NewDecoder(bytes.NewReader(trimmed))
	dec.DisallowUnknownFields()
	if err := dec.Decode(&ref); err != nil {
		return HookRefSpec{}, fmt.Errorf("decode hookRef: %w", err)
	}
	return ref, nil
}

// ModelSpec declares a model endpoint and provider protocol using env var references.
type ModelSpec struct {
	Provider        string            `json:"provider" yaml:"provider"`
	Model           string            `json:"model" yaml:"model"`
	ModelEnv        *string           `json:"modelEnv,omitempty" yaml:"modelEnv,omitempty"`
	BaseURL         *string           `json:"baseUrl,omitempty" yaml:"baseUrl,omitempty"`
	BaseURLEnv      *string           `json:"baseUrlEnv,omitempty" yaml:"baseUrlEnv,omitempty"`
	APIKeyEnv       *string           `json:"apiKeyEnv,omitempty" yaml:"apiKeyEnv,omitempty"`
	APIStyle        string            `json:"apiStyle" yaml:"apiStyle"`
	Thinking        *bool             `json:"thinking,omitempty" yaml:"thinking,omitempty"`
	ThinkingEnabled *bool             `json:"thinkingEnabled,omitempty" yaml:"thinkingEnabled,omitempty"`
	ThinkingBudget  *int              `json:"thinkingBudget,omitempty" yaml:"thinkingBudget,omitempty"`
	ReasoningEffort *string           `json:"reasoningEffort,omitempty" yaml:"reasoningEffort,omitempty"`
	PromptCache     *bool             `json:"promptCache,omitempty" yaml:"promptCache,omitempty"`
	HeadersEnv      map[string]string `json:"headersEnv,omitempty" yaml:"headersEnv,omitempty"`
	Generation      *GenerationSpec   `json:"generation,omitempty" yaml:"generation,omitempty"`
	Retry           *RetrySpec        `json:"retry,omitempty" yaml:"retry,omitempty"`
	TLS             *ModelTLSSpec     `json:"tls,omitempty" yaml:"tls,omitempty"`
}

// ModelTLSSpec names the certificate files for a model behind a private network.
// Relative paths start at the project directory.
type ModelTLSSpec struct {
	CAFile   string `json:"caFile,omitempty" yaml:"caFile,omitempty"`
	CertFile string `json:"certFile,omitempty" yaml:"certFile,omitempty"`
	KeyFile  string `json:"keyFile,omitempty" yaml:"keyFile,omitempty"`
}

// EffectiveThinking returns the explicit tri-state thinking setting, preferring ThinkingEnabled over legacy Thinking.
func (m ModelSpec) EffectiveThinking() *bool {
	// Honor ThinkingEnabled when explicitly set so unset, false, and true remain distinguishable.
	if m.ThinkingEnabled != nil {
		v := *m.ThinkingEnabled
		return &v
	}
	// Preserve nil when neither field is configured so downstream providers keep their defaults.
	if m.Thinking == nil {
		return nil
	}
	v := *m.Thinking
	return &v
}

// GenerationSpec holds sampling and token limit defaults for a model.
type GenerationSpec struct {
	Temperature     *float64 `json:"temperature,omitempty" yaml:"temperature,omitempty"`
	MaxOutputTokens *int     `json:"maxOutputTokens,omitempty" yaml:"maxOutputTokens,omitempty"`
	TopP            *float64 `json:"topP,omitempty" yaml:"topP,omitempty"`
}

// RetrySpec configures transient HTTP retry limits for a model endpoint.
type RetrySpec struct {
	MaxAttempts      *int `json:"maxAttempts,omitempty" yaml:"maxAttempts,omitempty"`
	InitialBackoffMs *int `json:"initialBackoffMs,omitempty" yaml:"initialBackoffMs,omitempty"`
}

// InstructionSpec specifies inline or file-backed system instructions.
type InstructionSpec struct {
	Inline *string `json:"inline,omitempty" yaml:"inline,omitempty"`
	File   *string `json:"file,omitempty" yaml:"file,omitempty"`
}

// CompactionSpec configures history compaction before exceeding context limits.
type CompactionSpec struct {
	Enabled      bool    `json:"enabled" yaml:"enabled"`
	TriggerRatio float64 `json:"triggerRatio" yaml:"triggerRatio"`
}

// LoopSpec configures step, token, concurrency, and doom-loop bounds on an agent.
type LoopSpec struct {
	MaxSteps           *int            `json:"maxSteps,omitempty" yaml:"maxSteps,omitempty"`
	MaxTokens          *int            `json:"maxTokens,omitempty" yaml:"maxTokens,omitempty"`
	MaxToolConcurrency *int            `json:"maxToolConcurrency,omitempty" yaml:"maxToolConcurrency,omitempty"`
	DoomLoopThreshold  *int            `json:"doomLoopThreshold,omitempty" yaml:"doomLoopThreshold,omitempty"`
	Compaction         *CompactionSpec `json:"compaction,omitempty" yaml:"compaction,omitempty"`
}

// SkillSelectionSpec configures dynamic skill filtering before model calls.
type SkillSelectionSpec struct {
	Mode           string   `json:"mode,omitempty" yaml:"mode,omitempty"`
	MaxSkills      *int     `json:"maxSkills,omitempty" yaml:"maxSkills,omitempty"`
	Threshold      *float64 `json:"threshold,omitempty" yaml:"threshold,omitempty"`
	Instructions   *string  `json:"instructions,omitempty" yaml:"instructions,omitempty"`
	TimeoutSeconds *int     `json:"timeoutSeconds,omitempty" yaml:"timeoutSeconds,omitempty"`
	Fallback       *string  `json:"fallback,omitempty" yaml:"fallback,omitempty"`
	MaxCandidates  *int     `json:"maxCandidates,omitempty" yaml:"maxCandidates,omitempty"`
}

// TokenPolicySpec constrains per-agent token budgets and overflow handling.
type TokenPolicySpec struct {
	MaxInputTokens       *int    `json:"maxInputTokens,omitempty" yaml:"maxInputTokens,omitempty"`
	MaxOutputTokens      *int    `json:"maxOutputTokens,omitempty" yaml:"maxOutputTokens,omitempty"`
	MaxTotalTokens       *int    `json:"maxTotalTokens,omitempty" yaml:"maxTotalTokens,omitempty"`
	MaxModelCalls        *int    `json:"maxModelCalls,omitempty" yaml:"maxModelCalls,omitempty"`
	ContextWindow        *int    `json:"contextWindow,omitempty" yaml:"contextWindow,omitempty"`
	ReserveOutputTokens  *int    `json:"reserveOutputTokens,omitempty" yaml:"reserveOutputTokens,omitempty"`
	OutputTokenParameter *string `json:"outputTokenParameter,omitempty" yaml:"outputTokenParameter,omitempty"`
	OnExceed             *string `json:"onExceed,omitempty" yaml:"onExceed,omitempty"`
	KeepRecentTurns      *int    `json:"keepRecentTurns,omitempty" yaml:"keepRecentTurns,omitempty"`
	MaxToolResultChars   *int    `json:"maxToolResultChars,omitempty" yaml:"maxToolResultChars,omitempty"`
	DryRun               bool    `json:"dryRun,omitempty" yaml:"dryRun,omitempty"`
	Enabled              *bool   `json:"enabled,omitempty" yaml:"enabled,omitempty"`
	Observe              *bool   `json:"observe,omitempty" yaml:"observe,omitempty"`
	Enforce              *bool   `json:"enforce,omitempty" yaml:"enforce,omitempty"`
}

// OutputPolicySpec controls visibility and persistence of agent execution trace outputs.
type OutputPolicySpec struct {
	ToolActivity            *bool   `json:"toolActivity,omitempty" yaml:"toolActivity,omitempty"`
	SubagentMessages        *bool   `json:"subagentMessages,omitempty" yaml:"subagentMessages,omitempty"`
	Thinking                *bool   `json:"thinking,omitempty" yaml:"thinking,omitempty"`
	DecisionResults         *bool   `json:"decisionResults,omitempty" yaml:"decisionResults,omitempty"`
	AgentMetadata           *bool   `json:"agentMetadata,omitempty" yaml:"agentMetadata,omitempty"`
	AgentMetadataMode       *string `json:"agentMetadataMode,omitempty" yaml:"agentMetadataMode,omitempty"`
	PersistRawAgentMetadata *bool   `json:"persistRawAgentMetadata,omitempty" yaml:"persistRawAgentMetadata,omitempty"`
}

// AgentSpec describes a native Harnest turn-loop agent.
type AgentSpec struct {
	Name           string              `json:"name" yaml:"name"`
	Description    *string             `json:"description,omitempty" yaml:"description,omitempty"`
	Instruction    *InstructionSpec    `json:"instruction,omitempty" yaml:"instruction,omitempty"`
	Model          string              `json:"model" yaml:"model"`
	History        string              `json:"history,omitempty" yaml:"history,omitempty"`
	InputSchema    map[string]any      `json:"inputSchema,omitempty" yaml:"inputSchema,omitempty"`
	OutputSchema   map[string]any      `json:"outputSchema,omitempty" yaml:"outputSchema,omitempty"`
	OutputKey      *string             `json:"outputKey,omitempty" yaml:"outputKey,omitempty"`
	Tools          []string            `json:"tools,omitempty" yaml:"tools,omitempty"`
	MCP            []string            `json:"mcp,omitempty" yaml:"mcp,omitempty"`
	Skills         []string            `json:"skills,omitempty" yaml:"skills,omitempty"`
	Subagents      []string            `json:"subagents,omitempty" yaml:"subagents,omitempty"`
	Sandboxes      []string            `json:"sandboxes,omitempty" yaml:"sandboxes,omitempty"`
	Permissions    []string            `json:"permissions,omitempty" yaml:"permissions,omitempty"`
	SkillSelection *SkillSelectionSpec `json:"skillSelection,omitempty" yaml:"skillSelection,omitempty"`
	Hooks          map[string]HookList `json:"hooks,omitempty" yaml:"hooks,omitempty"`
	Loop           *LoopSpec           `json:"loop,omitempty" yaml:"loop,omitempty"`
	TokenPolicy    *TokenPolicySpec    `json:"tokenPolicy,omitempty" yaml:"tokenPolicy,omitempty"`
	OutputPolicy   *OutputPolicySpec   `json:"outputPolicy,omitempty" yaml:"outputPolicy,omitempty"`
}

// GraphNodeSpec identifies one node inside a compiled Graph.
type GraphNodeSpec struct {
	Kind string  `json:"kind" yaml:"kind"`
	Ref  *string `json:"ref,omitempty" yaml:"ref,omitempty"`
}

// GraphEdgeSpec connects two nodes in a compiled Graph, optionally guarded by a string, bool, int, or tuple route.
type GraphEdgeSpec struct {
	Source     string  `json:"source" yaml:"source"`
	Target     string  `json:"target" yaml:"target"`
	Route      *string `json:"route,omitempty" yaml:"route,omitempty"`
	RouteValue any     `json:"-" yaml:"-"`
}

// MarshalJSON preserves string Route values and emits non-string RouteValue verbatim when present.
func (e GraphEdgeSpec) MarshalJSON() ([]byte, error) {
	// Emit typed route values directly when decoded from bool, numeric, or array routes.
	if e.RouteValue != nil {
		return json.Marshal(struct {
			Source string `json:"source"`
			Target string `json:"target"`
			Route  any    `json:"route,omitempty"`
		}{Source: e.Source, Target: e.Target, Route: e.RouteValue})
	}
	return json.Marshal(struct {
		Source string  `json:"source"`
		Target string  `json:"target"`
		Route  *string `json:"route,omitempty"`
	}{Source: e.Source, Target: e.Target, Route: e.Route})
}

// UnmarshalJSON decodes a GraphEdgeSpec allowing string, bool, numeric, or array route values.
func (e *GraphEdgeSpec) UnmarshalJSON(data []byte) error {
	var raw struct {
		Source string          `json:"source"`
		Target string          `json:"target"`
		Route  json.RawMessage `json:"route,omitempty"`
	}
	if err := json.Unmarshal(data, &raw); err != nil {
		return fmt.Errorf("decode graphEdgeSpec: %w", err)
	}
	e.Source = raw.Source
	e.Target = raw.Target
	e.Route = nil
	e.RouteValue = nil
	trimmed := bytes.TrimSpace(raw.Route)
	// Leave route unset when omitted or explicitly null.
	if len(trimmed) == 0 || bytes.Equal(trimmed, []byte("null")) {
		return nil
	}
	var val any
	if err := json.Unmarshal(trimmed, &val); err != nil {
		return fmt.Errorf("decode graphEdgeSpec route: %w", err)
	}
	assignEdgeRoute(e, val)
	return nil
}

// assignEdgeRoute populates Route (for strings) and RouteValue (for canonical matching) on e.
func assignEdgeRoute(e *GraphEdgeSpec, val any) {
	// Keep Route populated for string labels so existing callers continue reading *e.Route.
	if s, ok := val.(string); ok {
		cp := s
		e.Route = &cp
		e.RouteValue = s
		return
	}
	e.RouteValue = val
	formatted := formatCanonicalRouteValue(val)
	e.Route = &formatted
}

// MatchRoute reports whether actual satisfies this edge's route guard (always true for unconditional edges).
func (e GraphEdgeSpec) MatchRoute(actual any) bool {
	expected := e.expectedRoute()
	// Unconditional edges match regardless of node output route.
	if expected == nil {
		return true
	}
	if actual == nil {
		return false
	}
	return canonicalRouteEqual(expected, actual)
}

// expectedRoute returns RouteValue when populated, falling back to string Route pointer.
func (e GraphEdgeSpec) expectedRoute() any {
	// Prefer preserved typed RouteValue over stringified Route.
	if e.RouteValue != nil {
		return e.RouteValue
	}
	if e.Route != nil {
		return *e.Route
	}
	return nil
}

// canonicalRouteEqual compares route values across string, bool, numeric, and slice/tuple forms.
func canonicalRouteEqual(expected, actual any) bool {
	if eb, ok := expected.(bool); ok {
		ab, aok := actual.(bool)
		return aok && eb == ab
	}
	if en, ok := toRouteFloat(expected); ok {
		an, aok := toRouteFloat(actual)
		return aok && en == an
	}
	if es, ok := toRouteSlice(expected); ok {
		as, aok := toRouteSlice(actual)
		return aok && routeSlicesEqual(es, as)
	}
	return fmt.Sprint(expected) == fmt.Sprint(actual)
}

// routeSlicesEqual compares two normalized route tuples element-by-element.
func routeSlicesEqual(a, b []any) bool {
	if len(a) != len(b) {
		return false
	}
	for i := range a {
		if !canonicalRouteEqual(a[i], b[i]) {
			return false
		}
	}
	return true
}

// toRouteFloat converts Go integer or floating-point route labels to float64 without matching booleans.
func toRouteFloat(v any) (float64, bool) {
	switch n := v.(type) {
	case int:
		return float64(n), true
	case int64:
		return float64(n), true
	case int32:
		return float64(n), true
	case uint:
		return float64(n), true
	case uint64:
		return float64(n), true
	case float64:
		return n, true
	case float32:
		return float64(n), true
	default:
		return 0, false
	}
}

// toRouteSlice normalizes []any and []string route tuples into []any for element comparison.
func toRouteSlice(v any) ([]any, bool) {
	switch s := v.(type) {
	case []any:
		return s, true
	case []string:
		out := make([]any, len(s))
		for i, item := range s {
			out[i] = item
		}
		return out, true
	default:
		return nil, false
	}
}

// formatCanonicalRouteValue converts a typed route value into a compact string representation.
func formatCanonicalRouteValue(val any) string {
	// Encode slices as JSON arrays so string representations stay unambiguous.
	if _, ok := toRouteSlice(val); ok {
		if b, err := json.Marshal(val); err == nil {
			return string(b)
		}
	}
	return fmt.Sprint(val)
}

// GraphSpec describes a deterministic graph workflow.
type GraphSpec struct {
	Name           string                   `json:"name" yaml:"name"`
	Description    *string                  `json:"description,omitempty" yaml:"description,omitempty"`
	MaxConcurrency *int                     `json:"maxConcurrency,omitempty" yaml:"maxConcurrency,omitempty"`
	OutputSchema   map[string]any           `json:"outputSchema,omitempty" yaml:"outputSchema,omitempty"`
	Nodes          map[string]GraphNodeSpec `json:"nodes" yaml:"nodes"`
	Edges          []GraphEdgeSpec          `json:"edges" yaml:"edges"`
}

// ToolRuntimeSpec identifies where a tool, task, cron, or hook unit executes.
type ToolRuntimeSpec struct {
	Kind       string   `json:"kind" yaml:"kind"`
	Module     *string  `json:"module,omitempty" yaml:"module,omitempty"`
	Symbol     *string  `json:"symbol,omitempty" yaml:"symbol,omitempty"`
	Entrypoint *string  `json:"entrypoint,omitempty" yaml:"entrypoint,omitempty"`
	Command    []string `json:"command,omitempty" yaml:"command,omitempty"`
}

// ToolOptionsSpec declares safety, approval, durability, and timeout behavior for a tool.
type ToolOptionsSpec struct {
	Approval                 *ApprovalSpec `json:"approval,omitempty" yaml:"approval,omitempty"`
	OnDeny                   *string       `json:"onDeny,omitempty" yaml:"onDeny,omitempty"`
	Permission               *string       `json:"permission,omitempty" yaml:"permission,omitempty"`
	PrivateInput             bool          `json:"privateInput,omitempty" yaml:"privateInput,omitempty"`
	PrivateInputResponse     *string       `json:"privateInputResponse,omitempty" yaml:"privateInputResponse,omitempty"`
	Durable                  bool          `json:"durable,omitempty" yaml:"durable,omitempty"`
	TimeoutSeconds           *int          `json:"timeoutSeconds,omitempty" yaml:"timeoutSeconds,omitempty"`
	ApprovalTimeoutSeconds   *int          `json:"approvalTimeoutSeconds,omitempty" yaml:"approvalTimeoutSeconds,omitempty"`
	ClientToolTimeoutSeconds *int          `json:"clientToolTimeoutSeconds,omitempty" yaml:"clientToolTimeoutSeconds,omitempty"`
	ClientTool               bool          `json:"clientTool,omitempty" yaml:"clientTool,omitempty"`
}

// ToolSpec describes a callable tool and its runtime binding.
type ToolSpec struct {
	Name         string           `json:"name" yaml:"name"`
	Description  *string          `json:"description,omitempty" yaml:"description,omitempty"`
	InputSchema  map[string]any   `json:"inputSchema,omitempty" yaml:"inputSchema,omitempty"`
	OutputSchema map[string]any   `json:"outputSchema,omitempty" yaml:"outputSchema,omitempty"`
	Runtime      ToolRuntimeSpec  `json:"runtime" yaml:"runtime"`
	Options      *ToolOptionsSpec `json:"options,omitempty" yaml:"options,omitempty"`
}

// TaskSpec describes a queued background task unit.
type TaskSpec struct {
	Name           string          `json:"name" yaml:"name"`
	Description    *string         `json:"description,omitempty" yaml:"description,omitempty"`
	InputSchema    map[string]any  `json:"inputSchema,omitempty" yaml:"inputSchema,omitempty"`
	Runtime        ToolRuntimeSpec `json:"runtime" yaml:"runtime"`
	Queue          string          `json:"queue,omitempty" yaml:"queue,omitempty"`
	MaxRetries     *int            `json:"maxRetries,omitempty" yaml:"maxRetries,omitempty"`
	Durable        bool            `json:"durable,omitempty" yaml:"durable,omitempty"`
	TimeoutSeconds *int            `json:"timeoutSeconds,omitempty" yaml:"timeoutSeconds,omitempty"`
}

// CronSpec declares a fixed UTC schedule or an explicit target for agent-created schedules.
type CronSpec struct {
	Name           string           `json:"name" yaml:"name"`
	Description    *string          `json:"description,omitempty" yaml:"description,omitempty"`
	Schedule       string           `json:"schedule,omitempty" yaml:"schedule,omitempty"`
	Dynamic        bool             `json:"dynamic,omitempty" yaml:"dynamic,omitempty"`
	AgentManaged   bool             `json:"agentManaged,omitempty" yaml:"agentManaged,omitempty"`
	AgentTurn      bool             `json:"agentTurn,omitempty" yaml:"agentTurn,omitempty"`
	Task           *string          `json:"task,omitempty" yaml:"task,omitempty"`
	Runtime        *ToolRuntimeSpec `json:"runtime,omitempty" yaml:"runtime,omitempty"`
	Queue          string           `json:"queue,omitempty" yaml:"queue,omitempty"`
	MaxRetries     *int             `json:"maxRetries,omitempty" yaml:"maxRetries,omitempty"`
	Durable        bool             `json:"durable,omitempty" yaml:"durable,omitempty"`
	TimeoutSeconds *int             `json:"timeoutSeconds,omitempty" yaml:"timeoutSeconds,omitempty"`
}

// HookUnitSpec describes a private lifecycle hook unit invoked by the runtime.
type HookUnitSpec struct {
	Name           string          `json:"name" yaml:"name"`
	Description    *string         `json:"description,omitempty" yaml:"description,omitempty"`
	Runtime        ToolRuntimeSpec `json:"runtime" yaml:"runtime"`
	TimeoutSeconds *int            `json:"timeoutSeconds,omitempty" yaml:"timeoutSeconds,omitempty"`
}

// SandboxBudgetSpec constrains CPU, memory, PID, and scratch usage inside a sandbox.
type SandboxBudgetSpec struct {
	CPU          *float64 `json:"cpu,omitempty" yaml:"cpu,omitempty"`
	MemoryBytes  *int64   `json:"memoryBytes,omitempty" yaml:"memoryBytes,omitempty"`
	PIDs         *int     `json:"pids,omitempty" yaml:"pids,omitempty"`
	ScratchBytes *int64   `json:"scratchBytes,omitempty" yaml:"scratchBytes,omitempty"`
}

// SandboxNetworkPolicySpec represents sandbox network egress as a legacy mode string or structured policy.
type SandboxNetworkPolicySpec struct {
	Mode                 string   `json:"mode,omitempty" yaml:"mode,omitempty"`
	AllowedHosts         []string `json:"allowedHosts,omitempty" yaml:"allowedHosts,omitempty"`
	AllowedPorts         []int    `json:"allowedPorts,omitempty" yaml:"allowedPorts,omitempty"`
	BlockPrivateNetworks *bool    `json:"blockPrivateNetworks,omitempty" yaml:"blockPrivateNetworks,omitempty"`
	// scalar records string-authored policies so round-trip marshaling preserves the compact form.
	scalar bool
}

// isCompact reports whether this network policy carries only a scalar mode string.
func (p SandboxNetworkPolicySpec) isCompact() bool {
	return p.scalar && len(p.AllowedHosts) == 0 && len(p.AllowedPorts) == 0 && p.BlockPrivateNetworks == nil
}

// MarshalJSON encodes scalar mode policies as strings and structured policies as JSON objects.
func (p SandboxNetworkPolicySpec) MarshalJSON() ([]byte, error) {
	// Keep legacy string policies concise when no structured allowlist fields are set.
	if p.isCompact() {
		return json.Marshal(p.Mode)
	}
	type plainNetworkPolicy SandboxNetworkPolicySpec
	return json.Marshal(plainNetworkPolicy(p))
}

// UnmarshalJSON decodes a sandbox network policy from null, a legacy mode string, or a structured object.
func (p *SandboxNetworkPolicySpec) UnmarshalJSON(data []byte) error {
	trimmed := bytes.TrimSpace(data)
	// Reset to zero value when JSON explicitly encodes null.
	if bytes.Equal(trimmed, []byte("null")) {
		*p = SandboxNetworkPolicySpec{}
		return nil
	}
	// Accept legacy scalar mode strings such as "none" or "restricted".
	if len(trimmed) > 0 && trimmed[0] == '"' {
		var mode string
		if err := json.Unmarshal(trimmed, &mode); err != nil {
			return err
		}
		*p = SandboxNetworkPolicySpec{Mode: mode, scalar: true}
		return nil
	}
	return decodeNetworkPolicyObjectJSON(trimmed, p)
}

// decodeNetworkPolicyObjectJSON strictly decodes a structured SandboxNetworkPolicySpec JSON object.
func decodeNetworkPolicyObjectJSON(trimmed []byte, dst *SandboxNetworkPolicySpec) error {
	type plainNetworkPolicy SandboxNetworkPolicySpec
	var raw plainNetworkPolicy
	dec := json.NewDecoder(bytes.NewReader(trimmed))
	dec.DisallowUnknownFields()
	// Reject unrecognized keys in structured network policy objects.
	if err := dec.Decode(&raw); err != nil {
		return fmt.Errorf("decode sandbox network policy: %w", err)
	}
	*dst = SandboxNetworkPolicySpec(raw)
	return nil
}

// UnmarshalYAML decodes a sandbox network policy from YAML null, a scalar mode string, or a mapping.
func (p *SandboxNetworkPolicySpec) UnmarshalYAML(value *yaml.Node) error {
	// Treat YAML null cleanly as zero value.
	if value.Kind == yaml.ScalarNode && value.Tag == "!!null" {
		*p = SandboxNetworkPolicySpec{}
		return nil
	}
	// Accept legacy scalar mode strings directly in YAML.
	if value.Kind == yaml.ScalarNode {
		var mode string
		if err := value.Decode(&mode); err != nil {
			return err
		}
		*p = SandboxNetworkPolicySpec{Mode: mode, scalar: true}
		return nil
	}
	type plainNetworkPolicy SandboxNetworkPolicySpec
	var raw plainNetworkPolicy
	if err := value.Decode(&raw); err != nil {
		return fmt.Errorf("decode sandbox network policy YAML: %w", err)
	}
	*p = SandboxNetworkPolicySpec(raw)
	return nil
}

// SandboxSpec declares an isolated execution sandbox profile.
type SandboxSpec struct {
	Name           string                    `json:"name" yaml:"name"`
	Provider       string                    `json:"provider" yaml:"provider"`
	Language       *string                   `json:"language,omitempty" yaml:"language,omitempty"`
	Image          *string                   `json:"image,omitempty" yaml:"image,omitempty"`
	NetworkPolicy  *string                   `json:"networkPolicy,omitempty" yaml:"networkPolicy,omitempty"`
	Network        *SandboxNetworkPolicySpec `json:"network,omitempty" yaml:"network,omitempty"`
	TimeoutSeconds *int                      `json:"timeoutSeconds,omitempty" yaml:"timeoutSeconds,omitempty"`
	MaxOutputBytes *int64                    `json:"maxOutputBytes,omitempty" yaml:"maxOutputBytes,omitempty"`
	Budget         *SandboxBudgetSpec        `json:"budget,omitempty" yaml:"budget,omitempty"`
}

// EffectiveNetworkMode returns the configured sandbox network mode from Network or legacy NetworkPolicy.
func (s SandboxSpec) EffectiveNetworkMode() string {
	// Prefer the structured Network field when its mode is explicitly populated.
	if s.Network != nil && strings.TrimSpace(s.Network.Mode) != "" {
		return strings.TrimSpace(s.Network.Mode)
	}
	// Fall back to legacy string NetworkPolicy for backward compatibility.
	if s.NetworkPolicy != nil {
		return strings.TrimSpace(*s.NetworkPolicy)
	}
	return ""
}

// RemoteAgentSpec declares a remote A2A agent callable as a subagent or graph node.
type RemoteAgentSpec struct {
	Name           string            `json:"name" yaml:"name"`
	Description    *string           `json:"description,omitempty" yaml:"description,omitempty"`
	URL            string            `json:"url" yaml:"url"`
	AgentCardURL   *string           `json:"agentCardUrl,omitempty" yaml:"agentCardUrl,omitempty"`
	HeadersEnv     map[string]string `json:"headersEnv,omitempty" yaml:"headersEnv,omitempty"`
	TimeoutSeconds *int              `json:"timeoutSeconds,omitempty" yaml:"timeoutSeconds,omitempty"`
	AllowInsecure  bool              `json:"allowInsecure,omitempty" yaml:"allowInsecure,omitempty"`
	AllowedHosts   []string          `json:"allowedHosts,omitempty" yaml:"allowedHosts,omitempty"`
	SecurityScheme *string           `json:"securityScheme,omitempty" yaml:"securityScheme,omitempty"`
}

// ExtensionSpec describes a discovered Harnest extension package under extensions/.
type ExtensionSpec struct {
	Name         string              `json:"name" yaml:"name"`
	Version      string              `json:"version" yaml:"version"`
	Path         string              `json:"path" yaml:"path"`
	Language     string              `json:"language,omitempty" yaml:"language,omitempty"`
	Entrypoint   string              `json:"entrypoint,omitempty" yaml:"entrypoint,omitempty"`
	Digest       string              `json:"digest,omitempty" yaml:"digest,omitempty"`
	Requires     []string            `json:"requires,omitempty" yaml:"requires,omitempty"`
	Capabilities []string            `json:"capabilities,omitempty" yaml:"capabilities,omitempty"`
	Contributes  map[string][]string `json:"contributes,omitempty" yaml:"contributes,omitempty"`
}

// MCPOAuthSpec configures user-scoped OAuth 2.1 authorization-code + PKCE access for a remote MCP server.
type MCPOAuthSpec struct {
	Enabled          *bool    `json:"enabled,omitempty" yaml:"enabled,omitempty"`
	Scopes           []string `json:"scopes,omitempty" yaml:"scopes,omitempty"`
	ClientID         *string  `json:"clientId,omitempty" yaml:"clientId,omitempty"`
	ClientSecretEnv  *string  `json:"clientSecretEnv,omitempty" yaml:"clientSecretEnv,omitempty"`
	AuthorizationURL *string  `json:"authorizationUrl,omitempty" yaml:"authorizationUrl,omitempty"`
	TokenURL         *string  `json:"tokenUrl,omitempty" yaml:"tokenUrl,omitempty"`
	RegistrationURL  *string  `json:"registrationUrl,omitempty" yaml:"registrationUrl,omitempty"`
	RedirectURL      *string  `json:"redirectUrl,omitempty" yaml:"redirectUrl,omitempty"`
	Resource         *string  `json:"resource,omitempty" yaml:"resource,omitempty"`
}

// IsEnabled reports whether OAuth 2.1 user authorization is active for this MCP server.
func (o *MCPOAuthSpec) IsEnabled() bool {
	// Treat a nil oauth block as disabled so existing servers remain unaffected.
	if o == nil {
		return false
	}
	// Honor an explicit enabled flag when authors write enabled: true or enabled: false.
	if o.Enabled != nil {
		return *o.Enabled
	}
	// A present oauth block (e.g. oauth: {} or oauth: { scopes: [...] }) implicitly enables OAuth.
	return true
}

// MCPServerSpec declares an MCP server connection, policy, and capability flags.
type MCPServerSpec struct {
	Transport             string            `json:"transport" yaml:"transport"`
	URL                   *string           `json:"url,omitempty" yaml:"url,omitempty"`
	Command               []string          `json:"command,omitempty" yaml:"command,omitempty"`
	Cwd                   *string           `json:"cwd,omitempty" yaml:"cwd,omitempty"`
	Env                   map[string]string `json:"env,omitempty" yaml:"env,omitempty"`
	Headers               map[string]string `json:"headers,omitempty" yaml:"headers,omitempty"`
	HeadersEnv            map[string]string `json:"headersEnv,omitempty" yaml:"headersEnv,omitempty"`
	Prefix                *string           `json:"prefix,omitempty" yaml:"prefix,omitempty"`
	AllowTools            []string          `json:"allowTools,omitempty" yaml:"allowTools,omitempty"`
	DenyTools             []string          `json:"denyTools,omitempty" yaml:"denyTools,omitempty"`
	TimeoutSeconds        *int              `json:"timeoutSeconds,omitempty" yaml:"timeoutSeconds,omitempty"`
	SSEReadTimeoutSeconds *int              `json:"sseReadTimeoutSeconds,omitempty" yaml:"sseReadTimeoutSeconds,omitempty"`
	Approval              *ApprovalSpec     `json:"approval,omitempty" yaml:"approval,omitempty"`
	Permission            *string           `json:"permission,omitempty" yaml:"permission,omitempty"`
	ToolPermissions       map[string]string `json:"toolPermissions,omitempty" yaml:"toolPermissions,omitempty"`
	Resources             bool              `json:"resources,omitempty" yaml:"resources,omitempty"`
	ResourcesAllow        []string          `json:"resourcesAllow,omitempty" yaml:"resourcesAllow,omitempty"`
	Prompts               bool              `json:"prompts,omitempty" yaml:"prompts,omitempty"`
	PromptsAllow          []string          `json:"promptsAllow,omitempty" yaml:"promptsAllow,omitempty"`
	Subscriptions         []string          `json:"subscriptions,omitempty" yaml:"subscriptions,omitempty"`
	OpenAPISpec           *string           `json:"openApiSpec,omitempty" yaml:"openApiSpec,omitempty"`
	MaxContentBytes       *int64            `json:"maxContentBytes,omitempty" yaml:"maxContentBytes,omitempty"`
	OAuth                 *MCPOAuthSpec     `json:"oauth,omitempty" yaml:"oauth,omitempty"`
}

// MarshalJSON preserves explicit empty resourcesAllow/promptsAllow slices as [] while omitting nil slices.
func (s MCPServerSpec) MarshalJSON() ([]byte, error) {
	type alias MCPServerSpec
	aux := struct {
		alias
		ResourcesAllow *[]string `json:"resourcesAllow,omitempty"`
		PromptsAllow   *[]string `json:"promptsAllow,omitempty"`
	}{alias: alias(s)}
	// Keep non-nil empty resource allowlists in JSON so compiled IR never fails open to allow-all.
	if s.ResourcesAllow != nil {
		v := s.ResourcesAllow
		aux.ResourcesAllow = &v
	}
	// Keep non-nil empty prompt allowlists in JSON so compiled IR never fails open to allow-all.
	if s.PromptsAllow != nil {
		v := s.PromptsAllow
		aux.PromptsAllow = &v
	}
	return json.Marshal(aux)
}

// SkillSpec points to a progressive-disclosure skill markdown bundle.
type SkillSpec struct {
	Name        string   `json:"name" yaml:"name"`
	Description string   `json:"description" yaml:"description"`
	Path        string   `json:"path" yaml:"path"`
	Resources   []string `json:"resources,omitempty" yaml:"resources,omitempty"`
}

// TLSRuntimeSpec configures server TLS and optional mTLS client verification.
type TLSRuntimeSpec struct {
	CertFile   string  `json:"certFile" yaml:"certFile"`
	KeyFile    string  `json:"keyFile" yaml:"keyFile"`
	CACerts    *string `json:"caCerts,omitempty" yaml:"caCerts,omitempty"`
	ClientAuth string  `json:"clientAuth,omitempty" yaml:"clientAuth,omitempty"`
}

// ServerTLSSpec aliases TLSRuntimeSpec so callers may use either canonical name.
type ServerTLSSpec = TLSRuntimeSpec

// CORSSpec configures Cross-Origin Resource Sharing headers on the Go HTTP server.
type CORSSpec struct {
	AllowedOrigins   []string `json:"allowedOrigins,omitempty" yaml:"allowedOrigins,omitempty"`
	AllowedMethods   []string `json:"allowedMethods,omitempty" yaml:"allowedMethods,omitempty"`
	AllowedHeaders   []string `json:"allowedHeaders,omitempty" yaml:"allowedHeaders,omitempty"`
	AllowCredentials bool     `json:"allowCredentials,omitempty" yaml:"allowCredentials,omitempty"`
	MaxAgeSeconds    *int     `json:"maxAgeSeconds,omitempty" yaml:"maxAgeSeconds,omitempty"`
}

// ServerRuntimeSpec configures which HTTP protocol surfaces and limits the Go server enforces.
type ServerRuntimeSpec struct {
	A2A                    bool           `json:"a2a,omitempty" yaml:"a2a,omitempty"`
	AGUI                   bool           `json:"agui,omitempty" yaml:"agui,omitempty"`
	Live                   bool           `json:"live,omitempty" yaml:"live,omitempty"`
	OpenAPI                bool           `json:"openapi,omitempty" yaml:"openapi,omitempty"`
	Playground             bool           `json:"playground,omitempty" yaml:"playground,omitempty"`
	FrameworkServer        bool           `json:"frameworkServer,omitempty" yaml:"frameworkServer,omitempty"`
	Host                   *string        `json:"host,omitempty" yaml:"host,omitempty"`
	Port                   *int           `json:"port,omitempty" yaml:"port,omitempty"`
	AllowRemote            bool           `json:"allowRemote,omitempty" yaml:"allowRemote,omitempty"`
	MaxRequestBytes        *int64         `json:"maxRequestBytes,omitempty" yaml:"maxRequestBytes,omitempty"`
	MaxConcurrentRequests  *int           `json:"maxConcurrentRequests,omitempty" yaml:"maxConcurrentRequests,omitempty"`
	RequestTimeoutSeconds  *float64       `json:"requestTimeoutSeconds,omitempty" yaml:"requestTimeoutSeconds,omitempty"`
	AgentPrincipal         *string        `json:"agentPrincipal,omitempty" yaml:"agentPrincipal,omitempty"`
	Feedback               bool           `json:"feedback,omitempty" yaml:"feedback,omitempty"`
	OnlineEval             bool           `json:"onlineEval,omitempty" yaml:"onlineEval,omitempty"`
	ProtectedStatePrefixes []string       `json:"protectedStatePrefixes,omitempty" yaml:"protectedStatePrefixes,omitempty"`
	TLS                    *ServerTLSSpec `json:"tls,omitempty" yaml:"tls,omitempty"`
	CORS                   *CORSSpec      `json:"cors,omitempty" yaml:"cors,omitempty"`
}

// StorageBackendSpec configures one storage category using env var or path references.
type StorageBackendSpec struct {
	Kind   string  `json:"kind" yaml:"kind"`
	URLEnv *string `json:"urlEnv,omitempty" yaml:"urlEnv,omitempty"`
	Path   *string `json:"path,omitempty" yaml:"path,omitempty"`
}

// StorageRuntimeSpec configures session, durability, asset, memory, feedback, evals, skills, and custom storage backends.
type StorageRuntimeSpec struct {
	Sessions   *StorageBackendSpec `json:"sessions,omitempty" yaml:"sessions,omitempty"`
	Durability *StorageBackendSpec `json:"durability,omitempty" yaml:"durability,omitempty"`
	Assets     *StorageBackendSpec `json:"assets,omitempty" yaml:"assets,omitempty"`
	Memory     *StorageBackendSpec `json:"memory,omitempty" yaml:"memory,omitempty"`
	Feedback   *StorageBackendSpec `json:"feedback,omitempty" yaml:"feedback,omitempty"`
	Evals      *StorageBackendSpec `json:"evals,omitempty" yaml:"evals,omitempty"`
	// Skills holds learned skills. Without it they are kept in the sessions' database.
	Skills *StorageBackendSpec `json:"skills,omitempty" yaml:"skills,omitempty"`
	// MCPOAuth holds per-user MCP OAuth 2.1 tokens and pending PKCE flows. Without it they share the sessions' database.
	MCPOAuth *StorageBackendSpec           `json:"mcpOAuth,omitempty" yaml:"mcpOAuth,omitempty"`
	Custom   map[string]StorageBackendSpec `json:"custom,omitempty" yaml:"custom,omitempty"`
}

// PythonRuntimeSpec captures whether Python units or external loops are needed at runtime.
type PythonRuntimeSpec struct {
	Required  bool    `json:"required" yaml:"required"`
	Version   *string `json:"version,omitempty" yaml:"version,omitempty"`
	Packaging string  `json:"packaging" yaml:"packaging"`
}

// TelemetryRuntimeSpec controls opt-in OpenTelemetry export.
type TelemetryRuntimeSpec struct {
	Enabled     bool    `json:"enabled,omitempty" yaml:"enabled,omitempty"`
	EndpointEnv *string `json:"endpointEnv,omitempty" yaml:"endpointEnv,omitempty"`
}

// PermissionsSpec records network and filesystem bounds from config.yaml spec.permissions.
type PermissionsSpec struct {
	NetworkOutbound     []string `json:"networkOutbound,omitempty" yaml:"networkOutbound,omitempty"`
	FilesystemReadOnly  []string `json:"filesystemReadOnly,omitempty" yaml:"filesystemReadOnly,omitempty"`
	FilesystemReadWrite []string `json:"filesystemReadWrite,omitempty" yaml:"filesystemReadWrite,omitempty"`
}

// SecretBindingSpec maps an environment variable name to an opaque secretRef handle.
type SecretBindingSpec struct {
	EnvironmentVariable string `json:"environmentVariable" yaml:"environmentVariable"`
	SecretRef           string `json:"secretRef" yaml:"secretRef"`
}

// AuthRuntimeSpec configures built-in authentication for the Go HTTP server.
type AuthRuntimeSpec struct {
	Mode           string            `json:"mode,omitempty" yaml:"mode,omitempty"`
	TokenEnv       *string           `json:"tokenEnv,omitempty" yaml:"tokenEnv,omitempty"`
	HeaderName     *string           `json:"headerName,omitempty" yaml:"headerName,omitempty"`
	JWKSURLEnv     *string           `json:"jwksUrlEnv,omitempty" yaml:"jwksUrlEnv,omitempty"`
	RequiredClaims map[string]string `json:"requiredClaims,omitempty" yaml:"requiredClaims,omitempty"`
	RequirePQ      bool              `json:"requirePQ,omitempty" yaml:"requirePQ,omitempty"`
}

// DecisionTemplate declares a reusable question with turn-specific input supplied by the caller.
type DecisionTemplate struct {
	Kind      string   `json:"kind" yaml:"kind"`
	Prompt    string   `json:"prompt" yaml:"prompt"`
	Choices   []string `json:"choices,omitempty" yaml:"choices,omitempty"`
	MinScore  *float64 `json:"min_score,omitempty" yaml:"min_score,omitempty"`
	MaxScore  *float64 `json:"max_score,omitempty" yaml:"max_score,omitempty"`
	Threshold *float64 `json:"threshold,omitempty" yaml:"threshold,omitempty"`
}

// RuntimeSpec holds runtime-wide server, storage, Python packaging, telemetry, security, and card settings.
type RuntimeSpec struct {
	Decisions          map[string]DecisionTemplate `json:"decisions,omitempty" yaml:"decisions,omitempty"`
	OutputPolicy       *OutputPolicySpec           `json:"outputPolicy,omitempty" yaml:"outputPolicy,omitempty"`
	FeedbackConfig     *FeedbackSpec               `json:"feedbackConfig,omitempty" yaml:"feedbackConfig,omitempty"`
	ProtectedStateKeys []string                    `json:"protectedStateKeys,omitempty" yaml:"protectedStateKeys,omitempty"`
	Bindings           map[string]BindingSpec      `json:"bindings,omitempty" yaml:"bindings,omitempty"`
	Server             ServerRuntimeSpec           `json:"server" yaml:"server"`
	Storage            StorageRuntimeSpec          `json:"storage" yaml:"storage"`
	Python             PythonRuntimeSpec           `json:"python" yaml:"python"`
	Telemetry          TelemetryRuntimeSpec        `json:"telemetry" yaml:"telemetry"`
	Permissions        *PermissionsSpec            `json:"permissions,omitempty" yaml:"permissions,omitempty"`
	Secrets            []SecretBindingSpec         `json:"secrets,omitempty" yaml:"secrets,omitempty"`
	Auth               *AuthRuntimeSpec            `json:"auth,omitempty" yaml:"auth,omitempty"`
	Rules              *RulesSpec                  `json:"rules,omitempty" yaml:"rules,omitempty"`
	Hooks              map[string]HookList         `json:"hooks,omitempty" yaml:"hooks,omitempty"`
	AgentCard          map[string]any              `json:"agentCard,omitempty" yaml:"agentCard,omitempty"`
	ModelRoles         *ModelRolesSpec             `json:"modelRoles,omitempty" yaml:"modelRoles,omitempty"`
	Features           map[string]FeatureSpec      `json:"features,omitempty" yaml:"features,omitempty"`
}

// FeedbackSpec configures application-wide feedback in portable SDK manifests.
type FeedbackSpec struct {
	Enabled       bool           `json:"enabled" yaml:"enabled"`
	TTLSeconds    float64        `json:"ttlSeconds,omitempty" yaml:"ttlSeconds,omitempty"`
	Playground    *bool          `json:"playground,omitempty" yaml:"playground,omitempty"`
	Store         string         `json:"store,omitempty" yaml:"store,omitempty"`
	RetentionDays int            `json:"retentionDays,omitempty" yaml:"retentionDays,omitempty"`
	Prompt        string         `json:"prompt,omitempty" yaml:"prompt,omitempty"`
	Form          map[string]any `json:"form,omitempty" yaml:"form,omitempty"`
}

// DecodeApp reads an SDK description before folder units and packaging have been resolved.
func DecodeApp(raw []byte, capabilities any) (*Document, error) {
	var envelope struct {
		Document
		Capabilities json.RawMessage `json:"capabilities"`
	}
	decoder := json.NewDecoder(bytes.NewReader(raw))
	decoder.DisallowUnknownFields()
	// Reject future settings instead of running a less constrained agent.
	if err := decoder.Decode(&envelope); err != nil {
		return nil, fmt.Errorf("decode app IR fields: %w", err)
	}
	// An SDK must supply exactly one document.
	if err := rejectTrailingJSON(decoder); err != nil {
		return nil, err
	}
	// A missing version is permitted for partial lifecycle overlays.
	if version := envelope.APIVersion; version != "" && version != APIVersion {
		return nil, fmt.Errorf("unsupported app IR version %q", version)
	}
	// The capabilities envelope accompanies the IR and is never persisted inside it.
	if len(envelope.Capabilities) > 0 && capabilities != nil {
		// A malformed manifest cannot safely configure a provider.
		if err := json.Unmarshal(envelope.Capabilities, capabilities); err != nil {
			return nil, fmt.Errorf("decode app capabilities: %w", err)
		}
	}
	return &envelope.Document, nil
}

// Decode parses raw JSON bytes strictly into a validated IR Document.
func Decode(raw []byte) (*Document, error) {
	var doc Document
	dec := json.NewDecoder(bytes.NewReader(raw))
	// Reject misspelled or unsupported IR fields rather than silently ignoring them.
	dec.DisallowUnknownFields()
	if err := dec.Decode(&doc); err != nil {
		return nil, fmt.Errorf("decode agent-ir JSON: %w", err)
	}
	// Reject extra tokens or concatenated JSON objects after the root document.
	if err := rejectTrailingJSON(dec); err != nil {
		return nil, err
	}
	// Apply invariant validation so downstream runtime layers receive consistent IR.
	if err := doc.Validate(); err != nil {
		return nil, err
	}
	return &doc, nil
}

// rejectTrailingJSON ensures a JSON stream contains no trailing tokens after the root object.
func rejectTrailingJSON(dec *json.Decoder) error {
	var trailing any
	if err := dec.Decode(&trailing); !errors.Is(err, io.EOF) {
		if err == nil {
			return fmt.Errorf("decode agent-ir JSON: multiple JSON values are not allowed")
		}
		return fmt.Errorf("decode agent-ir JSON: trailing data: %w", err)
	}
	return nil
}

// ComputeDigest calculates the canonical sha256 digest matching Python's sorted-key compact JSON.
func ComputeDigest(doc *Document) (string, error) {
	// Reject nil documents before clearing the digest field.
	if doc == nil {
		return "", fmt.Errorf("agent-ir document is nil")
	}
	cp := *doc
	cp.Digest = ""
	raw, err := json.Marshal(cp)
	if err != nil {
		return "", fmt.Errorf("compute agent-ir digest: %w", err)
	}
	// Round-trip through map[string]any with UseNumber so keys sort recursively while preserving number spelling.
	var payload map[string]any
	dec := json.NewDecoder(bytes.NewReader(raw))
	dec.UseNumber()
	if err := dec.Decode(&payload); err != nil {
		return "", fmt.Errorf("compute agent-ir digest: %w", err)
	}
	pruneEmptyRuntimeSections(payload)
	var buf bytes.Buffer
	enc := json.NewEncoder(&buf)
	// Match Python json.dumps(..., ensure_ascii=False) by leaving <, >, & unescaped.
	enc.SetEscapeHTML(false)
	if err := enc.Encode(payload); err != nil {
		return "", fmt.Errorf("compute agent-ir digest: %w", err)
	}
	canonical := bytes.TrimSuffix(buf.Bytes(), []byte("\n"))
	sum := sha256.Sum256(canonical)
	return "sha256:" + hex.EncodeToString(sum[:]), nil
}

// pruneEmptyRuntimeSections drops zero-value runtime sub-objects so Go digests match Python's omitted empty maps.
func pruneEmptyRuntimeSections(payload map[string]any) {
	rt, ok := payload["runtime"].(map[string]any)
	if !ok {
		return
	}
	for _, key := range []string{"server", "storage", "telemetry"} {
		// Remove empty maps emitted by Go for non-pointer RuntimeSpec value structs.
		if section, isMap := rt[key].(map[string]any); isMap && len(section) == 0 {
			delete(rt, key)
		}
	}
}

// LoadFile reads an agent-ir.json file from disk and validates it.
func LoadFile(path string) (*Document, error) {
	raw, err := os.ReadFile(path)
	// Surface file read failures clearly to callers.
	if err != nil {
		return nil, fmt.Errorf("read agent-ir %s: %w", path, err)
	}
	return Decode(raw)
}

// Validate verifies structural invariants and cross-references within the IR document.
func (d *Document) Validate() error {
	// Ensure document pointer is non-nil before accessing fields.
	if d == nil {
		return fmt.Errorf("agent-ir document is nil")
	}
	// Enforce supported schema version to prevent silent contract mismatches.
	if d.APIVersion != APIVersion {
		return fmt.Errorf("unsupported apiVersion %q: expected %q", d.APIVersion, APIVersion)
	}
	// Require non-empty metadata name for service identity and logs.
	if d.Metadata.Name == "" {
		return fmt.Errorf("metadata.name must be non-empty")
	}
	// Verify entrypoint target exists before checking individual entity graphs.
	if err := validateEntrypoint(d); err != nil {
		return err
	}
	// Validate agent references (models, tools, MCP, skills, subagents).
	if err := validateAgents(d); err != nil {
		return err
	}
	// Validate Python packaging mode consistency with runtime.python.required.
	return validateRuntime(&d.Runtime)
}

// validateEntrypoint checks that the declared entrypoint kind is valid and points to an existing entity.
func validateEntrypoint(d *Document) error {
	// Reject empty target IDs immediately.
	if d.Entrypoint.ID == "" {
		return fmt.Errorf("entrypoint.id must be non-empty")
	}
	// Dispatch by entrypoint kind to ensure the target map contains the named entry.
	switch d.Entrypoint.Kind {
	case "agent":
		if _, ok := d.Agents[d.Entrypoint.ID]; !ok {
			return fmt.Errorf("entrypoint agent %q not found", d.Entrypoint.ID)
		}
	case "graph":
		if _, ok := d.Graphs[d.Entrypoint.ID]; !ok {
			return fmt.Errorf("entrypoint graph %q not found", d.Entrypoint.ID)
		}
	default:
		return fmt.Errorf("unsupported entrypoint.kind %q", d.Entrypoint.Kind)
	}
	return nil
}

// validateAgents checks every agent's model reference to keep runtime resolution infallible.
func validateAgents(d *Document) error {
	for id, agent := range d.Agents {
		// Require every agent to select a declared model configuration.
		if _, ok := d.Models[agent.Model]; !ok {
			return fmt.Errorf("agent %q references unknown model %q", id, agent.Model)
		}
	}
	return nil
}

// validateRuntime checks allowed Python packaging modes for Go-native and hybrid builds.
func validateRuntime(rt *RuntimeSpec) error {
	// Reject unknown packaging modes early so CLI pack flags fail fast.
	switch rt.Python.Packaging {
	case "none", "host", "embedded", "container":
		// When Python is required, "none" is contradictory.
		if rt.Python.Required && rt.Python.Packaging == "none" {
			return fmt.Errorf("runtime.python.packaging cannot be %q when runtime.python.required is true", "none")
		}
		return nil
	default:
		return fmt.Errorf("unsupported runtime.python.packaging %q", rt.Python.Packaging)
	}
}
