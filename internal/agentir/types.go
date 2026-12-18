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
)

// APIVersion identifies the frozen canonical IR schema version.
const APIVersion = "harnest.dev/ir/v1"

// Document represents a compiled Harnest agent-ir.json artifact.
type Document struct {
	APIVersion    string                      `json:"apiVersion" yaml:"apiVersion"`
	Digest        string                      `json:"digest,omitempty" yaml:"digest,omitempty"`
	Metadata      Metadata                    `json:"metadata" yaml:"metadata"`
	Entrypoint    Entrypoint                  `json:"entrypoint" yaml:"entrypoint"`
	Models        map[string]ModelSpec        `json:"models,omitempty" yaml:"models,omitempty"`
	Agents        map[string]AgentSpec        `json:"agents,omitempty" yaml:"agents,omitempty"`
	Graphs        map[string]GraphSpec        `json:"graphs,omitempty" yaml:"graphs,omitempty"`
	Tools         map[string]ToolSpec         `json:"tools,omitempty" yaml:"tools,omitempty"`
	MCPServers    map[string]MCPServerSpec    `json:"mcpServers,omitempty" yaml:"mcpServers,omitempty"`
	Skills        map[string]SkillSpec        `json:"skills,omitempty" yaml:"skills,omitempty"`
	ExternalLoops map[string]ExternalLoopSpec `json:"externalLoops,omitempty" yaml:"externalLoops,omitempty"`
	Runtime       RuntimeSpec                 `json:"runtime" yaml:"runtime"`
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

// ModelSpec declares a model endpoint and provider protocol using env var references.
type ModelSpec struct {
	Provider        string          `json:"provider" yaml:"provider"`
	Model           string          `json:"model" yaml:"model"`
	ModelEnv        *string         `json:"modelEnv,omitempty" yaml:"modelEnv,omitempty"`
	BaseURL         *string         `json:"baseUrl,omitempty" yaml:"baseUrl,omitempty"`
	BaseURLEnv      *string         `json:"baseUrlEnv,omitempty" yaml:"baseUrlEnv,omitempty"`
	APIKeyEnv       *string         `json:"apiKeyEnv,omitempty" yaml:"apiKeyEnv,omitempty"`
	APIStyle        string          `json:"apiStyle" yaml:"apiStyle"`
	Thinking        *bool           `json:"thinking,omitempty" yaml:"thinking,omitempty"`
	ReasoningEffort *string         `json:"reasoningEffort,omitempty" yaml:"reasoningEffort,omitempty"`
	Generation      *GenerationSpec `json:"generation,omitempty" yaml:"generation,omitempty"`
	Retry           *RetrySpec      `json:"retry,omitempty" yaml:"retry,omitempty"`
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

// AgentSpec describes a native Harnest turn-loop agent.
type AgentSpec struct {
	Name         string            `json:"name" yaml:"name"`
	Description  *string           `json:"description,omitempty" yaml:"description,omitempty"`
	Instruction  *InstructionSpec  `json:"instruction,omitempty" yaml:"instruction,omitempty"`
	Model        string            `json:"model" yaml:"model"`
	History      string            `json:"history,omitempty" yaml:"history,omitempty"`
	InputSchema  map[string]any    `json:"inputSchema,omitempty" yaml:"inputSchema,omitempty"`
	OutputSchema map[string]any    `json:"outputSchema,omitempty" yaml:"outputSchema,omitempty"`
	OutputKey    *string           `json:"outputKey,omitempty" yaml:"outputKey,omitempty"`
	Tools        []string          `json:"tools,omitempty" yaml:"tools,omitempty"`
	MCP          []string          `json:"mcp,omitempty" yaml:"mcp,omitempty"`
	Skills       []string          `json:"skills,omitempty" yaml:"skills,omitempty"`
	Subagents    []string          `json:"subagents,omitempty" yaml:"subagents,omitempty"`
	Hooks        map[string]string `json:"hooks,omitempty" yaml:"hooks,omitempty"`
	Loop         *LoopSpec         `json:"loop,omitempty" yaml:"loop,omitempty"`
}

// GraphNodeSpec identifies one node inside a compiled Graph.
type GraphNodeSpec struct {
	Kind string  `json:"kind" yaml:"kind"`
	Ref  *string `json:"ref,omitempty" yaml:"ref,omitempty"`
}

// GraphEdgeSpec connects two nodes in a compiled Graph, optionally guarded by a route label.
type GraphEdgeSpec struct {
	Source string  `json:"source" yaml:"source"`
	Target string  `json:"target" yaml:"target"`
	Route  *string `json:"route,omitempty" yaml:"route,omitempty"`
}

// GraphSpec describes a deterministic graph workflow.
type GraphSpec struct {
	Name           string                   `json:"name" yaml:"name"`
	Description    *string                  `json:"description,omitempty" yaml:"description,omitempty"`
	MaxConcurrency *int                     `json:"maxConcurrency,omitempty" yaml:"maxConcurrency,omitempty"`
	Nodes          map[string]GraphNodeSpec `json:"nodes" yaml:"nodes"`
	Edges          []GraphEdgeSpec          `json:"edges" yaml:"edges"`
}

// ToolRuntimeSpec identifies where a tool implementation executes.
type ToolRuntimeSpec struct {
	Kind       string   `json:"kind" yaml:"kind"`
	Module     *string  `json:"module,omitempty" yaml:"module,omitempty"`
	Symbol     *string  `json:"symbol,omitempty" yaml:"symbol,omitempty"`
	Entrypoint *string  `json:"entrypoint,omitempty" yaml:"entrypoint,omitempty"`
	Command    []string `json:"command,omitempty" yaml:"command,omitempty"`
	URL        *string  `json:"url,omitempty" yaml:"url,omitempty"`
}

// ToolOptionsSpec declares safety, approval, durability, and timeout behavior for a tool.
type ToolOptionsSpec struct {
	Approval       *string `json:"approval,omitempty" yaml:"approval,omitempty"`
	OnDeny         *string `json:"onDeny,omitempty" yaml:"onDeny,omitempty"`
	Durable        bool    `json:"durable,omitempty" yaml:"durable,omitempty"`
	TimeoutSeconds *int    `json:"timeoutSeconds,omitempty" yaml:"timeoutSeconds,omitempty"`
	ClientTool     bool    `json:"clientTool,omitempty" yaml:"clientTool,omitempty"`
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

// MCPServerSpec declares an MCP server connection and optional tool filters.
type MCPServerSpec struct {
	Transport  string            `json:"transport" yaml:"transport"`
	URL        *string           `json:"url,omitempty" yaml:"url,omitempty"`
	Command    []string          `json:"command,omitempty" yaml:"command,omitempty"`
	Env        map[string]string `json:"env,omitempty" yaml:"env,omitempty"`
	HeadersEnv map[string]string `json:"headersEnv,omitempty" yaml:"headersEnv,omitempty"`
	AllowTools []string          `json:"allowTools,omitempty" yaml:"allowTools,omitempty"`
	DenyTools  []string          `json:"denyTools,omitempty" yaml:"denyTools,omitempty"`
}

// SkillSpec points to a progressive-disclosure skill markdown bundle.
type SkillSpec struct {
	Name        string   `json:"name" yaml:"name"`
	Description string   `json:"description" yaml:"description"`
	Path        string   `json:"path" yaml:"path"`
	Resources   []string `json:"resources,omitempty" yaml:"resources,omitempty"`
}

// ExternalLoopTransportSpec configures how Go connects to a LoopProtocol v1 endpoint.
type ExternalLoopTransportSpec struct {
	Kind       string            `json:"kind" yaml:"kind"`
	Command    []string          `json:"command,omitempty" yaml:"command,omitempty"`
	Env        map[string]string `json:"env,omitempty" yaml:"env,omitempty"`
	SocketPath *string           `json:"socketPath,omitempty" yaml:"socketPath,omitempty"`
	URL        *string           `json:"url,omitempty" yaml:"url,omitempty"`
	HeadersEnv map[string]string `json:"headersEnv,omitempty" yaml:"headersEnv,omitempty"`
}

// ExternalLoopSpec binds an external ADK, LangGraph, or custom LoopProtocol service.
type ExternalLoopSpec struct {
	Name               string                    `json:"name" yaml:"name"`
	Framework          string                    `json:"framework" yaml:"framework"`
	Transport          ExternalLoopTransportSpec `json:"transport" yaml:"transport"`
	ExposeHarnessTools bool                      `json:"exposeHarnessTools,omitempty" yaml:"exposeHarnessTools,omitempty"`
	FrameworkServer    bool                      `json:"frameworkServer,omitempty" yaml:"frameworkServer,omitempty"`
}

// ServerRuntimeSpec configures which HTTP protocol surfaces the Go server exposes.
type ServerRuntimeSpec struct {
	A2A             bool `json:"a2a,omitempty" yaml:"a2a,omitempty"`
	AGUI            bool `json:"agui,omitempty" yaml:"agui,omitempty"`
	Live            bool `json:"live,omitempty" yaml:"live,omitempty"`
	OpenAPI         bool `json:"openapi,omitempty" yaml:"openapi,omitempty"`
	Playground      bool `json:"playground,omitempty" yaml:"playground,omitempty"`
	FrameworkServer bool `json:"frameworkServer,omitempty" yaml:"frameworkServer,omitempty"`
}

// StorageBackendSpec configures one storage category using env var references.
type StorageBackendSpec struct {
	Kind   string  `json:"kind" yaml:"kind"`
	URLEnv *string `json:"urlEnv,omitempty" yaml:"urlEnv,omitempty"`
}

// StorageRuntimeSpec configures session, durability, and asset storage backends.
type StorageRuntimeSpec struct {
	Sessions   *StorageBackendSpec `json:"sessions,omitempty" yaml:"sessions,omitempty"`
	Durability *StorageBackendSpec `json:"durability,omitempty" yaml:"durability,omitempty"`
	Assets     *StorageBackendSpec `json:"assets,omitempty" yaml:"assets,omitempty"`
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

// RuntimeSpec holds runtime-wide server, storage, Python packaging, and telemetry settings.
type RuntimeSpec struct {
	Server    ServerRuntimeSpec    `json:"server" yaml:"server"`
	Storage   StorageRuntimeSpec   `json:"storage" yaml:"storage"`
	Python    PythonRuntimeSpec    `json:"python" yaml:"python"`
	Telemetry TelemetryRuntimeSpec `json:"telemetry" yaml:"telemetry"`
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
	case "external_loop":
		if _, ok := d.ExternalLoops[d.Entrypoint.ID]; !ok {
			return fmt.Errorf("entrypoint external_loop %q not found", d.Entrypoint.ID)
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
