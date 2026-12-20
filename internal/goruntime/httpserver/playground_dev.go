// Package httpserver Playground development routes expose /_harnest/{generation,traces,evals}
// and delegate /_harnest/work* to the owner-scoped Playground Work API.
package httpserver

import (
	"math"
	"net/http"
	"sort"
	"strings"
	"sync"
	"time"

	"harnest.dev/harnest/internal/goruntime/contract"
)

// playgroundTraceEntry records one timestamped event or stage inside a Playground turn trace.
type playgroundTraceEntry struct {
	Timestamp string         `json:"timestamp"`
	OffsetMs  float64        `json:"offsetMs"`
	Category  string         `json:"category"`
	Level     string         `json:"level"`
	Message   string         `json:"message"`
	Detail    map[string]any `json:"detail"`
}

// playgroundTraceRecord captures a bounded turn trace for GET /_harnest/traces and Playground UI drawers.
type playgroundTraceRecord struct {
	ID          string                 `json:"id"`
	TraceID     string                 `json:"traceId"`
	ResponseID  string                 `json:"responseId"`
	SessionID   string                 `json:"sessionId"`
	UserID      string                 `json:"-"`
	Transport   string                 `json:"transport"`
	Status      string                 `json:"status"`
	StartedAt   string                 `json:"startedAt"`
	EndedAt     any                    `json:"endedAt"`
	CompletedAt any                    `json:"completedAt"`
	DurationMs  any                    `json:"durationMs"`
	Input       any                    `json:"input,omitempty"`
	Output      any                    `json:"output,omitempty"`
	Steps       []map[string]any       `json:"steps"`
	Events      []contract.StreamEvent `json:"events"`
	Entries     []playgroundTraceEntry `json:"entries"`
	Usage       map[string]any         `json:"usage,omitempty"`
	startedTime time.Time
}

// playgroundTraceStore retains a thread-safe bounded ring buffer of turn traces per server process.
type playgroundTraceStore struct {
	mu    sync.Mutex
	limit int
	order []string
	byID  map[string]*playgroundTraceRecord
}

// newPlaygroundTraceStore allocates a bounded trace store retaining at most limit turns.
func newPlaygroundTraceStore(limit int) *playgroundTraceStore {
	// Enforce a sensible default capacity when callers pass zero or negative bounds.
	if limit <= 0 {
		limit = 100
	}
	return &playgroundTraceStore{
		limit: limit,
		byID:  make(map[string]*playgroundTraceRecord, limit),
	}
}

// start initializes or refreshes a running trace record for traceID.
func (ts *playgroundTraceStore) start(traceID, sessionID, userID, transport string, input any) {
	if ts == nil {
		return
	}
	// Ignore empty trace identifiers.
	if traceID == "" {
		return
	}
	now := time.Now().UTC()
	nowISO := now.Format(time.RFC3339)
	ts.mu.Lock()
	defer ts.mu.Unlock()
	rec, exists := ts.byID[traceID]
	// Reuse existing trace when a suspended turn resumes under the same response ID.
	if exists {
		rec.Status = "running"
		rec.Entries = append(rec.Entries, buildTraceEntry(now, rec.startedTime, "runtime", "INFO", "Invocation resumed", nil))
		return
	}
	rec = &playgroundTraceRecord{
		ID:          traceID,
		TraceID:     traceID,
		ResponseID:  traceID,
		SessionID:   sessionID,
		UserID:      userID,
		Transport:   transport,
		Status:      "running",
		StartedAt:   nowISO,
		Input:       input,
		Steps:       []map[string]any{},
		Events:      []contract.StreamEvent{},
		Entries:     []playgroundTraceEntry{buildTraceEntry(now, now, "runtime", "INFO", "Invocation entered runtime", nil)},
		startedTime: now,
	}
	ts.byID[traceID] = rec
	ts.order = append(ts.order, traceID)
	// Evict oldest trace entries once ring capacity is exceeded.
	for len(ts.order) > ts.limit {
		evicted := ts.order[0]
		ts.order = ts.order[1:]
		delete(ts.byID, evicted)
	}
}

