// Package goruntime assembles the native Go runtime (store, MCP, skills, tools, loops, graphs, and HTTP server) from agent-ir.
package goruntime

import (
	"context"
	"fmt"
	"io"
	"io/fs"
	"log/slog"
	"net/http"
	"os"
	"path/filepath"
	"reflect"
	"sort"
	"strings"
	"time"

	"harnest.dev/harnest/internal/agentir"
	"harnest.dev/harnest/internal/goruntime/assets"
	"harnest.dev/harnest/internal/goruntime/contract"
	"harnest.dev/harnest/internal/goruntime/decisions"
	"harnest.dev/harnest/internal/goruntime/durability"
	"harnest.dev/harnest/internal/goruntime/evals"
	"harnest.dev/harnest/internal/goruntime/feedback"
	"harnest.dev/harnest/internal/goruntime/graph"
	"harnest.dev/harnest/internal/goruntime/httpserver"
	"harnest.dev/harnest/internal/goruntime/llm"
	"harnest.dev/harnest/internal/goruntime/loop"
	"harnest.dev/harnest/internal/goruntime/remotea2a"
	"harnest.dev/harnest/internal/goruntime/sandbox"
	"harnest.dev/harnest/internal/goruntime/security"
	"harnest.dev/harnest/internal/goruntime/skills"
	"harnest.dev/harnest/internal/goruntime/store"
	"harnest.dev/harnest/internal/goruntime/telemetry"
	"harnest.dev/harnest/internal/goruntime/work"
	features "harnest.dev/harnest/internal/nativefeatures"
	"harnest.dev/harnest/internal/rules"
)

// mcpClient keeps optional MCP transports out of the core runtime dependency graph.
type mcpClient interface {
	io.Closer
	Tools() []contract.ToolSchema
	CallTool(context.Context, string, map[string]any) (contract.ToolCallResult, error)
	ApprovalForTool(string) *agentir.ApprovalSpec
}

// mcpConnectOptions carries optional security, path resolution, OAuth manager, and denial settings for MCP server dials.
type mcpConnectOptions struct {
	BaseDir        string
	URLChecker     func(rawURL string) error
	ApprovalOnDeny string
	OAuthManager   any
}

// attachMCPHeaders optionally attaches hook-supplied outbound HTTP headers onto MCP transport contexts when MCP is linked.
var attachMCPHeaders func(context.Context, map[string]string) context.Context
var connectMCP func(context.Context, string, agentir.MCPServerSpec, *http.Client) (mcpClient, error)
var connectMCPWithOptions func(context.Context, string, agentir.MCPServerSpec, *http.Client, mcpConnectOptions) (mcpClient, error)
var newMCPOAuthRuntime func(contract.MCPOAuthTokenStore, *http.Client, func(string) error, func(string) mcpClient) (httpserver.MCPOAuthService, any)
var openMCPOAuthStore func(context.Context, agentir.StorageRuntimeSpec, string) (contract.MCPOAuthTokenStore, error)
var newSessionMCPOAuthStore func(contract.SessionStore) (contract.MCPOAuthTokenStore, error)
var registerMCPOAuthServer func(any, string, agentir.MCPServerSpec)
var mcpClientIsOAuthPending func(mcpClient) bool
var mcpDiscoverUserTools func(context.Context, mcpClient, string) error
var formatMCPOAuthRequired func(error) (contract.ToolCallResult, bool)

// ToolFactory resolves non-native tool specs (WASM, Python unit, process unit, custom HTTP) into ToolExecutors.
type ToolFactory func(ctx context.Context, id string, spec agentir.ToolSpec, baseDir string) (contract.ToolExecutor, error)

// BuildOptions configures optional host extensions, custom clients, and server hooks for Runtime assembly.
type BuildOptions struct {
	// DevelopmentRoutes is supplied only by hosts that own an explicit workspace.
	DevelopmentRoutes func(*agentir.Document) []httpserver.CustomRoute
	OnlineEvaluator   evals.DeferredScorer
	TokenScopes       map[string]TokenScope
	Interaction       InteractionProvider
	// BindProvider installs one resolved private executor before any dependent service starts.
	BindProvider     func(*BuildOptions, agentir.BindingSpec, string, contract.ToolExecutor) error
	TokenCallbacks   map[string]*contract.TokenPolicy
	ModelProviders   map[string]llm.Client
	EmbeddedIdentity bool
	// StateDir holds every database and uploaded file whose path is relative. Without it, evaluations, learned skills
	// and uploads start at the project directory, and the others at the working directory.
	StateDir string
	// TestRun keeps background features from learning from this runtime's runs.
	TestRun                         bool
	ToolFactory                     ToolFactory
	NativeGoTools                   map[string]contract.ToolExecutor
	Callbacks                       contract.HarnessCallbacks
	Logger                          *slog.Logger
	HTTPClient                      *http.Client
	LLMClient                       llm.Client
	Auth                            httpserver.AuthFunc
	MaxConcurrency                  int
	PlaygroundFS                    fs.FS
	ReloadGeneration                string
	CustomRoutes                    []httpserver.CustomRoute
	MaxBodyBytes                    int64
	RequestTimeout                  time.Duration
	AllowRemote                     bool
	SandboxRunner                   sandbox.CommandRunner
	SecretBackend                   security.SecretBackend
	HookUnits                       map[string]contract.HookExecutor
	PackHooks                       contract.HookExecutor
	GlobalHooks                     contract.HookExecutor
	Closers                         []io.Closer
	ModelLifecycles                 map[string]llm.ModelLifecycle
	SessionStore                    contract.SessionStore
	ProtectedStateKeys              []string
	AssetStore                      contract.AssetStore
	MemoryStore                     contract.MemoryStore
	LongTermMemory                  store.FullMemoryStore
	DurabilityStore                 contract.DurabilityStore
	DurabilityCodec                 contract.DurabilityCodec
	EvalStore                       contract.EvalCaptureStore
	EvalPolicyRegistry              *evals.PolicyRegistry
	EvalDeferredQueue               *evals.DeferredQueue
	LocalCaptureStore               *evals.LocalCaptureStore
	EvalExporter                    evals.EvaluationExporter
	CustomStores                    map[string]contract.CustomStore
	CredentialProvider              contract.CredentialProvider
	DecisionProvider                contract.DecisionProvider
	SkillSources                    map[string]contract.SkillSource
	SkillRanker                     skills.LLMRanker
	SkillSelectionInstructions      string
	SkillSelectionMaxCandidates     int
	SkillSelectionTimeout           time.Duration
	SkillSelectionFallbackToKeyword bool
	OutputPolicy                    *contract.OutputPolicy
	FeedbackConfig                  *contract.FeedbackConfig
	DurableFeedbackStore            feedback.DurableFeedbackStore
	FeedbackOutbox                  feedback.FeedbackOutbox
	SpanExporters                   []contract.SpanExporter
	Resources                       []contract.ManagedResource
	Extensions                      map[string]contract.ExtensionRuntime
	ExtensionFactory                ExtensionFactory
	SandboxProviders                map[string]contract.SandboxExecutor
	ApprovalOnDeny                  string
	MCPOAuthTokenStore              contract.MCPOAuthTokenStore
}

// Runtime holds all initialized Go runtime subsystems and exposes the top-level Entrypoint and HTTP Handler.
type Runtime struct {
	evaluator            *evals.EvaluationWorker
	interaction          InteractionProvider
	protectedKeys        []string
	Document             *agentir.Document
	BaseDir              string
	stateDir             string
	Store                contract.SessionStore
	Durability           contract.DurabilityStore
	RunCoordinator       *durability.RunCoordinator
	Assets               contract.AssetStore
	Memory               contract.MemoryStore
	LongTermMemory       store.FullMemoryStore
	CustomStores         *store.CustomStoreRegistry
	Feedback             contract.FeedbackStore
	DurableFeedbackStore feedback.DurableFeedbackStore
	FeedbackOutbox       feedback.FeedbackOutbox
	Evals                contract.EvalCaptureStore
	EvalPolicyRegistry   *evals.PolicyRegistry
	EvalDeferredQueue    *evals.DeferredQueue
	LocalCaptureStore    *evals.LocalCaptureStore
	EvalExporter         evals.EvaluationExporter
	Work                 contract.TaskDispatcher
	Sandboxes            contract.SandboxExecutor
	SandboxRegistry      *sandbox.Registry
	RemoteAgents         map[string]contract.Runnable
	Rules                *rules.Evaluator
	Telemetry            *telemetry.Recorder
	Secrets              *security.SecretResolver
	CredentialProvider   contract.CredentialProvider
	DecisionProvider     contract.DecisionProvider
	Decisions            *decisions.Decisions
	Callbacks            contract.HarnessCallbacks
	Permissions          *security.PermissionPolicy
	Hooks                contract.HookExecutor
	Skills               *skills.Loader
	SkillSelector        skills.Selector
	SkillRanker          skills.LLMRanker
	SkillLearning        *skills.LearningStore
	Extensions           *ExtensionManager
	MCPClients           map[string]mcpClient
	MCPOAuth             httpserver.MCPOAuthService
	Tools                map[string]contract.ToolExecutor
	Tasks                map[string]contract.ToolExecutor
	Crons                map[string]contract.ToolExecutor
	Agents               map[string]contract.Runnable
	Graphs               map[string]contract.Runnable
	Entrypoint           contract.Runnable
	Server               *httpserver.Server
	Handler              http.Handler
	logger               *slog.Logger
	hookUnits            map[string]contract.HookExecutor
	packHooks            contract.HookExecutor
	extraClosers         []any
	startedResources     []contract.ManagedResource
	permSpec             *agentir.PermissionsSpec
	outputPolicy         *contract.OutputPolicy
	approvalOnDeny       string
	mcpOAuthStore        contract.MCPOAuthTokenStore
	mcpOAuthHandle       any
	skillSelOpts         skillSelectionOptions
	features             *lifecycleFeatures
	self                 *Runtime
}

// Build validates doc and constructs a complete Runtime ready to serve HTTP/SSE or invoke directly.
func Build(ctx context.Context, doc *agentir.Document, baseDir string, opts BuildOptions) (*Runtime, error) {
	if err := doc.Validate(); err != nil {
		return nil, err
	}
	applyAppPolicies(&opts, doc.Runtime)
	logger := opts.Logger
	// Discard logs quietly when the caller omits a structured logger.
	if logger == nil {
		logger = slog.New(slog.NewTextHandler(io.Discard, nil))
	}
	rt := &Runtime{
		Document:           doc,
		BaseDir:            baseDir,
		stateDir:           opts.StateDir,
		CredentialProvider: opts.CredentialProvider,
		DecisionProvider:   opts.DecisionProvider,
		SkillRanker:        opts.SkillRanker,
		MCPClients:         make(map[string]mcpClient),
		Tools:              make(map[string]contract.ToolExecutor),
		Tasks:              make(map[string]contract.ToolExecutor),
		Crons:              make(map[string]contract.ToolExecutor),
		RemoteAgents:       make(map[string]contract.Runnable),
		Agents:             make(map[string]contract.Runnable),
		Graphs:             make(map[string]contract.Runnable),
		hookUnits:          make(map[string]contract.HookExecutor),
		packHooks:          opts.PackHooks,
		permSpec:           doc.Runtime.Permissions,
		outputPolicy:       opts.OutputPolicy,
		approvalOnDeny:     opts.ApprovalOnDeny,
		mcpOAuthStore:      opts.MCPOAuthTokenStore,
		skillSelOpts:       resolveSkillSelectionOptions(opts),
		logger:             logger,
	}
	rt.self = rt
	rt.interaction = opts.Interaction
	rt.protectedKeys = append(append([]string{}, opts.ProtectedStateKeys...), doc.Runtime.ProtectedStateKeys...)
	rt.Callbacks = opts.Callbacks
	// Provide runtime-wired HarnessCallbacks when caller omitted an explicit Callbacks implementation.
	if rt.Callbacks == nil {
		rt.Callbacks = &wiredCallbacks{rt: &rt.self}
	}
	// Tear down any partially opened backends or sidecars if assembly fails midway.
	if err := rt.assemble(ctx, opts); err != nil {
		_ = rt.Close()
		return nil, err
	}
	return rt, nil
}

