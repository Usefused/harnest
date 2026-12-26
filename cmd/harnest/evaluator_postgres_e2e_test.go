// Runs a compiled agent that keeps its scores in PostgreSQL.
package main

import (
	"context"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/jackc/pgx/v5"
)

// TestCompiledAgentScoresInPostgresE2E needs TEST_POSTGRES_URL, the address of a server for testing.
func TestCompiledAgentScoresInPostgresE2E(t *testing.T) {
	dsn := os.Getenv("TEST_POSTGRES_URL")
	if dsn == "" {
		t.Skip("TEST_POSTGRES_URL is not set")
	}
	models := newE2EModels(t)
	project := newE2EProject(t, buildHarnestForE2E(t), "go", nil)
	project.replaceInLifecycle(t, "evals_improvement", "(0.1)", "(1.0)")
	project.replaceInLifecycle(t, "evals_improvement", "1000", "1")
	config := filepath.Join(project.dir, "config.yaml")
	source := string(mustReadTestFile(t, config))
	if !strings.Contains(source, "    evals:\n      kind: sqlite\n") {
		t.Fatalf("config.yaml has no scores database to replace:\n%s", source)
	}
	writeE2EFile(t, config, strings.Replace(source, "    evals:\n      kind: sqlite\n", "    evals:\n      kind: postgres\n      urlEnv: SCORES_URL\n", 1), 0o644)
	binary := filepath.Join(t.TempDir(), "shop")
	project.run(t, "compile", project.dir, "--output", binary, "--format", "executable")

	ctx := context.Background()
	conn, err := pgx.Connect(ctx, dsn)
	if err != nil {
		t.Fatal(err)
	}
	defer conn.Close(ctx)
	// Its own schema keeps this test away from other tables of the server.
	const schema = "harnest_scores_e2e"
	if _, err := conn.Exec(ctx, "DROP SCHEMA IF EXISTS "+schema+" CASCADE; CREATE SCHEMA "+schema); err != nil {
		t.Fatal(err)
	}
	separator := "?"
	if strings.Contains(dsn, "?") {
		separator = "&"
	}
	env := append(models.environment(true), "SCORES_URL="+dsn+separator+"search_path="+schema)
	server := startE2EServer(t, t.TempDir(), env, binary, "serve")
	count := func(status string) (n int) {
		_ = conn.QueryRow(ctx, "SELECT count(*) FROM "+schema+".harnest_eval_captures WHERE metadata->>'status' = $1", status).Scan(&n)
		return n
	}
	server.ask(t, "ada", "first", "hello")
	waitForE2E(t, "a score in PostgreSQL", func() bool { return count("scored") == 1 }, server.output.String)
	server.ask(t, "ada", "second", "hello")
	waitForE2E(t, "the reason in PostgreSQL", func() bool { return count("budget") == 1 }, server.output.String)
}
