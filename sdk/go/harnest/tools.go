// Tool, client tool, queued task, cron schedule, and MCP server authoring definitions for Harnest by Fused.
package harnest

import (
	"encoding/json"
	"strings"
	"time"

	"github.com/usefused/harnest/sdk/go/internal/unit"
)

// dynamicUnitInput wraps arbitrary Go input types in a struct so unit.Tool and unit.Task accept structs and maps uniformly.
type dynamicUnitInput[In any] struct {
	value In
}

// UnmarshalJSON decodes raw JSON bytes directly into the wrapped Go input type In.
func (d *dynamicUnitInput[In]) UnmarshalJSON(raw []byte) error {
	return json.Unmarshal(raw, &d.value)
}

// ToolDef declares a model-callable Go tool or schema-only client tool.
type ToolDef struct {
	name                   string
	description            string
	inputSchema            map[string]any
	outputSchema           map[string]any
	approval               string
	onDeny                 string
	durable                bool
	timeout                time.Duration
	clientTool             bool
	privateInput           bool
	privateInputResponse   string
	permission             string
	approvalTimeoutSeconds int
	clientToolTimeoutSecs  int
	unitDef                *unit.Definition
}

// Tool declares a server-executed Go tool whose input schema is reflected from In.
func Tool[In any](name, description string, fn func(*Ctx, In) (any, error)) *ToolDef {
	trimmed := strings.TrimSpace(name)
	def := NewTool(fn).WithDescription(description)
	def.name = trimmed
	// Ensure unit describe validation always sees a non-empty description string.
	if def.unitDef != nil {
		def.unitDef.Description(nonEmptyText(description, trimmed))
	}
	DefaultRegistry().RegisterTool(def)
	return def
}

// ClientTool declares a schema-only client/browser tool matching Python's @client_tool decorator.
func ClientTool[In any](name, description string) *ToolDef {
	def := NewClientTool[In]().WithDescription(description)
	def.name = strings.TrimSpace(name)
	DefaultRegistry().RegisterTool(def)
	return def
}

// Name returns the tool's registered identifier.
func (t *ToolDef) Name() string {
	// Return empty string safely on nil receivers.
	if t == nil {
		return ""
	}
	return t.name
}

// Description returns the tool's model-visible description text.
func (t *ToolDef) Description() string {
	// Return empty string safely on nil receivers.
	if t == nil {
		return ""
	}
	return t.description
}

// InputSchema returns the reflected JSON Schema describing the tool's input parameters.
func (t *ToolDef) InputSchema() map[string]any {
	// Return nil safely on nil receivers.
	if t == nil {
		return nil
	}
	return t.inputSchema
}

// IsClientTool reports whether the tool executes on the client session rather than the server bridge.
func (t *ToolDef) IsClientTool() bool {
	return t != nil && t.clientTool
}

// Approval requires human confirmation with prompt before invoking this tool.
func (t *ToolDef) Approval(prompt string) *ToolDef {
	// Guard against nil receivers in fluent chains.
	if t == nil {
		return nil
	}
	t.approval = prompt
	// Mirror approval onto the underlying unit definition when server-backed.
	if t.unitDef != nil && prompt != "" {
		t.unitDef.Approval(prompt)
	}
	return t
}

// OnDeny configures denial behavior ("tell_model" or "end_run") when pre-call approval is rejected.
func (t *ToolDef) OnDeny(policy string) *ToolDef {
	// Guard against nil receivers in fluent chains.
	if t == nil {
		return nil
	}
	t.onDeny = strings.TrimSpace(policy)
	// Sync end_run flag onto the backing unit definition when present.
	if t.unitDef != nil && t.onDeny == "end_run" {
		t.unitDef.EndRunOnDeny()
	}
	return t
}

// EndRunOnDeny terminates the agent run immediately when pre-call approval is denied.
func (t *ToolDef) EndRunOnDeny() *ToolDef {
	return t.OnDeny("end_run")
}

