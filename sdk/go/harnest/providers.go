// Runtime provider interfaces and registration functions (stores, credentials, skills, routes, telemetry, sandboxes) for Harnest by Fused.
package harnest

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"strings"
	"time"

	"github.com/usefused/harnest/sdk/go/unit"
)

// SuspendInfo describes why an execution turn paused and how to resume it, matching contract.SuspendInfo.
type SuspendInfo struct {
	Reason         string         `json:"reason"`
	ContinuationID string         `json:"continuation_id,omitempty"`
	Message        string         `json:"message,omitempty"`
	Payload        map[string]any `json:"payload,omitempty"`
	State          map[string]any `json:"state,omitempty"`
}

// SessionRecord stores durable conversation history, public/server state, TTL, and active checkpoints.
type SessionRecord struct {
	ID          string         `json:"id"`
	UserID      string         `json:"user_id,omitempty"`
	Messages    []ModelMessage `json:"messages"`
	State       map[string]any `json:"state"`
	ServerState map[string]any `json:"server_state,omitempty"`
	Metadata    map[string]any `json:"metadata,omitempty"`
	Hidden      bool           `json:"hidden,omitempty"`
	TTLSeconds  *float64       `json:"ttl_seconds,omitempty"`
	ExpiresAt   *time.Time     `json:"expires_at,omitempty"`
	CreatedAt   time.Time      `json:"created_at,omitempty"`
	UpdatedAt   time.Time      `json:"updated_at,omitempty"`
	Checkpoint  *SuspendInfo   `json:"checkpoint,omitempty"`
}

// SessionStore persists conversation sessions and durable tool journals.
type SessionStore interface {
	GetSession(ctx context.Context, sessionID string) (*SessionRecord, error)
	PutSession(ctx context.Context, rec *SessionRecord) error
	DeleteSession(ctx context.Context, sessionID string) error
	ListSessions(ctx context.Context, userID string) ([]*SessionRecord, error)
	GetJournal(ctx context.Context, sessionID string, key string) (any, bool, error)
	PutJournal(ctx context.Context, sessionID string, key string, value any) error
}

// AssetRecord describes binary or media asset metadata and payload stored in an AssetStore.
type AssetRecord struct {
	ID        string    `json:"id"`
	SessionID string    `json:"session_id,omitempty"`
	UserID    string    `json:"user_id,omitempty"`
	Filename  string    `json:"filename,omitempty"`
	MimeType  string    `json:"mime_type"`
	SizeBytes int64     `json:"size_bytes"`
	Data      []byte    `json:"data,omitempty"`
	CreatedAt time.Time `json:"created_at"`
}

// AssetPutRequest uploads a binary or multimodal asset scoped to a session or user.
type AssetPutRequest struct {
	ID        string `json:"id,omitempty"`
	SessionID string `json:"session_id,omitempty"`
	UserID    string `json:"user_id,omitempty"`
	Filename  string `json:"filename,omitempty"`
	MimeType  string `json:"mime_type"`
	Data      []byte `json:"data"`
}

// AssetStore persists session-scoped binary/media assets.
type AssetStore interface {
	Put(ctx context.Context, req AssetPutRequest) (*AssetRecord, error)
	Get(ctx context.Context, assetID string) (*AssetRecord, error)
	Delete(ctx context.Context, assetID string) error
}

// MemoryStore provides scoped key-value long-term memory persistence and prefix search.
type MemoryStore interface {
	Put(ctx context.Context, scope, key string, value any) error
	Get(ctx context.Context, scope, key string) (any, bool, error)
	Search(ctx context.Context, scope, prefix string, limit int) (map[string]any, error)
	Delete(ctx context.Context, scope, key string) error
}

// RunStatusRecord persists response status across restarts for /responses/{id} and durability inspection.
type RunStatusRecord struct {
	RunID     string         `json:"run_id"`
	SessionID string         `json:"session_id"`
	UserID    string         `json:"user_id,omitempty"`
	Status    string         `json:"status"`
	Response  map[string]any `json:"response,omitempty"`
	Error     string         `json:"error,omitempty"`
	UpdatedAt time.Time      `json:"updated_at"`
}

// WaitRecord persists an active approval, client-tool, or continuation wait across process restarts.
type WaitRecord struct {
	ContinuationID string         `json:"continuation_id"`
	RunID          string         `json:"run_id"`
	SessionID      string         `json:"session_id"`
	UserID         string         `json:"user_id,omitempty"`
	Reason         string         `json:"reason"`
	Message        string         `json:"message,omitempty"`
	Payload        map[string]any `json:"payload,omitempty"`
	State          map[string]any `json:"state,omitempty"`
	Status         string         `json:"status"`
	CreatedAt      time.Time      `json:"created_at"`
}