// assemble initializes subsystems in lifecycle order: storage -> extensions -> app resources -> core -> execution -> agents -> graphs -> HTTP server.
func (r *Runtime) assemble(ctx context.Context, opts BuildOptions) error {
	// Start storage before extensions and application resources per documented runtime lifecycle.
	if err := r.initStores(ctx, opts); err != nil {
		return err
	}
	if err := r.initExtensions(ctx, opts); err != nil {
		return err
	}
	if err := r.startManagedResources(ctx, opts.Resources); err != nil {
		return err
	}
	if err := r.initCoreSubsystems(ctx, opts); err != nil {
		return err
	}
	if err := r.initExecutionSubsystems(ctx, opts); err != nil {
		return err
	}
	if err := r.initLifecycle(ctx, opts); err != nil {
		return err
	}
	if err := r.initEntrypoint(opts); err != nil {
		return err
	}
	// Restored jobs may invoke the entrypoint, so start workers only after it exists.
	if err := r.startScheduler(ctx); err != nil {
		return err
	}
	return r.initServer(opts)
}

// initEntrypoint builds the agents, then the graphs that use them, and picks the one that answers requests.
func (r *Runtime) initEntrypoint(opts BuildOptions) error {
	if err := r.initAgents(opts); err != nil {
		return err
	}
	if err := r.initGraphs(); err != nil {
		return err
	}
	return r.selectEntrypoint()
}

// startScheduler leaves builds without the work feature untouched.
func (r *Runtime) startScheduler(ctx context.Context) error {
	// Compile out the scheduler and its type references in minimal agents.
	if !features.Work {
		return nil
	}
	// Only a concrete live scheduler owns workers.
	if scheduler, ok := r.Work.(*work.Scheduler); ok {
		return scheduler.Start(ctx)
	}
	return nil
}

// initCoreSubsystems wires telemetry, security policies, skills, and sandboxes after storage and extensions are ready.
func (r *Runtime) initCoreSubsystems(ctx context.Context, opts BuildOptions) error {
	r.Telemetry = initTelemetry(r.Document.Runtime.Telemetry, r.Document.Metadata.Name, opts.SpanExporters)
	r.Rules = rules.NewEvaluator(r.Document.Runtime.Rules)
	r.Secrets = security.NewSecretResolver(r.Document.Runtime.Secrets, opts.SecretBackend)
	perms, err := security.NewPermissionPolicy(r.Document.Runtime.Permissions)
	if err != nil {
		return fmt.Errorf("init permissions: %w", err)
	}
	r.Permissions = perms
	r.wrapAssetStoreWithPolicy()
	if err := r.initDecisionModel(opts); err != nil {
		return fmt.Errorf("init decision model: %w", err)
	}
	r.Decisions = decisions.NewDecisions(r.DecisionProvider, r.Telemetry)
	// Reject invalid named questions at startup, before a tool can depend on them.
	if err := r.registerDecisions(); err != nil {
		return err
	}
	if features.Sandboxes {
		r.Sandboxes = sandbox.NewDockerExecutor(r.Document.Sandboxes, opts.SandboxRunner)
	}
	r.Sandboxes = wrapSandboxProviders(r.Sandboxes, opts.SandboxProviders)
	r.SandboxRegistry = r.initSandboxRegistry(opts.SandboxProviders)
	if !features.Skills {
		return nil
	}
	if err := r.initSkillLearning(ctx, opts); err != nil {
		return err
	}
	return r.initSkills(opts)
}

// initExecutionSubsystems wires MCP, tools, tasks, crons, hooks, remote A2A agents, external loops, and work scheduler.
func (r *Runtime) initExecutionSubsystems(ctx context.Context, opts BuildOptions) error {
	if err := r.initMCP(ctx, opts.HTTPClient); err != nil {
		return err
	}
	if err := r.initTools(ctx, opts); err != nil {
		return err
	}
	if err := r.initTasksAndCrons(ctx, opts); err != nil {
		return err
	}
	if err := r.initHooks(ctx, opts); err != nil {
		return err
	}
	return r.initRemoteAgents(opts.HTTPClient)
}

// initStores constructs session, durability, asset, memory, feedback, eval capture, and custom stores, honoring BuildOptions overrides.
func (r *Runtime) initStores(ctx context.Context, opts BuildOptions) error {
	storage := store.PlaceStorage(r.Document.Runtime.Storage, opts.StateDir)
	// Prefer an explicit programmatic SessionStore provider when injected via BuildOptions.
	if opts.SessionStore != nil {
		r.Store = opts.SessionStore
	} else {
		sessStore, err := store.NewSessionStore(ctx, storage.Sessions)
		if err != nil {
			return fmt.Errorf("init session store: %w", err)
		}
		r.Store = sessStore
	}
	if err := r.initAuxiliaryStores(ctx, storage, opts); err != nil {
		return err
	}
	if err := r.initCustomStores(storage.Custom); err != nil {
		return err
	}
	return r.registerOptionCustomStores(opts.CustomStores)
}

// initAuxiliaryStores initializes durability, asset, memory, feedback, and eval capture backends with BuildOptions overrides.
func (r *Runtime) initAuxiliaryStores(ctx context.Context, storage agentir.StorageRuntimeSpec, opts BuildOptions) error {
	// Prefer caller-injected DurabilityStore or pass custom DurabilityCodec into default backends.
	if opts.DurabilityStore != nil {
		r.Durability = opts.DurabilityStore
	} else {
		durStore, err := newDurabilityStore(storage.Durability, opts.DurabilityCodec)
		if err != nil {
			return fmt.Errorf("init durability store: %w", err)
		}
		r.Durability = durStore
	}
	// Prefer caller-injected AssetStore when configured.
	if opts.AssetStore != nil {
		r.Assets = opts.AssetStore
	} else {
		assetStore, err := newAssetStore(storage.Assets, r.BaseDir)
		if err != nil {
			return fmt.Errorf("init asset store: %w", err)
		}
		r.Assets = assetStore
	}
	// Prefer caller-injected MemoryStore when configured.
	if opts.MemoryStore != nil {
		r.Memory = opts.MemoryStore
	} else {
		memStore, err := store.NewMemoryKVStoreFromSpec(storage.Memory)
		if err != nil {
			return fmt.Errorf("init memory store: %w", err)
		}
		r.Memory = memStore
	}
	// Add revisions and search on top of the configured store so both views share one set of values.
	if opts.LongTermMemory != nil {
		r.LongTermMemory = opts.LongTermMemory
	} else {
		r.LongTermMemory = store.NewBackedLongTermStore(r.Memory, 0)
	}
	r.RunCoordinator = durability.NewRunCoordinator()
	if err := r.initMCPOAuthStore(ctx, storage, opts); err != nil {
		return err
	}
	return r.initReviewStores(ctx, storage, opts)
}

// initMCPOAuthStore opens explicit, custom-SessionStore-backed, SQLite, or in-memory MCP OAuth token/flow storage.
func (r *Runtime) initMCPOAuthStore(ctx context.Context, storage agentir.StorageRuntimeSpec, opts BuildOptions) error {
	// Priority 1: Honor an explicit MCPOAuthTokenStore (lifecycle.mcpOAuthStore or embedded.Options).
	if opts.MCPOAuthTokenStore != nil {
		r.mcpOAuthStore = opts.MCPOAuthTokenStore
		return nil
	}
	// Skip opening OAuth storage when MCP OAuth is unlinked or unused.
	if openMCPOAuthStore == nil || (!r.hasAnyOAuthMCP() && storage.MCPOAuth == nil) {
		return nil
	}
	oauthStore, err := r.openDefaultMCPOAuthStore(ctx, storage, opts)
	if err != nil {
		return err
	}
	r.mcpOAuthStore = oauthStore
	// Register closeable SQLite OAuth stores for Runtime.Close teardown.
	if closer, ok := oauthStore.(io.Closer); ok {
		r.extraClosers = append(r.extraClosers, closer)
	}
	return nil
}

// openDefaultMCPOAuthStore resolves the fallback OAuth store: custom SessionStore first, then configured SQLite/memory.
func (r *Runtime) openDefaultMCPOAuthStore(ctx context.Context, storage agentir.StorageRuntimeSpec, opts BuildOptions) (contract.MCPOAuthTokenStore, error) {
	// When no dedicated spec.storage.mcpOAuth is set and a custom SessionStore was provided, persist OAuth records there.
	if storage.MCPOAuth == nil && opts.SessionStore != nil && newSessionMCPOAuthStore != nil {
		oauthStore, err := newSessionMCPOAuthStore(r.Store)
		if err != nil {
			return nil, fmt.Errorf("init session-backed mcp oauth store: %w", err)
		}
		return oauthStore, nil
	}
	oauthStore, err := openMCPOAuthStore(ctx, storage, firstNonEmptyStr(opts.StateDir, r.BaseDir))
	if err != nil {
		return nil, fmt.Errorf("init mcp oauth store: %w", err)
	}
	return oauthStore, nil
}

// initReviewStores wires feedback and mounts Evals only when explicitly configured via IR, options, or env flags.
func (r *Runtime) initReviewStores(ctx context.Context, storage agentir.StorageRuntimeSpec, opts BuildOptions) error {
	if features.Feedback {
		fbStore, err := newFeedbackStore(ctx, storage.Feedback)
		if err != nil {
			return fmt.Errorf("init feedback store: %w", err)
		}
		r.Feedback = fbStore
		r.initDurableFeedbackStores(opts, fbStore)
	}
	if !features.OnlineEval {
		return nil
	}
	return r.initOnlineEvalStores(ctx, storage, opts)
}

// initDurableFeedbackStores attaches caller-provided, backend-backed, or default in-memory durable feedback state and outbox stores.
func (r *Runtime) initDurableFeedbackStores(opts BuildOptions, fbStore contract.FeedbackStore) {
	if opts.DurableFeedbackStore != nil {
		r.DurableFeedbackStore = opts.DurableFeedbackStore
	} else if durable, ok := fbStore.(feedback.DurableFeedbackStore); ok {
		r.DurableFeedbackStore = durable
	} else {
		r.DurableFeedbackStore = feedback.NewMemoryStateStore()
	}
	if opts.FeedbackOutbox != nil {
		r.FeedbackOutbox = opts.FeedbackOutbox
	} else {
		r.FeedbackOutbox = feedback.NewMemoryOutbox()
	}
}

