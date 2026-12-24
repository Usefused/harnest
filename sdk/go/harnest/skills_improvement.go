// Skills improvement: turns workflows the agent keeps repeating into skill proposals, one replaceable step at a time.
package harnest

import (
	"fmt"
	"strings"

	"github.com/usefused/harnest/sdk/go/unit"
)

// Approval rules for publishing a learned skill.
const (
	// ApprovalPerson publishes a skill once a person approves it. This is the default.
	ApprovalPerson = "person"
	// ApprovalEvaluated also requires a passing evaluation before a person can approve.
	ApprovalEvaluated = "evaluated"
	// ApprovalAutomatic publishes a skill as soon as its evaluation passes.
	ApprovalAutomatic = "automatic"
)

const skillsImprovementFeature = "skills_improvement"

// SkillsImprovementConfig chooses who does each step. An empty step uses Harnest's version.
type SkillsImprovementConfig struct {
	// Capture picks which finished runs count.
	Capture CaptureStep
	// Decide groups similar runs and says when a group is worth a skill.
	Decide DecideStep
	// Draft writes the skill.
	Draft DraftStep
	// OnProposal receives the finished draft.
	OnProposal ProposalStep
	// Approval is ApprovalPerson, ApprovalEvaluated or ApprovalAutomatic.
	Approval string
}

// FinishedRun is one completed run, as the capture step sees it.
type FinishedRun struct {
	RunID     string `json:"run_id"`
	SessionID string `json:"session_id"`
	UserID    string `json:"user_id,omitempty"`
	Agent     string `json:"agent"`
	Status    string `json:"status"`
	// Outcome is "succeeded" or "failed" when a tool called ctx.Skills().RecordOutcome, otherwise empty.
	Outcome   string            `json:"outcome,omitempty"`
	Request   string            `json:"request"`
	Answer    string            `json:"answer"`
	ToolCalls []FinishedRunCall `json:"tool_calls"`
}

// FinishedRunCall is one tool the run used. Calls with the same step number ran in parallel.
type FinishedRunCall struct {
	Step      int            `json:"step"`
	Name      string         `json:"name"`
	Arguments map[string]any `json:"arguments,omitempty"`
	Output    string         `json:"output,omitempty"`
	OK        bool           `json:"ok"`
}

// Workflow is the shape of a run: the request and the tools, in order.
type Workflow struct {
	RunID     string `json:"run_id"`
	SessionID string `json:"session_id"`
	Request   string `json:"request"`
	// Steps lists tool names in order. Tools in the same step ran in parallel.
	Steps [][]string `json:"steps"`
}

// WorkflowRef points at one run inside a stored session.
type WorkflowRef struct {
	RunID     string `json:"run_id"`
	SessionID string `json:"session_id"`
}

// WorkflowGroup counts the runs that did the same kind of work.
type WorkflowGroup struct {
	Name  string        `json:"name"`
	Steps [][]string    `json:"steps"`
	Runs  []WorkflowRef `json:"runs"`
	Count int           `json:"count"`
	// Status is open, proposed, published, rejected or retired.
	Status     string `json:"status"`
	ProposalID string `json:"proposal_id,omitempty"`
}

// ExistingSkill is a skill the agent already has.
type ExistingSkill struct {
	Name        string `json:"name"`
	Description string `json:"description"`
}

// DecideInput is what the decide step receives.
type DecideInput struct {
	Workflow Workflow        `json:"workflow"`
	Groups   []WorkflowGroup `json:"groups"`
	Skills   []ExistingSkill `json:"skills"`
}

// SkillDecision places a workflow in a group. An empty group ignores the workflow.
type SkillDecision struct {
	Group  string `json:"group"`
	Create bool   `json:"create"`
	Reason string `json:"reason,omitempty"`
}

// DraftInput is what the draft step receives. Runs whose session was deleted are missing.
type DraftInput struct {
	Group  WorkflowGroup `json:"group"`
	Reason string        `json:"reason,omitempty"`
	Runs   []FinishedRun `json:"runs"`
}

