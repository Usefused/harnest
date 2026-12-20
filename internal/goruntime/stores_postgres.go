//go:build !harnest_slim || harnest_Postgres || harnest_postgres

// Package goruntime wires PostgreSQL-backed feedback and online evaluation stores when Postgres is linked.
package goruntime

import (
	"context"
	"fmt"
	"os"
	"strings"

	"harnest.dev/harnest/internal/agentir"
	"harnest.dev/harnest/internal/goruntime/contract"
	"harnest.dev/harnest/internal/goruntime/evals"
	"harnest.dev/harnest/internal/goruntime/feedback"
)

// resolvePostgresDSN reads the PostgreSQL connection string from spec.URLEnv and fails closed when absent.
func resolvePostgresDSN(spec *agentir.StorageBackendSpec, label string) (string, error) {
	// Require explicit urlEnv so secrets are never embedded directly in IR config files.
	if spec == nil || spec.URLEnv == nil || strings.TrimSpace(*spec.URLEnv) == "" {
		return "", fmt.Errorf("postgres %s backend requires urlEnv", label)
	}
	envName := strings.TrimSpace(*spec.URLEnv)
	dsn := strings.TrimSpace(os.Getenv(envName))
	// Reject unset or blank env vars explicitly instead of connecting to an unintended default host.
	if dsn == "" {
		return "", fmt.Errorf("postgres %s backend env var %q is unset or empty", label, envName)
	}
	return dsn, nil
}

// newPostgresFeedbackStore constructs a schema-migrated PostgresFeedbackStore adapted to contract.FeedbackStore.
func newPostgresFeedbackStore(ctx context.Context, spec *agentir.StorageBackendSpec) (contract.FeedbackStore, error) {
	dsn, err := resolvePostgresDSN(spec, "feedback")
	if err != nil {
		return nil, err
	}
	pg, err := feedback.NewPostgresFeedbackStore(ctx, feedback.PostgresFeedbackConfig{
		DSN:          dsn,
		CreateSchema: true,
	})
	if err != nil {
		return nil, err
	}
	return postgresFeedbackStoreAdapter{PostgresFeedbackStore: pg}, nil
}

// newPostgresEvalCaptureStore constructs a schema-migrated PostgresEvalStore implementing contract.EvalCaptureStore.
func newPostgresEvalCaptureStore(ctx context.Context, spec *agentir.StorageBackendSpec) (contract.EvalCaptureStore, error) {
	dsn, err := resolvePostgresDSN(spec, "evals")
	if err != nil {
		return nil, err
	}
	return evals.NewPostgresEvalStore(ctx, evals.PostgresEvalConfig{
		DSN:          dsn,
		CreateSchema: true,
	})
}

// postgresFeedbackStoreAdapter satisfies contract.FeedbackStore while preserving feedback.DurableFeedbackStore pass-through.
type postgresFeedbackStoreAdapter struct {
	*feedback.PostgresFeedbackStore
}

// Query maps contract.FeedbackQuery filters onto PostgresFeedbackStore.Inbox and converts states into FeedbackRecords.
func (a postgresFeedbackStoreAdapter) Query(ctx context.Context, q contract.FeedbackQuery) ([]contract.FeedbackRecord, error) {
	// Fetch an expanded window when applying ResponseID, UserID, or Offset filters in memory.
	fetchLimit := q.Limit
	if fetchLimit > 0 && (q.Offset > 0 || q.ResponseID != "" || q.UserID != "") {
		fetchLimit = q.Limit + q.Offset + 100
	}
	page, err := a.Inbox(ctx, feedback.InboxQuery{
		Agent: q.SessionID,
		Limit: fetchLimit,
	})
	if err != nil {
		return nil, err
	}
	return convertFeedbackStates(page.Items, q), nil
}

// convertFeedbackStates filters and slices Inbox FeedbackState rows into legacy contract.FeedbackRecords.
func convertFeedbackStates(items []feedback.FeedbackState, q contract.FeedbackQuery) []contract.FeedbackRecord {
	var out []contract.FeedbackRecord
	skipped := 0
	for _, item := range items {
		if !matchesFeedbackQuery(item, q) {
			continue
		}
		// Apply query offset after predicate matching so pagination stays stable.
		if q.Offset > 0 && skipped < q.Offset {
			skipped++
			continue
		}
		out = append(out, feedbackStateToRecord(item))
		if q.Limit > 0 && len(out) >= q.Limit {
			break
		}
	}
	return out
}

// matchesFeedbackQuery reports whether item satisfies ResponseID and UserID filters in q.
func matchesFeedbackQuery(item feedback.FeedbackState, q contract.FeedbackQuery) bool {
	if q.ResponseID != "" && item.Key.ResponseID != q.ResponseID {
		return false
	}
	if q.UserID != "" && item.Key.Owner != q.UserID {
		return false
	}
	return true
}

// feedbackStateToRecord converts a durable FeedbackState row into a contract.FeedbackRecord.
func feedbackStateToRecord(item feedback.FeedbackState) contract.FeedbackRecord {
	rec := contract.FeedbackRecord{
		ID:         item.Key.ResponseID,
		ResponseID: item.Key.ResponseID,
		SessionID:  item.Key.Agent,
		UserID:     item.Key.Owner,
		CreatedAt:  item.UpdatedAt,
	}
	// Copy vote fields only when a vote payload is present on the feedback slot.
	if item.Vote != nil {
		rec.Vote = item.Vote.Rating
		rec.Reason = item.Vote.Reason
		rec.Comment = item.Vote.Comment
	}
	return rec
}
