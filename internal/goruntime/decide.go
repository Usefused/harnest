// Answers the questions that a project's own hooks and tools ask the decision model.
package goruntime

import (
	"context"
	"fmt"
	"maps"
	"strings"

	"harnest.dev/harnest/internal/agentir"
	"harnest.dev/harnest/internal/goruntime/contract"
	"harnest.dev/harnest/internal/goruntime/decisions"
)

// EvaluateDecisions serves the decision.evaluate host call. It needs only the decision model, no lifecycle feature.
func (w *wiredCallbacks) EvaluateDecisions(ctx context.Context, input any, questions []contract.DecisionRequest) (map[string]contract.DecisionResult, error) {
	// A host application may answer in its own way.
	if ext, ok := w.custom.(contract.DecisionCallbacks); ok {
		return ext.EvaluateDecisions(ctx, input, questions)
	}
	rt, err := w.runtime()
	if err != nil {
		return nil, err
	}
	answers, err := rt.decide(ctx, input, questions)
	if err != nil {
		return nil, err
	}
	rt.showDecisions(ctx, answers)
	return answers, nil
}

// decide asks the decision model every question in one call when the provider can.
func (r *Runtime) decide(ctx context.Context, input any, questions []contract.DecisionRequest) (map[string]contract.DecisionResult, error) {
	if err := decisions.CheckQuestions(questions); err != nil {
		return nil, err
	}
	answers, open, err := r.registeredDecisions(ctx, input, questions)
	if err != nil {
		return nil, err
	}
	// Nothing left to ask needs no model.
	if len(open) == 0 {
		return answers, nil
	}
	if r.DecisionProvider == nil {
		return nil, fmt.Errorf("the decision model is not connected (%s)", r.roleProblem(agentir.RoleDecision))
	}
	found, err := decisions.DecideAll(ctx, r.DecisionProvider, input, open)
	if err != nil {
		return nil, err
	}
	maps.Copy(answers, found)
	return answers, nil
}

// registerDecisions validates templates with the same rules as ad hoc questions.
func (r *Runtime) registerDecisions() error {
	for name, t := range r.Document.Runtime.Decisions {
		// Reject empty or ambiguous names and recursive name-only definitions.
		if strings.TrimSpace(name) != name || strings.TrimSpace(t.Prompt) == "" {
			return fmt.Errorf("invalid named decision %q", name)
		}
		q := contract.DecisionRequest{Name: name, Prompt: t.Prompt, Kind: contract.DecisionKind(t.Kind), Choices: t.Choices, MinScore: t.MinScore, MaxScore: t.MaxScore, Threshold: t.Threshold}
		// Score ranges and allowed choices are validated before registration.
		if err := decisions.CheckQuestions([]contract.DecisionRequest{q}); err != nil {
			return err
		}
		if err := r.Decisions.Register(name, q); err != nil {
			return err
		}
	}
	return nil
}

// registeredDecisions answers the questions that only have a name, which stands for a decision that the host application
// registered. It returns the others.
func (r *Runtime) registeredDecisions(ctx context.Context, input any, questions []contract.DecisionRequest) (map[string]contract.DecisionResult, []contract.DecisionRequest, error) {
	answers := make(map[string]contract.DecisionResult, len(questions))
	open := make([]contract.DecisionRequest, 0, len(questions))
	for _, question := range questions {
		if strings.TrimSpace(question.Prompt) != "" {
			open = append(open, question)
			continue
		}
		if r.Decisions == nil {
			return nil, nil, fmt.Errorf("question %q has no text", question.Name)
		}
		result, err := r.Decisions.Evaluate(ctx, question.Name, input)
		if err != nil {
			return nil, nil, fmt.Errorf("question %q has no text and names no registered decision: %w", question.Name, err)
		}
		answers[question.Name] = result
	}
	return answers, open, nil
}

// showDecisions sends answers to the client only when the output policy explicitly allows it.
func (r *Runtime) showDecisions(ctx context.Context, answers map[string]contract.DecisionResult) {
	if r.outputPolicy == nil || !r.outputPolicy.DecisionResults {
		return
	}
	for name, result := range answers {
		_ = emitUIToContextSink(ctx, map[string]any{"type": "decision_result", "value": decisionEvent(name, result)})
	}
}

// decisionEvent is one answer as clients see it, with the value in the same place for every kind.
func decisionEvent(name string, result contract.DecisionResult) map[string]any {
	event := map[string]any{"name": name, "kind": string(result.Kind), "decision": result.Choice}
	switch {
	case result.Predicate != nil:
		event["decision"] = *result.Predicate
	case result.Score != nil:
		event["decision"] = *result.Score
	}
	if result.Confidence != nil {
		event["confidence"] = *result.Confidence
	}
	if result.Rationale != "" {
		event["reasoning"] = result.Rationale
	}
	return event
}
