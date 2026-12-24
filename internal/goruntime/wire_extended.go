// Package goruntime implements ExtendedUnitCallbacks on wiredCallbacks for Harnest by Fused unit runtimes.
package goruntime

import (
	"context"
	"fmt"
	"maps"
	"slices"
	"strings"

	"harnest.dev/harnest/internal/goruntime/assets"
	"harnest.dev/harnest/internal/goruntime/contract"
	"harnest.dev/harnest/internal/goruntime/skills"
	"harnest.dev/harnest/internal/goruntime/store"
	features "harnest.dev/harnest/internal/nativefeatures"
)

// Compile-time guarantee that wiredCallbacks implements ExtendedUnitCallbacks, SkillLearningCallbacks, and DecisionCallbacks.
var (
	_ contract.ExtendedUnitCallbacks  = (*wiredCallbacks)(nil)
	_ contract.SkillLearningCallbacks = (*wiredCallbacks)(nil)
	_ contract.DecisionCallbacks      = (*wiredCallbacks)(nil)
)

// assetStatProvider matches AssetStore implementations supporting metadata-only Stat lookups.
type assetStatProvider interface {
	Stat(ctx context.Context, assetID string) (*contract.AssetRecord, error)
}

// assetURLProvider matches AssetStore implementations supporting direct URL lookup.
type assetURLProvider interface {
	URL(ctx context.Context, assetID string, ttlSeconds ...int) (string, error)
}

// assetPlainURLProvider matches AssetStore implementations exposing URL(ctx, assetID).
type assetPlainURLProvider interface {
	URL(ctx context.Context, assetID string) (string, error)
}

// loadOrInitSession fetches sessionID or initializes an empty SessionRecord when none exists yet.
func (w *wiredCallbacks) loadOrInitSession(ctx context.Context, sessionID string) (*Runtime, *contract.SessionRecord, error) {
	rt, err := w.runtime()
	if err != nil {
		return nil, nil, err
	}
	if rt.Store == nil {
		return nil, nil, fmt.Errorf("session store unavailable")
	}
	rec, err := rt.Store.GetSession(ctx, sessionID)
	if err != nil {
		return nil, nil, err
	}
	if rec == nil {
		rec = &contract.SessionRecord{ID: sessionID, State: map[string]any{}, ServerState: map[string]any{}}
	}
	if rec.State == nil {
		rec.State = map[string]any{}
	}
	if rec.ServerState == nil {
		rec.ServerState = map[string]any{}
	}
	return rt, rec, nil
}

// isProtectedStateKey rejects client-facing mutations targeting the mandatory "_harnest" prefix.
func isProtectedStateKey(key string) bool {
	return strings.HasPrefix(key, store.MandatoryProtectedStatePrefix)
}

// isProtectedStateKeyForRuntime rejects "_harnest*" keys and any prefix configured in runtime.server.protectedStatePrefixes.
func isProtectedStateKeyForRuntime(rt *Runtime, key string) bool {
	// Always block the mandatory "_harnest*" prefix regardless of server configuration.
	if isProtectedStateKey(key) {
		return true
	}
	if rt == nil || rt.Document == nil {
		return false
	}
	trimmed := strings.TrimSpace(key)
	for _, prefix := range rt.Document.Runtime.Server.ProtectedStatePrefixes {
		norm := strings.TrimSpace(prefix)
		// Skip blank entries defensively so they cannot accidentally block every key.
		if norm == "" {
			continue
		}
		if strings.HasPrefix(key, norm) || strings.HasPrefix(trimmed, norm) {
			return true
		}
	}
	return false
}

