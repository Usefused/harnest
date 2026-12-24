// Stores learned skills in the project's own SQL database: one row for each skill, with a flag that withholds it.
package skills

import (
	"context"
	"fmt"
	"strings"
)

// Learned skills are ordinary rows, so a team can review them with its own tools. Clearing withheld releases one.
const (
	createSkillTables = `CREATE TABLE IF NOT EXISTS harnest_learned_skills (
	agent TEXT NOT NULL,
	id TEXT NOT NULL,
	name TEXT NOT NULL,
	description TEXT NOT NULL,
	instructions TEXT NOT NULL,
	status TEXT NOT NULL,
	withheld BOOLEAN NOT NULL DEFAULT TRUE,
	PRIMARY KEY (agent, id)
)`
	createSkillState = `CREATE TABLE IF NOT EXISTS harnest_learned_skills_state (
	agent TEXT PRIMARY KEY,
	version BIGINT NOT NULL,
	catalog TEXT NOT NULL
)`
	selectSkillState  = `SELECT version, catalog FROM harnest_learned_skills_state WHERE agent = ?`
	selectSkillFlags  = `SELECT id, withheld FROM harnest_learned_skills WHERE agent = ?`
	selectSkillAgents = `SELECT agent FROM harnest_learned_skills_state ORDER BY agent`
	insertSkillState  = `INSERT INTO harnest_learned_skills_state (agent, version, catalog) VALUES (?, 1, ?) ON CONFLICT (agent) DO NOTHING`
	updateSkillState  = `UPDATE harnest_learned_skills_state SET version = version + 1, catalog = ? WHERE agent = ? AND version = ?`
	// A person may clear the flag at any moment, so a write only changes it together with the skill's status.
	upsertSkill = `INSERT INTO harnest_learned_skills (agent, id, name, description, instructions, status, withheld)
VALUES (?, ?, ?, ?, ?, ?, ?)
ON CONFLICT (agent, id) DO UPDATE SET
	name = excluded.name, description = excluded.description, instructions = excluded.instructions,
	withheld = CASE WHEN harnest_learned_skills.status = excluded.status THEN harnest_learned_skills.withheld ELSE excluded.withheld END,
	status = excluded.status`
)

// skillTx runs statements inside one transaction. Placeholders are question marks for every database.
type skillTx interface {
	exec(ctx context.Context, query string, args ...any) (int64, error)
	query(ctx context.Context, query string, scan func(read func(dest ...any) error) error, args ...any) error
}

// skillDB opens transactions on one kind of database.
type skillDB interface {
	transaction(ctx context.Context, work func(tx skillTx) error) error
	Close() error
}

// SQLLearningPersistence is a LearningPersistence on a SQL database.
type SQLLearningPersistence struct {
	db skillDB
}

// newSQLLearningPersistence creates the tables when they are missing.
func newSQLLearningPersistence(ctx context.Context, db skillDB) (*SQLLearningPersistence, error) {
	err := db.transaction(ctx, func(tx skillTx) error {
		for _, statement := range []string{createSkillTables, createSkillState} {
			if _, err := tx.exec(ctx, statement); err != nil {
				return err
			}
		}
		return nil
	})
	if err != nil {
		_ = db.Close()
		return nil, fmt.Errorf("create the tables for learned skills: %w", err)
	}
	return &SQLLearningPersistence{db: db}, nil
}

// Close releases the database.
func (s *SQLLearningPersistence) Close() error {
	return s.db.Close()
}

// Load reads an agent's catalog together with the current flag of every skill.
func (s *SQLLearningPersistence) Load(ctx context.Context, agent string) (LearningRecord, bool, error) {
	record, found := LearningRecord{Withheld: map[string]bool{}}, false
	err := s.db.transaction(ctx, func(tx skillTx) error {
		var catalog string
		err := tx.query(ctx, selectSkillState, func(read func(...any) error) error {
			found = true
			return read(&record.Version, &catalog)
		}, agent)
		record.Catalog = []byte(catalog)
		if err != nil || !found {
			return err
		}
		return tx.query(ctx, selectSkillFlags, func(read func(...any) error) error {
			var id string
			var withheld bool
			err := read(&id, &withheld)
			record.Withheld[id] = withheld
			return err
		}, agent)
	})
	return record, found, err
}

// Save writes the catalog and its rows unless another process changed the catalog in the meantime.
func (s *SQLLearningPersistence) Save(ctx context.Context, agent string, change LearningChange) (bool, error) {
	written := false
	err := s.db.transaction(ctx, func(tx skillTx) error {
		var count int64
		var err error
		if change.Create {
			count, err = tx.exec(ctx, insertSkillState, agent, string(change.Catalog))
		} else {
			count, err = tx.exec(ctx, updateSkillState, string(change.Catalog), agent, change.Version)
		}
		// Another process won the race. The caller reads again and repeats its change.
		if err != nil || count == 0 {
			return err
		}
		for _, item := range change.Skills {
			if _, err := tx.exec(ctx, upsertSkill, agent, item.Version, item.Name, item.Description, item.Instructions, item.Status, item.Withheld); err != nil {
				return err
			}
		}
		written = true
		return nil
	})
	return written && err == nil, err
}

// Agents lists the agents that have learned skills in this database.
func (s *SQLLearningPersistence) Agents(ctx context.Context) ([]string, error) {
	var agents []string
	err := s.db.transaction(ctx, func(tx skillTx) error {
		return tx.query(ctx, selectSkillAgents, func(read func(...any) error) error {
			var agent string
			err := read(&agent)
			agents = append(agents, agent)
			return err
		})
	})
	return agents, err
}

// numbered rewrites question marks to the $1 form that PostgreSQL expects.
func numbered(query string) string {
	var out strings.Builder
	n := 0
	for _, char := range query {
		if char != '?' {
			out.WriteRune(char)
			continue
		}
		n++
		fmt.Fprintf(&out, "$%d", n)
	}
	return out.String()
}
