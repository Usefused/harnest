// Connects the decision model and the features that learn from finished runs.
package goruntime

import (
	"context"
	"net/http"
	"time"

	"harnest.dev/harnest/internal/agentir"
	"harnest.dev/harnest/internal/goruntime/contract"
	"harnest.dev/harnest/internal/goruntime/decisions"
	"harnest.dev/harnest/internal/goruntime/evals"
	"harnest.dev/harnest/internal/goruntime/lifecycle"
	"harnest.dev/harnest/internal/goruntime/llm"
	"harnest.dev/harnest/internal/goruntime/skills"
	features "harnest.dev/harnest/internal/nativefeatures"
)

// addEvals turns on scoring of finished runs.
func (f *lifecycleFeatures) addEvals() {
	if !features.EvalsImprovement || !f.start(agentir.FeatureEvalsImprovement) {
		return
	}
	scorer := lifecycle.NewEvals(f.steps, f.sessions, f.rt.DecisionProvider, f.rt.Evals, f.rt.exportScores())
	f.jobs = append(f.jobs, backgroundJob{name: agentir.FeatureEvalsImprovement, run: scorer.Score})
}

// addSkills turns on learning from repeated workflows.
func (f *lifecycleFeatures) addSkills() {
	if !features.SkillsImprovement || !f.start(agentir.FeatureSkillsImprovement) {
		return
	}
	learner := lifecycle.NewSkills(f.steps, f.sessions, f.small, f.rt.DecisionProvider, func(job lifecycle.Job) (*skills.SkillReview, error) {
		return f.rt.requireSkillReview(job.Subject)
	})
	f.jobs = append(f.jobs, backgroundJob{name: agentir.FeatureSkillsImprovement, run: learner.Learn})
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
			},
		}, 3, 100*time.Millisecond)
	}
}

// recordsScores reports whether evals_improvement needs somewhere to keep its scores.
func (r *Runtime) recordsScores() bool {
	_, declared := r.Document.Feature(agentir.FeatureEvalsImprovement)
	return features.EvalsImprovement && declared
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

// learningPolicy returns the skill-learning policy, including the default that skills_improvement needs.
func (r *Runtime) learningPolicy() *agentir.LearningRuntimeSpec {
	policy := r.Document.Runtime.Learning
	spec, declared := r.Document.Feature(agentir.FeatureSkillsImprovement)
	// Without the feature, the project's own policy is all there is.
	if !features.SkillsImprovement || !declared || learningSkillsEnabled(policy) {
		return policy
	}
	out := agentir.LearningRuntimeSpec{}
	if policy != nil {
		out = *policy
	}
	out.SkillsEnabled = true
	// A person approves every draft. Harnest has no evaluation runner yet, so requiring one would block them all.
	out.Approval, out.Evaluation = "required", "optional"
	if out.MinSuccessfulRuns == 0 {
		out.MinSuccessfulRuns = lifecycle.SimilarRuns(spec)
	}
	return &out
}

// learningSubject returns the owner of the skill catalogue for a run, which is empty when the whole agent shares it.
func (r *Runtime) learningSubject(principal contract.Principal) string {
	if !features.SkillsImprovement {
		return ""
	}
	owner, err := skills.ResolveSubject(r.learningScope(), principal)
	// The review then reports that this scope needs an owner.
	if err != nil {
		return ""
	}
	return owner
}