// A2ATaskRecord persists stateful Agent-to-Agent (A2A) protocol task records.
type A2ATaskRecord struct {
	ID        string         `json:"id"`
	ContextID string         `json:"context_id,omitempty"`
	UserID    string         `json:"user_id,omitempty"`
	State     string         `json:"state"`
	Payload   map[string]any `json:"payload,omitempty"`
	UpdatedAt time.Time      `json:"updated_at"`
}

// DurabilityStore persists run statuses, active continuation waits, leases, and A2A tasks.
type DurabilityStore interface {
	SaveRunStatus(ctx context.Context, rec RunStatusRecord) error
	GetRunStatus(ctx context.Context, runID string) (*RunStatusRecord, error)
	ListRunStatuses(ctx context.Context, userID string, limit int) ([]RunStatusRecord, error)
	SaveWait(ctx context.Context, rec WaitRecord) error
	GetWait(ctx context.Context, continuationID string) (*WaitRecord, error)
	ListWaits(ctx context.Context, userID string) ([]WaitRecord, error)
	DeleteWait(ctx context.Context, continuationID string) error
	AcquireLease(ctx context.Context, runID, owner string, ttl time.Duration) (bool, error)
	ReleaseLease(ctx context.Context, runID, owner string) error
	SaveA2ATask(ctx context.Context, rec A2ATaskRecord) error
	GetA2ATask(ctx context.Context, taskID string) (*A2ATaskRecord, error)
	ListA2ATasks(ctx context.Context, userID string, limit, offset int) ([]A2ATaskRecord, error)
}

// DurabilityCodec customizes serialization of durable checkpoints and journal values.
type DurabilityCodec interface {
	Encode(v any) ([]byte, error)
	Decode(data []byte, target any) error
}

// CustomStore exposes an application-defined storage or host service callable via ctx.Storage(name).Call(...).
type CustomStore interface {
	Call(ctx context.Context, method string, args map[string]any) (any, error)
}

// CustomStoreFunc adapts an ordinary function into a CustomStore implementation.
type CustomStoreFunc func(ctx context.Context, method string, args map[string]any) (any, error)

// Call invokes the underlying CustomStoreFunc.
func (f CustomStoreFunc) Call(ctx context.Context, method string, args map[string]any) (any, error) {
	return f(ctx, method, args)
}

// RedactedCredentialValue is emitted whenever a Credential is formatted or encoded to JSON.
const RedactedCredentialValue = "[REDACTED]"

// Credential wraps a raw secret string so logging, formatting, and JSON marshaling emit "[REDACTED]".
type Credential struct {
	value string
}

// NewCredential constructs an opaque Credential wrapping raw.
func NewCredential(raw string) Credential {
	return Credential{value: raw}
}

// Reveal returns the underlying raw secret for authorized outbound calls.
func (c Credential) Reveal() string {
	return c.value
}

// String always returns "[REDACTED]" so fmt verbs never leak the raw secret.
func (c Credential) String() string {
	return RedactedCredentialValue
}

// GoString always returns "[REDACTED]" so %#v formatting never leaks the raw secret.
func (c Credential) GoString() string {
	return RedactedCredentialValue
}

// MarshalJSON encodes the credential as the JSON string "[REDACTED]".
func (c Credential) MarshalJSON() ([]byte, error) {
	return json.Marshal(RedactedCredentialValue)
}

// CredentialRequest carries scoped caller and runtime identity metadata for credential resolution.
type CredentialRequest struct {
	Name         string        `json:"name,omitempty"`
	Audience     string        `json:"audience,omitempty"`
	Scopes       []string      `json:"scopes,omitempty"`
	Framework    string        `json:"framework,omitempty"`
	AgentName    string        `json:"agent_name,omitempty"`
	InvocationID string        `json:"invocation_id,omitempty"`
	SessionID    string        `json:"session_id,omitempty"`
	Principal    AuthPrincipal `json:"principal,omitempty"`
}

// CredentialProviderFunc resolves scoped ephemeral credentials for a tool audience and authenticated principal.
type CredentialProviderFunc func(ctx context.Context, audience string, scopes []string, principal AuthPrincipal) (string, error)

// ScopedCredentialProviderFunc resolves an opaque Credential using full runtime CredentialRequest metadata.
type ScopedCredentialProviderFunc func(ctx context.Context, req CredentialRequest) (Credential, error)

