// Unit tests for Agent, Graph, Tool, ClientTool, Task, Cron, MCPServer, Extension, and JSON Schema reflection.
package harnest_test

import (
	"bytes"
	"context"
	"encoding/json"
	"testing"
	"time"

	"github.com/usefused/harnest/sdk/go/harnest"
	"github.com/usefused/harnest/sdk/go/internal/unit"
)

type auditMeta struct {
	TraceID string `json:"trace_id" desc:"Correlation trace ID"`
}

type refundInput struct {
	auditMeta
	OrderID  string    `json:"order_id" desc:"Target order identifier"`
	Amount   float64   `json:"amount" minimum:"0.01" maximum:"10000"`
	Currency string    `json:"currency" enum:"USD,EUR,GBP"`
	Note     *string   `json:"note,omitempty"`
	Receipt  []byte    `json:"receipt,omitempty"`
	When     time.Time `json:"when,omitempty"`
	Internal string    `json:"-"`
}

// TestToolAndClientToolSchemaReflection verifies struct tag reflection and tool option lowering into IR.
func TestToolAndClientToolSchemaReflection(t *testing.T) {
	reg := harnest.ResetDefaultRegistry()

	refundTool := harnest.Tool("refund_order", "Refund a customer order", func(_ *unit.Ctx, in refundInput) (any, error) {
		return map[string]any{"order_id": in.OrderID}, nil
	}).Approval("Approve refund?").OnDeny("end_run").Durable().Timeout(45 * time.Second)

	browserPrompt := harnest.ClientTool[refundInput]("collect_signature", "Collect user signature in browser").
		Timeout(20 * time.Second)

	// Confirm server tool vs client tool classification.
	if refundTool.IsClientTool() {
		t.Fatalf("expected server tool IsClientTool=false")
	}
	// Confirm ClientTool reports IsClientTool=true.
	if !browserPrompt.IsClientTool() {
		t.Fatalf("expected client tool IsClientTool=true")
	}
	verifyReflectedRefundSchema(t, browserPrompt.InputSchema())
	verifyToolOptionsInManifest(t, reg, refundTool, browserPrompt)
}

// verifyReflectedRefundSchema asserts properties, tags, embedded fields, and required list on refundInput's schema.
func verifyReflectedRefundSchema(t *testing.T, schema map[string]any) {
	t.Helper()
	props, ok := schema["properties"].(map[string]any)
	// Require object properties map from struct reflection.
	if !ok {
		t.Fatalf("expected properties map in schema: %#v", schema)
	}
	// Excluded json:"-" fields must never appear in tool schemas.
	if _, leaked := props["Internal"]; leaked {
		t.Fatalf("expected json:\"-\" field to be omitted")
	}
	assertPropertyField(t, props, "trace_id", "description", "Correlation trace ID")
	assertPropertyField(t, props, "amount", "minimum", 0.01)
	assertPropertyField(t, props, "amount", "maximum", 10000.0)
	assertPropertyField(t, props, "receipt", "contentEncoding", "base64")
	assertPropertyField(t, props, "when", "format", "date-time")
	verifyRequiredFields(t, schema)
}

// assertPropertyField verifies a single annotation key/value inside a reflected property object.
func assertPropertyField(t *testing.T, props map[string]any, propName, key string, want any) {
	t.Helper()
	prop, ok := props[propName].(map[string]any)
	// Fail clearly if the expected property entry is missing.
	if !ok {
		t.Fatalf("missing reflected property %q in %#v", propName, props)
	}
	// Verify reflected tag constraint matches expected value.
	if prop[key] != want {
		t.Fatalf("property %q[%q] = %#v, want %#v", propName, key, prop[key], want)
	}
}

// verifyRequiredFields checks that non-omitempty value fields are required while pointers/omitempty are optional.
func verifyRequiredFields(t *testing.T, schema map[string]any) {
	t.Helper()
	reqList, ok := schema["required"].([]string)
	// Require non-empty required slice for mandatory fields.
	if !ok {
		t.Fatalf("expected []string required list, got %#v", schema["required"])
	}
	want := map[string]bool{"trace_id": true, "order_id": true, "amount": true, "currency": true}
	// Ensure exact cardinality match so optional pointer/omitempty fields did not slip in.
	if len(reqList) != len(want) {
		t.Fatalf("required fields = %v, want keys %v", reqList, want)
	}
	for _, fieldName := range reqList {
		// Reject any optional field that erroneously appeared in required.
		if !want[fieldName] {
			t.Fatalf("unexpected required field %q", fieldName)
		}
	}
}

