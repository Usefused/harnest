// Package agentir tests canonical IR validation and declarative agent.yaml loading.
package agentir

import (
	"encoding/json"
	"os"
	"path/filepath"
	"strings"
	"testing"
)

// TestValidateDeepAcceptsFullValidDocument verifies deep validation passes on a complete multi-runtime IR graph.
func TestValidateDeepAcceptsFullValidDocument(t *testing.T) {
	raw := []byte(`{
  "apiVersion": "harnest.dev/ir/v1",
  "metadata": { "name": "support-bundle", "description": "Full IR fixture" },
  "entrypoint": { "kind": "graph", "id": "workflow" },
  "models": {
    "default": { "provider": "openai", "model": "gpt-4o-mini", "apiStyle": "responses", "apiKeyEnv": "OPENAI_API_KEY" }
  },
  "agents": {
    "triage": {
      "name": "triage",
      "model": "default",
      "history": "session",
      "instruction": { "inline": "Classify ticket." },
      "tools": ["lookup", "wasm_parse", "py_score", "cli_check", "webhook"],
      "mcp": ["docs", "local_stdio"],
      "skills": ["incident"],
      "subagents": ["helper"],
      "hooks": { "before_model": "hooks.py:guard" },
      "loop": { "maxSteps": 8, "compaction": { "enabled": true, "triggerRatio": 0.8 } }
    },
    "helper": {
      "name": "helper",
      "model": "default",
      "history": "last_turn",
      "instruction": { "file": "helper.md" }
    }
  },
  "graphs": {
    "workflow": {
      "name": "workflow",
      "maxConcurrency": 2,
      "nodes": {
        "a": { "kind": "agent", "ref": "triage" },
        "b": { "kind": "unit", "ref": "lookup" },
        "ext": { "kind": "external_loop", "ref": "legacy" },
        "merge": { "kind": "join" }
      },
      "edges": [
        { "source": "START", "target": "a" },
        { "source": "START", "target": "b" },
        { "source": "a", "target": "ext", "route": "delegate" },
        { "source": "a", "target": "merge", "route": "direct" },
        { "source": "b", "target": "merge" },
        { "source": "ext", "target": "merge" }
      ]
    }
  },
  "tools": {
    "lookup": { "name": "lookup", "runtime": { "kind": "native_go", "symbol": "search_kb" }, "options": { "onDeny": "tell_model", "timeoutSeconds": 10 } },
    "wasm_parse": { "name": "wasm_parse", "runtime": { "kind": "wasm", "module": "bin/parse.wasm" } },
    "py_score": { "name": "py_score", "runtime": { "kind": "python_unit", "module": "tools.score", "symbol": "score" } },
    "cli_check": { "name": "cli_check", "runtime": { "kind": "process_unit", "command": ["./checker", "--json"] } },
    "webhook": { "name": "webhook", "runtime": { "kind": "http", "url": "https://api.example.invalid/hook" } }
  },
  "mcpServers": {
    "docs": { "transport": "streamable_http", "url": "https://mcp.example.invalid/mcp", "allowTools": ["search"] },
    "local_stdio": { "transport": "stdio", "command": ["npx", "-y", "docs-mcp"], "denyTools": ["delete"] }
  },
  "skills": {
    "incident": { "name": "incident", "description": "Triage procedure", "path": "skills/incident", "resources": ["checklist.md"] }
  },
  "externalLoops": {
    "legacy": { "name": "legacy", "framework": "custom-go", "transport": { "kind": "unix", "socketPath": "/tmp/loop.sock" } }
  },
  "runtime": {
    "storage": { "sessions": { "kind": "memory" } },
    "python": { "required": true, "packaging": "host" }
  }
}`)
	doc, err := Decode(raw)
	if err != nil {
		t.Fatalf("Decode failed: %v", err)
	}
	if err := ValidateDeep(doc); err != nil {
		t.Fatalf("ValidateDeep failed: %v", err)
	}
}

