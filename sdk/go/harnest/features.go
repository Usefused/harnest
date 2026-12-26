// Turns on Harnest's lifecycle features: memory, compaction, online evals and learning skills from workflows.
package harnest

import (
	"context"
	"errors"
	"fmt"
	"reflect"
	"strings"
)

// RegisterSmallModel connects the model that finds what to remember, and writes summaries and skill drafts.
func RegisterSmallModel(m *Model) { DefaultRegistry().registerRole("small", m) }

// RegisterDecisionModel connects the model that answers yes/no and choice questions about finished runs.
func RegisterDecisionModel(m *Model) { DefaultRegistry().registerRole("decision", m) }

// RegisterMemory connects the project's own memory. Harnest stores nothing: Save receives what was found, and what Load
// returns is added to the user's message. Either may be left out.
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

// Who shares learned skills.
const (
	// ScopeAgent gives every learned skill to everyone who uses the agent. This is the default.
	ScopeAgent = "agent"
	// ScopeUser keeps the learned skills of each signed-in user separate.
	ScopeUser = "user"
)

// MemoryConfig says what a memory is in this project and connects the functions that store and return it.
type MemoryConfig struct {
	// Capture names each kind of detail and describes it for the small model, which looks for nothing else.
	// It is required with Save, unless Extract is your own function.
	Capture map[string]string
	// IdleMinutes is how long a conversation rests before the remaining turns are read. The default is 30.
	IdleMinutes float64
	// MaxBytes limits what Load adds to one run. The default is 4000.
	MaxBytes int

	// When says whether it is time to read the new part of a conversation. The default is EveryTurns(10).
	When func(ctx context.Context, p MemoryProgress) (bool, error)
	// Extract finds the details to save. The default is ExtractMemory, which asks the small model. Call it inside your
	// own function to judge or change what it found before Save receives it.
	Extract func(ctx context.Context, in MemoryInput) (MemoryExtract, error)
	// Save is the output hook: store the snapshot where you like. A retry sends the same snapshot again, so write by
	// its ID. Without Save, conversations are never read for memory.
	Save func(ctx context.Context, s MemorySnapshot) error
	// Load is the input hook: return what the agent should know about the user, as text or any JSON value. It runs
	// before each answer, and before Extract so that known details are not found again.
	Load func(ctx context.Context, q MemoryQuery) (any, error)

	// Units names hooks that do a step instead, by step name. They may be written in any language.
	Units map[string]string
}

// CompactionFeature chooses when a conversation is shortened and which function writes the summary.
type CompactionFeature struct {
	// KeepMessages is how many recent messages always stay word for word. The default is 4.
	KeepMessages int

	When      func(ctx context.Context, use ContextUse) (bool, error)
	Summarize func(ctx context.Context, h History) (Summary, error)

	// Units names hooks that do a step instead, by step name. They may be written in any language.
	Units map[string]string
}

// EvalsImprovementConfig chooses which runs are scored, on what, and where the scores go.
// Judge is the project's evaluator: it scores live runs in the background and every case of `harnest test --evals`.
type EvalsImprovementConfig struct {
	// Checks names each yes/no question about a finished run.
	Checks map[string]string
	// PassScore is the lowest score that passes in `harnest test --evals`. The default is 0.5.
	PassScore float64
	// DailyLimit is the most evaluator calls for live runs in one day (UTC), shared by every server that uses the
	// same database. Runs beyond it are stored without scores, with the reason. Zero means no limit.
	DailyLimit int
	// Version is stored with every score, so a jump can be traced to a change of evaluator. Raise it when your own
	// evaluator changes. Without it, the version follows the question, the model and Harnest's instructions.
	Version string

	Select   func(ctx context.Context, run FinishedRun) (bool, error)
	Judge    func(ctx context.Context, run RunToJudge) (Judgement, error)
	OnResult func(ctx context.Context, result EvalResult) error

	// Units names hooks that do a step instead, by step name. They may be written in any language.
	Units map[string]string
}