// verifyToolOptionsInManifest checks lowered IRToolSpec runtime and options fields for server and client tools.
func verifyToolOptionsInManifest(t *testing.T, reg *harnest.Registry, serverTool, clientTool *harnest.ToolDef) {
	t.Helper()
	agent := harnest.NewAgent(harnest.AgentConfig{
		Name:        "billing_agent",
		Instruction: "Handle billing safely.",
		Tools:       []*harnest.ToolDef{serverTool, clientTool},
	})
	manifest, err := reg.BuildManifest(agent)
	// Manifest build must succeed cleanly.
	if err != nil {
		t.Fatalf("BuildManifest failed: %v", err)
	}
	assertServerToolOptions(t, manifest.IR.Tools["refund_order"])
	assertClientToolOptions(t, manifest.IR.Tools["collect_signature"])
}

// assertServerToolOptions verifies approval, onDeny, and durable flags on a lowered server IRToolSpec.
func assertServerToolOptions(t *testing.T, srvSpec harnest.IRToolSpec) {
	t.Helper()
	// Require non-nil options block with expected approval prompt.
	if srvSpec.Options == nil || srvSpec.Options.Approval == nil {
		t.Fatalf("missing server tool approval options: %#v", srvSpec.Options)
	}
	// Check exact approval prompt text on lowered tool spec.
	if *srvSpec.Options.Approval != "Approve refund?" {
		t.Fatalf("unexpected approval prompt: %q", *srvSpec.Options.Approval)
	}
	// Require end_run denial policy and durable execution flag.
	if srvSpec.Options.OnDeny == nil || *srvSpec.Options.OnDeny != "end_run" || !srvSpec.Options.Durable {
		t.Fatalf("unexpected server tool onDeny/durable options: %#v", srvSpec.Options)
	}
}

// assertClientToolOptions verifies clientTool and timeoutSeconds on a lowered client IRToolSpec.
func assertClientToolOptions(t *testing.T, cliSpec harnest.IRToolSpec) {
	t.Helper()
	// Require non-nil options block marked as a clientTool.
	if cliSpec.Options == nil || !cliSpec.Options.ClientTool {
		t.Fatalf("expected clientTool=true options, got %#v", cliSpec.Options)
	}
	// Verify timeoutSeconds matches 20s duration.
	if cliSpec.Options.TimeoutSeconds == nil || *cliSpec.Options.TimeoutSeconds != 20 {
		t.Fatalf("unexpected client tool timeout: %#v", cliSpec.Options.TimeoutSeconds)
	}
}

// TestAgentGraphTasksCronsAndExtensions verifies IR manifest compilation for Agents, Graphs, Tasks, Crons, MCP, and Extensions.
func TestAgentGraphTasksCronsAndExtensions(t *testing.T) {
	reg := harnest.ResetDefaultRegistry()

	extTool := harnest.Tool("lookup_thread", "Lookup thread details", func(_ *unit.Ctx, in struct {
		ThreadID string `json:"thread_id"`
	}) (any, error) {
		return in.ThreadID, nil
	})
	mcpSrv := harnest.NewMCPServer("docs_mcp", harnest.MCPConfig{
		URL:            "https://mcp.example.com/sse",
		Transport:      "sse",
		AllowTools:     []string{"search_docs"},
		Resources:      true,
		Prompts:        true,
		TimeoutSeconds: 15,
	})
	subAgent := harnest.NewAgent(harnest.AgentConfig{
		Name:            "research_sub",
		Description:     "Subagent for deep research",
		InstructionFile: "prompts/research.md",
		History:         harnest.HistoryTurn,
	})
	registerSampleTasksCronsAndExtension(reg, extTool, mcpSrv, subAgent)

	triageAgent := buildSampleTriageAgent(extTool, mcpSrv, subAgent)
	workflow := harnest.NewGraph(harnest.GraphConfig{
		Name:           "support_graph",
		Description:    "Deterministic support triage graph",
		MaxConcurrency: 4,
		Nodes: map[string]any{
			"triage": triageAgent,
			"fetch":  extTool,
			"sync":   harnest.JoinNode(),
		},
		Edges: []harnest.GraphEdge{
			harnest.Edge(harnest.START, "triage"),
			harnest.Edge("triage", "fetch", "needs_lookup"),
			harnest.Edge("triage", "sync", "direct"),
			harnest.Edge("fetch", "sync"),
			harnest.Edge("sync", harnest.END),
		},
	})

	verifyGraphAndNilRootManifests(t, reg, workflow)
}

