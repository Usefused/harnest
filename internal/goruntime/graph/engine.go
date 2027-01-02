// Package graph implements a deterministic DAG execution engine implementing contract.Runnable.
package graph

import (
	"context"
	"encoding/json"
	"fmt"
	"sort"
	"strings"
	"sync"
	"time"

	"harnest.dev/harnest/internal/agentir"
	"harnest.dev/harnest/internal/goruntime/contract"
)

// Config configures a compiled DAG Engine from an IR GraphSpec and resolved node Runnables.
type Config struct {
	BindCronSession bool
	Spec            agentir.GraphSpec
	Nodes           map[string]contract.Runnable
	Store           contract.SessionStore
}

// Engine executes a deterministic directed acyclic graph of agents, units, external loops, and join barriers.
type Engine struct {
	bindCronSession bool
	units           unitSessions
	spec            agentir.GraphSpec
	nodes           map[string]contract.Runnable
	store           contract.SessionStore
	edgesOut        map[string][]agentir.GraphEdgeSpec
	edgesIn         map[string][]string
	ancestors       map[string]map[string]struct{}
}

// pendingNodeSuspend stores one suspended child node waiting to be resumed in a parallel wave.
type pendingNodeSuspend struct {
	NodeID       string               `json:"node_id"`
	ChildSuspend contract.SuspendInfo `json:"child_suspend"`
}

// graphCheckpoint captures active DAG execution state across one or more child suspensions.
type graphCheckpoint struct {
	SessionCreatedAt time.Time            `json:"session_created_at,omitzero"`
	RunID            string               `json:"run_id"`
	SessionID        string               `json:"session_id"`
	UserID           string               `json:"user_id,omitempty"`
	SuspendedNode    string               `json:"suspended_node"`
	ChildSuspend     contract.SuspendInfo `json:"child_suspend"`
	PendingSuspended []pendingNodeSuspend `json:"pending_suspended,omitempty"`
	State            map[string]any       `json:"state"`
	StateDelta       map[string]any       `json:"state_delta"`
	NodeOutputs      map[string]any       `json:"node_outputs,omitempty"`
	LastText         string               `json:"last_text,omitempty"`
	LastOutput       any                  `json:"last_output,omitempty"`
	QueuedTargets    []string             `json:"queued_targets,omitempty"`
	WaitingJoins     []string             `json:"waiting_joins,omitempty"`
	OriginalInput    any                  `json:"original_input,omitempty"`
	RemainingMaxStep int                  `json:"remaining_max_step,omitempty"`
}

// nodeOutcome records the result of running or resuming a single graph node.
type nodeOutcome struct {
	NodeID string
	Result contract.RunResult
	Err    error
}

// NewEngine validates the DAG topology and constructs an executable graph Engine.
func NewEngine(cfg Config) (*Engine, error) {
	if err := validateGraph(cfg.Spec, cfg.Nodes); err != nil {
		return nil, err
	}
	edgesOut := buildAdjacency(cfg.Spec.Edges)
	edgesIn := buildIncoming(cfg.Spec.Edges)
	ancestors := computeAncestors(cfg.Spec.Nodes, edgesOut)
	return &Engine{
		bindCronSession: cfg.BindCronSession,
		spec:            cfg.Spec,
		nodes:           cfg.Nodes,
		store:           cfg.Store,
		edgesOut:        edgesOut,
		edgesIn:         edgesIn,
		ancestors:       ancestors,
	}, nil
}

// Run executes the graph starting from START edges through join barriers and routed edges.
func (e *Engine) Run(ctx context.Context, req contract.RunRequest, emit contract.EmitFunc) (contract.RunResult, error) {
	startTargets := e.routedTargets("START", "")
	if len(startTargets) == 0 {
		return contract.RunResult{
			Status:       contract.StatusFailed,
			ErrorCode:    "graph_empty",
			ErrorMessage: fmt.Sprintf("graph %q has no edges from START", e.spec.Name),
		}, nil
	}
	base, err := contract.LoadRunSession(ctx, e.store, req, e.bindCronSession)
	// Never expose saved state to another principal or execute after a failed owner reservation.
	if err != nil || (base != nil && base.UserID != req.Principal.UserID) {
		return contract.RunResult{Status: contract.StatusFailed, ErrorCode: "session_load_failed", ErrorMessage: "graph session unavailable"}, err
	}
	initialState := loadInitialState(base, req.State)
	st := &execState{
		base:          base,
		runID:         req.RunID,
		sessionID:     req.SessionID,
		principal:     req.Principal,
		state:         initialState,
		stateDelta:    map[string]any{},
		nodeOutputs:   map[string]any{},
		originalInput: req.Input,
		lastOutput:    req.Input,
		queued:        toSet(startTargets),
		waitingJoins:  make(map[string]struct{}),
		emit:          emit,
	}
	return e.runSupersteps(ctx, st)
}

