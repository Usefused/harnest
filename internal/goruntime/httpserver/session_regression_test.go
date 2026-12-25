// Package httpserver checks how native turn projections and file lifetimes interact with HTTP.
package httpserver

import (
	"context"
	"encoding/json"
	"errors"
	"net/http/httptest"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"harnest.dev/harnest/internal/agentir"
	"harnest.dev/harnest/internal/goruntime/assets"
	"harnest.dev/harnest/internal/goruntime/contract"
	"harnest.dev/harnest/internal/goruntime/llm"
	"harnest.dev/harnest/internal/goruntime/loop"
	"harnest.dev/harnest/internal/goruntime/store"
	"harnest.dev/harnest/internal/goruntime/work"
)

type regressionModel struct{}

// Stream emits a synthetic model reply like the streaming model clients do.
func (regressionModel) Stream(_ context.Context, _ llm.StreamRequest, emit contract.EmitFunc) (llm.StreamResult, error) {
	emit(contract.StreamEvent{Type: "text.delta", Data: map[string]any{"text": "ORIGINAL"}})
	return llm.StreamResult{Text: "ORIGINAL"}, nil
}

type regressionHook string

// RunPhase replaces the synthetic model reply at a chosen lifecycle phase.
func (phase regressionHook) RunPhase(_ context.Context, req contract.HookRequest) (contract.HookResponse, error) {
	// Only one hook is configured on each run.
	if req.Phase == string(phase) {
		return contract.HookResponse{RewrittenOutput: "REPLACED"}, nil
	}
	return contract.HookResponse{}, nil
}

// regressionReq runs the real server without a network listener.
func regressionReq(t *testing.T, s *Server, method, path, body, contentType string, want int) string {
	t.Helper()
	req := httptest.NewRequest(method, path, strings.NewReader(body))
	req.Header.Set("X-User", "alice")
	req.Header.Set("Content-Type", contentType)
	w := httptest.NewRecorder()
	s.ServeHTTP(w, req)
	// Reject missing routes or invalid test setup.
	if w.Code != want {
		t.Fatalf("%s %s returned %d: %s", method, path, w.Code, w.Body.String())
	}
	return w.Body.String()
}

// TestGovernedAnswerProjections compares final results with event projections and saved sessions.
func TestGovernedAnswerProjections(t *testing.T) {
	for _, p := range []string{"after_model", "after_invoke"} {
		mem := store.NewMemoryStore()
		key := "answer"
		a, err := loop.NewAgent(loop.Config{Agent: agentir.AgentSpec{Name: "main", Model: "m", OutputKey: &key}, Store: mem, LLM: regressionModel{}, Hooks: regressionHook(p)})
		// Ensure the real loop is configured.
		if err != nil {
			t.Fatal(err)
		}
		s, err := New(Config{Document: newTestDoc(false, false, false), Store: mem, Auth: headerAuth, Runnable: a})
		// Reject test setup failures.
		if err != nil {
			t.Fatal(err)
		}
		regressionReq(t, s, "POST", "/sessions", `{"id":"s1"}`, "application/json", 201)
		raw := regressionReq(t, s, "POST", "/responses", `{"sessionId":"s1","input":"hello"}`, "application/json", 200)
		var wire map[string]any
		// Require a normal JSON receipt.
		if err = json.Unmarshal([]byte(raw), &wire); err != nil {
			t.Fatal(err)
		}
		rec, _ := mem.GetSession(context.Background(), "s1")
		sse := regressionReq(t, s, "POST", "/responses", `{"sessionId":"s1","input":"hello","stream":true}`, "application/json", 200)
		assertAnswerProjections(t, p, raw, sse, wire, rec, key)
	}
}

