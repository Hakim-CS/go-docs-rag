package db

import (
	"context"
	"slices"
	"testing"

	"github.com/Hakim-CS/go-docs-rag/db/dbtest"
)

// The eval empties its database before each ingest. Everything it indexed
// goes, the schema version stays (or the next start would re-run every
// migration on existing tables).
func TestResetKeepsMigrations(t *testing.T) {
	ctx := context.Background()
	pool, err := Open(ctx, dbtest.Fresh(t), 3)
	if err != nil {
		t.Fatal(err)
	}
	defer pool.Close()
	for _, q := range []string{
		`INSERT INTO sources (name, status) VALUES ('a.txt', 'queued')`,
		`INSERT INTO index_jobs (source_id) SELECT id FROM sources`,
		`INSERT INTO documents (id, content, embedding, source_id) SELECT 'a.txt#0', 'c', '[1,2,3]', id FROM sources`,
		`INSERT INTO projects (name) VALUES ('std')`,
		`INSERT INTO project_sources SELECT p.id, s.id FROM projects p, sources s`,
		`INSERT INTO api_keys (name, prefix, sha256, scope) VALUES ('ci', 'gdr_x', '\x00', 'read')`,
	} {
		if _, err := pool.Exec(ctx, q); err != nil {
			t.Fatalf("%s: %v", q, err)
		}
	}
	versions := func() []int {
		rows, err := pool.Query(ctx, `SELECT version FROM schema_migrations ORDER BY version`)
		if err != nil {
			t.Fatal(err)
		}
		defer rows.Close()
		var vs []int
		for rows.Next() {
			var v int
			if err := rows.Scan(&v); err != nil {
				t.Fatal(err)
			}
			vs = append(vs, v)
		}
		return vs
	}
	before := versions()

	if err := Reset(ctx, pool); err != nil {
		t.Fatal(err)
	}
	for _, table := range []string{"documents", "sources", "index_jobs", "projects", "project_sources"} {
		var n int
		if err := pool.QueryRow(ctx, `SELECT count(*) FROM `+table).Scan(&n); err != nil {
			t.Fatal(err)
		}
		if n != 0 {
			t.Errorf("%s has %d rows after Reset, want 0", table, n)
		}
	}
	// Keys are not index data: a reset must not lock their owners out.
	var nKeys int
	if err := pool.QueryRow(ctx, `SELECT count(*) FROM api_keys`).Scan(&nKeys); err != nil {
		t.Fatal(err)
	}
	if nKeys != 1 {
		t.Errorf("api_keys has %d rows after Reset, want 1", nKeys)
	}
	if after := versions(); len(after) == 0 || !slices.Equal(after, before) {
		t.Errorf("schema_migrations = %v after Reset, want %v", after, before)
	}
}
