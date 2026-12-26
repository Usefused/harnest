// Package httpserver Playground Work routes implement the v0.5.1 owner-scoped task and dynamic
// cron administration API under /_harnest/work.
package httpserver

import (
	"context"
	"errors"
	"net/http"
	"net/url"
	"reflect"
	"regexp"
	"sort"
	"strconv"
	"strings"
	"sync"
	"time"

	"harnest.dev/harnest/internal/agentir"
	"harnest.dev/harnest/internal/goruntime/contract"
	"harnest.dev/harnest/internal/goruntime/security"
	"harnest.dev/harnest/internal/goruntime/work"
)

const (
	// workAutomationOwner isolates application-owned schedules and background automation work.
	workAutomationOwner = "_harnest_automation"
	// noWorkRuntimeDetail matches v0.5.1 playground_work._operation when task storage is absent.
	noWorkRuntimeDetail = "This agent has no durable task runtime. Configure task storage and serve a compiled task or cron function."
	// cronConflictDetail matches v0.5.1 CronConflictError mapping in playground_work._operation.
	cronConflictDetail = "Schedule changed or is terminal; refresh before retrying"
	// cronInvalidDetail matches v0.5.1 ValueError/TypeError mapping in playground_work._operation.
	cronInvalidDetail = "Invalid schedule, key, or arguments for the deployed cron function"
	// staticScheduleDetail matches v0.5.1 _editable protection for source-controlled crons.
	staticScheduleDetail = "Edit fixed schedules in cron/ and restart the agent"
)

// scheduleKeyPattern matches v0.5.1 cron._SCHEDULE_KEY (^[A-Za-z0-9][A-Za-z0-9._:~-]{0,127}$).
var scheduleKeyPattern = regexp.MustCompile(`^[A-Za-z0-9][A-Za-z0-9._:~-]{0,127}$`)

// workTaskRecord stores owner-scoped metadata for one task in the Playground Work tracker.
type workTaskRecord struct {
	JobID       string
	UserID      string
	TaskName    string
	Queue       string
	Status      string
	ScheduledAt float64
	Attempt     int
	MaxRetries  int
	CreatedAt   float64
	UpdatedAt   float64
	FailureCode any
}

// workCronRecord stores owner-scoped state, arguments, and revision counters for one cron schedule.
type workCronRecord struct {
	ScheduleID             string
	UserID                 string
	Key                    string
	Expression             string
	TaskName               string
	Arguments              map[string]any
	Status                 string
	Timezone               string
	NextRunAt              int64
	Revision               int
	MaxRuns                any
	MaxConsecutiveFailures any
	RunCount               int
	ConsecutiveFailures    int
}

// playgroundWorkTracker coordinates owner-scoped tasks and dynamic/static cron records in memory.
type playgroundWorkTracker struct {
	mu        sync.Mutex
	doc       *agentir.Document
	tasksByID map[string]*workTaskRecord
	taskOrder []string
	cronsByID map[string]*workCronRecord
	cronOrder []string
}

// newPlaygroundWorkTracker constructs a tracker seeded with any compiled IR cron declarations.
func newPlaygroundWorkTracker(doc *agentir.Document) *playgroundWorkTracker {
	wt := &playgroundWorkTracker{
		doc:       doc,
		tasksByID: map[string]*workTaskRecord{},
		cronsByID: map[string]*workCronRecord{},
	}
	wt.seedCompiledCrons()
	return wt
}

// seedCompiledCrons registers static IR cron declarations under workAutomationOwner.
func (wt *playgroundWorkTracker) seedCompiledCrons() {
	// Skip seeding when the IR document has no compiled crons.
	if wt.doc == nil || len(wt.doc.Crons) == 0 {
		return
	}
	now := time.Now().UTC()
	for _, name := range sortedMapKeys(wt.doc.Crons) {
		spec := wt.doc.Crons[name]
		// Dynamic declarations grant scheduling authority without starting a fixed job.
		if spec.Dynamic {
			continue
		}
		id := "static:" + name
		wt.cronsByID[id] = &workCronRecord{
			ScheduleID: id,
			UserID:     workAutomationOwner,
			Key:        id,
			Expression: spec.Schedule,
			TaskName:   resolveCronTargetName(name, spec),
			Arguments:  map[string]any{},
			Status:     "active",
			Timezone:   "UTC",
			NextRunAt:  nextCronOccurrenceUnix(spec.Schedule, now),
			Revision:   0,
		}
		wt.cronOrder = append(wt.cronOrder, id)
	}
}

// resolveCronTargetName returns spec.Task when explicitly set or defaults to the cron's own name.
func resolveCronTargetName(name string, spec agentir.CronSpec) string {
	// Use explicit task binding when declared on the IR CronSpec.
	if spec.Task != nil && strings.TrimSpace(*spec.Task) != "" {
		return strings.TrimSpace(*spec.Task)
	}
	return name
}

// putTaskForTest seeds or replaces a task record with an explicit owner for unit tests.
func (wt *playgroundWorkTracker) putTask(rec workTaskRecord) {
	wt.mu.Lock()
	defer wt.mu.Unlock()
	_, exists := wt.tasksByID[rec.JobID]
	cp := rec
	wt.tasksByID[rec.JobID] = &cp
	// Append to insertion order only when registering a new job ID.
	if !exists {
		wt.taskOrder = append(wt.taskOrder, rec.JobID)
	}
}

// taskCanceller is optionally implemented by TaskDispatchers (like work.Scheduler) supporting live task cancellation.
type taskCanceller interface {
	CancelTask(taskID string) bool
}

// dynamicCronScheduler is optionally implemented by TaskDispatchers (like work.Scheduler) managing live dynamic crons.
type dynamicCronScheduler interface {
	AddDynamicCron(spec work.DynamicCronSpec) (work.DynamicCronState, error)
	UpdateDynamicCron(id string, spec work.DynamicCronSpec) (work.DynamicCronState, error)
	PauseDynamicCron(id string) (work.DynamicCronState, error)
	ResumeDynamicCron(id string) (work.DynamicCronState, error)
	DeleteDynamicCron(id string) error
	ListDynamicCrons() []work.DynamicCronState
}

