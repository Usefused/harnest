// Checks over HTTP that memory belongs to one known person and never to a shared name.
package goruntime

import (
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"harnest.dev/harnest/internal/agentir"
)

// memoryServer serves an agent that remembers every message, with the given sign-in.
func memoryServer(t *testing.T, auth *agentir.AuthRuntimeSpec) (*httptest.Server, *Runtime, *scriptedModels) {
	t.Helper()
	models := newScriptedModels()
	models.set("small-1", say(`{"fields": {"decisions": ["secret plan"]}}`))
	rt := featureRuntime(t, models, everyTurn(), func(doc *agentir.Document, _ *BuildOptions) { doc.Runtime.Auth = auth })
	srv := httptest.NewServer(rt.Handler)
	t.Cleanup(srv.Close)
	return srv, rt, models
}

// ask sends one message with headers and returns the status and body.
func ask(t *testing.T, srv *httptest.Server, headers map[string]string, body map[string]any) (int, string) {
	t.Helper()
	raw, _ := json.Marshal(body)
	req, _ := http.NewRequest(http.MethodPost, srv.URL+"/responses", strings.NewReader(string(raw)))
	req.Header.Set("Content-Type", "application/json")
	for name, value := range headers {
		req.Header.Set(name, value)
	}
	res, err := http.DefaultClient.Do(req)
	if err != nil {
		t.Fatal(err)
	}
	defer res.Body.Close()
	out, _ := io.ReadAll(res.Body)
	return res.StatusCode, string(out)
}

// claims names another user in the only free-form field of a request.
func claims(user string) map[string]any {
	return map[string]any{
		"input": "hello", "metadata": map[string]any{"user_id": user, "userId": user},
	}
}

// TestSharedNamesHaveNoMemory covers servers whose callers cannot be told apart, whatever ID a caller claims.
func TestSharedNamesHaveNoMemory(t *testing.T) {
	t.Setenv("TEST_SERVER_TOKEN", "s3cret")
	token, header := "TEST_SERVER_TOKEN", "X-Key"
	for name, test := range map[string]struct {
		auth    *agentir.AuthRuntimeSpec
		headers map[string]string
	}{
		"no sign-in":    {nil, nil},
		"shared token":  {&agentir.AuthRuntimeSpec{Mode: "bearer_env", TokenEnv: &token}, map[string]string{"Authorization": "Bearer s3cret"}},
		"shared header": {&agentir.AuthRuntimeSpec{Mode: "header", HeaderName: &header, TokenEnv: &token}, map[string]string{"X-Key": "s3cret"}},
	} {
		t.Run(name, func(t *testing.T) {
			srv, rt, models := memoryServer(t, test.auth)
			for range 2 {
				if status, body := ask(t, srv, test.headers, claims("ana")); status != http.StatusOK {
					t.Fatalf("status %d: %s", status, body)
				}
			}
			if note := strings.Join(rt.FeatureStatus(), "\n"); !strings.Contains(note, "nothing is saved or loaded until users sign in") {
				t.Fatalf("startup does not explain it: %q", note)
			}
			_ = rt.Close()
			if n := len(models.requests("small-1")); n != 0 {
				t.Fatalf("%d extractions for callers that share a name", n)
			}
		})
	}
}

// TestMemoryFollowsTheSignIn checks that a signed-in caller cannot reach another user's memory by naming them.
func TestMemoryFollowsTheSignIn(t *testing.T) {
	header := "X-User"
	srv, rt, models := memoryServer(t, &agentir.AuthRuntimeSpec{Mode: "header", HeaderName: &header})
	as := func(user string) map[string]string { return map[string]string{"X-User": user} }
	_, body := ask(t, srv, as("ana"), map[string]any{"input": "hello"})
	var first struct {
		SessionID string `json:"sessionId"`
	}
	if err := json.Unmarshal([]byte(body), &first); err != nil || first.SessionID == "" {
		t.Fatalf("no session in %s", body)
	}
	eventually(t, "memory of ana", func() bool { return position(rt, first.SessionID) == 2 })

	assertNoUserField(t, srv, as("bob"))
	// Only ana's own next conversation has it.
	if status, body := ask(t, srv, as("bob"), claims("ana")); status != http.StatusOK {
		t.Fatalf("status %d: %s", status, body)
	}
	if text := prompt(models.requests("main")[1]); strings.Contains(text, "secret plan") {
		t.Fatalf("bob got ana's memory: %s", text)
	}
	stolen := claims("ana")
	stolen["sessionId"] = first.SessionID
	if status, _ := ask(t, srv, as("bob"), stolen); status == http.StatusOK {
		t.Fatal("bob continued ana's conversation")
	}
	ask(t, srv, as("ana"), map[string]any{"input": "again"})
	asked := models.requests("main")
	if text := prompt(asked[len(asked)-1]); !strings.Contains(text, "secret plan") {
		t.Fatalf("ana lost her memory: %s", text)
	}
	// Without the header there is no caller at all.
	if status, _ := ask(t, srv, nil, claims("ana")); status != http.StatusUnauthorized {
		t.Fatalf("status without sign-in: %d", status)
	}
	if note := fmt.Sprint(rt.FeatureStatus()); note != "[memory: on]" {
		t.Fatalf("status: %s", note)
	}
}

// assertNoUserField checks that a request has no field for a user.
func assertNoUserField(t *testing.T, srv *httptest.Server, caller map[string]string) {
	t.Helper()
	for _, field := range []string{"userId", "user_id", "user"} {
		if status, _ := ask(t, srv, caller, map[string]any{"input": "hello", field: "ana"}); status != http.StatusBadRequest {
			t.Fatalf("a request with %q got status %d", field, status)
		}
	}
}

// TestVisitorNamesFromHooksHaveNoMemory covers the names that applications give to people who are not signed in.
func TestVisitorNamesFromHooksHaveNoMemory(t *testing.T) {
	models := newScriptedModels()
	models.set("small-1", say(`{"fields": {"decisions": ["x"]}}`))
	rt := featureRuntime(t, models, everyTurn(), nil)
	for i, name := range []string{"anonymous", "Anonymous", " default ", "bearer-user", "header-user"} {
		turn(t, rt, fmt.Sprintf("s%d", i), name, "hello")
	}
	_ = rt.Close()
	if n := len(models.requests("small-1")); n != 0 {
		t.Fatalf("%d extractions", n)
	}
}