// assertAnswerProjections checks the text, events, transcript and output key together.
func assertAnswerProjections(t *testing.T, p, raw, sse string, wire map[string]any, rec *contract.SessionRecord, key string) {
	t.Helper()
	// Every public and durable projection must use the final governed answer.
	if wire["outputText"] != "REPLACED" || strings.Contains(raw, "ORIGINAL") || strings.Contains(sse, "ORIGINAL") || !strings.Contains(sse, "REPLACED") {
		t.Errorf("%s left inconsistent projections of the model answer", p)
	}
	// The transcript and output key must hold the same approved value.
	if rec.Messages[len(rec.Messages)-1].Content[0].Text != "REPLACED" || rec.State[key] != "REPLACED" {
		t.Errorf("%s persisted an unapproved answer", p)
	}
}

// regressionServer reopens a real SQLite session store and filesystem asset store.
func regressionServer(t *testing.T, dir string) (*Server, *store.SQLiteStore, *assets.FilesystemAssetStore) {
	t.Helper()
	db, err := store.NewSQLiteStore(filepath.Join(dir, "sessions.db"))
	// Stop if durable storage is unavailable.
	if err != nil {
		t.Fatal(err)
	}
	blobs, err := assets.NewFilesystemAssetStore(filepath.Join(dir, "assets"), assets.Config{})
	// Ensure this test exercises durable attachment data.
	if err != nil {
		t.Fatal(err)
	}
	s, err := New(Config{Document: newTestDoc(false, false, false), Store: db, Assets: blobs, Auth: headerAuth, Runnable: &fakeRunnable{}})
	// Fail setup before the synthetic requests.
	if err != nil {
		t.Fatal(err)
	}
	return s, db, blobs
}

// TestDeleteSessionReclaimsPrivateCrons checks that paused schedules leave no stored prompts.
func TestDeleteSessionReclaimsPrivateCrons(t *testing.T) {
	dir := t.TempDir()
	s, db, _ := regressionServer(t, dir)
	defer db.Close()
	ts, err := work.NewJSONFileTaskStore(filepath.Join(dir, "jobs.json"))
	// Inspect a durable snapshot independently of the scheduler's public projection.
	if err != nil {
		t.Fatal(err)
	}
	scheduler := work.NewScheduler(work.Config{Store: ts})
	defer scheduler.Close()
	s.work = scheduler
	regressionReq(t, s, "POST", "/sessions", `{"id":"private"}`, "application/json", 201)
	rec, err := db.GetSession(context.Background(), "private")
	// Require the same session lifetime seen by the server.
	if err != nil || rec == nil {
		t.Fatalf("missing session: %v", err)
	}
	owner := contract.CronOwner{UserID: rec.UserID, SessionID: rec.ID, CreatedAt: rec.CreatedAt, AgentID: "main"}
	out, err := scheduler.ManageCron(owner, work.CronRequest{Action: "create", Target: "remind", Name: "private", Schedule: "* * * * *", Prompt: "sensitive"}, "")
	// A dormant job cannot rely on a later execution to reclaim its input.
	if err != nil {
		t.Fatal(err)
	}
	if _, err := scheduler.ManageCron(owner, work.CronRequest{Action: "pause", ID: out.(work.DynamicCronState).ID}, ""); err != nil {
		t.Fatal(err)
	}
	regressionReq(t, s, "DELETE", "/sessions/private", "", "", 204)
	snap, err := ts.Load()
	// Check the on-disk snapshot, not just omission from a listing.
	if err != nil || len(snap.DynamicCrons) != 0 {
		t.Fatalf("session jobs survived deletion: %v", err)
	}
}

// TestDeleteSessionReclaimsUploadsAcrossRestart compares deletion with and without a server restart.
func TestDeleteSessionReclaimsUploadsAcrossRestart(t *testing.T) {
	for _, restart := range []bool{false, true} {
		dir := t.TempDir()
		s, db, blobs := regressionServer(t, dir)
		regressionReq(t, s, "POST", "/sessions", `{"id":"s1"}`, "application/json", 201)
		raw := regressionReq(t, s, "POST", "/sessions/s1/assets", "first,second\n1,2\n", "text/csv", 201)
		var upload struct {
			AssetID string `json:"assetId"`
		}
		// Require the exact server-issued identifier.
		if err := json.Unmarshal([]byte(raw), &upload); err != nil {
			t.Fatal(err)
		}
		// Compare a fresh instance against the live server.
		if restart {
			db.Close()
			s, db, blobs = regressionServer(t, dir)
		}
		regressionReq(t, s, "DELETE", "/sessions/s1", "", "application/json", 204)
		rec, err := blobs.Get(context.Background(), upload.AssetID)
		// Distinguish a missing asset from an unexpected store failure.
		if err != nil {
			t.Fatal(err)
		}
		// A successful session deletion should reclaim the durable file.
		if rec != nil {
			t.Errorf("file was retained after session deletion, restart=%t", restart)
		}
		db.Close()
	}
}