// syncFromDispatcher merges TaskDispatcher snapshots into the tracker without overwriting user cancellations.
func (wt *playgroundWorkTracker) syncFromDispatcher(ctx context.Context, disp contract.TaskDispatcher, defaultOwner string) {
	// Nothing to synchronize when no TaskDispatcher is wired.
	if disp == nil {
		return
	}
	tasks := disp.ListTasks(ctx)
	crons := disp.ListCrons(ctx)
	var liveDynamic []work.DynamicCronState
	if dyn, ok := disp.(dynamicCronScheduler); ok {
		liveDynamic = dyn.ListDynamicCrons()
	}
	now := time.Now().UTC()
	nowSec := float64(now.UnixNano()) / 1e9

	wt.mu.Lock()
	defer wt.mu.Unlock()
	for _, tr := range tasks {
		wt.mergeDispatcherTaskLocked(tr, defaultOwner, nowSec)
	}
	for _, name := range crons {
		wt.mergeDispatcherCronLocked(name, now)
	}
	for _, dc := range liveDynamic {
		wt.mergeLiveDynamicCronLocked(dc, defaultOwner, now)
	}
}

// mergeLiveDynamicCronLocked syncs live dynamic cron counters and status from Scheduler without clobbering ownership.
func (wt *playgroundWorkTracker) mergeLiveDynamicCronLocked(dc work.DynamicCronState, defaultOwner string, now time.Time) {
	if strings.TrimSpace(dc.ID) == "" {
		return
	}
	existing, exists := wt.cronsByID[dc.ID]
	if exists {
		existing.RunCount = dc.Runs
		existing.ConsecutiveFailures = dc.ConsecutiveFailures
		// Preserve terminal tracker cancellations while reflecting active/paused/exhausted/failed live states.
		if existing.Status != "cancelled" {
			existing.Status = dc.Status
		}
		return
	}
	wt.cronsByID[dc.ID] = &workCronRecord{
		ScheduleID:             dc.ID,
		UserID:                 defaultOwner,
		Key:                    dc.Name,
		Expression:             dc.Schedule,
		TaskName:               firstNonEmptyStr(dc.Task, dc.Name),
		Arguments:              nonNilMapCopy(dc.Input),
		Status:                 dc.Status,
		Timezone:               "UTC",
		NextRunAt:              nextCronOccurrenceUnix(dc.Schedule, now),
		MaxRuns:                positiveOrNil(dc.MaxRuns),
		MaxConsecutiveFailures: positiveOrNil(dc.MaxConsecutiveFailures),
		RunCount:               dc.Runs,
		ConsecutiveFailures:    dc.ConsecutiveFailures,
	}
	wt.cronOrder = append(wt.cronOrder, dc.ID)
}

// positiveOrNil returns v when positive or nil for unbounded cron limits.
func positiveOrNil(v int) any {
	if v > 0 {
		return v
	}
	return nil
}

// mergeDispatcherTaskLocked inserts or refreshes one TaskDispatcher result; caller holds wt.mu.
func (wt *playgroundWorkTracker) mergeDispatcherTaskLocked(tr contract.TaskResult, defaultOwner string, nowSec float64) {
	// Ignore malformed task results without an identifier.
	if strings.TrimSpace(tr.TaskID) == "" {
		return
	}
	status := normalizeWorkTaskStatus(tr.Status)
	attempt := tr.Attempts
	// Display at least attempt 1 for active or completed dispatcher jobs.
	if attempt <= 0 {
		attempt = 1
	}
	existing, found := wt.tasksByID[tr.TaskID]
	// Refresh non-cancelled status and attempt count on already-tracked dispatcher jobs.
	if found {
		if existing.Status != "cancelled" {
			existing.Status = status
			existing.Attempt = attempt
			existing.UpdatedAt = nowSec
		}
		return
	}
	taskName := firstNonEmptyStr(tr.Task, tr.TaskID)
	wt.tasksByID[tr.TaskID] = &workTaskRecord{
		JobID:       tr.TaskID,
		UserID:      defaultOwner,
		TaskName:    taskName,
		Queue:       firstNonEmptyStr(tr.Queue, "default"),
		Status:      status,
		ScheduledAt: nowSec,
		Attempt:     attempt,
		MaxRetries:  wt.maxRetriesFor(taskName),
		CreatedAt:   nowSec,
		UpdatedAt:   nowSec,
	}
	wt.taskOrder = append(wt.taskOrder, tr.TaskID)
}

// mergeDispatcherCronLocked adds runtime-registered dispatcher crons not already declared in IR; caller holds wt.mu.
func (wt *playgroundWorkTracker) mergeDispatcherCronLocked(name string, now time.Time) {
	id := "static:" + name
	// Keep existing static schedule entry intact when already seeded from IR.
	if _, exists := wt.cronsByID[id]; exists || strings.TrimSpace(name) == "" {
		return
	}
	wt.cronsByID[id] = &workCronRecord{
		ScheduleID: id,
		UserID:     workAutomationOwner,
		Key:        id,
		Expression: "* * * * *",
		TaskName:   name,
		Arguments:  map[string]any{},
		Status:     "active",
		Timezone:   "UTC",
		NextRunAt:  nextCronOccurrenceUnix("* * * * *", now),
		Revision:   0,
	}
	wt.cronOrder = append(wt.cronOrder, id)
}

// maxRetriesFor resolves maxRetries from compiled IR TaskSpecs, defaulting to 0.
func (wt *playgroundWorkTracker) maxRetriesFor(taskName string) int {
	// Guard against nil IR document or missing task map.
	if wt.doc == nil {
		return 0
	}
	spec, ok := wt.doc.Tasks[taskName]
	// Return declared non-negative maxRetries when configured in IR.
	if ok && spec.MaxRetries != nil && *spec.MaxRetries >= 0 {
		return *spec.MaxRetries
	}
	return 0
}

// normalizeWorkTaskStatus maps internal Go scheduler state names onto v0.5.1 Work task states.
func normalizeWorkTaskStatus(raw string) string {
	// Translate Go work.Scheduler labels onto v0.5.1 pending/running/completed/failed/cancelled states.
	switch strings.ToLower(strings.TrimSpace(raw)) {
	case "queued", "pending":
		return "pending"
	case "running":
		return "running"
	case "done", "completed", "":
		return "completed"
	case "canceled", "cancelled":
		return "cancelled"
	case "failed", "error":
		return "failed"
	default:
		return raw
	}
}