// SkillDescriptor summarizes one progressive-disclosure skill returned by a SkillSource.
type SkillDescriptor struct {
	ID          string   `json:"id"`
	Name        string   `json:"name"`
	Description string   `json:"description"`
	Version     string   `json:"version,omitempty"`
	Tags        []string `json:"tags,omitempty"`
	Resources   []string `json:"resources,omitempty"`
}

// SkillPage holds a paginated slice of SkillDescriptors and an optional continuation cursor.
type SkillPage struct {
	Items      []SkillDescriptor `json:"items"`
	NextCursor string            `json:"next_cursor,omitempty"`
}

// SkillDocument pairs a SkillDescriptor with its full SKILL.md markdown body.
type SkillDocument struct {
	Descriptor SkillDescriptor `json:"descriptor"`
	Content    string          `json:"content"`
}

// SkillResource carries one named supporting file belonging to a progressive-disclosure skill.
type SkillResource struct {
	SkillID string `json:"skill_id"`
	Version string `json:"version,omitempty"`
	Path    string `json:"path"`
	Content string `json:"content"`
}

// SkillSource supplies dynamic or database-backed progressive-disclosure skills at runtime.
type SkillSource interface {
	ListSkills(ctx context.Context, query, cursor string, limit int) (SkillPage, error)
	LoadSkill(ctx context.Context, id, version string) (SkillDocument, error)
	LoadSkillResource(ctx context.Context, id, path, version string) (SkillResource, error)
}

// FeedbackVote enumerates canonical user feedback sentiment values.
type FeedbackVote string

const (
	// FeedbackVoteUp indicates positive user feedback on a response.
	FeedbackVoteUp FeedbackVote = "up"
	// FeedbackVoteDown indicates negative user feedback on a response.
	FeedbackVoteDown FeedbackVote = "down"
)

// FeedbackReason identifies one selectable feedback reason option inside a FeedbackForm.
type FeedbackReason struct {
	Code        string `json:"code"`
	Label       string `json:"label"`
	Description string `json:"description,omitempty"`
}

// FeedbackForm describes a typed user feedback form schema attached to FeedbackConfig.
type FeedbackForm struct {
	Title           string           `json:"title,omitempty"`
	AllowComment    bool             `json:"allow_comment,omitempty"`
	RequireReasonOn []FeedbackVote   `json:"require_reason_on,omitempty"`
	Reasons         []FeedbackReason `json:"reasons,omitempty"`
}

// FeedbackRecord stores a submitted user feedback item correlated to a response/session.
type FeedbackRecord struct {
	ID         string         `json:"id"`
	ResponseID string         `json:"response_id"`
	SessionID  string         `json:"session_id,omitempty"`
	UserID     string         `json:"user_id,omitempty"`
	Vote       FeedbackVote   `json:"vote"`
	Reason     string         `json:"reason,omitempty"`
	Comment    string         `json:"comment,omitempty"`
	Metadata   map[string]any `json:"metadata,omitempty"`
	CreatedAt  time.Time      `json:"created_at"`
}

// FeedbackQuery filters stored feedback records inside a DurableFeedbackStore.
type FeedbackQuery struct {
	ResponseID string       `json:"response_id,omitempty"`
	SessionID  string       `json:"session_id,omitempty"`
	UserID     string       `json:"user_id,omitempty"`
	Vote       FeedbackVote `json:"vote,omitempty"`
	Limit      int          `json:"limit,omitempty"`
	Offset     int          `json:"offset,omitempty"`
}

// DurableFeedbackStore persists feedback records with datastore-side filtering.
type DurableFeedbackStore interface {
	Save(ctx context.Context, rec FeedbackRecord) (*FeedbackRecord, error)
	Query(ctx context.Context, q FeedbackQuery) ([]FeedbackRecord, error)
}

// FeedbackOutbox durably buffers feedback records for asynchronous export or downstream delivery.
type FeedbackOutbox interface {
	Enqueue(ctx context.Context, rec FeedbackRecord) error
	Drain(ctx context.Context, limit int) ([]FeedbackRecord, error)
}

// FeedbackConfig configures user feedback collection eligibility, TTL, and custom form metadata.
type FeedbackConfig struct {
	Enabled    bool           `json:"enabled"`
	TTLSeconds float64        `json:"ttl_seconds,omitempty"`
	Form       map[string]any `json:"form,omitempty"`
}

// AgentMetadataMode selects whether agent execution metadata is suppressed, normalized, or raw.
const (
	AgentMetadataModeUnset      = ""
	AgentMetadataModeNormalized = "normalized"
	AgentMetadataModeSuppress   = "suppress"
	AgentMetadataModeRaw        = "raw"
)