// recordEvent appends a StreamEvent and timeline entry onto an active trace record.
func (ts *playgroundTraceStore) recordEvent(traceID string, ev contract.StreamEvent) {
	if ts == nil {
		return
	}
	ts.mu.Lock()
	defer ts.mu.Unlock()
	rec := ts.byID[traceID]
	// Ignore late events arriving for evicted or untracked traces.
	if rec == nil {
		return
	}
	now := time.Now().UTC()
	rec.Events = append(rec.Events, ev)
	cat, msg, detail := classifyTraceStreamEvent(ev)
	rec.Entries = append(rec.Entries, buildTraceEntry(now, rec.startedTime, cat, "INFO", msg, detail))
	// Capture usage metrics when the loop emits a token usage event.
	if ev.Type == "usage" && len(ev.Data) > 0 {
		rec.Usage = shallowCopyMap(ev.Data)
	}
	// Record step transitions for the steps summary array.
	if ev.Type == "step.started" || ev.Type == "tool.call" {
		rec.Steps = append(rec.Steps, map[string]any{
			"type":      ev.Type,
			"timestamp": now.Format(time.RFC3339),
			"data":      shallowCopyMap(ev.Data),
		})
	}
}

// finish closes an active trace record with terminal status, output, duration, and optional error entry.
func (ts *playgroundTraceStore) finish(traceID, status string, output any, errMsg string) {
	if ts == nil {
		return
	}
	ts.mu.Lock()
	defer ts.mu.Unlock()
	rec := ts.byID[traceID]
	// Ignore finish calls for unknown or evicted trace IDs.
	if rec == nil {
		return
	}
	now := time.Now().UTC()
	// Append a structured error entry when the turn ended with an error description.
	if errMsg != "" {
		rec.Entries = append(rec.Entries, buildTraceEntry(now, rec.startedTime, "error", "ERROR", errMsg, map[string]any{"error": errMsg}))
	}
	rec.Entries = append(rec.Entries, buildTraceEntry(now, rec.startedTime, "runtime", "INFO", "Invocation "+status, nil))
	rec.Status = status
	nowISO := now.Format(time.RFC3339)
	rec.EndedAt = nowISO
	rec.CompletedAt = nowISO
	rec.DurationMs = roundMillis(now.Sub(rec.startedTime))
	// Retain non-nil output payloads or text summaries for diagnostic drill-down.
	if output != nil {
		rec.Output = output
	}
}

// list returns cloned traces owned by userID (and optionally matching sessionID) newest-first.
func (ts *playgroundTraceStore) list(userID, sessionID string) []playgroundTraceRecord {
	ts.mu.Lock()
	defer ts.mu.Unlock()
	out := make([]playgroundTraceRecord, 0, len(ts.order))
	for i := len(ts.order) - 1; i >= 0; i-- {
		rec := ts.byID[ts.order[i]]
		// Enforce principal ownership before exposing trace entries.
		if rec == nil || rec.UserID != userID {
			continue
		}
		// Filter to the requested session when sessionId query parameter is supplied.
		if sessionID != "" && rec.SessionID != sessionID {
			continue
		}
		out = append(out, cloneTraceRecord(rec))
	}
	return out
}

// get returns one cloned trace owned by userID, or false when absent or owned by another user.
func (ts *playgroundTraceStore) get(traceID, userID string) (playgroundTraceRecord, bool) {
	ts.mu.Lock()
	defer ts.mu.Unlock()
	rec := ts.byID[traceID]
	// Hide missing and cross-user trace IDs identically.
	if rec == nil || rec.UserID != userID {
		return playgroundTraceRecord{}, false
	}
	return cloneTraceRecord(rec), true
}

