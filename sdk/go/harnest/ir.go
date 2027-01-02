// Canonical harnest.dev/ir/v1 manifest generation (--emit-ir) for Harnest by Fused.
package harnest

import (
	"encoding/json"
	"fmt"
	"sort"
	"strings"
	"time"
)

// IRAPIVersion identifies the canonical Harnest IR schema version emitted by --emit-ir.
const IRAPIVersion = "harnest.dev/ir/v1"

// AppManifest is the top-level JSON document emitted by RunApp when invoked with --emit-ir.
type AppManifest struct {
	IR           IRDocument      `json:"ir"`
	Capabilities AppCapabilities `json:"capabilities"`
}

// AppCapabilities advertises which Go lifecycle phases, stores, and routes the app binary hosts.
type AppCapabilities struct {
	Phases             []string        `json:"phases"`
	SessionStore       bool            `json:"sessionStore"`
	ProtectedStateKeys []string        `json:"protectedStateKeys"`
	AssetStore         bool            `json:"assetStore"`
	MemoryStore        bool            `json:"memoryStore"`
	DurabilityStore    bool            `json:"durabilityStore"`
	DurabilityCodec    bool            `json:"durabilityCodec,omitempty"`
	CustomStores       []string        `json:"customStores"`
	CredentialProvider bool            `json:"credentialProvider"`
	SkillSources       []string        `json:"skillSources"`
	HTTPRoutes         []string        `json:"httpRoutes"`
	OutputPolicy       *OutputPolicy   `json:"outputPolicy"`
	FeedbackConfig     *FeedbackConfig `json:"feedbackConfig"`
	TelemetryExporter  bool            `json:"telemetryExporter"`
	Resources          []string        `json:"resources"`
	SandboxProviders   []string        `json:"sandboxProviders"`
	PhaseCounts        map[string]int  `json:"phaseCounts,omitempty"`
}

// irOutputPolicyWire serializes all 7 OutputPolicy flags matching app-describe.schema.json outputPolicySpec.
type irOutputPolicyWire struct {
	ToolActivity            bool   `json:"tool_activity"`
	SubagentMessages        bool   `json:"subagent_messages"`
	Thinking                bool   `json:"thinking"`
	DecisionResults         bool   `json:"decision_results"`
	AgentMetadata           bool   `json:"agent_metadata"`
	AgentMetadataMode       string `json:"agent_metadata_mode,omitempty"`
	PersistRawAgentMetadata bool   `json:"persist_raw_agent_metadata"`
}

// MarshalJSON keeps capabilities.outputPolicy faithful across all 7 OutputPolicy fields.
func (c AppCapabilities) MarshalJSON() ([]byte, error) {
	type alias AppCapabilities
	wire := struct {
		alias
		OutputPolicy *irOutputPolicyWire `json:"outputPolicy"`
	}{
		alias: alias(c),
	}
	// Preserve every OutputPolicy field so tool_activity, subagent_messages, decision_results, and metadata modes survive the bridge.
	if c.OutputPolicy != nil {
		wire.OutputPolicy = &irOutputPolicyWire{
			ToolActivity:            c.OutputPolicy.ToolActivity,
			SubagentMessages:        c.OutputPolicy.SubagentMessages,
			Thinking:                c.OutputPolicy.Thinking,
			DecisionResults:         c.OutputPolicy.DecisionResults,
			AgentMetadata:           c.OutputPolicy.AgentMetadata,
			AgentMetadataMode:       c.OutputPolicy.AgentMetadataMode,
			PersistRawAgentMetadata: c.OutputPolicy.PersistRawAgentMetadata,
		}
	}
	return json.Marshal(wire)
}

// UnmarshalJSON restores AppCapabilities including partial outputPolicy JSON with ToolActivity defaulting to true.
func (c *AppCapabilities) UnmarshalJSON(data []byte) error {
	type alias AppCapabilities
	var wire struct {
		alias
		OutputPolicy json.RawMessage `json:"outputPolicy"`
	}
	// Decode fields using the alias type to avoid recursive UnmarshalJSON calls.
	if err := json.Unmarshal(data, &wire); err != nil {
		return err
	}
	*c = AppCapabilities(wire.alias)
	pol, err := decodeOutputPolicyWire(wire.OutputPolicy)
	if err != nil {
		return err
	}
	c.OutputPolicy = pol
	return nil
}

// decodeOutputPolicyWire decodes partial or full outputPolicy JSON (snake_case or camelCase) defaulting ToolActivity to true.
func decodeOutputPolicyWire(raw json.RawMessage) (*OutputPolicy, error) {
	trimmed := strings.TrimSpace(string(raw))
	// Preserve nil when outputPolicy is omitted or explicitly null.
	if trimmed == "" || trimmed == "null" {
		return nil, nil
	}
	pol := DefaultOutputPolicy()
	var fields map[string]json.RawMessage
	// Reject malformed outputPolicy JSON objects early.
	if err := json.Unmarshal(raw, &fields); err != nil {
		return nil, err
	}
	applyOutputPolicyBools(&pol, fields)
	applyOutputPolicyMode(&pol, fields)
	return &pol, nil
}

// applyOutputPolicyBools reads snake_case or camelCase boolean keys onto pol without overwriting unset defaults.
func applyOutputPolicyBools(pol *OutputPolicy, fields map[string]json.RawMessage) {
	readOptBool(&pol.ToolActivity, fields, "tool_activity", "toolActivity")
	readOptBool(&pol.SubagentMessages, fields, "subagent_messages", "subagentMessages")
	readOptBool(&pol.Thinking, fields, "thinking")
	readOptBool(&pol.DecisionResults, fields, "decision_results", "decisionResults")
	readOptBool(&pol.AgentMetadata, fields, "agent_metadata", "agentMetadata")
	readOptBool(&pol.PersistRawAgentMetadata, fields, "persist_raw_agent_metadata", "persistRawAgentMetadata")
}

// applyOutputPolicyMode reads snake_case or camelCase agentMetadataMode onto pol when present.
func applyOutputPolicyMode(pol *OutputPolicy, fields map[string]json.RawMessage) {
	for _, key := range []string{"agent_metadata_mode", "agentMetadataMode"} {
		// Prefer first populated key spelling.
		if raw, ok := fields[key]; ok {
			var mode string
			if json.Unmarshal(raw, &mode) == nil {
				pol.AgentMetadataMode = mode
				return
			}
		}
	}
}

// readOptBool updates dst when any candidate JSON key holds a boolean value.
func readOptBool(dst *bool, fields map[string]json.RawMessage, keys ...string) {
	for _, key := range keys {
		// Apply the first matching key spelling and preserve the default otherwise.
		if raw, ok := fields[key]; ok {
			var b bool
			if json.Unmarshal(raw, &b) == nil {
				*dst = b
				return
			}
		}
	}
}

// IRDocument mirrors the canonical Harnest agent-ir.json structure without external module dependencies.
type IRDocument struct {
	DataModels   map[string]map[string]any  `json:"dataModels,omitempty"`
	RemoteAgents map[string]map[string]any  `json:"remoteAgents,omitempty"`
	APIVersion   string                     `json:"apiVersion"`
	Metadata     *IRMetadata                `json:"metadata,omitempty"`
	Entrypoint   *IREntrypoint              `json:"entrypoint,omitempty"`
	Models       map[string]IRModelSpec     `json:"models,omitempty"`
	Agents       map[string]IRAgentSpec     `json:"agents,omitempty"`
	Graphs       map[string]IRGraphSpec     `json:"graphs,omitempty"`
	Tools        map[string]IRToolSpec      `json:"tools,omitempty"`
	Tasks        map[string]IRTaskSpec      `json:"tasks,omitempty"`
	Crons        map[string]IRCronSpec      `json:"crons,omitempty"`
	Hooks        map[string]IRHookUnitSpec  `json:"hooks,omitempty"`
	Sandboxes    map[string]IRSandboxSpec   `json:"sandboxes,omitempty"`
	Extensions   map[string]IRExtensionSpec `json:"extensions,omitempty"`
	MCPServers   map[string]IRMCPServerSpec `json:"mcpServers,omitempty"`
	Skills       map[string]IRSkillSpec     `json:"skills,omitempty"`
	Runtime      *IRRuntimeSpec             `json:"runtime,omitempty"`
}

// IRMetadata identifies the compiled agent or graph bundle.
type IRMetadata struct {
	Name        string  `json:"name"`
	Description *string `json:"description,omitempty"`
}

// IREntrypoint identifies the top-level runnable entity ("agent" or "graph") in an IRDocument.
type IREntrypoint struct {
	Kind string `json:"kind"`
	ID   string `json:"id"`
}

