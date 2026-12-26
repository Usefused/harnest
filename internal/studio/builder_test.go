// Tests Build with AI against a scripted model: settings, reading rounds, corrections and reviews.
package studio

import (
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"testing/fstest"

	"harnest.dev/harnest/internal/goruntime/llm"
)

// scriptedModel answers with one text after the other and records what it was asked.
type scriptedModel struct {
	replies  []string
	requests []string
	status   int
}

// ServeHTTP speaks the streaming chat protocol.
func (m *scriptedModel) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	raw, _ := io.ReadAll(r.Body)
	m.requests = append(m.requests, string(raw))
	if m.status != 0 {
		w.WriteHeader(m.status)
		_, _ = io.WriteString(w, `{"error":{"message":"bad key sk-secret"}}`)
		return
	}
	reply := `{"kind":"message","summary":"The script is over."}`
	if len(m.replies) > 0 {
		reply, m.replies = m.replies[0], m.replies[1:]
	}
	text, _ := json.Marshal(reply)
	w.Header().Set("Content-Type", "text/event-stream")
	_, _ = fmt.Fprintf(w, "data: {\"choices\":[{\"delta\":{\"content\":%s}}]}\n\ndata: {\"choices\":[{\"delta\":{},\"finish_reason\":\"stop\"}]}\n\ndata: [DONE]\n\n", text)
}

// newScriptedStudio starts a server whose builder model follows a script.
func newScriptedStudio(t *testing.T, model *scriptedModel, packs ...string) (*Server, string) {
	t.Helper()
	upstream := httptest.NewServer(model)
	t.Cleanup(upstream.Close)
	t.Setenv("HARNEST_BUILDER_MODEL", "openai/test-model")
	t.Setenv("HARNEST_BUILDER_API_KEY", "test-key")
	t.Setenv("HARNEST_BUILDER_API_BASE", upstream.URL+"/v1")
	return newConfiguredStudio(t, Config{
		Setup:  companySetup(packs...),
		Guides: fstest.MapFS{firstGuide: {Data: []byte("Start here.")}, "harnest-authoring/references/layout.md": {Data: []byte("Folders decide.")}},
		Samples: func(string) (string, map[string]string) {
			return "go", map[string]string{"tools/sample.go": "package tools\n"}
		},
	})
}

// TestBuilderReadsBeforeItChanges follows source and guide requests, repairs a syntax error and never writes.
func TestBuilderReadsBeforeItChanges(t *testing.T) {
	model := &scriptedModel{replies: []string{
		`{"read_guides":["harnest-authoring/references/layout.md"]}`,
		// An unseen file is read first, even when the model skips the request for it.
		`{"summary":"guess","files":[{"path":"instructions.md","text":"guessed"}]}`,
		"Here it is:\n```json\n{\"summary\":\"broken\",\"files\":[{\"path\":\"tools/echo.go\",\"text\":\"package tools\\nfunc (\"}]}\n```",
		`{"summary":"Adds echo","files":[{"path":"tools/echo.go","text":"package tools\n"},{"path":"instructions.md","text":"Be brief.\n"}]}`,
	}}
	srv, project := newScriptedStudio(t, model)
	body := map[string]any{"project": "alpha", "prompt": "Add echo", "paths": []string{"agent.go"}, "allow_related_source": true}
	proposal := call(t, srv, "POST", "/api/propose", body, 200)
	files := proposal["files"].([]any)
	if proposal["summary"] != "Adds echo" || len(files) != 2 || files[1].(map[string]any)["before"] != "Be helpful.\n" {
		t.Fatalf("unexpected proposal: %v", proposal)
	}
	for index, want := range []string{"Start here.", "Folders decide.", "Be helpful.", "tools/echo.go, line 2"} {
		if !strings.Contains(model.requests[index], want) {
			t.Errorf("request %d does not contain %q", index, want)
		}
	}
	if !strings.Contains(model.requests[0], `\"language\":\"go\"`) || strings.Contains(model.requests[0], "Be helpful.") {
		t.Error("the first request must name the language and contain only selected source")
	}
	if readTestFile(t, project, "tools/echo.go") != "" {
		t.Fatal("a proposal must not change the project")
	}
}