// loadInitialState merges persisted session state beneath caller-supplied RunRequest.State.
func loadInitialState(rec *contract.SessionRecord, reqState map[string]any) map[string]any {
	merged := map[string]any{}
	// Use the same snapshot for state and job ownership.
	if rec != nil {
		for k, v := range rec.State {
			merged[k] = v
		}
	}
	// Overlay request-scoped state values on top of persisted state.
	for k, v := range reqState {
		merged[k] = v
	}
	return merged
}

// Resume restores a suspended graph checkpoint, resumes the suspended child Runnable, and continues the DAG.
func (e *Engine) Resume(ctx context.Context, req contract.ResumeRequest, emit contract.EmitFunc) (contract.RunResult, error) {
	cp, err := e.loadCheckpoint(ctx, req)
	if err != nil {
		return contract.RunResult{Status: contract.StatusFailed, ErrorCode: "resume_invalid", ErrorMessage: err.Error()}, err
	}
	st := restoreExecState(cp, req, emit)
	// A continuation must still belong to the original principal and a live session.
	if err := e.resumeSession(ctx, st, cp); err != nil {
		return contract.RunResult{Status: contract.StatusFailed, ErrorCode: "resume_invalid", ErrorMessage: err.Error()}, err
	}
	childRunnable, err := e.resolveNodeRunnable(cp.SuspendedNode)
	// Retire a checkpoint whose child is no longer deployed.
	if err != nil {
		_ = e.saveCheckpoint(ctx, st, nil)
		return contract.RunResult{Status: contract.StatusFailed, ErrorCode: "resume_invalid", ErrorMessage: err.Error(), StateDelta: st.stateDelta}, err
	}
	childReq := contract.ResumeRequest{
		RunID:          st.runID,
		SessionID:      childSessionID(st.sessionID, cp.SuspendedNode),
		ContinuationID: cp.ChildSuspend.ContinuationID,
		Reason:         req.Reason,
		State:          cp.ChildSuspend.State,
		Payload:        req.Payload,
		Principal:      st.principal,
	}
	res, err := e.resumeNode(ctx, st, cp.SuspendedNode, childRunnable, childReq)
	// Preserve the node error if cleanup races deletion.
	if err != nil {
		_ = e.saveCheckpoint(ctx, st, nil)
		return contract.RunResult{Status: contract.StatusFailed, ErrorCode: "node_failed", ErrorMessage: err.Error(), StateDelta: st.stateDelta}, err
	}
	if res.Status == contract.StatusSuspended && res.Suspend != nil {
		return e.suspendGraph(ctx, st, cp.SuspendedNode, *res.Suspend, cp.PendingSuspended)
	}
	// A failed node cannot be resumed again from its old checkpoint.
	if res.Status == contract.StatusFailed {
		_ = e.saveCheckpoint(ctx, st, nil)
		if len(res.StateDelta) == 0 {
			res.StateDelta = st.stateDelta
		}
		return res, nil
	}
	e.applyCompletedNode(st, cp.SuspendedNode, res)
	// Resume remaining suspended sibling nodes from the same parallel batch before advancing downstream joins.
	if len(cp.PendingSuspended) > 0 {
		next := cp.PendingSuspended[0]
		return e.suspendGraph(ctx, st, next.NodeID, next.ChildSuspend, cp.PendingSuspended[1:])
	}
	return e.runSupersteps(ctx, st)
}

// childSessionID derives an isolated per-node session ID so parallel nodes never collide on checkpoints.
func childSessionID(parentSessionID, nodeID string) string {
	// Preserve empty session ID for stateless invocations.
	if parentSessionID == "" {
		return ""
	}
	return fmt.Sprintf("%s::node:%s", parentSessionID, nodeID)
}