// SkillDraft is a skill waiting for review.
type SkillDraft struct {
	Name         string `json:"name"`
	Description  string `json:"description"`
	Instructions string `json:"instructions"`
}

// SkillProposal is what the last step receives. The step can run twice, so write by ID.
type SkillProposal struct {
	ID string `json:"id"`
	SkillDraft
	Group     string   `json:"group"`
	Reason    string   `json:"reason,omitempty"`
	Tools     []string `json:"tools"`
	Runs      []string `json:"runs"`
	Requested bool     `json:"requested,omitempty"`
}

// CaptureStep is CaptureWorkflow, a CaptureFunc, or HookUnit.
type CaptureStep interface{ captureStep() stepChoice }

// DecideStep is DecideSkill(n), SameToolSequence(n), a DecideFunc, or HookUnit.
type DecideStep interface{ decideStep() stepChoice }

// DraftStep is DraftSkill, a DraftFunc, or HookUnit.
type DraftStep interface{ draftStep() stepChoice }

// ProposalStep is SaveProposal, a ProposalFunc, or HookUnit.
type ProposalStep interface{ proposalStep() stepChoice }

// CaptureFunc returns the workflow of a run, or nil to skip the run.
type CaptureFunc func(ctx *Ctx, run FinishedRun) (*Workflow, error)

// DecideFunc places a workflow in a group and says whether to write a skill now.
type DecideFunc func(ctx *Ctx, in DecideInput) (SkillDecision, error)

// DraftFunc writes the skill, or returns nil to write nothing.
type DraftFunc func(ctx *Ctx, in DraftInput) (*SkillDraft, error)

// ProposalFunc receives the finished draft.
type ProposalFunc func(ctx *Ctx, proposal SkillProposal) error

// HookUnit names a private hook in another lifecycle file, in any language, that does the step.
type HookUnit string

// CaptureWorkflow keeps completed runs that used at least two tools, all of which worked.
var CaptureWorkflow captureWorkflow

// DraftSkill asks the small model to write the skill, without details of individual users.
var DraftSkill draftSkill

// SaveProposal stores the draft for `harnest skills learning approve`.
var SaveProposal saveProposal

// DecideSkill asks the decision model which runs are alike and whether they are worth a skill after n of them.
func DecideSkill(n int) DecideRule {
	return DecideRule{builtin: "decide_skill", runs: n}
}

// SameToolSequence groups runs that used the same tools in the same order. It needs no decision model.
func SameToolSequence(n int) DecideRule {
	return DecideRule{builtin: "same_tool_sequence", runs: n}
}

type (
	captureWorkflow struct{}
	draftSkill      struct{}
	saveProposal    struct{}
)

// DecideRule is one of Harnest's versions of the decide step.
type DecideRule struct {
	builtin string
	runs    int
}

// Run applies Harnest's version from inside your own CaptureFunc.
func (captureWorkflow) Run(ctx *Ctx, run FinishedRun) (*Workflow, error) {
	var out *Workflow
	err := runBuiltinStep(ctx, "capture", stepChoice{}, run, &out)
	return out, err
}

// Run applies Harnest's version from inside your own DecideFunc.
func (d DecideRule) Run(ctx *Ctx, in DecideInput) (SkillDecision, error) {
	var out SkillDecision
	err := runBuiltinStep(ctx, "decide", d.decideStep(), in, &out)
	return out, err
}

// Run applies Harnest's version from inside your own DraftFunc.
func (draftSkill) Run(ctx *Ctx, in DraftInput) (*SkillDraft, error) {
	var out *SkillDraft
	err := runBuiltinStep(ctx, "draft", stepChoice{}, in, &out)
	return out, err
}

// Run applies Harnest's version from inside your own ProposalFunc.
func (saveProposal) Run(ctx *Ctx, proposal SkillProposal) error {
	return runBuiltinStep(ctx, "on_proposal", stepChoice{}, proposal, nil)
}