// TestBuilderRespectsPermissions stops when it needs source, Fused data or files that the user did not allow.
func TestBuilderRespectsPermissions(t *testing.T) {
	for want, reply := range map[string]string{
		"allow related source":  `{"read_files":["instructions.md"]}`,
		"Allow Fused discovery": `{"fused_discover":{"action":"services"}}`,
		"could not prepare":     `{"summary":"x","files":[{"path":"../escape.go","text":"x"}]}`,
		"twice":                 `{"summary":"x","files":[{"path":"a.md","text":"x"},{"path":"a.md","text":"y"}]}`,
	} {
		srv, _ := newScriptedStudio(t, &scriptedModel{replies: []string{reply, reply}})
		recorder := doStudioRequest(t, srv, "POST", "/api/propose", "Bearer "+srv.Token(), map[string]any{"project": "alpha", "prompt": "x"})
		if recorder.Code == 200 || !strings.Contains(recorder.Body.String(), want) {
			t.Errorf("want %q, got %d %s", want, recorder.Code, recorder.Body.String())
		}
	}
}

// TestBuilderPreparesReviews turns pack and MCP answers into the reviews that the browser can apply.
func TestBuilderPreparesReviews(t *testing.T) {
	model := &scriptedModel{replies: []string{
		`{"summary":"x","pack_resources":["acme/kind"]}`,
		`{"mcp_plan":{"kind":"http","resource":"crm","url":"https://crm.example/mcp","bearer":"made-up","project":"../other"}}`,
		"Just a sentence.",
	}}
	srv, _ := newScriptedStudio(t, model, writeTestPack(t, testPack))
	ask := func() map[string]any {
		return call(t, srv, "POST", "/api/propose", map[string]any{"project": "alpha", "prompt": "x"}, 200)
	}
	if pack := ask(); pack["pack_review"] == nil {
		t.Fatalf("unexpected pack review: %v", pack)
	}
	connection := ask()
	if connection["mcp_review"] == nil || strings.Contains(fmt.Sprint(connection), "made-up") {
		t.Fatalf("unexpected connection: %v", connection)
	}
	if message := ask(); message["kind"] != "message" || message["summary"] != "Just a sentence." {
		t.Fatalf("unexpected message: %v", message)
	}
	if !strings.Contains(model.requests[0], "Be kind.") {
		t.Error("company guidance is missing")
	}
}

// TestBuilderStreamsProgress sends AG-UI events and ends a failed run with an error that hides provider text.
func TestBuilderStreamsProgress(t *testing.T) {
	model := &scriptedModel{}
	srv, _ := newScriptedStudio(t, model)
	stream := func() string {
		return doStudioRequest(t, srv, "POST", "/api/agui", "Bearer "+srv.Token(), map[string]any{
			"threadId": "t1", "runId": "r1", "messages": []map[string]string{{"role": "user", "content": "Help"}},
			"forwardedProps": map[string]any{"project": "alpha"},
		}).Body.String()
	}
	events := stream()
	for _, want := range []string{"RUN_STARTED", "studio.activity", "studio.proposal", "RUN_FINISHED", "The script is over."} {
		if !strings.Contains(events, want) {
			t.Errorf("%q is missing:\n%s", want, events)
		}
	}
	model.status = 401
	if events = stream(); !strings.Contains(events, "RUN_ERROR") || !strings.Contains(events, "rejected the API key") || strings.Contains(events, "sk-secret") {
		t.Errorf("unexpected failure:\n%s", events)
	}
}

// clearBuilderEnvironment removes the settings of the computer that runs the tests.
func clearBuilderEnvironment(t *testing.T) {
	t.Helper()
	for _, name := range []string{
		"HARNEST_BUILDER_MODEL", "HARNEST_BUILDER_API_KEY", "HARNEST_BUILDER_API_BASE", "HARNEST_BUILDER_CA_BUNDLE",
		"HARNEST_BUILDER_TIMEOUT_SECONDS", "HARNEST_BUILDER_MAX_TOKENS", "OPENAI_MODEL", "OPENAI_API_KEY", "OPENAI_BASE_URL",
		"ANTHROPIC_API_KEY", "GEMINI_API_KEY", "GOOGLE_API_KEY",
	} {
		t.Setenv(name, "")
	}
}