// execState tracks active frontier queues and accumulated state during a graph run.
type execState struct {
	base          *contract.SessionRecord
	runID         string
	sessionID     string
	principal     contract.Principal
	state         map[string]any
	stateDelta    map[string]any
	nodeOutputs   map[string]any
	lastText      string
	lastOutput    any
	originalInput any
	queued        map[string]struct{}
	waitingJoins  map[string]struct{}
	emit          contract.EmitFunc
}

// runSupersteps executes ready nodes wave-by-wave until completion, failure, or child suspension.
func (e *Engine) runSupersteps(ctx context.Context, st *execState) (contract.RunResult, error) {
	for {
		if err := ctx.Err(); err != nil {
			return contract.RunResult{Status: contract.StatusFailed, ErrorCode: "cancelled", ErrorMessage: err.Error()}, err
		}
		batch := e.selectReadyBatch(st)
		// Exit loop once both ready queue and join barriers are drained.
		if len(batch) == 0 {
			return e.finishGraph(ctx, st)
		}
		outcomes := e.executeBatch(ctx, st, batch)
		if stopped, res, err := e.processBatchOutcomes(ctx, st, outcomes); stopped {
			return res, err
		}
	}
}

// selectReadyBatch returns sorted ready non-join nodes, or unblocked join nodes once ancestors finish.
func (e *Engine) selectReadyBatch(st *execState) []string {
	var nonJoins []string
	for id := range st.queued {
		if e.isJoinNode(id) {
			st.waitingJoins[id] = struct{}{}
			continue
		}
		nonJoins = append(nonJoins, id)
	}
	for id := range nonJoinsSet(nonJoins) {
		delete(st.queued, id)
	}
	if len(nonJoins) > 0 {
		sort.Strings(nonJoins)
		return nonJoins
	}
	// Promote waiting join nodes whose ancestors are no longer queued or waiting.
	var readyJoins []string
	for joinID := range st.waitingJoins {
		if !e.hasPendingAncestor(joinID, st.queued, st.waitingJoins) {
			readyJoins = append(readyJoins, joinID)
		}
	}
	for _, id := range readyJoins {
		delete(st.waitingJoins, id)
		delete(st.queued, id)
	}
	sort.Strings(readyJoins)
	return readyJoins
}

// executeBatch runs a sorted node slice in parallel bounded by spec.MaxConcurrency.
func (e *Engine) executeBatch(ctx context.Context, st *execState, batch []string) []nodeOutcome {
	limit := e.effectiveConcurrency()
	sem := make(chan struct{}, limit)
	outcomes := make([]nodeOutcome, len(batch))
	var wg sync.WaitGroup
	for i, nodeID := range batch {
		wg.Add(1)
		go func(idx int, id string) {
			defer wg.Done()
			sem <- struct{}{}
			defer func() { <-sem }()
			outcomes[idx] = e.runSingleNode(ctx, st, id)
		}(i, nodeID)
	}
	wg.Wait()
	return outcomes
}