// Durable marks the tool for durable replay journaling across restarts and continuations.
func (t *ToolDef) Durable() *ToolDef {
	// Guard against nil receivers in fluent chains.
	if t == nil {
		return nil
	}
	t.durable = true
	// Propagate durability metadata to the underlying unit definition when server-backed.
	if t.unitDef != nil {
		t.unitDef.Durable()
	}
	return t
}

// Timeout bounds a single execution of this tool.
func (t *ToolDef) Timeout(d time.Duration) *ToolDef {
	// Ignore nil receivers or non-positive durations safely.
	if t == nil || d <= 0 {
		return t
	}
	t.timeout = d
	// Propagate positive timeout bounds to the backing unit definition when server-backed.
	if t.unitDef != nil {
		t.unitDef.Timeout(d)
	}
	return t
}

// OnResume attaches the continuation callback invoked after mid-call Ctx.RequestApproval completes.
func (t *ToolDef) OnResume(fn func(*Ctx, Resumption) (any, error)) *ToolDef {
	// Client tools have no server unit handler, so ignore nil receivers or nil unitDefs.
	if t == nil || t.unitDef == nil || fn == nil {
		return t
	}
	t.unitDef.OnResume(fn)
	return t
}

// WithOutputSchema attaches an optional JSON Schema describing structured tool return values.
func (t *ToolDef) WithOutputSchema(schema map[string]any) *ToolDef {
	// Guard against nil receivers in fluent chains.
	if t == nil {
		return nil
	}
	t.outputSchema = schema
	return t
}

// Permission declares the Agent Runtime Principal permission required to expose and invoke this tool.
func (t *ToolDef) Permission(perm string) *ToolDef {
	// Guard against nil receivers in fluent chains.
	if t == nil {
		return nil
	}
	trimmed := strings.TrimSpace(perm)
	t.permission = trimmed
	// Mirror non-empty permission metadata onto server-backed unit definitions.
	if t.unitDef != nil && trimmed != "" {
		t.unitDef.Permission(trimmed)
	}
	return t
}

// ApprovalTimeout sets the TTL in seconds for pending human approval waits on this tool.
func (t *ToolDef) ApprovalTimeout(seconds int) *ToolDef {
	// Ignore nil receivers or non-positive durations safely.
	if t == nil || seconds <= 0 {
		return t
	}
	t.approvalTimeoutSeconds = seconds
	// Mirror approval timeout onto server-backed unit definitions.
	if t.unitDef != nil {
		t.unitDef.ApprovalTimeout(seconds)
	}
	return t
}

// ClientToolTimeout sets the TTL in seconds for pending client-hosted tool waits.
func (t *ToolDef) ClientToolTimeout(seconds int) *ToolDef {
	// Ignore nil receivers or non-positive durations safely.
	if t == nil || seconds <= 0 {
		return t
	}
	t.clientToolTimeoutSecs = seconds
	// Mirror client-tool timeout onto server-backed unit definitions.
	if t.unitDef != nil {
		t.unitDef.ClientToolTimeout(seconds)
	}
	return t
}

// PrivateInput marks this tool as a one-shot secret-excluded client input tool.
func (t *ToolDef) PrivateInput() *ToolDef {
	// Guard against nil receivers in fluent chains.
	if t == nil {
		return nil
	}
	// Private input is always collected by the client UI rather than a server handler.
	t.clientTool = true
	t.privateInput = true
	return t
}

// PrivateInputResponse marks this tool as a private input and sets the canned confirmation message returned to the model.
func (t *ToolDef) PrivateInputResponse(msg string) *ToolDef {
	// Guard against nil receivers in fluent chains.
	if t == nil {
		return nil
	}
	// Private input is always collected by the client UI rather than a server handler.
	t.clientTool = true
	t.privateInput = true
	t.privateInputResponse = strings.TrimSpace(msg)
	return t
}

// IsPrivateInput reports whether this tool collects one-shot secret-excluded client input.
func (t *ToolDef) IsPrivateInput() bool {
	return t != nil && t.privateInput
}

// unitRegistration wraps the tool's backing unit.Definition as a named unit.Registration.
func (t *ToolDef) unitRegistration() (unit.Registration, bool) {
	// Schema-only client tools do not participate in server unit dispatch.
	if t == nil || t.clientTool || t.unitDef == nil {
		return unit.Registration{}, false
	}
	return unit.Named(t.name, t.unitDef).WithDoc(nonEmptyText(t.description, t.name)), true
}

