// Package engine implements the Go-side runtime contract for Harnest agents.
package engine

import "time"

const APIVersion = "harnest.dev/v1alpha1"

type DeploymentPlan struct {
	APIVersion  string            `json:"apiVersion"`
	Kind        string            `json:"kind"`
	ProjectRoot string            `json:"projectRoot"`
	Parallelism int               `json:"parallelism"`
	FailFast    bool              `json:"failFast"`
	Labels      map[string]string `json:"labels,omitempty"`
	Sources     []AgentSource     `json:"sources"`
}

type AgentSource struct {
	Root    string   `json:"root"`
	Include []string `json:"include,omitempty"`
	Exclude []string `json:"exclude,omitempty"`
}

type AgentConfig struct {
	APIVersion string               `yaml:"apiVersion" json:"apiVersion"`
	Kind       string               `yaml:"kind" json:"kind"`
	Metadata   AgentMetadata        `yaml:"metadata" json:"metadata"`
	Spec       AgentConfigSpec      `yaml:"spec" json:"spec"`
	Server     *AgentServerSettings `yaml:"server,omitempty" json:"server,omitempty"`
}

// AgentServerSettings carries optional standalone policy to Python compilation.
// Scalar values retain exact environment references; the server decoder owns
// their type/range validation and resolves references only at runtime startup.
type AgentServerSettings struct {
	A2A                   any                      `yaml:"a2a,omitempty" json:"a2a,omitempty"`
	AGUI                  any                      `yaml:"agui,omitempty" json:"agui,omitempty"`
	FrameworkServer       any                      `yaml:"frameworkServer,omitempty" json:"frameworkServer,omitempty"`
	OpenAPI               any                      `yaml:"openapi,omitempty" json:"openapi,omitempty"`
	Live                  any                      `yaml:"live,omitempty" json:"live,omitempty"`
	AgentPrincipal        any                      `yaml:"agentPrincipal,omitempty" json:"agentPrincipal,omitempty"`
	Host                  any                      `yaml:"host,omitempty" json:"host,omitempty"`
	Port                  any                      `yaml:"port,omitempty" json:"port,omitempty"`
	AllowRemote           any                      `yaml:"allowRemote,omitempty" json:"allowRemote,omitempty"`
	MaxConcurrentRequests any                      `yaml:"maxConcurrentRequests,omitempty" json:"maxConcurrentRequests,omitempty"`
	HTTP                  *AgentHTTPSettings       `yaml:"http,omitempty" json:"http,omitempty"`
	Limits                *AgentServerLimits       `yaml:"limits,omitempty" json:"limits,omitempty"`
	Playground            *AgentPlaygroundSettings `yaml:"playground,omitempty" json:"playground,omitempty"`
	TLS                   *ServerTLSSpec           `yaml:"tls,omitempty" json:"tls,omitempty"`
}

// ServerTLSSpec carries optional server TLS certificate, key, and mTLS settings.
// Scalar fields preserve exact environment references for runtime resolution.
type ServerTLSSpec struct {
	CertFile   any `yaml:"certFile,omitempty" json:"certFile,omitempty"`
	KeyFile    any `yaml:"keyFile,omitempty" json:"keyFile,omitempty"`
	CACerts    any `yaml:"caCerts,omitempty" json:"caCerts,omitempty"`
	ClientAuth any `yaml:"clientAuth,omitempty" json:"clientAuth,omitempty"`
}

type AgentHTTPSettings struct {
	Host                  any `yaml:"host,omitempty" json:"host,omitempty"`
	Port                  any `yaml:"port,omitempty" json:"port,omitempty"`
	AllowRemote           any `yaml:"allowRemote,omitempty" json:"allowRemote,omitempty"`
	RequestTimeoutSeconds any `yaml:"requestTimeoutSeconds,omitempty" json:"requestTimeoutSeconds,omitempty"`
	MaxConcurrentRequests any `yaml:"maxConcurrentRequests,omitempty" json:"maxConcurrentRequests,omitempty"`
}

type AgentServerLimits struct {
	MaxRequestBytes any `yaml:"maxRequestBytes,omitempty" json:"maxRequestBytes,omitempty"`
}

type AgentPlaygroundSettings struct {
	Enabled any `yaml:"enabled,omitempty" json:"enabled,omitempty"`
}

type AgentMetadata struct {
	Name        string            `yaml:"name" json:"name"`
	DisplayName string            `yaml:"displayName,omitempty" json:"displayName,omitempty"`
	Labels      map[string]string `yaml:"labels,omitempty" json:"labels,omitempty"`
}