// OutputPolicy controls which internal execution signals and metadata are surfaced to callers.
type OutputPolicy struct {
	ToolActivity            bool   `json:"tool_activity"`
	SubagentMessages        bool   `json:"subagent_messages"`
	Thinking                bool   `json:"thinking"`
	DecisionResults         bool   `json:"decision_results"`
	AgentMetadata           bool   `json:"agent_metadata"`
	AgentMetadataMode       string `json:"agent_metadata_mode,omitempty"`
	PersistRawAgentMetadata bool   `json:"persist_raw_agent_metadata"`
}

// EffectiveAgentMetadataMode resolves AgentMetadataMode backward-compatibly with the legacy AgentMetadata bool.
func (p OutputPolicy) EffectiveAgentMetadataMode() string {
	// Honor explicit canonical mode values before consulting the legacy boolean flag.
	switch strings.ToLower(strings.TrimSpace(p.AgentMetadataMode)) {
	case AgentMetadataModeNormalized:
		return AgentMetadataModeNormalized
	case AgentMetadataModeSuppress:
		return AgentMetadataModeSuppress
	case AgentMetadataModeRaw:
		return AgentMetadataModeRaw
	default:
		// Fall back to normalized when legacy AgentMetadata is enabled, otherwise suppress.
		if p.AgentMetadata {
			return AgentMetadataModeNormalized
		}
		return AgentMetadataModeSuppress
	}
}

// DefaultOutputPolicy returns the privacy-safe default policy matching contract.DefaultOutputPolicy.
func DefaultOutputPolicy() OutputPolicy {
	return OutputPolicy{
		ToolActivity:            true,
		SubagentMessages:        false,
		Thinking:                false,
		DecisionResults:         false,
		AgentMetadata:           false,
		AgentMetadataMode:       AgentMetadataModeUnset,
		PersistRawAgentMetadata: false,
	}
}

// ExportedSpan represents one completed tracing span delivered to a custom SpanExporter.
type ExportedSpan struct {
	TraceID    string         `json:"trace_id"`
	SpanID     string         `json:"span_id"`
	ParentID   string         `json:"parent_id,omitempty"`
	Name       string         `json:"name"`
	StartTime  time.Time      `json:"start_time"`
	EndTime    time.Time      `json:"end_time"`
	Attributes map[string]any `json:"attributes,omitempty"`
	Error      string         `json:"error,omitempty"`
}

// SpanExporter receives completed telemetry spans from the runtime.
type SpanExporter interface {
	ExportSpans(ctx context.Context, spans []ExportedSpan) error
	Shutdown(ctx context.Context) error
}

// ManagedResource participates in deterministic --serve-app startup and graceful shutdown.
type ManagedResource interface {
	Start(ctx context.Context) error
	Close(ctx context.Context) error
}

// SandboxRequest describes code execution inside a named custom sandbox provider.
type SandboxRequest struct {
	Name           string             `json:"name"`
	Code           string             `json:"code"`
	Files          []unit.SandboxFile `json:"files,omitempty"`
	TimeoutSeconds int                `json:"timeout_seconds,omitempty"`
	SessionID      string             `json:"session_id,omitempty"`
	CallID         string             `json:"call_id,omitempty"`
}

// SandboxResult reports exit status, streams, and generated files from a custom sandbox run.
type SandboxResult struct {
	Status   string             `json:"status"`
	ExitCode int                `json:"exit_code"`
	Stdout   string             `json:"stdout,omitempty"`
	Stderr   string             `json:"stderr,omitempty"`
	Files    []unit.SandboxFile `json:"files,omitempty"`
}

// SandboxProviderFunc executes isolated code for a named sandbox profile.
type SandboxProviderFunc func(ctx context.Context, req SandboxRequest) (SandboxResult, error)

// RegisterSessionStore configures a custom SessionStore and optional protected state keys on r.
func (r *Registry) RegisterSessionStore(store SessionStore, protectedStateKeys ...string) {
	// Guard against nil registries.
	if r == nil {
		return
	}
	r.mu.Lock()
	defer r.mu.Unlock()
	r.sessionStore = store
	r.protectedStateKeys = appendUniqueNonEmpty(r.protectedStateKeys, protectedStateKeys...)
}