// TaskDef declares a queued background task unit.
type TaskDef struct {
	name        string
	description string
	inputSchema map[string]any
	queue       string
	maxRetries  int
	durable     bool
	timeout     time.Duration
	unitDef     *unit.Definition
}

// Task declares a queued background task with default queue "default" and 3 retries.
func Task[In any](name, description string, fn func(*Ctx, In) (any, error)) *TaskDef {
	trimmed := strings.TrimSpace(name)
	def := NewTask(fn).Description(description)
	def.name = trimmed
	// Ensure unit describe validation always sees a non-empty description string.
	if def.unitDef != nil {
		def.unitDef.Description(nonEmptyText(description, trimmed))
	}
	DefaultRegistry().RegisterTask(def)
	return def
}

// Name returns the task's registered identifier.
func (t *TaskDef) Name() string {
	// Guard against nil receivers.
	if t == nil {
		return ""
	}
	return t.name
}

// Run invokes a declared task directly from a tool with typed or JSON-compatible input.
func (t *TaskDef) Run(ctx *Ctx, input any) (any, error) {
	_, fn := t.CronTask()
	return fn.Run(ctx, input)
}

// CronTask identifies a registered task or supplies an unregistered handler for a live callback.
func (t *TaskDef) CronTask() (string, *unit.Definition) {
	// A typed nil must never create an empty job.
	if t == nil {
		return "", nil
	}
	return t.name, t.unitDef
}

// Queue assigns the named work queue for this background task.
func (t *TaskDef) Queue(q string) *TaskDef {
	// Guard against nil receivers or blank queue names.
	if t == nil || strings.TrimSpace(q) == "" {
		return t
	}
	t.queue = strings.TrimSpace(q)
	// Sync queue assignment onto the backing unit definition.
	if t.unitDef != nil {
		t.unitDef.Queue(t.queue)
	}
	return t
}

// MaxRetries sets automatic retry attempts (0..100) for failed task executions.
func (t *TaskDef) MaxRetries(n int) *TaskDef {
	// Guard against nil receivers.
	if t == nil {
		return nil
	}
	t.maxRetries = n
	// Sync valid retry bounds onto the backing unit definition.
	if t.unitDef != nil && n >= 0 && n <= 100 {
		t.unitDef.MaxRetries(n)
	}
	return t
}

// Durable marks the task for durable execution tracking.
func (t *TaskDef) Durable() *TaskDef {
	// Guard against nil receivers.
	if t == nil {
		return nil
	}
	t.durable = true
	// Propagate durable flag to the backing unit definition.
	if t.unitDef != nil {
		t.unitDef.Durable()
	}
	return t
}

// Timeout bounds a single execution attempt of this task.
func (t *TaskDef) Timeout(d time.Duration) *TaskDef {
	// Ignore nil receivers or non-positive durations.
	if t == nil || d <= 0 {
		return t
	}
	t.timeout = d
	// Propagate timeout to the backing unit definition.
	if t.unitDef != nil {
		t.unitDef.Timeout(d)
	}
	return t
}

// unitRegistration wraps the task's backing unit.Definition as a named unit.Registration.
func (t *TaskDef) unitRegistration() (unit.Registration, bool) {
	// Skip tasks missing a backing unit handler.
	if t == nil || t.unitDef == nil {
		return unit.Registration{}, false
	}
	return unit.Named(t.name, t.unitDef).WithDoc(nonEmptyText(t.description, t.name)), true
}

// CronDef declares a UTC five-field cron schedule targeting an inline handler or named Task.
type CronDef struct {
	name         string
	description  string
	schedule     string
	dynamic      bool
	agentManaged bool
	retriesSet   bool
	agentTurn    bool
	taskName     string
	queue        string
	maxRetries   int
	durable      bool
	timeout      time.Duration
	unitDef      *unit.Definition
}

