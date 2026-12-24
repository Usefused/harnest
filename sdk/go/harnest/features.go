// Turns on Harnest's lifecycle features: memory, compaction, online evals and learning skills from workflows.
package harnest

import (
	"context"
	"errors"
	"fmt"
	"reflect"
	"strings"
)

// RegisterSmallModel connects the model that writes summaries, memory and skill drafts.
func RegisterSmallModel(m *Model) { DefaultRegistry().registerRole("small", m) }

// RegisterDecisionModel connects the model that answers yes/no and choice questions about finished runs.
func RegisterDecisionModel(m *Model) { DefaultRegistry().registerRole("decision", m) }

// RegisterMemory turns on memory. Steps that are left out use Harnest's version.
func RegisterMemory(cfg MemoryConfig) { DefaultRegistry().RegisterMemory(cfg) }

// RegisterCompaction turns on saved summaries for long conversations. Steps that are left out use Harnest's version.
func RegisterCompaction(cfg CompactionFeature) { DefaultRegistry().RegisterCompaction(cfg) }

// RegisterEvalsImprovement turns on scoring of finished runs. Steps that are left out use Harnest's version.
func RegisterEvalsImprovement(cfg EvalsImprovementConfig) {
	DefaultRegistry().RegisterEvalsImprovement(cfg)
}

// RegisterSkillsImprovement turns on learning skills from repeated workflows. Steps that are left out use Harnest's version.
func RegisterSkillsImprovement(cfg SkillsImprovementConfig) {
	DefaultRegistry().RegisterSkillsImprovement(cfg)
}

// MemoryConfig chooses what memory looks for and which functions do the work.
type MemoryConfig struct {
	// Capture names each kind of detail and describes it for the model.
	Capture map[string]string
	// IdleMinutes is how long a conversation rests before the remaining turns are stored. The default is 30.
	IdleMinutes float64
	// MaxBytes limits what is added to one run. The default is 4000.
	MaxBytes int

	When    func(ctx context.Context, p MemoryProgress) (bool, error)
	Extract func(ctx context.Context, in MemoryInput) (MemoryExtract, error)
	Save    func(ctx context.Context, s MemorySnapshot) error
	Load    func(ctx context.Context, q MemoryQuery) (any, error)
}

// CompactionFeature chooses when a conversation is shortened and which function writes the summary.
type CompactionFeature struct {
	// KeepMessages is how many recent messages always stay word for word. The default is 4.
	KeepMessages int

	When      func(ctx context.Context, use ContextUse) (bool, error)
	Summarize func(ctx context.Context, h History) (Summary, error)
}

// EvalsImprovementConfig chooses which runs are scored, on what, and where the scores go.
type EvalsImprovementConfig struct {
	// Checks names each yes/no question about a finished run.
	Checks map[string]string

	Select   func(ctx context.Context, run FinishedRun) (bool, error)
	Judge    func(ctx context.Context, run RunToJudge) (Judgement, error)
	OnResult func(ctx context.Context, result EvalResult) error
}

// SkillsImprovementConfig chooses how repeated workflows become skill drafts. A person always approves them.
type SkillsImprovementConfig struct {
	// SimilarRuns is how many similar runs a workflow needs before it is drafted. The default is 5.
	SimilarRuns int

	Match      func(ctx context.Context, w WorkflowToMatch) (WorkflowMatch, error)
	Draft      func(ctx context.Context, s SkillToDraft) (SkillDraft, error)
	OnProposal func(ctx context.Context, p SkillProposal) error
}

// IRModelRoles names the models that background work uses.
type IRModelRoles struct {
	Small    string `json:"small,omitempty"`
	Decision string `json:"decision,omitempty"`
}

// IRFeatureSpec is one lifecycle feature in the IR.
type IRFeatureSpec struct {
	Settings map[string]any        `json:"settings,omitempty"`
	Steps    map[string]IRStepSpec `json:"steps,omitempty"`
}

// IRStepSpec names the function that does a step's work: a Harnest builtin or a unit.
type IRStepSpec struct {
	Builtin string         `json:"builtin,omitempty"`
	With    map[string]any `json:"with,omitempty"`
	Unit    string         `json:"unit,omitempty"`
}

// lifecycleRegistry holds the features and background models of a Registry.
type lifecycleRegistry struct {
	roles    map[string]*Model
	features map[string]IRFeatureSpec
	units    map[string]*HookUnitDef
	problems []error
}

// featureStep is one configured step. Its unit is set only when the project replaced the builtin.
type featureStep struct {
	name string
	spec IRStepSpec
	unit *HookUnitDef
}