// cloneTraceRecord deep-copies mutable slices on playgroundTraceRecord for race-free JSON serialization.
func cloneTraceRecord(rec *playgroundTraceRecord) playgroundTraceRecord {
	cp := *rec
	cp.Steps = append([]map[string]any(nil), rec.Steps...)
	cp.Events = append([]contract.StreamEvent(nil), rec.Events...)
	cp.Entries = append([]playgroundTraceEntry(nil), rec.Entries...)
	cp.Usage = shallowCopyMap(rec.Usage)
	return cp
}

// buildTraceEntry formats a timestamped trace timeline entry relative to started.
func buildTraceEntry(now, started time.Time, category, level, msg string, detail map[string]any) playgroundTraceEntry {
	// Ensure detail serializes as an empty JSON object rather than null.
	if detail == nil {
		detail = map[string]any{}
	}
	return playgroundTraceEntry{
		Timestamp: now.Format(time.RFC3339),
		OffsetMs:  roundMillis(now.Sub(started)),
		Category:  category,
		Level:     level,
		Message:   msg,
		Detail:    detail,
	}
}

// classifyTraceStreamEvent maps a runtime StreamEvent into a Playground timeline category, label, and summary detail.
func classifyTraceStreamEvent(ev contract.StreamEvent) (string, string, map[string]any) {
	// Group tool calls and tool outputs under the "tool" timeline category.
	switch ev.Type {
	case "tool.call":
		return "tool", "Tool call", map[string]any{"name": ev.Data["name"], "callId": ev.Data["call_id"]}
	case "tool.result":
		return "tool", "Tool result", map[string]any{"name": ev.Data["name"], "callId": ev.Data["call_id"]}
	case "text.delta":
		text, _ := ev.Data["text"].(string)
		return "runtime", "Message", map[string]any{"characters": len(text)}
	case "reasoning.delta":
		text, _ := ev.Data["text"].(string)
		return "runtime", "Thinking", map[string]any{"characters": len(text)}
	default:
		label := strings.ReplaceAll(ev.Type, ".", " ")
		return "runtime", label, shallowCopyMap(ev.Data)
	}
}

// roundMillis converts a non-negative duration into milliseconds rounded to 0.1 ms.
func roundMillis(d time.Duration) float64 {
	// Clamp clock skew to zero so offsets never display as negative numbers.
	if d < 0 {
		return 0
	}
	ms := float64(d) / float64(time.Millisecond)
	return math.Round(ms*10) / 10
}

// shallowCopyMap clones a string-keyed map when non-nil.
func shallowCopyMap(src map[string]any) map[string]any {
	// Preserve nil when no source map is present.
	if src == nil {
		return nil
	}
	out := make(map[string]any, len(src))
	for k, v := range src {
		out[k] = v
	}
	return out
}

// playgroundEvalRunStore retains recent ad-hoc evaluation runs triggered from Playground.
type playgroundEvalRunStore struct {
	mu    sync.Mutex
	limit int
	runs  []map[string]any
}

// newPlaygroundEvalRunStore constructs a bounded store of ad-hoc Playground evaluation runs.
func newPlaygroundEvalRunStore(limit int) *playgroundEvalRunStore {
	// Default to 50 retained runs when limit is unset.
	if limit <= 0 {
		limit = 50
	}
	return &playgroundEvalRunStore{limit: limit}
}

// add records an evaluation run summary in newest-first order.
func (es *playgroundEvalRunStore) add(run map[string]any) {
	es.mu.Lock()
	defer es.mu.Unlock()
	es.runs = append([]map[string]any{run}, es.runs...)
	// Trim oldest runs beyond the configured capacity.
	if len(es.runs) > es.limit {
		es.runs = es.runs[:es.limit]
	}
}

// list returns a snapshot slice of recorded Playground evaluation runs.
func (es *playgroundEvalRunStore) list() []map[string]any {
	es.mu.Lock()
	defer es.mu.Unlock()
	// Return an empty JSON array rather than null when no runs have executed yet.
	if len(es.runs) == 0 {
		return []map[string]any{}
	}
	cp := make([]map[string]any, len(es.runs))
	copy(cp, es.runs)
	return cp
}

