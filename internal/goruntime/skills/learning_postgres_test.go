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
}