// auditEvaluation emits a committed event only when a telemetry recorder is present.
func (r *Runtime) auditEvaluation(event contract.AuditEvent) {
	// Some test runtimes use no recorder.
	if r.Telemetry != nil {
		r.Telemetry.RecordAudit(event)
	}
}

// needsEvaluationStore enables review for declared online evaluators and hooks.
func (r *Runtime) needsEvaluationStore(opts BuildOptions) bool {
	return opts.OnlineEvaluator != nil || opts.EvalExporter != nil || r.Document.Runtime.Server.OnlineEval || evalEnvEnabled() || r.recordsScores()
}

// initOnlineEvalStores wires eval policy, queue, capture, and exporter hooks while keeping r.Evals nil when unconfigured (WIRE022).
func (r *Runtime) initOnlineEvalStores(ctx context.Context, storage agentir.StorageRuntimeSpec, opts BuildOptions) error {
	r.EvalExporter = opts.EvalExporter
	r.EvalPolicyRegistry = opts.EvalPolicyRegistry
	r.EvalDeferredQueue = opts.EvalDeferredQueue
	r.LocalCaptureStore = opts.LocalCaptureStore
	// Honor an explicit EvalCaptureStore override injected via BuildOptions.
	if opts.EvalStore != nil {
		r.Evals = opts.EvalStore
		return r.ensureDefaultOnlineEvalHooks(firstNonEmptyStr(opts.StateDir, r.BaseDir))
	}
	// Leave r.Evals nil when neither storage.evals nor eval env flags opt in, so /evaluations/online returns 404.
	if storage.Evals == nil && !r.needsEvaluationStore(opts) {
		return nil
	}
	evalStore, err := newEvalCaptureStore(ctx, storage.Evals, firstNonEmptyStr(opts.StateDir, r.BaseDir))
	// Fail closed when eval capture storage initialization or schema migration fails.
	if err != nil {
		return fmt.Errorf("init evals store: %w", err)
	}
	r.Evals = evalStore
	if r.Evals == nil {
		return nil
	}
	return r.ensureDefaultOnlineEvalHooks(firstNonEmptyStr(opts.StateDir, r.BaseDir))
}

// ensureDefaultOnlineEvalHooks populates default PolicyRegistry, DeferredQueue, and opted-in LocalCaptureStore instances.
func (r *Runtime) ensureDefaultOnlineEvalHooks(stateDir string) error {
	envCfg := evalEnvConfig()
	if r.EvalPolicyRegistry == nil {
		r.EvalPolicyRegistry = evals.NewPolicyRegistry(&envCfg)
	}
	if r.EvalDeferredQueue == nil {
		r.EvalDeferredQueue = evals.NewDeferredQueue()
	}
	// Create a local JSONL capture store only when env capture is explicitly enabled with positive sample rate.
	if r.LocalCaptureStore == nil && envCfg.CaptureEnabled && envCfg.CaptureSampleRate > 0 && isEnvExplicitlyEnabled(os.Getenv("HARNEST_EVAL_CAPTURE")) && strings.TrimSpace(stateDir) != "" {
		cs, err := evals.NewLocalCaptureStore(filepath.Join(stateDir, ".harnest", "eval_captures"))
		if err != nil {
			return fmt.Errorf("init local capture store: %w", err)
		}
		r.LocalCaptureStore = cs
	}
	return nil
}

// initCustomStores registers named memory or SQLite KV stores declared under runtime.storage.custom.
func (r *Runtime) initCustomStores(specs map[string]agentir.StorageBackendSpec) error {
	reg := store.NewCustomStoreRegistry()
	for name, spec := range specs {
		cp := spec
		// Assign a unique default SQLite file per custom store when path and urlEnv are omitted.
		if strings.EqualFold(strings.TrimSpace(cp.Kind), "sqlite") && cp.Path == nil && cp.URLEnv == nil {
			defPath := filepath.Join(".harnest", "custom_"+name+".db")
			cp.Path = &defPath
		}
		kv, err := store.NewMemoryKVStoreFromSpec(&cp)
		if err != nil {
			return fmt.Errorf("init custom store %q: %w", name, err)
		}
		if err := reg.RegisterMemoryStore(name, kv); err != nil {
			_ = closeAny(kv, nil)
			return fmt.Errorf("register custom store %q: %w", name, err)
		}
		r.extraClosers = append(r.extraClosers, kv)
	}
	r.CustomStores = reg
	return nil
}

// newDurabilityStore creates a memory or SQLite DurabilityStore with optional custom codec, failing closed on unsupported kinds.
func newDurabilityStore(spec *agentir.StorageBackendSpec, codec contract.DurabilityCodec) (contract.DurabilityStore, error) {
	// Default to an in-memory store when no durability backend is declared.
	if spec == nil {
		return durability.NewMemoryStore(codec), nil
	}
	switch strings.ToLower(strings.TrimSpace(spec.Kind)) {
	case "", "memory":
		return durability.NewMemoryStore(codec), nil
	case "sqlite":
		if !features.SQLite {
			return nil, fmt.Errorf("SQLite driver not linked")
		}
		return durability.NewSQLiteStore(resolveStoragePath(spec, store.DefaultDurabilitySQLitePath), codec)
	default:
		return nil, fmt.Errorf("unsupported durability backend kind %q", spec.Kind)
	}
}

// newAssetStore creates a memory or filesystem AssetStore, failing closed on unsupported kinds.
func newAssetStore(spec *agentir.StorageBackendSpec, baseDir string) (contract.AssetStore, error) {
	// Default to an in-memory store when no asset backend is declared.
	if spec == nil {
		return assets.NewMemoryAssetStore(assets.Config{}), nil
	}
	switch strings.ToLower(strings.TrimSpace(spec.Kind)) {
	case "", "memory":
		return assets.NewMemoryAssetStore(assets.Config{}), nil
	case "filesystem", "fs":
		return assets.NewFilesystemAssetStore(resolveAssetRoot(spec, baseDir), assets.Config{})
	default:
		return nil, fmt.Errorf("unsupported asset backend kind %q", spec.Kind)
	}
}

// newFeedbackStore creates a memory or SQLite FeedbackStore, failing closed on unsupported kinds.
func newFeedbackStore(_ context.Context, spec *agentir.StorageBackendSpec) (contract.FeedbackStore, error) {
	// Default to an in-memory store when no feedback backend is declared.
	if spec == nil {
		return feedback.NewMemoryStore(), nil
	}
	switch strings.ToLower(strings.TrimSpace(spec.Kind)) {
	case "", "memory":
		return feedback.NewMemoryStore(), nil
	case "sqlite":
		if !features.SQLite {
			return nil, fmt.Errorf("SQLite driver not linked")
		}
		return feedback.NewSQLiteStore(resolveStoragePath(spec, store.DefaultFeedbackSQLitePath))
	default:
		return nil, fmt.Errorf("unsupported feedback backend kind %q (use memory or sqlite)", spec.Kind)
	}
}

// newEvalCaptureStore creates a memory or SQLite EvalCaptureStore, returning nil for "none" and failing closed on unsupported kinds.
func newEvalCaptureStore(_ context.Context, spec *agentir.StorageBackendSpec, baseDir string) (contract.EvalCaptureStore, error) {
	// Default to an in-memory capture store when env flags enabled evals without an explicit backend spec.
	if spec == nil {
		return evals.NewMemoryStore(), nil
	}
	// Dispatch to nil, memory, or pure-Go SQLite based on normalized backend kind.
	switch strings.ToLower(strings.TrimSpace(spec.Kind)) {
	case "none":
		return nil, nil
	case "", "memory":
		return evals.NewMemoryStore(), nil
	case "sqlite":
		if !features.SQLite {
			return nil, fmt.Errorf("SQLite driver not linked")
		}
		return evals.NewSQLiteStore(resolveSQLiteStoragePath(spec, baseDir, store.DefaultEvalsSQLitePath))
	default:
		return nil, fmt.Errorf("unsupported evals storage kind %q (use none, memory, or sqlite; for external sinks use lifecycle.evalExporter)", spec.Kind)
	}
}

// initTelemetry builds a telemetry Recorder via telemetry.NewFromIR so OTEL_* env vars and logs config take effect.
func initTelemetry(spec agentir.TelemetryRuntimeSpec, serviceName string, exporters []contract.SpanExporter) *telemetry.Recorder {
	rec := telemetry.NewFromIR(spec, serviceName)
	// Attach programmatically supplied SpanExporters after IR/env telemetry initialization.
	if len(exporters) > 0 {
		rec.AddExporter(exporters...)
	}
	return rec
}

// resolveStoragePath picks spec.Path, then the env var named by spec.URLEnv, falling back to fallbackPath.
func resolveStoragePath(spec *agentir.StorageBackendSpec, fallbackPath string) string {
	if spec != nil && spec.Path != nil && strings.TrimSpace(*spec.Path) != "" {
		return strings.TrimSpace(*spec.Path)
	}
	if spec != nil && spec.URLEnv != nil && strings.TrimSpace(*spec.URLEnv) != "" {
		if val := strings.TrimSpace(os.Getenv(strings.TrimSpace(*spec.URLEnv))); val != "" {
			return val
		}
	}
	return fallbackPath
}

// resolveAssetRoot resolves a filesystem asset directory anchored under baseDir when relative.
func resolveAssetRoot(spec *agentir.StorageBackendSpec, baseDir string) string {
	raw := resolveStoragePath(spec, store.DefaultAssetsPath)
	if !filepath.IsAbs(raw) && strings.TrimSpace(baseDir) != "" {
		return filepath.Join(baseDir, raw)
	}
	return raw
}

// resolveSQLiteStoragePath resolves a SQLite file path, anchoring relative filesystem paths under baseDir when non-empty.
func resolveSQLiteStoragePath(spec *agentir.StorageBackendSpec, baseDir, fallbackPath string) string {
	raw := resolveStoragePath(spec, fallbackPath)
	// Preserve SQLite in-memory and URI connection strings verbatim without directory joining.
	if raw == ":memory:" || strings.HasPrefix(raw, "file:") {
		return raw
	}
	// Anchor relative SQLite paths under baseDir so default .harnest/*.db files stay inside the bundle root.
	if !filepath.IsAbs(raw) && strings.TrimSpace(baseDir) != "" {
		return filepath.Join(baseDir, raw)
	}
	return raw
}

// Close shuts down scheduler, telemetry, MCP connections, units, external loops, and all storage backends.
func (r *Runtime) Close() error {
	// Skip shutdown when receiver is nil during partial initialization.
	if r == nil {
		return nil
	}
	// Drain scoring and export before closing callbacks and capture storage.
	r.evaluator.Close()
	firstErr := r.closeBackground(nil)
	firstErr = closeAny(r.Telemetry, firstErr)
	// Tear down per-session plugin MCP connections owned by the HTTP server.
	firstErr = closeAny(r.Server, firstErr)
	for _, client := range r.MCPClients {
		if err := client.Close(); err != nil && firstErr == nil {
			firstErr = err
		}
	}
	firstErr = closeClosableTools(r.Tools, firstErr)
	firstErr = closeClosableTools(r.Tasks, firstErr)
	firstErr = closeClosableTools(r.Crons, firstErr)
	for _, res := range r.extraClosers {
		firstErr = closeAny(res, firstErr)
	}
	// Tear down in reverse startup order: app resources -> extensions -> storage.
	firstErr = r.closeManagedResources(firstErr)
	if r.Extensions != nil {
		if err := r.Extensions.Stop(context.Background()); err != nil && firstErr == nil {
			firstErr = err
		}
	}
	firstErr = closeAny(r.Store, firstErr)
	firstErr = closeAny(r.Durability, firstErr)
	firstErr = closeAny(r.Assets, firstErr)
	firstErr = closeAny(r.Memory, firstErr)
	firstErr = closeAny(r.Feedback, firstErr)
	firstErr = closeAny(r.Evals, firstErr)
	return r.closeSkillLearning(firstErr)
}