// RegisterProtectedStateKeys declares client-immutable session state keys on r.
func (r *Registry) RegisterProtectedStateKeys(keys ...string) {
	// Guard against nil registries.
	if r == nil {
		return
	}
	r.mu.Lock()
	defer r.mu.Unlock()
	r.protectedStateKeys = appendUniqueNonEmpty(r.protectedStateKeys, keys...)
}

// RegisterAssetStore configures a custom binary/media AssetStore on r.
func (r *Registry) RegisterAssetStore(store AssetStore) {
	// Guard against nil registries.
	if r == nil {
		return
	}
	r.mu.Lock()
	defer r.mu.Unlock()
	r.assetStore = store
}

// RegisterMemoryStore configures a custom long-term MemoryStore on r.
func (r *Registry) RegisterMemoryStore(store MemoryStore) {
	// Guard against nil registries.
	if r == nil {
		return
	}
	r.mu.Lock()
	defer r.mu.Unlock()
	r.memoryStore = store
}

// RegisterDurabilityStore configures a custom DurabilityStore on r.
func (r *Registry) RegisterDurabilityStore(store DurabilityStore) {
	// Guard against nil registries.
	if r == nil {
		return
	}
	r.mu.Lock()
	defer r.mu.Unlock()
	r.durabilityStore = store
}

// RegisterDurabilityCodec configures a custom DurabilityCodec on r.
func (r *Registry) RegisterDurabilityCodec(codec DurabilityCodec) {
	// Guard against nil registries.
	if r == nil {
		return
	}
	r.mu.Lock()
	defer r.mu.Unlock()
	r.durabilityCodec = codec
}

// RegisterCustomStore registers a named CustomStore accessible via ctx.Storage(name).Call(...) and POST /store/custom.
func (r *Registry) RegisterCustomStore(name string, store CustomStore) {
	trimmed := strings.TrimSpace(name)
	// Ignore nil registries, blank names, or nil store implementations.
	if r == nil || trimmed == "" || store == nil {
		return
	}
	r.mu.Lock()
	defer r.mu.Unlock()
	r.customStores[trimmed] = store
}

// RegisterCredentialProvider configures the runtime ephemeral credential resolver on r.
func (r *Registry) RegisterCredentialProvider(fn func(ctx context.Context, audience string, scopes []string, principal AuthPrincipal) (string, error)) {
	// Guard against nil registries.
	if r == nil {
		return
	}
	r.mu.Lock()
	defer r.mu.Unlock()
	r.credentialProvider = fn
}

// RegisterScopedCredentialProvider configures an opaque Credential resolver receiving full CredentialRequest metadata.
func (r *Registry) RegisterScopedCredentialProvider(fn ScopedCredentialProviderFunc) {
	// Guard against nil registries.
	if r == nil {
		return
	}
	r.mu.Lock()
	defer r.mu.Unlock()
	r.scopedCredentialProvider = fn
}

// RegisterSandbox registers a named SandboxConfig profile (including language, network policy, and budget) for IR emission.
func (r *Registry) RegisterSandbox(cfg SandboxConfig) {
	trimmed := strings.TrimSpace(cfg.Name)
	// Ignore nil registries or unnamed sandbox profiles.
	if r == nil || trimmed == "" {
		return
	}
	cp := cfg
	cp.Name = trimmed
	// Default empty sandbox provider to local execution.
	if strings.TrimSpace(cp.Provider) == "" {
		cp.Provider = "local"
	}
	r.mu.Lock()
	defer r.mu.Unlock()
	// Allocate sandbox map lazily for zero-value registries.
	if r.sandboxConfigs == nil {
		r.sandboxConfigs = make(map[string]SandboxConfig)
	}
	r.sandboxConfigs[trimmed] = cp
}

// RegisterSkillLearning configures skill-learning policy emitted into runtime.learning IR.
func (r *Registry) RegisterSkillLearning(cfg SkillLearningConfig) {
	// Guard against nil registries.
	if r == nil {
		return
	}
	cp := cfg
	r.mu.Lock()
	defer r.mu.Unlock()
	r.skillLearningCfg = &cp
}

// RegisterServerConfig configures HTTP runtime server surfaces, limits, TLS, and CORS emitted into runtime.server IR.
func (r *Registry) RegisterServerConfig(cfg ServerConfig) {
	// Guard against nil registries.
	if r == nil {
		return
	}
	cp := cfg
	r.mu.Lock()
	defer r.mu.Unlock()
	r.serverCfg = &cp
}

// RegisterSkillSource registers a named dynamic SkillSource on r.
func (r *Registry) RegisterSkillSource(name string, src SkillSource) {
	trimmed := strings.TrimSpace(name)
	// Ignore nil registries, blank source names, or nil sources.
	if r == nil || trimmed == "" || src == nil {
		return
	}
	r.mu.Lock()
	defer r.mu.Unlock()
	r.skillSources[trimmed] = src
}

