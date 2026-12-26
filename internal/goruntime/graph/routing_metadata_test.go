// Package graph tests typed conditional routes, unit-node streaming message separation, and GraphContext metadata.
package graph

import (
	"context"
	"encoding/json"
	"testing"

	"harnest.dev/harnest/internal/agentir"
	"harnest.dev/harnest/internal/goruntime/contract"
)

// decodeEdgeJSON decodes a typed GraphEdgeSpec via JSON so RouteValue is populated identically to compiled IR.
func decodeEdgeJSON(t *testing.T, raw string) agentir.GraphEdgeSpec {
	t.Helper()
	var edge agentir.GraphEdgeSpec
	if err := json.Unmarshal([]byte(raw), &edge); err != nil {
		t.Fatalf("unmarshal edge %s: %v", raw, err)
	}
	return edge
}

// TestTypedConditionalRoutes verifies bool, int, and tuple/slice route matching via GraphEdgeSpec.MatchRoute.
func TestTypedConditionalRoutes(t *testing.T) {
	tests := []struct {
		name      string
		edgeJSON  string
		routeVal  any
		wantNode  string
		skipNodes []string
	}{
		{
			name:      "bool route",
			edgeJSON:  `{"source":"decide","target":"ok_bool","route":true}`,
			routeVal:  true,
			wantNode:  "ok_bool",
			skipNodes: []string{"ok_int", "ok_tuple"},
		},
		{
			name:      "int route",
			edgeJSON:  `{"source":"decide","target":"ok_int","route":2}`,
			routeVal:  2,
			wantNode:  "ok_int",
			skipNodes: []string{"ok_bool", "ok_tuple"},
		},
		{
			name:      "tuple route",
			edgeJSON:  `{"source":"decide","target":"ok_tuple","route":["tier",3]}`,
			routeVal:  []any{"tier", 3},
			wantNode:  "ok_tuple",
			skipNodes: []string{"ok_bool", "ok_int"},
		},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			runTypedRouteCase(t, tc.routeVal, tc.wantNode, tc.skipNodes)
		})
	}
}

// runTypedRouteCase executes a single routing graph asserting only the matching typed branch runs.
func runTypedRouteCase(t *testing.T, routeVal any, wantNode string, skipNodes []string) {
	t.Helper()
	var visited []string
	nodes := map[string]contract.Runnable{
		"decide": &stubRunnable{runFn: func(_ context.Context, _ contract.RunRequest, _ contract.EmitFunc) (contract.RunResult, error) {
			return contract.RunResult{Status: contract.StatusDone, StateDelta: map[string]any{"route": routeVal}}, nil
		}},
	}
	for _, target := range append([]string{wantNode}, skipNodes...) {
		id := target
		nodes[id] = &stubRunnable{runFn: func(_ context.Context, _ contract.RunRequest, _ contract.EmitFunc) (contract.RunResult, error) {
			visited = append(visited, id)
			return contract.RunResult{Status: contract.StatusDone, Text: id}, nil
		}}
	}
	eng, err := NewEngine(Config{
		Spec: agentir.GraphSpec{
			Name: "typed_routes",
			Nodes: map[string]agentir.GraphNodeSpec{
				"decide":   {Kind: "unit"},
				"ok_bool":  {Kind: "unit"},
				"ok_int":   {Kind: "unit"},
				"ok_tuple": {Kind: "unit"},
			},
			Edges: []agentir.GraphEdgeSpec{
				{Source: "START", Target: "decide"},
				decodeEdgeJSON(t, `{"source":"decide","target":"ok_bool","route":true}`),
				decodeEdgeJSON(t, `{"source":"decide","target":"ok_int","route":2}`),
				decodeEdgeJSON(t, `{"source":"decide","target":"ok_tuple","route":["tier",3]}`),
			},
		},
		Nodes: nodes,
	})
	if err != nil {
		t.Fatalf("NewEngine: %v", err)
	}
	res, err := eng.Run(context.Background(), contract.RunRequest{RunID: "tr1"}, nil)
	if err != nil || res.Status != contract.StatusDone || res.Text != wantNode || len(visited) != 1 || visited[0] != wantNode {
		t.Fatalf("expected only %q executed, got res=%+v visited=%v err=%v", wantNode, res, visited, err)
	}
}

// TestUnitNodeMessageDeltaAndGraphContext verifies streaming message separation and GraphContext metadata propagation.
func TestUnitNodeMessageDeltaAndGraphContext(t *testing.T) {
	var deltas []string
	var sawMeta map[string]any
	eng, err := NewEngine(Config{
		Spec: agentir.GraphSpec{
			Name: "ctx_dag",
			Nodes: map[string]agentir.GraphNodeSpec{
				"first":  {Kind: "unit"},
				"second": {Kind: "unit"},
			},
			Edges: []agentir.GraphEdgeSpec{
				{Source: "START", Target: "first"},
				{Source: "first", Target: "second"},
			},
		},
		Nodes: map[string]contract.Runnable{
			"first": &stubRunnable{runFn: func(_ context.Context, _ contract.RunRequest, emit contract.EmitFunc) (contract.RunResult, error) {
				emit(contract.StreamEvent{Type: "event.message", Data: map[string]any{"message": "chunk-1"}})
				return contract.RunResult{
					Status: contract.StatusDone,
					Output: map[string]any{"event": map[string]any{"message": "chunk-2"}, "output": map[string]any{"score": 9}},
				}, nil
			}},
			"second": &stubRunnable{runFn: func(_ context.Context, req contract.RunRequest, _ contract.EmitFunc) (contract.RunResult, error) {
				sawMeta = req.Metadata
				return contract.RunResult{Status: contract.StatusDone, Text: "done-final", Output: req.Input}, nil
			}},
		},
	})
	if err != nil {
		t.Fatalf("NewEngine: %v", err)
	}
	res, err := eng.Run(context.Background(), contract.RunRequest{RunID: "u1", State: map[string]any{"k": "v"}}, func(ev contract.StreamEvent) {
		if ev.Type == "text.delta" {
			if txt, ok := ev.Data["text"].(string); ok {
				deltas = append(deltas, txt)
			}
		}
	})
	assertUnitDeltaAndMeta(t, res, err, deltas, sawMeta)
}

// assertUnitDeltaAndMeta verifies text.delta emission, intact final node output, and GraphContext metadata keys.
func assertUnitDeltaAndMeta(t *testing.T, res contract.RunResult, err error, deltas []string, sawMeta map[string]any) {
	t.Helper()
	if err != nil || res.Status != contract.StatusDone {
		t.Fatalf("Run failed: res=%+v err=%v", res, err)
	}
	if len(deltas) != 2 || deltas[0] != "chunk-1" || deltas[1] != "chunk-2" {
		t.Fatalf("expected streaming deltas [chunk-1 chunk-2], got %v", deltas)
	}
	assertFinalOutputAndMeta(t, res, sawMeta)
}

// assertFinalOutputAndMeta verifies final node output preservation and GraphContext metadata fields.
func assertFinalOutputAndMeta(t *testing.T, res contract.RunResult, sawMeta map[string]any) {
	t.Helper()
	outMap, _ := res.Output.(map[string]any)
	if outMap["score"] != 9 || res.Text != "done-final" {
		t.Fatalf("expected final output score=9 and text=done-final, got %+v text=%q", res.Output, res.Text)
	}
	upstream, _ := sawMeta["upstream_outputs"].(map[string]any)
	if sawMeta["graph_name"] != "ctx_dag" || sawMeta["node_id"] != "second" || upstream["first"] == nil {
		t.Fatalf("unexpected GraphContext metadata: %+v", sawMeta)
	}
}