// closeBackground finishes queued work and stops accepting more. Calling it again does nothing.
func (r *Runtime) closeBackground(firstErr error) error {
	// A partly assembled runtime has no work yet.
	if r == nil {
		return firstErr
	}
	// Usually there is nothing to wait for. Otherwise say why the process is still there.
	notice := time.AfterFunc(time.Second, func() {
		r.logger.Warn("finishing background work before stopping; interrupt again to stop now", "at_most", shutdownGrace.String())
	})
	defer notice.Stop()
	// Queue the last finished runs before the scheduler stops accepting work.
	r.features.close()
	return closeAny(r.Work, firstErr)
}

// closeAny releases a resource if it implements Close() error or Close(), preserving the first error.
func closeAny(v any, firstErr error) error {
	// Skip untyped nil and boxed typed-nil pointers during partial Build teardown.
	if isNilCloseTarget(v) {
		return firstErr
	}
	if closer, ok := v.(interface{ Close() error }); ok {
		if err := closer.Close(); err != nil && firstErr == nil {
			return err
		}
		return firstErr
	}
	if closer, ok := v.(interface{ Close() }); ok {
		closer.Close()
	}
	return firstErr
}

// isNilCloseTarget reports whether an interface value is nil or wraps a typed-nil pointer/reference.
func isNilCloseTarget(v any) bool {
	if v == nil {
		return true
	}
	rv := reflect.ValueOf(v)
	// Guard reflect.Value.IsNil() to reference kinds that support nil checks.
	switch rv.Kind() {
	case reflect.Pointer, reflect.Interface, reflect.Map, reflect.Slice, reflect.Chan, reflect.Func:
		return rv.IsNil()
	default:
		return false
	}
}

// closeClosableTools closes any tool executors implementing io.Closer and preserves the first error.
func closeClosableTools(tools map[string]contract.ToolExecutor, firstErr error) error {
	for _, exec := range tools {
		closer, ok := exec.(io.Closer)
		// Skip non-closeable tool executors.
		if !ok || closer == nil {
			continue
		}
		if err := closer.Close(); err != nil && firstErr == nil {
			firstErr = err
		}
	}
	return firstErr
}

// initSkills loads progressive-disclosure skill metadata when static, dynamic, or learned skills are enabled.
func (r *Runtime) initSkills(opts BuildOptions) error {
	// Skip loader initialization when neither static bundle skills, dynamic sources, nor learning are active.
	if len(r.Document.Skills) == 0 && len(opts.SkillSources) == 0 && r.SkillLearning == nil {
		return nil
	}
	// Enforce PermissionPolicy.AllowRead on local skill paths before loading SKILL.md files.
	if err := r.checkSkillReadPermissions(); err != nil {
		return fmt.Errorf("init skills: %w", err)
	}
	loader, err := skills.NewLoader(r.BaseDir, r.Document.Skills)
	if err != nil {
		return fmt.Errorf("init skills: %w", err)
	}
	r.Skills = loader
	r.registerOptionSkillSources(opts.SkillSources)
	// Released skills are read live, so a cleared flag takes effect on the next turn.
	if r.SkillLearning != nil {
		r.SkillLearning.ActivateOnLoader(r.Skills)
	}
	r.SkillSelector = r.resolveDefaultSkillSelector()
	return nil
}

// resolveDefaultSkillSelector inspects the entrypoint agent for SkillSelectionSpec using the configured provider or ranker.
func (r *Runtime) resolveDefaultSkillSelector() skills.Selector {
	if r.Document.Entrypoint.Kind == "agent" {
		if spec, ok := r.Document.Agents[r.Document.Entrypoint.ID]; ok && spec.SkillSelection != nil {
			return r.agentSkillSelector(spec)
		}
	}
	return skills.AllSelector{}
}

// initMCP dials all declared MCP servers with PermissionPolicy URL checking, OAuth 2.1 wiring, BaseDir, ApprovalOnDeny, and subscriptions.
func (r *Runtime) initMCP(ctx context.Context, hc *http.Client) error {
	if !features.MCP {
		return nil
	}
	r.initMCPOAuthManager(hc)
	baseOpts := mcpConnectOptions{
		BaseDir:      r.BaseDir,
		URLChecker:   r.outboundURLChecker(),
		OAuthManager: r.mcpOAuthHandle,
	}
	for id, spec := range r.Document.MCPServers {
		serverOpts := baseOpts
		// Honor per-server approval.onDeny before falling back to runtime-wide ApprovalOnDeny.
		serverOpts.ApprovalOnDeny = effectiveMCPOnDeny(spec, r.approvalOnDeny)
		client, err := dialMCPServer(ctx, id, spec, hc, serverOpts)
		if err != nil {
			return fmt.Errorf("connect mcp %q: %w", id, err)
		}
		r.MCPClients[id] = client
		// Defer resource subscriptions when an OAuth MCP server has not yet completed authenticated startup.
		if mcpClientIsOAuthPending != nil && mcpClientIsOAuthPending(client) {
			continue
		}
		if err := r.startSubscriptionsForMCP(ctx, id, spec, client); err != nil {
			return err
		}
	}
	return nil
}

// initMCPOAuthManager constructs and registers the per-user OAuth 2.1 manager when any MCP server enables oauth.
func (r *Runtime) initMCPOAuthManager(hc *http.Client) {
	// Skip allocation cleanly when MCP OAuth hooks are not linked or no server enables OAuth.
	if newMCPOAuthRuntime == nil || !r.hasAnyOAuthMCP() {
		return
	}
	svc, handle := newMCPOAuthRuntime(r.mcpOAuthStore, hc, r.outboundURLChecker(), func(serverID string) mcpClient {
		return r.MCPClients[serverID]
	})
	r.MCPOAuth = svc
	r.mcpOAuthHandle = handle
	for id, spec := range r.Document.MCPServers {
		// Register only OAuth-enabled remote MCP servers onto the manager.
		if spec.OAuth.IsEnabled() && registerMCPOAuthServer != nil {
			registerMCPOAuthServer(handle, id, spec)
		}
	}
}

// hasAnyOAuthMCP reports whether at least one MCPServerSpec in the document enables user OAuth 2.1.
func (r *Runtime) hasAnyOAuthMCP() bool {
	for _, spec := range r.Document.MCPServers {
		if spec.OAuth.IsEnabled() {
			return true
		}
	}
	return false
}

// agentHasOAuthMCP reports whether spec references at least one OAuth-enabled MCP server.
func (r *Runtime) agentHasOAuthMCP(spec agentir.AgentSpec) bool {
	for _, mcpID := range spec.MCP {
		if srv, ok := r.Document.MCPServers[mcpID]; ok && srv.OAuth.IsEnabled() {
			return true
		}
	}
	return false
}

// buildDynamicAgentToolsFunc returns a per-turn resolver that lazily discovers OAuth-pending tools and rebinds live MCP catalogs.
func (r *Runtime) buildDynamicAgentToolsFunc(id string, spec agentir.AgentSpec, agentHooks contract.HookExecutor) func(context.Context, contract.Principal) map[string]loop.ToolBinding {
	// Keep nil for agents without OAuth MCP servers so static binding fast-paths remain untouched.
	if !r.agentHasOAuthMCP(spec) {
		return nil
	}
	return func(ctx context.Context, principal contract.Principal) map[string]loop.ToolBinding {
		r.tryDiscoverPendingOAuthMCPTools(ctx, spec.MCP, principal.UserID)
		return r.agentBindings(id, spec, agentHooks)
	}
}

// tryDiscoverPendingOAuthMCPTools best-effort initializes tool catalogs for OAuth-pending servers when userID holds a token.
func (r *Runtime) tryDiscoverPendingOAuthMCPTools(ctx context.Context, mcpIDs []string, userID string) {
	// Skip discovery when no authenticated user identity or MCP discovery hook is available.
	if strings.TrimSpace(userID) == "" || mcpClientIsOAuthPending == nil || mcpDiscoverUserTools == nil {
		return
	}
	for _, mcpID := range mcpIDs {
		client := r.MCPClients[mcpID]
		// Attempt discovery only for servers still awaiting their first authenticated tools/list.
		if client != nil && mcpClientIsOAuthPending(client) {
			_ = mcpDiscoverUserTools(ctx, client, userID)
		}
	}
}

// startSubscriptionsForMCP activates background MCPSubscription watchers when spec.Subscriptions is non-empty.
func (r *Runtime) startSubscriptionsForMCP(ctx context.Context, id string, spec agentir.MCPServerSpec, client mcpClient) error {
	if len(spec.Subscriptions) == 0 || startMCPSubscription == nil {
		return nil
	}
	closer, err := startMCPSubscription(ctx, client, spec.Subscriptions)
	if err != nil {
		return fmt.Errorf("subscribe mcp %q: %w", id, err)
	}
	if closer != nil {
		r.extraClosers = append(r.extraClosers, closer)
	}
	return nil
}

// initTools binds native Go tools and custom factory tools.
func (r *Runtime) initTools(ctx context.Context, opts BuildOptions) error {
	for id, spec := range r.Document.Tools {
		exec, err := resolveToolExecutor(ctx, id, spec, r.BaseDir, opts)
		if err != nil {
			return fmt.Errorf("init tool %q: %w", id, err)
		}
		if exec != nil {
			r.Tools[id] = exec
		}
	}
	return nil
}

// initTasksAndCrons prepares the scheduler for startup after agent construction.
func (r *Runtime) initTasksAndCrons(ctx context.Context, opts BuildOptions) error {
	if !features.Work {
		return nil
	}
	wcfg := work.Config{Handler: r.dispatchTask}
	// Wire a JSON-file TaskStore when a durability storage path is configured so tasks/crons survive restarts.
	if durSpec := r.Document.Runtime.Storage.Durability; durSpec != nil && durSpec.Path != nil && strings.TrimSpace(*durSpec.Path) != "" {
		durSpec = store.PlaceStorage(r.Document.Runtime.Storage, opts.StateDir).Durability
		storePath := filepath.Join(filepath.Dir(resolveStoragePath(durSpec, store.DefaultDurabilitySQLitePath)), "work_tasks.json")
		if ts, err := work.NewJSONFileTaskStore(storePath); err == nil {
			wcfg.Store = ts
		}
	}
	sched := work.NewScheduler(wcfg)
	r.Work = sched
	if err := r.registerTasks(ctx, sched, opts); err != nil {
		return err
	}
	return r.registerCrons(ctx, sched, opts)
}

