// Verifies which questions are refused before a model is asked.
package decisions

import (
	"strings"
	"testing"

	"harnest.dev/harnest/internal/goruntime/contract"
)

// TestCheckQuestionsNamesTheMistake covers every kind and the names that answers are matched by.
func TestCheckQuestionsNamesTheMistake(t *testing.T) {
	low, high := 0.0, 10.0
	yes := contract.DecisionRequest{Name: "keep", Kind: contract.DecisionKindPredicate, Prompt: "Keep it?"}
	pick := contract.DecisionRequest{Name: "kind", Kind: contract.DecisionKindChoice, Prompt: "What is it?", Choices: []string{"a", "b"}}
	rate := contract.DecisionRequest{Name: "weight", Kind: contract.DecisionKindScore, Prompt: "How much?", MinScore: &low, MaxScore: &high}
	if err := CheckQuestions([]contract.DecisionRequest{yes, pick, rate, {Name: "registered"}}); err != nil {
		t.Fatalf("valid questions: %v", err)
	}
	change := func(q contract.DecisionRequest, edit func(*contract.DecisionRequest)) contract.DecisionRequest {
		edit(&q)
		return q
	}
	for want, questions := range map[string][]contract.DecisionRequest{
		"needs a name":         {change(yes, func(q *contract.DecisionRequest) { q.Name = " " })},
		`named "keep"`:         {yes, yes},
		`unknown kind "maybe"`: {change(yes, func(q *contract.DecisionRequest) { q.Kind = "maybe" })},
		"at least two options": {change(pick, func(q *contract.DecisionRequest) { q.Choices = []string{"a"} })},
		"must be different":    {change(pick, func(q *contract.DecisionRequest) { q.Choices = []string{"a", "a"} })},
		"below the highest":    {change(rate, func(q *contract.DecisionRequest) { q.MinScore = &high })},
	} {
		if err := CheckQuestions(questions); err == nil || !strings.Contains(err.Error(), want) {
			t.Errorf("got %v, want an error with %q", err, want)
		}
	}
}
