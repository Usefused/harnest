// Calls the small model and reads its JSON answers.
package lifecycle

import (
	"context"
	"encoding/json"
	"fmt"
	"strings"
	"time"

	"harnest.dev/harnest/internal/goruntime/contract"
	"harnest.dev/harnest/internal/goruntime/llm"
)

// modelTimeout bounds one background model call.
const modelTimeout = 90 * time.Second

// Model is a connection that background work uses instead of the agent's model.
type Model struct {
	Client llm.Client
	Config llm.ModelConfig
}

// ask sends data to the model as JSON, so text inside it cannot pass for instructions.
func (m *Model) ask(ctx context.Context, instructions string, data any) (string, error) {
	// A wrapped builtin can run while the feature's model is not set.
	if m == nil || m.Client == nil {
		return "", fmt.Errorf("the small model is not set")
	}
	raw, err := json.Marshal(data)
	if err != nil {
		return "", err
	}
	ctx, cancel := context.WithTimeout(ctx, modelTimeout)
	defer cancel()
	res, err := m.Client.Stream(ctx, llm.StreamRequest{
		Model:        m.Config,
		Instructions: instructions,
		Messages: []contract.Message{{
			Role: "user", Content: []contract.ContentPart{{Type: "text", Text: string(raw)}},
		}},
	}, nil)
	if err != nil {
		return "", err
	}
	return res.Text, nil
}

// askJSON decodes the model's answer, which must be a single JSON object.
func (m *Model) askJSON(ctx context.Context, instructions string, data, out any) error {
	text, err := m.ask(ctx, instructions, data)
	if err != nil {
		return err
	}
	return DecodeAnswer(text, out)
}

// DecodeAnswer reads one JSON object from a model answer, with or without a code fence around it.
func DecodeAnswer(text string, out any) error {
	body := strings.TrimSpace(text)
	// Many models wrap JSON in a fence even when told not to.
	if strings.HasPrefix(body, "```") {
		_, body, _ = strings.Cut(body, "\n")
		body = strings.TrimSuffix(strings.TrimSpace(body), "```")
	}
	decoder := json.NewDecoder(strings.NewReader(body))
	if err := decoder.Decode(out); err != nil {
		return fmt.Errorf("model answer is not the requested JSON: %w", err)
	}
	// Text after the object means the model did not follow the format.
	if decoder.More() {
		return fmt.Errorf("model answer has text after the JSON")
	}
	return nil
}
