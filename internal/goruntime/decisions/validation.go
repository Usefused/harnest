// File validation.go implements probability/distribution validation, capability and response
// cross-checks, and a JSON state-freeze helper for the typed decisions subsystem.
package decisions

import (
	"errors"
	"fmt"
	"math"
	"reflect"

	"harnest.dev/harnest/internal/goruntime/contract"
)

// distributionTolerance is the absolute tolerance allowed when validating that a
// probability distribution sums to one.
const distributionTolerance = 1e-6

// DecisionValidationError reports that a provider response or declared contract was invalid.
type DecisionValidationError struct {
	Message string
}

// Error implements the error interface for DecisionValidationError.
func (e *DecisionValidationError) Error() string {
	if e == nil {
		return "decision validation error"
	}
	return e.Message
}

// newValidationError builds a DecisionValidationError from a format string.
func newValidationError(format string, args ...any) error {
	return &DecisionValidationError{Message: fmt.Sprintf(format, args...)}
}

// validateProbabilityValue requires v to be a finite value in [0,1].
func validateProbabilityValue(v float64) error {
	if math.IsNaN(v) || math.IsInf(v, 0) || v < 0 || v > 1 {
		return fmt.Errorf("probability %v out of range [0,1]", v)
	}
	return nil
}

// validateProbability requires p (when non-nil) to be a finite value in [0,1].
func validateProbability(p *float64) error {
	if p == nil {
		return nil
	}
	return validateProbabilityValue(*p)
}

// validateDistribution requires every value in [0,1] and their sum to equal 1 within tolerance.
func validateDistribution(values []float64) error {
	sum := 0.0
	for _, v := range values {
		if err := validateProbabilityValue(v); err != nil {
			return err
		}
		sum += v
	}
	if math.Abs(sum-1) > distributionTolerance {
		return fmt.Errorf("probabilities sum to %v, want 1 (within %v)", sum, distributionTolerance)
	}
	return nil
}

// cloneProbabilities deep-copies a nilable option -> probability map.
func cloneProbabilities(m map[string]float64) map[string]float64 {
	if m == nil {
		return nil
	}
	out := make(map[string]float64, len(m))
	for k, v := range m {
		out[k] = v
	}
	return out
}

// mapValues extracts the values of m for distribution validation.
func mapValues(m map[string]float64) []float64 {
	if m == nil {
		return nil
	}
	out := make([]float64, 0, len(m))
	for _, v := range m {
		out = append(out, v)
	}
	return out
}

// validateCapabilities checks that caps advertises support for req.Kind before acquiring provider work.
func validateCapabilities(req contract.DecisionRequest, caps contract.DecisionCapabilities) error {
	if len(caps.Kinds) > 0 && !capabilitiesSupportKind(caps.Kinds, req.Kind) {
		return newValidationError("decision provider does not support kind %q", req.Kind)
	}
	return nil
}

// capabilitiesSupportKind reports whether kinds contains the target kind.
func capabilitiesSupportKind(kinds []contract.DecisionKind, kind contract.DecisionKind) bool {
	for _, k := range kinds {
		if k == kind {
			return true
		}
	}
	return false
}

// validateResponse cross-checks a result against its request contract and provider capabilities.
func validateResponse(req contract.DecisionRequest, res contract.DecisionResult, caps contract.DecisionCapabilities) error {
	switch req.Kind {
	case contract.DecisionKindPredicate:
		return validatePredicateResponse(res)
	case contract.DecisionKindChoice:
		return validateChoiceResponse(req.Choices, res)
	case contract.DecisionKindScore:
		return validateScoreResponse(res)
	default:
		return newValidationError("unsupported decision kind %q", req.Kind)
	}
}

// validatePredicateResponse requires a boolean verdict and a valid calibrated probability.
func validatePredicateResponse(res contract.DecisionResult) error {
	if res.Predicate == nil {
		return newValidationError("predicate response is missing its verdict")
	}
	if err := validateProbability(res.Probability); err != nil {
		return newValidationError("predicate probability is invalid: %v", err)
	}
	return nil
}

// validateChoiceResponse requires a declared option and an optional covering probability distribution.
func validateChoiceResponse(options []string, res contract.DecisionResult) error {
	if res.Choice == "" || !containsOption(options, res.Choice) {
		return newValidationError("choice response is outside the declared options")
	}
	if res.Probabilities == nil {
		return nil
	}
	if err := validateDistribution(mapValues(res.Probabilities)); err != nil {
		return newValidationError("choice probabilities are invalid: %v", err)
	}
	if !choiceDistributionCovers(options, res.Probabilities) {
		return newValidationError("choice distribution must cover exactly the declared options")
	}
	return nil
}