// mountPlaygroundWorkRoutes registers all v0.5.1 /_harnest/work* task and cron administration routes.
func (s *Server) mountPlaygroundWorkRoutes() {
	s.mux.HandleFunc("GET /_harnest/work", s.handleWorkCapabilities)
	s.mux.HandleFunc("GET /_harnest/work/tasks", s.handleWorkListTasks)
	s.mux.HandleFunc("GET /_harnest/work/tasks/{identity}", s.handleWorkGetTask)
	s.mux.HandleFunc("POST /_harnest/work/tasks/{identity}/cancel", s.handleWorkCancelTask)
	s.mux.HandleFunc("GET /_harnest/work/crons", s.handleWorkListCrons)
	s.mux.HandleFunc("POST /_harnest/work/crons", s.handleWorkCreateCron)
	s.mux.HandleFunc("GET /_harnest/work/crons/{identity}", s.handleWorkGetCron)
	s.mux.HandleFunc("PATCH /_harnest/work/crons/{identity}", s.handleWorkEditCron)
	s.mux.HandleFunc("POST /_harnest/work/crons/{identity}/status", s.handleWorkCronStatus)
	s.mux.HandleFunc("DELETE /_harnest/work/crons/{identity}", s.handleWorkDeleteCron)
}

// workAvailable reports whether task dispatch, compiled tasks, or compiled crons are configured on this server.
func (s *Server) workAvailable() bool {
	return s.work != nil || len(s.doc.Tasks) > 0 || len(s.doc.Crons) > 0
}

// workTargets returns sorted deployed target names eligible for dynamic cron scheduling.
func (s *Server) workTargets() []string {
	seen := map[string]bool{}
	for name := range s.doc.Tasks {
		seen[name] = true
	}
	for name, spec := range s.doc.Crons {
		// Private aliases belong to session-scoped Loop dispatch, not global work commands.
		if spec.Dynamic {
			continue
		}
		seen[name] = true
		seen[resolveCronTargetName(name, spec)] = true
	}
	out := make([]string, 0, len(seen))
	for name := range seen {
		// Exclude accidental empty target names.
		if strings.TrimSpace(name) != "" {
			out = append(out, name)
		}
	}
	sort.Strings(out)
	return out
}

// fixedCronCapabilities projects compiled IR crons into the v0.5.1 {name, expression, task_name} capability items.
func (s *Server) fixedCronCapabilities() []map[string]any {
	names := sortedMapKeys(s.doc.Crons)
	out := make([]map[string]any, 0, len(names))
	for _, name := range names {
		spec := s.doc.Crons[name]
		// Only a fixed schedule has an expression to advertise here.
		if spec.Dynamic {
			continue
		}
		out = append(out, map[string]any{
			"name":       name,
			"expression": spec.Schedule,
			"task_name":  resolveCronTargetName(name, spec),
		})
	}
	return out
}

// handleWorkCapabilities describes available task/cron capabilities and authored targets for work.js.
func (s *Server) handleWorkCapabilities(w http.ResponseWriter, r *http.Request) {
	principal, ok := s.authenticate(w, r)
	// Abort if authentication fails.
	if !ok {
		return
	}
	setPlaygroundNoStoreHeaders(w)
	// Report unavailable capabilities cleanly when no task/cron runtime is configured.
	if !s.workAvailable() {
		writeJSON(w, http.StatusOK, map[string]any{
			"available": false,
			"message":   "Configure task storage and serve an agent with tasks or cron functions.",
		})
		return
	}
	autoClaim, _ := principal.Claims["harnest:work:automation"].(bool)
	writeJSON(w, http.StatusOK, map[string]any{
		"available":    true,
		"automation":   autoClaim,
		"task_listing": true,
		"cron_listing": true,
		"cron":         true,
		"targets":      s.workTargets(),
		"fixed":        s.fixedCronCapabilities(),
	})
}

// authorizeWorkOperation enforces availability, same-origin mutations, authentication, and scope ownership.
func (s *Server) authorizeWorkOperation(w http.ResponseWriter, r *http.Request) (string, bool) {
	principal, ok := s.authenticate(w, r)
	// Abort if authentication fails with 401.
	if !ok {
		return "", false
	}
	setPlaygroundNoStoreHeaders(w)
	// Refuse administration routes with 503 when no task/cron runtime is active.
	if !s.workAvailable() {
		writeErrorJSON(w, http.StatusServiceUnavailable, noWorkRuntimeDetail)
		return "", false
	}
	// Reject cross-origin browser mutations even under development or cookie auth.
	if r.Method != http.MethodGet && !sameWorkOrigin(r) {
		writeErrorJSON(w, http.StatusForbidden, "Use this runtime's same-origin Work view")
		return "", false
	}
	owner, validScope := resolveWorkOwner(w, r, principal)
	// resolveWorkOwner already wrote 403 or 422 on failure.
	if !validScope {
		return "", false
	}
	defaultDispOwner := workAutomationOwner
	// Attribute local anonymous-dev dispatcher jobs to the active local principal so deferred tasks appear in Work.
	if s.auth == nil || principal.UserID == security.AnonymousUserID || principal.UserID == "anonymous" || principal.UserID == "default" {
		defaultDispOwner = firstNonEmptyStr(principal.UserID, security.AnonymousUserID)
	}
	s.workTracker.syncFromDispatcher(r.Context(), s.work, defaultDispOwner)
	return owner, true
}

// sameWorkOrigin verifies Sec-Fetch-Site and Origin headers match the serving host on mutating requests.
func sameWorkOrigin(r *http.Request) bool {
	// Reject explicit cross-site Fetch Metadata requests immediately.
	if strings.EqualFold(strings.TrimSpace(r.Header.Get("Sec-Fetch-Site")), "cross-site") {
		return false
	}
	origin := strings.TrimSpace(r.Header.Get("Origin"))
	// Non-browser requests without an Origin header are permitted.
	if origin == "" {
		return true
	}
	u, err := url.Parse(origin)
	// Reject malformed Origin URLs or host mismatches.
	if err != nil || u.Host == "" {
		return false
	}
	scheme := "http"
	// Match https scheme when served over TLS.
	if r.TLS != nil {
		scheme = "https"
	}
	return strings.EqualFold(u.Scheme, scheme) && strings.EqualFold(u.Host, r.Host)
}

// resolveWorkOwner validates ?scope=self|automation and enforces the harnest:work:automation claim.
func resolveWorkOwner(w http.ResponseWriter, r *http.Request, principal contract.Principal) (string, bool) {
	scope := r.URL.Query().Get("scope")
	// Default omitted scope to "self".
	if !r.URL.Query().Has("scope") {
		scope = "self"
	}
	// Dispatch only the two v0.5.1 Literal["self", "automation"] values.
	switch scope {
	case "self":
		return principal.UserID, true
	case "automation":
		granted, isBool := principal.Claims["harnest:work:automation"].(bool)
		// Require an explicit boolean true claim before exposing application automation work.
		if !isBool || !granted {
			writeErrorJSON(w, http.StatusForbidden, "Automation administration requires harnest:work:automation")
			return "", false
		}
		return workAutomationOwner, true
	default:
		writeValidationError(w, []any{"query", "scope"}, "literal_error", "Input should be 'self' or 'automation'", scope)
		return "", false
	}
}