// interruptedCleanup models a custom asset backend that fails after one successful deletion.
type interruptedCleanup struct {
	contract.AssetStore
	deleted int
}

// Delete fails once without exposing the backend diagnostic to the HTTP client.
func (s *interruptedCleanup) Delete(ctx context.Context, id string) error {
	s.deleted++
	// The first successful removal must stay idempotent on retry.
	if s.deleted == 2 {
		return errors.New("private storage diagnostic")
	}
	return s.AssetStore.Delete(ctx, id)
}

// TestRetrySessionCleanup covers journal recovery after a partial failure and server restart.
func TestRetrySessionCleanup(t *testing.T) {
	ctx := context.Background()
	db := store.NewMemoryStore()
	files := &interruptedCleanup{AssetStore: assets.NewMemoryAssetStore(assets.Config{})}
	cfg := Config{Document: newTestDoc(false, false, false), Store: db, Assets: files, Auth: headerAuth, Runnable: &fakeRunnable{}}
	s, err := New(cfg)
	// Use the normal public upload routes with a custom backend.
	if err != nil {
		t.Fatal(err)
	}
	regressionReq(t, s, "POST", "/sessions", `{"id":"s1"}`, "application/json", 201)
	for range 2 {
		regressionReq(t, s, "POST", "/sessions/s1/assets", "x,y\n1,2\n", "text/csv", 201)
	}
	raw := regressionReq(t, s, "DELETE", "/sessions/s1", "", "application/json", 500)
	rec, err := db.GetSession(ctx, "s1")
	// A failed delete must keep the session retryable without leaking backend details.
	if err != nil || rec == nil || strings.Contains(raw, "private storage") {
		t.Fatalf("failed to retain retryable session: %v", err)
	}
	s, err = New(cfg)
	// A fresh HTTP instance must recover the IDs solely from the journal.
	if err != nil {
		t.Fatal(err)
	}
	regressionReq(t, s, "DELETE", "/sessions/s1", "", "application/json", 204)
	// Only the unremoved second upload needs to be retried.
	if files.deleted != 3 {
		t.Fatalf("got %d delete attempts", files.deleted)
	}
}

// TestExpiryReclaimsOnlyOwnedAssets covers idle expiration and direct file removal.
func TestExpiryReclaimsOnlyOwnedAssets(t *testing.T) {
	ctx := context.Background()
	s, db, files := regressionServer(t, t.TempDir())
	defer db.Close()
	regressionReq(t, s, "POST", "/sessions", `{"id":"s1"}`, "application/json", 201)
	for id, owner := range map[string][2]string{"mine": {"s1", "alice"}, "removed": {"s1", "alice"}, "other": {"s1", "bob"}, "separate": {"s2", "alice"}} {
		// Persist distinct ownership pairs to catch comparisons on just one field.
		if _, err := files.Put(ctx, contract.AssetPutRequest{ID: id, SessionID: owner[0], UserID: owner[1], Data: []byte("data")}); err != nil {
			t.Fatal(err)
		}
	}
	regressionReq(t, s, "DELETE", "/sessions/s1/assets/removed", "", "application/json", 204)
	past := time.Now().UTC().Add(-time.Minute)
	// Force the next read to perform lazy expiry without a timing dependency.
	if err := db.PutSession(ctx, &contract.SessionRecord{ID: "s1", UserID: "alice", ExpiresAt: &past}); err != nil {
		t.Fatal(err)
	}
	regressionReq(t, s, "GET", "/sessions/s1", "", "application/json", 404)
	for id, keep := range map[string]bool{"mine": false, "removed": false, "other": true, "separate": true} {
		rec, err := files.Get(ctx, id)
		// Idle cleanup is scoped to the exact session and user pair.
		if err != nil || (rec != nil) != keep {
			t.Errorf("asset %s present=%v want=%v err=%v", id, rec != nil, keep, err)
		}
	}
}