// Cron declares an inline scheduled job executed on a five-column UTC cron expression.
func Cron(name, schedule string, fn func(*Ctx) (any, error)) *CronDef {
	trimmed := strings.TrimSpace(name)
	def := NewCron(schedule, fn)
	def.name = trimmed
	// Seed the backing unit description with the schedule name until overridden via Description().
	if def.unitDef != nil {
		def.unitDef.Description(trimmed)
	}
	DefaultRegistry().RegisterCron(def)
	return def
}

// CronTask declares a scheduled cron job that enqueues a registered Task by taskName.
func CronTask(name, schedule, taskName string) *CronDef {
	def := NewCronTask(schedule, taskName)
	def.name = strings.TrimSpace(name)
	DefaultRegistry().RegisterCron(def)
	return def
}

// DynamicCronTask registers a tool-only schedule target for a named task.
func DynamicCronTask(name, taskName string) *CronDef {
	def := NewDynamicCronTask(taskName)
	def.name = strings.TrimSpace(name)
	DefaultRegistry().RegisterCron(def)
	return def
}

// AgentTurnCron registers a tool-only target for future Loop turns.
func AgentTurnCron(name string) *CronDef {
	def := NewAgentTurnCron()
	def.name = strings.TrimSpace(name)
	DefaultRegistry().RegisterCron(def)
	return def
}

// AgentManaged explicitly opts a dynamic target into the root Loop scheduling tool.
func (c *CronDef) AgentManaged(enabled bool) *CronDef {
	c.agentManaged = enabled
	return c
}

// Name returns the cron schedule's identifier.
func (c *CronDef) Name() string {
	// Guard against nil receivers.
	if c == nil {
		return ""
	}
	return c.name
}

// Description sets optional operator-facing documentation for this cron job.
func (c *CronDef) Description(desc string) *CronDef {
	// Guard against nil receivers.
	if c == nil {
		return nil
	}
	c.description = desc
	// Sync description onto the backing unit definition when inline.
	if c.unitDef != nil && desc != "" {
		c.unitDef.Description(desc)
	}
	return c
}

// Queue assigns the work queue used when dispatching cron ticks.
func (c *CronDef) Queue(q string) *CronDef {
	// Guard against nil receivers or blank queue names.
	if c == nil || strings.TrimSpace(q) == "" {
		return c
	}
	c.queue = strings.TrimSpace(q)
	// Sync queue onto inline unit definition when present.
	if c.unitDef != nil {
		c.unitDef.Queue(c.queue)
	}
	return c
}

// MaxRetries sets automatic retry attempts (0..100) for failed cron runs.
func (c *CronDef) MaxRetries(n int) *CronDef {
	// Guard against nil receivers.
	if c == nil {
		return nil
	}
	// Distinguish an explicit zero from inheriting the referenced task's retries.
	c.retriesSet = true
	c.maxRetries = n
	// Sync valid retry bounds onto inline unit definition when present.
	if c.unitDef != nil && n >= 0 && n <= 100 {
		c.unitDef.MaxRetries(n)
	}
	return c
}

// Durable marks the cron schedule for durable execution tracking.
func (c *CronDef) Durable() *CronDef {
	// Guard against nil receivers.
	if c == nil {
		return nil
	}
	c.durable = true
	// Propagate durable flag to inline unit definition when present.
	if c.unitDef != nil {
		c.unitDef.Durable()
	}
	return c
}

// Timeout bounds a single execution of this cron job.
func (c *CronDef) Timeout(d time.Duration) *CronDef {
	// Ignore nil receivers or non-positive durations.
	if c == nil || d <= 0 {
		return c
	}
	c.timeout = d
	// Propagate timeout to inline unit definition when present.
	if c.unitDef != nil {
		c.unitDef.Timeout(d)
	}
	return c
}

// unitRegistration wraps an inline cron's backing unit.Definition as a named unit.Registration.
func (c *CronDef) unitRegistration() (unit.Registration, bool) {
	// Task-referencing CronTask entries delegate execution to their target Task unit.
	if c == nil || c.unitDef == nil {
		return unit.Registration{}, false
	}
	return unit.Named(c.name, c.unitDef).WithDoc(nonEmptyText(c.description, c.name)), true
}