// StateSet writes a single key to public session state while blocking reserved "_harnest" and configured protected prefixes.
func (w *wiredCallbacks) StateSet(ctx context.Context, sessionID, key string, value any) error {
	if ext, ok := w.custom.(contract.SessionStateCallbacks); ok {
		return ext.StateSet(ctx, sessionID, key, value)
	}
	rt, rec, err := w.loadOrInitSession(ctx, sessionID)
	if err != nil {
		return err
	}
	// Reject writes matching "_harnest*" or runtime.server.protectedStatePrefixes before mutating session state.
	if isProtectedStateKeyForRuntime(rt, key) {
		return fmt.Errorf("cannot mutate protected state key %q", key)
	}
	rec.State[key] = value
	return rt.Store.PutSession(ctx, rec)
}

// StateUpdate merges multiple public state entries while blocking reserved "_harnest" and configured protected prefixes.
func (w *wiredCallbacks) StateUpdate(ctx context.Context, sessionID string, updates map[string]any) error {
	if ext, ok := w.custom.(contract.SessionStateCallbacks); ok {
		return ext.StateUpdate(ctx, sessionID, updates)
	}
	rt, rec, err := w.loadOrInitSession(ctx, sessionID)
	if err != nil {
		return err
	}
	// Validate every key before applying any update so rejected batches never partially mutate state.
	for k := range updates {
		if isProtectedStateKeyForRuntime(rt, k) {
			return fmt.Errorf("cannot mutate protected state key %q", k)
		}
	}
	for k, v := range updates {
		rec.State[k] = v
	}
	return rt.Store.PutSession(ctx, rec)
}

// StateDelete removes a single key from public session state while blocking reserved "_harnest" and configured protected prefixes.
func (w *wiredCallbacks) StateDelete(ctx context.Context, sessionID, key string) error {
	if ext, ok := w.custom.(contract.SessionStateCallbacks); ok {
		return ext.StateDelete(ctx, sessionID, key)
	}
	rt, rec, err := w.loadOrInitSession(ctx, sessionID)
	if err != nil {
		return err
	}
	// Reject deletes matching "_harnest*" or runtime.server.protectedStatePrefixes before mutating session state.
	if isProtectedStateKeyForRuntime(rt, key) {
		return fmt.Errorf("cannot delete protected state key %q", key)
	}
	delete(rec.State, key)
	return rt.Store.PutSession(ctx, rec)
}

// ServerStateGet reads a single key from server-private session state.
func (w *wiredCallbacks) ServerStateGet(ctx context.Context, sessionID, key string) (any, bool, error) {
	if ext, ok := w.custom.(contract.SessionStateCallbacks); ok {
		return ext.ServerStateGet(ctx, sessionID, key)
	}
	_, rec, err := w.loadOrInitSession(ctx, sessionID)
	if err != nil {
		return nil, false, err
	}
	val, found := rec.ServerState[key]
	return val, found, nil
}

// ServerStateSet writes a single key into server-private session state.
func (w *wiredCallbacks) ServerStateSet(ctx context.Context, sessionID, key string, value any) error {
	if ext, ok := w.custom.(contract.SessionStateCallbacks); ok {
		return ext.ServerStateSet(ctx, sessionID, key, value)
	}
	rt, rec, err := w.loadOrInitSession(ctx, sessionID)
	if err != nil {
		return err
	}
	rec.ServerState[key] = value
	return rt.Store.PutSession(ctx, rec)
}

// ServerStateDelete removes a single key from server-private session state.
func (w *wiredCallbacks) ServerStateDelete(ctx context.Context, sessionID, key string) error {
	if ext, ok := w.custom.(contract.SessionStateCallbacks); ok {
		return ext.ServerStateDelete(ctx, sessionID, key)
	}
	rt, rec, err := w.loadOrInitSession(ctx, sessionID)
	if err != nil {
		return err
	}
	delete(rec.ServerState, key)
	return rt.Store.PutSession(ctx, rec)
}

// ServerStateSnapshot returns a shallow copy of server-private session state.
func (w *wiredCallbacks) ServerStateSnapshot(ctx context.Context, sessionID string) (map[string]any, error) {
	if ext, ok := w.custom.(contract.SessionStateCallbacks); ok {
		return ext.ServerStateSnapshot(ctx, sessionID)
	}
	_, rec, err := w.loadOrInitSession(ctx, sessionID)
	if err != nil {
		return nil, err
	}
	copied := copyAnyMap(rec.ServerState)
	if copied == nil {
		return map[string]any{}, nil
	}
	return copied, nil
}