// RegisterHTTPRoute mounts a custom HTTP route pattern (such as "GET /custom") on r.
func (r *Registry) RegisterHTTPRoute(pattern string, handler http.Handler) {
	trimmed := strings.TrimSpace(pattern)
	// Ignore nil registries, blank route patterns, or nil HTTP handlers.
	if r == nil || trimmed == "" || handler == nil {
		return
	}
	r.mu.Lock()
	defer r.mu.Unlock()
	r.httpMux.Handle(trimmed, handler)
	r.httpRoutes = appendUniqueNonEmpty(r.httpRoutes, trimmed)
}

// ConfigureFeedback configures response feedback eligibility, TTL, and form schema on r.
func (r *Registry) ConfigureFeedback(cfg FeedbackConfig) {
	// Guard against nil registries.
	if r == nil {
		return
	}
	cp := cfg
	cp.Form = cloneAnyMap(cfg.Form)
	r.mu.Lock()
	defer r.mu.Unlock()
	r.feedbackCfg = &cp
}

// RegisterOutputPolicy configures reasoning/thinking output visibility policy on r.
func (r *Registry) RegisterOutputPolicy(policy OutputPolicy) {
	// Guard against nil registries.
	if r == nil {
		return
	}
	cp := policy
	r.mu.Lock()
	defer r.mu.Unlock()
	r.outputPolicy = &cp
}

// RegisterTelemetryExporter configures a custom SpanExporter on r.
func (r *Registry) RegisterTelemetryExporter(exp SpanExporter) {
	// Guard against nil registries.
	if r == nil {
		return
	}
	r.mu.Lock()
	defer r.mu.Unlock()
	r.telemetryExporter = exp
}

// RegisterResource registers a named ManagedResource started before serving and closed on shutdown.
func (r *Registry) RegisterResource(name string, res ManagedResource) {
	trimmed := strings.TrimSpace(name)
	// Ignore nil registries, blank resource names, or nil resources.
	if r == nil || trimmed == "" || res == nil {
		return
	}
	r.mu.Lock()
	defer r.mu.Unlock()
	// Replace existing entry in place if the same resource name is re-registered.
	for i := range r.resources {
		// Overwrite matching resource slot without changing startup ordering.
		if r.resources[i].name == trimmed {
			r.resources[i].res = res
			return
		}
	}
	r.resources = append(r.resources, namedResource{name: trimmed, res: res})
}

// RegisterSandboxProvider registers a named custom sandbox execution function on r.
func (r *Registry) RegisterSandboxProvider(name string, fn func(ctx context.Context, req SandboxRequest) (SandboxResult, error)) {
	trimmed := strings.TrimSpace(name)
	// Ignore nil registries, blank provider names, or nil functions.
	if r == nil || trimmed == "" || fn == nil {
		return
	}
	r.mu.Lock()
	defer r.mu.Unlock()
	r.sandboxProviders[trimmed] = fn
}

// RegisterSessionStore configures a SessionStore and optional protected state keys on DefaultRegistry.
func RegisterSessionStore(store SessionStore, protectedStateKeys ...string) {
	DefaultRegistry().RegisterSessionStore(store, protectedStateKeys...)
}

// RegisterProtectedStateKeys declares client-immutable session state keys on DefaultRegistry.
func RegisterProtectedStateKeys(keys ...string) {
	DefaultRegistry().RegisterProtectedStateKeys(keys...)
}

// RegisterAssetStore configures an AssetStore on DefaultRegistry.
func RegisterAssetStore(store AssetStore) {
	DefaultRegistry().RegisterAssetStore(store)
}

// RegisterMemoryStore configures a MemoryStore on DefaultRegistry.
func RegisterMemoryStore(store MemoryStore) {
	DefaultRegistry().RegisterMemoryStore(store)
}

// RegisterDurabilityStore configures a DurabilityStore on DefaultRegistry.
func RegisterDurabilityStore(store DurabilityStore) {
	DefaultRegistry().RegisterDurabilityStore(store)
}

// RegisterDurabilityCodec configures a DurabilityCodec on DefaultRegistry.
func RegisterDurabilityCodec(codec DurabilityCodec) {
	DefaultRegistry().RegisterDurabilityCodec(codec)
}

// RegisterCustomStore registers a named CustomStore on DefaultRegistry.
func RegisterCustomStore(name string, store CustomStore) {
	DefaultRegistry().RegisterCustomStore(name, store)
}