// IRModelSpec serializes a Model into canonical Harnest IR without exposing literal secret keys.
type IRModelSpec struct {
	Provider        string            `json:"provider"`
	Model           string            `json:"model"`
	ModelEnv        *string           `json:"modelEnv,omitempty"`
	BaseURL         *string           `json:"baseUrl,omitempty"`
	BaseURLEnv      *string           `json:"baseUrlEnv,omitempty"`
	APIKeyEnv       *string           `json:"apiKeyEnv,omitempty"`
	APIStyle        string            `json:"apiStyle"`
	Thinking        *bool             `json:"thinking,omitempty"`
	ThinkingEnabled *bool             `json:"thinkingEnabled,omitempty"`
	ThinkingBudget  *int              `json:"thinkingBudget,omitempty"`
	ReasoningEffort *string           `json:"reasoningEffort,omitempty"`
	PromptCache     *bool             `json:"promptCache,omitempty"`
	HeadersEnv      map[string]string `json:"headersEnv,omitempty"`
	Generation      *IRGenerationSpec `json:"generation,omitempty"`
	Retry           *IRRetrySpec      `json:"retry,omitempty"`
	TLS             *ModelTLS         `json:"tls,omitempty"`
}

// IRGenerationSpec holds optional sampling parameters on an IRModelSpec.
type IRGenerationSpec struct {
	Temperature     *float64 `json:"temperature,omitempty"`
	MaxOutputTokens *int     `json:"maxOutputTokens,omitempty"`
	TopP            *float64 `json:"topP,omitempty"`
}

// IRRetrySpec holds optional transient retry settings on an IRModelSpec.
type IRRetrySpec struct {
	MaxAttempts      *int `json:"maxAttempts,omitempty"`
	InitialBackoffMs *int `json:"initialBackoffMs,omitempty"`
}

// IRInstructionSpec specifies inline or file-backed system prompt instructions.
type IRInstructionSpec struct {
	Inline *string `json:"inline,omitempty"`
	File   *string `json:"file,omitempty"`
}

// IRLoopSpec holds step, token, concurrency, doom-loop, and compaction bounds on an IRAgentSpec.
type IRLoopSpec struct {
	MaxSteps           *int              `json:"maxSteps,omitempty"`
	MaxTokens          *int              `json:"maxTokens,omitempty"`
	MaxToolConcurrency *int              `json:"maxToolConcurrency,omitempty"`
	DoomLoopThreshold  *int              `json:"doomLoopThreshold,omitempty"`
	Compaction         *CompactionConfig `json:"compaction,omitempty"`
}

// IRTokenPolicySpec constrains per-agent token budgets and overflow handling in IR.
type IRTokenPolicySpec struct {
	MaxInputTokens       *int    `json:"maxInputTokens,omitempty"`
	MaxOutputTokens      *int    `json:"maxOutputTokens,omitempty"`
	MaxTotalTokens       *int    `json:"maxTotalTokens,omitempty"`
	MaxModelCalls        *int    `json:"maxModelCalls,omitempty"`
	ContextWindow        *int    `json:"contextWindow,omitempty"`
	ReserveOutputTokens  *int    `json:"reserveOutputTokens,omitempty"`
	OutputTokenParameter *string `json:"outputTokenParameter,omitempty"`
	KeepRecentTurns      *int    `json:"keepRecentTurns,omitempty"`
	MaxToolResultChars   *int    `json:"maxToolResultChars,omitempty"`
	OnExceed             *string `json:"onExceed,omitempty"`
	DryRun               *bool   `json:"dryRun,omitempty"`
	Enabled              *bool   `json:"enabled,omitempty"`
	Observe              *bool   `json:"observe,omitempty"`
	Enforce              *bool   `json:"enforce,omitempty"`
}

// IROutputPolicySpec controls per-agent visibility and persistence of execution trace outputs in IR.
type IROutputPolicySpec struct {
	ToolActivity            *bool   `json:"toolActivity,omitempty"`
	SubagentMessages        *bool   `json:"subagentMessages,omitempty"`
	Thinking                *bool   `json:"thinking,omitempty"`
	DecisionResults         *bool   `json:"decisionResults,omitempty"`
	AgentMetadata           *bool   `json:"agentMetadata,omitempty"`
	AgentMetadataMode       *string `json:"agentMetadataMode,omitempty"`
	PersistRawAgentMetadata *bool   `json:"persistRawAgentMetadata,omitempty"`
}

// IRAgentSpec serializes an Agent into canonical Harnest IR.
type IRAgentSpec struct {
	Hooks          map[string][]HookRef `json:"hooks,omitempty"`
	Name           string               `json:"name"`
	Description    *string              `json:"description,omitempty"`
	Instruction    *IRInstructionSpec   `json:"instruction,omitempty"`
	Model          string               `json:"model"`
	History        string               `json:"history,omitempty"`
	InputSchema    map[string]any       `json:"inputSchema,omitempty"`
	OutputSchema   map[string]any       `json:"outputSchema,omitempty"`
	OutputKey      *string              `json:"outputKey,omitempty"`
	Tools          []string             `json:"tools,omitempty"`
	MCP            []string             `json:"mcp,omitempty"`
	Skills         []string             `json:"skills,omitempty"`
	Subagents      []string             `json:"subagents,omitempty"`
	Sandboxes      []string             `json:"sandboxes,omitempty"`
	Permissions    []string             `json:"permissions,omitempty"`
	SkillSelection *SkillSelector       `json:"skillSelection,omitempty"`
	Loop           *IRLoopSpec          `json:"loop,omitempty"`
	TokenPolicy    *IRTokenPolicySpec   `json:"tokenPolicy,omitempty"`
	OutputPolicy   *IROutputPolicySpec  `json:"outputPolicy,omitempty"`
}

// IRGraphNodeSpec identifies one node in a compiled Graph.
type IRGraphNodeSpec struct {
	Kind string  `json:"kind"`
	Ref  *string `json:"ref,omitempty"`
}

// IRGraphEdgeSpec connects two nodes in a compiled Graph with an optional typed route guard.
type IRGraphEdgeSpec struct {
	Source     string  `json:"source"`
	Target     string  `json:"target"`
	Route      *string `json:"route,omitempty"`
	RouteValue any     `json:"-"`
}