// mountPlaygroundDevRoutes registers the core /_harnest/* routes owned by httpserver.
func (s *Server) mountPlaygroundDevRoutes() {
	s.mux.HandleFunc("GET /_harnest/generation", s.handlePlaygroundGeneration)
	s.mux.HandleFunc("GET /_harnest/traces", s.handlePlaygroundTraces)
	s.mux.HandleFunc("GET /_harnest/traces/{traceId}", s.handlePlaygroundGetTrace)
	s.mux.HandleFunc("GET /_harnest/evals", s.handlePlaygroundEvalsCatalog)
	s.mux.HandleFunc("POST /_harnest/evals/run", s.handlePlaygroundEvalRun)
	s.mountPlaygroundWorkRoutes()
}

// handlePlaygroundGeneration returns the plain-text server or reload supervisor generation token.
func (s *Server) handlePlaygroundGeneration(w http.ResponseWriter, _ *http.Request) {
	setPlaygroundNoStoreHeaders(w)
	w.Header().Set("Content-Type", "text/plain; charset=utf-8")
	w.WriteHeader(http.StatusOK)
	_, _ = w.Write([]byte(s.reloadGeneration))
}

// handlePlaygroundTraces returns recent turn traces scoped to the authenticated principal and optional sessionId.
func (s *Server) handlePlaygroundTraces(w http.ResponseWriter, r *http.Request) {
	principal, ok := s.authenticate(w, r)
	// Abort if authentication fails.
	if !ok {
		return
	}
	setPlaygroundNoStoreHeaders(w)
	sessID := strings.TrimSpace(r.URL.Query().Get("sessionId"))
	writeJSON(w, http.StatusOK, map[string]any{
		"traces": s.traces.list(principal.UserID, sessID),
	})
}

// handlePlaygroundGetTrace returns a single principal-owned trace by ID or 404 when absent.
func (s *Server) handlePlaygroundGetTrace(w http.ResponseWriter, r *http.Request) {
	principal, ok := s.authenticate(w, r)
	// Abort if authentication fails.
	if !ok {
		return
	}
	rec, found := s.traces.get(r.PathValue("traceId"), principal.UserID)
	// Hide missing and cross-user trace IDs with 404.
	if !found {
		writeErrorJSON(w, http.StatusNotFound, "Trace not found")
		return
	}
	setPlaygroundNoStoreHeaders(w)
	writeJSON(w, http.StatusOK, rec)
}

// handlePlaygroundEvalsCatalog returns the local Playground evaluation catalog and recorded ad-hoc runs.
func (s *Server) handlePlaygroundEvalsCatalog(w http.ResponseWriter, r *http.Request) {
	// Require authentication before reading evaluation run metadata.
	if _, ok := s.authenticate(w, r); !ok {
		return
	}
	setPlaygroundNoStoreHeaders(w)
	writeJSON(w, http.StatusOK, map[string]any{
		"framework":        "harnest",
		"trajectories":     []string{"business", "strict"},
		"suites":           []any{},
		"cases":            []any{},
		"metrics":          []any{},
		"supportedMetrics": []string{},
		"runs":             s.evalRuns.list(),
	})
}

