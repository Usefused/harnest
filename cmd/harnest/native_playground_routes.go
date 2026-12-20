// Wires Playground Builder, Studio, MCP, Connectors, dynamic crons, and skill-learning review routes into native `harnest serve`.
package main

import (
	"context"
	"encoding/json"
	"errors"
	"net/http"
	"path/filepath"
	"strings"
	"sync/atomic"

	"harnest.dev/harnest/engine"
	"harnest.dev/harnest/internal/agentir"
	"harnest.dev/harnest/internal/goruntime"
	"harnest.dev/harnest/internal/goruntime/connectors"
	"harnest.dev/harnest/internal/goruntime/contract"
	"harnest.dev/harnest/internal/goruntime/devstudio"
	"harnest.dev/harnest/internal/goruntime/httpserver"
	"harnest.dev/harnest/internal/goruntime/skills"
	"harnest.dev/harnest/internal/goruntime/work"
)

// nativeRuntimeHolder lazily shares a built WiredRuntime with Playground CustomRoutes constructed before Build returns.
type nativeRuntimeHolder struct {
	rt atomic.Pointer[goruntime.WiredRuntime]
}

// set stores the live runtime instance once initialization succeeds.
func (h *nativeRuntimeHolder) set(rt *goruntime.WiredRuntime) {
	if h != nil {
		h.rt.Store(rt)
	}
}

// get returns the currently stored runtime or nil if initialization has not completed.
func (h *nativeRuntimeHolder) get() *goruntime.WiredRuntime {
	if h == nil {
		return nil
	}
	return h.rt.Load()
}

// dynamicCronManager mirrors work.Scheduler's live dynamic cron API via optional type assertion.
type dynamicCronManager interface {
	AddDynamicCron(spec work.DynamicCronSpec) (work.DynamicCronState, error)
	UpdateDynamicCron(id string, spec work.DynamicCronSpec) (work.DynamicCronState, error)
	PauseDynamicCron(id string) (work.DynamicCronState, error)
	ResumeDynamicCron(id string) (work.DynamicCronState, error)
	DeleteDynamicCron(id string) error
	ListDynamicCrons() []work.DynamicCronState
}

// skillReviewManager mirrors *goruntime.Runtime's SkillReview lifecycle API via optional type assertion.
type skillReviewManager interface {
	SkillReviewList(ctx context.Context, subject string) ([]skills.SkillCandidate, error)
	SkillReviewGet(ctx context.Context, subject, version string) (skills.SkillCandidate, bool, error)
	SkillReviewPropose(ctx context.Context, subject string, cand skills.SkillCandidate) (skills.SkillCandidate, error)
	SkillReviewEvaluate(ctx context.Context, subject, version string, cases []string, run skills.EvalRunner) (skills.SkillEvaluation, error)
	SkillReviewApprove(ctx context.Context, subject, version string) (skills.SkillCandidate, error)
	SkillReviewReject(ctx context.Context, subject, version string) (skills.SkillCandidate, error)
	SkillReviewRollback(ctx context.Context, subject, version string) (skills.SkillCandidate, error)
	SkillReviewRetire(ctx context.Context, subject, version string) (skills.SkillCandidate, error)
}

// skillLoaderActivator mirrors *goruntime.Runtime.ActivateLearnedSkills for lazy live loader activation.
type skillLoaderActivator interface {
	ActivateLearnedSkills(subject string) (*skills.LearnedSkillSource, error)
}

// skillAction enumerates mutating SkillReview lifecycle transitions mounted under /_harnest/skills/learning/{id}/.
type skillAction string

const (
	skillActionApprove  skillAction = "approve"
	skillActionReject   skillAction = "reject"
	skillActionRollback skillAction = "rollback"
	skillActionRetire   skillAction = "retire"
)

// skillProposeBody extends skills.SkillCandidate with an optional tenant subject field.
type skillProposeBody struct {
	Subject string `json:"subject"`
	skills.SkillCandidate
}

// skillEvaluateBody carries scenario IDs and paired baseline/assisted pass maps for HTTP evaluation.
type skillEvaluateBody struct {
	Subject  string          `json:"subject"`
	Cases    []string        `json:"cases"`
	Baseline map[string]bool `json:"baseline"`
	Assisted map[string]bool `json:"assisted"`
}