// runBuiltinStep asks the runtime to run the built-in, because the models and stores live there.
func runBuiltinStep(ctx *Ctx, step string, choice stepChoice, input, out any) error {
	return ctx.RunStep(unit.StepCall{
		Step:    skillsImprovementFeature + "." + step,
		Builtin: choice.builtin,
		With:    choice.with,
		Input:   input,
	}, out)
}

// stepChoice is the resolved owner of a step: a built-in, a named unit, or a function to register as one.
type stepChoice struct {
	builtin string
	with    map[string]any
	unit    string
	hook    *HookUnitDef
}

func (captureWorkflow) captureStep() stepChoice { return stepChoice{builtin: "capture_workflow"} }
func (draftSkill) draftStep() stepChoice        { return stepChoice{builtin: "draft_skill"} }
func (saveProposal) proposalStep() stepChoice   { return stepChoice{builtin: "save_proposal"} }
func (h HookUnit) captureStep() stepChoice      { return stepChoice{unit: string(h)} }
func (h HookUnit) decideStep() stepChoice       { return stepChoice{unit: string(h)} }
func (h HookUnit) draftStep() stepChoice        { return stepChoice{unit: string(h)} }
func (h HookUnit) proposalStep() stepChoice     { return stepChoice{unit: string(h)} }

// decideStep records the threshold so the runtime applies it.
func (d DecideRule) decideStep() stepChoice {
	return stepChoice{builtin: d.builtin, with: map[string]any{"runs": d.runs}}
}

// captureStep wraps the function as a private hook.
func (f CaptureFunc) captureStep() stepChoice {
	return stepChoice{hook: NewHook(func(ctx *Ctx, run FinishedRun) (any, error) {
		flow, err := f(ctx, run)
		// A typed nil would reach the runtime as a value instead of "skip this run".
		if flow == nil {
			return nil, err
		}
		return flow, err
	})}
}

// decideStep wraps the function as a private hook.
func (f DecideFunc) decideStep() stepChoice {
	return stepChoice{hook: NewHook(func(ctx *Ctx, in DecideInput) (any, error) { return f(ctx, in) })}
}

// draftStep wraps the function as a private hook.
func (f DraftFunc) draftStep() stepChoice {
	return stepChoice{hook: NewHook(func(ctx *Ctx, in DraftInput) (any, error) {
		draft, err := f(ctx, in)
		// A typed nil would reach the runtime as an empty skill instead of "write nothing".
		if draft == nil {
			return nil, err
		}
		return draft, err
	})}
}

// proposalStep wraps the function as a private hook.
func (f ProposalFunc) proposalStep() stepChoice {
	return stepChoice{hook: NewHook(func(ctx *Ctx, proposal SkillProposal) (any, error) { return nil, f(ctx, proposal) })}
}

// RegisterSkillsImprovement turns the feature on for the default registry.
func RegisterSkillsImprovement(cfg SkillsImprovementConfig) {
	DefaultRegistry().RegisterSkillsImprovement(cfg)
}

// RegisterSmallModel sets the connection used to write text in the background, such as skill drafts.
func RegisterSmallModel(m *Model) {
	DefaultRegistry().RegisterSmallModel(m)
}

// RegisterDecisionModel sets the connection used to judge and choose in the background.
func RegisterDecisionModel(m *Model) {
	DefaultRegistry().RegisterDecisionModel(m)
}

// RegisterSkillsImprovement turns the feature on.
func (r *Registry) RegisterSkillsImprovement(cfg SkillsImprovementConfig) {
	choices := map[string]stepChoice{
		"capture":     CaptureWorkflow.captureStep(),
		"decide":      DecideSkill(5).decideStep(),
		"draft":       DraftSkill.draftStep(),
		"on_proposal": SaveProposal.proposalStep(),
	}
	if cfg.Capture != nil {
		choices["capture"] = cfg.Capture.captureStep()
	}
	if cfg.Decide != nil {
		choices["decide"] = cfg.Decide.decideStep()
	}
	if cfg.Draft != nil {
		choices["draft"] = cfg.Draft.draftStep()
	}
	if cfg.OnProposal != nil {
		choices["on_proposal"] = cfg.OnProposal.proposalStep()
	}
	spec := IRFeatureSpec{Steps: make(map[string]IRStepSpec, len(choices))}
	// The default stays implicit so every SDK compiles the same project to the same document.
	if cfg.Approval != "" && cfg.Approval != ApprovalPerson {
		spec.Settings = map[string]any{"approval": cfg.Approval}
	}
	for step, choice := range choices {
		spec.Steps[step] = r.registerStep(skillsImprovementFeature+"_"+step, choice)
	}
	r.registerFeature(skillsImprovementFeature, spec)
}

