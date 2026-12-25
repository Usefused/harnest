// File records_sqlite.go implements the SQLite tier-3 durability record store.
package durability

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"strings"

	"harnest.dev/harnest/internal/goruntime/store"
)

// Compile-time confirmation that the SQLite store implements all three tiers.
var _ ControlledDurabilityStore = (*SQLiteDurabilityStore)(nil)

// sqliteRecordsSchemaVersion is the schema version stored in PRAGMA user_version.
const sqliteRecordsSchemaVersion = 1

// sqliteRecordColumns is the single column order shared by every SQLite record statement.
const sqliteRecordColumns = `kind, key, value, version, due_at, lease_token, lease_expires_at, expires_at`

// sqliteRecordsSchema creates the version-1 records table and its due/expiry indexes idempotently.
var sqliteRecordsSchema = []string{
	`CREATE TABLE IF NOT EXISTS harnest_durable_records (
		kind TEXT NOT NULL,
		key TEXT NOT NULL,
		value BLOB NOT NULL,
		version INTEGER NOT NULL,
		due_at REAL,
		lease_token TEXT,
		lease_expires_at REAL,
		expires_at REAL,
		PRIMARY KEY (kind, key)
	) WITHOUT ROWID`,
	`CREATE INDEX IF NOT EXISTS harnest_durable_records_due
		ON harnest_durable_records (kind, due_at) WHERE due_at IS NOT NULL`,
	`CREATE INDEX IF NOT EXISTS harnest_durable_records_expiry
		ON harnest_durable_records (expires_at) WHERE expires_at IS NOT NULL`,
}

// sqliteStoredRecord holds one raw scanned row before codec decoding.
type sqliteStoredRecord struct {
	kind           string
	key            string
	value          []byte
	version        int64
	dueAt          *float64
	leaseToken     string
	leaseExpiresAt *float64
	expiresAt      *float64
}

// sqliteScanner matches both *sql.Row and *sql.Rows for shared row decoding.
type sqliteScanner interface {
	Scan(dest ...any) error
}

// SQLiteDurabilityStore is a tier-three record store backed by a pure-Go SQLite database.
type SQLiteDurabilityStore struct {
	db    *sql.DB
	codec Codec
	owned bool
	now   func() float64
}

// NewSQLiteDurabilityStore opens a WAL-enabled SQLite database at path and migrates the records schema.
func NewSQLiteDurabilityStore(path string, codec Codec) (*SQLiteDurabilityStore, error) {
	db, err := store.OpenSQLiteDB(path)
	if err != nil {
		return nil, err
	}
	records, err := NewSQLiteDurabilityStoreWithDB(db, codec)
	if err != nil {
		_ = db.Close()
		return nil, err
	}
	records.owned = true
	return records, nil
}

// NewSQLiteDurabilityStoreWithDB initializes a SQLiteDurabilityStore on an existing *sql.DB handle.
func NewSQLiteDurabilityStoreWithDB(db *sql.DB, codec Codec) (*SQLiteDurabilityStore, error) {
	if db == nil {
		return nil, fmt.Errorf("sqlite db must be non-nil")
	}
	if err := ensureSQLiteRecordsSchema(db); err != nil {
		return nil, err
	}
	return &SQLiteDurabilityStore{
		db:    db,
		codec: normalizeCodec(codec),
		now:   defaultEpochSeconds,
	}, nil
}

// Close closes the underlying database when opened by NewSQLiteDurabilityStore.
func (s *SQLiteDurabilityStore) Close() error {
	if s == nil || s.db == nil || !s.owned {
		return nil
	}
	return s.db.Close()
}

// ensureSQLiteRecordsSchema creates version-1 tables once and refuses files written by a newer Harnest.
func ensureSQLiteRecordsSchema(db *sql.DB) error {
	var version int64
	if err := db.QueryRow("PRAGMA user_version").Scan(&version); err != nil {
		return fmt.Errorf("read durability schema version: %w", err)
	}
	if version > sqliteRecordsSchemaVersion {
		return errors.New("durability database was created by a newer Harnest")
	}
	ctx := context.Background()
	_, err := withSQLiteImmediate(ctx, db, func(conn *sql.Conn) (struct{}, error) {
		for _, statement := range sqliteRecordsSchema {
			if _, err := conn.ExecContext(ctx, statement); err != nil {
				return struct{}{}, fmt.Errorf("migrate durability schema: %w", err)
			}
		}
		if _, err := conn.ExecContext(ctx, fmt.Sprintf("PRAGMA user_version = %d", sqliteRecordsSchemaVersion)); err != nil {
			return struct{}{}, fmt.Errorf("set durability schema version: %w", err)
		}
		return struct{}{}, nil
	})
	return err
}