// ClientToolRequest delegates client-hosted tool dispatch to the existing RequestClientTool callback.
func (w *wiredCallbacks) ClientToolRequest(ctx context.Context, req contract.ClientToolRequest) (contract.ToolCallResult, error) {
	if ext, ok := w.custom.(contract.ClientToolCallbacks); ok {
		return ext.ClientToolRequest(ctx, req)
	}
	return w.RequestClientTool(ctx, req)
}

// AssetStat returns metadata for assetID, preferring store Stat and falling back to Get without payload bytes.
func (w *wiredCallbacks) AssetStat(ctx context.Context, assetID string) (*contract.AssetRecord, error) {
	// A tool may inspect a temporary file without transferring the bytes to the worker.
	if rec := assets.ToolFile(ctx, assetID); rec != nil {
		rec.Data = nil
		return rec, nil
	}
	if ext, ok := w.custom.(contract.AssetCallbacks); ok {
		return ext.AssetStat(ctx, assetID)
	}
	rt, err := w.runtime()
	if err != nil {
		return nil, err
	}
	if rt.Assets == nil {
		return nil, fmt.Errorf("asset store unavailable")
	}
	if sp, ok := rt.Assets.(assetStatProvider); ok {
		return sp.Stat(ctx, assetID)
	}
	rec, err := rt.Assets.Get(ctx, assetID)
	if err != nil || rec == nil {
		return rec, err
	}
	cp := *rec
	cp.Data = nil
	return &cp, nil
}

// AssetDelete removes assetID from the runtime AssetStore.
func (w *wiredCallbacks) AssetDelete(ctx context.Context, assetID string) error {
	if ext, ok := w.custom.(contract.AssetCallbacks); ok {
		return ext.AssetDelete(ctx, assetID)
	}
	rt, err := w.runtime()
	if err != nil {
		return err
	}
	if rt.Assets == nil {
		return fmt.Errorf("asset store unavailable")
	}
	return rt.Assets.Delete(ctx, assetID)
}

// AssetURL resolves a download URL for assetID when supported by the backing AssetStore.
func (w *wiredCallbacks) AssetURL(ctx context.Context, assetID string, ttlSeconds int) (string, error) {
	if ext, ok := w.custom.(contract.AssetCallbacks); ok {
		return ext.AssetURL(ctx, assetID, ttlSeconds)
	}
	rt, err := w.runtime()
	if err != nil {
		return "", err
	}
	if rt.Assets == nil {
		return "", fmt.Errorf("asset store unavailable")
	}
	if up, ok := rt.Assets.(assetURLProvider); ok {
		return up.URL(ctx, assetID, ttlSeconds)
	}
	if up, ok := rt.Assets.(assetPlainURLProvider); ok {
		return up.URL(ctx, assetID)
	}
	return "", fmt.Errorf("asset store does not support URL lookup")
}

// MemorySearch returns every matching entry of LongTermMemory and the configured MemoryStore.
func (w *wiredCallbacks) MemorySearch(ctx context.Context, scope, prefix string, limit int) (map[string]any, error) {
	if ext, ok := w.custom.(contract.MemoryCallbacks); ok {
		return ext.MemorySearch(ctx, scope, prefix, limit)
	}
	rt, err := w.runtime()
	if err != nil {
		return nil, err
	}
	return rt.searchMemory(ctx, scope, prefix, limit)
}