type AgentConfigSpec struct {
	Evaluation  *AgentEvaluation  `yaml:"evaluation,omitempty" json:"evaluation,omitempty"`
	Enabled     *bool             `yaml:"enabled,omitempty" json:"enabled,omitempty"`
	Entrypoint  string            `yaml:"entrypoint,omitempty" json:"entrypoint,omitempty"`
	Framework   AgentFramework    `yaml:"framework,omitempty" json:"framework,omitempty"`
	Interfaces  AgentInterfaces   `yaml:"interfaces,omitempty" json:"interfaces,omitempty"`
	Runtime     PythonRuntime     `yaml:"runtime,omitempty" json:"runtime,omitempty"`
	Environment map[string]string `yaml:"environment,omitempty" json:"environment,omitempty"`
	Secrets     []SecretBinding   `yaml:"secrets,omitempty" json:"secrets,omitempty"`
	Permissions Permissions       `yaml:"permissions,omitempty" json:"permissions,omitempty"`
	Learning    *AgentLearning    `yaml:"learning,omitempty" json:"learning,omitempty"`
	Units       CompiledUnits     `yaml:"units,omitempty" json:"units,omitempty"`
	Storage     *StorageSettings  `yaml:"storage,omitempty" json:"storage,omitempty"`
	Telemetry   *TelemetryConfig  `yaml:"telemetry,omitempty" json:"telemetry,omitempty"`
	Auth        *AuthSettings     `yaml:"auth,omitempty" json:"auth,omitempty"`
}

// StorageSettings declares language-neutral storage backends directly in config.yaml.
type StorageSettings struct {
	Sessions   *StorageBackendConfig           `yaml:"sessions,omitempty" json:"sessions,omitempty"`
	Durability *StorageBackendConfig           `yaml:"durability,omitempty" json:"durability,omitempty"`
	Assets     *StorageBackendConfig           `yaml:"assets,omitempty" json:"assets,omitempty"`
	Memory     *StorageBackendConfig           `yaml:"memory,omitempty" json:"memory,omitempty"`
	Feedback   *StorageBackendConfig           `yaml:"feedback,omitempty" json:"feedback,omitempty"`
	Evals      *StorageBackendConfig           `yaml:"evals,omitempty" json:"evals,omitempty"`
	Custom     map[string]StorageBackendConfig `yaml:"custom,omitempty" json:"custom,omitempty"`
}

// StorageBackendConfig configures one declarative storage backend without requiring Python.
type StorageBackendConfig struct {
	Kind   string `yaml:"kind" json:"kind"`
	URLEnv string `yaml:"urlEnv,omitempty" json:"urlEnv,omitempty"`
	Path   string `yaml:"path,omitempty" json:"path,omitempty"`
}

// TelemetryConfig enables OpenTelemetry export using an env-referenced OTLP endpoint.
type TelemetryConfig struct {
	Enabled     bool   `yaml:"enabled,omitempty" json:"enabled,omitempty"`
	EndpointEnv string `yaml:"endpointEnv,omitempty" json:"endpointEnv,omitempty"`
}

// AuthSettings configures built-in authentication on the native HTTP server.
type AuthSettings struct {
	Mode           string            `yaml:"mode,omitempty" json:"mode,omitempty"`
	TokenEnv       string            `yaml:"tokenEnv,omitempty" json:"tokenEnv,omitempty"`
	HeaderName     string            `yaml:"headerName,omitempty" json:"headerName,omitempty"`
	JWKSURLEnv     string            `yaml:"jwksUrlEnv,omitempty" json:"jwksUrlEnv,omitempty"`
	RequiredClaims map[string]string `yaml:"requiredClaims,omitempty" json:"requiredClaims,omitempty"`
	RequirePQ      bool              `yaml:"requirePQ,omitempty" json:"requirePQ,omitempty"`
}

// CompiledUnits configures how Harnest runs tools, tasks, and cron jobs written
// in compiled languages. Each language has its own process settings.
type CompiledUnits map[string]CompiledUnitProcess

// CompiledUnitProcess controls one language's unit binary.
type CompiledUnitProcess struct {
	// Artifact opts into a user-supplied program. The Python compiler owns
	// process execution, while the engine validates and preserves arguments.
	Artifact  string   `yaml:"artifact,omitempty" json:"artifact,omitempty"`
	Build     []string `yaml:"build,omitempty" json:"build,omitempty"`
	Command   []string `yaml:"command,omitempty" json:"command,omitempty"`
	Suffixes  []string `yaml:"suffixes,omitempty" json:"suffixes,omitempty"`
	SourceDir string   `yaml:"sourceDir,omitempty" json:"sourceDir,omitempty"`
	// Mode is exec (one process per call) or serve (one long-lived process
	// shared by calls). Go defaults to exec and Node to serve.
	Mode string `yaml:"mode,omitempty" json:"mode,omitempty"`
	// Target selects OS subprocess execution (process) or in-process wazero (wasm).
	Target         string `yaml:"target,omitempty" json:"target,omitempty"`
	TimeoutSeconds int    `yaml:"timeoutSeconds,omitempty" json:"timeoutSeconds,omitempty"`
	MaxConcurrency int    `yaml:"maxConcurrency,omitempty" json:"maxConcurrency,omitempty"`
}