// runSingleNode executes either a built-in join pass-through or a bound node Runnable.
func (e *Engine) runSingleNode(ctx context.Context, st *execState, nodeID string) nodeOutcome {
	emitGraphEvent(st.emit, "graph.node.started", map[string]any{"node": nodeID})
	// Join nodes act as deterministic convergence barriers collecting incoming branch outputs by node name.
	if e.isJoinNode(nodeID) {
		joined := e.collectJoinOutputs(st, nodeID)
		emitGraphEvent(st.emit, "graph.node.completed", map[string]any{"node": nodeID, "kind": "join"})
		return nodeOutcome{
			NodeID: nodeID,
			Result: contract.RunResult{
				Status: contract.StatusDone,
				Text:   st.lastText,
				Output: joined,
			},
		}
	}
	runnable, err := e.resolveNodeRunnable(nodeID)
	if err != nil {
		return nodeOutcome{NodeID: nodeID, Err: err}
	}
	inputVal := st.lastOutput
	if inputVal == nil {
		inputVal = st.originalInput
	}
	spec := e.spec.Nodes[nodeID]
	meta := map[string]any{
		"graph_name":       e.spec.Name,
		"node_id":          nodeID,
		"node_kind":        spec.Kind,
		"state":            cloneMap(st.state),
		"upstream_outputs": cloneMap(st.nodeOutputs),
	}
	nodeEmit := st.emit
	// Supply structured state/input/event envelope metadata and message-to-delta emission for unit nodes.
	if spec.Kind == "unit" {
		meta["input"] = inputVal
		meta["event"] = map[string]any{"type": "graph.node.run", "node": nodeID, "run_id": st.runID}
		nodeEmit = wrapUnitEmitter(st.emit, nodeID)
	}
	req := contract.RunRequest{
		RunID:     fmt.Sprintf("%s_%s", st.runID, nodeID),
		SessionID: childSessionID(st.sessionID, nodeID),
		Input:     inputVal,
		State:     cloneMap(st.state),
		Metadata:  meta,
		Principal: st.principal,
	}
	// Scope scheduling callbacks to the current unit invocation.
	defer e.bindUnit(st, nodeID, req.SessionID, req.RunID)()
	res, err := runnable.Run(ctx, req, nodeEmit)
	// Only completed invocations produce a terminal node event.
	if err == nil {
		emitGraphEvent(st.emit, "graph.node.completed", map[string]any{"node": nodeID, "status": res.Status})
	}
	return nodeOutcome{NodeID: nodeID, Result: res, Err: err}
}

// processBatchOutcomes deterministically merges completed node outputs and retains all suspended siblings.
func (e *Engine) processBatchOutcomes(ctx context.Context, st *execState, outcomes []nodeOutcome) (bool, contract.RunResult, error) {
	var suspended []pendingNodeSuspend
	for i := range outcomes {
		out := outcomes[i]
		if out.Err != nil {
			return true, contract.RunResult{
				Status:       contract.StatusFailed,
				ErrorCode:    "node_failed",
				ErrorMessage: fmt.Sprintf("node %q failed: %v", out.NodeID, out.Err),
				StateDelta:   st.stateDelta,
			}, out.Err
		}
		if out.Result.Status == contract.StatusFailed {
			return true, out.Result, nil
		}
		// Retain every suspended node from this parallel wave so none are silently dropped.
		if out.Result.Status == contract.StatusSuspended && out.Result.Suspend != nil {
			suspended = append(suspended, pendingNodeSuspend{
				NodeID:       out.NodeID,
				ChildSuspend: *out.Result.Suspend,
			})
			continue
		}
		e.applyCompletedNode(st, out.NodeID, out.Result)
	}
	if len(suspended) > 0 {
		res, err := e.suspendGraph(ctx, st, suspended[0].NodeID, suspended[0].ChildSuspend, suspended[1:])
		return true, res, err
	}
	return false, contract.RunResult{}, nil
}

// applyCompletedNode merges a node's StateDelta (and unit output state_delta) in deterministic order and enqueues routed targets.
func (e *Engine) applyCompletedNode(st *execState, nodeID string, res contract.RunResult) {
	// Merge explicit StateDelta first, then any structured state_delta returned inside a unit Output envelope.
	for k, v := range res.StateDelta {
		st.state[k] = v
		st.stateDelta[k] = v
	}
	finalOut, finalText := unwrapUnitEnvelope(st.emit, nodeID, res.Output, res.Text)
	if outMap, ok := res.Output.(map[string]any); ok {
		if nestedDelta, ok := outMap["state_delta"].(map[string]any); ok {
			for k, v := range nestedDelta {
				st.state[k] = v
				st.stateDelta[k] = v
			}
		}
	}
	// Update lastText only when the node produced explicit final text rather than a streaming message chunk.
	if finalText != "" {
		st.lastText = finalText
	}
	if finalOut != nil {
		st.lastOutput = finalOut
	} else if finalText != "" {
		st.lastOutput = finalText
	}
	// Record each completed node's final output so downstream Join nodes build a branch-keyed result map.
	st.nodeOutputs[nodeID] = nodeResultValueWithFinal(finalOut, finalText, res.StateDelta)
	routeVal := extractRouteValue(res)
	for _, target := range e.routedTargets(nodeID, routeVal) {
		st.queued[target] = struct{}{}
	}
}

