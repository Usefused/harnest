// Package evals implements Python-parity evaluation decisions carrying mode, metrics,
// reason, rate, versions, and evidence-retention policy alongside the legacy policy modes.
package evals

import (
	"fmt"
	"strings"
)

// Additional online policy execution modes matching Python's SelectionMode literal.
// The legacy PolicyModeEvaluate/Defer/Capture/Skip constants remain unchanged for
// backward compatibility; "rule" and "sample" are the Python-parity spellings.
const (
	// PolicyModeRule runs every named metric on this turn now (Python "rule").
	PolicyModeRule = "rule"
	// PolicyModeSample selects this turn by a stable hash of agent and response ID (Python "sample").
	PolicyModeSample = "sample"
)

// EvaluationDecision carries a selection mode plus metrics, reason, rate, versions,
// and evidence retention, analogous to Python's EvaluationDecision.
type EvaluationDecision struct {
	Mode           string
	Metrics        []string
	Reason         string
	Rate           float64
	Versions       []string
	RetainEvidence bool
}

// NewEvaluationDecision validates and constructs an EvaluationDecision.
func NewEvaluationDecision(mode string, metrics []string, reason string, rate float64, versions []string, retainEvidence bool) (EvaluationDecision, error) {
	d := EvaluationDecision{
		Mode:           mode,
		Metrics:        append([]string(nil), metrics...),
		Reason:         strings.TrimSpace(reason),
		Rate:           rate,
		Versions:       append([]string(nil), versions...),
		RetainEvidence: retainEvidence,
	}
	if err := d.Validate(); err != nil {
		return EvaluationDecision{}, err
	}
	return d, nil
}

// Validate checks the decision's mode, metric set, rate, versions, and evidence
// retention invariants, mirroring Python's EvaluationDecision.__post_init__.
func (d EvaluationDecision) Validate() error {
	mode := normalizeDecisionMode(d.Mode)
	if !isDecisionMode(mode) {
		return fmt.Errorf("invalid selection mode %q", d.Mode)
	}
	if strings.TrimSpace(d.Reason) == "" {
		return fmt.Errorf("decision reason must be non-empty")
	}
	if err := validateDecisionRate(mode, d.Rate); err != nil {
		return err
	}
	if err := validateDecisionMetrics(mode, d.Metrics); err != nil {
		return err
	}
	if err := validateDecisionAssignments(mode, d.RetainEvidence, d.Versions); err != nil {
		return err
	}
	return validateDecisionVersions(d.Metrics, d.Versions)
}

// validateDecisionRate bounds rate and restricts non-unit rates to sample decisions.
func validateDecisionRate(mode string, rate float64) error {
	if rate < 0 || rate > 1 {
		return fmt.Errorf("decision rate must be between 0 and 1")
	}
	// A directly constructed struct has a zero-value Rate; treat 0 and 1 as the
	// default so only an explicit non-unit rate on a non-sample decision is rejected.
	if mode != PolicyModeSample && rate != 0 && rate != 1 {
		return fmt.Errorf("only sample decisions accept a rate")
	}
	return nil
}

// validateDecisionAssignments restricts versions and retain_evidence to defer decisions.
func validateDecisionAssignments(mode string, retain bool, versions []string) error {
	// Assignment options (versions/retain_evidence) require defer.
	if mode != PolicyModeDefer && (len(versions) > 0 || retain) {
		return fmt.Errorf("assignment options require defer")
	}
	return nil
}

// isDecisionMode reports whether mode is one of the canonical selection modes.
func isDecisionMode(mode string) bool {
	switch mode {
	case PolicyModeRule, PolicyModeSample, PolicyModeSkip, PolicyModeDefer, PolicyModeCapture:
		return true
	default:
		return false
	}
}

// validateDecisionMetrics enforces mode-dependent metric presence and name uniqueness.
func validateDecisionMetrics(mode string, metrics []string) error {
	if mode == PolicyModeCapture || mode == PolicyModeSkip {
		if len(metrics) > 0 {
			return fmt.Errorf("%s decisions must not carry metrics", mode)
		}
		return nil
	}
	if len(metrics) == 0 {
		return fmt.Errorf("%s decisions require at least one metric", mode)
	}
	seen := make(map[string]bool, len(metrics))
	for _, name := range metrics {
		if strings.TrimSpace(name) == "" {
			return fmt.Errorf("metric names must be non-empty")
		}
		if seen[name] {
			return fmt.Errorf("evaluation metrics must be unique: %q", name)
		}
		seen[name] = true
	}
	return nil
}

// validateDecisionVersions requires one non-empty version per metric when versions are supplied.
func validateDecisionVersions(metrics, versions []string) error {
	if len(versions) == 0 {
		return nil
	}
	if len(versions) != len(metrics) {
		return fmt.Errorf("each metric requires a version")
	}
	for _, v := range versions {
		if strings.TrimSpace(v) == "" {
			return fmt.Errorf("metric versions must be non-empty")
		}
	}
	return nil
}

// normalizeDecisionMode maps the legacy "evaluate" spelling onto Python's "rule" mode.
func normalizeDecisionMode(mode string) string {
	if strings.TrimSpace(mode) == PolicyModeEvaluate {
		return PolicyModeRule
	}
	return strings.TrimSpace(mode)
}

// DecisionSkip excludes a turn from scoring without a sampling fallback.
func DecisionSkip(reason string) EvaluationDecision {
	d, _ := NewEvaluationDecision(PolicyModeSkip, nil, reason, 1, nil, false)
	return d
}

// DecisionEvaluate runs every named metric on this turn now.
func DecisionEvaluate(metrics []string, reason string) EvaluationDecision {
	d, _ := NewEvaluationDecision(PolicyModeRule, metrics, reason, 1, nil, false)
	return d
}

// DecisionDefer saves pending metric names (or a name-to-version mapping) for later work.
// versionMap optionally supplies one version per metric; missing versions default to "1".
func DecisionDefer(metrics []string, versionMap map[string]string, reason string, retainEvidence bool) EvaluationDecision {
	var versions []string
	if versionMap != nil {
		versions = make([]string, 0, len(metrics))
		for _, name := range metrics {
			v := strings.TrimSpace(versionMap[name])
			if v == "" {
				v = "1"
			}
			versions = append(versions, v)
		}
	}
	d, _ := NewEvaluationDecision(PolicyModeDefer, metrics, reason, 1, versions, retainEvidence)
	return d
}

// DecisionSample selects this turn by a stable hash at rate.
func DecisionSample(rate float64, metrics []string, reason string) EvaluationDecision {
	d, _ := NewEvaluationDecision(PolicyModeSample, metrics, reason, rate, nil, false)
	return d
}
