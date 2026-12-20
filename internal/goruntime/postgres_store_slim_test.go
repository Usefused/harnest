//go:build harnest_slim && !harnest_Postgres && !harnest_postgres

// Package goruntime verifies PostgreSQL feedback and eval store stubs in slim builds without Postgres.
package goruntime

import (
	"context"
	"strings"
	"testing"

	"harnest.dev/harnest/internal/agentir"
)

// TestPostgresFeedbackAndEvalStoreWiring verifies slim builds reject postgres backends cleanly without linking Postgres drivers.
func TestPostgresFeedbackAndEvalStoreWiring(t *testing.T) {
	ctx := context.Background()
	for _, kind := range []string{"postgres", "postgresql"} {
		_, fbErr := newFeedbackStore(ctx, &agentir.StorageBackendSpec{Kind: kind})
		// Slim builds without harnest_postgres must return the explicit not-linked error.
		if fbErr == nil || !strings.Contains(fbErr.Error(), "not linked") {
			t.Fatalf("expected slim postgres feedback not-linked error for %q, got %v", kind, fbErr)
		}
		_, evErr := newEvalCaptureStore(ctx, &agentir.StorageBackendSpec{Kind: kind}, "")
		// Slim builds without harnest_postgres must return the explicit not-linked error.
		if evErr == nil || !strings.Contains(evErr.Error(), "not linked") {
			t.Fatalf("expected slim postgres evals not-linked error for %q, got %v", kind, evErr)
		}
	}
	// Unknown backend kinds must still fail closed with an unsupported-kind error in slim builds.
	if _, err := newFeedbackStore(ctx, &agentir.StorageBackendSpec{Kind: "oracle"}); err == nil || !strings.Contains(err.Error(), "unsupported feedback backend kind") {
		t.Fatalf("expected unsupported kind error, got %v", err)
	}
}
