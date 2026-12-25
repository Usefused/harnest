// File evaluation_store.go implements the EvaluationStore persistence surfaces
// (SaveEvaluation / ReserveCall) for in-memory and SQLite backends.
package evals

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"strings"
	"sync"

	"harnest.dev/harnest/internal/goruntime/store"
)

// memoryBudgetKey identifies one agent's judge call budget for one UTC epoch day.
type memoryBudgetKey struct {
	agent string
	day   int64
}

// MemoryEvaluationStore is a concurrency-safe in-memory EvaluationStore.
type MemoryEvaluationStore struct {
	mu      sync.Mutex
	results map[string]EvaluationResult
	budget  map[memoryBudgetKey]int
}

// NewMemoryEvaluationStore creates an empty in-memory evaluation store.
func NewMemoryEvaluationStore() *MemoryEvaluationStore {
	return &MemoryEvaluationStore{
		results: make(map[string]EvaluationResult),
		budget:  make(map[memoryBudgetKey]int),
	}
}

// evaluationStoreKey builds the per-agent write key: agent + record id.
func evaluationStoreKey(agent, recordID string) string {
	return agent + "\x00" + recordID
}

// SaveEvaluation inserts a result once per (agent, record id), returning whether it committed.
func (s *MemoryEvaluationStore) SaveEvaluation(_ context.Context, result EvaluationResult) (bool, error) {
	if strings.TrimSpace(result.ResponseID) == "" {
		return false, errors.New("evaluation result requires a response id")
	}
	key := evaluationStoreKey(result.Agent, result.RecordID())
	s.mu.Lock()
	defer s.mu.Unlock()
	if _, exists := s.results[key]; exists {
		return false, nil
	}
	s.results[key] = cloneEvaluationResult(result)
	return true, nil
}

// ReserveCall consumes one judge call for agent on day when under limit.
func (s *MemoryEvaluationStore) ReserveCall(_ context.Context, agent string, day int64, limit int) (bool, error) {
	if limit <= 0 {
		return false, nil
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	// Retain the previous UTC day and prune anything older, matching the SQL store.
	for key := range s.budget {
		if key.agent == agent && key.day < day-1 {
			delete(s.budget, key)
		}
	}
	key := memoryBudgetKey{agent: agent, day: day}
	if s.budget[key] >= limit {
		return false, nil
	}
	s.budget[key]++
	return true, nil
}

// cloneEvaluationResult deep-copies the slice fields so callers cannot mutate stored results.
func cloneEvaluationResult(result EvaluationResult) EvaluationResult {
	cp := result
	cp.Scores = append([]Score(nil), result.Scores...)
	return cp
}

// sqliteEvaluationSchema creates the online results and judge budget tables idempotently.
const sqliteEvaluationSchema = `
CREATE TABLE IF NOT EXISTS online_evaluations (
	agent TEXT NOT NULL,
	record_id TEXT NOT NULL,
	response_id TEXT NOT NULL,
	payload TEXT NOT NULL,
	PRIMARY KEY (agent, record_id)
);
CREATE TABLE IF NOT EXISTS judge_budget (
	agent TEXT NOT NULL,
	day INTEGER NOT NULL,
	used INTEGER NOT NULL DEFAULT 0,
	PRIMARY KEY (agent, day)
);
`

// SQLiteEvaluationStore is a SQLite-backed EvaluationStore.
type SQLiteEvaluationStore struct {
	db *sql.DB
}

// NewSQLiteEvaluationStore opens a SQLite database at path and applies the evaluation schema.
func NewSQLiteEvaluationStore(path string) (*SQLiteEvaluationStore, error) {
	db, err := store.OpenSQLiteDB(path)
	if err != nil {
		return nil, err
	}
	store, err := NewSQLiteEvaluationStoreWithDB(db)
	if err != nil {
		_ = db.Close()
		return nil, err
	}
	return store, nil
}

// NewSQLiteEvaluationStoreWithDB attaches an evaluation store to an existing *sql.DB.
func NewSQLiteEvaluationStoreWithDB(db *sql.DB) (*SQLiteEvaluationStore, error) {
	if db == nil {
		return nil, errors.New("evaluation store db must be non-nil")
	}
	if _, err := db.Exec(sqliteEvaluationSchema); err != nil {
		return nil, fmt.Errorf("migrate evaluation store schema: %w", err)
	}
	return &SQLiteEvaluationStore{db: db}, nil
}

// Close closes the underlying database handle.
func (s *SQLiteEvaluationStore) Close() error {
	if s == nil || s.db == nil {
		return nil
	}
	return s.db.Close()
}

// SaveEvaluation inserts a result once per (agent, record id), returning whether it committed.
func (s *SQLiteEvaluationStore) SaveEvaluation(ctx context.Context, result EvaluationResult) (bool, error) {
	if strings.TrimSpace(result.ResponseID) == "" {
		return false, errors.New("evaluation result requires a response id")
	}
	payload, err := json.Marshal(result)
	if err != nil {
		return false, fmt.Errorf("encode evaluation result: %w", err)
	}
	res, err := s.db.ExecContext(ctx,
		`INSERT INTO online_evaluations (agent, record_id, response_id, payload)
		 VALUES (?, ?, ?, ?) ON CONFLICT(agent, record_id) DO NOTHING`,
		result.Agent, result.RecordID(), result.ResponseID, string(payload))
	if err != nil {
		return false, err
	}
	n, err := res.RowsAffected()
	if err != nil {
		return false, err
	}
	return n > 0, nil
}

// ReserveCall atomically consumes one judge call for agent on day when under limit.
func (s *SQLiteEvaluationStore) ReserveCall(ctx context.Context, agent string, day int64, limit int) (bool, error) {
	if limit <= 0 {
		return false, nil
	}
	tx, err := s.db.BeginTx(ctx, nil)
	if err != nil {
		return false, err
	}
	defer tx.Rollback()
	// Retain the previous UTC day and prune anything older.
	if _, err := tx.ExecContext(ctx, `DELETE FROM judge_budget WHERE agent = ? AND day < ?`, agent, day-1); err != nil {
		return false, err
	}
	res, err := tx.ExecContext(ctx,
		`INSERT INTO judge_budget (agent, day, used) VALUES (?, ?, 1)
		 ON CONFLICT(agent, day) DO UPDATE SET used = judge_budget.used + 1
		 WHERE judge_budget.used < ?`, agent, day, limit)
	if err != nil {
		return false, err
	}
	n, err := res.RowsAffected()
	if err != nil {
		return false, err
	}
	if n == 0 {
		return false, tx.Rollback()
	}
	if err := tx.Commit(); err != nil {
		return false, err
	}
	return true, nil
}
