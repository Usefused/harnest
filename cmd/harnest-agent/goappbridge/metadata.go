// Metadata types and persistence helpers for compiled Go App sidecars (.harnest/go-app.json) in Harnest by Fused.
package goappbridge

import (
	"encoding/json"
	"errors"
	"fmt"
	"harnest.dev/harnest/internal/agentir"
	"os"
	"path/filepath"
	"runtime"
	"slices"
	"strings"

	"harnest.dev/harnest/internal/goruntime/contract"
)

const (
	// MetadataRelPath is the artifact-relative location of the compiled Go App capability manifest.
	MetadataRelPath = ".harnest/go-app.json"
	// AppBridgeTokenEnv names the environment variable carrying the random loopback Bearer token.
	AppBridgeTokenEnv = "HARNEST_APP_BRIDGE_TOKEN"
)

// Capabilities records which Go lifecycle hooks, model transports, stores, and routes a compiled agent-app hosts.
type Capabilities struct {
	Phases             []string                 `json:"phases,omitempty"`
	ModelLifecycles    []string                 `json:"modelLifecycles,omitempty"`
	ModelProviders     []string                 `json:"modelProviders,omitempty"`
	SessionStore       bool                     `json:"sessionStore,omitempty"`
	ProtectedStateKeys []string                 `json:"protectedStateKeys,omitempty"`
	AssetStore         bool                     `json:"assetStore,omitempty"`
	MemoryStore        bool                     `json:"memoryStore,omitempty"`
	DurabilityStore    bool                     `json:"durabilityStore,omitempty"`
	DurabilityCodec    bool                     `json:"durabilityCodec,omitempty"`
	CustomStores       []string                 `json:"customStores,omitempty"`
	CredentialProvider bool                     `json:"credentialProvider,omitempty"`
	SkillSources       []string                 `json:"skillSources,omitempty"`
	HTTPRoutes         []string                 `json:"httpRoutes,omitempty"`
	OutputPolicy       *contract.OutputPolicy   `json:"outputPolicy,omitempty"`
	FeedbackConfig     *contract.FeedbackConfig `json:"feedbackConfig,omitempty"`
	TelemetryExporter  bool                     `json:"telemetryExporter,omitempty"`
	Resources          []string                 `json:"resources,omitempty"`
	SandboxProviders   []string                 `json:"sandboxProviders,omitempty"`
	PhaseCounts        map[string]int           `json:"phaseCounts,omitempty"`
}

// UnmarshalJSON decodes Capabilities while defaulting OutputPolicy.ToolActivity to true for partial outputPolicy JSON.
func (c *Capabilities) UnmarshalJSON(data []byte) error {
	type alias Capabilities
	var wire struct {
		alias
		OutputPolicy json.RawMessage `json:"outputPolicy,omitempty"`
	}
	// Decode standard capability fields without triggering recursive UnmarshalJSON.
	if err := json.Unmarshal(data, &wire); err != nil {
		return err
	}
	*c = Capabilities(wire.alias)
	pol, err := decodeOutputPolicyJSON(wire.OutputPolicy)
	if err != nil {
		return err
	}
	c.OutputPolicy = pol
	return nil
}

// decodeOutputPolicyJSON parses full or partial outputPolicy JSON (snake_case or camelCase) with ToolActivity defaulting to true.
func decodeOutputPolicyJSON(raw json.RawMessage) (*contract.OutputPolicy, error) {
	trimmed := strings.TrimSpace(string(raw))
	// Preserve nil when outputPolicy is omitted or explicitly null.
	if trimmed == "" || trimmed == "null" {
		return nil, nil
	}
	pol := contract.DefaultOutputPolicy()
	var fields map[string]json.RawMessage
	// Fail cleanly on non-object or malformed outputPolicy payloads.
	if err := json.Unmarshal(raw, &fields); err != nil {
		return nil, fmt.Errorf("decode outputPolicy: %w", err)
	}
	readPolicyBool(&pol.ToolActivity, fields, "tool_activity", "toolActivity")
	readPolicyBool(&pol.SubagentMessages, fields, "subagent_messages", "subagentMessages")
	readPolicyBool(&pol.Thinking, fields, "thinking")
	readPolicyBool(&pol.DecisionResults, fields, "decision_results", "decisionResults")
	readPolicyBool(&pol.AgentMetadata, fields, "agent_metadata", "agentMetadata")
	readPolicyBool(&pol.PersistRawAgentMetadata, fields, "persist_raw_agent_metadata", "persistRawAgentMetadata")
	readPolicyMode(&pol.AgentMetadataMode, fields)
	return &pol, nil
}