// validateScoreResponse requires a score value and an optional valid level distribution.
func validateScoreResponse(res contract.DecisionResult) error {
	if res.Score == nil {
		return newValidationError("score response is missing its value")
	}
	if res.ScoreProbabilities == nil {
		return nil
	}
	if err := validateDistribution(res.ScoreProbabilities); err != nil {
		return newValidationError("score probabilities are invalid: %v", err)
	}
	return nil
}

// choiceDistributionCovers reports whether dist keys exactly match the declared options.
func choiceDistributionCovers(options []string, dist map[string]float64) bool {
	if len(dist) != len(options) {
		return false
	}
	for _, opt := range options {
		if _, ok := dist[opt]; !ok {
			return false
		}
	}
	return true
}

// visit identifies a reference value (pointer, map, or slice) for cycle detection.
type visit struct {
	typ reflect.Type
	ptr uintptr
}

// FreezeState returns a deep snapshot of v containing only JSON-compatible values.
// It rejects reference cycles, non-string map keys, non-finite numbers, and any
// non-JSON value type such as functions, channels, or structs.
func FreezeState(v any) (any, error) {
	return freezeValue(reflect.ValueOf(v), map[visit]bool{})
}

// freezeValue recursively snapshots v while tracking reference identity to reject cycles.
func freezeValue(v reflect.Value, seen map[visit]bool) (any, error) {
	if !v.IsValid() {
		return nil, nil
	}
	switch v.Kind() {
	case reflect.Interface:
		return freezeValue(v.Elem(), seen)
	case reflect.Pointer:
		return freezePointer(v, seen)
	case reflect.Map:
		return freezeMap(v, seen)
	case reflect.Slice, reflect.Array:
		return freezeSequence(v, seen)
	default:
		return freezeScalar(v)
	}
}

// freezeScalar converts JSON primitive kinds, rejecting non-finite floats and unsupported types.
func freezeScalar(v reflect.Value) (any, error) {
	switch v.Kind() {
	case reflect.Bool:
		return v.Bool(), nil
	case reflect.String:
		return v.String(), nil
	case reflect.Int, reflect.Int8, reflect.Int16, reflect.Int32, reflect.Int64:
		return v.Int(), nil
	case reflect.Uint, reflect.Uint8, reflect.Uint16, reflect.Uint32, reflect.Uint64, reflect.Uintptr:
		return v.Uint(), nil
	case reflect.Float32, reflect.Float64:
		return freezeFloat(v.Float())
	default:
		return nil, fmt.Errorf("decision state must contain only JSON-compatible values (got %s)", v.Type())
	}
}

// freezeFloat rejects NaN and infinities that cannot round-trip through JSON.
func freezeFloat(f float64) (any, error) {
	if math.IsNaN(f) || math.IsInf(f, 0) {
		return nil, errors.New("decision state cannot contain non-finite numbers")
	}
	return f, nil
}

// freezePointer snapshots the pointee while rejecting cycles through the same pointer.
func freezePointer(v reflect.Value, seen map[visit]bool) (any, error) {
	if v.IsNil() {
		return nil, nil
	}
	key := visit{typ: v.Type(), ptr: v.Pointer()}
	if seen[key] {
		return nil, errors.New("decision state cannot contain cycles")
	}
	seen[key] = true
	out, err := freezeValue(v.Elem(), seen)
	delete(seen, key)
	return out, err
}

// freezeMap snapshots a string-keyed map while rejecting cycles and non-string keys.
func freezeMap(v reflect.Value, seen map[visit]bool) (any, error) {
	if v.Type().Key().Kind() != reflect.String {
		return nil, errors.New("decision state keys must be strings")
	}
	key := visit{typ: v.Type(), ptr: v.Pointer()}
	if seen[key] {
		return nil, errors.New("decision state cannot contain cycles")
	}
	seen[key] = true
	defer delete(seen, key)
	out := make(map[string]any, v.Len())
	iter := v.MapRange()
	for iter.Next() {
		frozen, err := freezeValue(iter.Value(), seen)
		if err != nil {
			return nil, err
		}
		out[iter.Key().String()] = frozen
	}
	return out, nil
}

// freezeSequence snapshots a slice or array while rejecting reference cycles.
func freezeSequence(v reflect.Value, seen map[visit]bool) (any, error) {
	key := visit{typ: v.Type(), ptr: v.Pointer()}
	if seen[key] {
		return nil, errors.New("decision state cannot contain cycles")
	}
	seen[key] = true
	defer delete(seen, key)
	out := make([]any, v.Len())
	for i := 0; i < v.Len(); i++ {
		frozen, err := freezeValue(v.Index(i), seen)
		if err != nil {
			return nil, err
		}
		out[i] = frozen
	}
	return out, nil
}