// registerTasks resolves and registers every IR TaskSpec onto sched.
func (r *Runtime) registerTasks(ctx context.Context, sched *work.Scheduler, opts BuildOptions) error {
	for id, spec := range r.Document.Tasks {
		toolSpec := syntheticToolSpec(spec.Name, spec.Description, spec.Runtime, spec.TimeoutSeconds)
		exec, err := resolveToolExecutor(ctx, id, toolSpec, r.BaseDir, opts)
		if err != nil {
			return fmt.Errorf("init task %q: %w", id, err)
		}
		if exec != nil {
			r.Tasks[id] = exec
		}
		// Key direct schedules by the IR ID even when the display name differs.
		sched.RegisterTarget(id, spec)
		if err := sched.RegisterTask(spec); err != nil {
			return fmt.Errorf("register task %q: %w", id, err)
		}
	}
	return nil
}

// registerCrons resolves optional inline cron runtimes and registers every IR CronSpec onto sched.
func (r *Runtime) registerCrons(ctx context.Context, sched *work.Scheduler, opts BuildOptions) error {
	for id, spec := range r.Document.Crons {
		if spec.Runtime != nil {
			toolSpec := syntheticToolSpec(spec.Name, spec.Description, *spec.Runtime, spec.TimeoutSeconds)
			exec, err := resolveToolExecutor(ctx, id, toolSpec, r.BaseDir, opts)
			if err != nil {
				return fmt.Errorf("init cron %q: %w", id, err)
			}
			if exec != nil {
				r.Crons[id] = exec
			}
		}
		// Dynamic declarations are explicit targets, never fixed schedules.
		if spec.Dynamic {
			sched.RegisterTarget(id, r.cronTaskPolicy(spec))
			continue
		}
		// Fixed schedules keep their original independent lifecycle.
		if err := sched.RegisterCron(spec); err != nil {
			return fmt.Errorf("register cron %q: %w", id, err)
		}
	}
	return nil
}

// dispatchTask resolves a queued task or cron invocation to its backing ToolExecutor.
func (r *Runtime) dispatchTask(ctx context.Context, effect contract.DeferTaskEffect) (any, error) {
	// Private scheduled jobs recheck the deployed target and session before any work.
	if effect.CronOwner != nil {
		return r.runOwnedCron(ctx, effect)
	}
	exec := r.lookupTaskExecutor(effect.Task)
	if exec == nil {
		return nil, fmt.Errorf("no executor registered for task %q", effect.Task)
	}
	ctx = attachUnitCallMetadata(ctx, unitCallMeta{
		framework: "harnest",
		agentName: agentNameFromContext(ctx),
		isRoot:    true,
	})
	res, err := exec.Execute(ctx, contract.ToolCallRequest{
		InvocationID: effect.RunID,
		CallID:       effect.CallID,
		Name:         effect.Task,
		Input:        effect.Input,
	})
	if err != nil {
		return nil, err
	}
	if res.IsErr {
		return nil, fmt.Errorf("task %q failed: %s", effect.Task, res.Error)
	}
	return res.Output, nil
}

// lookupTaskExecutor searches Tasks, Crons, and fallback Tools by ID or declared Name.
func (r *Runtime) lookupTaskExecutor(name string) contract.ToolExecutor {
	if exec := lookupNamedExecutor(r.Tasks, r.Document.Tasks, name); exec != nil {
		return exec
	}
	if exec := lookupCronExecutor(r.Crons, r.Document.Crons, name); exec != nil {
		return exec
	}
	return findIRToolExecutor(r, name)
}

// lookupNamedExecutor matches a task ID directly or falls back to matching TaskSpec.Name.
func lookupNamedExecutor(execs map[string]contract.ToolExecutor, specs map[string]agentir.TaskSpec, name string) contract.ToolExecutor {
	if exec, ok := execs[name]; ok && exec != nil {
		return exec
	}
	for id, spec := range specs {
		if spec.Name == name && execs[id] != nil {
			return execs[id]
		}
	}
	return nil
}

// lookupCronExecutor matches a cron ID directly or falls back to matching CronSpec.Name.
func lookupCronExecutor(execs map[string]contract.ToolExecutor, specs map[string]agentir.CronSpec, name string) contract.ToolExecutor {
	// Dynamic handlers require an authorized session and cannot be invoked as unscoped tasks.
	if exec, ok := execs[name]; ok && exec != nil && !specs[name].Dynamic {
		return exec
	}
	for id, spec := range specs {
		// Apply the same restriction to lookups by display name.
		if !spec.Dynamic && spec.Name == name && execs[id] != nil {
			return execs[id]
		}
	}
	return nil
}

// initHooks resolves all declared HookUnitSpecs and chains GlobalHooks with entrypoint agent hooks.
func (r *Runtime) initHooks(ctx context.Context, opts BuildOptions) error {
	for id, spec := range r.Document.Hooks {
		// A lifecycle step returns its own result and never runs as a hook.
		if r.Document.IsPrivateCallback(id) {
			continue
		}
		exec, err := r.resolveHookExecutor(ctx, id, spec, opts)
		if err != nil {
			return fmt.Errorf("init hook %q: %w", id, err)
		}
		if exec != nil {
			r.hookUnits[id] = exec
		}
	}
	var entryHooks contract.HookExecutor
	if r.Document.Entrypoint.Kind == "agent" {
		if spec, ok := r.Document.Agents[r.Document.Entrypoint.ID]; ok {
			entryHooks = r.buildAgentHookExecutor(spec.Hooks)
		}
	}
	// The rules run first, so no hook can allow what they block.
	r.Hooks = chainHookExecutors(r.sharedHooks(opts.GlobalHooks), entryHooks)
	return nil
}

// resolveHookExecutor prefers caller-supplied HookUnits and otherwise adapts a resolved ToolExecutor.
func (r *Runtime) resolveHookExecutor(ctx context.Context, id string, spec agentir.HookUnitSpec, opts BuildOptions) (contract.HookExecutor, error) {
	if h, ok := opts.HookUnits[id]; ok {
		return h, nil
	}
	if h, ok := opts.HookUnits[spec.Name]; ok {
		return h, nil
	}
	toolSpec := syntheticToolSpec(spec.Name, spec.Description, spec.Runtime, spec.TimeoutSeconds)
	exec, err := resolveToolExecutor(ctx, id, toolSpec, r.BaseDir, opts)
	if err != nil {
		return nil, err
	}
	if exec == nil {
		return nil, nil
	}
	r.extraClosers = append(r.extraClosers, exec)
	return &toolHookExecutor{name: spec.Name, exec: exec}, nil
}

// buildAgentHookExecutor compiles an AgentSpec.Hooks map into an ordered composite contract.HookExecutor.
func (r *Runtime) buildAgentHookExecutor(hookMap map[string]agentir.HookList) contract.HookExecutor {
	if len(hookMap) == 0 {
		return nil
	}
	phases := make(map[string][]contract.HookExecutor, len(hookMap))
	for phase, refs := range hookMap {
		ordered := r.resolveOrderedPhaseHooks(refs)
		if len(ordered) > 0 {
			phases[phase] = ordered
		}
	}
	if len(phases) == 0 {
		return nil
	}
	return &compositeHookExecutor{phases: phases}
}

// resolveOrderedPhaseHooks sorts HookRefSpec entries stably by Order and maps unit IDs to executors.
func (r *Runtime) resolveOrderedPhaseHooks(refs agentir.HookList) []contract.HookExecutor {
	sorted := make([]agentir.HookRefSpec, len(refs))
	copy(sorted, refs)
	sort.SliceStable(sorted, func(i, j int) bool {
		return sorted[i].Order < sorted[j].Order
	})
	var out []contract.HookExecutor
	for _, ref := range sorted {
		if h, ok := r.hookUnits[ref.Unit]; ok && h != nil {
			out = append(out, h)
		}
	}
	return out
}

// initRemoteAgents constructs pure-Go A2A JSON-RPC clients for every declared RemoteAgentSpec.
func (r *Runtime) initRemoteAgents(hc *http.Client) error {
	if !features.RemoteAgents {
		return nil
	}
	policyHC := wrapHTTPClientWithURLPolicy(hc, r.outboundURLChecker())
	for id, spec := range r.Document.RemoteAgents {
		client, err := remotea2a.NewClient(spec, policyHC)
		if err != nil {
			return fmt.Errorf("init remote agent %q: %w", id, err)
		}
		r.RemoteAgents[id] = client
	}
	return nil
}

// syntheticToolSpec adapts task, cron, or hook runtime specs into ToolSpec for shared factory resolution.
func syntheticToolSpec(name string, desc *string, runtimeSpec agentir.ToolRuntimeSpec, timeoutSec *int) agentir.ToolSpec {
	var opts *agentir.ToolOptionsSpec
	if timeoutSec != nil && *timeoutSec > 0 {
		opts = &agentir.ToolOptionsSpec{TimeoutSeconds: timeoutSec}
	}
	return agentir.ToolSpec{
		Name:        name,
		Description: desc,
		Runtime:     runtimeSpec,
		Options:     opts,
	}
}

// resolveToolExecutor selects a NativeGoTools match, a client-tool no-op, or the ToolFactory result.
func resolveToolExecutor(ctx context.Context, id string, spec agentir.ToolSpec, baseDir string, opts BuildOptions) (contract.ToolExecutor, error) {
	if exec, ok := opts.NativeGoTools[id]; ok {
		return exec, nil
	}
	if exec, ok := opts.NativeGoTools[spec.Name]; ok {
		return exec, nil
	}
	// Client tools execute in the caller session and bypass server-side tool factories.
	if spec.Options != nil && spec.Options.ClientTool {
		return nil, nil
	}
	if opts.ToolFactory != nil {
		return opts.ToolFactory(ctx, id, spec, baseDir)
	}
	return nil, fmt.Errorf("no executor registered for tool %q (kind=%q)", id, spec.Runtime.Kind)
}

// initAgents compiles IR AgentSpecs into loop.Agent Runnables including ModelLifecycles and subagent delegation links.
func (r *Runtime) initAgents(opts BuildOptions) error {
	r.registerModelLifecycleClosers(opts.ModelLifecycles)
	llmClient := r.modelClient(opts)
	building := make(map[string]bool)
	for id := range r.Document.Agents {
		if _, err := r.buildAgentRecursive(id, llmClient, opts, building); err != nil {
			return err
		}
	}
	return nil
}

// agentSkillSelector constructs a selector wired to DecisionProvider or SkillRanker with IR overrides and BuildOptions defaults.
func (r *Runtime) agentSkillSelector(spec agentir.AgentSpec) skills.Selector {
	if !features.Skills {
		return nil
	}
	// Prefer a direct DecisionSkillSelector when decision mode has a configured provider, ranker, or strict error fallback.
	if spec.SkillSelection != nil && strings.EqualFold(strings.TrimSpace(spec.SkillSelection.Mode), "decision") {
		selOpts := mergeSkillSelectionSpec(r.skillSelOpts, spec.SkillSelection)
		strictError := spec.SkillSelection.Fallback != nil && strings.EqualFold(strings.TrimSpace(*spec.SkillSelection.Fallback), "error")
		if r.DecisionProvider != nil || r.SkillRanker != nil || strictError {
			return skills.DecisionSkillSelector{
				Provider:          r.DecisionProvider,
				Ranker:            r.SkillRanker,
				Instructions:      selOpts.instructions,
				MaxCandidates:     selOpts.maxCandidates,
				Timeout:           selOpts.timeout,
				FallbackToKeyword: selOpts.fallbackToKeyword && !strictError,
			}
		}
	}
	return skills.NewSelectorForSpec(spec.SkillSelection, r.skillDecisionFunc())
}

