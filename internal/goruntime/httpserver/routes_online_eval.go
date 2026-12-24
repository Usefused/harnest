// Package httpserver online evaluation routes serve payload-free v0.5.1 online evaluation
// summaries to authorized reviewers over HEAD and GET /evaluations/online.
package httpserver

import (
	"context"
	"errors"
	"net/http"
	"sort"
	"strconv"
	"strings"
	"time"

	"harnest.dev/harnest/internal/goruntime/contract"
)

// onlineEvalCursorStore is optionally implemented by EvalCaptureStores supporting direct cursor pagination.
type onlineEvalCursorStore interface {
	ListPage(ctx context.Context, cursor string, limit int) ([]contract.EvalCaptureRecord, string, error)
}

// mountOnlineEvalRoutes registers canonical v0.5.1 /evaluations/online routes.
func (s *Server) mountOnlineEvalRoutes() {
	s.mux.HandleFunc("HEAD /evaluations/online", s.handleHeadOnlineEvaluations)
	s.mux.HandleFunc("GET /evaluations/online", s.handleGetOnlineEvaluations)
}

// authorizeOnlineEvalReview enforces the v0.5.1 boolean claim guard (harnest:evals:review == true).
func (s *Server) authorizeOnlineEvalReview(w http.ResponseWriter, r *http.Request) bool {
	principal, ok := s.authenticate(w, r)
	// Abort if authentication fails with 401.
	if !ok {
		return false
	}
	granted, isBool := principal.Claims["harnest:evals:review"].(bool)
	// Match _eval_online_http.py 1:1 by rejecting anonymous/unauthenticated or claim-less principals with 403.
	if !isBool || !granted {
		writeErrorJSON(w, http.StatusForbidden, "Evaluation reviewer permission required")
		return false
	}
	return true
}

// handleHeadOnlineEvaluations verifies evaluation reviewer claim access without reading stored evaluation rows.
func (s *Server) handleHeadOnlineEvaluations(w http.ResponseWriter, r *http.Request) {
	// Return 404 when no online evaluation store is wired so discovery matches unmounted behavior.
	if s.evals == nil {
		writeErrorJSON(w, http.StatusNotFound, "Not Found")
		return
	}
	// Require harnest:evals:review == true before exposing online review toggle in Playground.
	if !s.authorizeOnlineEvalReview(w, r) {
		return
	}
	w.Header().Set("Cache-Control", "no-store")
	w.WriteHeader(http.StatusOK)
}

// handleGetOnlineEvaluations returns payload-free online evaluation summaries to authorized reviewers.
func (s *Server) handleGetOnlineEvaluations(w http.ResponseWriter, r *http.Request) {
	// Return 404 when no online evaluation store is wired.
	if s.evals == nil {
		writeErrorJSON(w, http.StatusNotFound, "Not Found")
		return
	}
	// Require harnest:evals:review == true on every summary read.
	if !s.authorizeOnlineEvalReview(w, r) {
		return
	}
	limit := clampOnlineEvalLimit(parseQueryInt(r.URL.Query().Get("limit"), 25))
	rawCursor := strings.TrimSpace(r.URL.Query().Get("cursor"))
	page, totalLoaded, ok := s.loadAndProjectOnlineEvalPage(w, r, rawCursor, limit)
	// Stop if cursor validation or backing store read failed.
	if !ok {
		return
	}
	s.writeOnlineEvalHeaders(w, page, totalLoaded)
	writeJSON(w, http.StatusOK, map[string]any{
		"items":          page.items,
		"eligible":       page.eligible,
		"selected":       page.selected,
		"scored":         page.scored,
		"errors":         page.errCount,
		"pending":        0,
		"configurations": page.configs,
		"responses":      page.eligible,
		"next_cursor":    page.nextCursor,
		"nextCursor":     page.nextCursor,
	})
}