// TestBuilderChoosesProviderAndKey never sends one provider's key to another.
func TestBuilderChoosesProviderAndKey(t *testing.T) {
	clearBuilderEnvironment(t)
	t.Setenv("OPENAI_API_KEY", "openai-key")
	t.Setenv("ANTHROPIC_API_KEY", "anthropic-key")
	config, err := newBuilderConfig(nil)
	if err != nil {
		t.Fatal(err)
	}
	for model, want := range map[string][3]string{
		"openai/gpt-x":      {llm.APIStyleChatCompletions, "gpt-x", "openai-key"},
		"anthropic/claude":  {llm.APIStyleAnthropicMessages, "claude", "anthropic-key"},
		"claude-x":          {llm.APIStyleAnthropicMessages, "claude-x", "anthropic-key"},
		"ollama/llama3":     {llm.APIStyleChatCompletions, "llama3", ""},
		"meta-llama/llama3": {llm.APIStyleChatCompletions, "meta-llama/llama3", "openai-key"},
	} {
		got, err := config.resolve(builderRequest{Model: model})
		if err != nil || [3]string{got.APIStyle, got.Model, got.APIKey} != want {
			t.Errorf("%s: got %s %s, %v", model, got.APIStyle, got.Model, err)
		}
	}
	for _, model := range []string{"", "gemini/x"} {
		if _, err := config.resolve(builderRequest{Model: model}); err == nil {
			t.Errorf("%q needs a model name or key", model)
		}
	}
}

// TestBuilderSettingsComeFromPacksAndEnvironment lets the environment decide over a pack.
func TestBuilderSettingsComeFromPacksAndEnvironment(t *testing.T) {
	clearBuilderEnvironment(t)
	t.Setenv("ACME_KEY", "company-key")
	srv, _ := newTestStudio(t, writeTestPack(t, testPack))
	config, err := srv.builder.resolve(builderRequest{MaxTokens: 1 << 30})
	if err != nil {
		t.Fatal(err)
	}
	if got := [3]string{config.Model, config.APIKey, config.BaseURL}; got != [3]string{"company", "company-key", "https://ai.acme.example/v1"} || *config.MaxOutputTokens != maxBuilderMaxTokens {
		t.Fatalf("unexpected settings: %+v", config)
	}
	settings := call(t, srv, "GET", "/api/workspace", nil, 200)["llm"].(map[string]any)
	if settings["timeout"] != 60.0 || settings["max_tokens"] != 900.0 || strings.Contains(fmt.Sprint(settings), "company-key") {
		t.Fatalf("unexpected settings for the browser: %v", settings)
	}
	t.Setenv("HARNEST_BUILDER_MODEL", "anthropic/local")
	t.Setenv("HARNEST_BUILDER_TIMEOUT_SECONDS", "5")
	srv, _ = newTestStudio(t, writeTestPack(t, testPack))
	if srv.builder.model != "anthropic/local" || srv.builder.timeout != 5 {
		t.Fatalf("the environment must decide: %+v", srv.builder)
	}
}

// TestBuilderRejectsAPrivateKeyAsCertificate keeps private keys out of company packs.
func TestBuilderRejectsAPrivateKeyAsCertificate(t *testing.T) {
	clearBuilderEnvironment(t)
	file := filepath.Join(t.TempDir(), "ca.pem")
	if err := os.WriteFile(file, []byte("-----BEGIN PRIVATE KEY-----\nAA==\n-----END PRIVATE KEY-----\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	t.Setenv("HARNEST_BUILDER_CA_BUNDLE", file)
	if _, err := newBuilderConfig(nil); err == nil || !strings.Contains(err.Error(), "certificates") {
		t.Fatalf("unexpected result: %v", err)
	}
}
