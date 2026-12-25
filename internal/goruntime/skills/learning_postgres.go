//go:build harnest_Postgres || harnest_postgres

// Connects learned skills to PostgreSQL.
package skills

import (
	"context"

	"github.com/jackc/pgx/v5"
)

func init() {
	RegisterLearningBackend("postgres", NewPostgresLearningPersistence)
	RegisterLearningBackend("postgresql", NewPostgresLearningPersistence)
}

// NewPostgresLearningPersistence keeps learned skills in the PostgreSQL database at dsn.
func NewPostgresLearningPersistence(ctx context.Context, dsn string) (LearningPersistence, error) {
	return newSQLLearningPersistence(ctx, postgresSkills{dsn: dsn})
}

// postgresSkills is a skillDB that dials for each transaction, like the evaluation store.
type postgresSkills struct {
	dsn string
}

// Close has nothing to release between transactions.
func (postgresSkills) Close() error { return nil }

// transaction commits when work succeeds.
func (p postgresSkills) transaction(ctx context.Context, work func(tx skillTx) error) error {
	conn, err := pgx.Connect(ctx, p.dsn)
	if err != nil {
		return err
	}
	defer conn.Close(ctx)
	return pgx.BeginFunc(ctx, conn, func(tx pgx.Tx) error { return work(postgresSkillTx{tx}) })
}

// postgresSkillTx runs statements in a pgx transaction.
type postgresSkillTx struct {
	tx pgx.Tx
}

// exec returns how many rows a statement changed.
func (p postgresSkillTx) exec(ctx context.Context, query string, args ...any) (int64, error) {
	tag, err := p.tx.Exec(ctx, numbered(query), args...)
	return tag.RowsAffected(), err
}

// query passes every row to scan.
func (p postgresSkillTx) query(ctx context.Context, query string, scan func(read func(dest ...any) error) error, args ...any) error {
	rows, err := p.tx.Query(ctx, numbered(query), args...)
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