// unwrapUnitEnvelope emits text.delta for streaming "message" / "event.message" fields without overwriting final output/text.
func unwrapUnitEnvelope(emit contract.EmitFunc, nodeID string, out any, text string) (any, string) {
	outMap, ok := out.(map[string]any)
	// Pass non-map outputs straight through unchanged.
	if !ok {
		return out, text
	}
	msg := extractEnvelopeMessage(outMap)
	if msg != "" {
		emitGraphEvent(emit, "text.delta", map[string]any{"text": msg, "node": nodeID})
	}
	finalOut := out
	// Prefer explicit envelope "output" when separate from a streaming message field.
	if v, hasOut := outMap["output"]; hasOut && v != nil {
		finalOut = v
	}
	finalText := text
	// Preserve explicit envelope "text" as final text when present.
	if t, ok := outMap["text"].(string); ok && t != "" {
		finalText = t
		// Avoid leaking the raw envelope map into lastOutput when only "text" carries the final value.
		if _, hasOut := outMap["output"]; !hasOut && msg != "" {
			finalOut = nil
		}
	}
	return finalOut, finalText
}

// extractEnvelopeMessage reads streaming text from "message" or nested "event.message" inside a unit envelope.
func extractEnvelopeMessage(outMap map[string]any) string {
	if msg, ok := outMap["message"].(string); ok && msg != "" {
		return msg
	}
	if evMap, ok := outMap["event"].(map[string]any); ok {
		if msg, ok := evMap["message"].(string); ok && msg != "" {
			return msg
		}
	}
	return ""
}

// wrapUnitEmitter converts streamed unit "message" / "event.message" events into canonical text.delta events.
func wrapUnitEmitter(emit contract.EmitFunc, nodeID string) contract.EmitFunc {
	// Skip wrapping when no emitter callback was supplied.
	if emit == nil {
		return nil
	}
	return func(ev contract.StreamEvent) {
		if ev.Type == "message" || ev.Type == "event.message" {
			if msg := extractEnvelopeMessage(ev.Data); msg != "" {
				emit(contract.StreamEvent{Type: "text.delta", Data: map[string]any{"text": msg, "node": nodeID}})
				return
			}
		}
		emit(ev)
	}
}

// suspendGraph saves a graph-level checkpoint wrapping the active suspended child and any pending sibling suspensions.
func (e *Engine) suspendGraph(ctx context.Context, st *execState, nodeID string, child contract.SuspendInfo, pending []pendingNodeSuspend) (contract.RunResult, error) {
	cp := graphCheckpoint{
		RunID:            st.runID,
		SessionID:        st.sessionID,
		UserID:           st.principal.UserID,
		SuspendedNode:    nodeID,
		ChildSuspend:     child,
		PendingSuspended: pending,
		State:            st.state,
		StateDelta:       st.stateDelta,
		NodeOutputs:      st.nodeOutputs,
		LastText:         st.lastText,
		LastOutput:       st.lastOutput,
		QueuedTargets:    sortedKeys(st.queued),
		WaitingJoins:     sortedKeys(st.waitingJoins),
		OriginalInput:    st.originalInput,
	}
	// Bind external continuation state to the same session lifetime as its jobs.
	if st.base != nil {
		cp.SessionCreatedAt = st.base.CreatedAt
	}
	raw, _ := json.Marshal(cp)
	var cpMap map[string]any
	_ = json.Unmarshal(raw, &cpMap)

	info := &contract.SuspendInfo{
		Reason:         child.Reason,
		ContinuationID: child.ContinuationID,
		Message:        child.Message,
		Payload:        child.Payload,
		State:          cpMap,
	}
	// Report stale or failed writes before advertising a resumable checkpoint.
	if err := e.saveCheckpoint(ctx, st, info); err != nil {
		return contract.RunResult{Status: contract.StatusFailed, ErrorCode: "session_save_failed", ErrorMessage: err.Error()}, err
	}
	return contract.RunResult{
		Status:     contract.StatusSuspended,
		StateDelta: st.stateDelta,
		Suspend:    info,
	}, nil
}