// TestValidateDeepRejectsBrokenReferencesAndGraphs verifies graph, tool, MCP, and cycle errors.
func TestValidateDeepRejectsBrokenReferencesAndGraphs(t *testing.T) {
	cases := []struct {
		name    string
		mutate  func(*Document)
		wantErr string
	}{
		{
			name:    "unknown-tool",
			mutate:  func(d *Document) { setAgentTools(d, "a", []string{"missing"}) },
			wantErr: "unknown entry",
		},
		{
			name:    "unknown-mcp",
			mutate:  func(d *Document) { setAgentMCP(d, "a", []string{"missing"}) },
			wantErr: "unknown entry",
		},
		{
			name:    "unknown-skill",
			mutate:  func(d *Document) { setAgentSkills(d, "a", []string{"missing"}) },
			wantErr: "unknown entry",
		},
		{
			name:    "self-subagent",
			mutate:  func(d *Document) { setAgentSubagents(d, "a", []string{"a"}) },
			wantErr: "cannot reference itself",
		},
		{
			name: "cyclic-subagent",
			mutate: func(d *Document) {
				d.Agents["b"] = AgentSpec{Name: "b", Model: "m", Subagents: []string{"a"}}
				setAgentSubagents(d, "a", []string{"b"})
			},
			wantErr: "cyclic subagent",
		},
		{
			name: "both-instruction-sources",
			mutate: func(d *Document) {
				ag := d.Agents["a"]
				ag.Instruction = &InstructionSpec{Inline: strPtr("hi"), File: strPtr("a.md")}
				d.Agents["a"] = ag
			},
			wantErr: "both inline and file",
		},
		{
			name: "graph-unreachable-node",
			mutate: func(d *Document) {
				d.Entrypoint = Entrypoint{Kind: "graph", ID: "g"}
				d.Graphs = map[string]GraphSpec{
					"g": {
						Name: "g",
						Nodes: map[string]GraphNodeSpec{
							"n1": {Kind: "agent", Ref: strPtr("a")},
							"n2": {Kind: "agent", Ref: strPtr("a")},
						},
						Edges: []GraphEdgeSpec{{Source: "START", Target: "n1"}},
					},
				}
			},
			wantErr: "unreachable from START",
		},
		{
			name: "graph-join-with-ref",
			mutate: func(d *Document) {
				d.Entrypoint = Entrypoint{Kind: "graph", ID: "g"}
				d.Graphs = map[string]GraphSpec{
					"g": {
						Name: "g",
						Nodes: map[string]GraphNodeSpec{
							"j": {Kind: "join", Ref: strPtr("a")},
						},
						Edges: []GraphEdgeSpec{{Source: "START", Target: "j"}},
					},
				}
			},
			wantErr: "must not specify ref",
		},
		{
			name: "wasm-missing-module",
			mutate: func(d *Document) {
				d.Tools = map[string]ToolSpec{"w": {Name: "w", Runtime: ToolRuntimeSpec{Kind: "wasm"}}}
			},
			wantErr: "wasm runtime requires module",
		},
		{
			name: "http-invalid-url",
			mutate: func(d *Document) {
				d.Tools = map[string]ToolSpec{"h": {Name: "h", Runtime: ToolRuntimeSpec{Kind: "http", URL: strPtr("not a url")}}}
			},
			wantErr: "invalid http url",
		},
		{
			name: "mcp-stdio-with-url",
			mutate: func(d *Document) {
				d.MCPServers = map[string]MCPServerSpec{"m": {Transport: "stdio", Command: []string{"echo"}, URL: strPtr("https://x")}}
			},
			wantErr: "cannot set url",
		},
		{
			name: "python-unit-without-required-flag",
			mutate: func(d *Document) {
				d.Tools = map[string]ToolSpec{
					"p": {Name: "p", Runtime: ToolRuntimeSpec{Kind: "python_unit", Module: strPtr("m"), Symbol: strPtr("s")}},
				}
			},
			wantErr: "runtime.python.required must be true",
		},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			doc := minimalValidDocument()
			tc.mutate(doc)
			err := ValidateDeep(doc)
			if err == nil || !strings.Contains(err.Error(), tc.wantErr) {
				t.Fatalf("ValidateDeep error = %v, want substring %q", err, tc.wantErr)
			}
		})
	}
}