// AgentInterfaces contains explicit opt-ins for non-server invocation surfaces.
type AgentInterfaces struct {
	CLI bool `yaml:"cli,omitempty" json:"cli,omitempty"`
}

type AgentFramework struct {
	Name string `yaml:"name" json:"name"`
	Mode string `yaml:"mode,omitempty" json:"mode,omitempty"`
	// Package is the Python requirement that installs a plugin framework's
	// adapter (for example harnest-crewai>=0.1,<1). Default frameworks ship
	// with Harnest and leave it empty.
	Package string `yaml:"package,omitempty" json:"package,omitempty"`
}

// LoopFrameworkName is the only spec.framework.name that selects the Go harnest-loop engine (beta).
// Every other name, including an omitted one, keeps the Python engine contract unchanged.
const LoopFrameworkName = "harnest"

// IsLoopEngine reports whether config.yaml explicitly selects the Go harnest-loop engine.
func (f AgentFramework) IsLoopEngine() bool {
	// Opt-in only: an omitted framework is never treated as the loop engine, so Python
	// projects resolve exactly as they did before the loop engine existed.
	return f.Name == LoopFrameworkName
}

func (f AgentFramework) EffectiveMode() string {
	if f.Mode == "" {
		return "managed"
	}
	return f.Mode
}

func (s AgentConfigSpec) IsEnabled() bool { return s.Enabled == nil || *s.Enabled }

type PythonRuntime struct {
	Version        string `yaml:"version,omitempty" json:"version,omitempty"`
	DependencyFile string `yaml:"dependencyFile,omitempty" json:"dependencyFile,omitempty"`
	Packaging      string `yaml:"packaging,omitempty" json:"packaging,omitempty"`
}

type SecretBinding struct {
	EnvironmentVariable string `yaml:"environmentVariable" json:"environmentVariable"`
	SecretRef           string `yaml:"secretRef" json:"secretRef"`
}

type Permissions struct {
	Network    NetworkPermissions    `yaml:"network,omitempty" json:"network,omitempty"`
	Filesystem FilesystemPermissions `yaml:"filesystem,omitempty" json:"filesystem,omitempty"`
}

type NetworkPermissions struct {
	Outbound []string `yaml:"outbound,omitempty" json:"outbound,omitempty"`
}

type FilesystemPermissions struct {
	ReadOnly  []string `yaml:"readOnly,omitempty" json:"readOnly,omitempty"`
	ReadWrite []string `yaml:"readWrite,omitempty" json:"readWrite,omitempty"`
}

// AgentCard follows the required core of A2A Agent Card 1.0. YAML is used as
// the authoring format; deployers can serialize the same value as JSON.
type AgentCard struct {
	Name                 string               `yaml:"name" json:"name"`
	Description          string               `yaml:"description" json:"description"`
	Version              string               `yaml:"version" json:"version"`
	IconURL              string               `yaml:"iconUrl,omitempty" json:"iconUrl,omitempty"`
	Provider             *AgentProvider       `yaml:"provider,omitempty" json:"provider,omitempty"`
	DocumentationURL     string               `yaml:"documentationUrl,omitempty" json:"documentationUrl,omitempty"`
	SupportedInterfaces  []AgentInterface     `yaml:"supportedInterfaces" json:"supportedInterfaces"`
	Capabilities         AgentCapabilities    `yaml:"capabilities" json:"capabilities"`
	SecuritySchemes      map[string]any       `yaml:"securitySchemes,omitempty" json:"securitySchemes,omitempty"`
	SecurityRequirements []map[string]any     `yaml:"securityRequirements,omitempty" json:"securityRequirements,omitempty"`
	DefaultInputModes    []string             `yaml:"defaultInputModes" json:"defaultInputModes"`
	DefaultOutputModes   []string             `yaml:"defaultOutputModes" json:"defaultOutputModes"`
	Skills               []AgentSkill         `yaml:"skills" json:"skills"`
	Signatures           []AgentCardSignature `yaml:"signatures,omitempty" json:"signatures,omitempty"`
}

type AgentProvider struct {
	Organization string `yaml:"organization" json:"organization"`
	URL          string `yaml:"url" json:"url"`
}

type AgentInterface struct {
	URL             string `yaml:"url" json:"url"`
	ProtocolBinding string `yaml:"protocolBinding" json:"protocolBinding"`
	ProtocolVersion string `yaml:"protocolVersion" json:"protocolVersion"`
}