// handlePlaygroundEvalRun executes an ad-hoc prompt evaluation or returns a clean suite run summary.
func (s *Server) handlePlaygroundEvalRun(w http.ResponseWriter, r *http.Request) {
	principal, ok := s.authenticate(w, r)
	// Abort if authentication fails.
	if !ok {
		return
	}
	body, ok := s.readJSONObject(w, r)
	// Reject malformed JSON request payloads.
	if !ok {
		return
	}
	started := time.Now()
	suiteID := firstNonEmptyStr(firstString(body, "suiteId"), "ad_hoc")
	trajectory := firstNonEmptyStr(firstString(body, "trajectory"), "business")
	cases, passed, failed, outText, failure := s.executeAdHocEvalCases(r, principal, body)
	status := "passed"
	// Mark the evaluation failed whenever an execution failure or failed case occurred.
	if failure != nil || failed > 0 {
		status = "failed"
	}
	runSummary := map[string]any{
		"id":         newRandomID("evalrun_"),
		"suiteId":    suiteID,
		"trajectory": trajectory,
		"status":     status,
		"durationMs": time.Since(started).Milliseconds(),
		"failure":    failure,
		"outputText": outText,
		"summary": map[string]any{
			"caseCount":   len(cases),
			"passedCases": passed,
			"failedCases": failed,
			"metricCount": 0,
		},
		"metrics": []any{},
		"cases":   cases,
	}
	s.evalRuns.add(runSummary)
	setPlaygroundNoStoreHeaders(w)
	writeJSON(w, http.StatusOK, runSummary)
}

// executeAdHocEvalCases runs an inline prompt against s.runnable when supplied in POST /_harnest/evals/run.
func (s *Server) executeAdHocEvalCases(r *http.Request, principal contract.Principal, body map[string]any) ([]map[string]any, int, int, string, any) {
	prompt := firstString(body, "input", "prompt")
	// Return an empty passed summary when no inline prompt was supplied.
	if prompt == "" {
		return []map[string]any{}, 0, 0, "", nil
	}
	runCtx, cancel := s.withRequestTimeout(r.Context())
	defer cancel()
	res, err := s.runnable.Run(runCtx, contract.RunRequest{
		RunID:     newRandomID("eval_"),
		SessionID: newRandomID("evalsess_"),
		Input:     prompt,
		Principal: principal,
	}, nil)
	// Report runnable execution errors cleanly inside the 200 OK evaluation summary instead of HTTP 500.
	if err != nil || res.Status == contract.StatusFailed {
		failMsg := res.ErrorMessage
		// Prefer transport/execution error message when err is non-nil.
		if err != nil {
			failMsg = err.Error()
		}
		caseRow := buildEvalCaseRow("case_1", "failed", prompt, firstString(body, "expected"), res.Text, 0.0)
		return []map[string]any{caseRow}, 0, 1, res.Text, failMsg
	}
	expected := firstString(body, "expected")
	caseStatus, score := scoreInlineEvalOutput(res.Text, expected)
	caseRow := buildEvalCaseRow("case_1", caseStatus, prompt, expected, res.Text, score)
	// Count case failure when expected text did not match actual output.
	if caseStatus != "passed" {
		return []map[string]any{caseRow}, 0, 1, res.Text, nil
	}
	return []map[string]any{caseRow}, 1, 0, res.Text, nil
}

// scoreInlineEvalOutput scores actual output against an optional expected substring.
func scoreInlineEvalOutput(actual, expected string) (string, float64) {
	// Treat non-errored runs without an explicit expected string as passed.
	if expected == "" || strings.Contains(actual, expected) {
		return "passed", 1.0
	}
	return "failed", 0.0
}

// buildEvalCaseRow formats one evaluation case result matching Playground evalCase() and evalInvocation().
func buildEvalCaseRow(id, status, prompt, expected, actual string, score float64) map[string]any {
	return map[string]any{
		"id":     id,
		"status": status,
		"results": []map[string]any{{
			"metric":           "response_match",
			"status":           status,
			"score":            score,
			"threshold":        1.0,
			"prompt":           prompt,
			"expectedResponse": expected,
			"actualResponse":   actual,
		}},
	}
}

// sortedMapKeys returns sorted string keys for deterministic JSON array output.
func sortedMapKeys[V any](m map[string]V) []string {
	keys := make([]string, 0, len(m))
	for k := range m {
		keys = append(keys, k)
	}
	sort.Strings(keys)
	return keys
}