// finishGraph validates optional GraphSpec.OutputSchema, clears checkpoints, and returns the final RunResult.
func (e *Engine) finishGraph(ctx context.Context, st *execState) (contract.RunResult, error) {
	validatedOut, err := validateGraphOutput(e.spec.OutputSchema, st.lastOutput, st.lastText)
	// Surface a lost owner instead of reporting a successful commit.
	if saveErr := e.saveCheckpoint(ctx, st, nil); saveErr != nil {
		return contract.RunResult{Status: contract.StatusFailed, ErrorCode: "session_save_failed", ErrorMessage: saveErr.Error()}, saveErr
	}
	// Fail cleanly when final graph output violates the declared outputSchema.
	if err != nil {
		return contract.RunResult{
			Status:       contract.StatusFailed,
			ErrorCode:    "invalid_output",
			ErrorMessage: err.Error(),
			StateDelta:   st.stateDelta,
		}, nil
	}
	return contract.RunResult{
		Status:     contract.StatusDone,
		Text:       st.lastText,
		Output:     validatedOut,
		StateDelta: st.stateDelta,
	}, nil
}

// routedTargets returns sorted target node IDs reachable from source given typed routeVal.
func (e *Engine) routedTargets(source string, routeVal any) []string {
	var targets []string
	for _, edge := range e.edgesOut[source] {
		// Ignore explicit terminal marker END when concluding a branch.
		if edge.Target == "END" {
			continue
		}
		// Match typed routes (string, bool, numeric, slice/tuple) via EdgeSpec.MatchRoute.
		if edge.MatchRoute(routeVal) {
			targets = append(targets, edge.Target)
		}
	}
	sort.Strings(targets)
	return targets
}

// resolveNodeRunnable finds the bound Runnable for agent, unit, or remote_a2a nodes via ID or Ref.
func (e *Engine) resolveNodeRunnable(nodeID string) (contract.Runnable, error) {
	spec, ok := e.spec.Nodes[nodeID]
	if !ok {
		return nil, fmt.Errorf("unknown graph node %q", nodeID)
	}
	if r, ok := e.nodes[nodeID]; ok && r != nil {
		return r, nil
	}
	if spec.Ref != nil && *spec.Ref != "" {
		if r, ok := e.nodes[*spec.Ref]; ok && r != nil {
			return r, nil
		}
	}
	return nil, fmt.Errorf("graph node %q has no bound runnable", nodeID)
}

// isJoinNode reports whether nodeID is declared with kind "join".
func (e *Engine) isJoinNode(nodeID string) bool {
	spec, ok := e.spec.Nodes[nodeID]
	return ok && spec.Kind == "join"
}

// hasPendingAncestor reports whether any queued or waiting node is a strict ancestor of joinID.
func (e *Engine) hasPendingAncestor(joinID string, queued, waiting map[string]struct{}) bool {
	anc := e.ancestors[joinID]
	for q := range queued {
		if _, ok := anc[q]; ok {
			return true
		}
	}
	for w := range waiting {
		if w != joinID {
			if _, ok := anc[w]; ok {
				return true
			}
		}
	}
	return false
}

// effectiveConcurrency returns the bounded parallel execution width for a batch.
func (e *Engine) effectiveConcurrency() int {
	if e.spec.MaxConcurrency != nil && *e.spec.MaxConcurrency > 0 {
		return *e.spec.MaxConcurrency
	}
	return 4
}

// loadCheckpoint extracts graphCheckpoint from req.State or stored SessionRecord.Checkpoint.
func (e *Engine) loadCheckpoint(ctx context.Context, req contract.ResumeRequest) (graphCheckpoint, error) {
	stateMap := req.State
	if len(stateMap) == 0 && e.store != nil && req.SessionID != "" {
		rec, err := e.store.GetSession(ctx, req.SessionID)
		if err != nil {
			return graphCheckpoint{}, err
		}
		if rec != nil && rec.Checkpoint != nil {
			stateMap = rec.Checkpoint.State
		}
	}
	if len(stateMap) == 0 {
		return graphCheckpoint{}, fmt.Errorf("missing graph checkpoint for continuation %q", req.ContinuationID)
	}
	raw, err := json.Marshal(stateMap)
	if err != nil {
		return graphCheckpoint{}, err
	}
	var cp graphCheckpoint
	if err := json.Unmarshal(raw, &cp); err != nil {
		return graphCheckpoint{}, err
	}
	return cp, nil
}