type AgentCapabilities struct {
	Streaming         bool             `yaml:"streaming,omitempty" json:"streaming,omitempty"`
	PushNotifications bool             `yaml:"pushNotifications,omitempty" json:"pushNotifications,omitempty"`
	ExtendedAgentCard bool             `yaml:"extendedAgentCard,omitempty" json:"extendedAgentCard,omitempty"`
	Extensions        []AgentExtension `yaml:"extensions,omitempty" json:"extensions,omitempty"`
}

type AgentExtension struct {
	URI         string         `yaml:"uri" json:"uri"`
	Description string         `yaml:"description,omitempty" json:"description,omitempty"`
	Required    bool           `yaml:"required,omitempty" json:"required,omitempty"`
	Params      map[string]any `yaml:"params,omitempty" json:"params,omitempty"`
}

type AgentCardSignature struct {
	Protected string         `yaml:"protected" json:"protected"`
	Signature string         `yaml:"signature" json:"signature"`
	Header    map[string]any `yaml:"header,omitempty" json:"header,omitempty"`
}

type AgentSkill struct {
	ID          string   `yaml:"id" json:"id"`
	Name        string   `yaml:"name" json:"name"`
	Description string   `yaml:"description" json:"description"`
	Tags        []string `yaml:"tags" json:"tags"`
	Examples    []string `yaml:"examples,omitempty" json:"examples,omitempty"`
	InputModes  []string `yaml:"inputModes,omitempty" json:"inputModes,omitempty"`
	OutputModes []string `yaml:"outputModes,omitempty" json:"outputModes,omitempty"`
}

type Bundle struct {
	Directory        string
	ConfigPath       string
	CardPath         string
	InstructionsPath string
	Config           AgentConfig
	Card             AgentCard
	Labels           map[string]string
	Digest           string
	Compiled         *CompiledArtifact
	LoadedAt         time.Time
}

type CompiledArtifact struct {
	Directory    string
	ManifestPath string
	Manifest     CompiledManifest
}

type CompiledManifest struct {
	APIVersion          string              `json:"apiVersion"`
	Kind                string              `json:"kind"`
	Name                string              `json:"name"`
	Entrypoint          string              `json:"entrypoint"`
	SourceEntrypoint    string              `json:"sourceEntrypoint"`
	SourceDirectory     string              `json:"sourceDirectory"`
	HarnestVersion      string              `json:"harnestVersion"`
	Framework           CompiledFramework   `json:"framework"`
	Interfaces          CompiledInterfaces  `json:"interfaces"`
	Checkpoint          CompiledCheckpoint  `json:"checkpoint"`
	Extensions          []CompiledExtension `json:"extensions"`
	Tasks               []CompiledTask      `json:"tasks"`
	Crons               []CompiledCron      `json:"crons"`
	RuntimeDependencies []string            `json:"runtimeDependencies"`
	Digest              string              `json:"digest"`
	Files               []CompiledFile      `json:"files"`
}

// CompiledInterfaces freezes authoring opt-ins into the standalone artifact.
type CompiledInterfaces struct {
	CLI bool `json:"cli"`
}

// CompiledTask records stable queue policy without executable or customer data.
type CompiledTask struct {
	Name       string `json:"name"`
	Source     string `json:"source"`
	Queue      string `json:"queue"`
	MaxRetries int    `json:"maxRetries"`
}

// CompiledCron records public schedule policy while static task arguments stay
// inside compiled source and the persisted task runtime.
type CompiledCron struct {
	Name     string `json:"name"`
	Source   string `json:"source"`
	Schedule string `json:"schedule"`
	Timezone string `json:"timezone"`
	Task     string `json:"task"`
}

// CompiledExtension records one extension in resolved dependency order. Extension code
// remains inside the agent source and therefore shares its runtime and digest.
type CompiledExtension struct {
	Name         string   `json:"name"`
	Version      string   `json:"version"`
	Digest       string   `json:"digest"`
	Requires     []string `json:"requires"`
	Capabilities []string `json:"capabilities"`
	Dependencies []string `json:"dependencies"`
}

// CompiledCheckpoint records the immutable authority selected while Python
// source is compiled, allowing the Go engine to validate it without loading it.
type CompiledCheckpoint struct {
	Owner     string `json:"owner"`
	Framework string `json:"framework"`
	Schema    string `json:"schema"`
}

type CompiledFramework struct {
	Name         string `json:"name"`
	Mode         string `json:"mode"`
	Distribution string `json:"distribution"`
	Version      string `json:"version"`
}

func (f CompiledFramework) EffectiveMode() string {
	if f.Mode == "" {
		return "managed"
	}
	return f.Mode
}

type CompiledFile struct {
	Path   string `json:"path"`
	SHA256 string `json:"sha256"`
	Size   int64  `json:"size"`
}