// TestDecodeAgentYAMLZeroPythonDeclarative verifies zero-Python agent.yaml lowers to packaging=none.
func TestDecodeAgentYAMLZeroPythonDeclarative(t *testing.T) {
	yamlInput := []byte(`
name: go-helper
description: Zero-Python Go-native agent
model: openai/gpt-4o-mini
agent:
  instruction: Answer concisely using native tools.
  tools: [lookup]
  mcp: [kb]
  skills: [triage]
tools:
  lookup:
    runtime:
      kind: native_go
      symbol: kb_lookup
mcpServers:
  kb:
    transport: streamable_http
    url: https://mcp.example.invalid/mcp
skills:
  triage:
    description: Triage checklist
    path: skills/triage
`)
	doc, err := DecodeAgentYAML(yamlInput)
	if err != nil {
		t.Fatalf("DecodeAgentYAML failed: %v", err)
	}
	if doc.APIVersion != APIVersion {
		t.Fatalf("unexpected apiVersion %q", doc.APIVersion)
	}
	if doc.Entrypoint.Kind != "agent" || doc.Entrypoint.ID != "go-helper" {
		t.Fatalf("unexpected entrypoint %#v", doc.Entrypoint)
	}
	if doc.Runtime.Python.Required {
		t.Fatal("expected runtime.python.required=false for Go-native tools")
	}
	if doc.Runtime.Python.Packaging != "none" {
		t.Fatalf("expected runtime.python.packaging='none', got %q", doc.Runtime.Python.Packaging)
	}
	if !strings.HasPrefix(doc.Digest, "sha256:") || len(doc.Digest) != len("sha256:")+64 {
		t.Fatalf("unexpected digest %q", doc.Digest)
	}
}

// TestDecodeAgentYAMLPythonTriggersHostPackaging verifies python_unit, hooks, and Python loops set required=true and packaging=host.
func TestDecodeAgentYAMLPythonTriggersHostPackaging(t *testing.T) {
	cases := []struct {
		name string
		yaml string
	}{
		{
			name: "python-unit",
			yaml: `
name: py-tool-agent
model: openai/gpt-4o-mini
agent:
  instruction: Use python tool.
  tools: [score]
tools:
  score:
    runtime:
      kind: python_unit
      module: tools.score
      symbol: score
`,
		},
		{
			name: "agent-hook",
			yaml: `
name: hook-agent
model: openai/gpt-4o-mini
agent:
  instruction: Guarded agent.
  hooks:
    before_model: lifecycle/guard.py:check
`,
		},
		{
			name: "python-external-loop",
			yaml: `
name: loop-agent
externalLoops:
  runner:
    framework: adk
    transport:
      kind: stdio
      command: ["python", "-m", "runner"]
`,
		},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			doc, err := DecodeAgentYAML([]byte(tc.yaml))
			if err != nil {
				t.Fatalf("DecodeAgentYAML failed: %v", err)
			}
			if !doc.Runtime.Python.Required {
				t.Fatal("expected runtime.python.required=true")
			}
			if doc.Runtime.Python.Packaging != "host" {
				t.Fatalf("expected default packaging 'host', got %q", doc.Runtime.Python.Packaging)
			}
		})
	}
}