// parseWorkPageParams validates ?after (max 512 chars) and ?limit (1..100, default 50).
func parseWorkPageParams(w http.ResponseWriter, r *http.Request) (string, int, bool) {
	q := r.URL.Query()
	after := q.Get("after")
	// Bound cursor length to 512 characters matching v0.5.1 Query(None, max_length=512).
	if len(after) > 512 {
		writeValidationError(w, []any{"query", "after"}, "string_too_long", "String should have at most 512 characters", after)
		return "", 0, false
	}
	// Default omitted limit to 50.
	if !q.Has("limit") {
		return after, 50, true
	}
	rawLimit := strings.TrimSpace(q.Get("limit"))
	limit, err := strconv.Atoi(rawLimit)
	// Reject non-integer limit query strings with 422.
	if err != nil {
		writeValidationError(w, []any{"query", "limit"}, "int_parsing", "Input should be a valid integer", rawLimit)
		return "", 0, false
	}
	// Enforce 1 <= limit <= 100 matching v0.5.1 Query(50, ge=1, le=100).
	if limit < 1 || limit > 100 {
		writeValidationError(w, []any{"query", "limit"}, "out_of_range", "limit must be between 1 and 100", limit)
		return "", 0, false
	}
	return after, limit, true
}

// handleWorkListTasks returns one bounded, payload-free page of tasks owned by the selected scope.
func (s *Server) handleWorkListTasks(w http.ResponseWriter, r *http.Request) {
	after, limit, ok := parseWorkPageParams(w, r)
	// Abort if query pagination parameters failed validation.
	if !ok {
		return
	}
	owner, ok := s.authorizeWorkOperation(w, r)
	// Abort if auth, availability, or scope authorization failed.
	if !ok {
		return
	}
	items := s.workTracker.listTasks(owner, after, limit)
	var nextAfter any
	// Populate exclusive cursor with the final job_id when a full page was returned.
	if len(items) == limit {
		nextAfter = items[len(items)-1]["job_id"]
	}
	writeJSON(w, http.StatusOK, map[string]any{
		"items":    items,
		"after":    nextAfter,
		"indexing": false,
	})
}

// handleWorkGetTask returns payload-free metadata for one owned task or 404 when absent/foreign.
func (s *Server) handleWorkGetTask(w http.ResponseWriter, r *http.Request) {
	owner, ok := s.authorizeWorkOperation(w, r)
	// Abort if auth, availability, or scope authorization failed.
	if !ok {
		return
	}
	item, found := s.workTracker.getTask(owner, r.PathValue("identity"))
	// Keep missing and foreign task identities indistinguishable behind 404.
	if !found {
		writeErrorJSON(w, http.StatusNotFound, "Task not found")
		return
	}
	writeJSON(w, http.StatusOK, item)
}

// handleWorkCancelTask cancels an owned pending or running task and records an audit event.
func (s *Server) handleWorkCancelTask(w http.ResponseWriter, r *http.Request) {
	owner, ok := s.authorizeWorkOperation(w, r)
	// Abort if auth, origin, availability, or scope authorization failed.
	if !ok {
		return
	}
	jobID := r.PathValue("identity")
	changed, found := s.workTracker.cancelTask(owner, jobID)
	// Hide missing and foreign task identities behind 404.
	if !found {
		writeErrorJSON(w, http.StatusNotFound, "Task not found")
		return
	}
	// Propagate cancellation to the live work.Scheduler when supported so queued/running jobs stop.
	if canceller, ok := s.work.(taskCanceller); ok && canceller.CancelTask(jobID) {
		changed = true
	}
	// Emit a privacy-safe user audit event whenever cancellation committed a state change.
	if changed && s.telemetry != nil {
		s.telemetry.RecordAudit(contract.AuditEvent{
			Operation: "task.cancel",
			Trigger:   "user",
			Outcome:   "committed",
			Action:    "work_task",
		})
	}
	writeJSON(w, http.StatusOK, map[string]any{"cancelled": changed})
}

// listTasks returns up to limit projected task metadata maps for owner strictly after cursor.
func (wt *playgroundWorkTracker) listTasks(owner, after string, limit int) []map[string]any {
	wt.mu.Lock()
	defer wt.mu.Unlock()
	passedCursor := after == ""
	items := []map[string]any{}
	for _, id := range wt.taskOrder {
		rec := wt.tasksByID[id]
		// Skip deleted or foreign task records.
		if rec == nil || rec.UserID != owner {
			continue
		}
		// Advance until passing the exclusive job_id cursor when after was supplied.
		if !passedCursor {
			if rec.JobID == after {
				passedCursor = true
			}
			continue
		}
		items = append(items, projectWorkTaskMetadata(rec))
		// Stop once the bounded page is full.
		if len(items) >= limit {
			break
		}
	}
	return items
}

// getTask returns projected task metadata when jobID exists and belongs to owner.
func (wt *playgroundWorkTracker) getTask(owner, jobID string) (map[string]any, bool) {
	wt.mu.Lock()
	defer wt.mu.Unlock()
	rec := wt.tasksByID[jobID]
	// Hide absent and cross-owner records identically.
	if rec == nil || rec.UserID != owner {
		return nil, false
	}
	return projectWorkTaskMetadata(rec), true
}

// cancelTask transitions a pending or running task owned by owner to cancelled.
func (wt *playgroundWorkTracker) cancelTask(owner, jobID string) (bool, bool) {
	wt.mu.Lock()
	defer wt.mu.Unlock()
	rec := wt.tasksByID[jobID]
	// Return not found when absent or owned by another user.
	if rec == nil || rec.UserID != owner {
		return false, false
	}
	// Only pending and running tasks can be transitioned to cancelled.
	if rec.Status != "pending" && rec.Status != "running" {
		return false, true
	}
	rec.Status = "cancelled"
	rec.FailureCode = "task_cancelled"
	rec.UpdatedAt = float64(time.Now().UTC().UnixNano()) / 1e9
	return true, true
}

// projectWorkTaskMetadata formats the exact v0.5.1 TASK_FIELDS without arguments or outputs.
func projectWorkTaskMetadata(rec *workTaskRecord) map[string]any {
	return map[string]any{
		"job_id":       rec.JobID,
		"task_name":    rec.TaskName,
		"queue":        rec.Queue,
		"status":       rec.Status,
		"scheduled_at": rec.ScheduledAt,
		"attempt":      rec.Attempt,
		"max_retries":  rec.MaxRetries,
		"created_at":   rec.CreatedAt,
		"updated_at":   rec.UpdatedAt,
		"failure_code": rec.FailureCode,
	}
}