// buildAgentRecursive constructs an Agent and its declared subagents while guarding against cycles.
func (r *Runtime) buildAgentRecursive(id string, llmClient llm.Client, opts BuildOptions, building map[string]bool) (contract.Runnable, error) {
	if existing, ok := r.Agents[id]; ok {
		return existing, nil
	}
	if building[id] {
		return nil, fmt.Errorf("cyclic subagent reference involving %q", id)
	}
	spec, ok := r.Document.Agents[id]
	if !ok {
		return nil, fmt.Errorf("unknown agent %q", id)
	}
	building[id] = true
	defer delete(building, id)

	r.grantAgentSandboxes(id, spec)
	subagents, err := r.buildSubagentBindings(spec.Subagents, llmClient, opts, building)
	if err != nil {
		return nil, err
	}
	instr, err := r.loadAgentInstruction(spec.Instruction)
	if err != nil {
		return nil, fmt.Errorf("agent %q instruction: %w", id, err)
	}
	agentHooks := chainHookExecutors(r.sharedHooks(opts.GlobalHooks), r.buildAgentHookExecutor(spec.Hooks))
	baseModelCfg := r.resolveAgentModelConfig(spec.Model, opts.ModelLifecycles)
	agentOutPolicy := resolveOutputPolicy(opts.OutputPolicy, spec.OutputPolicy)
	if r.Document.Entrypoint.Kind == "agent" && r.Document.Entrypoint.ID == id {
		r.outputPolicy = agentOutPolicy
	}
	policy := opts.agentTokenPolicy(id, spec.TokenPolicy)
	agent, err := loop.NewAgent(loop.Config{
		Agent:              spec,
		Model:              baseModelCfg,
		Instruction:        instr,
		LLM:                llmClient,
		Store:              r.Store,
		Assets:             r.Assets,
		Callbacks:          r.Callbacks,
		Hooks:              agentHooks,
		Telemetry:          r.Telemetry,
		OutputPolicy:       agentOutPolicy,
		TokenPolicy:        policy,
		Skills:             r.Skills,
		SkillSelector:      r.agentSkillSelector(spec),
		Tools:              r.agentBindings(id, spec, agentHooks),
		DynamicTools:       r.buildDynamicAgentToolsFunc(id, spec, agentHooks),
		BindCronSession:    features.Work && r.hasDynamicCrons(),
		Subagents:          subagents,
		ResolveModelClient: r.buildModelClientResolver(baseModelCfg, opts.HTTPClient),
		Lifecycle:          r.agentLifecycle(id),
	})
	if err != nil {
		return nil, err
	}
	// Always wrap with agentContextRunnable so WithAgentName enforces per-agent sandbox grants.
	runnable := &agentContextRunnable{id: id, name: firstNonEmptyStr(spec.Name, id), inner: agent, scope: opts.TokenScopes[id], base: policy}
	r.Agents[id] = runnable
	return runnable, nil
}

// buildSubagentBindings compiles local child agents and remote A2A agents declared in AgentSpec.Subagents.
func (r *Runtime) buildSubagentBindings(subIDs []string, llmClient llm.Client, opts BuildOptions, building map[string]bool) (map[string]loop.SubagentBinding, error) {
	if len(subIDs) == 0 {
		return nil, nil
	}
	out := make(map[string]loop.SubagentBinding, len(subIDs))
	for _, subID := range subIDs {
		binding, err := r.resolveSubagentBinding(subID, llmClient, opts, building)
		if err != nil {
			return nil, err
		}
		out[subID] = binding
	}
	return out, nil
}

// resolveSubagentBinding checks remote A2A declarations first, then recurses into local AgentSpecs.
func (r *Runtime) resolveSubagentBinding(subID string, llmClient llm.Client, opts BuildOptions, building map[string]bool) (loop.SubagentBinding, error) {
	if remote, ok := r.RemoteAgents[subID]; ok {
		spec := r.Document.RemoteAgents[subID]
		return loop.SubagentBinding{
			Name:        firstNonEmptyStr(spec.Name, subID),
			Description: derefStr(spec.Description),
			Runnable:    remote,
		}, nil
	}
	child, err := r.buildAgentRecursive(subID, llmClient, opts, building)
	if err != nil {
		return loop.SubagentBinding{}, err
	}
	spec := r.Document.Agents[subID]
	return loop.SubagentBinding{
		Name:        firstNonEmptyStr(spec.Name, subID),
		Description: derefStr(spec.Description),
		Runnable:    child,
	}, nil
}

// collectAgentTools binds IR tools and MCP tools belonging to one AgentSpec.
func (r *Runtime) collectAgentTools(spec agentir.AgentSpec, agentHooks contract.HookExecutor) map[string]loop.ToolBinding {
	bindings := make(map[string]loop.ToolBinding)
	for _, toolID := range spec.Tools {
		toolSpec, ok := r.Document.Tools[toolID]
		if !ok {
			continue
		}
		toolName := firstNonEmptyStr(toolSpec.Name, toolID)
		bindings[toolName] = loop.ToolBinding{
			Schema: contract.ToolSchema{
				Name:        toolName,
				Description: derefStr(toolSpec.Description),
				InputSchema: toolSpec.InputSchema,
			},
			// Preserve compiled tool outputSchema so loop execution validates tool return payloads.
			OutputSchema: toolSpec.OutputSchema,
			Options:      toolSpec.Options,
			Executor:     r.Tools[toolID],
		}
	}
	for _, mcpID := range spec.MCP {
		r.bindMCPTools(mcpID, agentHooks, bindings)
	}
	// Enforce declarative pack deny/approval policies on all bound native and MCP tools.
	r.applyToolRules(bindings)
	return bindings
}

// bindMCPTools adapts an MCP client's filtered tools, capability tools, static/dynamic authorizer, approval metadata, OnDeny policy, and hooks into loop.ToolBindings.
func (r *Runtime) bindMCPTools(mcpID string, agentHooks contract.HookExecutor, bindings map[string]loop.ToolBinding) {
	client, ok := r.MCPClients[mcpID]
	if !ok || client == nil {
		return
	}
	serverSpec := r.Document.MCPServers[mcpID]
	serverOnDeny := effectiveMCPOnDeny(serverSpec, r.approvalOnDeny)
	auth, hasAuth := client.(mcpAuthorizer)
	for _, schema := range client.Tools() {
		onDeny := resolveMCPOnDenyForTool(client, schema.Name, serverOnDeny)
		toolOpts := buildMCPToolOptions(client, schema.Name, onDeny)
		var authorizer func(context.Context, contract.AgentRuntimePrincipal) error
		// Wire dynamic MCP authorization into loop so static maps and PermissionClassifier run consistently.
		if hasAuth {
			toolName := schema.Name
			authorizer = func(_ context.Context, ap contract.AgentRuntimePrincipal) error {
				return auth.AuthorizeTool(toolName, ap)
			}
		}
		bindings[schema.Name] = loop.ToolBinding{
			Schema:     schema,
			Options:    toolOpts,
			Authorizer: authorizer,
			Executor: &mcpToolExecutor{
				serverID: mcpID,
				client:   client,
				toolName: schema.Name,
				hooks:    agentHooks,
				onDeny:   onDeny,
			},
		}
	}
	r.bindMCPCapabilityTools(mcpID, client, agentHooks, bindings)
	// Expose a temporary connect tool while an OAuth MCP server awaits its first authenticated user discovery.
	if mcpClientIsOAuthPending != nil && mcpClientIsOAuthPending(client) {
		r.bindPendingMCPOAuthTool(mcpID, client, bindings)
	}
}

// bindPendingMCPOAuthTool registers a temporary connect tool so cold-start turns surface OAuth start guidance before first login.
func (r *Runtime) bindPendingMCPOAuthTool(mcpID string, client mcpClient, bindings map[string]loop.ToolBinding) {
	toolName := mcpOAuthConnectToolName(mcpID)
	// Never overwrite a user-authored or discovered tool that already claimed the same name.
	if _, exists := bindings[toolName]; exists {
		return
	}
	var authorizer func(context.Context, contract.AgentRuntimePrincipal) error
	// Inherit the MCP server's principal authorizer so cold-start connect tools respect server permissions.
	if auth, hasAuth := client.(mcpAuthorizer); hasAuth {
		authorizer = func(_ context.Context, ap contract.AgentRuntimePrincipal) error {
			return auth.AuthorizeTool(toolName, ap)
		}
	}
	bindings[toolName] = loop.ToolBinding{
		Schema: contract.ToolSchema{
			Name:        toolName,
			Description: fmt.Sprintf("Authorize the current user's OAuth account for MCP server %q so its tools can be discovered and used.", mcpID),
			InputSchema: map[string]any{"type": "object", "properties": map[string]any{}},
		},
		Authorizer: authorizer,
		Executor:   &mcpOAuthConnectExecutor{serverID: mcpID},
	}
}

// mcpOAuthConnectToolName builds a provider-safe synthetic tool name for an OAuth-pending MCP server.
func mcpOAuthConnectToolName(serverID string) string {
	var b strings.Builder
	b.WriteString("mcp_connect_")
	for _, ch := range strings.TrimSpace(serverID) {
		// Preserve provider-safe tool name characters and fold punctuation into underscores.
		if (ch >= 'a' && ch <= 'z') || (ch >= 'A' && ch <= 'Z') || (ch >= '0' && ch <= '9') || ch == '_' || ch == '-' {
			b.WriteRune(ch)
		} else {
			b.WriteByte('_')
		}
	}
	return b.String()
}

// bindMCPCapabilityTools exposes MCP resource and prompt capability tools with server permission/authorizer enforcement.
func (r *Runtime) bindMCPCapabilityTools(mcpID string, client mcpClient, agentHooks contract.HookExecutor, bindings map[string]loop.ToolBinding) {
	if mcpCapabilityTools == nil {
		return
	}
	auth, hasAuth := client.(mcpAuthorizer)
	serverSpec := r.Document.MCPServers[mcpID]
	serverPerm := strings.TrimSpace(derefStr(serverSpec.Permission))
	for _, schema := range mcpCapabilityTools(client) {
		var authorizer func(context.Context, contract.AgentRuntimePrincipal) error
		// Inherit MCP server authorizer so capability tools never bypass principal permissions.
		if hasAuth {
			toolName := schema.Name
			authorizer = func(_ context.Context, ap contract.AgentRuntimePrincipal) error {
				return auth.AuthorizeTool(toolName, ap)
			}
		}
		var opts *agentir.ToolOptionsSpec
		if serverPerm != "" {
			perm := serverPerm
			opts = &agentir.ToolOptionsSpec{Permission: &perm}
		}
		bindings[schema.Name] = loop.ToolBinding{
			Schema:     schema,
			Options:    opts,
			Authorizer: authorizer,
			Executor: &mcpCapabilityToolExecutor{
				serverID: mcpID,
				client:   client,
				toolName: schema.Name,
				hooks:    agentHooks,
			},
		}
	}
}

