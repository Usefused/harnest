// Package evals tests snake_case/camelCase evalset parsing, object rubricContent, map customMetrics, and ordered trajectory matching.
package evals

import (
	"encoding/json"
	"testing"
)

// TestParseEvalSetSnakeCaseAndObjectRubrics verifies dual-case decoding and object rubricContent extraction.
func TestParseEvalSetSnakeCaseAndObjectRubrics(t *testing.T) {
	raw := []byte(`{
		"eval_set_id": "set_snake",
		"eval_cases": [{
			"eval_id": "case_1",
			"session_input": {"app_name": "app", "user_id": "u1"},
			"rubrics": [{"rubric_id": "r1", "rubric_content": {"text_property": "Must mention warranty"}}],
			"conversation": [{
				"invocation_id": "inv_1",
				"user_content": {"role": "user", "parts": [{"text": "hello"}]},
				"final_response": {"role": "model", "parts": [{"text": "hi"}]},
				"intermediate_data": {"tool_uses": [{"name": "search"}]}
			}]
		}]
	}`)
	set, err := ParseEvalSet(raw)
	if err != nil {
		t.Fatalf("ParseEvalSet: %v", err)
	}
	if set.EvalSetID != "set_snake" || len(set.EvalCases) != 1 || set.EvalCases[0].Rubrics[0].RubricContent != "Must mention warranty" {
		t.Fatalf("unexpected parsed snake_case EvalSet: %+v", set)
	}
	if set.EvalCases[0].Conversation[0].IntermediateData == nil || len(set.EvalCases[0].Conversation[0].IntermediateData.ToolUses) != 1 {
		t.Fatalf("expected snake_case tool_uses parsed: %+v", set.EvalCases[0].Conversation[0])
	}
}

// TestTestConfigCustomMetricsListAndMap verifies TestConfig accepts both []string and map customMetrics.
func TestTestConfigCustomMetricsListAndMap(t *testing.T) {
	var listCfg TestConfig
	if err := json.Unmarshal([]byte(`{"customMetrics":["b","a"]}`), &listCfg); err != nil {
		t.Fatalf("unmarshal list customMetrics: %v", err)
	}
	if len(listCfg.CustomMetrics) != 2 || listCfg.CustomMetrics[0] != "b" {
		t.Fatalf("unexpected list customMetrics: %+v", listCfg.CustomMetrics)
	}
	var mapCfg TestConfig
	if err := json.Unmarshal([]byte(`{"custom_metrics":{"z":{"threshold":0.9},"a":{"threshold":0.8}}}`), &mapCfg); err != nil {
		t.Fatalf("unmarshal map custom_metrics: %v", err)
	}
	if len(mapCfg.CustomMetrics) != 2 || mapCfg.CustomMetrics[0] != "a" || mapCfg.CustomMetrics[1] != "z" {
		t.Fatalf("unexpected map custom_metrics: %+v", mapCfg.CustomMetrics)
	}
}

// TestBusinessTrajectoryScoreEnforcesOrder verifies out-of-order tool trajectories cannot score 1.0 in business mode.
func TestBusinessTrajectoryScoreEnforcesOrder(t *testing.T) {
	expected := []ToolUse{{Name: "fetch"}, {Name: "save"}}
	inOrder := []ToolUse{{Name: "fetch"}, {Name: "log"}, {Name: "save"}}
	outOfOrder := []ToolUse{{Name: "save"}, {Name: "fetch"}}
	if score := ToolTrajectoryScore(expected, inOrder, TrajectoryBusiness); score != 1.0 {
		t.Fatalf("expected in-order subsequence score 1.0, got %.2f", score)
	}
	if score := ToolTrajectoryScore(expected, outOfOrder, TrajectoryBusiness); score != 0.5 {
		t.Fatalf("expected out-of-order sequence score 0.5, got %.2f", score)
	}
}
