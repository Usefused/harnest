// Connects learned skills to SQLite.
package skills

import (
	"context"
	"database/sql"

	"harnest.dev/harnest/internal/goruntime/store"
)

// NewSQLiteLearningPersistence keeps learned skills in the SQLite database at path.
func NewSQLiteLearningPersistence(ctx context.Context, path string) (*SQLLearningPersistence, error) {
	db, err := store.OpenSQLiteDB(path)
	if err != nil {
		return nil, err
	}
	return newSQLLearningPersistence(ctx, sqliteSkills{db})
}

// sqliteSkills is a skillDB on database/sql.
type sqliteSkills struct {
	*sql.DB
}

// transaction commits when work succeeds.
func (s sqliteSkills) transaction(ctx context.Context, work func(tx skillTx) error) error {
	tx, err := s.BeginTx(ctx, nil)
	if err != nil {
		return err
	}
	// Rolling back after a commit does nothing.
	defer func() { _ = tx.Rollback() }()
	if err := work(sqliteSkillTx{tx}); err != nil {
		return err
	}
	return tx.Commit()
}

// lockTables starts writing at once, because a transaction that reads first can lose its place to another process.
// The table that it writes is gone again before the transaction ends.
func (sqliteSkills) lockTables(ctx context.Context, tx skillTx) error {
	for _, statement := range []string{
		"CREATE TABLE harnest_learned_skills_lock (id INTEGER PRIMARY KEY)",
		"DROP TABLE harnest_learned_skills_lock",
	} {
		if _, err := tx.exec(ctx, statement); err != nil {
			return err
		}
	}
	return nil
}

// columnQuery reads SQLite's own list of columns.
func (sqliteSkills) columnQuery() string {
	return "SELECT name FROM pragma_table_info(?) WHERE name = ?"
}

// sqliteSkillTx runs statements in a database/sql transaction.
type sqliteSkillTx struct {
	tx *sql.Tx
}

// exec returns how many rows a statement changed.
func (s sqliteSkillTx) exec(ctx context.Context, query string, args ...any) (int64, error) {
	res, err := s.tx.ExecContext(ctx, query, args...)
	if err != nil {
		return 0, err
	}
	return res.RowsAffected()
}

// query passes every row to scan.
func (s sqliteSkillTx) query(ctx context.Context, query string, scan func(read func(dest ...any) error) error, args ...any) error {
	rows, err := s.tx.QueryContext(ctx, query, args...)
	if err != nil {
		return err
	}
	defer rows.Close()
	for rows.Next() {
		if err := scan(rows.Scan); err != nil {
			return err
		}
	}
	return rows.Err()
}