// MCPOAuthConfig configures OAuth 2.1 authorization-code + PKCE user authorization for a remote MCP server.
type MCPOAuthConfig struct {
	Enabled          *bool    `json:"enabled,omitempty"`
	Scopes           []string `json:"scopes,omitempty"`
	ClientID         string   `json:"client_id,omitempty"`
	ClientSecretEnv  string   `json:"client_secret_env,omitempty"`
	AuthorizationURL string   `json:"authorization_url,omitempty"`
	TokenURL         string   `json:"token_url,omitempty"`
	RegistrationURL  string   `json:"registration_url,omitempty"`
	RedirectURL      string   `json:"redirect_url,omitempty"`
	Resource         string   `json:"resource,omitempty"`
}

// MCPConfig configures a Model Context Protocol server transport, filtering, and capabilities.
type MCPConfig struct {
	Transport             string            `json:"transport,omitempty"`
	URL                   string            `json:"url,omitempty"`
	Command               []string          `json:"command,omitempty"`
	Cwd                   string            `json:"cwd,omitempty"`
	Env                   map[string]string `json:"env,omitempty"`
	HeadersEnv            map[string]string `json:"headers_env,omitempty"`
	Prefix                string            `json:"prefix,omitempty"`
	AllowTools            []string          `json:"allow_tools,omitempty"`
	DenyTools             []string          `json:"deny_tools,omitempty"`
	TimeoutSeconds        int               `json:"timeout_seconds,omitempty"`
	SSEReadTimeoutSeconds int               `json:"sse_read_timeout_seconds,omitempty"`
	Approval              string            `json:"approval,omitempty"`
	ApprovalOnDeny        string            `json:"approval_on_deny,omitempty"`
	ApprovalSpec          *IRApprovalSpec   `json:"approval_spec,omitempty"`
	Permission            string            `json:"permission,omitempty"`
	ToolPermissions       map[string]string `json:"tool_permissions,omitempty"`
	Resources             bool              `json:"resources,omitempty"`
	ResourcesAllow        []string          `json:"resources_allow,omitempty"`
	Prompts               bool              `json:"prompts,omitempty"`
	PromptsAllow          []string          `json:"prompts_allow,omitempty"`
	Subscriptions         []string          `json:"subscriptions,omitempty"`
	OpenAPISpec           string            `json:"openapi_spec,omitempty"`
	MaxContentBytes       int64             `json:"max_content_bytes,omitempty"`
	OAuth                 *MCPOAuthConfig   `json:"oauth,omitempty"`
}

// MCPServer pairs a logical MCP server name with its connection and filtering policy.
type MCPServer struct {
	name string
	cfg  MCPConfig
}

// NewMCPServer constructs a named MCPServer definition and registers it with DefaultRegistry.
func NewMCPServer(name string, cfg MCPConfig) *MCPServer {
	normalized := cfg
	// Infer transport automatically when omitted so Command-based stdio and URL-based HTTP stay ergonomic.
	if strings.TrimSpace(normalized.Transport) == "" {
		// Presence of an executable command slice indicates local stdio MCP transport.
		if len(normalized.Command) > 0 {
			normalized.Transport = "stdio"
		} else {
			// Default remote URL-backed MCP servers to streamable_http.
			normalized.Transport = "streamable_http"
		}
	}
	srv := &MCPServer{
		name: strings.TrimSpace(name),
		cfg:  normalized,
	}
	DefaultRegistry().RegisterMCPServer(srv)
	return srv
}

// Name returns the MCP server's logical identifier.
func (s *MCPServer) Name() string {
	// Guard against nil receivers.
	if s == nil {
		return ""
	}
	return s.name
}

// Config returns the MCP server's normalized configuration.
func (s *MCPServer) Config() MCPConfig {
	// Guard against nil receivers.
	if s == nil {
		return MCPConfig{}
	}
	return s.cfg
}

// nonEmptyText returns primary when non-blank, otherwise fallback.
func nonEmptyText(primary, fallback string) string {
	// Prefer authored text whenever non-empty.
	if strings.TrimSpace(primary) != "" {
		return primary
	}
	return fallback
}