// skillSubjectBody carries an optional tenant subject for lifecycle POST endpoints.
type skillSubjectBody struct {
	Subject string `json:"subject"`
}

// buildNativePlaygroundRoutes mounts devstudio, Connectors, live dynamic cron, and skill-learning review routes.
func (a *application) buildNativePlaygroundRoutes(
	bundle engine.Bundle,
	doc *agentir.Document,
	reload bool,
	holder *nativeRuntimeHolder,
) []httpserver.CustomRoute {
	// Skip developer routes completely when Playground serving is disabled on this server instance.
	if doc == nil || !doc.Runtime.Server.Playground {
		return nil
	}
	isSourceWorkspace := bundle.Compiled == nil && strings.TrimSpace(bundle.Directory) != ""
	editable := reload && isSourceWorkspace
	evalWorkspace := ""
	// Match v0.5.1 plain `harnest serve`: root eval suite capture remains writable even outside `--reload`.
	if !editable && isSourceWorkspace {
		evalWorkspace = bundle.Directory
	}
	store := devstudio.NewStore(devstudio.Config{
		ProjectDir:    bundle.Directory,
		Editable:      editable,
		EvalWorkspace: evalWorkspace,
		Document:      doc,
		Python:        resolvePlaygroundPython(a, bundle.Directory),
	})
	var writer connectors.ProjectWriter
	// Expose the revision-checked project writer to Connectors only when full workspace editing is active.
	if editable {
		writer = store
	}
	connRoutes := connectors.Routes(connectors.Config{
		ProjectDir: bundle.Directory,
		Editable:   editable,
		Writer:     writer,
		Getenv:     a.system.getenv,
	})
	routes := mergePlaygroundCustomRoutes(store.Routes(), connRoutes)
	routes = append(routes, buildDynamicCronRoutes(holder)...)
	routes = append(routes, buildSkillLearningRoutes(holder)...)
	return routes
}

// resolvePlaygroundPython finds an existing local host Python interpreter for agent.py workspaces without downloading one.
func resolvePlaygroundPython(a *application, bundleDir string) string {
	// Pure declarative YAML projects never require a Python subprocess bridge for Studio or Builder forms.
	if strings.TrimSpace(bundleDir) == "" || !fileExists(filepath.Join(bundleDir, "agent.py")) {
		return ""
	}
	candidates := localHostPythonCandidates(a, bundleDir)
	// Return the highest-priority local interpreter when available so AST form editing works out of the box.
	if len(candidates) > 0 {
		return candidates[0]
	}
	return ""
}

// localHostPythonCandidates lists explicit overrides, project .venv, and PATH Python interpreters in priority order.
func localHostPythonCandidates(a *application, bundleDir string) []string {
	raw := []string{
		strings.TrimSpace(a.pythonFlag),
		strings.TrimSpace(a.system.getenv("HARNEST_PYTHON")),
		filepath.Join(bundleDir, ".venv", "bin", "python"),
		filepath.Join(bundleDir, ".venv", "bin", "python3"),
		filepath.Join(bundleDir, ".venv", "Scripts", "python.exe"),
	}
	var out []string
	seen := make(map[string]struct{})
	for _, c := range raw {
		// Skip empty or nonexistent candidate paths.
		if c != "" && fileExists(c) {
			addUniqueCandidate(&out, seen, c)
		}
	}
	for _, name := range []string{"python3", "python"} {
		// Append PATH-resolved Python executables after explicit and venv paths.
		if p, err := a.system.lookPath(name); err == nil && p != "" {
			addUniqueCandidate(&out, seen, p)
		}
	}
	return out
}

// addUniqueCandidate appends path to out only once.
func addUniqueCandidate(out *[]string, seen map[string]struct{}, path string) {
	// Deduplicate repeated interpreter paths across env, venv, and PATH lookups.
	if _, exists := seen[path]; exists {
		return
	}
	seen[path] = struct{}{}
	*out = append(*out, path)
}

