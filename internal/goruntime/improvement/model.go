// File model.go asks a background model one question and reads the JSON answer.
package improvement

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"strings"

	"harnest.dev/harnest/internal/goruntime/contract"
	"harnest.dev/harnest/internal/goruntime/llm"
)

// Model is a connection used for background work.
type Model struct {
	Client llm.Client
	Config llm.ModelConfig
}

// askJSON sends the data as JSON and decodes the reply into out.
func (m *Model) askJSON(ctx context.Context, instructions string, data, out any) error {
	raw, err := json.Marshal(data)
	if err != nil {
		return err
	}
	res, err := m.Client.Stream(ctx, llm.StreamRequest{
		Model:        m.Config,
		Instructions: instructions,
		Messages: []contract.Message{{
			Role:    "user",
			Content: []contract.ContentPart{{Type: "text", Text: string(raw)}},
		}},
	}, func(contract.StreamEvent) {})
	if err != nil {
		return err
	}
	return decodeReply(res.Text, out)
}

// decodeReply reads the JSON object in a reply. Small models often wrap it in prose or a code fence.
func decodeReply(text string, out any) error {
	start, end := strings.Index(text, "{"), strings.LastIndex(text, "}")
	if start < 0 || end < start {
		return errors.New("the model did not answer with a JSON object")
	}
	if err := json.Unmarshal([]byte(text[start:end+1]), out); err != nil {
		return fmt.Errorf("the model's JSON could not be read: %w", err)
	}
	return nil
}