// RegisterCredentialProvider configures the ephemeral credential provider on DefaultRegistry.
func RegisterCredentialProvider(fn func(ctx context.Context, audience string, scopes []string, principal AuthPrincipal) (string, error)) {
	DefaultRegistry().RegisterCredentialProvider(fn)
}

// RegisterScopedCredentialProvider configures the scoped opaque credential provider on DefaultRegistry.
func RegisterScopedCredentialProvider(fn ScopedCredentialProviderFunc) {
	DefaultRegistry().RegisterScopedCredentialProvider(fn)
}

// RegisterSandbox registers a SandboxConfig profile on DefaultRegistry.
func RegisterSandbox(cfg SandboxConfig) {
	DefaultRegistry().RegisterSandbox(cfg)
}

// RegisterSkillLearning configures SkillLearningConfig on DefaultRegistry.
func RegisterSkillLearning(cfg SkillLearningConfig) {
	DefaultRegistry().RegisterSkillLearning(cfg)
}

// RegisterServerConfig configures ServerConfig on DefaultRegistry.
func RegisterServerConfig(cfg ServerConfig) {
	DefaultRegistry().RegisterServerConfig(cfg)
}

// DurableConfig attaches checkpointing, retry, and signal lease defaults to a DurableAgent or DurableGraph.
type DurableConfig struct {
	Enabled         bool          `json:"enabled"`
	LeaseTTL        time.Duration `json:"lease_ttl,omitempty"`
	CheckpointEvery int           `json:"checkpoint_every,omitempty"`
}

// DurableAgent wraps an *Agent with durable execution defaults.
type DurableAgent struct {
	Agent  *Agent
	Config DurableConfig
}

// NewDurableAgent constructs a DurableAgent wrapping agent with normalized durability settings.
func NewDurableAgent(agent *Agent, cfg DurableConfig) *DurableAgent {
	normalized := cfg
	normalized.Enabled = true
	// Default lease TTL to 30 seconds when unset so workers renew reliably.
	if normalized.LeaseTTL <= 0 {
		normalized.LeaseTTL = 30 * time.Second
	}
	return &DurableAgent{Agent: agent, Config: normalized}
}

// DurableGraph wraps a *Graph with durable execution defaults.
type DurableGraph struct {
	Graph  *Graph
	Config DurableConfig
}

// NewDurableGraph constructs a DurableGraph wrapping graph with normalized durability settings.
func NewDurableGraph(graph *Graph, cfg DurableConfig) *DurableGraph {
	normalized := cfg
	normalized.Enabled = true
	// Default lease TTL to 30 seconds when unset so graph checkpoints stay leased.
	if normalized.LeaseTTL <= 0 {
		normalized.LeaseTTL = 30 * time.Second
	}
	return &DurableGraph{Graph: graph, Config: normalized}
}

// SignalRecord persists an external wake-up signal targeted at a suspended run or session.
type SignalRecord struct {
	Name      string         `json:"name"`
	RunID     string         `json:"run_id,omitempty"`
	SessionID string         `json:"session_id,omitempty"`
	Payload   map[string]any `json:"payload,omitempty"`
	CreatedAt time.Time      `json:"created_at"`
}

// LeasedDurabilityStore extends DurabilityStore with lease renewal and durable signal persistence.
type LeasedDurabilityStore interface {
	DurabilityStore
	RenewLease(ctx context.Context, runID, owner string, ttl time.Duration) (bool, error)
	GetLeaseOwner(ctx context.Context, runID string) (string, bool, error)
	SaveSignal(ctx context.Context, rec SignalRecord) error
	ConsumeSignal(ctx context.Context, runID, name string) (*SignalRecord, bool, error)
}

// DurableStep executes fn once per session/key, replaying the cached result from store when already journaled.
func DurableStep[T any](ctx context.Context, store SessionStore, sessionID, key string, fn func(context.Context) (T, error)) (T, error) {
	var zero T
	// Fail clearly when caller supplies no handler function.
	if fn == nil {
		return zero, errors.New("harnest: DurableStep requires a non-nil step function")
	}
	trimmedKey := strings.TrimSpace(key)
	// Execute directly without replay caching when no store or key is provided.
	if store == nil || trimmedKey == "" {
		return fn(ctx)
	}
	if cached, found, err := store.GetJournal(ctx, sessionID, trimmedKey); err == nil && found {
		if decoded, decErr := decodeDurableValue[T](cached); decErr == nil {
			return decoded, nil
		}
	}
	res, err := fn(ctx)
	// Do not journal failed steps so retries re-execute cleanly.
	if err != nil {
		return zero, err
	}
	// Surface journal persistence failures so replay guarantees remain intact.
	if err := store.PutJournal(ctx, sessionID, trimmedKey, res); err != nil {
		return zero, fmt.Errorf("harnest: persist durable step %q: %w", trimmedKey, err)
	}
	return res, nil
}

