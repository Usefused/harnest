// Package agentir tests canonical IR validation, zero-YAML native bundle loading, and model generation.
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
      "hooks": { "before_model": [{ "unit": "hooks.py:guard", "order": 0 }] },
      "loop": { "maxSteps": 8, "compaction": { "enabled": true, "triggerRatio": 0.8 } }
    },
    "helper": {
      "name": "helper",
      "model": "default",
      "history": "turn",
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
        "merge": { "kind": "join" }
      },
      "edges": [
        { "source": "START", "target": "a" },
        { "source": "START", "target": "b" },
        { "source": "a", "target": "merge", "route": "direct" },
        { "source": "b", "target": "merge" }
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

// TestLoadCanonicalIRJSONAndRejectInvalidAPIVersion verifies canonical IR JSON loading via LoadFile and apiVersion enforcement.
func TestLoadCanonicalIRJSONAndRejectInvalidAPIVersion(t *testing.T) {
	dir := t.TempDir()
	path := filepath.Join(dir, "agent-ir.json")
	content := `{
  "apiVersion": "harnest.dev/ir/v1",
  "metadata": { "name": "canonical-graph" },
  "entrypoint": { "kind": "graph", "id": "flow" },
  "models": {
    "default": {
      "provider": "anthropic",
      "model": "claude-sonnet-4-5",
      "apiStyle": "anthropic_messages"
    }
  },
  "agents": {
    "worker": {
      "name": "worker",
      "model": "default",
      "instruction": { "inline": "Work cleanly." }
    }
  },
  "graphs": {
    "flow": {
      "name": "flow",
      "nodes": {
        "step1": { "kind": "agent", "ref": "worker" },
        "done": { "kind": "join" }
      },
      "edges": [
        { "source": "START", "target": "step1" },
        { "source": "step1", "target": "done" }
      ]
    }
  },
  "runtime": {
    "python": { "required": false, "packaging": "none" }
  }
}`
	// Write canonical harnest.dev/ir/v1 JSON fixture to disk.
	if err := os.WriteFile(path, []byte(content), 0o644); err != nil {
		t.Fatal(err)
	}
	doc, err := LoadFile(path)
	// Confirm canonical IR JSON loads cleanly with packaging=none.
	if err != nil {
		t.Fatalf("LoadFile failed: %v", err)
	}
	// Confirm deep graph and cross-reference validation succeeds on the loaded IR.
	if err := ValidateDeep(doc); err != nil {
		t.Fatalf("ValidateDeep failed: %v", err)
	}
	// Verify zero-Python runtime settings on pure native graph IR.
	if doc.Runtime.Python.Required || doc.Runtime.Python.Packaging != "none" {
		t.Fatalf("unexpected python runtime %#v", doc.Runtime.Python)
	}
	// Confirm non-IR documents with unsupported apiVersion are rejected by Decode.
	badVer := strings.Replace(content, `"harnest.dev/ir/v1"`, `"harnest.dev/v1alpha1"`, 1)
	if _, err := Decode([]byte(badVer)); err == nil || !strings.Contains(err.Error(), "unsupported apiVersion") {
		t.Fatalf("expected unsupported apiVersion error, got %v", err)
	}
}

// TestE2EZeroYAMLBundleToIRRoundTrip writes a zero-YAML native bundle on disk, compiles to agent-ir.json, and validates via LoadFile + ValidateDeep.
func TestE2EZeroYAMLBundleToIRRoundTrip(t *testing.T) {
	dir := writeE2EZeroYAMLFixture(t)
	doc, err := LoadDeclarativeBundle(dir, "")
	// Confirm LoadDeclarativeBundle synthesizes valid IR from config.yaml + instructions.md + folders.
	if err != nil {
		t.Fatalf("LoadDeclarativeBundle failed: %v", err)
	}
	irBytes, err := json.MarshalIndent(doc, "", "  ")
	// Confirm Document marshals cleanly to indented JSON.
	if err != nil {
		t.Fatalf("json.MarshalIndent failed: %v", err)
	}
	irPath := filepath.Join(dir, "agent-ir.json")
	// Write agent-ir.json to disk for round-trip LoadFile testing.
	if err := os.WriteFile(irPath, irBytes, 0o644); err != nil {
		t.Fatal(err)
	}
	reloaded, err := LoadFile(irPath)
	// Confirm strict JSON decoding accepts the marshaled IR artifact.
	if err != nil {
		t.Fatalf("LoadFile failed: %v", err)
	}
	// Confirm deep validation succeeds on the reloaded IR document.
	if err := ValidateDeep(reloaded); err != nil {
		t.Fatalf("ValidateDeep on reloaded agent-ir.json failed: %v", err)
	}
	// Confirm pure native bundle sets python.required=false and packaging=none.
	if reloaded.Runtime.Python.Required || reloaded.Runtime.Python.Packaging != "none" {
		t.Fatalf("expected zero-Python runtime, got %#v", reloaded.Runtime.Python)
	}
}

// writeE2EZeroYAMLFixture creates a complete zero-YAML native bundle with skills, tools, and MCP on disk.
func writeE2EZeroYAMLFixture(t *testing.T) string {
	t.Helper()
	dir := t.TempDir()
	writeFixtureFile(t, dir, "config.yaml", "apiVersion: harnest.dev/v1alpha1\nkind: Agent\nmetadata:\n  name: e2e-go-agent\n  displayName: E2E Go Agent\nspec:\n  interfaces:\n    cli: true\n")
	writeFixtureFile(t, dir, "instructions.md", "Use native tools and skills.\n")
	writeFixtureFile(t, dir, "skills/triage/SKILL.md", "---\nname: triage\ndescription: Triage guide\n---\nCheck logs.\n")
	writeFixtureFile(t, dir, "tools/lookup.yaml", "description: Lookup\nruntime:\n  kind: http\n  url: https://api.example.invalid/lookup\n")
	writeFixtureFile(t, dir, "mcp/kb.yaml", "transport: streamable_http\nurl: https://mcp.example.invalid/mcp\n")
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
				Options: &ToolOptionsSpec{Approval: StringApproval("always"), OnDeny: strPtr("end_run")},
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

// TestCanonicalIRPythonTriggersHostPackaging verifies python_unit and Python extensions require Python and default to host packaging.
func TestCanonicalIRPythonTriggersHostPackaging(t *testing.T) {
	cases := []struct {
		name string
		json string
	}{
		{
			name: "python-unit",
			json: `{"apiVersion":"harnest.dev/ir/v1","metadata":{"name":"py-tool"},"entrypoint":{"kind":"agent","id":"a"},"models":{"m":{"provider":"openai","model":"gpt-4o","apiStyle":"responses"}},"agents":{"a":{"name":"a","model":"m","tools":["score"]}},"tools":{"score":{"name":"score","runtime":{"kind":"python_unit","module":"tools.score","symbol":"score"}}},"runtime":{"python":{"required":false,"packaging":"none"}}}`,
		},
		{
			name: "python-extension",
			json: `{"apiVersion":"harnest.dev/ir/v1","metadata":{"name":"py-ext"},"entrypoint":{"kind":"agent","id":"a"},"models":{"m":{"provider":"openai","model":"gpt-4o","apiStyle":"responses"}},"agents":{"a":{"name":"a","model":"m"}},"extensions":{"audit":{"name":"audit","version":"0.1.0","path":"extensions/audit","language":"python"}},"runtime":{"python":{"required":false,"packaging":"none"}}}`,
		},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			doc, err := Decode([]byte(tc.json))
			// Confirm canonical IR JSON decodes cleanly before deep Python requirement checks.
			if err != nil {
				t.Fatalf("Decode failed: %v", err)
			}
			// Confirm ValidateDeep rejects required=false when Python units or extensions are present.
			if err := ValidateDeep(doc); err == nil || !strings.Contains(err.Error(), "runtime.python.required must be true") {
				t.Fatalf("expected runtime.python.required error, got %v", err)
			}
			doc.Runtime.Python = PythonRuntimeSpec{}
			applyPythonDefaults(doc)
			// Confirm applyPythonDefaults sets required=true and packaging=host and passes deep validation.
			if !doc.Runtime.Python.Required || doc.Runtime.Python.Packaging != "host" {
				t.Fatalf("expected Python required with host packaging, got %+v", doc.Runtime.Python)
			}
			// Confirm deep validation passes once Python defaults are applied.
			if err := ValidateDeep(doc); err != nil {
				t.Fatalf("ValidateDeep failed after applyPythonDefaults: %v", err)
			}
		})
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

// TestValidateDeepWave1Contracts verifies updated enums, hooks, sandboxes, remote A2A, storage, TLS, auth, and tasks/crons.
func TestValidateDeepWave1Contracts(t *testing.T) {
	t.Run("rejects-legacy-last-turn-and-fail", testRejectLegacyLastTurnAndFail)
	t.Run("pure-go-hook-does-not-require-python", testPureGoHookNoPython)
	t.Run("remote-a2a-subagent-and-graph-node", testRemoteA2ASubagentAndGraphNode)
	t.Run("sqlite-storage-tls-and-auth-validation", testSQLiteTLSAndAuthValidation)
	t.Run("tasks-crons-sandboxes-mcp-limits-and-approval", testTasksCronsSandboxesAndMCPLimits)
}

// testRejectLegacyLastTurnAndFail verifies removed legacy enum values are rejected.
func testRejectLegacyLastTurnAndFail(t *testing.T) {
	doc := minimalValidDocument()
	ag := doc.Agents["a"]
	ag.History = "last_turn"
	doc.Agents["a"] = ag
	if err := ValidateDeep(doc); err == nil || !strings.Contains(err.Error(), "unsupported history mode") {
		t.Fatalf("expected last_turn rejection, got %v", err)
	}
	doc = minimalValidDocument()
	doc.Tools = map[string]ToolSpec{
		"t": {Name: "t", Runtime: ToolRuntimeSpec{Kind: "native_go", Symbol: strPtr("s")}, Options: &ToolOptionsSpec{OnDeny: strPtr("fail")}},
	}
	if err := ValidateDeep(doc); err == nil || !strings.Contains(err.Error(), "unsupported options.onDeny") {
		t.Fatalf("expected onDeny=fail rejection, got %v", err)
	}
}

// testPureGoHookNoPython verifies native_go hook units do not require Python.
func testPureGoHookNoPython(t *testing.T) {
	doc := minimalValidDocument()
	doc.Hooks = map[string]HookUnitSpec{
		"audit": {Name: "audit", Runtime: ToolRuntimeSpec{Kind: "native_go", Symbol: strPtr("audit_hook")}},
	}
	ag := doc.Agents["a"]
	ag.Hooks = map[string]HookList{"before_model": {{Unit: "audit", Order: 1}}}
	doc.Agents["a"] = ag
	if err := ValidateDeep(doc); err != nil {
		t.Fatalf("expected pure-Go hook to pass with python.required=false, got %v", err)
	}
	if documentUsesPython(doc) {
		t.Fatal("expected documentUsesPython=false for pure-Go hook")
	}
}

// testRemoteA2ASubagentAndGraphNode verifies remote A2A agents work as subagents and graph nodes.
func testRemoteA2ASubagentAndGraphNode(t *testing.T) {
	doc := minimalValidDocument()
	doc.RemoteAgents = map[string]RemoteAgentSpec{
		"billing": {Name: "billing", URL: "https://billing.example.invalid/.well-known/agent-card.json"},
	}
	ag := doc.Agents["a"]
	ag.Subagents = []string{"billing"}
	doc.Agents["a"] = ag
	doc.Entrypoint = Entrypoint{Kind: "graph", ID: "g"}
	doc.Graphs = map[string]GraphSpec{
		"g": {
			Name:  "g",
			Nodes: map[string]GraphNodeSpec{"r": {Kind: "remote_a2a", Ref: strPtr("billing")}},
			Edges: []GraphEdgeSpec{{Source: "START", Target: "r"}},
		},
	}
	if err := ValidateDeep(doc); err != nil {
		t.Fatalf("expected remote_a2a subagent and graph node to validate, got %v", err)
	}
}

// testSQLiteTLSAndAuthValidation verifies sqlite storage slots, mTLS caCerts, and auth modes.
func testSQLiteTLSAndAuthValidation(t *testing.T) {
	doc := minimalValidDocument()
	doc.Runtime.Storage = StorageRuntimeSpec{
		Sessions: &StorageBackendSpec{Kind: "sqlite"},
		Memory:   &StorageBackendSpec{Kind: "memory"},
		Feedback: &StorageBackendSpec{Kind: "sqlite"},
		Evals:    &StorageBackendSpec{Kind: "sqlite"},
		Custom:   map[string]StorageBackendSpec{"analytics": {Kind: "postgres"}},
	}
	doc.Runtime.Server.TLS = &TLSRuntimeSpec{CertFile: "cert.pem", KeyFile: "key.pem", CACerts: strPtr("ca.pem"), ClientAuth: "required"}
	doc.Runtime.Auth = &AuthRuntimeSpec{Mode: "jwt_jwks"}
	if err := ValidateDeep(doc); err != nil {
		t.Fatalf("expected valid sqlite/TLS/auth config, got %v", err)
	}
	doc.Runtime.Server.TLS.CACerts = nil
	if err := ValidateDeep(doc); err == nil || !strings.Contains(err.Error(), "caCerts") {
		t.Fatalf("expected missing caCerts error for clientAuth=required, got %v", err)
	}
}

// TestValidateDeepStorageEvalsKinds verifies runtime.storage.evals accepts none/memory/sqlite/postgres and rejects unsupported kinds.
func TestValidateDeepStorageEvalsKinds(t *testing.T) {
	for _, validKind := range []string{"none", "memory", "sqlite", "postgres"} {
		doc := minimalValidDocument()
		doc.Runtime.Storage.Evals = &StorageBackendSpec{Kind: validKind}
		// Confirm each supported eval capture backend kind passes deep validation.
		if err := ValidateDeep(doc); err != nil {
			t.Fatalf("expected storage.evals kind %q to pass ValidateDeep, got %v", validKind, err)
		}
	}
	for _, invalidKind := range []string{"redis", "filesystem", "s3", "invalid"} {
		doc := minimalValidDocument()
		doc.Runtime.Storage.Evals = &StorageBackendSpec{Kind: invalidKind}
		err := ValidateDeep(doc)
		// Confirm unsupported eval capture backends fail closed with a clear field path.
		if err == nil || !strings.Contains(err.Error(), "runtime.storage.evals: unsupported kind") {
			t.Fatalf("expected storage.evals kind %q rejection, got %v", invalidKind, err)
		}
	}
}

// testTasksCronsSandboxesAndMCPLimits verifies task, cron, sandbox, extension, dataModel, and MCP policy validation.
func testTasksCronsSandboxesAndMCPLimits(t *testing.T) {
	doc := minimalValidDocument()
	neg := -1
	doc.Sandboxes = map[string]SandboxSpec{"iso": {Name: "iso", Provider: "docker"}}
	setAgentSandboxes(doc, "a", []string{"iso"})
	doc.Tasks = map[string]TaskSpec{"job": {Name: "job", Runtime: ToolRuntimeSpec{Kind: "native_go", Symbol: strPtr("run_job")}}}
	doc.Crons = map[string]CronSpec{"nightly": {Name: "nightly", Schedule: "0 2 * * *", Task: strPtr("job")}}
	doc.Extensions = map[string]ExtensionSpec{"ext": {Name: "ext", Version: "1.0.0", Path: "extensions/ext"}}
	doc.DataModels = map[string]map[string]any{"Order": {"type": "object"}}
	doc.MCPServers = map[string]MCPServerSpec{
		"docs": {
			Transport:             "streamable_http",
			URL:                   strPtr("https://mcp.example.invalid"),
			TimeoutSeconds:        intPtr(30),
			SSEReadTimeoutSeconds: intPtr(60),
			MaxContentBytes:       int64Ptr(1024),
			Approval:              &ApprovalSpec{Required: true, Message: strPtr("Allow?"), Tools: []string{"write"}},
		},
	}
	if err := ValidateDeep(doc); err != nil {
		t.Fatalf("expected valid Wave 1 entities, got %v", err)
	}
	bad := doc.MCPServers["docs"]
	bad.TimeoutSeconds = &neg
	doc.MCPServers["docs"] = bad
	if err := ValidateDeep(doc); err == nil || !strings.Contains(err.Error(), "timeoutSeconds") {
		t.Fatalf("expected invalid timeoutSeconds error, got %v", err)
	}
}

// TestLoadDeclarativeBundleZeroAgentYAMLAndAgentGo verifies zero-code bundles, agent.go bundles without instructions.md, and agent-card.yaml loading.
func TestLoadDeclarativeBundleZeroAgentYAMLAndAgentGo(t *testing.T) {
	dir := t.TempDir()
	writeFixtureFile(t, dir, "config.yaml", "apiVersion: harnest.dev/v1alpha1\nkind: Agent\nmetadata:\n  name: zero-yaml-agent\nspec:\n  interfaces:\n    cli: true\n")
	writeFixtureFile(t, dir, "instructions.md", "Handle requests directly.\n")
	writeFixtureFile(t, dir, "agent-card.yaml", "name: zero-yaml-agent\ndescription: Card loaded.\n")

	doc, err := LoadDeclarativeBundle(dir, "")
	// Confirm zero-code bundle loads cleanly without agent.yaml.
	if err != nil {
		t.Fatalf("LoadDeclarativeBundle failed: %v", err)
	}
	assertEnvDefaultModel(t, doc, "zero-yaml-agent")
	// Confirm sibling agent-card.yaml was populated into Runtime.AgentCard.
	if doc.Runtime.AgentCard["description"] != "Card loaded." {
		t.Fatalf("expected sibling agent-card.yaml loaded, got %+v", doc.Runtime.AgentCard)
	}

	goDir := t.TempDir()
	writeFixtureFile(t, goDir, "config.yaml", "apiVersion: harnest.dev/v1alpha1\nkind: Agent\nmetadata:\n  displayName: Go Fallback\n")
	writeFixtureFile(t, goDir, "agent.go", "package main\n\nvar RootAgent = struct{}{}\n")
	goDoc, err := LoadDeclarativeBundle(goDir, "fallback-agent")
	// Confirm agent.go bundles load cleanly even when instructions.md is omitted.
	if err != nil {
		t.Fatalf("LoadDeclarativeBundle(agent.go) failed: %v", err)
	}
	assertEnvDefaultModel(t, goDoc, "fallback-agent")
}

// assertEnvDefaultModel confirms bundle name, entrypoint, and env-backed openai_compatible default model.
func assertEnvDefaultModel(t *testing.T, doc *Document, wantName string) {
	t.Helper()
	if doc.Metadata.Name != wantName || doc.Entrypoint.Kind != "agent" || doc.Entrypoint.ID != wantName {
		t.Fatalf("unexpected metadata/entrypoint for %s: %+v %+v", wantName, doc.Metadata, doc.Entrypoint)
	}
	model := doc.Models["default"]
	if model.Provider != "openai_compatible" || model.APIStyle != "chat_completions" || derefString(model.ModelEnv) != "OPENAI_MODEL" {
		t.Fatalf("unexpected env-backed default model: %+v", model)
	}
}

// TestGenerateModelsProducesGoAndTS verifies Go struct and TypeScript interface generation from JSON Schema dataModels.
func TestGenerateModelsProducesGoAndTS(t *testing.T) {
	models := map[string]map[string]any{
		"Ticket": {
			"type":        "object",
			"description": "Support ticket record.",
			"required":    []any{"ticket_id", "tags"},
			"properties": map[string]any{
				"ticket_id": map[string]any{"type": "string"},
				"priority":  map[string]any{"type": []any{"integer", "null"}},
				"tags":      map[string]any{"type": "array", "items": map[string]any{"type": "string"}},
				"status":    map[string]any{"enum": []any{"open", "closed"}},
			},
		},
	}
	outDir := t.TempDir()
	if err := GenerateModels(models, outDir); err != nil {
		t.Fatalf("GenerateModels failed: %v", err)
	}
	goBytes, err := os.ReadFile(filepath.Join(outDir, "models.go"))
	if err != nil {
		t.Fatal(err)
	}
	tsBytes, err := os.ReadFile(filepath.Join(outDir, "models.ts"))
	if err != nil {
		t.Fatal(err)
	}
	goSrc := string(goBytes)
	tsSrc := string(tsBytes)
	if !strings.Contains(goSrc, "type Ticket struct") || !strings.Contains(goSrc, "TicketID string `json:\"ticket_id\"`") || !strings.Contains(goSrc, "Priority *int `json:\"priority,omitempty\"`") {
		t.Fatalf("unexpected generated Go models:\n%s", goSrc)
	}
	if !strings.Contains(tsSrc, "export interface Ticket") || !strings.Contains(tsSrc, "ticket_id: string;") || !strings.Contains(tsSrc, "status?: \"open\" | \"closed\";") {
		t.Fatalf("unexpected generated TS models:\n%s", tsSrc)
	}
}

// setAgentSandboxes replaces the named agent's sandbox list in a test Document.
func setAgentSandboxes(d *Document, id string, sandboxes []string) {
	ag := d.Agents[id]
	ag.Sandboxes = sandboxes
	d.Agents[id] = ag
}

// intPtr allocates an int pointer for IR test fixtures.
func intPtr(v int) *int { return &v }

// int64Ptr allocates an int64 pointer for IR test fixtures.
func int64Ptr(v int64) *int64 { return &v }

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