// searchMemory reads the long-term view and adds entries that only a separate MemoryStore holds.
func (r *Runtime) searchMemory(ctx context.Context, scope, prefix string, limit int) (map[string]any, error) {
	// Fail clearly when a host disabled both stores.
	if r.Memory == nil && r.LongTermMemory == nil {
		return nil, fmt.Errorf("memory store unavailable")
	}
	if r.LongTermMemory == nil {
		return r.Memory.Search(ctx, scope, prefix, limit)
	}
	out, err := searchLongTermMemory(ctx, r.LongTermMemory, scope, prefix, limit)
	// The built-in long-term view already reads the configured store.
	if err != nil || r.Memory == nil || r.memoryIsShared() {
		return out, err
	}
	extra, err := r.Memory.Search(ctx, scope, prefix, limit)
	if err != nil {
		return nil, err
	}
	return mergeMemoryHits(out, extra, limit), nil
}

// memoryIsShared reports whether LongTermMemory writes through to the configured MemoryStore.
func (r *Runtime) memoryIsShared() bool {
	backed, ok := r.LongTermMemory.(*store.BackedLongTermStore)
	return ok && backed.Backs(r.Memory)
}

// mergeMemoryHits adds missing keys to primary and keeps the first limit keys in order.
func mergeMemoryHits(primary, extra map[string]any, limit int) map[string]any {
	for key, value := range extra {
		// The long-term store has the authoritative value for a shared key.
		if _, ok := primary[key]; !ok {
			primary[key] = value
		}
	}
	// A non-positive limit means no cap was requested.
	if limit <= 0 || len(primary) <= limit {
		return primary
	}
	keys := slices.Sorted(maps.Keys(primary))
	for _, key := range keys[limit:] {
		delete(primary, key)
	}
	return primary
}

// searchLongTermMemory executes a scoped search against FullMemoryStore and flattens records into a key-value map.
func searchLongTermMemory(ctx context.Context, ltm store.FullMemoryStore, scope, prefix string, limit int) (map[string]any, error) {
	page, err := ltm.Search(ctx, store.MemoryScope{Namespace: scope}, store.MemoryListOptions{Prefix: prefix, Limit: limit})
	if err != nil {
		return nil, err
	}
	out := make(map[string]any, len(page.Items))
	for _, item := range page.Items {
		out[item.Key] = item.Value
	}
	return out, nil
}

// MemoryStore persists a scoped memory entry in LongTermMemory and in any separate MemoryStore.
func (w *wiredCallbacks) MemoryStore(ctx context.Context, scope, key string, value any) error {
	if ext, ok := w.custom.(contract.MemoryCallbacks); ok {
		return ext.MemoryStore(ctx, scope, key, value)
	}
	rt, err := w.runtime()
	if err != nil {
		return err
	}
	if rt.Memory == nil && rt.LongTermMemory == nil {
		return fmt.Errorf("memory store unavailable")
	}
	// Long-term memory comes first because reads prefer it.
	if rt.LongTermMemory != nil {
		if _, err := rt.LongTermMemory.Put(ctx, store.MemoryRecord{
			Scope: store.MemoryScope{Namespace: scope},
			Key:   key,
			Value: value,
		}, nil); err != nil {
			return err
		}
	}
	// The built-in long-term view has already written the configured store.
	if rt.Memory != nil && !rt.memoryIsShared() {
		return rt.Memory.Put(ctx, scope, key, value)
	}
	return nil
}

// SkillLoad loads a skill document from the runtime skills.Loader.
func (w *wiredCallbacks) SkillLoad(ctx context.Context, id, version string) (contract.SkillDocument, error) {
	if ext, ok := w.custom.(contract.ResourceCallbacks); ok {
		return ext.SkillLoad(ctx, id, version)
	}
	// Short-circuit when skills are excluded by slim build tags so skills.Loader stays dead-code eliminated.
	if !features.Skills {
		return contract.SkillDocument{}, fmt.Errorf("skill loader unavailable")
	}
	rt, err := w.runtime()
	if err != nil {
		return contract.SkillDocument{}, err
	}
	if rt.Skills == nil {
		return contract.SkillDocument{}, fmt.Errorf("skill loader unavailable")
	}
	return rt.Skills.LoadSkill(ctx, id, version)
}

