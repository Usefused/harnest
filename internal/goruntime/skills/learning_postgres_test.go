//go:build harnest_Postgres || harnest_postgres

// Runs the shared expectations on a real PostgreSQL server.
package skills

import (
	"context"
	"os"
	"testing"
)

// TestPostgresHoldsLearnedSkills needs TEST_POSTGRES_URL, the address of a server for testing.
func TestPostgresHoldsLearnedSkills(t *testing.T) {
	dsn := os.Getenv("TEST_POSTGRES_URL")
	// Most machines have no server to test against.
	if dsn == "" {
		t.Skip("TEST_POSTGRES_URL is not set")
	}
	checkLearningDatabase(t, func() LearningPersistence {
		db, err := NewPostgresLearningPersistence(context.Background(), dsn)
		if err != nil {
			t.Fatal(err)
		}
		return db
	}, sqlFlag(t))
	checkOldTables(t, func() (LearningPersistence, error) { return NewPostgresLearningPersistence(context.Background(), dsn) })
}

// BenchmarkPostgresLookup measures what a model call pays for learned skills.
func BenchmarkPostgresLookup(b *testing.B) {
	dsn := os.Getenv("TEST_POSTGRES_URL")
	if dsn == "" {
		b.Skip("TEST_POSTGRES_URL is not set")
	}
	db, err := NewPostgresLearningPersistence(context.Background(), dsn)
	if err != nil {
		b.Fatal(err)
	}
	for b.Loop() {
		if _, _, err := db.Load(context.Background(), LearningOwner{Agent: "bench"}); err != nil {
			b.Fatal(err)
		}
	}
}