// handleWorkListCrons returns one bounded page of cron schedules without exposing stored arguments.
func (s *Server) handleWorkListCrons(w http.ResponseWriter, r *http.Request) {
	after, limit, ok := parseWorkPageParams(w, r)
	// Abort if query pagination parameters failed validation.
	if !ok {
		return
	}
	owner, ok := s.authorizeWorkOperation(w, r)
	// Abort if auth, availability, or scope authorization failed.
	if !ok {
		return
	}
	items := s.workTracker.listCrons(owner, after, limit)
	var nextAfter any
	// Populate exclusive cursor with the final schedule_id when a full page was returned.
	if len(items) == limit {
		nextAfter = items[len(items)-1]["schedule_id"]
	}
	writeJSON(w, http.StatusOK, map[string]any{
		"items": items,
		"after": nextAfter,
	})
}

// handleWorkCreateCron validates CronCreate and creates (or idempotently replays) a dynamic schedule.
func (s *Server) handleWorkCreateCron(w http.ResponseWriter, r *http.Request) {
	owner, ok := s.authorizeWorkOperation(w, r)
	// Abort if auth, origin, availability, or scope authorization failed.
	if !ok {
		return
	}
	body, ok := s.readJSONObject(w, r)
	// readJSONObject already wrote 400, 413, or 415.
	if !ok {
		return
	}
	spec, valid := s.parseCronCreateBody(w, body)
	// parseCronCreateBody already wrote the 422 response.
	if !valid {
		return
	}
	id, created, conflict := s.workTracker.createDynamicCron(owner, spec)
	// Report 409 when the idempotency key already belongs to a different or terminal definition.
	if conflict {
		writeErrorJSON(w, http.StatusConflict, cronConflictDetail)
		return
	}
	// Register newly created dynamic schedules directly on the live Scheduler when wired.
	if created {
		if err := s.registerLiveDynamicCron(id, spec); err != nil {
			s.workTracker.deleteDynamicCron(owner, id)
			writeErrorJSON(w, http.StatusConflict, err.Error())
			return
		}
	}
	s.recordWorkAudit("cron.create")
	writeJSON(w, http.StatusOK, map[string]any{"id": id})
}

// registerLiveDynamicCron forwards a newly created dynamic cron to s.work when it implements dynamicCronScheduler.
func (s *Server) registerLiveDynamicCron(id string, in cronCreateInput) error {
	dyn, ok := s.work.(dynamicCronScheduler)
	if !ok {
		return nil
	}
	_, err := dyn.AddDynamicCron(work.DynamicCronSpec{
		ID:                     id,
		Name:                   in.key,
		Schedule:               in.expression,
		Task:                   in.task,
		Input:                  nonNilMapCopy(in.arguments),
		MaxRuns:                intFromAny(in.maxRuns),
		MaxConsecutiveFailures: intFromAny(in.maxConsecutiveFailures),
	})
	return err
}

// handleWorkGetCron returns one owned schedule definition including its arguments for review/editing.
func (s *Server) handleWorkGetCron(w http.ResponseWriter, r *http.Request) {
	owner, ok := s.authorizeWorkOperation(w, r)
	// Abort if auth, availability, or scope authorization failed.
	if !ok {
		return
	}
	item, found := s.workTracker.getCron(owner, r.PathValue("identity"), true)
	// Hide missing and cross-owner schedule IDs behind 404.
	if !found {
		writeErrorJSON(w, http.StatusNotFound, "Schedule not found")
		return
	}
	writeJSON(w, http.StatusOK, item)
}

// handleWorkEditCron applies a revision-checked PATCH edit to an owned dynamic cron schedule.
func (s *Server) handleWorkEditCron(w http.ResponseWriter, r *http.Request) {
	owner, ok := s.authorizeWorkOperation(w, r)
	// Abort if auth, origin, availability, or scope authorization failed.
	if !ok {
		return
	}
	body, ok := s.readJSONObject(w, r)
	// readJSONObject already wrote 400, 413, or 415.
	if !ok {
		return
	}
	expr, args, hasArgs, rev, valid := parseCronEditBody(w, body)
	// parseCronEditBody already wrote 422 on invalid fields.
	if !valid {
		return
	}
	scheduleID := r.PathValue("identity")
	prev := s.workTracker.snapshotCron(scheduleID)
	code, detail := s.workTracker.updateDynamicCron(owner, scheduleID, expr, args, hasArgs, rev)
	// Surface 404 or 409 errors before emitting audit telemetry.
	if code != http.StatusOK {
		writeErrorJSON(w, code, detail)
		return
	}
	// Revert tracker state and return an HTTP error if the live scheduler rejects the update.
	if err := s.updateLiveDynamicCron(scheduleID, owner); err != nil {
		s.workTracker.restoreCron(scheduleID, prev)
		writeWorkSchedulerError(w, err)
		return
	}
	s.recordWorkAudit("cron.update")
	writeJSON(w, http.StatusOK, map[string]any{"updated": true})
}

// updateLiveDynamicCron syncs an edited schedule record onto the live work.Scheduler when wired.
func (s *Server) updateLiveDynamicCron(scheduleID, owner string) error {
	dyn, ok := s.work.(dynamicCronScheduler)
	if !ok {
		return nil
	}
	s.workTracker.mu.Lock()
	rec := s.workTracker.cronsByID[scheduleID]
	var spec work.DynamicCronSpec
	hasRec := rec != nil && rec.UserID == owner
	if hasRec {
		spec = work.DynamicCronSpec{
			ID:                     rec.ScheduleID,
			Name:                   rec.Key,
			Schedule:               rec.Expression,
			Task:                   rec.TaskName,
			Input:                  nonNilMapCopy(rec.Arguments),
			Paused:                 rec.Status == "paused",
			MaxRuns:                intFromAny(rec.MaxRuns),
			MaxConsecutiveFailures: intFromAny(rec.MaxConsecutiveFailures),
		}
	}
	s.workTracker.mu.Unlock()
	if !hasRec {
		return nil
	}
	_, err := dyn.UpdateDynamicCron(scheduleID, spec)
	return err
}