// SkillRecordOutcome records an explicit run outcome on the runtime SkillReview engine using the active turn tracker when present.
func (w *wiredCallbacks) SkillRecordOutcome(ctx context.Context, successful bool) error {
	if ext, ok := w.custom.(contract.SkillLearningCallbacks); ok {
		return ext.SkillRecordOutcome(ctx, successful)
	}
	// Guard on features.Skills so minimal slim binaries continue stripping the skills package.
	if !features.Skills {
		return fmt.Errorf("skill learning is not enabled")
	}
	rt, err := w.runtime()
	if err != nil {
		return err
	}
	subject := rt.defaultLearningSubject()
	rev, err := rt.requireSkillReview(subject)
	if err != nil {
		return err
	}
	agentName := firstNonEmptyStr(agentNameFromContext(ctx), rt.Document.Entrypoint.ID)
	invID, tools := contract.ActiveRunTrackerFromContext(ctx).Snapshot()
	// Generate a synthetic invocation ID when invoked directly outside a turn loop.
	if strings.TrimSpace(invID) == "" {
		invID = fmt.Sprintf("cb-outcome-%d", assetLeaseSeq.Add(1))
	}
	// Supply a non-empty fallback identifier so explicit unit-test outcomes are not dropped by isEligibleObservation.
	if len(tools) == 0 {
		tools = []string{agentName}
	}
	_, err = rev.RecordOutcome(ctx, skills.RunObservation{
		AgentName:    agentName,
		InvocationID: invID,
		Subject:      subject,
		Tools:        tools,
		Status:       string(contract.StatusDone),
	}, successful)
	return err
}

// SkillPropose submits a learned skill proposal to both LearningStore and SkillReview so Playground routes persist and surface it.
func (w *wiredCallbacks) SkillPropose(ctx context.Context, name, reason string) (bool, error) {
	if ext, ok := w.custom.(contract.SkillLearningCallbacks); ok {
		return ext.SkillPropose(ctx, name, reason)
	}
	// Guard on features.Skills so minimal slim binaries continue stripping the skills package.
	if !features.Skills {
		return false, fmt.Errorf("skill learning is not enabled")
	}
	rt, err := w.runtime()
	if err != nil {
		return false, err
	}
	subject := rt.defaultLearningSubject()
	rev, err := rt.requireSkillReview(subject)
	if err != nil {
		return false, err
	}
	agentName := firstNonEmptyStr(agentNameFromContext(ctx), rt.Document.Entrypoint.ID)
	invID, tools := contract.ActiveRunTrackerFromContext(ctx).Snapshot()
	// Ensure draft candidates satisfy SkillReview's non-empty tools invariant even outside a multi-tool turn.
	if len(tools) == 0 {
		tools = []string{agentName}
	}
	trimmedName := strings.TrimSpace(name)
	trimmedReason := strings.TrimSpace(reason)
	var evidence []string
	if strings.TrimSpace(invID) != "" {
		evidence = []string{strings.TrimSpace(invID)}
	}
	// Persist the draft candidate inside SkillReview FIRST so legacy LearningStore thresholds cannot block draft creation.
	if _, err := rev.ProposeDraft(ctx, skills.SkillCandidate{
		Name:         trimmedName,
		Tools:        tools,
		Evidence:     evidence,
		Nominated:    true,
		Instructions: trimmedReason,
	}); err != nil {
		return false, err
	}
	// Best-effort mirror into legacy LearningStore for in-memory listeners without failing when MinSuccessfulRuns is unmet.
	_, _ = rt.SkillLearning.Propose(skills.SkillProposal{
		Name:         trimmedName,
		Description:  trimmedReason,
		Scope:        rt.learningScope(),
		RunID:        invID,
		Outcome:      "proposed",
		SuccessCount: len(evidence),
	})
	return true, nil
}

