//go:build !harnest_Postgres && !harnest_postgres

// Package goruntime returns explicit opt-in errors for PostgreSQL feedback and eval backends when Postgres is not linked.
package goruntime

import (
	"context"
	"fmt"

	"harnest.dev/harnest/internal/agentir"
	"harnest.dev/harnest/internal/goruntime/contract"
)

// newPostgresFeedbackStore rejects postgres feedback backends unless the opt-in Postgres driver is linked.
func newPostgresFeedbackStore(_ context.Context, _ *agentir.StorageBackendSpec) (contract.FeedbackStore, error) {
	return nil, fmt.Errorf("postgres feedback backend not linked (use sdk/go/stores/postgres or rebuild with -tags harnest_postgres)")
}

// newPostgresEvalCaptureStore rejects postgres eval backends unless the opt-in Postgres driver is linked.
func newPostgresEvalCaptureStore(_ context.Context, _ *agentir.StorageBackendSpec) (contract.EvalCaptureStore, error) {
	return nil, fmt.Errorf("postgres evals backend not linked into this harnest build; compiled agents include it (harnest compile --format executable), or rebuild with -tags harnest_postgres")
}