// MarshalJSON emits typed bool, numeric, or array route values verbatim while keeping string routes compact.
func (e IRGraphEdgeSpec) MarshalJSON() ([]byte, error) {
	// Emit RouteValue directly when set via EdgeWithRoute for non-string routes.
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

// UnmarshalJSON decodes IRGraphEdgeSpec accepting string, bool, numeric, or array route values.
func (e *IRGraphEdgeSpec) UnmarshalJSON(data []byte) error {
	var raw struct {
		Source string          `json:"source"`
		Target string          `json:"target"`
		Route  json.RawMessage `json:"route,omitempty"`
	}
	// Reject invalid JSON edge specs early.
	if err := json.Unmarshal(data, &raw); err != nil {
		return err
	}
	e.Source, e.Target, e.Route, e.RouteValue = raw.Source, raw.Target, nil, nil
	trimmed := strings.TrimSpace(string(raw.Route))
	// Omit route when absent or explicitly null.
	if trimmed == "" || trimmed == "null" {
		return nil
	}
	var val any
	if err := json.Unmarshal(raw.Route, &val); err != nil {
		return err
	}
	if s, ok := val.(string); ok {
		e.Route, e.RouteValue = String(s), s
		return nil
	}
	e.RouteValue = val
	e.Route = String(fmt.Sprint(val))
	return nil
}

// IRGraphSpec serializes a Graph into canonical Harnest IR.
type IRGraphSpec struct {
	Name           string                     `json:"name"`
	Description    *string                    `json:"description,omitempty"`
	MaxConcurrency *int                       `json:"maxConcurrency,omitempty"`
	OutputSchema   map[string]any             `json:"outputSchema,omitempty"`
	Nodes          map[string]IRGraphNodeSpec `json:"nodes"`
	Edges          []IRGraphEdgeSpec          `json:"edges"`
}

// IRUnitRuntimeSpec identifies where a Go tool, task, or cron unit executes.
type IRUnitRuntimeSpec struct {
	Kind   string  `json:"kind"`
	Symbol *string `json:"symbol,omitempty"`
}

// IRApprovalSpec represents either a plain approval prompt string or a policy object with optional OnDeny.
type IRApprovalSpec struct {
	Required bool     `json:"required,omitempty"`
	Message  *string  `json:"message,omitempty"`
	Tools    []string `json:"tools,omitempty"`
	OnDeny   *string  `json:"onDeny,omitempty"`
	scalar   bool
}

// MarshalJSON encodes scalar prompt approvals as strings when no Tools or OnDeny policy fields are present.
func (a IRApprovalSpec) MarshalJSON() ([]byte, error) {
	// Keep plain approval prompts compact when no structured fields are configured.
	if a.scalar && a.Message != nil && len(a.Tools) == 0 && a.OnDeny == nil {
		return json.Marshal(*a.Message)
	}
	type plain IRApprovalSpec
	return json.Marshal(plain(a))
}

// UnmarshalJSON decodes IRApprovalSpec from a prompt string, null, or policy object.
func (a *IRApprovalSpec) UnmarshalJSON(data []byte) error {
	trimmed := strings.TrimSpace(string(data))
	// Treat JSON null as an unset approval policy.
	if trimmed == "" || trimmed == "null" {
		*a = IRApprovalSpec{}
		return nil
	}
	// Accept scalar prompt strings directly.
	if trimmed[0] == '"' {
		var msg string
		if err := json.Unmarshal(data, &msg); err != nil {
			return err
		}
		*a = IRApprovalSpec{Required: true, Message: String(msg), scalar: true}
		return nil
	}
	type plain IRApprovalSpec
	var raw plain
	if err := json.Unmarshal(data, &raw); err != nil {
		return err
	}
	*a = IRApprovalSpec(raw)
	return nil
}

// IRToolOptionsSpec holds approval, denial, permission, durability, timeout, client-tool, and private-input flags.
type IRToolOptionsSpec struct {
	Approval                 *string `json:"approval,omitempty"`
	OnDeny                   *string `json:"onDeny,omitempty"`
	Permission               *string `json:"permission,omitempty"`
	Durable                  bool    `json:"durable,omitempty"`
	TimeoutSeconds           *int    `json:"timeoutSeconds,omitempty"`
	ApprovalTimeoutSeconds   *int    `json:"approvalTimeoutSeconds,omitempty"`
	ClientToolTimeoutSeconds *int    `json:"clientToolTimeoutSeconds,omitempty"`
	ClientTool               bool    `json:"clientTool,omitempty"`
	PrivateInput             bool    `json:"privateInput,omitempty"`
	PrivateInputResponse     *string `json:"privateInputResponse,omitempty"`
}

// IRToolSpec serializes a ToolDef into canonical Harnest IR.
type IRToolSpec struct {
	Name         string             `json:"name"`
	Description  *string            `json:"description,omitempty"`
	InputSchema  map[string]any     `json:"inputSchema,omitempty"`
	OutputSchema map[string]any     `json:"outputSchema,omitempty"`
	Runtime      IRUnitRuntimeSpec  `json:"runtime"`
	Options      *IRToolOptionsSpec `json:"options,omitempty"`
}

// IRTaskSpec serializes a TaskDef into canonical Harnest IR.
type IRTaskSpec struct {
	Name           string            `json:"name"`
	Description    *string           `json:"description,omitempty"`
	InputSchema    map[string]any    `json:"inputSchema,omitempty"`
	Runtime        IRUnitRuntimeSpec `json:"runtime"`
	Queue          string            `json:"queue,omitempty"`
	MaxRetries     *int              `json:"maxRetries,omitempty"`
	Durable        bool              `json:"durable,omitempty"`
	TimeoutSeconds *int              `json:"timeoutSeconds,omitempty"`
}

// IRCronSpec serializes a CronDef into canonical Harnest IR.
type IRCronSpec struct {
	Name           string             `json:"name"`
	Description    *string            `json:"description,omitempty"`
	Schedule       string             `json:"schedule,omitempty"`
	Dynamic        bool               `json:"dynamic,omitempty"`
	AgentManaged   bool               `json:"agentManaged,omitempty"`
	AgentTurn      bool               `json:"agentTurn,omitempty"`
	Task           *string            `json:"task,omitempty"`
	Runtime        *IRUnitRuntimeSpec `json:"runtime,omitempty"`
	Queue          string             `json:"queue,omitempty"`
	MaxRetries     *int               `json:"maxRetries,omitempty"`
	Durable        bool               `json:"durable,omitempty"`
	TimeoutSeconds *int               `json:"timeoutSeconds,omitempty"`
}

// IRHookUnitSpec serializes a private HookUnitDef into canonical Harnest IR.
type IRHookUnitSpec struct {
	Name           string            `json:"name"`
	Description    *string           `json:"description,omitempty"`
	Runtime        IRUnitRuntimeSpec `json:"runtime"`
	TimeoutSeconds *int              `json:"timeoutSeconds,omitempty"`
}

// IRSandboxNetworkPolicySpec serializes structured sandbox egress policy rules into IR.
type IRSandboxNetworkPolicySpec struct {
	Mode                 string   `json:"mode,omitempty"`
	AllowedHosts         []string `json:"allowedHosts,omitempty"`
	AllowedPorts         []int    `json:"allowedPorts,omitempty"`
	BlockPrivateNetworks *bool    `json:"blockPrivateNetworks,omitempty"`
}

// IRSandboxSpec declares a sandbox profile referenced by an agent or registered via RegisterSandbox.
type IRSandboxSpec struct {
	Name           string                      `json:"name"`
	Provider       string                      `json:"provider"`
	Language       *string                     `json:"language,omitempty"`
	Image          *string                     `json:"image,omitempty"`
	Network        *IRSandboxNetworkPolicySpec `json:"network,omitempty"`
	TimeoutSeconds *int                        `json:"timeoutSeconds,omitempty"`
	MaxOutputBytes *int64                      `json:"maxOutputBytes,omitempty"`
	Budget         *SandboxBudget              `json:"budget,omitempty"`
}

// IRSkillSpec declares a skill bundle reference used by an agent.
type IRSkillSpec struct {
	Name        string `json:"name"`
	Description string `json:"description"`
	Path        string `json:"path"`
}

// IRExtensionSpec serializes an Extension into canonical Harnest IR.
type IRExtensionSpec struct {
	Name         string              `json:"name"`
	Version      string              `json:"version"`
	Path         string              `json:"path"`
	Language     string              `json:"language,omitempty"`
	Entrypoint   string              `json:"entrypoint,omitempty"`
	Requires     []string            `json:"requires,omitempty"`
	Capabilities []string            `json:"capabilities,omitempty"`
	Contributes  map[string][]string `json:"contributes,omitempty"`
}

// IRMCPOAuthSpec serializes user-scoped OAuth 2.1 settings for a remote MCP server into canonical Harnest IR.
type IRMCPOAuthSpec struct {
	Enabled          *bool    `json:"enabled,omitempty"`
	Scopes           []string `json:"scopes,omitempty"`
	ClientID         *string  `json:"clientId,omitempty"`
	ClientSecretEnv  *string  `json:"clientSecretEnv,omitempty"`
	AuthorizationURL *string  `json:"authorizationUrl,omitempty"`
	TokenURL         *string  `json:"tokenUrl,omitempty"`
	RegistrationURL  *string  `json:"registrationUrl,omitempty"`
	RedirectURL      *string  `json:"redirectUrl,omitempty"`
	Resource         *string  `json:"resource,omitempty"`
}

// IRMCPServerSpec serializes an MCPServer into canonical Harnest IR.
type IRMCPServerSpec struct {
	Transport             string            `json:"transport"`
	URL                   *string           `json:"url,omitempty"`
	Command               []string          `json:"command,omitempty"`
	Cwd                   *string           `json:"cwd,omitempty"`
	Env                   map[string]string `json:"env,omitempty"`
	Headers               map[string]string `json:"headers,omitempty"`
	HeadersEnv            map[string]string `json:"headersEnv,omitempty"`
	Prefix                *string           `json:"prefix,omitempty"`
	AllowTools            []string          `json:"allowTools,omitempty"`
	DenyTools             []string          `json:"denyTools,omitempty"`
	TimeoutSeconds        *int              `json:"timeoutSeconds,omitempty"`
	SSEReadTimeoutSeconds *int              `json:"sseReadTimeoutSeconds,omitempty"`
	Approval              *IRApprovalSpec   `json:"approval,omitempty"`
	Permission            *string           `json:"permission,omitempty"`
	ToolPermissions       map[string]string `json:"toolPermissions,omitempty"`
	Resources             bool              `json:"resources,omitempty"`
	ResourcesAllow        []string          `json:"resourcesAllow,omitempty"`
	Prompts               bool              `json:"prompts,omitempty"`
	PromptsAllow          []string          `json:"promptsAllow,omitempty"`
	Subscriptions         []string          `json:"subscriptions,omitempty"`
	OpenAPISpec           *string           `json:"openApiSpec,omitempty"`
	MaxContentBytes       *int64            `json:"maxContentBytes,omitempty"`
	OAuth                 *IRMCPOAuthSpec   `json:"oauth,omitempty"`
}

// MarshalJSON preserves explicit empty resourcesAllow/promptsAllow slices as [] while omitting nil slices.
func (s IRMCPServerSpec) MarshalJSON() ([]byte, error) {
	type alias IRMCPServerSpec
	aux := struct {
		alias
		ResourcesAllow *[]string `json:"resourcesAllow,omitempty"`
		PromptsAllow   *[]string `json:"promptsAllow,omitempty"`
	}{alias: alias(s)}
	// Keep non-nil empty resource allowlists in emitted IR so deny-all policies survive compilation.
	if s.ResourcesAllow != nil {
		v := s.ResourcesAllow
		aux.ResourcesAllow = &v
	}
	// Keep non-nil empty prompt allowlists in emitted IR so deny-all policies survive compilation.
	if s.PromptsAllow != nil {
		v := s.PromptsAllow
		aux.PromptsAllow = &v
	}
	return json.Marshal(aux)
}

// IRPythonRuntimeSpec declares Python runtime packaging requirements inside IRRuntimeSpec.
type IRPythonRuntimeSpec struct {
	Required  bool   `json:"required"`
	Packaging string `json:"packaging"`
}

// IRServerRuntimeSpec carries HTTP server TLS, limits, and CORS configuration emitted from RegisterServerConfig.
type IRServerRuntimeSpec struct {
	A2A                    bool              `json:"a2a,omitempty"`
	AGUI                   bool              `json:"agui,omitempty"`
	Live                   bool              `json:"live,omitempty"`
	OpenAPI                bool              `json:"openapi,omitempty"`
	Playground             bool              `json:"playground,omitempty"`
	Host                   *string           `json:"host,omitempty"`
	Port                   *int              `json:"port,omitempty"`
	AllowRemote            bool              `json:"allowRemote,omitempty"`
	MaxRequestBytes        *int64            `json:"maxRequestBytes,omitempty"`
	MaxConcurrentRequests  *int              `json:"maxConcurrentRequests,omitempty"`
	RequestTimeoutSeconds  *float64          `json:"requestTimeoutSeconds,omitempty"`
	AgentPrincipal         *string           `json:"agentPrincipal,omitempty"`
	Feedback               bool              `json:"feedback,omitempty"`
	OnlineEval             bool              `json:"onlineEval,omitempty"`
	ProtectedStatePrefixes []string          `json:"protectedStatePrefixes,omitempty"`
	TLS                    *ServerTLSConfig  `json:"tls,omitempty"`
	CORS                   *ServerCORSConfig `json:"cors,omitempty"`
}

// IRRuntimeSpec holds runtime packaging defaults, server settings, background models, and optional features.
type IRRuntimeSpec struct {
	*AppRuntimeOptions
	Bindings   map[string]IRBindingSpec `json:"bindings,omitempty"`
	Python     IRPythonRuntimeSpec      `json:"python"`
	Server     *IRServerRuntimeSpec     `json:"server,omitempty"`
	ModelRoles *IRModelRoles            `json:"modelRoles,omitempty"`
	Features   map[string]IRFeatureSpec `json:"features,omitempty"`
}

// BuildManifest compiles root (*Agent, *Graph, or nil) and all registered capabilities into an AppManifest.
func (r *Registry) BuildManifest(root any) (*AppManifest, error) {
	if err := r.lifecycleError(); err != nil {
		return nil, err
	}
	// Ensure root-owned resources are registered before snapshotting registry maps.
	if err := r.registerRootResources(root); err != nil {
		return nil, err
	}
	// Root discovery may reveal conflicting per-agent callback registrations.
	if err := r.lifecycleError(); err != nil {
		return nil, err
	}
	irDoc, err := r.buildIRDocument(root)
	// Surface structural lowering errors (such as unsupported graph node types).
	if err != nil {
		return nil, err
	}
	return &AppManifest{
		IR:           irDoc,
		Capabilities: r.buildCapabilities(),
	}, nil
}

// registerRootResources walks root (*Agent, *Graph, or nil) and ensures all referenced entities are registered on r.
func (r *Registry) registerRootResources(root any) error {
	// Allow nil root for lifecycle-only or extension-only Go packages without agent.go.
	if root == nil {
		return nil
	}
	// Dispatch resource discovery by entrypoint type.
	switch target := root.(type) {
	case *Agent:
		r.registerAgentResources(target)
		return nil
	case *Graph:
		return r.registerGraphResources(target)
	default:
		return fmt.Errorf("harnest: unsupported root entrypoint type %T (expected *Agent, *Graph, or nil)", root)
	}
}

// registerGraphResources registers every *Agent or *ToolDef node inside g onto r.
func (r *Registry) registerGraphResources(g *Graph) error {
	// Reject nil graph pointers passed as non-nil interface values.
	if g == nil {
		return nil
	}
	for nodeID, node := range g.Config().Nodes {
		// Register node-owned agents and unit tools while validating node types.
		switch item := node.(type) {
		case *Agent:
			r.registerAgentResources(item)
		case *ToolDef:
			r.RegisterTool(item)
		case *RemoteAgent:
			r.RegisterTool(item.AsNode())
		case JoinNodeDef, *JoinNodeDef, string:
		default:
			return fmt.Errorf("harnest: graph %q node %q has unsupported type %T", g.Name(), nodeID, node)
		}
	}
	return nil
}

// buildIRDocument lowers root and registered entities into an IRDocument.
func (r *Registry) buildIRDocument(root any) (IRDocument, error) {
	doc := IRDocument{APIVersion: IRAPIVersion}
	// Populate root entrypoint, metadata, agents, and graphs when root is provided.
	if root != nil {
		// Propagate root lowering errors before populating remaining maps.
		if err := r.lowerEntrypoint(&doc, root); err != nil {
			return IRDocument{}, err
		}
		doc.Runtime = &IRRuntimeSpec{Python: IRPythonRuntimeSpec{Required: false, Packaging: "none"}}
	}
	r.populateRegisteredIR(&doc, root != nil)
	return doc, nil
}

// lowerEntrypoint lowers a non-nil *Agent or *Graph root into doc.
func (r *Registry) lowerEntrypoint(doc *IRDocument, root any) error {
	// Lower *Agent or *Graph root into metadata, entrypoint, and entity maps.
	switch target := root.(type) {
	case *Agent:
		// Treat typed nil *Agent pointers identically to untyped nil roots.
		if target == nil {
			return nil
		}
		doc.Metadata = &IRMetadata{Name: target.Name(), Description: optStringPtr(target.Config().Description)}
		doc.Entrypoint = &IREntrypoint{Kind: "agent", ID: target.Name()}
		r.lowerAgentTree(doc, target)
		return nil
	case *Graph:
		// Treat typed nil *Graph pointers identically to untyped nil roots.
		if target == nil {
			return nil
		}
		doc.Metadata = &IRMetadata{Name: target.Name(), Description: optStringPtr(target.Config().Description)}
		doc.Entrypoint = &IREntrypoint{Kind: "graph", ID: target.Name()}
		return r.lowerGraph(doc, target)
	default:
		return fmt.Errorf("harnest: unsupported root type %T", root)
	}
}

// lowerAgentTree recursively lowers agent and its subagents into doc.Agents, doc.Skills, and doc.Sandboxes.
func (r *Registry) lowerAgentTree(doc *IRDocument, agent *Agent) {
	// Stop recursion on nil agents or already-lowered agent IDs.
	if agent == nil || agent.Name() == "" {
		return
	}
	// Allocate doc.Agents lazily when lowering the first agent.
	if doc.Agents == nil {
		doc.Agents = make(map[string]IRAgentSpec)
	}
	// Break cycles if two parent agents share a subagent reference.
	if _, seen := doc.Agents[agent.Name()]; seen {
		return
	}
	cfg := agent.Config()
	doc.Agents[agent.Name()] = buildIRAgentSpec(cfg)
	ensureReferencedSkillsAndSandboxes(doc, cfg.Skills, cfg.Sandboxes)
	for _, sub := range cfg.Subagents {
		r.lowerAgentTree(doc, sub)
	}
}

// buildIRAgentSpec converts an AgentConfig into a canonical IRAgentSpec.
func buildIRAgentSpec(cfg AgentConfig) IRAgentSpec {
	modelID := "default"
	// Reference the agent's configured Model ID when present.
	if cfg.Model != nil {
		modelID = cfg.Model.ID()
	}
	spec := IRAgentSpec{
		Hooks:          cfg.Hooks,
		Name:           cfg.Name,
		Description:    optStringPtr(cfg.Description),
		Instruction:    buildIRInstruction(cfg.Instruction, cfg.InstructionFile),
		Model:          modelID,
		History:        cfg.History,
		InputSchema:    cfg.InputSchema,
		OutputSchema:   cfg.OutputSchema,
		OutputKey:      optStringPtr(cfg.OutputKey),
		Tools:          collectNamedIDs(cfg.Tools),
		MCP:            collectNamedIDs(cfg.MCP),
		Skills:         appendUniqueNonEmpty(nil, cfg.Skills...),
		Subagents:      collectNamedIDs(cfg.Subagents),
		Sandboxes:      appendUniqueNonEmpty(nil, cfg.Sandboxes...),
		Permissions:    appendUniqueNonEmpty(nil, cfg.Permissions...),
		SkillSelection: cfg.SkillSelection,
		Loop:           buildIRLoopSpec(cfg),
		TokenPolicy:    buildIRTokenPolicy(cfg.TokenPolicy),
		OutputPolicy:   buildIROutputPolicy(cfg.OutputPolicy),
	}
	return spec
}

// buildIRTokenPolicy converts an AgentConfig.TokenPolicy into IRTokenPolicySpec when configured.
func buildIRTokenPolicy(p *TokenPolicy) *IRTokenPolicySpec {
	// Omit tokenPolicy when unset on the agent.
	if p == nil {
		return nil
	}
	spec := &IRTokenPolicySpec{
		MaxInputTokens:       optPosIntPtr(p.MaxInputTokens),
		MaxOutputTokens:      optPosIntPtr(p.MaxOutputTokens),
		MaxTotalTokens:       optPosIntPtr(p.MaxTotalTokens),
		MaxModelCalls:        optPosIntPtr(p.MaxModelCalls),
		ContextWindow:        optPosIntPtr(p.ContextWindow),
		ReserveOutputTokens:  optPosIntPtr(p.ReserveOutputTokens),
		OutputTokenParameter: optStringPtr(p.OutputTokenParameter),
		KeepRecentTurns:      optPosIntPtr(p.KeepRecentTurns),
		MaxToolResultChars:   optPosIntPtr(p.MaxToolResultChars),
		OnExceed:             optStringPtr(p.OnExceed),
	}
	// Emit optional boolean controls only when explicitly set so IR output stays minimal.
	if p.Enabled != nil {
		spec.Enabled = Bool(*p.Enabled)
	}
	if p.Observe != nil {
		spec.Observe = Bool(*p.Observe)
	}
	if p.Enforce != nil {
		spec.Enforce = Bool(*p.Enforce)
	}
	// Emit dryRun only when explicitly enabled to keep IR output minimal.
	if p.DryRun {
		spec.DryRun = Bool(true)
	}
	return spec
}

// buildIROutputPolicy converts an AgentConfig.OutputPolicy into IROutputPolicySpec when configured.
func buildIROutputPolicy(p *OutputPolicy) *IROutputPolicySpec {
	// Omit outputPolicy when unset on the agent.
	if p == nil {
		return nil
	}
	return &IROutputPolicySpec{
		ToolActivity:            Bool(p.ToolActivity),
		SubagentMessages:        Bool(p.SubagentMessages),
		Thinking:                Bool(p.Thinking),
		DecisionResults:         Bool(p.DecisionResults),
		AgentMetadata:           Bool(p.AgentMetadata),
		AgentMetadataMode:       optStringPtr(p.AgentMetadataMode),
		PersistRawAgentMetadata: Bool(p.PersistRawAgentMetadata),
	}
}

// optPosIntPtr returns a heap pointer for positive integers and nil otherwise.
func optPosIntPtr(val int) *int {
	// Omit unset zero or negative numeric bounds.
	if val <= 0 {
		return nil
	}
	return Int(val)
}

// optPosInt64Ptr returns a heap pointer for positive int64 values and nil otherwise.
func optPosInt64Ptr(val int64) *int64 {
	// Omit unset zero or negative byte limits.
	if val <= 0 {
		return nil
	}
	v := val
	return &v
}

// buildIRInstruction produces an IRInstructionSpec from inline text or a relative instruction file path.
func buildIRInstruction(inline, file string) *IRInstructionSpec {
	// Prefer inline instructions when set; agent-ir forbids setting both inline and file simultaneously.
	if strings.TrimSpace(inline) != "" {
		return &IRInstructionSpec{Inline: String(inline)}
	}
	// Emit file-backed instruction when InstructionFile was configured.
	if strings.TrimSpace(file) != "" {
		return &IRInstructionSpec{File: String(strings.TrimSpace(file))}
	}
	return nil
}

// buildIRLoopSpec builds an IRLoopSpec only when at least one loop guardrail or compaction option is set.
func buildIRLoopSpec(cfg AgentConfig) *IRLoopSpec {
	var loop IRLoopSpec
	hasAny := false
	// Populate positive integer loop bounds when specified.
	if cfg.MaxSteps > 0 {
		loop.MaxSteps, hasAny = Int(cfg.MaxSteps), true
	}
	// Include token budget cap when positive.
	if cfg.MaxTokens > 0 {
		loop.MaxTokens, hasAny = Int(cfg.MaxTokens), true
	}
	// Include parallel tool execution cap when positive.
	if cfg.MaxToolConcurrency > 0 {
		loop.MaxToolConcurrency, hasAny = Int(cfg.MaxToolConcurrency), true
	}
	// Include repeated identical tool-call guardrail threshold when positive.
	if cfg.DoomLoopThreshold > 0 {
		loop.DoomLoopThreshold, hasAny = Int(cfg.DoomLoopThreshold), true
	}
	// Copy CompactionConfig with a valid default TriggerRatio (0.8) if omitted while enabled.
	if cfg.Compaction != nil {
		cp := *cfg.Compaction
		// Default triggerRatio to 0.8 so enabled compaction satisfies (0, 1] validation.
		if cp.Enabled && cp.TriggerRatio <= 0 {
			cp.TriggerRatio = 0.8
		}
		loop.Compaction, hasAny = &cp, true
	}
	// Omit empty loop block when no loop options were set.
	if !hasAny {
		return nil
	}
	return &loop
}

// ensureReferencedSkillsAndSandboxes populates default skill and sandbox specs so cross-reference validation succeeds.
func ensureReferencedSkillsAndSandboxes(doc *IRDocument, skills, sandboxes []string) {
	for _, sk := range skills {
		trimmed := strings.TrimSpace(sk)
		// Skip blank skill names.
		if trimmed == "" {
			continue
		}
		// Allocate doc.Skills lazily when an agent declares skill names.
		if doc.Skills == nil {
			doc.Skills = make(map[string]IRSkillSpec)
		}
		// Seed a default skill path when not already declared.
		if _, exists := doc.Skills[trimmed]; !exists {
			doc.Skills[trimmed] = IRSkillSpec{
				Name:        trimmed,
				Description: "Skill " + trimmed,
				Path:        "skills/" + trimmed + "/SKILL.md",
			}
		}
	}
	for _, sb := range sandboxes {
		trimmed := strings.TrimSpace(sb)
		// Skip blank sandbox names.
		if trimmed == "" {
			continue
		}
		// Allocate doc.Sandboxes lazily when an agent declares sandbox names.
		if doc.Sandboxes == nil {
			doc.Sandboxes = make(map[string]IRSandboxSpec)
		}
		// Seed a default local sandbox spec when not already declared.
		if _, exists := doc.Sandboxes[trimmed]; !exists {
			doc.Sandboxes[trimmed] = IRSandboxSpec{Name: trimmed, Provider: "local"}
		}
	}
}

// lowerGraph lowers g and all of its agent or tool nodes into doc.
func (r *Registry) lowerGraph(doc *IRDocument, g *Graph) error {
	cfg := g.Config()
	nodes := make(map[string]IRGraphNodeSpec, len(cfg.Nodes))
	for nodeID, rawNode := range cfg.Nodes {
		spec, err := r.lowerSingleGraphNode(doc, nodeID, rawNode)
		// Propagate node lowering errors immediately.
		if err != nil {
			return err
		}
		nodes[nodeID] = spec
	}
	edges := make([]IRGraphEdgeSpec, 0, len(cfg.Edges))
	for _, e := range cfg.Edges {
		edges = append(edges, IRGraphEdgeSpec{
			Source:     e.Source,
			Target:     e.Target,
			Route:      optStringPtr(e.Route),
			RouteValue: e.RouteValue,
		})
	}
	doc.Graphs = map[string]IRGraphSpec{
		g.Name(): {
			Name:           g.Name(),
			Description:    optStringPtr(cfg.Description),
			MaxConcurrency: optPosIntPtr(cfg.MaxConcurrency),
			OutputSchema:   cfg.OutputSchema,
			Nodes:          nodes,
			Edges:          edges,
		},
	}
	return nil
}

// lowerSingleGraphNode converts one GraphConfig.Nodes entry into an IRGraphNodeSpec.
func (r *Registry) lowerSingleGraphNode(doc *IRDocument, nodeID string, rawNode any) (IRGraphNodeSpec, error) {
	// Map *Agent, *ToolDef, and JoinNode markers to canonical IR node kinds.
	switch item := rawNode.(type) {
	case *Agent:
		r.lowerAgentTree(doc, item)
		return IRGraphNodeSpec{Kind: "agent", Ref: String(item.Name())}, nil
	case *ToolDef:
		return IRGraphNodeSpec{Kind: "unit", Ref: String(item.Name())}, nil
	case *RemoteAgent:
		return IRGraphNodeSpec{Kind: "unit", Ref: String(item.Name())}, nil
	case JoinNodeDef, *JoinNodeDef:
		return IRGraphNodeSpec{Kind: "join"}, nil
	case string:
		// A name refers to an agent outside this file, such as one in subagents/.
		return IRGraphNodeSpec{Kind: "agent", Ref: String(strings.TrimSpace(item))}, nil
	default:
		return IRGraphNodeSpec{}, fmt.Errorf("harnest: unsupported graph node %q of type %T", nodeID, rawNode)
	}
}

// populateRegisteredIR lowers registered models, tools, tasks, crons, MCP servers, and extensions into doc.
func (r *Registry) populateRegisteredIR(doc *IRDocument, hasRoot bool) {
	r.mu.RLock()
	defer r.mu.RUnlock()

	// Lower extension-contributed subagents only when a root entrypoint is present; omit agents when root == nil.
	if hasRoot {
		for _, sub := range r.subagents {
			r.lowerAgentTree(doc, sub)
		}
	}
	// Populate models map when models were registered or when root agents exist.
	if len(r.models) > 0 && (hasRoot || len(r.extensions) > 0) {
		doc.Models = make(map[string]IRModelSpec, len(r.models))
		for id, m := range r.models {
			doc.Models[id] = buildIRModelSpec(m.Config())
		}
	}
	r.populateUnitsAndExtensionsLocked(doc)
	r.attachFolderToolsLocked(doc)
	// ConfigureApp is independent of whether a Go entrypoint or a mixed-language root owns the app.
	if cfg := r.appConfig; cfg != nil {
		doc.DataModels, doc.RemoteAgents = cfg.DataModels, cfg.RemoteAgents
		// A lifecycle-only configuration has no root to initialize its runtime.
		if doc.Runtime == nil {
			doc.Runtime = &IRRuntimeSpec{}
		}
		doc.Runtime.AppRuntimeOptions = cfg.Runtime
	}
	r.populateRuntimeAndSandboxesLocked(doc)
	r.populateLifecycleLocked(doc)
}

// attachFolderToolsLocked attaches folder-discovered Go tools, sandboxes, and MCP servers onto root or subagent specs.
func (r *Registry) attachFolderToolsLocked(doc *IRDocument) {
	// Attach root folder tools, sandboxes, and MCP servers onto the root agent when entrypoint targets an agent.
	if doc.Entrypoint != nil && doc.Entrypoint.Kind == "agent" {
		if root, ok := doc.Agents[doc.Entrypoint.ID]; ok {
			root.Tools = appendUniqueNonEmpty(root.Tools, r.folderTools...)
			root.Sandboxes = appendUniqueNonEmpty(root.Sandboxes, r.folderSandboxes...)
			root.MCP = appendUniqueNonEmpty(root.MCP, r.folderMCP...)
			doc.Agents[doc.Entrypoint.ID] = root
		}
	}
	for subID, tools := range r.subagentTools {
		// Attach subagent-local Go tools when the subagent spec is already lowered in doc.Agents.
		if sub, ok := doc.Agents[subID]; ok {
			sub.Tools = appendUniqueNonEmpty(sub.Tools, tools...)
			doc.Agents[subID] = sub
		}
	}
	for subID, sandboxes := range r.subagentSandboxes {
		// Attach subagent-local Go sandboxes strictly to the owning subagent spec.
		if sub, ok := doc.Agents[subID]; ok {
			sub.Sandboxes = appendUniqueNonEmpty(sub.Sandboxes, sandboxes...)
			doc.Agents[subID] = sub
		}
	}
}

// populateRuntimeAndSandboxesLocked lowers registered SandboxConfigs and ServerConfig into doc.
func (r *Registry) populateRuntimeAndSandboxesLocked(doc *IRDocument) {
	if len(r.sandboxConfigs) > 0 {
		// Initialize doc.Sandboxes lazily when explicit sandbox profiles were registered.
		if doc.Sandboxes == nil {
			doc.Sandboxes = make(map[string]IRSandboxSpec, len(r.sandboxConfigs))
		}
		for name, sb := range r.sandboxConfigs {
			doc.Sandboxes[name] = buildIRSandboxSpec(sb)
		}
	}
	if r.serverCfg == nil {
		return
	}
	// Ensure doc.Runtime exists before attaching server specs.
	if doc.Runtime == nil {
		doc.Runtime = &IRRuntimeSpec{Python: IRPythonRuntimeSpec{Required: false, Packaging: "none"}}
	}
	doc.Runtime.Server = buildIRServerSpec(*r.serverCfg)
}

// buildIRSandboxSpec converts a SandboxConfig into IRSandboxSpec including language, network rules, and budget.
func buildIRSandboxSpec(cfg SandboxConfig) IRSandboxSpec {
	spec := IRSandboxSpec{
		Name:           cfg.Name,
		Provider:       cfg.Provider,
		Language:       optStringPtr(cfg.Language),
		Image:          optStringPtr(cfg.Image),
		TimeoutSeconds: optPosIntPtr(cfg.TimeoutSeconds),
		MaxOutputBytes: optPosInt64Ptr(cfg.MaxOutputBytes),
		Budget:         cfg.Budget,
	}
	// Project structured network egress policy when configured.
	if cfg.Network != nil {
		bpn := cfg.Network.BlockPrivateNetworks
		spec.Network = &IRSandboxNetworkPolicySpec{
			Mode:                 cfg.Network.Mode,
			AllowedHosts:         append([]string(nil), cfg.Network.AllowedHosts...),
			AllowedPorts:         append([]int(nil), cfg.Network.AllowedPorts...),
			BlockPrivateNetworks: &bpn,
		}
	}
	return spec
}

// buildIRServerSpec converts a ServerConfig into IRServerRuntimeSpec.
func buildIRServerSpec(cfg ServerConfig) *IRServerRuntimeSpec {
	var reqTimeout *float64
	// Emit positive requestTimeoutSeconds when configured.
	if cfg.RequestTimeoutSeconds > 0 {
		reqTimeout = Float64(cfg.RequestTimeoutSeconds)
	}
	return &IRServerRuntimeSpec{
		A2A:                    cfg.A2A,
		AGUI:                   cfg.AGUI,
		Live:                   cfg.Live,
		OpenAPI:                cfg.OpenAPI,
		Playground:             cfg.Playground,
		Host:                   optStringPtr(cfg.Host),
		Port:                   optPosIntPtr(cfg.Port),
		AllowRemote:            cfg.AllowRemote,
		MaxRequestBytes:        optPosInt64Ptr(cfg.MaxRequestBytes),
		MaxConcurrentRequests:  optPosIntPtr(cfg.MaxConcurrentRequests),
		RequestTimeoutSeconds:  reqTimeout,
		AgentPrincipal:         optStringPtr(cfg.AgentPrincipal),
		Feedback:               cfg.Feedback,
		OnlineEval:             cfg.OnlineEval,
		ProtectedStatePrefixes: append([]string(nil), cfg.ProtectedStatePrefixes...),
		TLS:                    cfg.TLS,
		CORS:                   cfg.CORS,
	}
}

// populateUnitsAndExtensionsLocked lowers registered tools, tasks, crons, MCP servers, and extensions into doc.
func (r *Registry) populateUnitsAndExtensionsLocked(doc *IRDocument) {
	r.populateCallableUnitsLocked(doc)
	r.populateMCPAndExtensionsLocked(doc)
}

// populateCallableUnitsLocked lowers registered tools, tasks, and crons into doc.
func (r *Registry) populateCallableUnitsLocked(doc *IRDocument) {
	// Emit tools map when one or more tools are registered.
	if len(r.tools) > 0 {
		doc.Tools = make(map[string]IRToolSpec, len(r.tools))
		for name, t := range r.tools {
			doc.Tools[name] = buildIRToolSpec(t)
		}
	}
	// Emit tasks map when one or more tasks are registered.
	if len(r.tasks) > 0 {
		doc.Tasks = make(map[string]IRTaskSpec, len(r.tasks))
		for name, t := range r.tasks {
			doc.Tasks[name] = buildIRTaskSpec(t)
		}
	}
	// Emit crons map when one or more cron schedules are registered.
	if len(r.crons) > 0 {
		doc.Crons = make(map[string]IRCronSpec, len(r.crons))
		for name, c := range r.crons {
			doc.Crons[name] = buildIRCronSpec(c)
		}
	}
	// Emit hooks map when one or more private hook units are registered.
	if len(r.hookUnits) > 0 {
		doc.Hooks = make(map[string]IRHookUnitSpec, len(r.hookUnits))
		for name, h := range r.hookUnits {
			doc.Hooks[name] = IRHookUnitSpec{
				Name:           h.name,
				Description:    optStringPtr(h.description),
				Runtime:        IRUnitRuntimeSpec{Kind: "native_go", Symbol: String(h.name)},
				TimeoutSeconds: durationToSecondsPtr(h.timeout),
			}
		}
	}
}

// populateMCPAndExtensionsLocked lowers registered MCP servers and extensions into doc.
func (r *Registry) populateMCPAndExtensionsLocked(doc *IRDocument) {
	// Emit MCP servers map when one or more servers are registered.
	if len(r.mcpServers) > 0 {
		doc.MCPServers = make(map[string]IRMCPServerSpec, len(r.mcpServers))
		for name, srv := range r.mcpServers {
			doc.MCPServers[name] = buildIRMCPServerSpec(srv.Config())
		}
	}
	// Emit extensions map when one or more extensions are registered.
	if len(r.extensions) > 0 {
		doc.Extensions = make(map[string]IRExtensionSpec, len(r.extensions))
		for name, ext := range r.extensions {
			doc.Extensions[name] = buildIRExtensionSpec(ext)
		}
	}
}

// buildIRModelSpec converts a ModelConfig into a canonical IRModelSpec without literal secrets.
func buildIRModelSpec(cfg ModelConfig) IRModelSpec {
	spec := IRModelSpec{
		Provider:        cfg.Provider,
		Model:           cfg.Model,
		ModelEnv:        optStringPtr(cfg.ModelEnv),
		BaseURL:         optStringPtr(cfg.BaseURL),
		BaseURLEnv:      optStringPtr(cfg.BaseURLEnv),
		APIKeyEnv:       optStringPtr(cfg.APIKeyEnv),
		APIStyle:        cfg.APIStyle,
		Thinking:        cloneBoolPtr(cfg.Thinking),
		ThinkingEnabled: cloneBoolPtr(cfg.ThinkingEnabled),
		ThinkingBudget:  cloneIntPtr(cfg.ThinkingBudget),
		ReasoningEffort: optStringPtr(cfg.ReasoningEffort),
		PromptCache:     cloneBoolPtr(cfg.PromptCache),
		HeadersEnv:      cloneStringMap(cfg.HeadersEnv),
		TLS:             cfg.TLS,
	}
	// Emit generation block only when at least one sampling override is configured.
	if cfg.Temperature != nil || cfg.MaxOutputTokens != nil || cfg.TopP != nil {
		spec.Generation = &IRGenerationSpec{
			Temperature:     cfg.Temperature,
			MaxOutputTokens: cfg.MaxOutputTokens,
			TopP:            cfg.TopP,
		}
	}
	// Emit retry block only when explicit retry limits were configured.
	if cfg.MaxAttempts > 0 || cfg.InitialBackoffMs > 0 {
		spec.Retry = &IRRetrySpec{
			MaxAttempts:      optPosIntPtr(cfg.MaxAttempts),
			InitialBackoffMs: optPosIntPtr(cfg.InitialBackoffMs),
		}
	}
	return spec
}

// buildIRToolSpec converts a ToolDef into a canonical IRToolSpec.
func buildIRToolSpec(t *ToolDef) IRToolSpec {
	return IRToolSpec{
		Name:         t.name,
		Description:  optStringPtr(t.description),
		InputSchema:  t.inputSchema,
		OutputSchema: t.outputSchema,
		Runtime:      IRUnitRuntimeSpec{Kind: "native_go", Symbol: String(t.name)},
		Options:      buildIRToolOptions(t),
	}
}

// buildIRToolOptions builds IRToolOptionsSpec only when at least one non-default tool option is set.
func buildIRToolOptions(t *ToolDef) *IRToolOptionsSpec {
	opts := &IRToolOptionsSpec{
		Approval:                 optStringPtr(t.approval),
		OnDeny:                   optStringPtr(t.onDeny),
		Permission:               optStringPtr(t.permission),
		Durable:                  t.durable,
		TimeoutSeconds:           durationToSecondsPtr(t.timeout),
		ApprovalTimeoutSeconds:   optPosIntPtr(t.approvalTimeoutSeconds),
		ClientToolTimeoutSeconds: optPosIntPtr(t.clientToolTimeoutSecs),
		// Private input tools are always client-collected even when constructed via chained options.
		ClientTool:           t.clientTool || t.privateInput,
		PrivateInput:         t.privateInput,
		PrivateInputResponse: optStringPtr(t.privateInputResponse),
	}
	// Omit options block completely when every flag remains at its default zero value.
	if isEmptyToolOptions(opts) {
		return nil
	}
	return opts
}

// isEmptyToolOptions reports whether every flag and pointer on opts is unset.
func isEmptyToolOptions(opts *IRToolOptionsSpec) bool {
	// Guard against nil option structs.
	if opts == nil {
		return true
	}
	return !hasToolOptionFlags(opts) && !hasToolOptionStrings(opts) && !hasToolOptionInts(opts)
}

// hasToolOptionFlags reports whether any boolean tool option flag is enabled.
func hasToolOptionFlags(opts *IRToolOptionsSpec) bool {
	return opts.Durable || opts.ClientTool || opts.PrivateInput
}

// hasToolOptionStrings reports whether any string pointer tool option is populated.
func hasToolOptionStrings(opts *IRToolOptionsSpec) bool {
	return opts.Approval != nil || opts.OnDeny != nil || opts.Permission != nil || opts.PrivateInputResponse != nil
}

// hasToolOptionInts reports whether any timeout pointer tool option is populated.
func hasToolOptionInts(opts *IRToolOptionsSpec) bool {
	return opts.TimeoutSeconds != nil || opts.ApprovalTimeoutSeconds != nil || opts.ClientToolTimeoutSeconds != nil
}

// buildIRTaskSpec converts a TaskDef into a canonical IRTaskSpec.
func buildIRTaskSpec(t *TaskDef) IRTaskSpec {
	retries := t.maxRetries
	return IRTaskSpec{
		Name:           t.name,
		Description:    optStringPtr(t.description),
		InputSchema:    t.inputSchema,
		Runtime:        IRUnitRuntimeSpec{Kind: "native_go", Symbol: String(t.name)},
		Queue:          t.queue,
		MaxRetries:     &retries,
		Durable:        t.durable,
		TimeoutSeconds: durationToSecondsPtr(t.timeout),
	}
}

// buildIRCronSpec converts a CronDef into a canonical IRCronSpec.
func buildIRCronSpec(c *CronDef) IRCronSpec {
	retries := c.maxRetries
	spec := IRCronSpec{
		Name:           c.name,
		Description:    optStringPtr(c.description),
		Schedule:       c.schedule,
		Dynamic:        c.dynamic,
		AgentManaged:   c.agentManaged,
		AgentTurn:      c.agentTurn,
		Queue:          c.queue,
		MaxRetries:     &retries,
		Durable:        c.durable,
		TimeoutSeconds: durationToSecondsPtr(c.timeout),
	}
	// Turn targets do not export a native symbol or task. A task alias inherits retry settings.
	if c.dynamic && !c.retriesSet {
		spec.MaxRetries = nil
	}
	// A prompt or missing task declaration cannot fall back to an implicit native symbol.
	if c.agentTurn || (c.dynamic && c.taskName == "") {
		return spec
	}
	// Emit either task reference (for CronTask) or native_go runtime (for inline Cron).
	if strings.TrimSpace(c.taskName) != "" {
		spec.Task = String(c.taskName)
	} else {
		// Inline Cron handlers execute directly as native_go symbols.
		spec.Runtime = &IRUnitRuntimeSpec{Kind: "native_go", Symbol: String(c.name)}
	}
	return spec
}

// buildIRMCPServerSpec converts an MCPConfig into a canonical IRMCPServerSpec.
func buildIRMCPServerSpec(cfg MCPConfig) IRMCPServerSpec {
	return IRMCPServerSpec{
		Transport:             cfg.Transport,
		URL:                   optStringPtr(cfg.URL),
		Command:               append([]string(nil), cfg.Command...),
		Cwd:                   optStringPtr(cfg.Cwd),
		Env:                   cloneStringMap(cfg.Env),
		HeadersEnv:            cloneStringMap(cfg.HeadersEnv),
		Prefix:                optStringPtr(cfg.Prefix),
		AllowTools:            append([]string(nil), cfg.AllowTools...),
		DenyTools:             append([]string(nil), cfg.DenyTools...),
		TimeoutSeconds:        optPosIntPtr(cfg.TimeoutSeconds),
		SSEReadTimeoutSeconds: optPosIntPtr(cfg.SSEReadTimeoutSeconds),
		Approval:              buildIRMCPApproval(cfg),
		Permission:            optStringPtr(cfg.Permission),
		ToolPermissions:       cloneStringMap(cfg.ToolPermissions),
		Resources:             cfg.Resources,
		ResourcesAllow:        append([]string(nil), cfg.ResourcesAllow...),
		Prompts:               cfg.Prompts,
		PromptsAllow:          append([]string(nil), cfg.PromptsAllow...),
		Subscriptions:         append([]string(nil), cfg.Subscriptions...),
		OpenAPISpec:           optStringPtr(cfg.OpenAPISpec),
		MaxContentBytes:       optPosInt64Ptr(cfg.MaxContentBytes),
		OAuth:                 buildIRMCPOAuth(cfg.OAuth),
	}
}

// buildIRMCPOAuth converts an optional Go SDK MCPOAuthConfig into canonical IRMCPOAuthSpec.
func buildIRMCPOAuth(oauth *MCPOAuthConfig) *IRMCPOAuthSpec {
	// Omit oauth from IR when the server does not configure user OAuth 2.1.
	if oauth == nil {
		return nil
	}
	var enabled *bool
	// Copy explicit Enabled pointer so caller mutations cannot alter serialized IR.
	if oauth.Enabled != nil {
		v := *oauth.Enabled
		enabled = &v
	}
	return &IRMCPOAuthSpec{
		Enabled:          enabled,
		Scopes:           append([]string(nil), oauth.Scopes...),
		ClientID:         optStringPtr(oauth.ClientID),
		ClientSecretEnv:  optStringPtr(oauth.ClientSecretEnv),
		AuthorizationURL: optStringPtr(oauth.AuthorizationURL),
		TokenURL:         optStringPtr(oauth.TokenURL),
		RegistrationURL:  optStringPtr(oauth.RegistrationURL),
		RedirectURL:      optStringPtr(oauth.RedirectURL),
		Resource:         optStringPtr(oauth.Resource),
	}
}

// buildIRMCPApproval constructs an IRApprovalSpec preserving OnDeny policies alongside scalar approval prompts.
func buildIRMCPApproval(cfg MCPConfig) *IRApprovalSpec {
	// Return explicit structured approval spec directly when supplied by the caller.
	if cfg.ApprovalSpec != nil {
		cp := *cfg.ApprovalSpec
		cp.Tools = append([]string(nil), cfg.ApprovalSpec.Tools...)
		return &cp
	}
	msg := optStringPtr(cfg.Approval)
	onDeny := optStringPtr(cfg.ApprovalOnDeny)
	// Omit approval when neither message nor denial policy is set.
	if msg == nil && onDeny == nil {
		return nil
	}
	return &IRApprovalSpec{
		Required: true,
		Message:  msg,
		OnDeny:   onDeny,
		scalar:   onDeny == nil,
	}
}

// buildIRExtensionSpec converts an Extension into a canonical IRExtensionSpec.
func buildIRExtensionSpec(ext *Extension) IRExtensionSpec {
	contributes := map[string][]string{}
	// Record contributed tool names when non-empty.
	if tools := collectNamedIDs(ext.tools); len(tools) > 0 {
		contributes["tools"] = tools
	}
	// Record contributed MCP server names when non-empty.
	if mcp := collectNamedIDs(ext.mcpServers); len(mcp) > 0 {
		contributes["mcp"] = mcp
	}
	// Record contributed subagent names when non-empty.
	if subs := collectNamedIDs(ext.subagents); len(subs) > 0 {
		contributes["subagents"] = subs
	}
	// Omit empty contributes map so JSON output omits "contributes" when unused.
	if len(contributes) == 0 {
		contributes = nil
	}
	return IRExtensionSpec{
		Name:         ext.name,
		Version:      ext.version,
		Path:         ext.path,
		Language:     "go",
		Entrypoint:   ext.entrypoint,
		Requires:     append([]string(nil), ext.requires...),
		Capabilities: append([]string(nil), ext.capabilities...),
		Contributes:  contributes,
	}
}

// buildCapabilities snapshots all registered hooks, model lifecycles, stores, routes, and providers on r.
func (r *Registry) buildCapabilities() AppCapabilities {
	r.mu.RLock()
	defer r.mu.RUnlock()

	phases := make([]string, 0, len(r.hooks))
	var phaseCounts map[string]int
	for phase, list := range r.hooks {
		// Include only phases with at least one registered listener.
		if len(list) > 0 {
			phases = append(phases, phase)
			// Emit phaseCounts lazily so empty registries omit the optional map.
			if phaseCounts == nil {
				phaseCounts = make(map[string]int, len(r.hooks))
			}
			phaseCounts[phase] = len(list)
		}
	}
	sort.Strings(phases)

	resources := make([]string, 0, len(r.resources))
	for _, nr := range r.resources {
		resources = append(resources, nr.name)
	}

	return AppCapabilities{
		Phases:             phases,
		SessionStore:       r.sessionStore != nil,
		ProtectedStateKeys: nonNilStrings(r.protectedStateKeys),
		AssetStore:         r.assetStore != nil,
		MemoryStore:        r.memoryStore != nil,
		DurabilityStore:    r.durabilityStore != nil,
		DurabilityCodec:    r.durabilityCodec != nil,
		CustomStores:       sortedMapKeys(r.customStores),
		CredentialProvider: r.credentialProvider != nil || r.scopedCredentialProvider != nil,
		SkillSources:       sortedMapKeys(r.skillSources),
		HTTPRoutes:         nonNilStrings(r.httpRoutes),
		OutputPolicy:       cloneOutputPolicy(r.outputPolicy),
		FeedbackConfig:     cloneFeedbackConfig(r.feedbackCfg),
		TelemetryExporter:  r.telemetryExporter != nil,
		Resources:          resources,
		SandboxProviders:   sortedMapKeys(r.sandboxProviders),
		PhaseCounts:        phaseCounts,
	}
}

// collectNamedIDs extracts unique non-empty Name() identifiers in authored order, skipping nil pointers.
func collectNamedIDs[T any, P interface {
	*T
	Name() string
}](items []P) []string {
	var names []string
	for _, item := range items {
		// Skip nil element pointers cleanly.
		if item != nil {
			names = appendUniqueNonEmpty(names, item.Name())
		}
	}
	return names
}

// durationToSecondsPtr converts positive durations to whole-second *int values (minimum 1s).
func durationToSecondsPtr(d time.Duration) *int {
	// Omit unset durations.
	if d <= 0 {
		return nil
	}
	secs := int(d.Round(time.Second) / time.Second)
	// Clamp sub-second positive durations to 1s so agent-ir >= 1 validation holds.
	if secs < 1 {
		secs = 1
	}
	return Int(secs)
}

// optStringPtr returns nil for blank strings and a heap pointer otherwise.
func optStringPtr(val string) *string {
	// Omit empty strings in pointer-optional IR fields.
	if strings.TrimSpace(val) == "" {
		return nil
	}
	return String(val)
}

// nonNilStrings returns a cloned non-nil string slice so JSON marshals empty slices as [].
func nonNilStrings(in []string) []string {
	// Allocate an empty slice when in is nil.
	if len(in) == 0 {
		return []string{}
	}
	return append([]string(nil), in...)
}

// sortedMapKeys returns sorted keys of m as a non-nil []string.
func sortedMapKeys[V any](m map[string]V) []string {
	out := make([]string, 0, len(m))
	for k := range m {
		out = append(out, k)
	}
	sort.Strings(out)
	return out
}

// cloneOutputPolicy returns a defensive copy of p when non-nil.
func cloneOutputPolicy(p *OutputPolicy) *OutputPolicy {
	// Preserve nil so JSON marshals unset policies as null.
	if p == nil {
		return nil
	}
	cp := *p
	return &cp
}

// cloneFeedbackConfig returns a defensive copy of c when non-nil.
func cloneFeedbackConfig(c *FeedbackConfig) *FeedbackConfig {
	// Preserve nil so JSON marshals unset feedback configs as null.
	if c == nil {
		return nil
	}
	cp := *c
	cp.Form = cloneAnyMap(c.Form)
	return &cp
}