// readPolicyBool updates dst from the first present boolean key spelling, leaving defaults untouched otherwise.
func readPolicyBool(dst *bool, fields map[string]json.RawMessage, keys ...string) {
	for _, key := range keys {
		if raw, ok := fields[key]; ok {
			var b bool
			// Apply explicit boolean values so {"tool_activity": false} overrides the true default.
			if json.Unmarshal(raw, &b) == nil {
				*dst = b
				return
			}
		}
	}
}

// readPolicyMode updates dst from agent_metadata_mode or agentMetadataMode when present.
func readPolicyMode(dst *contract.AgentMetadataMode, fields map[string]json.RawMessage) {
	for _, key := range []string{"agent_metadata_mode", "agentMetadataMode"} {
		if raw, ok := fields[key]; ok {
			var mode string
			if json.Unmarshal(raw, &mode) == nil {
				*dst = contract.AgentMetadataMode(mode)
				return
			}
		}
	}
}

// Metadata pairs the relative binary path of agent-app with its build-time emitted Capabilities.
type Metadata struct {
	Binary       string       `json:"binary"`
	Capabilities Capabilities `json:"capabilities"`
}

// DefaultBinaryRelPath returns the OS-appropriate relative path for the compiled Go App worker binary.
func DefaultBinaryRelPath() string {
	// Append .exe suffix on Windows so exec.Command resolves the compiled PE executable cleanly.
	if runtime.GOOS == "windows" {
		return ".harnest/bin/agent-app.exe"
	}
	return ".harnest/bin/agent-app"
}

// WriteMetadata serializes meta to <artifactDir>/.harnest/go-app.json with formatted JSON.
func WriteMetadata(artifactDir string, meta Metadata) error {
	// Default empty binary paths to the canonical .harnest/bin/agent-app location.
	if meta.Binary == "" {
		meta.Binary = DefaultBinaryRelPath()
	}
	target := filepath.Join(artifactDir, filepath.FromSlash(MetadataRelPath))
	// Ensure the .harnest directory exists inside the output artifact folder.
	if err := os.MkdirAll(filepath.Dir(target), 0755); err != nil {
		return fmt.Errorf("create go-app metadata directory: %w", err)
	}
	raw, err := json.MarshalIndent(meta, "", "  ")
	// Surface unexpected JSON serialization errors immediately.
	if err != nil {
		return fmt.Errorf("marshal go-app metadata: %w", err)
	}
	return os.WriteFile(target, append(raw, '\n'), 0644)
}

// LoadMetadata reads <artifactDir>/.harnest/go-app.json when present, returning (nil, false, nil) if absent.
func LoadMetadata(artifactDir string) (*Metadata, bool, error) {
	target := filepath.Join(artifactDir, filepath.FromSlash(MetadataRelPath))
	raw, err := os.ReadFile(target)
	// Return cleanly with ok=false for non-Go-app bundles that have no .harnest/go-app.json file.
	if errors.Is(err, os.ErrNotExist) {
		return nil, false, nil
	}
	// Propagate permission or I/O errors when the metadata file exists but cannot be read.
	if err != nil {
		return nil, false, fmt.Errorf("read %s: %w", target, err)
	}
	var meta Metadata
	// Fail closed if the persisted metadata file is corrupted or malformed.
	if err := json.Unmarshal(raw, &meta); err != nil {
		return nil, false, fmt.Errorf("decode %s: %w", target, err)
	}
	// Fill canonical binary path if omitted in metadata JSON.
	if meta.Binary == "" {
		meta.Binary = DefaultBinaryRelPath()
	}
	return &meta, true, nil
}

// EnableServices enables feedback, onlineEval, and telemetry runtime flags required by SDK hooks/exporters.
func (caps Capabilities) EnableServices(doc *agentir.Document) {
	// Enable feedback routes when Go code configured feedback or registered feedback lifecycle hooks.
	authored := doc.Runtime.FeedbackConfig
	if (authored != nil && authored.Enabled) || (caps.FeedbackConfig != nil && caps.FeedbackConfig.Enabled) || hasAnyFeedbackPhase(caps.Phases) {
		doc.Runtime.Server.Feedback = true
	}
	// Enable online evaluation capture when Go code registered an OnlineEval scorer hook.
	if slices.Contains(caps.Phases, contract.PhaseOnlineEval) {
		doc.Runtime.Server.OnlineEval = true
	}
	// Enable telemetry recording when Go code registered a custom SpanExporter.
	if caps.TelemetryExporter || doc.HasBinding("spanExporter") {
		doc.Runtime.Telemetry.Enabled = true
	}
}

// hasAnyFeedbackPhase reports whether phases contains any feedback_* lifecycle hook phase.
func hasAnyFeedbackPhase(phases []string) bool {
	return slices.Contains(phases, contract.PhaseFeedbackConfigure) ||
		slices.Contains(phases, contract.PhaseFeedbackBefore) ||
		slices.Contains(phases, contract.PhaseFeedbackAfter) ||
		slices.Contains(phases, contract.PhaseFeedbackOnError)
}
