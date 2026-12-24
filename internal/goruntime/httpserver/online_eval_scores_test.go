// Tests how the review page shows the scores of evals_improvement and the reasons for missing ones.
package httpserver

import (
	"encoding/json"
	"testing"

	"harnest.dev/harnest/internal/agentir"
	"harnest.dev/harnest/internal/goruntime/contract"
)

// TestReviewRowsExplainScores checks the version, the pass mark and the status of each check.
func TestReviewRowsExplainScores(t *testing.T) {
	server := &Server{doc: &agentir.Document{Metadata: agentir.Metadata{Name: "demo"}}}
	versions := map[string]any{"polite": "v7"}
	for name, tc := range map[string]struct {
		rec            contract.EvalCaptureRecord
		scored, failed bool
		want           string
	}{
		"scored": {contract.EvalCaptureRecord{Outcome: "completed", Scores: map[string]any{"polite": 1.0},
			Metadata: map[string]any{"status": "scored", "versions": versions, "pass_score": 0.7}}, true, false,
			`[{"metric":"polite","score":1,"status":"scored","threshold":0.7,"version":"v7"}]`},
		"over the limit": {contract.EvalCaptureRecord{Outcome: "completed",
			Metadata: map[string]any{"status": "budget", "versions": versions, "pass_score": 0.7, "detail": "limit"}}, false, true,
			`[{"metric":"polite","score":null,"status":"budget","threshold":0.7,"version":"v7"}]`},
		"own evaluator that never answered": {contract.EvalCaptureRecord{Outcome: "completed",
			Metadata: map[string]any{"status": "timeout", "detail": "slow"}}, false, true,
			`[{"metric":"evaluator","score":null,"status":"timeout","threshold":null,"version":"1"}]`},
	} {
		t.Run(name, func(t *testing.T) {
			row, scored, failed := server.formatOnlineEvalRow(tc.rec)
			got, _ := json.Marshal(row["scores"])
			if string(got) != tc.want || scored != tc.scored || failed != tc.failed {
				t.Fatalf("scored=%v failed=%v %s", scored, failed, got)
			}
			if row["detail"] != tc.rec.Metadata["detail"] {
				t.Fatalf("detail: %v", row["detail"])
			}
		})
	}
}