type interleavedTurnModel struct{ during func() }

// Stream allows a second independent HTTP request to finish during the first inference.
func (m *interleavedTurnModel) Stream(_ context.Context, req llm.StreamRequest, _ contract.EmitFunc) (llm.StreamResult, error) {
	// Interleave only the first call, letting later requests complete normally.
	if action := m.during; action != nil {
		m.during = nil
		action()
	}
	return llm.StreamResult{Text: "answer " + req.Messages[len(req.Messages)-1].Content[0].Text}, nil
}

// TestInFlightResponseKeepsConcurrentChanges interleaves writes and deletion during inference.
func TestInFlightResponseKeepsConcurrentChanges(t *testing.T) {
	for _, action := range []string{"turn", "delete", "replace", "patch"} {
		m := &interleavedTurnModel{}
		mem := store.NewMemoryStore()
		a, err := loop.NewAgent(loop.Config{Agent: agentir.AgentSpec{Name: "main", Model: "m"}, Store: mem, LLM: m})
		// Use the native loop for both calls.
		if err != nil {
			t.Fatal(err)
		}
		s, err := New(Config{Document: newTestDoc(false, false, false), Store: mem, Auth: headerAuth, Runnable: a})
		// Run the normal HTTP handlers and session persistence.
		if err != nil {
			t.Fatal(err)
		}
		regressionReq(t, s, "POST", "/sessions", `{"id":"s1"}`, "application/json", 201)
		// Complete the second operation before the first model returns.
		m.during = func() {
			switch action {
			// A replacement with the same ID still represents a new conversation.
			case "delete", "replace":
				regressionReq(t, s, "DELETE", "/sessions/s1", "", "application/json", 204)
				// Reuse the ID before the earlier inference returns.
				if action == "replace" {
					regressionReq(t, s, "POST", "/sessions", `{"id":"s1"}`, "application/json", 201)
				}
			// A concurrent patch must survive the older turn's state write.
			case "patch":
				regressionReq(t, s, "PATCH", "/sessions/s1", `{"stateDelta":{"other":"new"}}`, "application/json", 200)
			default:
				regressionReq(t, s, "POST", "/responses", `{"sessionId":"s1","input":"SECOND"}`, "application/json", 200)
			}
		}
		regressionReq(t, s, "POST", "/responses", `{"sessionId":"s1","input":"FIRST"}`, "application/json", 200)
		rec, err := mem.GetSession(context.Background(), "s1")
		// Store errors must not be confused with absent sessions.
		if err != nil {
			t.Fatal(err)
		}
		regressionOverlapResult(t, action, rec)
	}
}

// regressionOverlapResult checks session existence and persistence of both successful turns.
func regressionOverlapResult(t *testing.T, action string, rec *contract.SessionRecord) {
	t.Helper()
	// A deleted session should stay deleted.
	if rec == nil {
		// An absent session is correct only for the delete interleaving.
		if action != "delete" {
			t.Error("session missing after two successful turns")
		}
		return
	}
	var texts []string
	for _, msg := range rec.Messages {
		texts = append(texts, msg.Content[0].Text)
	}
	want := map[string]string{
		"turn":    "SECOND|answer SECOND|FIRST|answer FIRST",
		"replace": "",
		"patch":   "FIRST|answer FIRST",
	}
	// A state edit can commit without affecting message order.
	if action == "patch" && rec.State["other"] != "new" {
		t.Errorf("concurrent patch was lost")
	}
	// Only the delete action expects no record at all.
	if expected, ok := want[action]; !ok || strings.Join(texts, "|") != expected {
		t.Errorf("stale write after %s: %q", action, texts)
	}
}