// handleWorkCronStatus pauses, resumes, or terminally cancels an owned dynamic cron schedule.
func (s *Server) handleWorkCronStatus(w http.ResponseWriter, r *http.Request) {
	owner, ok := s.authorizeWorkOperation(w, r)
	// Abort if auth, origin, availability, or scope authorization failed.
	if !ok {
		return
	}
	body, ok := s.readJSONObject(w, r)
	// readJSONObject already wrote 400, 413, or 415.
	if !ok {
		return
	}
	status, isStr := body["status"].(string)
	// Enforce CronStatus {status: Literal["active", "paused", "cancelled"]} with extra="forbid".
	if !hasExactlyKeys(body, "status") || !isStr || (status != "active" && status != "paused" && status != "cancelled") {
		writeErrorJSON(w, http.StatusUnprocessableEntity, cronInvalidDetail)
		return
	}
	scheduleID := r.PathValue("identity")
	prev := s.workTracker.snapshotCron(scheduleID)
	code, detail := s.workTracker.setDynamicCronStatus(owner, scheduleID, status)
	// Surface 404 or 409 conflicts cleanly.
	if code != http.StatusOK {
		writeErrorJSON(w, code, detail)
		return
	}
	// Revert tracker state and return an HTTP error if the live scheduler rejects the transition.
	if err := s.syncLiveDynamicCronStatus(scheduleID, status); err != nil {
		s.workTracker.restoreCron(scheduleID, prev)
		writeWorkSchedulerError(w, err)
		return
	}
	s.recordWorkAudit("cron.status")
	writeJSON(w, http.StatusOK, map[string]any{"status": status})
}

// syncLiveDynamicCronStatus mirrors active/paused/cancelled transitions onto the live work.Scheduler.
func (s *Server) syncLiveDynamicCronStatus(scheduleID, status string) error {
	dyn, ok := s.work.(dynamicCronScheduler)
	if !ok {
		return nil
	}
	// Dispatch each status transition to its matching live scheduler control.
	switch status {
	case "paused":
		_, err := dyn.PauseDynamicCron(scheduleID)
		return err
	case "active":
		_, err := dyn.ResumeDynamicCron(scheduleID)
		return err
	case "cancelled":
		return dyn.DeleteDynamicCron(scheduleID)
	default:
		return nil
	}
}

// handleWorkDeleteCron deletes an owned dynamic cron schedule without affecting already queued tasks.
func (s *Server) handleWorkDeleteCron(w http.ResponseWriter, r *http.Request) {
	owner, ok := s.authorizeWorkOperation(w, r)
	// Abort if auth, origin, availability, or scope authorization failed.
	if !ok {
		return
	}
	scheduleID := r.PathValue("identity")
	prev := s.workTracker.snapshotCron(scheduleID)
	deleted, code, detail := s.workTracker.deleteDynamicCron(owner, scheduleID)
	// Surface 404 or static-schedule 409 conflicts cleanly.
	if code != http.StatusOK {
		writeErrorJSON(w, code, detail)
		return
	}
	// Revert tracker deletion and return an HTTP error if the live scheduler rejects deletion.
	if dyn, ok := s.work.(dynamicCronScheduler); ok {
		if err := dyn.DeleteDynamicCron(scheduleID); err != nil {
			s.workTracker.restoreCron(scheduleID, prev)
			writeWorkSchedulerError(w, err)
			return
		}
	}
	s.recordWorkAudit("cron.delete")
	writeJSON(w, http.StatusOK, map[string]any{"deleted": deleted})
}

// writeWorkSchedulerError maps live dynamic cron scheduler failures to HTTP status codes.
func writeWorkSchedulerError(w http.ResponseWriter, err error) {
	// Return 404 when the live scheduler no longer holds the dynamic schedule ID.
	if errors.Is(err, work.ErrCronNotFound) {
		writeErrorJSON(w, http.StatusNotFound, "Schedule not found")
		return
	}
	writeErrorJSON(w, http.StatusConflict, err.Error())
}

// recordWorkAudit records a privacy-safe user-triggered cron mutation audit event when telemetry is active.
func (s *Server) recordWorkAudit(op string) {
	// Skip audit emission when no TelemetryRecorder was configured.
	if s.telemetry == nil {
		return
	}
	s.telemetry.RecordAudit(contract.AuditEvent{
		Operation: op,
		Trigger:   "user",
		Outcome:   "committed",
		Action:    "work_cron",
	})
}

// cronCreateInput holds validated fields from a POST /_harnest/work/crons request body.
type cronCreateInput struct {
	key                    string
	task                   string
	expression             string
	arguments              map[string]any
	maxRuns                any
	maxConsecutiveFailures any
}

// parseCronCreateBody validates the strict v0.5.1 CronCreate schema against deployed targets.
func (s *Server) parseCronCreateBody(w http.ResponseWriter, body map[string]any) (cronCreateInput, bool) {
	// Reject unknown fields strictly (pydantic extra="forbid").
	if !hasOnlyKeys(body, "key", "task", "expression", "arguments", "max_runs", "max_consecutive_failures") {
		writeErrorJSON(w, http.StatusUnprocessableEntity, cronInvalidDetail)
		return cronCreateInput{}, false
	}
	key, taskName, expr, ok := s.validateCronCreateStrings(w, body)
	// Abort if key, task target, or cron expression failed validation.
	if !ok {
		return cronCreateInput{}, false
	}
	args, ok := parseCronArguments(body, true)
	// Reject non-object arguments payloads with 422.
	if !ok {
		writeErrorJSON(w, http.StatusUnprocessableEntity, cronInvalidDetail)
		return cronCreateInput{}, false
	}
	maxRuns, ok1 := parseOptionalCronLimit(body, "max_runs")
	maxFailures, ok2 := parseOptionalCronLimit(body, "max_consecutive_failures")
	// Reject limits outside 1..1_000_000 or non-integers with 422.
	if !ok1 || !ok2 {
		writeErrorJSON(w, http.StatusUnprocessableEntity, cronInvalidDetail)
		return cronCreateInput{}, false
	}
	return cronCreateInput{
		key:                    key,
		task:                   taskName,
		expression:             expr,
		arguments:              args,
		maxRuns:                maxRuns,
		maxConsecutiveFailures: maxFailures,
	}, true
}