// writeOnlineEvalHeaders emits real PolicyRegistry OnlineCounters when wired, falling back to page totals.
func (s *Server) writeOnlineEvalHeaders(w http.ResponseWriter, page onlineEvalPage, persisted int) {
	w.Header().Set("Cache-Control", "no-store")
	if s.evalPolicies != nil {
		c := s.evalPolicies.Counters()
		w.Header().Set("X-Harnest-Online-Dropped", strconv.FormatInt(c.Dropped, 10))
		w.Header().Set("X-Harnest-Online-offered", strconv.FormatInt(c.Offered, 10))
		w.Header().Set("X-Harnest-Online-admitted", strconv.FormatInt(c.Admitted, 10))
		w.Header().Set("X-Harnest-Online-skipped", strconv.FormatInt(c.Skipped, 10))
		w.Header().Set("X-Harnest-Online-failed", strconv.FormatInt(c.Failed, 10))
		w.Header().Set("X-Harnest-Online-persisted", strconv.FormatInt(c.Persisted, 10))
		return
	}
	w.Header().Set("X-Harnest-Online-Dropped", "0")
	w.Header().Set("X-Harnest-Online-offered", strconv.Itoa(page.eligible))
	w.Header().Set("X-Harnest-Online-admitted", strconv.Itoa(len(page.items)))
	w.Header().Set("X-Harnest-Online-skipped", strconv.Itoa(page.eligible-len(page.items)))
	w.Header().Set("X-Harnest-Online-failed", strconv.Itoa(page.errCount))
	w.Header().Set("X-Harnest-Online-persisted", strconv.Itoa(persisted))
}

// loadAndProjectOnlineEvalPage uses direct store cursor pagination when available, otherwise incremental bounded paging.
func (s *Server) loadAndProjectOnlineEvalPage(w http.ResponseWriter, r *http.Request, rawCursor string, limit int) (onlineEvalPage, int, bool) {
	// Prefer native cursor pagination when the backing EvalCaptureStore implements onlineEvalCursorStore.
	if cs, ok := s.evals.(onlineEvalCursorStore); ok {
		records, nextCur, err := cs.ListPage(r.Context(), rawCursor, limit)
		if err != nil {
			// Return HTTP 400 for malformed pagination cursors instead of treating client input errors as 503.
			if isInvalidCursorError(err) {
				writeErrorJSON(w, http.StatusBadRequest, "Invalid cursor")
				return onlineEvalPage{}, 0, false
			}
			writeErrorJSON(w, http.StatusServiceUnavailable, "Online evaluation unavailable")
			return onlineEvalPage{}, 0, false
		}
		page := s.projectOnlineEvalPage(r, records, limit, 0)
		if nextCur != "" {
			page.nextCursor = nextCur
		} else {
			page.nextCursor = nil
		}
		return page, len(records), true
	}
	offset, ok := parseOnlineEvalCursor(w, rawCursor)
	if !ok {
		return onlineEvalPage{}, 0, false
	}
	records, ok := s.loadOnlineEvalRecords(w, r, limit, offset)
	if !ok {
		return onlineEvalPage{}, 0, false
	}
	return s.projectOnlineEvalPage(r, records, limit, offset), len(records), true
}

// isInvalidCursorError reports whether err signals a malformed pagination cursor.
func isInvalidCursorError(err error) bool {
	// Match the canonical sentinel error as well as string-wrapped invalid cursor errors from external stores.
	return errors.Is(err, contract.ErrInvalidCursor) || strings.Contains(strings.ToLower(err.Error()), "invalid cursor")
}

// onlineEvalPage holds projected summary rows, totals, distinct configurations, and optional next cursor.
type onlineEvalPage struct {
	items      []map[string]any
	eligible   int
	selected   int
	scored     int
	errCount   int
	configs    []string
	nextCursor any
}

// clampOnlineEvalLimit normalizes requested page size to 1..100 with default 25.
func clampOnlineEvalLimit(limit int) int {
	// Clamp non-positive limits to the v0.5.1 default of 25.
	if limit <= 0 {
		return 25
	}
	// Cap page size at 100 matching _eval_online_http.py.
	if limit > 100 {
		return 100
	}
	return limit
}

// parseOnlineEvalCursor parses an optional non-negative offset cursor string.
func parseOnlineEvalCursor(w http.ResponseWriter, raw string) (int, bool) {
	trimmed := strings.TrimSpace(raw)
	// Start at the first record when no cursor was supplied.
	if trimmed == "" {
		return 0, true
	}
	offset, err := strconv.Atoi(trimmed)
	// Reject non-integer or negative cursors with HTTP 400.
	if err != nil || offset < 0 {
		writeErrorJSON(w, http.StatusBadRequest, "Invalid cursor")
		return 0, false
	}
	return offset, true
}

// loadOnlineEvalRecords reads bounded pages from s.evals without a fixed min-200 over-fetch.
func (s *Server) loadOnlineEvalRecords(w http.ResponseWriter, r *http.Request, limit, offset int) ([]contract.EvalCaptureRecord, bool) {
	// Return an empty slice defensively if s.evals is nil.
	if s.evals == nil {
		return []contract.EvalCaptureRecord{}, true
	}
	need := offset + limit + 1
	filters := readOnlineEvalFilters(r)
	fetch := need
	for {
		raw, err := s.evals.List(r.Context(), fetch)
		// Surface storage read errors as HTTP 503 matching _eval_online_http.py.
		if err != nil {
			writeErrorJSON(w, http.StatusServiceUnavailable, "Online evaluation unavailable")
			return nil, false
		}
		// Stop once no filters apply, the store is exhausted, or enough matching rows were gathered.
		if !filters.hasAny() || len(raw) < fetch || s.countFilteredEvalRows(raw, filters) >= need {
			return raw, true
		}
		fetch *= 2
	}
}