// withSQLiteImmediate runs fn inside one BEGIN IMMEDIATE transaction so writers serialize cleanly.
func withSQLiteImmediate[T any](ctx context.Context, db *sql.DB, fn func(*sql.Conn) (T, error)) (T, error) {
	var zero T
	conn, err := db.Conn(ctx)
	if err != nil {
		return zero, err
	}
	defer func() { _ = conn.Close() }()
	if _, err := conn.ExecContext(ctx, "BEGIN IMMEDIATE"); err != nil {
		return zero, err
	}
	committed := false
	defer func() {
		if !committed {
			_, _ = conn.ExecContext(context.Background(), "ROLLBACK")
		}
	}()
	result, err := fn(conn)
	if err != nil {
		return zero, err
	}
	if _, err := conn.ExecContext(ctx, "COMMIT"); err != nil {
		return zero, err
	}
	committed = true
	return result, nil
}

// scanSQLiteRecord reads one ordered record row and converts nullable columns into pointers.
func scanSQLiteRecord(scanner sqliteScanner) (sqliteStoredRecord, error) {
	var record sqliteStoredRecord
	var dueAt, leaseExpiresAt, expiresAt sql.NullFloat64
	var leaseToken sql.NullString
	if err := scanner.Scan(
		&record.kind,
		&record.key,
		&record.value,
		&record.version,
		&dueAt,
		&leaseToken,
		&leaseExpiresAt,
		&expiresAt,
	); err != nil {
		return sqliteStoredRecord{}, err
	}
	if dueAt.Valid {
		value := dueAt.Float64
		record.dueAt = &value
	}
	if leaseToken.Valid {
		record.leaseToken = leaseToken.String
	}
	if leaseExpiresAt.Valid {
		value := leaseExpiresAt.Float64
		record.leaseExpiresAt = &value
	}
	if expiresAt.Valid {
		value := expiresAt.Float64
		record.expiresAt = &value
	}
	return record, nil
}

// sqliteRecordToPublic decodes a scanned row into a detached public record.
func sqliteRecordToPublic(codec Codec, stored sqliteStoredRecord) (Record, error) {
	value, err := decodeValue(codec, stored.value)
	if err != nil {
		return Record{}, err
	}
	return Record{
		Kind:           stored.kind,
		Key:            stored.key,
		Value:          value,
		Version:        stored.version,
		DueAt:          cloneFloatPtr(stored.dueAt),
		LeaseToken:     stored.leaseToken,
		LeaseExpiresAt: cloneFloatPtr(stored.leaseExpiresAt),
		ExpiresAt:      cloneFloatPtr(stored.expiresAt),
	}, nil
}

// nullableFloat binds an optional epoch-seconds pointer as SQL NULL when absent.
func nullableFloat(value *float64) any {
	if value == nil {
		return nil
	}
	return *value
}

// nullableString binds an empty lease token as SQL NULL when absent.
func nullableString(value string) any {
	if value == "" {
		return nil
	}
	return value
}

// GetRecord returns a detached copy of the live record, or nil when missing or expired.
func (s *SQLiteDurabilityStore) GetRecord(ctx context.Context, kind, key string) (*Record, error) {
	if err := requireKind(kind); err != nil {
		return nil, err
	}
	if err := requireKey(key); err != nil {
		return nil, err
	}
	now := s.now()
	row := s.db.QueryRowContext(
		ctx,
		`SELECT `+sqliteRecordColumns+` FROM harnest_durable_records
		 WHERE kind = ? AND key = ? AND (expires_at IS NULL OR expires_at > ?)`,
		kind, key, now,
	)
	stored, err := scanSQLiteRecord(row)
	if errors.Is(err, sql.ErrNoRows) {
		return nil, nil
	}
	if err != nil {
		return nil, err
	}
	record, err := sqliteRecordToPublic(s.codec, stored)
	if err != nil {
		return nil, err
	}
	return &record, nil
}

