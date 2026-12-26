//go:build harnest_Postgres || harnest_postgres

// Package evals implements PostgresEvalStore with SQL-side filtering and cursor pagination for online evaluation captures.
package evals

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"regexp"
	"strings"
	"time"

	"github.com/jackc/pgx/v5"

	"harnest.dev/harnest/internal/goruntime/contract"
)

var validEvalIdent = regexp.MustCompile(`^[a-zA-Z_][a-zA-Z0-9_]*$`)

// PostgresEvalConfig configures DSN and optional table prefix for PostgresEvalStore.
type PostgresEvalConfig struct {
	DSN          string
	TablePrefix  string
	CreateSchema bool
}

// EvalListFilter filters online evaluation captures by configuration, policy version, and pagination cursor.
type EvalListFilter struct {
	Configuration string
	PolicyVersion string
	Cursor        string
	Limit         int
}

// postgresEvalQueries holds validated, parameterized SQL statements for PostgresEvalStore.
type postgresEvalQueries struct {
	table     string
	createSQL string
	save      string
	get       string
	list      string
	reserve   string
	forget    string
}

// PostgresEvalStore implements contract.EvalCaptureStore backed by PostgreSQL (pgx/v5).
type PostgresEvalStore struct {
	dsn     string
	queries postgresEvalQueries
}

// buildPostgresEvalQueries validates prefix and constructs idempotent DDL and CRUD SQL statements.
func buildPostgresEvalQueries(prefix string) (postgresEvalQueries, error) {
	if prefix == "" {
		prefix = "harnest_"
	}
	if !validEvalIdent.MatchString(prefix) {
		return postgresEvalQueries{}, fmt.Errorf("invalid postgres eval table prefix %q", prefix)
	}
	tbl, calls := prefix+"eval_captures", prefix+"eval_daily_calls"
	createSQL := fmt.Sprintf(`
CREATE TABLE IF NOT EXISTS %s (
	id TEXT PRIMARY KEY,
	response_id TEXT NOT NULL,
	session_id TEXT NOT NULL DEFAULT '',
	user_id TEXT NOT NULL DEFAULT '',
	outcome TEXT NOT NULL DEFAULT '',
	configuration TEXT NOT NULL DEFAULT 'default',
	policy_version TEXT NOT NULL DEFAULT 'v1',
	scores JSONB NOT NULL DEFAULT '{}'::jsonb,
	metadata JSONB NOT NULL DEFAULT '{}'::jsonb,
	created_at TIMESTAMPTZ NOT NULL DEFAULT NOW()
);
CREATE INDEX IF NOT EXISTS %s_created_idx ON %s (created_at DESC, id ASC);
CREATE INDEX IF NOT EXISTS %s_cfg_idx ON %s (configuration, policy_version);
CREATE TABLE IF NOT EXISTS %s (
	agent TEXT NOT NULL,
	day TEXT NOT NULL,
	calls INTEGER NOT NULL,
	PRIMARY KEY (agent, day)
);`, tbl, tbl, tbl, tbl, tbl, calls)

	return postgresEvalQueries{
		table:     tbl,
		createSQL: createSQL,
		save: fmt.Sprintf(`INSERT INTO %s (id, response_id, session_id, user_id, outcome, configuration, policy_version, scores, metadata, created_at)
VALUES ($1, $2, $3, $4, $5, $6, $7, $8, $9, $10)
ON CONFLICT (id) DO UPDATE SET
	response_id=EXCLUDED.response_id,
	session_id=EXCLUDED.session_id,
	user_id=EXCLUDED.user_id,
	outcome=EXCLUDED.outcome,
	configuration=EXCLUDED.configuration,
	policy_version=EXCLUDED.policy_version,
	scores=EXCLUDED.scores,
	metadata=EXCLUDED.metadata,
	created_at=EXCLUDED.created_at`, tbl),
		get:  fmt.Sprintf(`SELECT id, response_id, session_id, user_id, outcome, scores, metadata, created_at FROM %s WHERE id=$1`, tbl),
		list: fmt.Sprintf(`SELECT id, response_id, session_id, user_id, outcome, scores, metadata, created_at FROM %s ORDER BY created_at DESC, id ASC LIMIT $1`, tbl),
		reserve: fmt.Sprintf(`INSERT INTO %s (agent, day, calls) VALUES ($1, $2, 1)
ON CONFLICT (agent, day) DO UPDATE SET calls = %s.calls + 1 WHERE %s.calls < $3 RETURNING calls`, calls, calls, calls),
		forget: fmt.Sprintf(`DELETE FROM %s WHERE day < $1`, calls),
	}, nil
}