// hasAny reports whether any online eval filter query parameter was supplied.
func (f onlineEvalFilters) hasAny() bool {
	return f.mode != "" || f.reason != "" || f.revision != "" || f.configuration != "" || f.policyVersion != ""
}

// countFilteredEvalRows counts records matching f without allocating response slices.
func (s *Server) countFilteredEvalRows(records []contract.EvalCaptureRecord, f onlineEvalFilters) int {
	count := 0
	for _, rec := range records {
		row, _, _ := s.formatOnlineEvalRow(rec)
		if matchesOnlineEvalFilters(row, f) {
			count++
		}
	}
	return count
}

// onlineEvalFilters holds query parameters supported by GET /evaluations/online.
type onlineEvalFilters struct {
	mode          string
	reason        string
	revision      string
	configuration string
	policyVersion string
}

// readOnlineEvalFilters extracts optional filter query strings from r.
func readOnlineEvalFilters(r *http.Request) onlineEvalFilters {
	q := r.URL.Query()
	return onlineEvalFilters{
		mode:          strings.TrimSpace(q.Get("mode")),
		reason:        strings.TrimSpace(q.Get("reason")),
		revision:      strings.TrimSpace(q.Get("revision")),
		configuration: strings.TrimSpace(q.Get("configuration")),
		policyVersion: strings.TrimSpace(q.Get("policy_version")),
	}
}

// projectOnlineEvalPage converts EvalCaptureRecords into filtered, paginated EvaluationResult summaries.
func (s *Server) projectOnlineEvalPage(r *http.Request, records []contract.EvalCaptureRecord, limit, offset int) onlineEvalPage {
	filters := readOnlineEvalFilters(r)
	matched := make([]map[string]any, 0, len(records))
	cfgSet := map[string]bool{}
	page := onlineEvalPage{items: []map[string]any{}}
	for _, rec := range records {
		row, hasScores, hasErr := s.formatOnlineEvalRow(rec)
		// Apply optional mode, reason, revision, configuration, and policy_version filters.
		if !matchesOnlineEvalFilters(row, filters) {
			continue
		}
		matched = append(matched, row)
		trackOnlineEvalRowStats(&page, cfgSet, row, hasScores, hasErr)
	}
	page.configs = sortedOnlineEvalConfigs(cfgSet)
	// Slice matched rows at [offset, offset+limit] and emit next_cursor only when more rows remain.
	if offset < len(matched) {
		end := offset + limit
		if end < len(matched) {
			page.nextCursor = strconv.Itoa(end)
		} else {
			end = len(matched)
		}
		page.items = matched[offset:end]
	}
	return page
}

// trackOnlineEvalRowStats updates aggregate page totals and configuration discovery set for one matched row.
func trackOnlineEvalRowStats(page *onlineEvalPage, cfgSet map[string]bool, row map[string]any, hasScores, hasErr bool) {
	page.eligible++
	// Track selected rows whose mode is not "skip".
	if selected, ok := row["selected"].(bool); ok && selected {
		page.selected++
	}
	// Count rows carrying at least one metric score.
	if hasScores {
		page.scored++
	}
	// Count rows that terminated in an error state.
	if hasErr {
		page.errCount++
	}
	// Track distinct configuration names for reviewer filter dropdowns.
	if cfg, ok := row["configuration"].(string); ok && cfg != "" {
		cfgSet[cfg] = true
	}
}

// sortedOnlineEvalConfigs returns sorted distinct configurations, defaulting to ["default"] when empty.
func sortedOnlineEvalConfigs(cfgSet map[string]bool) []string {
	// Keep ["default"] when no rows are present yet so filter menus remain non-empty.
	if len(cfgSet) == 0 {
		return []string{"default"}
	}
	out := make([]string, 0, len(cfgSet))
	for cfg := range cfgSet {
		out = append(out, cfg)
	}
	sort.Strings(out)
	return out
}

