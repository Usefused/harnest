// Package store implements contract.MemoryStore KV backends for in-memory and SQLite storage.
package store

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"sort"
	"strings"
	"sync"
	"time"

	"harnest.dev/harnest/internal/agentir"
	"harnest.dev/harnest/internal/goruntime/contract"
	features "harnest.dev/harnest/internal/nativefeatures"
)

// DefaultMemorySQLitePath is the default filesystem path for SQLite-backed long-term memory.
const DefaultMemorySQLitePath = ".harnest/memory.db"

// sqliteMemoryKVSchema creates the scoped key-value table for long-term memory.
const sqliteMemoryKVSchema = `
CREATE TABLE IF NOT EXISTS memory_kv (
	scope TEXT NOT NULL,
	key TEXT NOT NULL,
	value_json TEXT NOT NULL,
	updated_at TEXT NOT NULL,
	PRIMARY KEY (scope, key)
);
`

// MemoryKVStore is a concurrency-safe in-memory implementation of contract.MemoryStore.
type MemoryKVStore struct {
	mu   sync.RWMutex
	data map[string]map[string]any
}

// NewMemoryKVStore initializes an empty in-memory scoped key-value store.
func NewMemoryKVStore() *MemoryKVStore {
	return &MemoryKVStore{data: make(map[string]map[string]any)}
}

// Put stores a cloned value under scope and key.
func (m *MemoryKVStore) Put(_ context.Context, scope, key string, value any) error {
	// Require non-empty scope and key to isolate tenant namespaces cleanly.
	if scope == "" || key == "" {
		return fmt.Errorf("memory scope and key must be non-empty")
	}
	m.mu.Lock()
	defer m.mu.Unlock()
	bucket, ok := m.data[scope]
	// Lazily allocate the scope map on first write.
	if !ok {
		bucket = make(map[string]any)
		m.data[scope] = bucket
	}
	bucket[key] = cloneValue(value)
	return nil
}

// Get retrieves a cloned value by scope and key, returning (nil, false, nil) when absent.
func (m *MemoryKVStore) Get(_ context.Context, scope, key string) (any, bool, error) {
	// Reject blank scope or key lookups.
	if scope == "" || key == "" {
		return nil, false, fmt.Errorf("memory scope and key must be non-empty")
	}
	m.mu.RLock()
	defer m.mu.RUnlock()
	bucket, ok := m.data[scope]
	// Missing scope means the key does not exist.
	if !ok {
		return nil, false, nil
	}
	val, exists := bucket[key]
	if !exists {
		return nil, false, nil
	}
	return cloneValue(val), true, nil
}

// List returns up to limit entries whose keys start with prefix inside scope, ordered lexicographically.
func (m *MemoryKVStore) List(ctx context.Context, scope, prefix string, limit int) (map[string]any, error) {
	return m.Search(ctx, scope, prefix, limit)
}

// Search returns up to limit entries whose keys start with prefix inside scope, ordered lexicographically.
func (m *MemoryKVStore) Search(_ context.Context, scope, prefix string, limit int) (map[string]any, error) {
	// Require a non-empty scope to prevent cross-tenant listing.
	if scope == "" {
		return nil, fmt.Errorf("memory scope must be non-empty")
	}
	m.mu.RLock()
	defer m.mu.RUnlock()
	bucket, ok := m.data[scope]
	// Return an empty map rather than nil when no entries exist for the scope.
	if !ok {
		return map[string]any{}, nil
	}
	keys := collectMatchingKeys(bucket, prefix, limit)
	out := make(map[string]any, len(keys))
	for _, k := range keys {
		out[k] = cloneValue(bucket[k])
	}
	return out, nil
}

// collectMatchingKeys filters, sorts, and caps keys matching prefix.
func collectMatchingKeys(bucket map[string]any, prefix string, limit int) []string {
	var keys []string
	for k := range bucket {
		// Apply prefix predicate inside the store layer.
		if prefix != "" && !strings.HasPrefix(k, prefix) {
			continue
		}
		keys = append(keys, k)
	}
	sort.Strings(keys)
	// Enforce positive limits deterministically after sorting.
	if limit > 0 && len(keys) > limit {
		keys = keys[:limit]
	}
	return keys
}