// PutRecord conditionally writes the complete record inside one immediate transaction.
func (s *SQLiteDurabilityStore) PutRecord(ctx context.Context, kind, key string, value any, opts PutRecordOptions) (*Record, error) {
	if err := firstError(requireKind(kind), requireKey(key), validatePutOptions(opts)); err != nil {
		return nil, err
	}
	raw, err := encodeValue(s.codec, value)
	if err != nil {
		return nil, err
	}
	now := s.now()
	return withSQLiteImmediate(ctx, s.db, func(conn *sql.Conn) (*Record, error) {
		current, physical, err := querySQLiteVersion(ctx, conn, kind, key, now)
		if err != nil {
			return nil, err
		}
		if !conditionHolds(current, opts.IfAbsent, opts.ExpectedVersion) {
			return nil, nil
		}
		stored := sqliteStoredRecord{
			kind:           kind,
			key:            key,
			value:          raw,
			version:        nextVersion(physical),
			dueAt:          cloneFloatPtr(opts.DueAt),
			leaseToken:     opts.LeaseToken,
			leaseExpiresAt: cloneFloatPtr(opts.LeaseExpiresAt),
			expiresAt:      cloneFloatPtr(opts.ExpiresAt),
		}
		if err := upsertSQLiteRecord(ctx, conn, stored); err != nil {
			return nil, err
		}
		record, err := sqliteRecordToPublic(s.codec, stored)
		if err != nil {
			return nil, err
		}
		return &record, nil
	})
}

// querySQLiteVersion reads a record's version. An expired record is only physical: it counts as absent, but its
// version still moves on.
func querySQLiteVersion(ctx context.Context, conn *sql.Conn, kind, key string, now float64) (current, physical *Record, err error) {
	var version int64
	var expiresAt sql.NullFloat64
	err = conn.QueryRowContext(
		ctx,
		`SELECT version, expires_at FROM harnest_durable_records WHERE kind = ? AND key = ?`,
		kind, key,
	).Scan(&version, &expiresAt)
	if errors.Is(err, sql.ErrNoRows) {
		return nil, nil, nil
	}
	if err != nil {
		return nil, nil, err
	}
	physical = &Record{Version: version}
	if !expiresAt.Valid || expiresAt.Float64 > now {
		current = physical
	}
	return current, physical, nil
}

// upsertSQLiteRecord writes every column of a record.
func upsertSQLiteRecord(ctx context.Context, conn *sql.Conn, stored sqliteStoredRecord) error {
	_, err := conn.ExecContext(
		ctx,
		`INSERT INTO harnest_durable_records (`+sqliteRecordColumns+`)
		 VALUES (?, ?, ?, ?, ?, ?, ?, ?)
		 ON CONFLICT (kind, key) DO UPDATE SET
		   value = excluded.value,
		   version = excluded.version,
		   due_at = excluded.due_at,
		   lease_token = excluded.lease_token,
		   lease_expires_at = excluded.lease_expires_at,
		   expires_at = excluded.expires_at`,
		stored.kind, stored.key, stored.value, stored.version,
		nullableFloat(stored.dueAt), nullableString(stored.leaseToken),
		nullableFloat(stored.leaseExpiresAt), nullableFloat(stored.expiresAt),
	)
	return err
}

// DeleteRecord deletes a live record, optionally only when its version still matches.
func (s *SQLiteDurabilityStore) DeleteRecord(ctx context.Context, kind, key string, expectedVersion *int64) (bool, error) {
	if err := requireKind(kind); err != nil {
		return false, err
	}
	if err := requireKey(key); err != nil {
		return false, err
	}
	if err := requireExpectedVersion(expectedVersion); err != nil {
		return false, err
	}
	now := s.now()
	return withSQLiteImmediate(ctx, s.db, func(conn *sql.Conn) (bool, error) {
		query := `DELETE FROM harnest_durable_records
			WHERE kind = ? AND key = ? AND (expires_at IS NULL OR expires_at > ?)`
		args := []any{kind, key, now}
		if expectedVersion != nil {
			query += " AND version = ?"
			args = append(args, *expectedVersion)
		}
		result, err := conn.ExecContext(ctx, query, args...)
		if err != nil {
			return false, err
		}
		affected, err := result.RowsAffected()
		if err != nil {
			return false, err
		}
		return affected == 1, nil
	})
}

