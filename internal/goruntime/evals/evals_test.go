//go:build !harnest_slim || harnest_SQLite

// Package evals tests privacy redaction, sampling policy selection, and memory/SQLite capture persistence.
package evals

import (
	"context"
	"path/filepath"
	"strings"
	"testing"

	"harnest.dev/harnest/internal/goruntime/contract"
)

// Compile-time assertions that both backends satisfy contract.EvalCaptureStore.
var (
	_ contract.EvalCaptureStore = (*MemoryStore)(nil)
	_ contract.EvalCaptureStore = (*SQLiteStore)(nil)
)

// TestRedactionStripsSecretsAndPII verifies Bearer tokens, API keys, passwords, and emails are scrubbed.
func TestRedactionStripsSecretsAndPII(t *testing.T) {
	raw := "Authorization: Bearer tok_123456 key=sk-abcdefghijkl password=supersecret email=alice@example.com"
	cleaned := RedactText(raw)
	for _, secret := range []string{"tok_123456", "sk-abcdefghijkl", "supersecret", "alice@example.com"} {
		if strings.Contains(cleaned, secret) {
			t.Fatalf("expected %q redacted from %q", secret, cleaned)
		}
	}
	m := RedactMap(map[string]any{
		"api_key": "raw-key",
		"nested":  map[string]any{"note": "contact bob@example.com"},
		"ok":      42,
	})
	if m["api_key"] != redactedToken {
		t.Fatalf("expected api_key redacted, got %v", m["api_key"])
	}
	if strings.Contains(m["nested"].(map[string]any)["note"].(string), "bob@example.com") {
		t.Fatalf("expected nested email redacted, got %v", m["nested"])
	}
}

// TestSelectorPolicy verifies failure override, outcome filtering, and deterministic sampling.
func TestSelectorPolicy(t *testing.T) {
	sel := Selector{SampleRate: 0, AlwaysCaptureFail: true}
	if !sel.ShouldCapture("r1", "failed") {
		t.Fatalf("expected failed outcome captured even at 0 sample rate")
	}
	if sel.ShouldCapture("r1", "done") {
		t.Fatalf("expected done outcome dropped at 0 sample rate")
	}
	half := Selector{SampleRate: 0.5}
	first := half.ShouldCapture("deterministic-key", "done")
	if half.ShouldCapture("deterministic-key", "done") != first {
		t.Fatalf("expected deterministic sampling decision")
	}
}

// TestEvalCaptureStoresPersistRedacted verifies memory and SQLite stores redact before saving and survive reopen.
func TestEvalCaptureStoresPersistRedacted(t *testing.T) {
	runEvalSuite(t, NewMemoryStore())

	dbPath := filepath.Join(t.TempDir(), "evals.db")
	sq, err := NewSQLiteStore(dbPath)
	if err != nil {
		t.Fatalf("NewSQLiteStore: %v", err)
	}
	runEvalSuite(t, sq)
	if err := sq.Close(); err != nil {
		t.Fatalf("Close: %v", err)
	}

	reopened, err := NewSQLiteStore(dbPath)
	if err != nil {
		t.Fatalf("reopen NewSQLiteStore: %v", err)
	}
	defer reopened.Close()
	got, err := reopened.Get(context.Background(), "ev-1")
	if err != nil || got == nil {
		t.Fatalf("expected ev-1 persisted after reopen, got %+v err=%v", got, err)
	}
	if got.Metadata["token"] != redactedToken {
		t.Fatalf("expected token redacted in persisted eval record, got %v", got.Metadata["token"])
	}
}

// runEvalSuite exercises Save, Get, List, and automatic redaction.
func runEvalSuite(t *testing.T, es contract.EvalCaptureStore) {
	t.Helper()
	ctx := context.Background()
	err := es.Save(ctx, contract.EvalCaptureRecord{
		ID:         "ev-1",
		ResponseID: "r1",
		Outcome:    "done",
		Scores:     map[string]any{"quality": 0.9},
		Metadata:   map[string]any{"token": "secret-val", "note": "Bearer abcdef"},
	})
	if err != nil {
		t.Fatalf("Save ev-1: %v", err)
	}
	list, err := es.List(ctx, 10)
	if err != nil || len(list) != 1 || strings.Contains(list[0].Metadata["note"].(string), "abcdef") {
		t.Fatalf("unexpected eval list: %+v err=%v", list, err)
	}
}