// Delete removes the entry for scope and key if present.
func (m *MemoryKVStore) Delete(_ context.Context, scope, key string) error {
	// Reject blank scope or key deletes.
	if scope == "" || key == "" {
		return fmt.Errorf("memory scope and key must be non-empty")
	}
	m.mu.Lock()
	defer m.mu.Unlock()
	if bucket, ok := m.data[scope]; ok {
		delete(bucket, key)
	}
	return nil
}

// SQLiteMemoryKVStore implements contract.MemoryStore backed by SQLite with datastore-side prefix search.
type SQLiteMemoryKVStore struct {
	db    *sql.DB
	owned bool
}

// NewSQLiteMemoryKVStore opens a SQLite database at path and prepares the memory_kv schema.
func NewSQLiteMemoryKVStore(path string) (*SQLiteMemoryKVStore, error) {
	db, err := OpenSQLiteDB(path)
	if err != nil {
		return nil, err
	}
	s, err := NewSQLiteMemoryKVStoreWithDB(db)
	if err != nil {
		_ = db.Close()
		return nil, err
	}
	s.owned = true
	return s, nil
}

// NewSQLiteMemoryKVStoreWithDB attaches a SQLiteMemoryKVStore to an existing *sql.DB handle.
func NewSQLiteMemoryKVStoreWithDB(db *sql.DB) (*SQLiteMemoryKVStore, error) {
	// Reject nil database handles before running migrations.
	if db == nil {
		return nil, fmt.Errorf("sqlite db must be non-nil")
	}
	if _, err := db.Exec(sqliteMemoryKVSchema); err != nil {
		return nil, fmt.Errorf("migrate sqlite memory_kv schema: %w", err)
	}
	return &SQLiteMemoryKVStore{db: db}, nil
}

// Close closes the underlying SQLite DB if this store opened it.
func (s *SQLiteMemoryKVStore) Close() error {
	// Do not close externally owned database handles.
	if s == nil || s.db == nil || !s.owned {
		return nil
	}
	return s.db.Close()
}

// Put persists a JSON-encoded value under scope and key.
func (s *SQLiteMemoryKVStore) Put(ctx context.Context, scope, key string, value any) error {
	// Require non-empty scope and key to isolate namespaces.
	if scope == "" || key == "" {
		return fmt.Errorf("memory scope and key must be non-empty")
	}
	raw, err := json.Marshal(value)
	if err != nil {
		return fmt.Errorf("encode memory value %q/%q: %w", scope, key, err)
	}
	now := time.Now().UTC().Format(time.RFC3339Nano)
	_, err = s.db.ExecContext(
		ctx,
		`INSERT INTO memory_kv (scope, key, value_json, updated_at)
		 VALUES (?, ?, ?, ?)
		 ON CONFLICT(scope, key) DO UPDATE SET
		   value_json = excluded.value_json,
		   updated_at = excluded.updated_at`,
		scope, key, string(raw), now,
	)
	if err != nil {
		return fmt.Errorf("sqlite put memory %q/%q: %w", scope, key, err)
	}
	return nil
}

// Get retrieves a JSON-decoded value for scope and key.
func (s *SQLiteMemoryKVStore) Get(ctx context.Context, scope, key string) (any, bool, error) {
	// Reject blank scope or key lookups.
	if scope == "" || key == "" {
		return nil, false, fmt.Errorf("memory scope and key must be non-empty")
	}
	var raw string
	err := s.db.QueryRowContext(
		ctx,
		`SELECT value_json FROM memory_kv WHERE scope = ? AND key = ?`,
		scope, key,
	).Scan(&raw)
	// Return cache miss cleanly when no row matches.
	if errors.Is(err, sql.ErrNoRows) {
		return nil, false, nil
	}
	if err != nil {
		return nil, false, fmt.Errorf("sqlite get memory %q/%q: %w", scope, key, err)
	}
	var val any
	if err := json.Unmarshal([]byte(raw), &val); err != nil {
		return nil, false, fmt.Errorf("decode memory value %q/%q: %w", scope, key, err)
	}
	return val, true, nil
}