// registerStep names the user's function after its step, so two files can both define a function called save.
func (r *Registry) registerStep(name string, choice stepChoice) IRStepSpec {
	if choice.hook != nil {
		choice.hook.name = name
		r.RegisterHookUnit(choice.hook.Description("Does the " + strings.ReplaceAll(name, "_", " ") + " step."))
		choice.unit = name
	}
	return IRStepSpec{Builtin: choice.builtin, With: choice.with, Unit: choice.unit}
}

// registerFeature records a feature once. A second registration is reported when the project compiles.
func (r *Registry) registerFeature(name string, spec IRFeatureSpec) {
	r.mu.Lock()
	defer r.mu.Unlock()
	if _, exists := r.features[name]; exists {
		r.registrationErr = fmt.Errorf("harnest: %s is registered more than once in lifecycle/; keep one file", name)
		return
	}
	if r.features == nil {
		r.features = make(map[string]IRFeatureSpec)
	}
	r.features[name] = spec
}

// RegisterSmallModel sets the connection used to write text in the background.
func (r *Registry) RegisterSmallModel(m *Model) {
	r.registerModelRole("small", m)
}

// RegisterDecisionModel sets the connection used to judge and choose in the background.
func (r *Registry) RegisterDecisionModel(m *Model) {
	r.registerModelRole("decision", m)
}

// registerModelRole links a role to a model. The model is also registered, so it works in a separate registry too.
func (r *Registry) registerModelRole(role string, m *Model) {
	if m == nil {
		return
	}
	r.RegisterModel(m)
	r.mu.Lock()
	defer r.mu.Unlock()
	if r.modelRoles == nil {
		r.modelRoles = make(map[string]*Model)
	}
	r.modelRoles[role] = m
}

// populateFeaturesLocked writes model roles and features into the document.
func (r *Registry) populateFeaturesLocked(doc *IRDocument, root any) error {
	if r.registrationErr != nil {
		return r.registrationErr
	}
	if len(r.modelRoles)+len(r.features) == 0 {
		return nil
	}
	if doc.Runtime == nil {
		doc.Runtime = &IRRuntimeSpec{Python: IRPythonRuntimeSpec{Packaging: "none"}}
	}
	doc.Runtime.Features = r.features
	for role, m := range r.modelRoles {
		// Without its own ID the model would replace the agent's model, or be replaced by it.
		if agent, ok := root.(*Agent); m.ID() == "default" && (!ok || agent == nil || agent.Config().Model != m) {
			return fmt.Errorf("harnest: give the %s model its own ID, such as %q", role, role)
		}
		if doc.Runtime.ModelRoles == nil {
			doc.Runtime.ModelRoles = make(map[string]string)
		}
		doc.Runtime.ModelRoles[role] = m.ID()
		r.lowerRoleModel(doc, m)
	}
	return nil
}

// lowerRoleModel writes the model, marking its name as unset when only an environment variable can supply it.
func (r *Registry) lowerRoleModel(doc *IRDocument, m *Model) {
	if doc.Models == nil {
		doc.Models = make(map[string]IRModelSpec)
	}
	spec := buildIRModelSpec(m.Config())
	usedByAgent := false
	for _, agent := range doc.Agents {
		usedByAgent = usedByAgent || agent.Model == m.ID()
	}
	// An agent needs a name to fall back to. Background work must stay idle instead.
	if !usedByAgent && !m.named && m.Config().ModelEnv != "" {
		spec.Model = "$" + m.Config().ModelEnv
	}
	doc.Models[m.ID()] = spec
}