// mergePlaygroundCustomRoutes converts devstudio and connectors route slices into httpserver.CustomRoute entries.
func mergePlaygroundCustomRoutes(
	studioRoutes []devstudio.Route,
	connectorRoutes []connectors.Route,
) []httpserver.CustomRoute {
	out := make([]httpserver.CustomRoute, 0, len(studioRoutes)+len(connectorRoutes))
	for _, route := range studioRoutes {
		out = append(out, httpserver.CustomRoute{
			Pattern: route.Pattern,
			Handler: route.Handler,
		})
	}
	for _, route := range connectorRoutes {
		out = append(out, httpserver.CustomRoute{
			Pattern: route.Pattern,
			Handler: route.Handler,
		})
	}
	return out
}

// resolveDynamicCronManager extracts a live dynamicCronManager from holder.Work via optional interface assertion.
func resolveDynamicCronManager(holder *nativeRuntimeHolder) dynamicCronManager {
	rt := holder.get()
	if rt == nil || rt.Runtime == nil || rt.Work == nil {
		return nil
	}
	mgr, _ := rt.Work.(dynamicCronManager)
	return mgr
}

// resolveSkillReviewManager extracts the live skillReviewManager from holder.Runtime when skill learning is enabled.
func resolveSkillReviewManager(holder *nativeRuntimeHolder) (skillReviewManager, *goruntime.WiredRuntime) {
	rt := holder.get()
	// Treat nil runtimes or disabled skill learning stores as unavailable (HTTP 503).
	if rt == nil || rt.Runtime == nil || rt.SkillLearning == nil {
		return nil, nil
	}
	var raw any = rt.Runtime
	mgr, ok := raw.(skillReviewManager)
	// Skip runtimes that do not implement the full SkillReview lifecycle interface.
	if !ok {
		return nil, nil
	}
	return mgr, rt
}

// buildDynamicCronRoutes mounts live dynamic-cron administration endpoints backed by work.Scheduler.
func buildDynamicCronRoutes(holder *nativeRuntimeHolder) []httpserver.CustomRoute {
	return []httpserver.CustomRoute{
		{Pattern: "GET /_harnest/work/dynamic-crons", Handler: handleListDynamicCrons(holder)},
		{Pattern: "POST /_harnest/work/dynamic-crons", Handler: handleAddDynamicCron(holder)},
		{Pattern: "PUT /_harnest/work/dynamic-crons/{id}", Handler: handleUpdateDynamicCron(holder)},
		{Pattern: "POST /_harnest/work/dynamic-crons/{id}/pause", Handler: handlePauseDynamicCron(holder)},
		{Pattern: "POST /_harnest/work/dynamic-crons/{id}/resume", Handler: handleResumeDynamicCron(holder)},
		{Pattern: "DELETE /_harnest/work/dynamic-crons/{id}", Handler: handleDeleteDynamicCron(holder)},
	}
}

// handleListDynamicCrons returns all dynamic cron entries registered on the live scheduler.
func handleListDynamicCrons(holder *nativeRuntimeHolder) http.HandlerFunc {
	return func(w http.ResponseWriter, _ *http.Request) {
		mgr := resolveDynamicCronManager(holder)
		if mgr == nil {
			writeJSONDetail(w, http.StatusServiceUnavailable, "dynamic cron scheduler unavailable")
			return
		}
		items := mgr.ListDynamicCrons()
		if items == nil {
			items = []work.DynamicCronState{}
		}
		writeJSONResponse(w, http.StatusOK, map[string]any{"items": items})
	}
}

// handleAddDynamicCron registers a new dynamic cron on the live scheduler.
func handleAddDynamicCron(holder *nativeRuntimeHolder) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		mgr := resolveDynamicCronManager(holder)
		if mgr == nil {
			writeJSONDetail(w, http.StatusServiceUnavailable, "dynamic cron scheduler unavailable")
			return
		}
		var spec work.DynamicCronSpec
		if err := json.NewDecoder(r.Body).Decode(&spec); err != nil {
			writeJSONDetail(w, http.StatusBadRequest, "invalid dynamic cron JSON")
			return
		}
		state, err := mgr.AddDynamicCron(spec)
		if err != nil {
			writeJSONDetail(w, http.StatusBadRequest, err.Error())
			return
		}
		writeJSONResponse(w, http.StatusCreated, state)
	}
}