// SkillsImprovementConfig chooses how repeated workflows become skill drafts.
type SkillsImprovementConfig struct {
	// Scope is ScopeAgent or ScopeUser.
	Scope string

	// Capture picks which finished runs count, and may add Facts for Decide. It returns nil to skip a run.
	Capture func(ctx context.Context, run WorkflowRun) (*Workflow, error)
	// Decide groups similar runs and says when a group is worth a skill, for any reason of your own.
	Decide func(ctx context.Context, in DecideInput) (SkillDecision, error)
	// Draft writes the skill. It returns nil to write nothing.
	Draft func(ctx context.Context, in DraftInput) (*SkillDraft, error)
	// OnProposal decides what happens to the finished draft: SaveProposal, the default, ReleaseSkill, or your own rule.
	OnProposal func(ctx context.Context, p SkillProposal) error

	// Units names hooks that do a step instead, by step name. They may be written in any language.
	Units map[string]string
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
	tokenBindings map[string]*TokenPolicy
	bindings      map[string]IRBindingSpec
	roles         map[string]*Model
	features      map[string]IRFeatureSpec
	units         map[string]*HookUnitDef
	problems      []error
}

// featureStep is one configured step. Its unit is set only when the project replaced the builtin.
type featureStep struct {
	name string
	spec IRStepSpec
	unit *HookUnitDef
}

// RegisterMemory connects the project's own memory on this registry.
func (r *Registry) RegisterMemory(cfg MemoryConfig) {
	r.registerFeature("memory", settings{
		"capture": textMap(cfg.Capture), "idleMinutes": positive(cfg.IdleMinutes), "maxBytes": positive(cfg.MaxBytes),
	}, cfg.Units,
		optionStep("when", cfg.When, option("every_turns", EveryTurns(10))),
		resultStep("extract", "extract_memory", cfg.Extract, ExtractMemory),
		actionStep("save", "", cfg.Save, nil),
		resultStep("load", "", cfg.Load, nil),
	)
}

// RegisterCompaction turns on saved summaries on this registry.
func (r *Registry) RegisterCompaction(cfg CompactionFeature) {
	r.registerFeature("compaction", settings{"keepMessages": positive(cfg.KeepMessages)}, cfg.Units,
		optionStep("when", cfg.When, option("near_context_limit", NearContextLimit(0.8))),
		resultStep("summarize", "summarize_history", cfg.Summarize, SummarizeHistory),
	)
}

// RegisterEvalsImprovement turns on scoring on this registry.
func (r *Registry) RegisterEvalsImprovement(cfg EvalsImprovementConfig) {
	r.registerFeature("evals_improvement", settings{
		"checks": textMap(cfg.Checks), "passScore": positive(cfg.PassScore),
		"dailyLimit": positive(cfg.DailyLimit), "version": text(cfg.Version),
	}, cfg.Units,
		optionStep("select", cfg.Select, option("sample_runs", SampleRuns(0.1))),
		resultStep("judge", "judge_run", cfg.Judge, JudgeRun),
		actionStep("on_result", "record_scores", cfg.OnResult, RecordScores),
	)
}

// RegisterSkillsImprovement turns on learning skills on this registry.
func (r *Registry) RegisterSkillsImprovement(cfg SkillsImprovementConfig) {
	chosen := settings{}
	// The default stays implicit so every SDK compiles the same project to the same document.
	if cfg.Scope != "" && cfg.Scope != ScopeAgent {
		chosen["scope"] = cfg.Scope
	}
	onProposal := actionStep("on_proposal", "save_proposal", cfg.OnProposal, SaveProposal)
	// ReleaseSkill is Harnest's other version of the step.
	if cfg.OnProposal != nil && sameFunction(cfg.OnProposal, ReleaseSkill) {
		onProposal = actionStep("on_proposal", "release_skill", cfg.OnProposal, ReleaseSkill)
	}
	r.registerFeature("skills_improvement", chosen, cfg.Units,
		resultStep("capture", "capture_workflow", cfg.Capture, CaptureWorkflow),
		optionStep("decide", cfg.Decide, option("decide_skill", DecideSkill(5)), option("same_tool_sequence", SameToolSequence(5))),
		resultStep("draft", "draft_skill", cfg.Draft, DraftSkill),
		onProposal,
	)
}