// restoreExecState rebuilds execState from a decoded graphCheckpoint while preserving owner identity.
func restoreExecState(cp graphCheckpoint, req contract.ResumeRequest, emit contract.EmitFunc) *execState {
	principal := req.Principal
	principal.UserID = firstNonEmpty(req.Principal.UserID, cp.UserID)
	return &execState{
		runID:         firstNonEmpty(req.RunID, cp.RunID),
		sessionID:     firstNonEmpty(req.SessionID, cp.SessionID),
		principal:     principal,
		state:         cloneMap(cp.State),
		stateDelta:    cloneMap(cp.StateDelta),
		nodeOutputs:   cloneMap(cp.NodeOutputs),
		lastText:      cp.LastText,
		lastOutput:    cp.LastOutput,
		originalInput: cp.OriginalInput,
		queued:        toSet(cp.QueuedTargets),
		waitingJoins:  toSet(cp.WaitingJoins),
		emit:          emit,
	}
}

// validateGraph checks that edges reference valid nodes and contain no cycles.
func validateGraph(spec agentir.GraphSpec, nodes map[string]contract.Runnable) error {
	for id, node := range spec.Nodes {
		// Join barriers do not require an external Runnable binding.
		if node.Kind == "join" || hasNodeBinding(id, node, nodes) {
			continue
		}
		return fmt.Errorf("graph %q node %q missing runnable", spec.Name, id)
	}
	if err := validateEdges(spec); err != nil {
		return err
	}
	if hasCycle(spec.Nodes, spec.Edges) {
		return fmt.Errorf("graph %q contains a cycle", spec.Name)
	}
	return nil
}

// hasNodeBinding reports whether a non-join node resolves to a bound Runnable by ID or Ref.
func hasNodeBinding(id string, node agentir.GraphNodeSpec, nodes map[string]contract.Runnable) bool {
	if _, ok := nodes[id]; ok {
		return true
	}
	if node.Ref != nil {
		_, ok := nodes[*node.Ref]
		return ok
	}
	return false
}

// validateEdges verifies every edge source and target exists in the graph or is START/END.
func validateEdges(spec agentir.GraphSpec) error {
	for _, edge := range spec.Edges {
		if edge.Source != "START" {
			if _, ok := spec.Nodes[edge.Source]; !ok {
				return fmt.Errorf("graph %q edge source %q not found", spec.Name, edge.Source)
			}
		}
		if edge.Target != "END" {
			if _, ok := spec.Nodes[edge.Target]; !ok {
				return fmt.Errorf("graph %q edge target %q not found", spec.Name, edge.Target)
			}
		}
	}
	return nil
}

// hasCycle performs DFS three-color cycle detection over the graph edges.
func hasCycle(nodes map[string]agentir.GraphNodeSpec, edges []agentir.GraphEdgeSpec) bool {
	adj := buildAdjacency(edges)
	color := make(map[string]int, len(nodes))
	var visit func(string) bool
	visit = func(u string) bool {
		color[u] = 1
		for _, e := range adj[u] {
			if e.Target == "END" {
				continue
			}
			if color[e.Target] == 1 {
				return true
			}
			if color[e.Target] == 0 && visit(e.Target) {
				return true
			}
		}
		color[u] = 2
		return false
	}
	for id := range nodes {
		if color[id] == 0 && visit(id) {
			return true
		}
	}
	return false
}

// buildAdjacency groups outgoing edges by source node ID.
func buildAdjacency(edges []agentir.GraphEdgeSpec) map[string][]agentir.GraphEdgeSpec {
	out := make(map[string][]agentir.GraphEdgeSpec)
	for _, e := range edges {
		out[e.Source] = append(out[e.Source], e)
	}
	return out
}

// buildIncoming maps each target node ID to its sorted unique incoming source node names.
func buildIncoming(edges []agentir.GraphEdgeSpec) map[string][]string {
	sets := make(map[string]map[string]struct{})
	for _, e := range edges {
		// Ignore synthetic START/END markers when building branch result maps.
		if e.Source == "START" || e.Target == "END" {
			continue
		}
		if sets[e.Target] == nil {
			sets[e.Target] = make(map[string]struct{})
		}
		sets[e.Target][e.Source] = struct{}{}
	}
	in := make(map[string][]string, len(sets))
	for target, srcSet := range sets {
		in[target] = sortedKeys(srcSet)
	}
	return in
}

