//go:build !harnest_slim || harnest_Postgres || harnest_postgres

// Package goruntime verifies PostgreSQL feedback and eval capture store dispatch when Postgres is linked.
package goruntime

import (
	"context"
	"strings"
	"testing"

	"harnest.dev/harnest/internal/agentir"
)

// TestPostgresFeedbackAndEvalStoreWiring checks postgres/postgresql dispatch, missing urlEnv rejection, and unknown kind errors.
func TestPostgresFeedbackAndEvalStoreWiring(t *testing.T) {
	ctx := context.Background()
	for _, kind := range []string{"postgres", "postgresql"} {
		_, fbErr := newFeedbackStore(ctx, &agentir.StorageBackendSpec{Kind: kind})
		// Ensure postgres kinds route to the Postgres factory instead of failing as unsupported.
		if fbErr == nil || strings.Contains(fbErr.Error(), "unsupported feedback backend kind") {
			t.Fatalf("expected postgres feedback dispatch error for %q, got %v", kind, fbErr)
		}
		_, evErr := newEvalCaptureStore(ctx, &agentir.StorageBackendSpec{Kind: kind}, "")
		// Ensure postgres eval kinds route to the Postgres factory instead of failing as unsupported.
		if evErr == nil || strings.Contains(evErr.Error(), "unsupported evals storage kind") {
			t.Fatalf("expected postgres evals dispatch error for %q, got %v", kind, evErr)
		}
	}
	assertPostgresEnvAndUnknownErrors(t, ctx)
}

// assertPostgresEnvAndUnknownErrors checks unset env var rejection and unknown backend kind fail-closed errors.
func assertPostgresEnvAndUnknownErrors(t *testing.T, ctx context.Context) {
	t.Helper()
	envName := "HARNEST_TEST_UNSET_PG_DSN_WAVE7B"
	t.Setenv(envName, "")
	// Require explicit feedback DSN env var errors when unset.
	if _, err := newFeedbackStore(ctx, &agentir.StorageBackendSpec{Kind: "postgres", URLEnv: &envName}); err == nil || !strings.Contains(err.Error(), envName) {
		t.Fatalf("expected unset env var error for feedback, got %v", err)
	}
	// Require explicit evals DSN env var errors when unset.
	if _, err := newEvalCaptureStore(ctx, &agentir.StorageBackendSpec{Kind: "postgresql", URLEnv: &envName}, ""); err == nil || !strings.Contains(err.Error(), envName) {
		t.Fatalf("expected unset env var error for evals, got %v", err)
	}
	// Reject unknown backend kinds explicitly.
	if _, err := newFeedbackStore(ctx, &agentir.StorageBackendSpec{Kind: "oracle"}); err == nil || !strings.Contains(err.Error(), "unsupported feedback backend kind") {
		t.Fatalf("expected unsupported kind error, got %v", err)
	}
}