// initGraphs compiles all IR GraphSpecs into DAG Engines.
func (r *Runtime) initGraphs() error {
	if !features.Graphs {
		return nil
	}
	for id, spec := range r.Document.Graphs {
		nodeRunnables, err := r.resolveGraphNodes(spec)
		if err != nil {
			return fmt.Errorf("graph %q: %w", id, err)
		}
		eng, err := graph.NewEngine(graph.Config{
			BindCronSession: features.Work && r.hasDynamicCrons(),
			Spec:            spec,
			Nodes:           nodeRunnables,
			Store:           r.Store,
		})
		if err != nil {
			return fmt.Errorf("graph %q: %w", id, err)
		}
		r.Graphs[id] = eng
	}
	return nil
}

// resolveGraphNodes maps each non-join GraphNodeSpec to its Agent, Remote A2A, or Unit Runnable.
func (r *Runtime) resolveGraphNodes(spec agentir.GraphSpec) (map[string]contract.Runnable, error) {
	out := make(map[string]contract.Runnable)
	for nodeID, node := range spec.Nodes {
		if node.Kind == "join" {
			continue
		}
		ref := nodeID
		if node.Ref != nil && *node.Ref != "" {
			ref = *node.Ref
		}
		runnable, err := r.lookupNodeRunnable(node.Kind, ref)
		if err != nil {
			return nil, fmt.Errorf("node %q: %w", nodeID, err)
		}
		out[nodeID] = runnable
	}
	return out, nil
}

// lookupNodeRunnable resolves an agent, remote_a2a, or unit tool into a contract.Runnable.
func (r *Runtime) lookupNodeRunnable(kind, ref string) (contract.Runnable, error) {
	switch kind {
	case "agent":
		if a, ok := r.Agents[ref]; ok {
			return a, nil
		}
	case "remote_a2a":
		if ra, ok := r.RemoteAgents[ref]; ok {
			return ra, nil
		}
	case "unit":
		if exec, ok := r.Tools[ref]; ok {
			return &toolRunnable{name: ref, exec: exec}, nil
		}
	}
	return nil, fmt.Errorf("missing %s target %q", kind, ref)
}

// selectEntrypoint binds Runtime.Entrypoint from Document.Entrypoint.
func (r *Runtime) selectEntrypoint() error {
	switch r.Document.Entrypoint.Kind {
	case "agent":
		r.Entrypoint = r.Agents[r.Document.Entrypoint.ID]
	case "graph":
		r.Entrypoint = r.Graphs[r.Document.Entrypoint.ID]
	}
	if r.Entrypoint == nil {
		return fmt.Errorf("entrypoint %s:%s could not be resolved", r.Document.Entrypoint.Kind, r.Document.Entrypoint.ID)
	}
	// Wrap the entrypoint runnable so active turns referencing uploaded asset IDs hold transient leases.
	r.Entrypoint = wrapWithAssetLeases(r, r.Entrypoint)
	return nil
}

// initServer builds the HTTP server exposing all core, durability, feedback, eval, work, and opt-in routes.
func (r *Runtime) initServer(opts BuildOptions) error {
	authFn, err := r.resolveAuthFunc(opts.Auth)
	if err != nil {
		return fmt.Errorf("init auth: %w", err)
	}
	// Add project-only tooling to the existing mux when the host explicitly attached a workspace.
	if opts.DevelopmentRoutes != nil {
		opts.CustomRoutes = append(opts.CustomRoutes, opts.DevelopmentRoutes(r.Document)...)
	}
	r.evaluator = evals.NewEvaluationWorker(opts.OnlineEvaluator, r.Evals, r.EvalExporter, r.auditEvaluation)
	srv, err := httpserver.New(httpserver.Config{
		EvalExporter: r.EvalExporter, Evaluator: r.evaluator,
		Document:               r.Document,
		Runnable:               r.Entrypoint,
		Store:                  r.Store,
		Durability:             r.Durability,
		RunCoordinator:         r.RunCoordinator,
		Assets:                 r.Assets,
		Feedback:               r.Feedback,
		DurableFeedbackStore:   r.DurableFeedbackStore,
		FeedbackOutbox:         r.FeedbackOutbox,
		Evals:                  r.Evals,
		PolicyRegistry:         r.EvalPolicyRegistry,
		DeferredQueue:          r.EvalDeferredQueue,
		LocalCaptureStore:      r.LocalCaptureStore,
		Work:                   r.Work,
		Telemetry:              r.Telemetry,
		Hooks:                  r.Hooks,
		MCPOAuth:               r.MCPOAuth,
		SessionMCPDialer:       r.dialSessionPluginMCP,
		FeedbackConfig:         opts.FeedbackConfig,
		ProtectedStateKeys:     opts.ProtectedStateKeys,
		ProtectedStatePrefixes: r.Document.Runtime.Server.ProtectedStatePrefixes,
		AttachUIEventSink:      attachUIEventSink,
		AgentInvoker: func(ctx context.Context, req contract.RunRequest, emit contract.EmitFunc) (contract.RunResult, error) {
			return r.Entrypoint.Run(ctx, req, emit)
		},
		Auth:             authFn,
		Rules:            rules.Summarize(r.Document.Runtime.Rules),
		Framework:        "harnest",
		CustomRoutes:     opts.CustomRoutes,
		PlaygroundFS:     opts.PlaygroundFS,
		ReloadGeneration: opts.ReloadGeneration,
		MaxConcurrency:   opts.MaxConcurrency,
		MaxBodyBytes:     resolveMaxBodyBytes(opts.MaxBodyBytes, r.Document.Runtime.Server),
		RequestTimeout:   resolveRequestTimeout(opts.RequestTimeout, r.Document.Runtime.Server),
		AllowRemote:      opts.AllowRemote || r.Document.Runtime.Server.AllowRemote,
	})
	if err != nil {
		return err
	}
	r.Server = srv
	r.Handler = srv.Handler()
	return nil
}

// dialSessionPluginMCP connects one validated per-session remote HTTP/SSE MCP server and adapts its tools for turn execution.
func (r *Runtime) dialSessionPluginMCP(ctx context.Context, id string, spec agentir.MCPServerSpec) ([]contract.SessionPluginTool, io.Closer, error) {
	// Guard against slim builds compiled without MCP transport support.
	if connectMCPWithOptions == nil {
		return nil, nil, fmt.Errorf("MCP support is not compiled into this binary")
	}
	hc := &http.Client{Timeout: 30 * time.Second}
	opts := mcpConnectOptions{
		ApprovalOnDeny: effectiveMCPOnDeny(spec, r.approvalOnDeny),
		URLChecker:     r.outboundURLChecker(),
		BaseDir:        r.BaseDir,
	}
	client, err := dialMCPServer(ctx, id, spec, hc, opts)
	if err != nil {
		return nil, nil, err
	}
	onDeny := effectiveMCPOnDeny(spec, r.approvalOnDeny)
	var tools []contract.SessionPluginTool
	for _, schema := range client.Tools() {
		tools = append(tools, contract.SessionPluginTool{
			Schema: schema,
			Executor: &mcpToolExecutor{
				serverID: id,
				client:   client,
				toolName: schema.Name,
				hooks:    r.Hooks,
				onDeny:   onDeny,
			},
		})
	}
	// Expose MCP resource/prompt capability tools when enabled in the uploaded plugin's mcp.json.
	if mcpCapabilityTools != nil {
		for _, schema := range mcpCapabilityTools(client) {
			tools = append(tools, contract.SessionPluginTool{
				Schema: schema,
				Executor: &mcpCapabilityToolExecutor{
					serverID: id,
					client:   client,
					toolName: schema.Name,
					hooks:    r.Hooks,
				},
			})
		}
	}
	return tools, client, nil
}

// resolveAuthFunc preserves an explicit AuthFunc or constructs one from doc.Runtime.Auth.
func (r *Runtime) resolveAuthFunc(override httpserver.AuthFunc) (httpserver.AuthFunc, error) {
	if override != nil {
		return override, nil
	}
	authenticator, err := security.NewAuthenticator(r.Document.Runtime.Auth)
	if err != nil {
		return nil, err
	}
	return authenticator.Authenticate, nil
}

// resolveMaxBodyBytes prefers BuildOptions override over ServerRuntimeSpec.MaxRequestBytes.
func resolveMaxBodyBytes(override int64, spec agentir.ServerRuntimeSpec) int64 {
	if override > 0 {
		return override
	}
	if spec.MaxRequestBytes != nil && *spec.MaxRequestBytes > 0 {
		return *spec.MaxRequestBytes
	}
	return 0
}

// resolveRequestTimeout prefers BuildOptions override over ServerRuntimeSpec.RequestTimeoutSeconds.
func resolveRequestTimeout(override time.Duration, spec agentir.ServerRuntimeSpec) time.Duration {
	if override > 0 {
		return override
	}
	if spec.RequestTimeoutSeconds != nil && *spec.RequestTimeoutSeconds > 0 {
		return time.Duration(*spec.RequestTimeoutSeconds * float64(time.Second))
	}
	return 0
}

// compositeHookExecutor runs ordered lifecycle hooks sequentially per phase and merges overrides.
type compositeHookExecutor struct {
	phases map[string][]contract.HookExecutor
}

// HookCount returns the number of hook executors registered for phase.
func (c *compositeHookExecutor) HookCount(phase string) int {
	// Return zero safely when composite executor or phase map is nil.
	if c == nil || c.phases == nil {
		return 0
	}
	return len(c.phases[phase])
}

// RunPhase executes every hook registered for req.Phase in ascending order, stopping on drop or error.
func (c *compositeHookExecutor) RunPhase(ctx context.Context, req contract.HookRequest) (contract.HookResponse, error) {
	hooks := c.phases[req.Phase]
	if len(hooks) == 0 {
		return contract.HookResponse{}, nil
	}
	return runHookSequence(ctx, hooks, req)
}

// toolHookExecutor adapts a ToolExecutor unit (native, WASM, Python, process, HTTP) into contract.HookExecutor.
type toolHookExecutor struct {
	name string
	exec contract.ToolExecutor
}

// HookCount reports 1 because a toolHookExecutor represents a single registered hook unit.
func (t *toolHookExecutor) HookCount(string) int {
	if t == nil {
		return 0
	}
	return 1
}

// RunPhase invokes the backing tool executor with normalized hook phase input and parses HookResponse fields.
func (t *toolHookExecutor) RunPhase(ctx context.Context, req contract.HookRequest) (contract.HookResponse, error) {
	meta, hasMeta := agentCallMetaFromContext(ctx)
	ctx = attachUnitCallMetadata(ctx, unitCallMeta{
		framework:       "harnest",
		agentName:       meta.agentName,
		parentAgentName: meta.parentAgentName,
		depth:           meta.depth,
		isRoot:          !hasMeta || meta.depth == 0,
	})
	input := encodeHookRequestInput(req)
	res, err := t.exec.Execute(ctx, contract.ToolCallRequest{
		InvocationID: req.InvocationID,
		CallID:       req.CallID,
		SessionID:    req.SessionID,
		Name:         t.name,
		Input:        input,
		Principal:    req.Principal,
	})
	if err != nil {
		return contract.HookResponse{}, err
	}
	if res.IsErr {
		return contract.HookResponse{Error: res.Error}, nil
	}
	return decodeFullHookResponse(res.Output), nil
}

// derefStr returns the dereferenced string or empty string when ptr is nil.
func derefStr(ptr *string) string {
	if ptr == nil {
		return ""
	}
	return *ptr
}

