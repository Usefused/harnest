// Package evals defines the online evaluation store surface (save_evaluation/reserve_call),
// the versioned Score and EvaluationResult contracts, and evaluate_capture for re-scoring
// stored captures without re-executing the agent.
package evals

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"strings"

	"harnest.dev/harnest/internal/goruntime/contract"
)

// Built-in online metric names re-scored by EvaluateCapture.
const (
	MetricCompleted   = "completed"
	MetricToolSuccess = "tool_success"
)

// Score status constants matching Python's Score.status literal.
const (
	ScoreStatusScored          = "scored"
	ScoreStatusUnscored        = "unscored"
	ScoreStatusError           = "error"
	ScoreStatusTimeout         = "timeout"
	ScoreStatusBudget          = "budget"
	ScoreStatusMissingEvidence = "missing_evidence"
)

// Score is one versioned metric outcome. Free-form scorer evidence is deliberately excluded.
type Score struct {
	Metric    string   `json:"metric"`
	Version   string   `json:"version"`
	Threshold *float64 `json:"threshold,omitempty"`
	Status    string   `json:"status"`
	Score     *float64 `json:"score,omitempty"`
}

// EvaluationResult is a terminal online evaluation outcome persisted by an EvaluationStore.
type EvaluationResult struct {
	Agent         string
	ResponseID    string
	Revision      string
	CompletedAt   int64
	Outcome       string
	Mode          string
	Reason        string
	Selected      bool
	Scores        []Score
	Configuration string
	PolicyVersion string
	OccurrenceID  string
}

// RecordID returns the stable write key: the response ID for unconfigured results, or a
// deterministic hash of the policy identity otherwise, mirroring Python's record_id.
func (r EvaluationResult) RecordID() string {
	if strings.TrimSpace(r.Configuration) == "" {
		return r.ResponseID
	}
	identity := []any{r.Agent, r.Configuration, r.PolicyVersion, r.ResponseID, r.OccurrenceID}
	raw, err := json.Marshal(identity)
	if err != nil {
		return r.ResponseID
	}
	sum := sha256.Sum256(raw)
	return hex.EncodeToString(sum[:])
}

// EvaluationStore persists online evaluation results and a shared judge call budget.
// It augments contract.EvalCaptureStore with the Python EvaluationStore surfaces.
type EvaluationStore interface {
	// SaveEvaluation inserts a result once per response, returning whether it committed.
	SaveEvaluation(ctx context.Context, result EvaluationResult) (bool, error)
	// ReserveCall atomically consumes one judge call for agent on the given UTC epoch day.
	ReserveCall(ctx context.Context, agent string, day int64, limit int) (bool, error)
}

// EvaluateCapture re-scores a stored capture record without re-running the turn.
//
// The deterministic built-in "completed" metric is recomputed from the record's
// outcome. LLM judge metrics require retained evidence, which Go capture records
// do not persist, so they are reported as missing_evidence. Results are returned
// in request order without overwriting any live scores.
func EvaluateCapture(_ context.Context, record contract.EvalCaptureRecord, metrics []Metric) []Score {
	out := make([]Score, 0, len(metrics))
	for _, m := range metrics {
		out = append(out, scoreCaptureMetric(m, record))
	}
	return out
}

// scoreCaptureMetric computes one metric outcome for a stored capture record.
func scoreCaptureMetric(m Metric, record contract.EvalCaptureRecord) Score {
	version := strings.TrimSpace(m.Version)
	if version == "" {
		version = "1"
	}
	s := Score{Metric: m.Name, Version: version, Threshold: m.Threshold}
	switch m.Name {
	case MetricCompleted:
		val := 0.0
		norm := strings.ToLower(strings.TrimSpace(record.Outcome))
		if norm == "done" || norm == "completed" {
			val = 1.0
		}
		s.Status = ScoreStatusScored
		s.Score = &val
		return s
	case MetricToolSuccess:
		if v, ok := lookupCaptureScore(record, MetricToolSuccess); ok {
			s.Status = ScoreStatusScored
			s.Score = &v
			return s
		}
		s.Status = ScoreStatusMissingEvidence
		return s
	default:
		if m.Kind == MetricKindJudge {
			s.Status = ScoreStatusMissingEvidence
			return s
		}
		s.Status = ScoreStatusUnscored
		return s
	}
}

// lookupCaptureScore finds a numeric value for name in the record's persisted scores or metadata.
func lookupCaptureScore(record contract.EvalCaptureRecord, name string) (float64, bool) {
	if v, ok := numericValue(record.Scores[name]); ok {
		return v, true
	}
	if v, ok := numericValue(record.Metadata[name]); ok {
		return v, true
	}
	return 0, false
}

// numericValue reports the float value of a JSON-decoded number, ignoring non-numeric types.
func numericValue(v any) (float64, bool) {
	switch n := v.(type) {
	case float64:
		return n, true
	case float32:
		return float64(n), true
	case int:
		return float64(n), true
	case int64:
		return float64(n), true
	case json.Number:
		f, err := n.Float64()
		return f, err == nil
	default:
		return 0, false
	}
}