// handleUpdateDynamicCron updates an existing dynamic cron entry on the live scheduler.
func handleUpdateDynamicCron(holder *nativeRuntimeHolder) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		mgr := resolveDynamicCronManager(holder)
		if mgr == nil {
			writeJSONDetail(w, http.StatusServiceUnavailable, "dynamic cron scheduler unavailable")
			return
		}
		var spec work.DynamicCronSpec
		if err := json.NewDecoder(r.Body).Decode(&spec); err != nil {
			writeJSONDetail(w, http.StatusBadRequest, "invalid dynamic cron JSON")
			return
		}
		state, err := mgr.UpdateDynamicCron(r.PathValue("id"), spec)
		writeCronMutationResult(w, state, err)
	}
}

// handlePauseDynamicCron pauses a dynamic cron job so subsequent ticks skip it.
func handlePauseDynamicCron(holder *nativeRuntimeHolder) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		mgr := resolveDynamicCronManager(holder)
		if mgr == nil {
			writeJSONDetail(w, http.StatusServiceUnavailable, "dynamic cron scheduler unavailable")
			return
		}
		state, err := mgr.PauseDynamicCron(r.PathValue("id"))
		writeCronMutationResult(w, state, err)
	}
}

// handleResumeDynamicCron resumes a paused dynamic cron job.
func handleResumeDynamicCron(holder *nativeRuntimeHolder) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		mgr := resolveDynamicCronManager(holder)
		if mgr == nil {
			writeJSONDetail(w, http.StatusServiceUnavailable, "dynamic cron scheduler unavailable")
			return
		}
		state, err := mgr.ResumeDynamicCron(r.PathValue("id"))
		writeCronMutationResult(w, state, err)
	}
}

// handleDeleteDynamicCron removes a dynamic cron job from the live scheduler.
func handleDeleteDynamicCron(holder *nativeRuntimeHolder) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		mgr := resolveDynamicCronManager(holder)
		if mgr == nil {
			writeJSONDetail(w, http.StatusServiceUnavailable, "dynamic cron scheduler unavailable")
			return
		}
		err := mgr.DeleteDynamicCron(r.PathValue("id"))
		if errors.Is(err, work.ErrCronNotFound) {
			writeJSONDetail(w, http.StatusNotFound, err.Error())
			return
		}
		if err != nil {
			writeJSONDetail(w, http.StatusBadRequest, err.Error())
			return
		}
		w.WriteHeader(http.StatusNoContent)
	}
}

// writeCronMutationResult maps dynamic cron errors to 404/400 and writes state JSON on success.
func writeCronMutationResult(w http.ResponseWriter, state work.DynamicCronState, err error) {
	if errors.Is(err, work.ErrCronNotFound) {
		writeJSONDetail(w, http.StatusNotFound, err.Error())
		return
	}
	if err != nil {
		writeJSONDetail(w, http.StatusBadRequest, err.Error())
		return
	}
	writeJSONResponse(w, http.StatusOK, state)
}

// buildSkillLearningRoutes exposes the full SkillReview lifecycle HTTP endpoints for learned skills.
func buildSkillLearningRoutes(holder *nativeRuntimeHolder) []httpserver.CustomRoute {
	return []httpserver.CustomRoute{
		{Pattern: "GET /_harnest/skills/learning", Handler: handleListSkillCandidates(holder)},
		{Pattern: "GET /_harnest/skills/learning/{id}", Handler: handleGetSkillCandidate(holder)},
		{Pattern: "POST /_harnest/skills/learning", Handler: handleProposeSkillCandidate(holder)},
		{Pattern: "POST /_harnest/skills/learning/{id}/evaluate", Handler: handleEvaluateSkillCandidate(holder)},
		{Pattern: "POST /_harnest/skills/learning/{id}/approve", Handler: handleSkillCandidateAction(holder, skillActionApprove)},
		{Pattern: "POST /_harnest/skills/learning/{id}/reject", Handler: handleSkillCandidateAction(holder, skillActionReject)},
		{Pattern: "POST /_harnest/skills/learning/{id}/rollback", Handler: handleSkillCandidateAction(holder, skillActionRollback)},
		{Pattern: "POST /_harnest/skills/learning/{id}/retire", Handler: handleSkillCandidateAction(holder, skillActionRetire)},
	}
}