// matchesOnlineEvalFilters checks mode, reason, revision, configuration, and policy_version filters.
func matchesOnlineEvalFilters(row map[string]any, f onlineEvalFilters) bool {
	checks := [][2]string{
		{f.mode, "mode"},
		{f.reason, "reason"},
		{f.revision, "revision"},
		{f.configuration, "configuration"},
		{f.policyVersion, "policy_version"},
	}
	for _, pair := range checks {
		// Reject row when any supplied filter value differs from the projected attribute.
		if pair[0] != "" && row[pair[1]] != pair[0] {
			return false
		}
	}
	return true
}

// formatOnlineEvalRow builds one payload-free EvaluationResult item matching _eval_online_types.py and online.js.
func (s *Server) formatOnlineEvalRow(rec contract.EvalCaptureRecord) (map[string]any, bool, bool) {
	completedAt := rec.CreatedAt
	// Default zero timestamps to current UTC time so browser Date formatting remains valid.
	if completedAt.IsZero() {
		completedAt = time.Now().UTC()
	}
	scores, missing := projectRecordScores(rec)
	outcome := firstNonEmptyStr(rec.Outcome, "completed")
	hasErr := outcome == "failed" || outcome == "error" || missing
	mode := firstNonEmptyStr(firstString(rec.Metadata, "mode"), "rule")
	reason := firstNonEmptyStr(firstString(rec.Metadata, "reason"), "selected")
	revision := firstNonEmptyStr(firstString(rec.Metadata, "revision"), "1")
	configuration := firstNonEmptyStr(firstString(rec.Metadata, "configuration"), "default")
	policyVersion := firstNonEmptyStr(firstString(rec.Metadata, "policy_version", "policyVersion"), "1")
	row := map[string]any{
		"agent":          s.doc.Metadata.Name,
		"response_id":    rec.ResponseID,
		"responseId":     rec.ResponseID,
		"revision":       revision,
		"completed_at":   completedAt.UnixMilli(),
		"outcome":        outcome,
		"elapsed_ms":     nil,
		"total_tokens":   nil,
		"tool_count":     0,
		"tool_error":     false,
		"mode":           mode,
		"reason":         reason,
		"selected":       mode != "skip",
		"configuration":  configuration,
		"policy_version": policyVersion,
		"scores":         scores,
	}
	// Says in words why a run has no scores.
	if detail := firstString(rec.Metadata, "detail"); detail != "" {
		row["detail"] = detail
	}
	// Only runs that a schedule started carry the label.
	if scheduled, _ := rec.Metadata["scheduled"].(bool); scheduled {
		row["scheduled"] = true
	}
	return row, len(scores) > 0 && !missing, hasErr
}

// projectRecordScores adds what evals_improvement knows about each score: the evaluator's version, the pass mark,
// and why a score is missing. Records from other sources keep the plain form.
func projectRecordScores(rec contract.EvalCaptureRecord) (scores []map[string]any, missing bool) {
	scores = projectCaptureScores(rec.Scores)
	status := firstString(rec.Metadata, "status")
	versions, _ := rec.Metadata["versions"].(map[string]any)
	missing = status != "" && status != "scored"
	if missing {
		names := sortedMapKeys(versions)
		// An evaluator of the project names its scores only when it answers.
		if len(names) == 0 {
			names = []string{"evaluator"}
		}
		scores = make([]map[string]any, 0, len(names))
		for _, name := range names {
			scores = append(scores, map[string]any{"metric": name, "version": "1", "threshold": nil, "status": status, "score": nil})
		}
	}
	for _, score := range scores {
		if version, ok := versions[score["metric"].(string)].(string); ok {
			score["version"] = version
		}
		if pass, ok := toFloat64Score(rec.Metadata["pass_score"]); ok {
			score["threshold"] = pass
		}
	}
	return scores, missing
}

// projectCaptureScores converts a map[string]any of metric scores into sorted v0.5.1 Score objects.
func projectCaptureScores(raw map[string]any) []map[string]any {
	keys := sortedMapKeys(raw)
	sort.Strings(keys)
	scores := make([]map[string]any, 0, len(keys))
	for _, metric := range keys {
		num, ok := toFloat64Score(raw[metric])
		status := "scored"
		var val any = num
		// Mark non-numeric score entries as unscored with null score value.
		if !ok {
			status = "unscored"
			val = nil
		}
		scores = append(scores, map[string]any{
			"metric":    metric,
			"version":   "1",
			"threshold": nil,
			"status":    status,
			"score":     val,
		})
	}
	return scores
}

// toFloat64Score converts numeric score representations into float64.
func toFloat64Score(v any) (float64, bool) {
	// Accept common Go and JSON numeric types.
	switch n := v.(type) {
	case float64:
		return n, true
	case float32:
		return float64(n), true
	case int:
		return float64(n), true
	case int64:
		return float64(n), true
	default:
		return 0, false
	}
}