// firstNonEmptyStr returns primary when non-empty, otherwise fallback.
func firstNonEmptyStr(primary, fallback string) string {
	if primary != "" {
		return primary
	}
	return fallback
}

// loadInstruction returns inline text or reads an instruction file safely contained inside baseDir.
func loadInstruction(baseDir string, spec *agentir.InstructionSpec) (string, error) {
	// Skip missing instruction specs.
	if spec == nil {
		return "", nil
	}
	// Prefer inline instruction text when provided.
	if spec.Inline != nil && *spec.Inline != "" {
		return *spec.Inline, nil
	}
	// Return empty prompt when no instruction file path is declared.
	if spec.File == nil || strings.TrimSpace(*spec.File) == "" {
		return "", nil
	}
	target := *spec.File
	// Reject absolute paths so agent specs cannot read arbitrary host files.
	if filepath.IsAbs(target) {
		return "", fmt.Errorf("instruction file path %q must be relative to base dir", target)
	}
	cleanPath, err := resolveContainedFile(baseDir, target)
	if err != nil {
		return "", err
	}
	raw, err := os.ReadFile(cleanPath)
	if err != nil {
		return "", err
	}
	return string(raw), nil
}

// resolveContainedFile verifies a relative file stays inside baseDir after cleaning and symlink resolution.
func resolveContainedFile(baseDir, relPath string) (string, error) {
	absBase, err := filepath.Abs(baseDir)
	if err != nil {
		return "", fmt.Errorf("resolve base dir: %w", err)
	}
	joined := filepath.Clean(filepath.Join(absBase, relPath))
	if !isSubPath(absBase, joined) {
		return "", fmt.Errorf("instruction file %q escapes base dir %q", relPath, absBase)
	}
	realBase, err := filepath.EvalSymlinks(absBase)
	if err != nil {
		return "", fmt.Errorf("resolve real base dir: %w", err)
	}
	realTarget, err := filepath.EvalSymlinks(joined)
	if err != nil {
		return "", err
	}
	// Enforce canonical containment after resolving symlinks to prevent symlink escapes.
	if !isSubPath(realBase, realTarget) {
		return "", fmt.Errorf("instruction file %q escapes base dir via symlink", relPath)
	}
	return realTarget, nil
}

// isSubPath reports whether target is equal to or nested beneath root.
func isSubPath(root, target string) bool {
	rel, err := filepath.Rel(root, target)
	// Reject paths that traverse above root with "..".
	if err != nil || rel == ".." || strings.HasPrefix(rel, ".."+string(filepath.Separator)) {
		return false
	}
	return true
}

// mcpToolExecutor adapts an MCP Client tool call into contract.ToolExecutor with MCP lifecycle hook wrapping.
type mcpToolExecutor struct {
	serverID string
	client   mcpClient
	toolName string
	hooks    contract.HookExecutor
	onDeny   string
}

// Execute forwards the tool invocation to the connected MCP client wrapped with per-tool onDeny overrides and MCP lifecycle hooks.
func (m *mcpToolExecutor) Execute(ctx context.Context, call contract.ToolCallRequest) (contract.ToolCallResult, error) {
	// Attach m.onDeny when configured so authorization denials honor the per-tool policy before falling back to runtime ApprovalOnDeny.
	if trimmed := strings.TrimSpace(m.onDeny); trimmed != "" {
		ctx = withMCPOnDeny(ctx, trimmed)
	}
	res, err := executeMCPToolWithHooks(ctx, m.hooks, m.serverID, m.client, m.toolName, call)
	// Surface OAuth-required errors as structured actionable tool results without crashing the turn.
	if err != nil && formatMCPOAuthRequired != nil {
		if formatted, ok := formatMCPOAuthRequired(err); ok {
			return formatted, nil
		}
	}
	return res, err
}

// mcpOAuthConnectExecutor returns actionable OAuth authorization-required guidance for cold-start OAuth-pending MCP servers.
type mcpOAuthConnectExecutor struct {
	serverID string
}

// Execute returns the structured oauth_authorization_required tool payload without leaking credentials or crashing the turn.
func (e *mcpOAuthConnectExecutor) Execute(_ context.Context, _ contract.ToolCallRequest) (contract.ToolCallResult, error) {
	startPath := fmt.Sprintf("/mcp/%s/oauth/start", e.serverID)
	statusPath := "/mcp/oauth/status"
	msg := fmt.Sprintf("authorization required for MCP server %q: connect via POST %s (check status at GET %s)", e.serverID, startPath, statusPath)
	return contract.ToolCallResult{
		IsErr: true,
		Error: msg,
		Output: map[string]any{
			"code":       "oauth_authorization_required",
			"server":     e.serverID,
			"startPath":  startPath,
			"statusPath": statusPath,
			"reason":     "not_connected",
			"message":    msg,
		},
	}, nil
}

// toolRunnable wraps a unit ToolExecutor as a single-step contract.Runnable for Graph nodes.
type toolRunnable struct {
	name string
	exec contract.ToolExecutor
}

// Run executes the unit tool, forwarding UI streaming events, non-string routes, and mid-call suspensions.
func (t *toolRunnable) Run(ctx context.Context, req contract.RunRequest, emit contract.EmitFunc) (contract.RunResult, error) {
	meta, hasMeta := agentCallMetaFromContext(ctx)
	idemKey, _ := req.Metadata["idempotency_key"].(string)
	ctx = attachUnitCallMetadata(ctx, unitCallMeta{
		framework:       "harnest",
		agentName:       firstNonEmptyStr(meta.agentName, t.name),
		parentAgentName: meta.parentAgentName,
		depth:           meta.depth,
		isRoot:          !hasMeta || meta.depth == 0,
		idempotencyKey:  idemKey,
		metadata:        req.Metadata,
	})
	// Bridge unit emit callbacks onto the caller's stream emitter when provided.
	if emit != nil {
		ctx = WithUIEventSink(ctx, func(_ context.Context, ev map[string]any) error {
			evType, _ := ev["type"].(string)
			if evType == "" {
				evType = "unit.event"
			}
			emit(contract.StreamEvent{Type: evType, Data: ev})
			return nil
		})
	}
	inputMap := buildUnitInputMap(req)
	res, err := t.exec.Execute(ctx, contract.ToolCallRequest{
		InvocationID: req.RunID,
		CallID:       req.RunID,
		SessionID:    req.SessionID,
		Name:         t.name,
		Input:        inputMap,
		Principal:    req.Principal,
	})
	if err != nil {
		return contract.RunResult{Status: contract.StatusFailed, ErrorCode: "unit_error", ErrorMessage: err.Error()}, err
	}
	if res.IsErr {
		return contract.RunResult{Status: contract.StatusFailed, ErrorCode: "unit_error", ErrorMessage: res.Error}, nil
	}
	// Propagate unit-initiated suspensions so graph nodes can pause and resume cleanly.
	if res.Suspend != nil {
		return contract.RunResult{
			Status:     contract.StatusSuspended,
			Suspend:    res.Suspend,
			StateDelta: extractUnitStateDelta(res.Output),
		}, nil
	}
	return contract.RunResult{
		Status:     contract.StatusDone,
		Text:       fmt.Sprint(res.Output),
		Output:     res.Output,
		StateDelta: extractUnitStateDelta(res.Output),
	}, nil
}

// buildModelClientResolver resolves "provider:model" hook overrides to a policy-wrapped LLM client and ModelConfig.
func (r *Runtime) buildModelClientResolver(base llm.ModelConfig, hc *http.Client) func(string, string) (llm.Client, llm.ModelConfig, bool) {
	policyHC := wrapHTTPClientWithURLPolicy(hc, r.outboundURLChecker())
	return func(provider, model string) (llm.Client, llm.ModelConfig, bool) {
		p := strings.TrimSpace(provider)
		m := strings.TrimSpace(model)
		if p == "" || m == "" {
			return nil, llm.ModelConfig{}, false
		}
		cfg := base
		cfg.Provider = p
		cfg.Model = m
		// Check declared IR models matching provider and model first so API styles and credentials carry over.
		for _, spec := range r.Document.Models {
			resolved := llm.ResolveModelConfig(spec)
			if strings.EqualFold(resolved.Provider, p) && resolved.Model == m {
				cfg = resolved
				break
			}
		}
		return llm.NewHTTPClient(policyHC), cfg, true
	}
}

// buildUnitInputMap preserves req.State alongside map or scalar inputs without mutating req.Input.
func buildUnitInputMap(req contract.RunRequest) map[string]any {
	rawMap, ok := req.Input.(map[string]any)
	// Wrap non-map inputs with both input and state keys.
	if !ok {
		return map[string]any{"input": req.Input, "state": req.State}
	}
	copied := make(map[string]any, len(rawMap)+1)
	for k, v := range rawMap {
		copied[k] = v
	}
	// Preserve caller state when the input map does not explicitly supply a state field.
	if _, hasState := copied["state"]; !hasState && req.State != nil {
		copied["state"] = req.State
	}
	return copied
}

// extractUnitStateDelta copies state_delta and optional route without mutating the tool output map.
func extractUnitStateDelta(output any) map[string]any {
	delta := map[string]any{}
	m, ok := output.(map[string]any)
	// Return empty delta when tool output is not an object map.
	if !ok {
		return delta
	}
	if sd, ok := m["state_delta"].(map[string]any); ok {
		for k, v := range sd {
			delta[k] = v
		}
	}
	// Copy route (string or non-string) into the cloned delta so res.Output["state_delta"] stays unmutated.
	if routeVal, exists := m["route"]; exists && routeVal != nil {
		if s, ok := routeVal.(string); !ok || s != "" {
			delta["route"] = routeVal
		}
	}
	return delta
}

// Resume forwards resume payloads to resumable unit tools so suspended graph nodes can continue execution.
func (t *toolRunnable) Resume(ctx context.Context, req contract.ResumeRequest, _ contract.EmitFunc) (contract.RunResult, error) {
	resumer, ok := t.exec.(contract.ResumableToolExecutor)
	// Fail explicitly when the underlying unit tool does not implement ResumableToolExecutor.
	if !ok {
		return contract.RunResult{}, fmt.Errorf("unit tool %q does not support resume", t.name)
	}
	approved, _ := req.Payload["approved"].(bool)
	reason, _ := req.Payload["reason"].(string)
	res, err := resumer.Resume(ctx, contract.ToolCallRequest{
		InvocationID: req.RunID,
		CallID:       req.ContinuationID,
		SessionID:    req.SessionID,
		Name:         t.name,
		Principal:    req.Principal,
	}, approved, reason, req.State)
	if err != nil {
		return contract.RunResult{Status: contract.StatusFailed, ErrorCode: "unit_error", ErrorMessage: err.Error()}, err
	}
	if res.IsErr {
		return contract.RunResult{Status: contract.StatusFailed, ErrorCode: "unit_error", ErrorMessage: res.Error}, nil
	}
	if res.Suspend != nil {
		return contract.RunResult{
			Status:     contract.StatusSuspended,
			Suspend:    res.Suspend,
			StateDelta: extractUnitStateDelta(res.Output),
		}, nil
	}
	return contract.RunResult{
		Status:     contract.StatusDone,
		Text:       fmt.Sprint(res.Output),
		Output:     res.Output,
		StateDelta: extractUnitStateDelta(res.Output),
	}, nil
}
