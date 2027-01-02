// Verifies that model answers are accepted only when they are complete and valid.
package decisions

import (
	"context"
	"encoding/json"
	"errors"
	"strings"
	"testing"

	"harnest.dev/harnest/internal/goruntime/contract"
	"harnest.dev/harnest/internal/goruntime/llm"
)

// fixedModel returns one text and counts the calls.
type fixedModel struct {
	text  string
	err   error
	calls []llm.StreamRequest
}

// Stream records the request.
func (m *fixedModel) Stream(_ context.Context, req llm.StreamRequest, _ contract.EmitFunc) (llm.StreamResult, error) {
	m.calls = append(m.calls, req)
	return llm.StreamResult{Text: m.text}, m.err
}

// threeQuestions covers every decision kind.
func threeQuestions() []contract.DecisionRequest {
	low, high := 1.0, 5.0
	return []contract.DecisionRequest{
		{Kind: contract.DecisionKindPredicate, Name: "solved", Prompt: "Solved?"},
		{Kind: contract.DecisionKindChoice, Name: "topic", Prompt: "Topic?", Choices: []string{"billing", "other"}},
		{Kind: contract.DecisionKindScore, Name: "tone", Prompt: "Tone?", MinScore: &low, MaxScore: &high},
	}
}

// TestModelProviderAnswersABatchInOneCall checks all kinds, the shared input and a fenced answer.
func TestModelProviderAnswersABatchInOneCall(t *testing.T) {
	model := &fixedModel{text: "```json\n" + `{"answers": [{"name":"tone","answer":4,"confidence":1},{"name":"solved","answer":true,"confidence":0.5},{"name":"topic","answer":"billing","confidence":0}]}` + "\n```"}
	got, err := DecideAll(context.Background(), NewModelProvider(model, llm.ModelConfig{Model: "d"}), map[string]any{"text": "hi"}, threeQuestions())
	if err != nil {
		t.Fatal(err)
	}
	if len(model.calls) != 1 || !*got["solved"].Predicate || got["topic"].Choice != "billing" || *got["tone"].Score != 4 {
		t.Fatalf("%d calls, answers %+v", len(model.calls), got)
	}
	var sent struct {
		Input     map[string]any   `json:"input"`
		Questions []map[string]any `json:"questions"`
	}
	if err := json.Unmarshal([]byte(model.calls[0].Messages[0].Content[0].Text), &sent); err != nil || sent.Input["text"] != "hi" || len(sent.Questions) != 3 {
		t.Fatalf("sent %+v %v", sent, err)
	}
}

// TestModelProviderRejectsBadAnswers checks that nothing is guessed from a malformed answer.
func TestModelProviderRejectsBadAnswers(t *testing.T) {
	valid := `{"name":"solved","answer":true},{"name":"topic","answer":"other"},{"name":"tone","answer":2}`
	for name, text := range map[string]string{
		"prose":           "Yes, it was solved.",
		"text after":      `{"answers":[` + valid + `]} Hope this helps`,
		"unknown field":   `{"answers":[` + valid + `],"note":"x"}`,
		"missing":         `{"answers":[{"name":"solved","answer":true}]}`,
		"twice":           `{"answers":[` + valid + `,{"name":"solved","answer":false}]}`,
		"unknown name":    `{"answers":[` + valid + `,{"name":"extra","answer":true}]}`,
		"wrong type":      `{"answers":[` + strings.Replace(valid, "true", `"yes"`, 1) + `]}`,
		"null":            `{"answers":[` + strings.Replace(valid, "true", "null", 1) + `]}`,
		"invented choice": `{"answers":[` + strings.Replace(valid, "other", "refunds", 1) + `]}`,
		"out of range":    `{"answers":[` + strings.Replace(valid, "2", "9", 1) + `]}`,
		"confidence":      `{"answers":[` + strings.Replace(valid, "true", `true,"confidence":7`, 1) + `]}`,
	} {
		provider := NewModelProvider(&fixedModel{text: text}, llm.ModelConfig{})
		if got, err := provider.DecideAll(context.Background(), nil, threeQuestions()); err == nil {
			t.Errorf("%s: accepted %+v", name, got)
		}
	}
	down := NewModelProvider(&fixedModel{err: errors.New("down")}, llm.ModelConfig{})
	if _, err := down.Decide(context.Background(), threeQuestions()[0]); err == nil {
		t.Error("a failed call must be an error")
	}
}

// singleProvider answers one question at a time, like a decision service.
type singleProvider struct{ choice string }

// Capabilities reports no limits.
func (singleProvider) Capabilities() contract.DecisionCapabilities {
	return contract.DecisionCapabilities{}
}

// Decide always returns the same choice.
func (p singleProvider) Decide(context.Context, contract.DecisionRequest) (contract.DecisionResult, error) {
	return contract.DecisionResult{Choice: p.choice}, nil
}

// TestDecideAllWithoutBatching checks that single answers are validated as strictly.
func TestDecideAllWithoutBatching(t *testing.T) {
	question := threeQuestions()[1:2]
	got, err := DecideAll(context.Background(), singleProvider{"billing"}, nil, question)
	if err != nil || got["topic"].Choice != "billing" {
		t.Fatalf("%+v %v", got, err)
	}
	if _, err := DecideAll(context.Background(), singleProvider{"invented"}, nil, question); err == nil {
		t.Fatal("an undeclared choice was accepted")
	}
	if _, err := DecideAll(context.Background(), nil, nil, question); err == nil {
		t.Fatal("a missing provider must be an error")
	}
}