// resolveSkillSubject prefers an explicit JSON body subject and falls back to the query parameter.
func resolveSkillSubject(r *http.Request, bodySubject string) string {
	// Prefer body subject over URL query when callers specify it in JSON payloads.
	if trimmed := strings.TrimSpace(bodySubject); trimmed != "" {
		return trimmed
	}
	return strings.TrimSpace(r.URL.Query().Get("subject"))
}

// handleListSkillCandidates lists skill candidates for a subject filtered by optional status query.
func handleListSkillCandidates(holder *nativeRuntimeHolder) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		mgr, _ := resolveSkillReviewManager(holder)
		// Return 503 when the runtime or skill review store is unavailable.
		if mgr == nil {
			writeJSONDetail(w, http.StatusServiceUnavailable, "skill learning review unavailable")
			return
		}
		items, err := mgr.SkillReviewList(r.Context(), resolveSkillSubject(r, ""))
		if err != nil {
			writeJSONDetail(w, http.StatusBadRequest, err.Error())
			return
		}
		items = filterSkillCandidatesByStatus(items, strings.TrimSpace(r.URL.Query().Get("status")))
		writeJSONResponse(w, http.StatusOK, map[string]any{"items": items})
	}
}

// filterSkillCandidatesByStatus filters candidates case-insensitively and always returns a non-nil slice.
func filterSkillCandidatesByStatus(items []skills.SkillCandidate, status string) []skills.SkillCandidate {
	out := make([]skills.SkillCandidate, 0, len(items))
	for _, cand := range items {
		// Retain only candidates matching the requested status filter when supplied.
		if status != "" && !strings.EqualFold(cand.Status, status) {
			continue
		}
		out = append(out, cand)
	}
	return out
}

// handleGetSkillCandidate fetches a single skill candidate version by ID and optional subject.
func handleGetSkillCandidate(holder *nativeRuntimeHolder) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		mgr, _ := resolveSkillReviewManager(holder)
		if mgr == nil {
			writeJSONDetail(w, http.StatusServiceUnavailable, "skill learning review unavailable")
			return
		}
		cand, found, err := mgr.SkillReviewGet(r.Context(), resolveSkillSubject(r, ""), r.PathValue("id"))
		if err != nil {
			writeJSONDetail(w, http.StatusBadRequest, err.Error())
			return
		}
		// Signal unknown candidate version IDs explicitly with HTTP 404.
		if !found {
			writeJSONDetail(w, http.StatusNotFound, "skill candidate not found")
			return
		}
		writeJSONResponse(w, http.StatusOK, cand)
	}
}

// handleProposeSkillCandidate drafts a new learned skill candidate via SkillReviewPropose.
func handleProposeSkillCandidate(holder *nativeRuntimeHolder) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		mgr, _ := resolveSkillReviewManager(holder)
		if mgr == nil {
			writeJSONDetail(w, http.StatusServiceUnavailable, "skill learning review unavailable")
			return
		}
		var body skillProposeBody
		if err := json.NewDecoder(r.Body).Decode(&body); err != nil {
			writeJSONDetail(w, http.StatusBadRequest, "invalid skill candidate JSON")
			return
		}
		cand, err := mgr.SkillReviewPropose(r.Context(), resolveSkillSubject(r, body.Subject), body.SkillCandidate)
		if err != nil {
			writeJSONDetail(w, http.StatusBadRequest, err.Error())
			return
		}
		writeJSONResponse(w, http.StatusCreated, cand)
	}
}