// List queries SQLite for entries whose keys start with prefix inside scope, ordered lexicographically.
func (s *SQLiteMemoryKVStore) List(ctx context.Context, scope, prefix string, limit int) (map[string]any, error) {
	return s.Search(ctx, scope, prefix, limit)
}

// Search queries SQLite using escaped prefix matching and datastore-side LIMIT.
func (s *SQLiteMemoryKVStore) Search(ctx context.Context, scope, prefix string, limit int) (map[string]any, error) {
	// Require a non-empty scope so queries remain tenant-bounded.
	if scope == "" {
		return nil, fmt.Errorf("memory scope must be non-empty")
	}
	query, args := buildMemorySearchSQL(scope, prefix, limit)
	rows, err := s.db.QueryContext(ctx, query, args...)
	if err != nil {
		return nil, fmt.Errorf("sqlite search memory %q: %w", scope, err)
	}
	defer rows.Close()
	return scanMemorySearchRows(rows)
}

// buildMemorySearchSQL constructs a parameterized prefix + limit SQL query with LIKE wildcard escaping.
func buildMemorySearchSQL(scope, prefix string, limit int) (string, []any) {
	var b strings.Builder
	b.WriteString(`SELECT key, value_json FROM memory_kv WHERE scope = ?`)
	args := []any{scope}
	// Escape LIKE wildcards so literal %, _, and \ prefixes match accurately.
	if prefix != "" {
		b.WriteString(` AND key LIKE ? ESCAPE '\'`)
		args = append(args, escapeSQLLikePrefix(prefix)+"%")
	}
	b.WriteString(` ORDER BY key ASC`)
	// Apply positive result limits inside SQLite rather than slicing in Go.
	if limit > 0 {
		b.WriteString(` LIMIT ?`)
		args = append(args, limit)
	}
	return b.String(), args
}

// escapeSQLLikePrefix escapes SQL LIKE special characters using backslash as the escape char.
func escapeSQLLikePrefix(prefix string) string {
	replacer := strings.NewReplacer(`\`, `\\`, `%`, `\%`, `_`, `\_`)
	return replacer.Replace(prefix)
}

// scanMemorySearchRows decodes key/value rows returned by Search into a map.
func scanMemorySearchRows(rows *sql.Rows) (map[string]any, error) {
	out := make(map[string]any)
	for rows.Next() {
		var key, raw string
		if err := rows.Scan(&key, &raw); err != nil {
			return nil, fmt.Errorf("sqlite scan memory row: %w", err)
		}
		var val any
		if err := json.Unmarshal([]byte(raw), &val); err != nil {
			return nil, fmt.Errorf("decode memory row %q: %w", key, err)
		}
		out[key] = val
	}
	if err := rows.Err(); err != nil {
		return nil, fmt.Errorf("sqlite iterate memory rows: %w", err)
	}
	return out, nil
}

// Delete removes a scoped key from SQLite.
func (s *SQLiteMemoryKVStore) Delete(ctx context.Context, scope, key string) error {
	// Reject blank scope or key deletes.
	if scope == "" || key == "" {
		return fmt.Errorf("memory scope and key must be non-empty")
	}
	_, err := s.db.ExecContext(ctx, `DELETE FROM memory_kv WHERE scope = ? AND key = ?`, scope, key)
	if err != nil {
		return fmt.Errorf("sqlite delete memory %q/%q: %w", scope, key, err)
	}
	return nil
}

// NewMemoryKVStoreFromSpec builds a contract.MemoryStore from IR configuration, failing closed on unknown kinds.
func NewMemoryKVStoreFromSpec(spec *agentir.StorageBackendSpec) (contract.MemoryStore, error) {
	// Default to an in-memory KV store when no memory backend is specified.
	if spec == nil {
		return NewMemoryKVStore(), nil
	}
	switch strings.ToLower(strings.TrimSpace(spec.Kind)) {
	case "", "memory":
		return NewMemoryKVStore(), nil
	case "sqlite":
		if !features.SQLite {
			return nil, fmt.Errorf("SQLite driver not linked")
		}
		return NewSQLiteMemoryKVStore(resolveSQLitePath(spec, DefaultMemorySQLitePath))
	default:
		return nil, fmt.Errorf("unsupported memory storage backend kind %q", spec.Kind)
	}
}