// RegisterMemory turns on memory on this registry.
func (r *Registry) RegisterMemory(cfg MemoryConfig) {
	r.registerFeature("memory", settings{
		"capture": textMap(cfg.Capture), "idleMinutes": positive(cfg.IdleMinutes), "maxBytes": positive(cfg.MaxBytes),
	},
		triggerStep("when", "every_turns", cfg.When, EveryTurns(10)),
		resultStep("extract", "extract_memory", cfg.Extract, ExtractMemory),
		actionStep("save", "save_memory", cfg.Save, SaveMemory),
		resultStep("load", "load_memory", cfg.Load, LoadMemory),
	)
}

// RegisterCompaction turns on saved summaries on this registry.
func (r *Registry) RegisterCompaction(cfg CompactionFeature) {
	r.registerFeature("compaction", settings{"keepMessages": positive(cfg.KeepMessages)},
		triggerStep("when", "near_context_limit", cfg.When, NearContextLimit(0.8)),
		resultStep("summarize", "summarize_history", cfg.Summarize, SummarizeHistory),
	)
}

// RegisterEvalsImprovement turns on scoring on this registry.
func (r *Registry) RegisterEvalsImprovement(cfg EvalsImprovementConfig) {
	r.registerFeature("evals_improvement", settings{"checks": textMap(cfg.Checks)},
		triggerStep("select", "sample_runs", cfg.Select, SampleRuns(0.1)),
		resultStep("judge", "judge_run", cfg.Judge, JudgeRun),
		actionStep("on_result", "record_scores", cfg.OnResult, RecordScores),
	)
}

// RegisterSkillsImprovement turns on learning skills on this registry.
func (r *Registry) RegisterSkillsImprovement(cfg SkillsImprovementConfig) {
	r.registerFeature("skills_improvement", settings{"similarRuns": positive(cfg.SimilarRuns)},
		resultStep("match", "match_workflow", cfg.Match, MatchWorkflow),
		resultStep("draft", "draft_skill", cfg.Draft, DraftSkill),
		actionStep("on_proposal", "save_proposal", cfg.OnProposal, SaveProposal),
	)
}

// registerFeature stores a feature and registers a unit for every replaced step.
func (r *Registry) registerFeature(name string, values settings, steps ...featureStep) {
	// Guard against nil registries.
	if r == nil {
		return
	}
	spec := IRFeatureSpec{Settings: values.present(), Steps: make(map[string]IRStepSpec, len(steps))}
	for _, step := range steps {
		if step.unit != nil {
			// The name comes from the step, so files may reuse function names.
			step.unit.name = name + "_" + step.name
			step.unit.description = "Runs " + name + "." + step.name + "."
			step.spec = IRStepSpec{Unit: step.unit.name}
			r.RegisterHookUnit(step.unit)
			r.keepStepUnit(step.unit)
		}
		spec.Steps[step.name] = step.spec
	}
	r.mu.Lock()
	defer r.mu.Unlock()
	// Two files that both turn on a feature would silently replace each other.
	if _, exists := r.lifecycle.features[name]; exists {
		r.lifecycle.problems = append(r.lifecycle.problems, fmt.Errorf("harnest: %s is registered more than once", name))
		return
	}
	if r.lifecycle.features == nil {
		r.lifecycle.features = make(map[string]IRFeatureSpec)
	}
	r.lifecycle.features[name] = spec
}

// keepStepUnit remembers a replaced step, so a hook file with the same name is noticed.
func (r *Registry) keepStepUnit(h *HookUnitDef) {
	r.mu.Lock()
	defer r.mu.Unlock()
	if r.lifecycle.units == nil {
		r.lifecycle.units = make(map[string]*HookUnitDef)
	}
	r.lifecycle.units[h.name] = h
}

// registerRole connects a model for background work.
func (r *Registry) registerRole(role string, m *Model) {
	// A nil model has nothing to connect.
	if r == nil || m == nil {
		return
	}
	r.mu.Lock()
	defer r.mu.Unlock()
	if _, exists := r.lifecycle.roles[role]; exists {
		r.lifecycle.problems = append(r.lifecycle.problems, fmt.Errorf("harnest: the %s model is registered more than once", role))
		return
	}
	if r.lifecycle.roles == nil {
		r.lifecycle.roles = make(map[string]*Model)
	}
	r.lifecycle.roles[role] = m
}