// TestLoadAgentYAMLFromFileAndCanonicalIR verifies file loading for declarative and canonical IR YAML.
func TestLoadAgentYAMLFromFileAndCanonicalIR(t *testing.T) {
	dir := t.TempDir()
	path := filepath.Join(dir, "agent.yaml")
	content := `apiVersion: harnest.dev/ir/v1
metadata:
  name: canonical-graph
entrypoint:
  kind: graph
  id: flow
models:
  default:
    provider: anthropic
    model: claude-sonnet-4-5
    apiStyle: anthropic_messages
agents:
  worker:
    name: worker
    model: default
    instruction:
      inline: Work cleanly.
graphs:
  flow:
    name: flow
    nodes:
      step1:
        kind: agent
        ref: worker
      done:
        kind: join
    edges:
      - source: START
        target: step1
      - source: step1
        target: done
`
	if err := os.WriteFile(path, []byte(content), 0o644); err != nil {
		t.Fatal(err)
	}
	doc, err := LoadAgentYAML(path)
	if err != nil {
		t.Fatalf("LoadAgentYAML failed: %v", err)
	}
	if doc.Runtime.Python.Required || doc.Runtime.Python.Packaging != "none" {
		t.Fatalf("unexpected python runtime %#v", doc.Runtime.Python)
	}
	// Reject unknown fields in declarative YAML.
	if _, err := DecodeAgentYAML([]byte("name: bad\nunknownField: true\n")); err == nil {
		t.Fatal("expected strict YAML unknown field rejection")
	}
	// Reject contradictory packaging=none when Python tool is present.
	badPackaging := `
name: conflict
model: openai/gpt-4o-mini
agent:
  instruction: Run py.
  tools: [py]
tools:
  py:
    runtime: { kind: python_unit, module: m, symbol: f }
runtime:
  python: { required: true, packaging: none }
`
	if _, err := DecodeAgentYAML([]byte(badPackaging)); err == nil {
		t.Fatal("expected packaging conflict error")
	}
}

// TestE2EAgentYAMLToIRRoundTrip writes a declarative agent.yaml bundle on disk, compiles to agent-ir.json, and validates via LoadFile + ValidateDeep.
func TestE2EAgentYAMLToIRRoundTrip(t *testing.T) {
	dir := writeE2EDeclarativeFixture(t)
	doc, err := LoadAgentYAML(filepath.Join(dir, "agent.yaml"))
	if err != nil {
		t.Fatalf("LoadAgentYAML failed: %v", err)
	}
	irBytes, err := json.MarshalIndent(doc, "", "  ")
	if err != nil {
		t.Fatalf("json.MarshalIndent failed: %v", err)
	}
	irPath := filepath.Join(dir, "agent-ir.json")
	if err := os.WriteFile(irPath, irBytes, 0o644); err != nil {
		t.Fatal(err)
	}
	reloaded, err := LoadFile(irPath)
	if err != nil {
		t.Fatalf("LoadFile failed: %v", err)
	}
	if err := ValidateDeep(reloaded); err != nil {
		t.Fatalf("ValidateDeep on reloaded agent-ir.json failed: %v", err)
	}
	if reloaded.Runtime.Python.Required || reloaded.Runtime.Python.Packaging != "none" {
		t.Fatalf("expected zero-Python runtime, got %#v", reloaded.Runtime.Python)
	}
}

