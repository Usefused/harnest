// File decisions.go defines typed decision request, result, capability, and provider contracts.
package contract

import "context"

// DecisionKind classifies the structured output shape returned by a DecisionProvider.
type DecisionKind string

const (
	// DecisionKindPredicate produces a boolean verdict with optional confidence and rationale.
	DecisionKindPredicate DecisionKind = "predicate"
	// DecisionKindChoice selects one option from a bounded set of candidate strings.
	DecisionKindChoice DecisionKind = "choice"
	// DecisionKindScore produces a bounded numeric score.
	DecisionKindScore DecisionKind = "score"
)

// DecisionCapabilities declares which decision kinds and execution features a provider supports.
type DecisionCapabilities struct {
	Kinds          []DecisionKind `json:"kinds,omitempty"`
	SupportsBatch  bool           `json:"supports_batch,omitempty"`
	SupportsScores bool           `json:"supports_scores,omitempty"`
	MaxChoices     int            `json:"max_choices,omitempty"`
}

// DecisionRequest asks a DecisionProvider to evaluate a predicate, choice, or score.
type DecisionRequest struct {
	Kind      DecisionKind   `json:"kind"`
	Name      string         `json:"name,omitempty"`
	Prompt    string         `json:"prompt"`
	Input     any            `json:"input,omitempty"`
	Choices   []string       `json:"choices,omitempty"`
	MinScore  *float64       `json:"min_score,omitempty"`
	MaxScore  *float64       `json:"max_score,omitempty"`
	Threshold *float64       `json:"threshold,omitempty"`
	Metadata  map[string]any `json:"metadata,omitempty"`
}

// DecisionResult carries the typed outcome, confidence, and optional rationale of a decision call.
type DecisionResult struct {
	Kind       DecisionKind   `json:"kind"`
	Predicate  *bool          `json:"predicate,omitempty"`
	Choice     string         `json:"choice,omitempty"`
	Score      *float64       `json:"score,omitempty"`
	Confidence *float64       `json:"confidence,omitempty"`
	Rationale  string         `json:"rationale,omitempty"`
	Metadata   map[string]any `json:"metadata,omitempty"`
	// Probability is the calibrated probability that a predicate proposition is true.
	// It is distinct from Confidence, which is a provider's self-reported reliability.
	Probability *float64 `json:"probability,omitempty"`
	// Probabilities carries an option -> probability distribution for choice decisions.
	Probabilities map[string]float64 `json:"probabilities,omitempty"`
	// ScoreProbabilities carries an ordered level distribution for score decisions.
	ScoreProbabilities []float64 `json:"score_probabilities,omitempty"`
}

// DecisionProvider evaluates typed decisions independently of any specific model backend.
type DecisionProvider interface {
	Capabilities() DecisionCapabilities
	Decide(ctx context.Context, req DecisionRequest) (DecisionResult, error)
}
