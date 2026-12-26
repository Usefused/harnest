//go:build harnest_Postgres || harnest_postgres

// Connects learned skills to PostgreSQL.
package skills

import (
	"context"
	"sync"
	"time"

	"github.com/jackc/pgx/v5"
)

func init() {
	RegisterLearningBackend("postgres", NewPostgresLearningPersistence)
	RegisterLearningBackend("postgresql", NewPostgresLearningPersistence)
}

// NewPostgresLearningPersistence keeps learned skills in the PostgreSQL database at dsn.
func NewPostgresLearningPersistence(ctx context.Context, dsn string) (LearningPersistence, error) {
	return newSQLLearningPersistence(ctx, &postgresSkills{dsn: dsn})
}

// maxIdleSkillConns is how many connections wait for the next model call. Busy servers open more and close them again.
const maxIdleSkillConns = 4

// postgresSkills is a skillDB. Every model call looks up learned skills, so connections are used again.
type postgresSkills struct {
	dsn    string
	mu     sync.Mutex
	idle   []*pgx.Conn
	closed bool
}

// Close ends the waiting connections. Those in use end when their transaction does.
func (p *postgresSkills) Close() error {
	p.mu.Lock()
	idle := p.idle
	p.idle, p.closed = nil, true
	p.mu.Unlock()
	for _, conn := range idle {
		closeSkillConn(conn)
	}
	return nil
}

// acquire returns a waiting connection that still works, or a new one.
func (p *postgresSkills) acquire(ctx context.Context) (*pgx.Conn, error) {
	for {
		p.mu.Lock()
		if len(p.idle) == 0 {
			p.mu.Unlock()
			return pgx.Connect(ctx, p.dsn)
		}
		conn := p.idle[len(p.idle)-1]
		p.idle = p.idle[:len(p.idle)-1]
		p.mu.Unlock()
		// The server may have restarted in the meantime.
		if conn.Ping(ctx) == nil {
			return conn, nil
		}
		closeSkillConn(conn)
	}
}

// release keeps a healthy connection for the next transaction.
func (p *postgresSkills) release(conn *pgx.Conn) {
	p.mu.Lock()
	keep := !p.closed && !conn.IsClosed() && len(p.idle) < maxIdleSkillConns
	if keep {
		p.idle = append(p.idle, conn)
	}
	p.mu.Unlock()
	if !keep {
		closeSkillConn(conn)
	}
}

// closeSkillConn says goodbye to the server without waiting long for a broken one.
func closeSkillConn(conn *pgx.Conn) {
	ctx, cancel := context.WithTimeout(context.Background(), time.Second)
	defer cancel()
	_ = conn.Close(ctx)
}

// transaction commits when work succeeds.
func (p *postgresSkills) transaction(ctx context.Context, work func(tx skillTx) error) error {
	conn, err := p.acquire(ctx)
	if err != nil {
		return err
	}
	defer p.release(conn)
	return pgx.BeginFunc(ctx, conn, func(tx pgx.Tx) error { return work(postgresSkillTx{tx}) })
}

// lockTables waits for other servers that start at the same time.
func (*postgresSkills) lockTables(ctx context.Context, tx skillTx) error {
	_, err := tx.exec(ctx, "SELECT pg_advisory_xact_lock(hashtext('harnest_skills_schema'))")
	return err
}

// columnQuery looks a table up the way every other statement here does, by the connection's schema search path.
func (*postgresSkills) columnQuery() string {
	return "SELECT attname::text FROM pg_attribute WHERE attrelid = to_regclass(?) AND attname = ? AND NOT attisdropped"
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