// isRoleModel reports whether a model works only in the background. Caller must hold r.mu.
func (r *Registry) isRoleModel(m *Model) bool {
	for _, role := range r.lifecycle.roles {
		if role == m {
			return true
		}
	}
	return false
}

// lifecycleError returns every conflicting registration.
func (r *Registry) lifecycleError() error {
	r.mu.RLock()
	defer r.mu.RUnlock()
	problems := append([]error(nil), r.lifecycle.problems...)
	for name, step := range r.lifecycle.units {
		// Another file took the name and would run instead of the step.
		if r.hookUnits[name] != step {
			problems = append(problems, fmt.Errorf("harnest: hook %q has the name of a lifecycle step", name))
		}
	}
	return errors.Join(problems...)
}

// populateLifecycleLocked writes background models and features into the IR. Caller must hold r.mu.
func (r *Registry) populateLifecycleLocked(doc *IRDocument) {
	if len(r.lifecycle.roles) == 0 && len(r.lifecycle.features) == 0 {
		return
	}
	// Lifecycle files without an agent.go have no runtime section yet.
	if doc.Runtime == nil {
		doc.Runtime = &IRRuntimeSpec{Python: IRPythonRuntimeSpec{Required: false, Packaging: "none"}}
	}
	doc.Runtime.Features = r.lifecycle.features
	for role, m := range r.lifecycle.roles {
		if doc.Models == nil {
			doc.Models = make(map[string]IRModelSpec)
		}
		spec := buildIRModelSpec(m.Config())
		// An agent falls back to a default model name. Background work must stay idle instead.
		spec.Model = m.authored
		doc.Models[m.ID()] = spec
		if doc.Runtime.ModelRoles == nil {
			doc.Runtime.ModelRoles = &IRModelRoles{}
		}
		doc.Runtime.ModelRoles.set(role, m.ID())
	}
}

// set fills one role.
func (m *IRModelRoles) set(role, id string) {
	if role == "small" {
		m.Small = id
		return
	}
	m.Decision = id
}

// settings holds values that may be unset.
type settings map[string]any

// present drops unset values so the runtime applies its defaults.
func (s settings) present() map[string]any {
	out := map[string]any{}
	for name, value := range s {
		if value != nil {
			out[name] = value
		}
	}
	// The IR leaves out an empty section.
	if len(out) == 0 {
		return nil
	}
	return out
}

// textMap keeps nil for an empty map.
func textMap(values map[string]string) any {
	if len(values) == 0 {
		return nil
	}
	out := make(map[string]any, len(values))
	for name, text := range values {
		out[strings.TrimSpace(name)] = strings.TrimSpace(text)
	}
	return out
}

// positive keeps nil for zero. Other values reach the compiler, which reports invalid ones.
func positive[N int | float64](value N) any {
	if value == 0 {
		return nil
	}
	return value
}

// sameFunction reports whether fn is Harnest's own function. Go cannot compare functions, but their code has one address.
func sameFunction(fn, builtin any) bool {
	return reflect.ValueOf(fn).Pointer() == reflect.ValueOf(builtin).Pointer()
}

// resultStep configures a step that returns a value.
func resultStep[In, Out any](name, builtin string, fn, original func(context.Context, In) (Out, error)) featureStep {
	// Harnest's version runs in the runtime itself, without a call into this program.
	if fn == nil || sameFunction(fn, original) {
		return featureStep{name: name, spec: IRStepSpec{Builtin: builtin}}
	}
	return featureStep{name: name, unit: NewHook(func(ctx *Ctx, in In) (any, error) { return fn(ctx, in) })}
}

// actionStep configures a step that only succeeds or fails.
func actionStep[In any](name, builtin string, fn, original func(context.Context, In) error) featureStep {
	if fn == nil || sameFunction(fn, original) {
		return featureStep{name: name, spec: IRStepSpec{Builtin: builtin}}
	}
	return featureStep{name: name, unit: NewHook(func(ctx *Ctx, in In) (any, error) { return nil, fn(ctx, in) })}
}

// triggerStep configures a yes/no step whose builtin takes options, such as EveryTurns(10).
func triggerStep[In any](name, builtin string, fn, original func(context.Context, In) (bool, error)) featureStep {
	if fn == nil {
		fn = original
	}
	if !sameFunction(fn, original) {
		return resultStep(name, builtin, fn, original)
	}
	// Harnest's trigger reports its options instead of running when it is asked through this key.
	var with map[string]any
	var in In
	_, _ = fn(context.WithValue(context.Background(), optionsKey{}, &with), in)
	return featureStep{name: name, spec: IRStepSpec{Builtin: builtin, With: with}}
}
