// Package lifecycle runs memory, compaction and improvement features, whose steps the project can replace.
package lifecycle

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"strings"

	"harnest.dev/harnest/internal/agentir"
	"harnest.dev/harnest/internal/goruntime/contract"
	"harnest.dev/harnest/internal/goruntime/security"
)

// Call identifies the run that a step works for. The runtime fills it in, never the step's input.
type Call struct {
	InvocationID string
	SessionID    string
	Principal    contract.Principal
}

// UserID returns the signed-in user, or an empty string when the caller is not one known person.
func (c Call) UserID() string {
	// A name that several people share would mix their data.
	if !security.IdentifiesPerson(c.Principal.UserID) {
		return ""
	}
	return strings.TrimSpace(c.Principal.UserID)
}

// Builtin is Harnest's own version of a step. Its input and output are JSON values.
type Builtin func(ctx context.Context, call Call, with map[string]any, input json.RawMessage) (any, error)

// Steps runs each step's configured function: the builtin in Go or the project's unit.
type Steps struct {
	doc      *agentir.Document
	builtins map[string]Builtin
	others   map[string]Builtin
	units    map[string]contract.ToolExecutor
}

// NewSteps creates an empty runner for the features that doc declares.
func NewSteps(doc *agentir.Document) *Steps {
	return &Steps{doc: doc, builtins: make(map[string]Builtin), others: make(map[string]Builtin), units: make(map[string]contract.ToolExecutor)}
}

// AddBuiltin registers Harnest's version of a step such as "memory.extract".
func (s *Steps) AddBuiltin(step string, run Builtin) {
	s.builtins[step] = run
}

// AddOther registers a second Harnest version of a step, which a project chooses by its builtin name.
func (s *Steps) AddOther(step, builtin string, run Builtin) {
	s.others[step+"\x00"+builtin] = run
}

// AddUnit registers the executor of a private hook unit that replaces a step.
func (s *Steps) AddUnit(id string, exec contract.ToolExecutor) {
	s.units[id] = exec
}

// UnitIDs lists the hook units that declared features use as steps.
func UnitIDs(doc *agentir.Document) []string {
	var ids []string
	for _, feature := range doc.Runtime.Features {
		for _, step := range feature.Steps {
			// Builtins have no executor.
			if step.Unit != "" {
				ids = append(ids, step.Unit)
			}
		}
	}
	return ids
}

// Run executes the step's configured function and decodes its result into out.
func (s *Steps) Run(ctx context.Context, step string, call Call, input, out any) error {
	spec, _, err := s.resolve(step)
	if err != nil {
		return err
	}
	raw, err := json.Marshal(input)
	if err != nil {
		return fmt.Errorf("%s: encode input: %w", step, err)
	}
	var result any
	// The project's function owns the step completely when it replaces the builtin.
	if spec.Unit != "" {
		result, err = s.runUnit(ctx, spec.Unit, call, raw)
	} else {
		result, err = s.RunBuiltin(ctx, call, contract.BuiltinStepCall{Step: step, Input: raw})
	}
	if err != nil {
		return fmt.Errorf("%s: %w", step, err)
	}
	return decodeResult(step, result, out)
}

// RunBuiltin always runs Harnest's version, so a unit that wraps a step can never call itself.
func (s *Steps) RunBuiltin(ctx context.Context, call Call, req contract.BuiltinStepCall) (any, error) {
	spec, step, err := s.resolve(req.Step)
	if err != nil {
		return nil, err
	}
	// A wrapper that names no version gets the one configured in the project.
	if req.Builtin == "" {
		req.Builtin = spec.Builtin
	}
	def, known := step.Option(req.Builtin)
	run, ok := s.builtins[req.Step]
	if def.Builtin != step.Builtin {
		run, ok = s.others[req.Step+"\x00"+def.Builtin]
	}
	if !known || !ok {
		return nil, fmt.Errorf("%w: %s", ErrStepUnavailable, strings.TrimSpace(req.Step+" "+req.Builtin))
	}
	// A wrapper that sends no options gets the ones configured in the project.
	if req.With == nil && spec.Builtin == def.Builtin {
		req.With = spec.With
	}
	if err := def.CheckOptions(req.With); err != nil {
		return nil, err
	}
	return run(ctx, call, req.With, req.Input)
}

// ErrStepUnavailable reports a step whose feature is off, idle or left out of this build.
var ErrStepUnavailable = errors.New("lifecycle step is not available")

// resolve finds a step's configuration and definition by its "feature.step" name.
func (s *Steps) resolve(step string) (agentir.StepSpec, agentir.StepDefinition, error) {
	featureName, stepName, _ := strings.Cut(step, ".")
	feature, known := agentir.FeatureByName(featureName)
	def, hasStep := feature.Step(stepName)
	if !known || !hasStep {
		return agentir.StepSpec{}, def, fmt.Errorf("unknown lifecycle step %q", step)
	}
	spec, declared := s.doc.Feature(featureName)
	// A feature that the project removed must not run through a host call either.
	if !declared {
		return agentir.StepSpec{}, def, fmt.Errorf("%w: %s is off", ErrStepUnavailable, featureName)
	}
	return spec.ResolveStep(def), def, nil
}

// runUnit executes the project's function and returns its own result, not a hook response.
func (s *Steps) runUnit(ctx context.Context, id string, call Call, raw json.RawMessage) (any, error) {
	exec, ok := s.units[id]
	if !ok {
		return nil, fmt.Errorf("hook unit %q has no executor", id)
	}
	var input map[string]any
	if err := json.Unmarshal(raw, &input); err != nil {
		return nil, fmt.Errorf("encode unit input: %w", err)
	}
	res, err := exec.Execute(ctx, contract.ToolCallRequest{
		InvocationID: call.InvocationID,
		CallID:       id,
		SessionID:    call.SessionID,
		Name:         id,
		Input:        input,
		Principal:    call.Principal,
	})
	if err != nil {
		return nil, err
	}
	if res.IsErr {
		return nil, errors.New(res.Error)
	}
	// Background work has nobody to answer an approval.
	if res.Suspend != nil {
		return nil, fmt.Errorf("hook unit %q cannot wait for approval here", id)
	}
	return res.Output, nil
}

// decodeResult requires the result to have the shape the step promises.
func decodeResult(step string, result, out any) error {
	// Steps such as save only report success or failure.
	if out == nil {
		return nil
	}
	raw, err := json.Marshal(result)
	if err != nil {
		return fmt.Errorf("%s: encode result: %w", step, err)
	}
	if err := json.Unmarshal(raw, out); err != nil {
		return fmt.Errorf("%s: unexpected result: %w", step, err)
	}
	return nil
}

// decodeInput reads a builtin's input. Wrapped calls come from project code, so it may be malformed.
func decodeInput(raw json.RawMessage, out any) error {
	// A host call may leave the input out.
	if len(bytes.TrimSpace(raw)) == 0 {
		return nil
	}
	if err := json.Unmarshal(raw, out); err != nil {
		return fmt.Errorf("invalid step input: %w", err)
	}
	return nil
}

// number reads a validated setting, or the default when the project left it out.
func number(values map[string]any, name string, fallback float64) float64 {
	if value, ok := agentir.SettingNumber(values[name]); ok {
		return value
	}
	return fallback
}

// descriptions reads a validated map of names to what they mean.
func descriptions(value any, fallback map[string]string) map[string]string {
	entries, ok := value.(map[string]any)
	if !ok {
		return fallback
	}
	out := make(map[string]string, len(entries))
	for name, text := range entries {
		out[name], _ = text.(string)
	}
	return out
}