// ListRecords range-scans the primary key for one prefix, fetching one extra row to detect more.
func (s *SQLiteDurabilityStore) ListRecords(ctx context.Context, kind, prefix string, limit int, cursor string) (Page, error) {
	if err := requireListOptions(kind, prefix, limit, cursor); err != nil {
		return Page{}, err
	}
	query, args := sqliteListQuery(kind, prefix, limit, cursor, s.now())
	storedRows, err := s.queryRecords(ctx, query, args)
	if err != nil {
		return Page{}, err
	}
	page := Page{Records: make([]Record, 0, limit)}
	if len(storedRows) > limit {
		storedRows = storedRows[:limit]
		page.NextCursor = storedRows[len(storedRows)-1].key
	}
	for _, stored := range storedRows {
		record, err := sqliteRecordToPublic(s.codec, stored)
		if err != nil {
			return Page{}, err
		}
		page.Records = append(page.Records, record)
	}
	return page, nil
}

// sqliteListQuery builds the range scan for one page of live records.
func sqliteListQuery(kind, prefix string, limit int, cursor string, now float64) (string, []any) {
	lower := prefix
	if cursor != "" && cursor >= prefix {
		lower = cursor
	}
	var query strings.Builder
	query.WriteString(`SELECT ` + sqliteRecordColumns + ` FROM harnest_durable_records
		WHERE kind = ? AND key >= ?`)
	args := []any{kind, lower}
	if cursor != "" {
		query.WriteString(` AND key > ?`)
		args = append(args, cursor)
	}
	if upper, hasUpper := prefixUpperBound(prefix); hasUpper {
		query.WriteString(` AND key < ?`)
		args = append(args, upper)
	}
	query.WriteString(` AND (expires_at IS NULL OR expires_at > ?) ORDER BY key LIMIT ?`)
	return query.String(), append(args, now, limit+1)
}

// queryRecords reads every row of a record query.
func (s *SQLiteDurabilityStore) queryRecords(ctx context.Context, query string, args []any) ([]sqliteStoredRecord, error) {
	rows, err := s.db.QueryContext(ctx, query, args...)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []sqliteStoredRecord
	for rows.Next() {
		stored, err := scanSQLiteRecord(rows)
		if err != nil {
			return nil, err
		}
		out = append(out, stored)
	}
	return out, rows.Err()
}

// querySQLiteDueKeys selects due keys under the current immediate transaction.
func querySQLiteDueKeys(ctx context.Context, conn *sql.Conn, kind string, now float64, limit int) ([]string, error) {
	rows, err := conn.QueryContext(
		ctx,
		`SELECT key FROM harnest_durable_records
		 WHERE kind = ? AND due_at IS NOT NULL AND due_at <= ?
		   AND (expires_at IS NULL OR expires_at > ?)
		   AND (lease_expires_at IS NULL OR lease_expires_at <= ?)
		 ORDER BY due_at, key LIMIT ?`,
		kind, now, now, now, limit,
	)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	keys := make([]string, 0, limit)
	for rows.Next() {
		var key string
		if err := rows.Scan(&key); err != nil {
			return nil, err
		}
		keys = append(keys, key)
	}
	if err := rows.Err(); err != nil {
		return nil, err
	}
	return keys, nil
}

