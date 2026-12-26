// Checks questions from project code before they cost a model call.
package decisions

import (
	"fmt"
	"strings"

	"harnest.dev/harnest/internal/goruntime/contract"
)

// CheckQuestions rejects questions that no provider could answer, or whose answers could not be told apart.
func CheckQuestions(questions []contract.DecisionRequest) error {
	seen := make(map[string]bool, len(questions))
	for _, question := range questions {
		if strings.TrimSpace(question.Name) == "" {
			return fmt.Errorf("every question needs a name")
		}
		// Answers are matched by name.
		if seen[question.Name] {
			return fmt.Errorf("two questions are named %q", question.Name)
		}
		seen[question.Name] = true
		if err := checkQuestion(question); err != nil {
			return fmt.Errorf("question %q: %w", question.Name, err)
		}
	}
	return nil
}

// checkQuestion checks what the question's kind needs. Without a text it names a registered decision.
func checkQuestion(question contract.DecisionRequest) error {
	if strings.TrimSpace(question.Prompt) == "" {
		return nil
	}
	switch question.Kind {
	case contract.DecisionKindPredicate:
		return nil
	case contract.DecisionKindChoice:
		return checkChoices(question.Choices)
	case contract.DecisionKindScore:
		// An empty or reversed range has no valid answer.
		if low, high := scoreBounds(question); !(low < high) {
			return fmt.Errorf("the lowest score must be below the highest")
		}
		return nil
	default:
		return fmt.Errorf("unknown kind %q (known: predicate, choice, score)", question.Kind)
	}
}

// checkChoices requires at least two different options.
func checkChoices(choices []string) error {
	seen := make(map[string]bool, len(choices))
	for _, choice := range choices {
		if strings.TrimSpace(choice) == "" || seen[choice] {
			return fmt.Errorf("choices must be different and not empty")
		}
		seen[choice] = true
	}
	if len(choices) < 2 {
		return fmt.Errorf("a choice needs at least two options")
	}
	return nil
}