// EvaluateDecision dispatches typed decision requests to Runtime.Decisions and emits gated decision_result events.
func (w *wiredCallbacks) EvaluateDecision(ctx context.Context, req contract.DecisionEvalRequest) (contract.DecisionEvalResult, error) {
	if ext, ok := w.custom.(contract.DecisionCallbacks); ok {
		return ext.EvaluateDecision(ctx, req)
	}
	rt, err := w.runtime()
	if err != nil {
		return contract.DecisionEvalResult{}, err
	}
	if rt.Decisions == nil {
		return contract.DecisionEvalResult{}, fmt.Errorf("decisions runtime unavailable")
	}
	kind := contract.DecisionKind(strings.ToLower(strings.TrimSpace(req.Kind)))
	var res contract.DecisionResult
	if name := strings.TrimSpace(req.Name); name != "" {
		res, err = rt.Decisions.Evaluate(ctx, name, req.Input)
	} else {
		if rt.DecisionProvider == nil {
			return contract.DecisionEvalResult{}, fmt.Errorf("decision provider unavailable")
		}
		res, err = rt.DecisionProvider.Decide(ctx, contract.DecisionRequest{
			Kind:   kind,
			Prompt: req.Instructions,
			Input:  req.Input,
		})
	}
	if err != nil {
		return contract.DecisionEvalResult{}, err
	}
	out := toDecisionEvalResult(kind, res)
	// Emit decision_result UI events only when OutputPolicy.DecisionResults explicitly allows them.
	if rt.outputPolicy != nil && rt.outputPolicy.DecisionResults {
		_ = emitUIToContextSink(ctx, map[string]any{
			"type":  "decision_result",
			"value": out,
		})
	}
	return out, nil
}

// toDecisionEvalResult converts a typed contract.DecisionResult into DecisionEvalResult.
func toDecisionEvalResult(kind contract.DecisionKind, res contract.DecisionResult) contract.DecisionEvalResult {
	var decision any
	switch {
	case res.Predicate != nil:
		decision = *res.Predicate
	case res.Score != nil:
		decision = *res.Score
	default:
		decision = res.Choice
	}
	resolvedKind := string(kind)
	if res.Kind != "" {
		resolvedKind = string(res.Kind)
	}
	return contract.DecisionEvalResult{
		Kind:       resolvedKind,
		Decision:   decision,
		Confidence: res.Confidence,
		Reasoning:  res.Rationale,
		Metadata:   copyAnyMap(res.Metadata),
	}
}

// MCPCall invokes a tool on a named connected MCP server wrapped with authorization checks and lifecycle hooks.
func (w *wiredCallbacks) MCPCall(ctx context.Context, server, tool string, args map[string]any) (any, error) {
	if ext, ok := w.custom.(contract.ResourceCallbacks); ok {
		return ext.MCPCall(ctx, server, tool, args)
	}
	rt, err := w.runtime()
	if err != nil {
		return nil, err
	}
	client, ok := rt.MCPClients[server]
	if !ok || client == nil {
		return nil, fmt.Errorf("unknown mcp server %q", server)
	}
	res, err := executeMCPToolWithHooks(ctx, rt.Hooks, server, client, tool, contract.ToolCallRequest{
		Name:  tool,
		Input: args,
	})
	if err != nil {
		return nil, err
	}
	if res.IsErr {
		return nil, fmt.Errorf("mcp tool %s.%s failed: %s", server, tool, res.Error)
	}
	return res.Output, nil
}

// Resource resolves a resource URI across connected MCP servers or returns an explicit not-found error.
func (w *wiredCallbacks) Resource(ctx context.Context, uri string) (any, error) {
	if ext, ok := w.custom.(contract.ResourceCallbacks); ok {
		return ext.Resource(ctx, uri)
	}
	rt, err := w.runtime()
	if err != nil {
		return nil, err
	}
	// Query connected MCP servers when the optional MCP resource reader is linked.
	if readMCPResource != nil {
		for _, client := range rt.MCPClients {
			if client == nil {
				continue
			}
			contents, err := readMCPResource(ctx, client, uri)
			if err == nil && contents != nil {
				return contents, nil
			}
		}
	}
	return nil, fmt.Errorf("resource %q not found", uri)
}