// handleEvaluateSkillCandidate runs paired baseline-vs-assisted evaluation on one candidate version.
func handleEvaluateSkillCandidate(holder *nativeRuntimeHolder) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		mgr, _ := resolveSkillReviewManager(holder)
		if mgr == nil {
			writeJSONDetail(w, http.StatusServiceUnavailable, "skill learning review unavailable")
			return
		}
		var body skillEvaluateBody
		if err := json.NewDecoder(r.Body).Decode(&body); err != nil {
			writeJSONDetail(w, http.StatusBadRequest, "invalid skill evaluation JSON")
			return
		}
		// Reject evaluation requests without paired outcome maps so scores cannot be fabricated.
		if body.Baseline == nil && body.Assisted == nil {
			writeJSONDetail(w, http.StatusBadRequest, "baseline or assisted scenario results required")
			return
		}
		runner := func(_ context.Context, caseID string, doc *contract.SkillDocument) (bool, error) {
			if doc == nil {
				return body.Baseline[caseID], nil
			}
			return body.Assisted[caseID], nil
		}
		evalRes, err := mgr.SkillReviewEvaluate(r.Context(), resolveSkillSubject(r, body.Subject), r.PathValue("id"), body.Cases, runner)
		if err != nil {
			writeJSONDetail(w, http.StatusBadRequest, err.Error())
			return
		}
		writeJSONResponse(w, http.StatusOK, evalRes)
	}
}

// handleSkillCandidateAction executes approve, reject, rollback, or retire transitions on one candidate version.
func handleSkillCandidateAction(holder *nativeRuntimeHolder, action skillAction) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		mgr, rt := resolveSkillReviewManager(holder)
		if mgr == nil {
			writeJSONDetail(w, http.StatusServiceUnavailable, "skill learning review unavailable")
			return
		}
		var body skillSubjectBody
		// Allow empty POST bodies when callers rely on agent scope or query parameters.
		if r.Body != nil && r.ContentLength != 0 {
			_ = json.NewDecoder(r.Body).Decode(&body)
		}
		subject := resolveSkillSubject(r, body.Subject)
		cand, err := executeSkillAction(r.Context(), mgr, rt, action, subject, r.PathValue("id"))
		if err != nil {
			writeJSONDetail(w, http.StatusBadRequest, err.Error())
			return
		}
		writeJSONResponse(w, http.StatusOK, cand)
	}
}

// executeSkillAction dispatches one SkillReview transition and ensures lazy loader activation after approve.
func executeSkillAction(
	ctx context.Context,
	mgr skillReviewManager,
	rt *goruntime.WiredRuntime,
	action skillAction,
	subject, version string,
) (skills.SkillCandidate, error) {
	switch action {
	case skillActionApprove:
		cand, err := mgr.SkillReviewApprove(ctx, subject, version)
		if err != nil {
			return skills.SkillCandidate{}, err
		}
		ensureLearnedSkillsActivated(rt, subject)
		return cand, nil
	case skillActionReject:
		return mgr.SkillReviewReject(ctx, subject, version)
	case skillActionRollback:
		return mgr.SkillReviewRollback(ctx, subject, version)
	case skillActionRetire:
		return mgr.SkillReviewRetire(ctx, subject, version)
	default:
		return skills.SkillCandidate{}, errors.New("unsupported skill review action")
	}
}

// ensureLearnedSkillsActivated mounts the learned skill source lazily when the runtime had no static skills loader.
func ensureLearnedSkillsActivated(rt *goruntime.WiredRuntime, subject string) {
	// Skip when SkillReviewApprove already mounted onto an existing loader or runtime metadata is absent.
	if rt == nil || rt.Runtime == nil || rt.Skills != nil || rt.Document == nil {
		return
	}
	var raw any = rt.Runtime
	if act, ok := raw.(skillLoaderActivator); ok {
		_, _ = act.ActivateLearnedSkills(subject)
	}
}

// writeJSONDetail encodes a JSON error response matching the server {"detail": ...} convention.
func writeJSONDetail(w http.ResponseWriter, code int, detail string) {
	writeJSONResponse(w, code, map[string]string{"detail": detail})
}

// writeJSONResponse writes a UTF-8 JSON payload with the specified HTTP status code.
func writeJSONResponse(w http.ResponseWriter, code int, payload any) {
	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(code)
	_ = json.NewEncoder(w).Encode(payload)
}