// validateCronCreateStrings validates key syntax, static: prefix reservation, deployed task target, and cron expression.
func (s *Server) validateCronCreateStrings(w http.ResponseWriter, body map[string]any) (string, string, string, bool) {
	key, kOK := body["key"].(string)
	taskName, tOK := body["task"].(string)
	expr, eOK := body["expression"].(string)
	// Require non-empty strings within v0.5.1 length limits and schedule key pattern.
	if !kOK || !tOK || !eOK || !scheduleKeyPattern.MatchString(key) || len(taskName) == 0 || len(taskName) > 256 {
		writeErrorJSON(w, http.StatusUnprocessableEntity, cronInvalidDetail)
		return "", "", "", false
	}
	// Reserve the static: prefix exclusively for compiled source schedules.
	if strings.HasPrefix(key, "static:") {
		writeErrorJSON(w, http.StatusUnprocessableEntity, "The static: key prefix belongs to compiled schedules")
		return "", "", "", false
	}
	// Allow scheduling only compiler-discovered targets deployed in this application.
	if !s.isDeployedWorkTarget(taskName) || !isValidFiveFieldCron(expr) {
		writeErrorJSON(w, http.StatusUnprocessableEntity, cronInvalidDetail)
		return "", "", "", false
	}
	return key, taskName, strings.TrimSpace(expr), true
}

// isDeployedWorkTarget reports whether name matches one of s.workTargets().
func (s *Server) isDeployedWorkTarget(name string) bool {
	for _, target := range s.workTargets() {
		// Match exact deployed target name.
		if target == name {
			return true
		}
	}
	return false
}

// parseCronEditBody validates the strict v0.5.1 CronEdit schema {expression, arguments?, revision}.
func parseCronEditBody(w http.ResponseWriter, body map[string]any) (string, map[string]any, bool, int, bool) {
	// Reject unknown fields strictly (pydantic extra="forbid").
	if !hasOnlyKeys(body, "expression", "arguments", "revision") {
		writeErrorJSON(w, http.StatusUnprocessableEntity, cronInvalidDetail)
		return "", nil, false, 0, false
	}
	expr, isStr := body["expression"].(string)
	rev, revOK := strictNonNegativeInt(body["revision"])
	// Require a valid 5-field UTC cron expression and a non-negative integer revision.
	if !isStr || !revOK || !isValidFiveFieldCron(expr) {
		writeErrorJSON(w, http.StatusUnprocessableEntity, cronInvalidDetail)
		return "", nil, false, 0, false
	}
	rawArgs, present := body["arguments"]
	// Retain existing schedule arguments when arguments is omitted or explicitly null.
	if !present || rawArgs == nil {
		return strings.TrimSpace(expr), nil, false, rev, true
	}
	args, isObj := rawArgs.(map[string]any)
	// Reject non-object non-null arguments values.
	if !isObj {
		writeErrorJSON(w, http.StatusUnprocessableEntity, cronInvalidDetail)
		return "", nil, false, 0, false
	}
	return strings.TrimSpace(expr), shallowCopyMap(args), true, rev, true
}

// parseCronArguments extracts an optional JSON object under "arguments", defaulting to {} when defaultEmpty is true.
func parseCronArguments(body map[string]any, defaultEmpty bool) (map[string]any, bool) {
	raw, present := body["arguments"]
	// Default omitted arguments to an empty object on create.
	if !present {
		if defaultEmpty {
			return map[string]any{}, true
		}
		return nil, true
	}
	obj, isObj := raw.(map[string]any)
	// Reject null or non-object arguments on CronCreate (Field(default_factory=dict) forbids null).
	if !isObj {
		return nil, false
	}
	return shallowCopyMap(obj), true
}

// parseOptionalCronLimit validates an optional integer limit in 1..1_000_000 or nil when absent/null.
func parseOptionalCronLimit(body map[string]any, key string) (any, bool) {
	raw, present := body[key]
	// Absent and null limits mean unbounded execution.
	if !present || raw == nil {
		return nil, true
	}
	val, ok := strictNonNegativeInt(raw)
	// Enforce 1 <= limit <= 1_000_000 matching CronCreate Field(ge=1, le=1_000_000).
	if !ok || val < 1 || val > 1_000_000 {
		return nil, false
	}
	return val, true
}

// isValidFiveFieldCron checks length <= 128 and validates 5-field UTC cron syntax via work.ParseCron.
func isValidFiveFieldCron(expr string) bool {
	trimmed := strings.TrimSpace(expr)
	// Reject empty or overlong cron expressions before parsing.
	if trimmed == "" || len(expr) > 128 {
		return false
	}
	_, err := work.ParseCron(trimmed)
	return err == nil
}

// nextCronOccurrenceUnix finds the next UTC minute strictly after now matching expr.
func nextCronOccurrenceUnix(expr string, now time.Time) int64 {
	sched, err := work.ParseCron(expr)
	// Fall back to +1h if an unvalidated static expression cannot be parsed.
	if err != nil {
		return now.UTC().Add(time.Hour).Unix()
	}
	candidate := now.UTC().Truncate(time.Minute).Add(time.Minute)
	// Scan up to 366 days of UTC minutes to locate the exact next matching minute.
	for i := 0; i < 366*24*60; i++ {
		if sched.Matches(candidate) {
			return candidate.Unix()
		}
		candidate = candidate.Add(time.Minute)
	}
	return now.UTC().Add(time.Hour).Unix()
}

// listCrons returns up to limit projected cron metadata maps (without arguments) for owner after cursor.
func (wt *playgroundWorkTracker) listCrons(owner, after string, limit int) []map[string]any {
	wt.mu.Lock()
	defer wt.mu.Unlock()
	passedCursor := after == ""
	items := []map[string]any{}
	for _, id := range wt.cronOrder {
		rec := wt.cronsByID[id]
		// Skip deleted or foreign cron schedules.
		if rec == nil || rec.UserID != owner {
			continue
		}
		// Advance until passing the exclusive schedule_id cursor when after was supplied.
		if !passedCursor {
			if rec.ScheduleID == after {
				passedCursor = true
			}
			continue
		}
		items = append(items, projectWorkCronRecord(rec, false))
		// Stop once the bounded page is full.
		if len(items) >= limit {
			break
		}
	}
	return items
}

// getCron returns one projected cron schedule when scheduleID exists and belongs to owner.
func (wt *playgroundWorkTracker) getCron(owner, scheduleID string, includeArgs bool) (map[string]any, bool) {
	wt.mu.Lock()
	defer wt.mu.Unlock()
	rec := wt.cronsByID[scheduleID]
	// Hide absent and cross-owner schedules identically.
	if rec == nil || rec.UserID != owner {
		return nil, false
	}
	return projectWorkCronRecord(rec, includeArgs), true
}

