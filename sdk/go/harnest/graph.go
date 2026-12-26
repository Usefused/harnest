// Deterministic directed workflow graph definitions (Agent, Tool unit, and Join nodes) for Harnest by Fused.
package harnest

import (
	"bytes"
	"encoding/json"
	"fmt"
	"strings"
)

// Reserved graph boundary node names for entry and terminal transitions.
const (
	START = "START"
	END   = "END"
)

// JoinNodeDef marks a synchronization barrier node that waits for all incoming graph branches.
type JoinNodeDef struct{}

// JoinNode returns a synchronization barrier node marker for GraphConfig.Nodes.
func JoinNode() JoinNodeDef {
	return JoinNodeDef{}
}

// GraphContext exposes read-only workflow execution metadata passed into graph nodes or evaluators.
type GraphContext struct {
	GraphName    string         `json:"graph_name,omitempty"`
	NodeID       string         `json:"node_id,omitempty"`
	InvocationID string         `json:"invocation_id,omitempty"`
	SessionID    string         `json:"session_id,omitempty"`
	Step         int            `json:"step,omitempty"`
	State        map[string]any `json:"state,omitempty"`
	Metadata     map[string]any `json:"metadata,omitempty"`
	Principal    AuthPrincipal  `json:"principal,omitempty"`
}

// Clone returns a defensive copy of GraphContext so callers cannot mutate shared snapshot maps.
func (g GraphContext) Clone() GraphContext {
	cp := g
	cp.State = cloneAnyMap(g.State)
	cp.Metadata = cloneAnyMap(g.Metadata)
	cp.Principal = AuthPrincipal{
		UserID:      g.Principal.UserID,
		Claims:      cloneAnyMap(g.Principal.Claims),
		Credentials: cloneStringMap(g.Principal.Credentials),
	}
	return cp
}

// GraphEdge represents a directed transition between two graph node IDs with an optional typed route guard.
type GraphEdge struct {
	Source     string `json:"source"`
	Target     string `json:"target"`
	Route      string `json:"route,omitempty"`
	RouteValue any    `json:"-"`
}

// MarshalJSON preserves string Route values and emits typed bool, numeric, or slice RouteValue verbatim.
func (e GraphEdge) MarshalJSON() ([]byte, error) {
	// Emit the typed route value directly when authored via EdgeWithRoute.
	if e.RouteValue != nil {
		return json.Marshal(struct {
			Source string `json:"source"`
			Target string `json:"target"`
			Route  any    `json:"route,omitempty"`
		}{Source: e.Source, Target: e.Target, Route: e.RouteValue})
	}
	return json.Marshal(struct {
		Source string `json:"source"`
		Target string `json:"target"`
		Route  string `json:"route,omitempty"`
	}{Source: e.Source, Target: e.Target, Route: e.Route})
}

// UnmarshalJSON decodes GraphEdge accepting string, bool, numeric, or array route guards.
func (e *GraphEdge) UnmarshalJSON(data []byte) error {
	var raw struct {
		Source string          `json:"source"`
		Target string          `json:"target"`
		Route  json.RawMessage `json:"route,omitempty"`
	}
	// Reject malformed JSON edge payloads early.
	if err := json.Unmarshal(data, &raw); err != nil {
		return fmt.Errorf("harnest: decode graph edge: %w", err)
	}
	e.Source = raw.Source
	e.Target = raw.Target
	e.Route = ""
	e.RouteValue = nil
	trimmed := bytes.TrimSpace(raw.Route)
	// Leave route unset when omitted or explicitly null.
	if len(trimmed) == 0 || bytes.Equal(trimmed, []byte("null")) {
		return nil
	}
	var val any
	// Decode arbitrary JSON route literal (string, bool, number, or array).
	if err := json.Unmarshal(trimmed, &val); err != nil {
		return fmt.Errorf("harnest: decode graph edge route: %w", err)
	}
	assignGraphEdgeRoute(e, val)
	return nil
}

// Edge builds a directed GraphEdge from source to target, optionally guarded by a string route label.
func Edge(source, target string, route ...string) GraphEdge {
	edge := GraphEdge{
		Source: strings.TrimSpace(source),
		Target: strings.TrimSpace(target),
	}
	// Attach optional conditional route label when supplied by caller.
	if len(route) > 0 && strings.TrimSpace(route[0]) != "" {
		r := strings.TrimSpace(route[0])
		edge.Route = r
		edge.RouteValue = r
	}
	return edge
}

// EdgeWithRoute builds a directed GraphEdge guarded by a string, bool, int, or slice route value.
func EdgeWithRoute(from, to string, route any) GraphEdge {
	edge := GraphEdge{
		Source: strings.TrimSpace(from),
		Target: strings.TrimSpace(to),
	}
	// Leave route empty when caller passes nil for an unconditional transition.
	if route == nil {
		return edge
	}
	assignGraphEdgeRoute(&edge, route)
	return edge
}

// assignGraphEdgeRoute stores both the canonical string representation and the preserved typed route value.
func assignGraphEdgeRoute(edge *GraphEdge, route any) {
	// Keep Route and RouteValue aligned for string labels.
	if s, ok := route.(string); ok {
		trimmed := strings.TrimSpace(s)
		// Treat whitespace-only route labels as unconditional.
		if trimmed == "" {
			return
		}
		edge.Route = trimmed
		edge.RouteValue = trimmed
		return
	}
	edge.RouteValue = route
	// Encode slice routes as compact JSON arrays to match agentir formatting.
	if _, isSlice := route.([]any); isSlice {
		if encoded, err := json.Marshal(route); err == nil {
			edge.Route = string(encoded)
			return
		}
	}
	edge.Route = fmt.Sprint(route)
}

// GraphConfig declares a deterministic workflow graph's nodes, edges, concurrency, and output schema.
type GraphConfig struct {
	Name           string
	Description    string
	MaxConcurrency int
	// Nodes holds agents, tools and joins. A text names an agent outside this file, such as one in subagents/.
	Nodes        map[string]any
	Edges        []GraphEdge
	OutputSchema map[string]any
}

// Graph represents a deterministic workflow graph runnable as a root entrypoint.
type Graph struct {
	cfg GraphConfig
}

// NewGraph constructs a Graph from cfg with defensive copies of Nodes and Edges.
func NewGraph(cfg GraphConfig) *Graph {
	normalized := cfg
	normalized.Name = strings.TrimSpace(cfg.Name)
	// Clone Nodes map so caller mutations after NewGraph do not alter the compiled graph.
	if cfg.Nodes != nil {
		normalized.Nodes = make(map[string]any, len(cfg.Nodes))
		for k, v := range cfg.Nodes {
			normalized.Nodes[strings.TrimSpace(k)] = v
		}
	}
	// Clone Edges slice for immutability.
	if cfg.Edges != nil {
		normalized.Edges = append([]GraphEdge(nil), cfg.Edges...)
	}
	return &Graph{cfg: normalized}
}

// Name returns the graph's authored identifier.
func (g *Graph) Name() string {
	// Guard against nil receivers.
	if g == nil {
		return ""
	}
	return g.cfg.Name
}

// Config returns the graph's normalized configuration.
func (g *Graph) Config() GraphConfig {
	// Guard against nil receivers.
	if g == nil {
		return GraphConfig{}
	}
	return g.cfg
}
