// Package postgres tests configuration and identifier validation for the opt-in PostgreSQL SDK store.
package postgres

import (
	"context"
	"strings"
	"testing"
)

// TestValidationRejectsBlankDSNAndUnsafePrefix verifies New and tableNames fail closed on invalid config.
func TestValidationRejectsBlankDSNAndUnsafePrefix(t *testing.T) {
	if _, err := New(context.Background(), Config{DSN: "   "}); err == nil || !strings.Contains(err.Error(), "DSN") {
		t.Fatalf("expected blank DSN error, got %v", err)
	}
	s, j, err := tableNames("")
	if err != nil || s != "harnest_sessions" || j != "harnest_journal" {
		t.Fatalf("unexpected default tables: %s %s err=%v", s, j, err)
	}
	if _, _, err := tableNames("bad;drop"); err == nil {
		t.Fatalf("expected unsafe table prefix rejection")
	}
}