// collectJoinOutputs gathers results from all executed incoming branch nodes keyed by node name.
func (e *Engine) collectJoinOutputs(st *execState, joinID string) map[string]any {
	joined := make(map[string]any)
	for _, src := range e.edgesIn[joinID] {
		// Include only incoming branches that actually executed so skipped routes stay omitted.
		if val, ok := st.nodeOutputs[src]; ok {
			joined[src] = val
		}
	}
	return joined
}

// nodeResultValueWithFinal picks the canonical output payload stored for a completed graph node.
func nodeResultValueWithFinal(output any, text string, stateDelta map[string]any) any {
	// Prefer explicit structured Output when present.
	if output != nil {
		return output
	}
	// Fall back to assistant text when no structured Output was returned.
	if text != "" {
		return text
	}
	// Expose StateDelta for side-effect-only nodes that return neither Output nor Text.
	if len(stateDelta) > 0 {
		return cloneMap(stateDelta)
	}
	return nil
}

// computeAncestors precomputes transitive predecessor sets for every node in the DAG.
func computeAncestors(nodes map[string]agentir.GraphNodeSpec, edgesOut map[string][]agentir.GraphEdgeSpec) map[string]map[string]struct{} {
	anc := make(map[string]map[string]struct{}, len(nodes))
	for id := range nodes {
		anc[id] = make(map[string]struct{})
	}
	// BFS from each node to mark it as an ancestor of all reachable descendants.
	for start := range nodes {
		markReachableAncestors(start, edgesOut, anc)
	}
	return anc
}

// markReachableAncestors records start as an ancestor of every descendant reachable from start.
func markReachableAncestors(start string, edgesOut map[string][]agentir.GraphEdgeSpec, anc map[string]map[string]struct{}) {
	queue := []string{start}
	seen := map[string]struct{}{start: {}}
	for len(queue) > 0 {
		cur := queue[0]
		queue = queue[1:]
		for _, edge := range edgesOut[cur] {
			if edge.Target == "END" {
				continue
			}
			if _, ok := anc[edge.Target]; ok {
				anc[edge.Target][start] = struct{}{}
			}
			if _, visited := seen[edge.Target]; !visited {
				seen[edge.Target] = struct{}{}
				queue = append(queue, edge.Target)
			}
		}
	}
}

// extractRouteValue determines the typed route value (string, bool, number, or slice/tuple) produced by a completed node.
func extractRouteValue(res contract.RunResult) any {
	if r, ok := readRouteField(res.StateDelta); ok {
		return r
	}
	if m, ok := res.Output.(map[string]any); ok {
		if r, ok := readRouteField(m); ok {
			return r
		}
	}
	if r, ok := readRouteField(res.Metadata); ok {
		return r
	}
	return strings.TrimSpace(res.Text)
}

// readRouteField extracts a non-nil "route" entry, treating empty strings as unset.
func readRouteField(m map[string]any) (any, bool) {
	val, ok := m["route"]
	if !ok || val == nil {
		return nil, false
	}
	if s, isStr := val.(string); isStr && s == "" {
		return nil, false
	}
	return val, true
}

// emitGraphEvent forwards graph lifecycle events when emit is non-nil.
func emitGraphEvent(emit contract.EmitFunc, evType string, data map[string]any) {
	if emit != nil {
		emit(contract.StreamEvent{Type: evType, Data: data})
	}
}

// cloneMap shallow-copies a map into a fresh non-nil map.
func cloneMap(src map[string]any) map[string]any {
	out := make(map[string]any, len(src))
	for k, v := range src {
		out[k] = v
	}
	return out
}

// toSet builds a string lookup set.
func toSet(items []string) map[string]struct{} {
	s := make(map[string]struct{}, len(items))
	for _, item := range items {
		s[item] = struct{}{}
	}
	return s
}

// nonJoinsSet converts a slice of node IDs into a set for queue deletion.
func nonJoinsSet(items []string) map[string]struct{} {
	return toSet(items)
}

// sortedKeys extracts sorted map keys from a string set.
func sortedKeys(m map[string]struct{}) []string {
	keys := make([]string, 0, len(m))
	for k := range m {
		keys = append(keys, k)
	}
	sort.Strings(keys)
	return keys
}

// firstNonEmpty returns the first non-blank string.
func firstNonEmpty(a, b string) string {
	if a != "" {
		return a
	}
	return b
}
