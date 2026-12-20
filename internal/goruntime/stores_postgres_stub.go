//go:build harnest_slim && !harnest_Postgres && !harnest_postgres

// Package goruntime returns explicit errors for PostgreSQL feedback and eval backends in slim builds without Postgres.
package goruntime

import (
	"context"
	"fmt"

	"harnest.dev/harnest/internal/agentir"
	"harnest.dev/harnest/internal/goruntime/contract"
)

// newPostgresFeedbackStore rejects postgres feedback backends when built with harnest_slim and without harnest_postgres.
func newPostgresFeedbackStore(_ context.Context, _ *agentir.StorageBackendSpec) (contract.FeedbackStore, error) {
	return nil, fmt.Errorf("postgres feedback backend not linked (rebuild with -tags harnest_postgres)")
}

// newPostgresEvalCaptureStore rejects postgres eval backends when built with harnest_slim and without harnest_postgres.
func newPostgresEvalCaptureStore(_ context.Context, _ *agentir.StorageBackendSpec) (contract.EvalCaptureStore, error) {
	return nil, fmt.Errorf("postgres evals backend not linked (rebuild with -tags harnest_postgres)")
}
