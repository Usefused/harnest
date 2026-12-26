// Package loop verifies attachment privacy for direct calls and sessions from older native agents.
package loop

import (
	"context"
	"encoding/base64"
	"encoding/json"
	"reflect"
	"strings"
	"testing"

	"harnest.dev/harnest/internal/agentir"
	"harnest.dev/harnest/internal/goruntime/assets"
	"harnest.dev/harnest/internal/goruntime/contract"
	"harnest.dev/harnest/internal/goruntime/store"
)

// TestLegacyMediaProjection checks that a restored AG-UI turn cannot replay previously serialized media.
func TestLegacyMediaProjection(t *testing.T) {
	ctx := context.Background()
	mem := store.NewMemoryStore()
	const encoded = "iVBORw0KGgoAAAANSUhEUgAAAAEAAAABCAQAAAC1HAwCAAAAC0lEQVR42mP8/x8AAwMCAO+jRZkAAAAASUVORK5CYII="
	const legacy = `[{"text":"Look","type":"text"},{"data":"` + encoded + `","mediaType":"image/png","type":"image"}]`
	const ordinary = `[{"data":"example","type":"report"}]`
	current := contract.Message{Role: "user", Content: []contract.ContentPart{{Type: "text", Text: legacy}}}
	other := contract.Message{Role: "user", Content: []contract.ContentPart{{Type: "text", Text: ordinary}}}
	// Seed precisely the stringified turn shape produced before attachment support.
	if err := mem.PutSession(ctx, &contract.SessionRecord{ID: "previous", Messages: []contract.Message{current, other}}); err != nil {
		t.Fatal(err)
	}
	mock := &scriptedLLM{}
	agent, _ := NewAgent(Config{Agent: agentir.AgentSpec{Name: "reader", Model: "m"}, Store: mem, LLM: mock})
	_, err := agent.Run(ctx, contract.RunRequest{SessionID: "previous", RunID: "next", Input: "continue"}, nil)
	// Verify both the model view and the transcript saved after the next turn.
	if err != nil || len(mock.reqs) != 1 {
		t.Fatal("expected a successful follow-up", err)
	}
	rec, err := mem.GetSession(ctx, "previous")
	// The next turn must have committed to the same session.
	if err != nil || rec == nil {
		t.Fatal("missing updated session", err)
	}
	current.Content = []contract.ContentPart{{Type: "text", Text: "Look"}, {Type: "image", MimeType: "image/png"}}
	expected := []contract.Message{current, other}
	// The same projection must apply to the stored session and the model.
	for _, messages := range [][]contract.Message{rec.Messages, mock.reqs[0].Messages} {
		// Retain interleaved text and unrelated JSON verbatim while removing the old inline data.
		if len(messages) < 2 || !reflect.DeepEqual(messages[:2], expected) {
			t.Fatal("legacy media leaked or unrelated content changed")
		}
	}
}

// TestDirectAttachmentScope verifies typed IDs and checks that hooks only receive the safe input.
func TestDirectAttachmentScope(t *testing.T) {
	ctx := context.Background()
	files := assets.NewMemoryAssetStore(assets.Config{})
	data := []byte("%PDF-1.4\n1 0 obj << /Type /Page >> endobj\n%%EOF\n")
	file, err := files.Put(ctx, contract.AssetPutRequest{SessionID: "session", UserID: "owner", MimeType: "application/pdf", Data: data})
	// Create a real asset whose owner differs from the first caller.
	if err != nil {
		t.Fatal(err)
	}
	mock := &scriptedLLM{}
	encoded := base64.StdEncoding.EncodeToString(data)
	// Inspect every hook payload without printing raw content on failure.
	hooks := hookFunc(func(_ context.Context, req contract.HookRequest) (contract.HookResponse, error) {
		raw, _ := json.Marshal(req)
		// Tool and model lifecycle metadata must be byte-free throughout the turn.
		if strings.Contains(string(raw), encoded) {
			t.Error("attachment bytes reached a hook")
		}
		return contract.HookResponse{}, nil
	})
	agent, _ := NewAgent(Config{Agent: agentir.AgentSpec{Name: "reader", Model: "m"}, Assets: files, LLM: mock, Hooks: hooks})
	req := contract.RunRequest{SessionID: "session", RunID: "test", Input: []contract.ContentPart{{Type: "file", AssetID: file.ID}}}
	res, _ := agent.Run(ctx, req, nil)
	// Matching the session alone never authorizes another principal.
	if res.Status != contract.StatusFailed || len(mock.reqs) != 0 {
		t.Fatal("foreign attachment accepted")
	}
	req.Principal.UserID = "owner"
	_, err = agent.Run(ctx, req, nil)
	// The authorized provider request must contain the exact data.
	if err != nil || len(mock.reqs) != 1 || mock.reqs[0].Messages[0].Content[0].Base64 != encoded {
		t.Fatal("typed file reference was not resolved")
	}
}

// TestRewrittenInputDropsAttachments keeps a file away from the model once a hook replaced the message that had it.
func TestRewrittenInputDropsAttachments(t *testing.T) {
	data := base64.StdEncoding.EncodeToString([]byte("%PDF-1.4\n1 0 obj << /Type /Page >> endobj\n%%EOF\n"))
	for name, rewrite := range map[string]contract.HookResponse{
		"removed":  {RewrittenInput: "redacted"},
		"replaced": {RewrittenMessages: []contract.Message{{Role: "user", Content: []contract.ContentPart{{Type: "text", Text: "redacted"}}}}},
		"kept":     {},
	} {
		hooks := hookFunc(func(_ context.Context, req contract.HookRequest) (contract.HookResponse, error) {
			if req.Phase == contract.PhaseBeforeModel {
				return rewrite, nil
			}
			return contract.HookResponse{}, nil
		})
		mock := &scriptedLLM{}
		agent, err := NewAgent(Config{Agent: agentir.AgentSpec{Name: "reader", Model: "m"}, LLM: mock, Hooks: hooks})
		if err != nil {
			t.Fatal(err)
		}
		_, err = agent.Run(context.Background(), contract.RunRequest{SessionID: "s", RunID: "r", Input: []contract.ContentPart{{Type: "file", MimeType: "application/pdf", Base64: data}}}, nil)
		if err != nil || len(mock.reqs) != 1 {
			t.Fatalf("%s: %d model requests, %v", name, len(mock.reqs), err)
		}
		raw, _ := json.Marshal(mock.reqs[0].Messages)
		if got := strings.Contains(string(raw), data); got != (name == "kept") {
			t.Errorf("%s: the model got the file: %v", name, got)
		}
	}
}
