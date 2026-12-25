// Wires Playground Builder, Studio, MCP, Connectors, dynamic crons, and skill-learning review routes into native `harnest serve`.
package main

import (
	"context"
	"encoding/json"
	"errors"
	"net/http"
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

// skillAction enumerates mutating SkillReview lifecycle transitions mounted under /_harnest/skills/learning/{id}/.
type skillAction string

const (
	skillActionApprove  skillAction = "approve"
	skillActionReject   skillAction = "reject"
	skillActionRollback skillAction = "rollback"
	skillActionRetire   skillAction = "retire"
)

// skillEvaluateBody carries scenario IDs and paired baseline/assisted pass maps for HTTP evaluation.
type skillEvaluateBody struct {
	Cases    []string        `json:"cases"`
	Baseline map[string]bool `json:"baseline"`
	Assisted map[string]bool `json:"assisted"`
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
	isSourceWorkspace := strings.TrimSpace(bundle.Directory) != ""
	editable := reload && isSourceWorkspace
	evalWorkspace := ""
	// Match plain `harnest serve`: root eval suite capture remains writable even outside `--reload`.
	if !editable && isSourceWorkspace {
		evalWorkspace = bundle.Directory
	}
	store := devstudio.NewStore(devstudio.Config{
		ProjectDir:    bundle.Directory,
		Editable:      editable,
		EvalWorkspace: evalWorkspace,
		Document:      doc,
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

// liveSkillLearning returns the running agent's learned skills. It answers with 503 when the feature is off.
func liveSkillLearning(holder *nativeRuntimeHolder, w http.ResponseWriter) (*skills.LearningStore, bool) {
	rt := holder.get()
	if rt == nil || rt.Runtime == nil || rt.SkillLearning == nil {
		writeJSONDetail(w, http.StatusServiceUnavailable, "skill learning review unavailable")
		return nil, false
	}
	return rt.SkillLearning, true
}

// liveSkillReviews opens the catalogs of every user, or only of those that the query names. It answers failures itself.
func liveSkillReviews(holder *nativeRuntimeHolder, w http.ResponseWriter, r *http.Request) ([]*skills.SkillReview, bool) {
	learning, ok := liveSkillLearning(holder, w)
	if !ok {
		return nil, false
	}
	catalogs, err := learning.Catalogs(r.Context(), r.URL.Query()["user"]...)
	if err != nil {
		writeJSONDetail(w, http.StatusBadRequest, err.Error())
		return nil, false
	}
	return catalogs, true
}

// liveSkillVersion opens the catalog that holds the version in the path. It answers failures itself.
func liveSkillVersion(holder *nativeRuntimeHolder, w http.ResponseWriter, r *http.Request) (*skills.SkillReview, bool) {
	catalogs, ok := liveSkillReviews(holder, w, r)
	if !ok {
		return nil, false
	}
	review, err := skills.FindVersion(r.Context(), catalogs, r.PathValue("id"))
	if err != nil {
		writeJSONDetail(w, http.StatusBadRequest, err.Error())
		return nil, false
	}
	// Signal unknown candidate version IDs explicitly with HTTP 404.
	if review == nil {
		writeJSONDetail(w, http.StatusNotFound, "skill candidate not found")
		return nil, false
	}
	return review, true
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

// handleListSkillCandidates lists skill candidates filtered by optional status query.
func handleListSkillCandidates(holder *nativeRuntimeHolder) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		catalogs, ok := liveSkillReviews(holder, w, r)
		if !ok {
			return
		}
		items, err := listLearnedSkills(r.Context(), catalogs)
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

// handleGetSkillCandidate fetches a single skill candidate version by ID.
func handleGetSkillCandidate(holder *nativeRuntimeHolder) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		review, ok := liveSkillVersion(holder, w, r)
		if !ok {
			return
		}
		cand, _, err := review.Get(r.Context(), r.PathValue("id"))
		if err != nil {
			writeJSONDetail(w, http.StatusBadRequest, err.Error())
			return
		}
		writeJSONResponse(w, http.StatusOK, cand)
	}
}

// handleProposeSkillCandidate drafts a new learned skill candidate for review, for everyone or for the user in the query.
func handleProposeSkillCandidate(holder *nativeRuntimeHolder) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		learning, ok := liveSkillLearning(holder, w)
		if !ok {
			return
		}
		review := learning.Review()
		if user := r.URL.Query().Get("user"); user != "" {
			review = learning.ReviewFor(user)
			// Storing it for everyone instead would release it to the wrong people.
			if review == nil || review.Owner().User == "" {
				writeJSONDetail(w, http.StatusBadRequest, "this agent keeps no separate skills for that user")
				return
			}
		}
		var body skills.SkillCandidate
		if err := json.NewDecoder(r.Body).Decode(&body); err != nil {
			writeJSONDetail(w, http.StatusBadRequest, "invalid skill candidate JSON")
			return
		}
		cand, err := review.ProposeDraft(r.Context(), body)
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
		review, ok := liveSkillVersion(holder, w, r)
		if !ok {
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
		evalRes, err := review.Evaluate(r.Context(), r.PathValue("id"), body.Cases, runner)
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
		catalogs, ok := liveSkillReviews(holder, w, r)
		if !ok {
			return
		}
		cand, err := applySkillLearningAction(r.Context(), catalogs, string(action), r.PathValue("id"))
		if err != nil {
			writeJSONDetail(w, http.StatusBadRequest, err.Error())
			return
		}
		writeJSONResponse(w, http.StatusOK, cand)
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