// createDynamicCron creates a new dynamic schedule or replays the existing ID when (owner, key) matches identically.
func (wt *playgroundWorkTracker) createDynamicCron(owner string, in cronCreateInput) (string, bool, bool) {
	wt.mu.Lock()
	defer wt.mu.Unlock()
	for _, id := range wt.cronOrder {
		rec := wt.cronsByID[id]
		// Check idempotency across active schedules owned by the same user and key.
		if rec != nil && rec.UserID == owner && rec.Key == in.key {
			if sameCronDefinition(rec, in) && rec.Status != "cancelled" {
				return rec.ScheduleID, false, false
			}
			return "", false, true
		}
	}
	id := "cron_" + newUUIDHex()
	wt.cronsByID[id] = &workCronRecord{
		ScheduleID:             id,
		UserID:                 owner,
		Key:                    in.key,
		Expression:             in.expression,
		TaskName:               in.task,
		Arguments:              nonNilMapCopy(in.arguments),
		Status:                 "active",
		Timezone:               "UTC",
		NextRunAt:              nextCronOccurrenceUnix(in.expression, time.Now().UTC()),
		Revision:               0,
		MaxRuns:                in.maxRuns,
		MaxConsecutiveFailures: in.maxConsecutiveFailures,
	}
	wt.cronOrder = append(wt.cronOrder, id)
	return id, true, false
}

// sameCronDefinition reports whether rec matches in across task, expression, arguments, and limits.
func sameCronDefinition(rec *workCronRecord, in cronCreateInput) bool {
	return rec.TaskName == in.task &&
		rec.Expression == in.expression &&
		rec.MaxRuns == in.maxRuns &&
		rec.MaxConsecutiveFailures == in.maxConsecutiveFailures &&
		reflect.DeepEqual(rec.Arguments, nonNilMapCopy(in.arguments))
}

// lookupEditableCronLocked locates an owned non-static cron record or returns 404/409; caller holds wt.mu.
func (wt *playgroundWorkTracker) lookupEditableCronLocked(owner, scheduleID string) (*workCronRecord, int, string) {
	rec := wt.cronsByID[scheduleID]
	// Hide missing and cross-owner schedules behind 404.
	if rec == nil || rec.UserID != owner {
		return nil, http.StatusNotFound, "Schedule not found"
	}
	// Protect source-controlled static:* schedules from runtime mutation.
	if strings.HasPrefix(rec.Key, "static:") {
		return nil, http.StatusConflict, staticScheduleDetail
	}
	return rec, http.StatusOK, ""
}

// updateDynamicCron applies a revision-checked expression and optional arguments edit to an owned dynamic schedule.
func (wt *playgroundWorkTracker) updateDynamicCron(owner, scheduleID, expr string, args map[string]any, hasArgs bool, expectedRev int) (int, string) {
	wt.mu.Lock()
	defer wt.mu.Unlock()
	rec, code, detail := wt.lookupEditableCronLocked(owner, scheduleID)
	// Propagate 404 or static-schedule 409 immediately.
	if code != http.StatusOK {
		return code, detail
	}
	// Reject stale revisions and updates to terminally cancelled schedules.
	if rec.Status == "cancelled" || rec.Revision != expectedRev {
		return http.StatusConflict, cronConflictDetail
	}
	rec.Expression = expr
	// Replace stored arguments only when the PATCH request explicitly supplied an object.
	if hasArgs {
		rec.Arguments = nonNilMapCopy(args)
	}
	rec.NextRunAt = nextCronOccurrenceUnix(expr, time.Now().UTC())
	rec.Revision++
	return http.StatusOK, ""
}

// setDynamicCronStatus updates status on an owned dynamic schedule while keeping cancelled terminal.
func (wt *playgroundWorkTracker) setDynamicCronStatus(owner, scheduleID, status string) (int, string) {
	wt.mu.Lock()
	defer wt.mu.Unlock()
	rec, code, detail := wt.lookupEditableCronLocked(owner, scheduleID)
	// Propagate 404 or static-schedule 409 immediately.
	if code != http.StatusOK {
		return code, detail
	}
	// Terminally cancelled schedules cannot transition back to active or paused.
	if rec.Status == "cancelled" && status != "cancelled" {
		return http.StatusConflict, cronConflictDetail
	}
	rec.Status = status
	// Recompute next_run_at from the current UTC minute when resuming an active schedule.
	if status == "active" {
		rec.NextRunAt = nextCronOccurrenceUnix(rec.Expression, time.Now().UTC())
	}
	rec.Revision++
	return http.StatusOK, ""
}

// snapshotCron returns a deep copy of the stored cron record for rollback on live scheduler errors.
func (wt *playgroundWorkTracker) snapshotCron(scheduleID string) *workCronRecord {
	wt.mu.Lock()
	defer wt.mu.Unlock()
	rec := wt.cronsByID[scheduleID]
	// Return nil when no schedule record exists for scheduleID.
	if rec == nil {
		return nil
	}
	cp := *rec
	cp.Arguments = nonNilMapCopy(rec.Arguments)
	return &cp
}

// restoreCron reinstates a previously snapshotted cron record when a live scheduler mutation fails.
func (wt *playgroundWorkTracker) restoreCron(scheduleID string, prev *workCronRecord) {
	// Skip rollback when no prior record was captured.
	if prev == nil {
		return
	}
	wt.mu.Lock()
	defer wt.mu.Unlock()
	wt.cronsByID[scheduleID] = prev
}

// deleteDynamicCron removes an owned dynamic schedule from the tracker.
func (wt *playgroundWorkTracker) deleteDynamicCron(owner, scheduleID string) (bool, int, string) {
	wt.mu.Lock()
	defer wt.mu.Unlock()
	_, code, detail := wt.lookupEditableCronLocked(owner, scheduleID)
	// Propagate 404 or static-schedule 409 immediately.
	if code != http.StatusOK {
		return false, code, detail
	}
	delete(wt.cronsByID, scheduleID)
	return true, http.StatusOK, ""
}

// projectWorkCronRecord formats the exact v0.5.1 CRON_FIELDS + read_only (and optional arguments).
func projectWorkCronRecord(rec *workCronRecord, includeArgs bool) map[string]any {
	out := map[string]any{
		"schedule_id":              rec.ScheduleID,
		"key":                      rec.Key,
		"expression":               rec.Expression,
		"task_name":                rec.TaskName,
		"status":                   rec.Status,
		"timezone":                 rec.Timezone,
		"next_run_at":              rec.NextRunAt,
		"revision":                 rec.Revision,
		"max_runs":                 rec.MaxRuns,
		"max_consecutive_failures": rec.MaxConsecutiveFailures,
		"run_count":                rec.RunCount,
		"consecutive_failures":     rec.ConsecutiveFailures,
		"read_only":                strings.HasPrefix(rec.Key, "static:"),
	}
	// Include arguments only on single-schedule GET review requests, never on page listings.
	if includeArgs {
		out["arguments"] = nonNilMapCopy(rec.Arguments)
	}
	return out
}