// DurableSleep pauses until d elapses or ctx is canceled.
func DurableSleep(ctx context.Context, d time.Duration) error {
	// Return immediately for non-positive sleep durations.
	if d <= 0 {
		return nil
	}
	timer := time.NewTimer(d)
	defer timer.Stop()
	// Wait for either the requested delay or caller cancellation.
	select {
	case <-timer.C:
		return nil
	case <-ctx.Done():
		return ctx.Err()
	}
}

// WaitForSignal blocks polling store until the named signal arrives for runID or ctx expires.
func WaitForSignal(ctx context.Context, store LeasedDurabilityStore, runID, name string, pollInterval time.Duration) (*SignalRecord, error) {
	// Reject nil signal stores explicitly.
	if store == nil {
		return nil, errors.New("harnest: WaitForSignal requires a LeasedDurabilityStore")
	}
	// Default poll interval to 25ms for responsive tests and bounded CPU usage.
	if pollInterval <= 0 {
		pollInterval = 25 * time.Millisecond
	}
	for {
		sig, found, err := store.ConsumeSignal(ctx, runID, name)
		// Surface storage errors directly rather than busy-looping.
		if err != nil {
			return nil, err
		}
		// Return the consumed signal record as soon as it arrives.
		if found {
			return sig, nil
		}
		if sleepErr := DurableSleep(ctx, pollInterval); sleepErr != nil {
			return nil, sleepErr
		}
	}
}

// SendSignal records a named signal for runID inside store.
func SendSignal(ctx context.Context, store LeasedDurabilityStore, runID, name string, payload map[string]any) error {
	// Reject nil stores or blank signal names before writing.
	if store == nil || strings.TrimSpace(name) == "" {
		return errors.New("harnest: SendSignal requires a store and non-empty signal name")
	}
	return store.SaveSignal(ctx, SignalRecord{
		Name:      strings.TrimSpace(name),
		RunID:     strings.TrimSpace(runID),
		Payload:   cloneAnyMap(payload),
		CreatedAt: time.Now().UTC(),
	})
}

// decodeDurableValue converts a journaled value back into type T via JSON round-tripping when needed.
func decodeDurableValue[T any](raw any) (T, error) {
	var zero T
	// Return directly when the in-memory store already holds the exact Go type.
	if typed, ok := raw.(T); ok {
		return typed, nil
	}
	encoded, err := json.Marshal(raw)
	if err != nil {
		return zero, err
	}
	var out T
	if err := json.Unmarshal(encoded, &out); err != nil {
		return zero, err
	}
	return out, nil
}

// RegisterSkillSource registers a named dynamic SkillSource on DefaultRegistry.
func RegisterSkillSource(name string, src SkillSource) {
	DefaultRegistry().RegisterSkillSource(name, src)
}

// RegisterHTTPRoute mounts a custom HTTP route pattern on DefaultRegistry.
func RegisterHTTPRoute(pattern string, handler http.Handler) {
	DefaultRegistry().RegisterHTTPRoute(pattern, handler)
}

// ConfigureFeedback configures response feedback policy on DefaultRegistry.
func ConfigureFeedback(cfg FeedbackConfig) {
	DefaultRegistry().ConfigureFeedback(cfg)
}

// RegisterOutputPolicy configures output visibility policy on DefaultRegistry.
func RegisterOutputPolicy(policy OutputPolicy) {
	DefaultRegistry().RegisterOutputPolicy(policy)
}

// RegisterTelemetryExporter configures a custom SpanExporter on DefaultRegistry.
func RegisterTelemetryExporter(exp SpanExporter) {
	DefaultRegistry().RegisterTelemetryExporter(exp)
}

// RegisterResource registers a named ManagedResource on DefaultRegistry.
func RegisterResource(name string, res ManagedResource) {
	DefaultRegistry().RegisterResource(name, res)
}

// RegisterSandboxProvider registers a named custom sandbox provider on DefaultRegistry.
func RegisterSandboxProvider(name string, fn func(ctx context.Context, req SandboxRequest) (SandboxResult, error)) {
	DefaultRegistry().RegisterSandboxProvider(name, fn)
}