// NewPostgresEvalStore creates a PostgresEvalStore and optionally executes schema migration.
func NewPostgresEvalStore(ctx context.Context, cfg PostgresEvalConfig) (*PostgresEvalStore, error) {
	if strings.TrimSpace(cfg.DSN) == "" {
		return nil, fmt.Errorf("postgres eval DSN must be non-empty")
	}
	queries, err := buildPostgresEvalQueries(cfg.TablePrefix)
	if err != nil {
		return nil, err
	}
	s := &PostgresEvalStore{dsn: cfg.DSN, queries: queries}
	if cfg.CreateSchema {
		if err := s.EnsureSchema(ctx); err != nil {
			return nil, err
		}
	}
	return s, nil
}

// EnsureSchema runs idempotent PostgreSQL DDL for eval captures.
func (s *PostgresEvalStore) EnsureSchema(ctx context.Context) error {
	conn, err := pgx.Connect(ctx, s.dsn)
	if err != nil {
		return err
	}
	defer conn.Close(ctx)
	// Servers that start together would otherwise fail on creating the same table twice.
	_, err = conn.Exec(ctx, "SELECT pg_advisory_xact_lock(hashtext('harnest_evals_schema'));\n"+s.queries.createSQL)
	return err
}

// Save redacts sensitive values and persists an EvalCaptureRecord into PostgreSQL.
func (s *PostgresEvalStore) Save(ctx context.Context, rec contract.EvalCaptureRecord) error {
	prepared := prepareEvalRecord(rec)
	scoresRaw, err := json.Marshal(prepared.Scores)
	if err != nil {
		return err
	}
	metaRaw, err := json.Marshal(prepared.Metadata)
	if err != nil {
		return err
	}
	cfgName := extractMetaString(prepared.Metadata, "configuration", "default")
	policyVer := extractMetaString(prepared.Metadata, "policy_version", "v1")
	conn, err := pgx.Connect(ctx, s.dsn)
	if err != nil {
		return err
	}
	defer conn.Close(ctx)
	_, err = conn.Exec(
		ctx,
		s.queries.save,
		prepared.ID, prepared.ResponseID, prepared.SessionID, prepared.UserID,
		prepared.Outcome, cfgName, policyVer, scoresRaw, metaRaw, prepared.CreatedAt.UTC(),
	)
	return err
}

// ReserveEvalCall counts one evaluator call. The single statement keeps servers from passing the limit together.
func (s *PostgresEvalStore) ReserveEvalCall(ctx context.Context, agent, day string, limit int) (bool, error) {
	conn, err := pgx.Connect(ctx, s.dsn)
	if err != nil {
		return false, err
	}
	defer conn.Close(ctx)
	var calls int
	err = conn.QueryRow(ctx, s.queries.reserve, agent, day, limit).Scan(&calls)
	if errors.Is(err, pgx.ErrNoRows) {
		return false, nil
	}
	if err != nil {
		return false, err
	}
	if calls == 1 {
		// A leftover row costs nothing, so failing to remove it must not stop the call.
		_, _ = conn.Exec(ctx, s.queries.forget, dayBefore(day))
	}
	return true, nil
}

// Get retrieves an eval capture record by ID, returning nil, nil when absent.
func (s *PostgresEvalStore) Get(ctx context.Context, id string) (*contract.EvalCaptureRecord, error) {
	if strings.TrimSpace(id) == "" {
		return nil, fmt.Errorf("eval capture id must be non-empty")
	}
	conn, err := pgx.Connect(ctx, s.dsn)
	if err != nil {
		return nil, err
	}
	defer conn.Close(ctx)
	rec, err := scanPostgresEvalRow(conn.QueryRow(ctx, s.queries.get, id))
	if errors.Is(err, pgx.ErrNoRows) {
		return nil, nil
	}
	if err != nil {
		return nil, err
	}
	return &rec, nil
}

// List returns up to limit newest eval captures.
func (s *PostgresEvalStore) List(ctx context.Context, limit int) ([]contract.EvalCaptureRecord, error) {
	return s.ListFiltered(ctx, EvalListFilter{Limit: limit})
}

