// Package dbtest gives each database test a database of its own, so tests
// that create schemas or run migrations can't see each other's tables.
package dbtest

import (
	"context"
	"crypto/rand"
	"encoding/hex"
	"net/url"
	"os"
	"testing"

	"github.com/jackc/pgx/v5"
)

// Fresh creates an empty database on the server TEST_DATABASE_URL points
// at (which must be in URL form) and returns its URL. The database is
// dropped when the test ends. The test is skipped when TEST_DATABASE_URL
// is unset, as every DB test in this repo is.
func Fresh(t testing.TB) string {
	t.Helper()
	base := os.Getenv("TEST_DATABASE_URL")
	if base == "" {
		t.Skip("TEST_DATABASE_URL not set")
	}
	u, err := url.Parse(base)
	if err != nil {
		t.Fatalf("TEST_DATABASE_URL: %v", err)
	}
	b := make([]byte, 6)
	if _, err := rand.Read(b); err != nil {
		t.Fatal(err)
	}
	name := "godocs_test_" + hex.EncodeToString(b)

	exec(t, base, "CREATE DATABASE "+name)
	t.Cleanup(func() { exec(t, base, "DROP DATABASE IF EXISTS "+name+" WITH (FORCE)") })

	u.Path = "/" + name
	return u.String()
}

// PreMigrationSchema is the schema as the code before versioned
// migrations created it (embedding dimension 3). Upgrade tests build it,
// insert chunks, and then migrate.
var PreMigrationSchema = []string{
	`CREATE EXTENSION IF NOT EXISTS vector`,
	`CREATE TABLE IF NOT EXISTS documents (
		id         TEXT PRIMARY KEY,
		content    TEXT NOT NULL,
		metadata   JSONB NOT NULL DEFAULT '{}'::jsonb,
		embedding  vector(3) NOT NULL,
		created_at TIMESTAMPTZ NOT NULL DEFAULT now())`,
	`CREATE INDEX IF NOT EXISTS documents_embedding_idx
		ON documents USING hnsw (embedding vector_cosine_ops)`,
	`CREATE INDEX IF NOT EXISTS documents_source_idx
		ON documents ((metadata->>'source'))`,
}

// Exec runs each statement on dsn over a fresh connection.
func Exec(t testing.TB, dsn string, sql ...string) {
	t.Helper()
	for _, q := range sql {
		exec(t, dsn, q)
	}
}

func exec(t testing.TB, dsn, sql string) {
	t.Helper()
	ctx := context.Background()
	conn, err := pgx.Connect(ctx, dsn)
	if err != nil {
		t.Fatal(err)
	}
	defer conn.Close(ctx)
	if _, err := conn.Exec(ctx, sql); err != nil {
		t.Fatalf("%s: %v", sql, err)
	}
}