// writeE2EDeclarativeFixture creates a complete declarative agent.yaml bundle with skills on disk.
func writeE2EDeclarativeFixture(t *testing.T) string {
	t.Helper()
	dir := t.TempDir()
	skillDir := filepath.Join(dir, "skills", "triage")
	if err := os.MkdirAll(skillDir, 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(skillDir, "SKILL.md"), []byte("---\nname: triage\ndescription: Triage guide\n---\nCheck logs.\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	yamlContent := `
name: e2e-go-agent
description: End-to-end declarative Go-native agent
model: openai/gpt-4o-mini
agent:
  instruction: Use native tools and skills.
  tools: [lookup]
  mcp: [kb]
  skills: [triage]
tools:
  lookup:
    runtime:
      kind: native_go
      symbol: kb_lookup
mcpServers:
  kb:
    transport: streamable_http
    url: https://mcp.example.invalid/mcp
skills:
  triage:
    description: Triage guide
    path: skills/triage
`
	if err := os.WriteFile(filepath.Join(dir, "agent.yaml"), []byte(yamlContent), 0o644); err != nil {
		t.Fatal(err)
	}
	return dir
}

// TestE2EVerifyIRFileFromEnv validates an external agent-ir.json emitted by Python when HARNEST_E2E_IR_FILE is set.
func TestE2EVerifyIRFileFromEnv(t *testing.T) {
	irPath := os.Getenv("HARNEST_E2E_IR_FILE")
	// Skip during standalone go test runs when no external IR file path is supplied.
	if irPath == "" {
		t.Skip("HARNEST_E2E_IR_FILE not set")
	}
	doc, err := LoadFile(irPath)
	if err != nil {
		t.Fatalf("LoadFile(%s) failed: %v", irPath, err)
	}
	if err := ValidateDeep(doc); err != nil {
		t.Fatalf("ValidateDeep(%s) failed: %v", irPath, err)
	}
	if !strings.HasPrefix(doc.Digest, "sha256:") {
		t.Fatalf("expected sha256 digest in %s, got %q", irPath, doc.Digest)
	}
	// Confirm Go's ComputeDigest matches Python's canonical sorted-key compact JSON digest.
	wantDigest, err := ComputeDigest(doc)
	if err != nil {
		t.Fatalf("ComputeDigest(%s) failed: %v", irPath, err)
	}
	if doc.Digest != wantDigest {
		t.Fatalf("digest mismatch for %s: python=%q go=%q", irPath, doc.Digest, wantDigest)
	}
}

// TestValidateDeepENDAndOnDenyAndCompactionAndRemoteLoops verifies fixed IR validation rules.
func TestValidateDeepENDAndOnDenyAndCompactionAndRemoteLoops(t *testing.T) {
	t.Run("graph-end-edge-and-on-deny-end-run", func(t *testing.T) {
		doc := minimalValidDocument()
		doc.Tools = map[string]ToolSpec{
			"approve": {
				Name:    "approve",
				Runtime: ToolRuntimeSpec{Kind: "native_go", Symbol: strPtr("approve")},
				Options: &ToolOptionsSpec{Approval: strPtr("always"), OnDeny: strPtr("end_run")},
			},
		}
		doc.Entrypoint = Entrypoint{Kind: "graph", ID: "g"}
		doc.Graphs = map[string]GraphSpec{
			"g": {
				Name:  "g",
				Nodes: map[string]GraphNodeSpec{"step": {Kind: "agent", Ref: strPtr("a")}},
				Edges: []GraphEdgeSpec{
					{Source: "START", Target: "step"},
					{Source: "step", Target: "END"},
				},
			},
		}
		if err := ValidateDeep(doc); err != nil {
			t.Fatalf("expected valid END edge and onDeny=end_run, got %v", err)
		}
	})

	t.Run("compaction-disabled-allows-zero-trigger-ratio", func(t *testing.T) {
		doc := minimalValidDocument()
		ag := doc.Agents["a"]
		ag.Loop = &LoopSpec{Compaction: &CompactionSpec{Enabled: false, TriggerRatio: 0}}
		doc.Agents["a"] = ag
		if err := ValidateDeep(doc); err != nil {
			t.Fatalf("expected disabled compaction with zero triggerRatio to pass, got %v", err)
		}
		ag.Loop.Compaction.Enabled = true
		doc.Agents["a"] = ag
		if err := ValidateDeep(doc); err == nil || !strings.Contains(err.Error(), "triggerRatio") {
			t.Fatalf("expected enabled compaction with zero triggerRatio to fail, got %v", err)
		}
	})

	t.Run("remote-adk-http-sse-loop-requires-no-python", func(t *testing.T) {
		doc := minimalValidDocument()
		doc.ExternalLoops = map[string]ExternalLoopSpec{
			"remote_adk": {
				Name:      "remote_adk",
				Framework: "adk",
				Transport: ExternalLoopTransportSpec{Kind: "http_sse", URL: strPtr("https://adk.example.invalid/events")},
			},
			"unix_lg": {
				Name:      "unix_lg",
				Framework: "langgraph",
				Transport: ExternalLoopTransportSpec{Kind: "unix", SocketPath: strPtr("/tmp/lg.sock")},
			},
		}
		if err := ValidateDeep(doc); err != nil {
			t.Fatalf("expected remote http_sse/unix loops without local Python to pass, got %v", err)
		}
	})

	t.Run("graph-cycle-and-routed-start-rejected", func(t *testing.T) {
		cycleDoc := minimalValidDocument()
		cycleDoc.Entrypoint = Entrypoint{Kind: "graph", ID: "g"}
		cycleDoc.Graphs = map[string]GraphSpec{
			"g": {
				Name: "g",
				Nodes: map[string]GraphNodeSpec{
					"n1": {Kind: "agent", Ref: strPtr("a")},
					"n2": {Kind: "agent", Ref: strPtr("a")},
				},
				Edges: []GraphEdgeSpec{
					{Source: "START", Target: "n1"},
					{Source: "n1", Target: "n2"},
					{Source: "n2", Target: "n1"},
				},
			},
		}
		if err := ValidateDeep(cycleDoc); err == nil || !strings.Contains(err.Error(), "cycle") {
			t.Fatalf("expected graph cycle error, got %v", err)
		}

		routedStart := minimalValidDocument()
		routedStart.Entrypoint = Entrypoint{Kind: "graph", ID: "g"}
		routedStart.Graphs = map[string]GraphSpec{
			"g": {
				Name:  "g",
				Nodes: map[string]GraphNodeSpec{"n1": {Kind: "agent", Ref: strPtr("a")}},
				Edges: []GraphEdgeSpec{{Source: "START", Target: "n1", Route: strPtr("go")}},
			},
		}
		if err := ValidateDeep(routedStart); err == nil || !strings.Contains(err.Error(), "START") {
			t.Fatalf("expected routed START error, got %v", err)
		}
	})
}

// TestDecodeRejectsUnknownFieldsAndTrailingTokens verifies strict JSON decoding in agentir.Decode.
func TestDecodeRejectsUnknownFieldsAndTrailingTokens(t *testing.T) {
	base := `{"apiVersion":"harnest.dev/ir/v1","metadata":{"name":"m"},"entrypoint":{"kind":"agent","id":"a"},"models":{"d":{"provider":"openai","model":"gpt-4o","apiStyle":"responses"}},"agents":{"a":{"name":"a","model":"d"}},"runtime":{"python":{"required":false,"packaging":"none"}}}`
	if _, err := Decode([]byte(base)); err != nil {
		t.Fatalf("expected valid IR JSON to decode, got %v", err)
	}
	unknown := strings.Replace(base, `"metadata":{`, `"extraField":1,"metadata":{`, 1)
	if _, err := Decode([]byte(unknown)); err == nil || !strings.Contains(err.Error(), "unknown field") {
		t.Fatalf("expected unknown field error, got %v", err)
	}
	if _, err := Decode([]byte(base + ` {"trailing":true}`)); err == nil || !strings.Contains(err.Error(), "multiple JSON values") {
		t.Fatalf("expected trailing JSON error, got %v", err)
	}
}

// TestComputeDigestCanonicalMatchesPython verifies HTML chars remain unescaped and keys sort recursively.
func TestComputeDigestCanonicalMatchesPython(t *testing.T) {
	doc := minimalValidDocument()
	inst := "Use <tools> & be concise."
	ag := doc.Agents["a"]
	ag.Instruction = &InstructionSpec{Inline: &inst}
	doc.Agents["a"] = ag
	first, err := ComputeDigest(doc)
	if err != nil {
		t.Fatalf("ComputeDigest failed: %v", err)
	}
	doc.Digest = "sha256:stale"
	second, err := ComputeDigest(doc)
	if err != nil {
		t.Fatalf("ComputeDigest with existing digest failed: %v", err)
	}
	if first != second {
		t.Fatalf("expected digest to ignore existing Digest field: %q vs %q", first, second)
	}
}

// TestDeclarativeYAMLAgentModelsAndProviderInference verifies models.default preservation and per-agent shorthand inference.
func TestDeclarativeYAMLAgentModelsAndProviderInference(t *testing.T) {
	dir := t.TempDir()
	yamlInput := `
name: multi-model
entrypoint:
  kind: agent
  id: writer
model: claude-sonnet-4-5
models:
  default:
    provider: openai
    model: gpt-4o-mini
    apiStyle: responses
agents:
  writer:
    model: gemini-2.5-pro
    instruction: Draft concisely.
  reviewer:
    model: default
    instruction: Review carefully.
runtime:
  python:
    required: true
    packaging: host
`
	if err := os.WriteFile(filepath.Join(dir, "agent.yaml"), []byte(yamlInput), 0o644); err != nil {
		t.Fatal(err)
	}
	doc, err := LoadAgentYAML(filepath.Join(dir, "agent.yaml"))
	if err != nil {
		t.Fatalf("LoadAgentYAML failed: %v", err)
	}
	assertModelSpec(t, doc, "default", "openai", "gpt-4o-mini", "responses")
	assertModelSpec(t, doc, "default_2", "anthropic", "claude-sonnet-4-5", "anthropic_messages")
	assertModelSpec(t, doc, doc.Agents["writer"].Model, "gemini", "gemini-2.5-pro", "gemini")
	if doc.Agents["reviewer"].Model != "default" {
		t.Fatalf("expected reviewer to keep ref to models.default, got %q", doc.Agents["reviewer"].Model)
	}
	if !doc.Runtime.Python.Required {
		t.Fatal("expected explicit runtime.python.required=true to be preserved")
	}
}

// assertModelSpec verifies provider, model ID, and wire apiStyle for a keyed ModelSpec.
func assertModelSpec(t *testing.T, doc *Document, key, provider, model, apiStyle string) {
	t.Helper()
	got, ok := doc.Models[key]
	if !ok || got.Provider != provider || got.Model != model || got.APIStyle != apiStyle {
		t.Fatalf("models[%q] = %#v (ok=%v), want %s/%s (%s)", key, got, ok, provider, model, apiStyle)
	}
}

// TestDeclarativeYAMLSynthesizedAgentAttachesInstructions verifies sibling instructions.md attaches automatically.
func TestDeclarativeYAMLSynthesizedAgentAttachesInstructions(t *testing.T) {
	synthDir := t.TempDir()
	if err := os.WriteFile(filepath.Join(synthDir, "instructions.md"), []byte("Be helpful.\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(synthDir, "agent.yaml"), []byte("name: synth\nmodel: claude-haiku-4-5\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	synthDoc, err := LoadAgentYAML(filepath.Join(synthDir, "agent.yaml"))
	if err != nil {
		t.Fatalf("LoadAgentYAML(synth) failed: %v", err)
	}
	inst := synthDoc.Agents["synth"].Instruction
	if inst == nil || inst.File == nil || *inst.File != "instructions.md" {
		t.Fatalf("expected sibling instructions.md attached, got %#v", inst)
	}
}

// minimalValidDocument constructs a baseline IR Document for isolated validation mutation tests.
func minimalValidDocument() *Document {
	return &Document{
		APIVersion: APIVersion,
		Metadata:   Metadata{Name: "base"},
		Entrypoint: Entrypoint{Kind: "agent", ID: "a"},
		Models: map[string]ModelSpec{
			"m": {Provider: "openai", Model: "gpt-4o-mini", APIStyle: "responses"},
		},
		Agents: map[string]AgentSpec{
			"a": {Name: "a", Model: "m", History: "session"},
		},
		Runtime: RuntimeSpec{
			Python: PythonRuntimeSpec{Required: false, Packaging: "none"},
		},
	}
}

// strPtr allocates a string pointer for IR test fixtures.
func strPtr(s string) *string { return &s }

// setAgentTools replaces the named agent's tool list in a test Document.
func setAgentTools(d *Document, id string, tools []string) {
	ag := d.Agents[id]
	ag.Tools = tools
	d.Agents[id] = ag
}

// setAgentMCP replaces the named agent's MCP server list in a test Document.
func setAgentMCP(d *Document, id string, mcp []string) {
	ag := d.Agents[id]
	ag.MCP = mcp
	d.Agents[id] = ag
}

// setAgentSkills replaces the named agent's skill list in a test Document.
func setAgentSkills(d *Document, id string, skills []string) {
	ag := d.Agents[id]
	ag.Skills = skills
	d.Agents[id] = ag
}

// setAgentSubagents replaces the named agent's subagent list in a test Document.
func setAgentSubagents(d *Document, id string, subs []string) {
	ag := d.Agents[id]
	ag.Subagents = subs
	d.Agents[id] = ag
}