// ClaimDueRecords selects and leases due records in one immediate transaction.
func (s *SQLiteDurabilityStore) ClaimDueRecords(ctx context.Context, kind string, now, leaseSeconds float64, limit int) ([]Record, error) {
	if err := requireKind(kind); err != nil {
		return nil, err
	}
	if err := requireTime(now, "now"); err != nil {
		return nil, err
	}
	if err := requirePositive(leaseSeconds, "lease_seconds"); err != nil {
		return nil, err
	}
	if err := requireLimit(limit); err != nil {
		return nil, err
	}
	return withSQLiteImmediate(ctx, s.db, func(conn *sql.Conn) ([]Record, error) {
		keys, err := querySQLiteDueKeys(ctx, conn, kind, now, limit)
		if err != nil {
			return nil, err
		}
		claimed := make([]Record, 0, len(keys))
		expiresAt := now + leaseSeconds
		for _, key := range keys {
			row := conn.QueryRowContext(
				ctx,
				`UPDATE harnest_durable_records
				 SET version = version + 1, lease_token = ?, lease_expires_at = ?
				 WHERE kind = ? AND key = ?
				 RETURNING `+sqliteRecordColumns,
				randomToken(), expiresAt, kind, key,
			)
			stored, err := scanSQLiteRecord(row)
			if err != nil {
				return nil, err
			}
			record, err := sqliteRecordToPublic(s.codec, stored)
			if err != nil {
				return nil, err
			}
			claimed = append(claimed, record)
		}
		return claimed, nil
	})
}

// RenewRecordLease extends a lease only for its exact, unexpired token.
func (s *SQLiteDurabilityStore) RenewRecordLease(ctx context.Context, kind, key, leaseToken string, now, leaseSeconds float64) (*Record, error) {
	if err := requireKind(kind); err != nil {
		return nil, err
	}
	if err := requireKey(key); err != nil {
		return nil, err
	}
	if err := requireLeaseToken(leaseToken); err != nil {
		return nil, err
	}
	if err := requireTime(now, "now"); err != nil {
		return nil, err
	}
	if err := requirePositive(leaseSeconds, "lease_seconds"); err != nil {
		return nil, err
	}
	return withSQLiteImmediate(ctx, s.db, func(conn *sql.Conn) (*Record, error) {
		row := conn.QueryRowContext(
			ctx,
			`UPDATE harnest_durable_records
			 SET version = version + 1, lease_expires_at = ?
			 WHERE kind = ? AND key = ? AND lease_token = ? AND lease_expires_at > ?
			   AND (expires_at IS NULL OR expires_at > ?)
			 RETURNING `+sqliteRecordColumns,
			now+leaseSeconds, kind, key, leaseToken, now, now,
		)
		stored, err := scanSQLiteRecord(row)
		if errors.Is(err, sql.ErrNoRows) {
			return nil, nil
		}
		if err != nil {
			return nil, err
		}
		record, err := sqliteRecordToPublic(s.codec, stored)
		if err != nil {
			return nil, err
		}
		return &record, nil
	})
}

// PurgeExpiredRecords deletes a bounded batch of records past their retention time.
func (s *SQLiteDurabilityStore) PurgeExpiredRecords(ctx context.Context, now float64, limit int) (int, error) {
	if err := requireTime(now, "now"); err != nil {
		return 0, err
	}
	if err := requireLimit(limit); err != nil {
		return 0, err
	}
	return withSQLiteImmediate(ctx, s.db, func(conn *sql.Conn) (int, error) {
		result, err := conn.ExecContext(
			ctx,
			`DELETE FROM harnest_durable_records WHERE (kind, key) IN (
				SELECT kind, key FROM harnest_durable_records
				WHERE expires_at IS NOT NULL AND expires_at <= ?
				ORDER BY kind, key LIMIT ?
			)`,
			now, limit,
		)
		if err != nil {
			return 0, err
		}
		affected, err := result.RowsAffected()
		if err != nil {
			return 0, err
		}
		return int(affected), nil
	})
}

// ClaimDueRecordsControlled reserves shared concurrency and rate capacity before leasing jobs.
func (s *SQLiteDurabilityStore) ClaimDueRecordsControlled(ctx context.Context, kind string, now, leaseSeconds float64, limit int, controls ClaimControls) ([]Record, error) {
	return claimDueRecordsControlled(ctx, s, s.ClaimDueRecords, kind, now, leaseSeconds, limit, controls)
}

// UpdateClaimPermit extends or releases a matching concurrency permit.
func (s *SQLiteDurabilityStore) UpdateClaimPermit(ctx context.Context, kind string, controls ClaimControls, leaseToken string, now float64, expiresAt *float64) (bool, error) {
	return updateClaimPermitState(ctx, s, kind, controls, leaseToken, now, expiresAt)
}
