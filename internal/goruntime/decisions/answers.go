// File answers.go defines keyed, typed decision answers and the batched provider path.
package decisions

import (
	"context"

	"harnest.dev/harnest/internal/goruntime/contract"
)

// DecisionAnswer is one typed outcome: a predicate, choice, or score result.
// Exactly one of Predicate, Choice, or Score is populated based on Kind.
type DecisionAnswer struct {
	Kind               contract.DecisionKind `json:"kind"`
	Predicate          *bool                 `json:"predicate,omitempty"`
	Probability        *float64              `json:"probability,omitempty"`
	Choice             string                `json:"choice,omitempty"`
	Probabilities      map[string]float64    `json:"probabilities,omitempty"`
	Score              *float64              `json:"score,omitempty"`
	ScoreProbabilities []float64             `json:"score_probabilities,omitempty"`
	Confidence         *float64              `json:"confidence,omitempty"`
	Rationale          string                `json:"rationale,omitempty"`
}

// DecisionResponse carries typed answers keyed by the exact question identities requested.
type DecisionResponse struct {
	Answers map[string]DecisionAnswer `json:"answers"`
}

// PredicateAnswer builds a predicate DecisionAnswer from a raw result.
func PredicateAnswer(res contract.DecisionResult) DecisionAnswer {
	return DecisionAnswer{
		Kind:        contract.DecisionKindPredicate,
		Predicate:   res.Predicate,
		Probability: res.Probability,
		Confidence:  res.Confidence,
		Rationale:   res.Rationale,
	}
}

// ChoiceAnswer builds a choice DecisionAnswer from a raw result.
func ChoiceAnswer(res contract.DecisionResult) DecisionAnswer {
	return DecisionAnswer{
		Kind:          contract.DecisionKindChoice,
		Choice:        res.Choice,
		Probabilities: cloneProbabilities(res.Probabilities),
		Confidence:    res.Confidence,
		Rationale:     res.Rationale,
	}
}

// ScoreAnswer builds a score DecisionAnswer from a raw result.
func ScoreAnswer(res contract.DecisionResult) DecisionAnswer {
	return DecisionAnswer{
		Kind:               contract.DecisionKindScore,
		Score:              res.Score,
		ScoreProbabilities: append([]float64(nil), res.ScoreProbabilities...),
		Confidence:         res.Confidence,
		Rationale:          res.Rationale,
	}
}

// AnswerFromResult builds a typed DecisionAnswer from a raw result using the given kind.
func AnswerFromResult(kind contract.DecisionKind, res contract.DecisionResult) DecisionAnswer {
	switch kind {
	case contract.DecisionKindPredicate:
		return PredicateAnswer(res)
	case contract.DecisionKindChoice:
		return ChoiceAnswer(res)
	default:
		return ScoreAnswer(res)
	}
}

// Result converts a DecisionAnswer back into a canonical contract.DecisionResult.
func (a DecisionAnswer) Result() contract.DecisionResult {
	return contract.DecisionResult{
		Kind:               a.Kind,
		Predicate:          a.Predicate,
		Probability:        a.Probability,
		Choice:             a.Choice,
		Probabilities:      cloneProbabilities(a.Probabilities),
		Score:              a.Score,
		ScoreProbabilities: append([]float64(nil), a.ScoreProbabilities...),
		Confidence:         a.Confidence,
		Rationale:          a.Rationale,
	}
}

// NewDecisionResponse builds a DecisionResponse from named results and their kinds.
func NewDecisionResponse(answers map[string]DecisionAnswer) DecisionResponse {
	return DecisionResponse{Answers: answers}
}

// BatchDecisionProvider optionally evaluates many named requests in a single provider call.
// Providers advertise support via DecisionCapabilities.SupportsBatch.
type BatchDecisionProvider interface {
	contract.DecisionProvider
	DecideBatch(ctx context.Context, reqs []contract.DecisionRequest) (DecisionResponse, error)
}