// ListPage returns one keyset-paginated slice of eval captures ordered by created_at DESC, id ASC.
func (s *PostgresEvalStore) ListPage(ctx context.Context, cursor string, limit int) ([]contract.EvalCaptureRecord, string, error) {
	if _, _, _, err := decodeEvalCursor(cursor); err != nil {
		return nil, "", err
	}
	pageSize := normalizeEvalPageLimit(limit)
	rows, err := s.ListFiltered(ctx, EvalListFilter{Cursor: cursor, Limit: pageSize + 1})
	if err != nil {
		return nil, "", err
	}
	page, next := paginateEvalRecords(rows, pageSize)
	return page, next, nil
}

// ListFiltered queries captures using configuration, policy_version, and cursor predicates inside PostgreSQL.
func (s *PostgresEvalStore) ListFiltered(ctx context.Context, filter EvalListFilter) ([]contract.EvalCaptureRecord, error) {
	query, args, err := buildPostgresEvalListSQL(s.queries.table, filter)
	if err != nil {
		return nil, err
	}
	conn, err := pgx.Connect(ctx, s.dsn)
	if err != nil {
		return nil, err
	}
	defer conn.Close(ctx)
	rows, err := conn.Query(ctx, query, args...)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []contract.EvalCaptureRecord
	for rows.Next() {
		rec, err := scanPostgresEvalRow(rows)
		if err != nil {
			return nil, err
		}
		out = append(out, rec)
	}
	return out, rows.Err()
}

// buildPostgresEvalListSQL constructs a parameterized PostgreSQL list query with optional filters and composite keyset cursor.
func buildPostgresEvalListSQL(table string, filter EvalListFilter) (string, []any, error) {
	var clauses []string
	var args []any
	if filter.Configuration != "" {
		args = append(args, filter.Configuration)
		clauses = append(clauses, fmt.Sprintf("configuration = $%d", len(args)))
	}
	if filter.PolicyVersion != "" {
		args = append(args, filter.PolicyVersion)
		clauses = append(clauses, fmt.Sprintf("policy_version = $%d", len(args)))
	}
	// Apply composite (created_at, id) keyset predicate matching ORDER BY created_at DESC, id ASC.
	if filter.Cursor != "" {
		cTime, cID, _, err := decodeEvalCursor(filter.Cursor)
		if err != nil {
			return "", nil, err
		}
		args = append(args, cTime.UTC(), cID)
		tsParam := len(args) - 1
		idParam := len(args)
		clauses = append(clauses, fmt.Sprintf("(created_at < $%d OR (created_at = $%d AND id > $%d))", tsParam, tsParam, idParam))
	}
	var b strings.Builder
	fmt.Fprintf(&b, `SELECT id, response_id, session_id, user_id, outcome, scores, metadata, created_at FROM %s`, table)
	if len(clauses) > 0 {
		b.WriteString(" WHERE ")
		b.WriteString(strings.Join(clauses, " AND "))
	}
	b.WriteString(" ORDER BY created_at DESC, id ASC")
	if filter.Limit > 0 {
		args = append(args, filter.Limit)
		fmt.Fprintf(&b, " LIMIT $%d", len(args))
	}
	return b.String(), args, nil
}

// scanPostgresEvalRow decodes one PostgreSQL eval capture row.
func scanPostgresEvalRow(row pgx.Row) (contract.EvalCaptureRecord, error) {
	var rec contract.EvalCaptureRecord
	var scoresRaw, metaRaw []byte
	var ts time.Time
	err := row.Scan(&rec.ID, &rec.ResponseID, &rec.SessionID, &rec.UserID, &rec.Outcome, &scoresRaw, &metaRaw, &ts)
	if err != nil {
		return contract.EvalCaptureRecord{}, err
	}
	if err := json.Unmarshal(scoresRaw, &rec.Scores); err != nil {
		return contract.EvalCaptureRecord{}, err
	}
	if err := json.Unmarshal(metaRaw, &rec.Metadata); err != nil {
		return contract.EvalCaptureRecord{}, err
	}
	if rec.Scores == nil {
		rec.Scores = map[string]any{}
	}
	if rec.Metadata == nil {
		rec.Metadata = map[string]any{}
	}
	rec.CreatedAt = ts
	return rec, nil
}

// extractMetaString reads a trimmed string metadata value or returns fallback when absent.
func extractMetaString(meta map[string]any, key, fallback string) string {
	if raw, ok := meta[key].(string); ok && strings.TrimSpace(raw) != "" {
		return strings.TrimSpace(raw)
	}
	return fallback
}
