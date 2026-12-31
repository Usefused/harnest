// Connects the decision model and the features that learn from finished runs.
package goruntime

import (
	"context"
	"net/http"
	"strings"
	"time"

	"harnest.dev/harnest/internal/agentir"
	"harnest.dev/harnest/internal/goruntime/contract"
	"harnest.dev/harnest/internal/goruntime/decisions"
	"harnest.dev/harnest/internal/goruntime/evals"
	"harnest.dev/harnest/internal/goruntime/lifecycle"
	"harnest.dev/harnest/internal/goruntime/llm"
	features "harnest.dev/harnest/internal/nativefeatures"
)

// addEvals turns on scoring of finished runs unless HARNEST_EVAL_ONLINE=off disables online evaluation.
func (f *lifecycleFeatures) addEvals() {
	// Respect HARNEST_EVAL_ONLINE=off so disabling online evaluation suppresses background evals_improvement too.
	if !evals.LoadEnvConfig().OnlineEnabled || !features.EvalsImprovement || !f.start(agentir.FeatureEvalsImprovement) {
		return
	}
	// A store of the host application may not count calls. The limit then holds for this process only.
	budget, counts := f.rt.Evals.(contract.EvalBudgetStore)
	if !counts {
		budget = evals.NewMemoryStore()
	}
	model, _ := f.rt.roleModel(agentir.RoleDecision)
	scorer := lifecycle.NewEvals(lifecycle.EvalsConfig{
		Steps: f.steps, Sessions: f.sessions, Decider: f.rt.DecisionProvider, Records: f.rt.Evals, Budget: budget,
		Export: f.rt.exportScores(), Model: strings.TrimSpace(model.Provider + " " + model.Model),
	})
	f.evaluator = scorer
	f.jobs = append(f.jobs, backgroundJob{name: agentir.FeatureEvalsImprovement, run: scorer.Score})
}

// addSkills turns on learning from repeated workflows.
func (f *lifecycleFeatures) addSkills() {
	if !features.SkillsImprovement || !f.start(agentir.FeatureSkillsImprovement) {
		return
	}
	learner := lifecycle.NewSkills(lifecycle.SkillsConfig{
		Agent: f.rt.entryAgentName(), Steps: f.steps, Sessions: f.sessions, Small: f.small,
		Decider: f.rt.DecisionProvider, Review: f.rt.skillReviewFor, Known: f.rt.entryAgentSkills,
	})
	f.learnsSkills = true
	// One run at a time, so two runs never race to propose the same skill.
	f.jobs = append(f.jobs, backgroundJob{name: agentir.FeatureSkillsImprovement, run: learner.Learn, serial: true})
}

// Evaluator returns the project's evaluator, or nil when evals_improvement is off or idle.
func (r *Runtime) Evaluator() *lifecycle.Evals {
	if r == nil || r.features == nil {
		return nil
	}
	return r.features.evaluator
}

// exportScores sends scores to the project's evaluation exporter, when it has one.
func (r *Runtime) exportScores() lifecycle.ExportScores {
	if r.EvalExporter == nil {
		return nil
	}
	return func(ctx context.Context, rec contract.EvalCaptureRecord) error {
		return evals.DeliverExport(ctx, r.EvalExporter, evals.ExportEvent{
			EventID: rec.ID, Kind: agentir.FeatureEvalsImprovement, OccurredAt: rec.CreatedAt,
			Payload: map[string]any{
				"response_id": rec.ResponseID, "session_id": rec.SessionID, "user_id": rec.UserID, "scores": rec.Scores,
				"versions": rec.Metadata["versions"], "pass_score": rec.Metadata["pass_score"],
				"scheduled": rec.Metadata["scheduled"],
			},
		}, 3, 100*time.Millisecond)
	}
}

// recordsScores reports whether evals_improvement needs somewhere to keep its scores.
func (r *Runtime) recordsScores() bool {
	_, declared := r.Document.Feature(agentir.FeatureEvalsImprovement)
	return features.EvalsImprovement && declared
}

// scoreStorageNote warns when scores would be lost with the process.
func (r *Runtime) scoreStorageNote() string {
	if _, memory := r.Evals.(*evals.MemoryStore); memory && features.EvalsImprovement {
		return ", but scores are lost on restart until spec.storage.evals names a database"
	}
	return ""
}

// roleRequestTimeout bounds one request to a dedicated decision service.
const roleRequestTimeout = 60 * time.Second

// initDecisionModel connects the decision model unless the host application supplied a provider.
func (r *Runtime) initDecisionModel(opts BuildOptions) error {
	if !features.DecisionModel || r.DecisionProvider != nil {
		return nil
	}
	cfg, problem := r.roleModel(agentir.RoleDecision)
	// Decisions stay unavailable, as they are in projects without such a model.
	if problem != "" {
		return nil
	}
	if cfg.APIStyle == agentir.APIStyleJEV {
		provider, err := r.decisionService(cfg, opts)
		if err != nil {
			return err
		}
		r.DecisionProvider = provider
		return nil
	}
	r.attachRoleLifecycle(agentir.RoleDecision, &cfg, opts)
	r.DecisionProvider = decisions.NewModelProvider(r.modelClient(opts), cfg)
	return nil
}

// decisionService connects a dedicated decision service.
func (r *Runtime) decisionService(cfg llm.ModelConfig, opts BuildOptions) (contract.DecisionProvider, error) {
	shared := opts.HTTPClient
	if shared == nil {
		shared = &http.Client{Timeout: roleRequestTimeout}
	}
	client, err := llm.CertifiedClient(shared, cfg)
	if err != nil {
		return nil, err
	}
	headers := map[string]string{}
	if cfg.APIKey != "" {
		headers["Authorization"] = "Bearer " + cfg.APIKey
	}
	for name, value := range cfg.Headers {
		headers[name] = value
	}
	return decisions.NewJEVProvider(cfg.BaseURL,
		decisions.WithHTTPClient(client), decisions.WithHeaders(headers), decisions.WithURLChecker(r.outboundURLChecker()))
}