// registerFeature stores a feature and registers a unit for every replaced step.
func (r *Registry) registerFeature(name string, values settings, units map[string]string, steps ...featureStep) {
	// Guard against nil registries.
	if r == nil {
		return
	}
	spec := IRFeatureSpec{Settings: values.present(), Steps: make(map[string]IRStepSpec, len(steps))}
	known := make(map[string]bool, len(steps))
	for _, step := range steps {
		known[step.name] = true
		unit, chosen := units[step.name]
		if chosen {
			r.useUnit(name, &step, unit)
		}
		// Harnest has no version of this step, so it stays off until the project connects a function.
		if !chosen && step.unit == nil && step.spec.Builtin == "" {
			continue
		}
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
	for step := range units {
		if !known[step] {
			r.lifecycle.problems = append(r.lifecycle.problems, fmt.Errorf("harnest: %s has no step %q", name, step))
		}
	}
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

// useUnit gives a step to a named hook, which may live in a file of another language.
func (r *Registry) useUnit(feature string, step *featureStep, unit string) {
	// Two functions for one step would leave the author guessing which one ran.
	if step.unit != nil {
		r.mu.Lock()
		defer r.mu.Unlock()
		r.lifecycle.problems = append(r.lifecycle.problems, fmt.Errorf("harnest: %s.%s has both a function and a unit", feature, step.name))
		return
	}
	step.spec = IRStepSpec{Unit: strings.TrimSpace(unit)}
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
	// A provider-only lifecycle file still needs a runtime section.
	if len(r.lifecycle.roles) == 0 && len(r.lifecycle.features) == 0 && len(r.lifecycle.bindings) == 0 {
		return
	}
	// Lifecycle files without an agent.go have no runtime section yet.
	if doc.Runtime == nil {
		doc.Runtime = &IRRuntimeSpec{Python: IRPythonRuntimeSpec{Required: false, Packaging: "none"}}
	}
	doc.Runtime.Bindings = r.lifecycle.bindings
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

// text keeps nil for empty text.
func text(value string) any {
	if strings.TrimSpace(value) == "" {
		return nil
	}
	return strings.TrimSpace(value)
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
	if fn == nil || original != nil && sameFunction(fn, original) {
		return featureStep{name: name, spec: IRStepSpec{Builtin: builtin}}
	}
	return featureStep{name: name, unit: NewHook(func(ctx *Ctx, in In) (any, error) { return fn(ctx, in) })}
}

// actionStep configures a step that only succeeds or fails.
func actionStep[In any](name, builtin string, fn, original func(context.Context, In) error) featureStep {
	if fn == nil || original != nil && sameFunction(fn, original) {
		return featureStep{name: name, spec: IRStepSpec{Builtin: builtin}}
	}
	return featureStep{name: name, unit: NewHook(func(ctx *Ctx, in In) (any, error) { return nil, fn(ctx, in) })}
}

// builtinOption is one of Harnest's versions of a step that takes options, such as EveryTurns(10).
type builtinOption[In, Out any] struct {
	name string
	fn   func(context.Context, In) (Out, error)
}

// option names a builtin that takes options.
func option[In, Out any](name string, fn func(context.Context, In) (Out, error)) builtinOption[In, Out] {
	return builtinOption[In, Out]{name: name, fn: fn}
}

// optionStep configures a step whose builtins take options. The first builtin is the default.
func optionStep[In, Out any](name string, fn func(context.Context, In) (Out, error), builtins ...builtinOption[In, Out]) featureStep {
	if fn == nil {
		fn = builtins[0].fn
	}
	for _, builtin := range builtins {
		if !sameFunction(fn, builtin.fn) {
			continue
		}
		// Harnest's version reports its options instead of running when it is asked through this key.
		var with map[string]any
		var in In
		_, _ = fn(context.WithValue(context.Background(), optionsKey{}, &with), in)
		return featureStep{name: name, spec: IRStepSpec{Builtin: builtin.name, With: with}}
	}
	return resultStep(name, "", fn, nil)
}
