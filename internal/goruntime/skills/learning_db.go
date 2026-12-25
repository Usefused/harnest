// Stores learned skills in the project's own SQL database: one row for each skill, with a flag that withholds it.
package skills

import (
	"context"
	"fmt"
	"strings"
)

// Learned skills are ordinary rows, so a team can review them with its own tools. Clearing withheld releases one.
// An empty user_id means everyone who uses the agent.
const (
	createSkillTables = `CREATE TABLE IF NOT EXISTS harnest_learned_skills (
	agent TEXT NOT NULL,
	user_id TEXT NOT NULL,
	id TEXT NOT NULL,
	name TEXT NOT NULL,
	description TEXT NOT NULL,
	instructions TEXT NOT NULL,
	status TEXT NOT NULL,
	withheld BOOLEAN NOT NULL DEFAULT TRUE,
	PRIMARY KEY (agent, user_id, id)
)`
	createSkillState = `CREATE TABLE IF NOT EXISTS harnest_learned_skills_state (
	agent TEXT NOT NULL,
	user_id TEXT NOT NULL,
	version BIGINT NOT NULL,
	catalog TEXT NOT NULL,
	PRIMARY KEY (agent, user_id)
)`
	selectSkillState  = `SELECT version, catalog FROM harnest_learned_skills_state WHERE agent = ? AND user_id = ?`
	selectSkillFlags  = `SELECT id, withheld FROM harnest_learned_skills WHERE agent = ? AND user_id = ?`
	selectSkillOwners = `SELECT agent, user_id FROM harnest_learned_skills_state`
	insertSkillState  = `INSERT INTO harnest_learned_skills_state (agent, user_id, version, catalog) VALUES (?, ?, 1, ?) ON CONFLICT (agent, user_id) DO NOTHING`
	updateSkillState  = `UPDATE harnest_learned_skills_state SET version = version + 1, catalog = ? WHERE agent = ? AND user_id = ? AND version = ?`
	// A person may clear the flag at any moment, so a write only changes it together with the skill's status.
	upsertSkill = `INSERT INTO harnest_learned_skills (agent, user_id, id, name, description, instructions, status, withheld)
VALUES (?, ?, ?, ?, ?, ?, ?, ?)
ON CONFLICT (agent, user_id, id) DO UPDATE SET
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
	// lockTables lets one process at a time change the tables, until the transaction ends.
	lockTables(ctx context.Context, tx skillTx) error
	// columnQuery finds a column. It takes the table's name and the column's name, and returns a row when both exist.
	columnQuery() string
	Close() error
}

// SQLLearningPersistence is a LearningPersistence on a SQL database.
type SQLLearningPersistence struct {
	db skillDB
}

// newSQLLearningPersistence creates the tables when they are missing and updates older ones.
func newSQLLearningPersistence(ctx context.Context, db skillDB) (*SQLLearningPersistence, error) {
	err := db.transaction(ctx, func(tx skillTx) error { return prepareSkillTables(ctx, db, tx) })
	if err != nil {
		_ = db.Close()
		return nil, fmt.Errorf("prepare the tables for learned skills: %w", err)
	}
	return &SQLLearningPersistence{db: db}, nil
}

// skillTables lists each table with the columns that its first version had. That version had no user_id.
var skillTables = []struct{ name, create, columns string }{
	{"harnest_learned_skills", createSkillTables, "agent, id, name, description, instructions, status, withheld"},
	{"harnest_learned_skills_state", createSkillState, "agent, version, catalog"},
}

// prepareSkillTables brings both tables to the current form. Several servers may do this at the same time.
func prepareSkillTables(ctx context.Context, db skillDB, tx skillTx) error {
	if err := db.lockTables(ctx, tx); err != nil {
		return err
	}
	for _, table := range skillTables {
		statements := []string{table.create}
		old, err := lacksUserID(ctx, db, tx, table.name)
		if err != nil {
			return err
		}
		// user_id is part of the primary key, which SQLite cannot change. The rows move to a new table instead.
		// They were shared by everyone, so their user_id is empty.
		if old {
			statements = []string{
				"ALTER TABLE " + table.name + " RENAME TO " + table.name + "_old",
				table.create,
				"INSERT INTO " + table.name + " (user_id, " + table.columns + ") SELECT '', " + table.columns + " FROM " + table.name + "_old",
				"DROP TABLE " + table.name + "_old",
			}
		}
		for _, statement := range statements {
			if _, err := tx.exec(ctx, statement); err != nil {
				return err
			}
		}
	}
	return nil
}

// lacksUserID reports whether a table exists in its first form.
func lacksUserID(ctx context.Context, db skillDB, tx skillTx, table string) (bool, error) {
	found := map[string]bool{}
	for _, column := range []string{"agent", "user_id"} {
		err := tx.query(ctx, db.columnQuery(), func(read func(...any) error) error {
			var name string
			found[column] = true
			return read(&name)
		}, table, column)
		if err != nil {
			return false, err
		}
	}
	return found["agent"] && !found["user_id"], nil
}

// Close releases the database.
func (s *SQLLearningPersistence) Close() error {
	return s.db.Close()
}

// Load reads an owner's catalog together with the current flag of every skill.
func (s *SQLLearningPersistence) Load(ctx context.Context, owner LearningOwner) (LearningRecord, bool, error) {
	record, found := LearningRecord{Withheld: map[string]bool{}}, false
	err := s.db.transaction(ctx, func(tx skillTx) error {
		var catalog string
		err := tx.query(ctx, selectSkillState, func(read func(...any) error) error {
			found = true
			return read(&record.Version, &catalog)
		}, owner.Agent, owner.User)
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
		}, owner.Agent, owner.User)
	})
	return record, found, err
}

// Save writes the catalog and its rows unless another process changed the catalog in the meantime.
func (s *SQLLearningPersistence) Save(ctx context.Context, owner LearningOwner, change LearningChange) (bool, error) {
	written := false
	err := s.db.transaction(ctx, func(tx skillTx) error {
		var count int64
		var err error
		if change.Create {
			count, err = tx.exec(ctx, insertSkillState, owner.Agent, owner.User, string(change.Catalog))
		} else {
			count, err = tx.exec(ctx, updateSkillState, string(change.Catalog), owner.Agent, owner.User, change.Version)
		}
		// Another process won the race. The caller reads again and repeats its change.
		if err != nil || count == 0 {
			return err
		}
		for _, item := range change.Skills {
			if _, err := tx.exec(ctx, upsertSkill, owner.Agent, owner.User, item.Version, item.Name, item.Description, item.Instructions, item.Status, item.Withheld); err != nil {
				return err
			}
		}
		written = true
		return nil
	})
	return written && err == nil, err
}

// Owners lists the agents and users that have learned skills in this database.
func (s *SQLLearningPersistence) Owners(ctx context.Context) ([]LearningOwner, error) {
	var owners []LearningOwner
	err := s.db.transaction(ctx, func(tx skillTx) error {
		return tx.query(ctx, selectSkillOwners, func(read func(...any) error) error {
			var owner LearningOwner
			err := read(&owner.Agent, &owner.User)
			owners = append(owners, owner)
			return err
		})
	})
	return sortOwners(owners), err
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