// registerSampleTasksCronsAndExtension registers a task, inline cron, task-backed cron, and extension on reg.
func registerSampleTasksCronsAndExtension(reg *harnest.Registry, tool *harnest.ToolDef, mcp *harnest.MCPServer, sub *harnest.Agent) {
	harnest.Task("sync_index", "Rebuild search index", func(_ *unit.Ctx, in struct {
		Scope string `json:"scope"`
	}) (any, error) {
		return in.Scope, nil
	}).Queue("indexing").MaxRetries(5).Durable().Timeout(2 * time.Minute)

	harnest.Cron("hourly_ping", "0 * * * *", func(_ *unit.Ctx) (any, error) {
		return "ok", nil
	}).Description("Hourly health check")

	harnest.CronTask("nightly_index", "0 2 * * *", "sync_index")

	ext := harnest.NewExtension("threadify", "1.2.0").
		Requires("core_auth").
		Capabilities("threads.read", "threads.write").
		ContributeTools(tool).
		ContributeMCP(mcp).
		ContributeSubagents(sub).
		ContributeLifecycle(func(r *harnest.Registry) {
			r.RegisterOutputPolicy(harnest.OutputPolicy{Thinking: true})
		})
	reg.RegisterExtension(ext)
}

// buildSampleTriageAgent constructs an Agent exercising DecisionSkillSelector, Compaction, Sandboxes, and Permissions.
func buildSampleTriageAgent(tool *harnest.ToolDef, mcp *harnest.MCPServer, sub *harnest.Agent) *harnest.Agent {
	return harnest.NewAgent(harnest.AgentConfig{
		Name:               "triage_agent",
		Description:        "Primary triage agent",
		Instruction:        "Route incoming support tickets.",
		Tools:              []*harnest.ToolDef{tool},
		MCP:                []*harnest.MCPServer{mcp},
		Skills:             []string{"billing_playbook"},
		SkillSelection:     harnest.DecisionSkillSelector(1).WithThreshold(0.25),
		Subagents:          []*harnest.Agent{sub},
		Sandboxes:          []string{"python_sbx"},
		Permissions:        []string{"tickets:read"},
		MaxSteps:           12,
		MaxToolConcurrency: 3,
		DoomLoopThreshold:  3,
		Compaction:         &harnest.CompactionConfig{Enabled: true, TriggerRatio: 0.75},
	})
}

// verifyGraphAndNilRootManifests asserts --emit-ir output for both a Graph root and a nil lifecycle-only root.
func verifyGraphAndNilRootManifests(t *testing.T, reg *harnest.Registry, workflow *harnest.Graph) {
	t.Helper()
	var buf bytes.Buffer
	// Verify --emit-ir CLI flag writes valid AppManifest JSON for Graph root.
	if err := reg.RunAppWithWriter(context.Background(), workflow, []string{"--emit-ir"}, &buf); err != nil {
		t.Fatalf("RunApp --emit-ir failed: %v", err)
	}
	var manifest harnest.AppManifest
	// Require valid JSON output from --emit-ir.
	if err := json.Unmarshal(buf.Bytes(), &manifest); err != nil {
		t.Fatalf("decode emitted AppManifest: %v", err)
	}
	assertEmittedGraphManifest(t, manifest)
	assertNilRootManifest(t, reg)
}

// assertEmittedGraphManifest checks graph entrypoint, skill selector, outputPolicy, and extension presence.
func assertEmittedGraphManifest(t *testing.T, manifest harnest.AppManifest) {
	t.Helper()
	// Require support_graph entrypoint on compiled graph manifest.
	if manifest.IR.Entrypoint == nil || manifest.IR.Entrypoint.Kind != "graph" || manifest.IR.Entrypoint.ID != "support_graph" {
		t.Fatalf("unexpected entrypoint: %#v", manifest.IR.Entrypoint)
	}
	sel := manifest.IR.Agents["triage_agent"].SkillSelection
	// Require DecisionSkillSelector(1) lowered cleanly onto triage_agent.
	if sel == nil || sel.Mode != "decision" || sel.MaxSkills != 1 {
		t.Fatalf("unexpected skillSelection: %#v", sel)
	}
	// Require outputPolicy contributed by extension lifecycle callback.
	if manifest.Capabilities.OutputPolicy == nil || !manifest.Capabilities.OutputPolicy.Thinking {
		t.Fatalf("expected extension lifecycle to register outputPolicy.thinking=true")
	}
	// Require registered extension metadata in IR.Extensions.
	if _, ok := manifest.IR.Extensions["threadify"]; !ok {
		t.Fatalf("expected threadify extension in IR")
	}
}

// assertNilRootManifest confirms BuildManifest(nil) omits entrypoint and agents for folder-discovered merges.
func assertNilRootManifest(t *testing.T, reg *harnest.Registry) {
	t.Helper()
	nilManifest, err := reg.BuildManifest(nil)
	// Nil root compilation must succeed without errors.
	if err != nil {
		t.Fatalf("BuildManifest(nil) failed: %v", err)
	}
	// Ensure nil root omits entrypoint and agents so CLI merges folder-discovered defaults.
	if nilManifest.IR.Entrypoint != nil || len(nilManifest.IR.Agents) != 0 {
		t.Fatalf("expected nil root to omit entrypoint and agents, got entrypoint=%#v agents=%d", nilManifest.IR.Entrypoint, len(nilManifest.IR.Agents))
	}
}
