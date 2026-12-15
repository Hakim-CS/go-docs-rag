package db

import (
	"context"
	"io/fs"
	"maps"
	"path"
	"slices"
	"strconv"
	"strings"
	"sync"
	"testing"
	"testing/fstest"
	"time"

	"github.com/Hakim-CS/go-docs-rag/db/dbtest"
	"github.com/jackc/pgx/v5"
)

func connect(t *testing.T, dsn string) *pgx.Conn {
	t.Helper()
	conn, err := pgx.Connect(context.Background(), dsn)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { conn.Close(context.Background()) })
	return conn
}

func embeddedVersions(t *testing.T) []int {
	t.Helper()
	sub, err := fs.Sub(embedded, "migrations")
	if err != nil {
		t.Fatal(err)
	}
	migs, err := load(sub, Params{EmbeddingDim: 3})
	if err != nil {
		t.Fatal(err)
	}
	var versions []int
	for _, m := range migs {
		versions = append(versions, m.version)
	}
	return versions
}

func appliedVersions(t *testing.T, conn *pgx.Conn) []int {
	t.Helper()
	rows, err := conn.Query(context.Background(), `SELECT version FROM schema_migrations ORDER BY version`)
	if err != nil {
		t.Fatal(err)
	}
	versions, err := pgx.CollectRows(rows, pgx.RowTo[int])
	if err != nil {
		t.Fatal(err)
	}
	return versions
}

func embeddingType(t *testing.T, conn *pgx.Conn) string {
	t.Helper()
	var typ string
	err := conn.QueryRow(context.Background(), `
		SELECT format_type(atttypid, atttypmod) FROM pg_attribute
		WHERE attrelid = 'documents'::regclass AND attname = 'embedding'`).Scan(&typ)
	if err != nil {
		t.Fatal(err)
	}
	return typ
}

func sqlFile(s string) *fstest.MapFile { return &fstest.MapFile{Data: []byte(s)} }

// The embedded files load as versions 1..N; a set with a gap, a duplicate,
// a misnamed file or no version 1 is refused before anything runs.
func TestMigrationFilesAreNumberedWithoutGaps(t *testing.T) {
	versions := embeddedVersions(t)
	if len(versions) == 0 {
		t.Fatal("no migrations embedded")
	}
	for i, v := range versions {
		if v != i+1 {
			t.Fatalf("versions = %v, want 1..%d", versions, len(versions))
		}
	}

	bad := map[string]fstest.MapFS{
		"gap":        {"0001_a.sql": sqlFile("SELECT 1"), "0003_c.sql": sqlFile("SELECT 1")},
		"duplicate":  {"0001_a.sql": sqlFile("SELECT 1"), "0001_b.sql": sqlFile("SELECT 1")},
		"misnamed":   {"0001_a.sql": sqlFile("SELECT 1"), "2_b.sql": sqlFile("SELECT 1")},
		"no first":   {"0002_b.sql": sqlFile("SELECT 1")},
		"no files":   {},
		"bad syntax": {"0001_a.sql": sqlFile("SELECT {{.Nope")},
	}
	for name, fsys := range bad {
		if _, err := load(fsys, Params{EmbeddingDim: 3}); err == nil {
			t.Errorf("%s: load succeeded", name)
		}
	}
}

func TestMigrateCreatesSchemaOnEmptyDatabase(t *testing.T) {
	conn := connect(t, dbtest.Fresh(t))
	if err := Migrate(context.Background(), conn, Params{EmbeddingDim: 3}); err != nil {
		t.Fatal(err)
	}
	if got := embeddingType(t, conn); got != "vector(3)" {
		t.Errorf("embedding column = %s, want vector(3)", got)
	}
	if got, want := appliedVersions(t, conn), embeddedVersions(t); !slices.Equal(got, want) {
		t.Errorf("applied = %v, want %v", got, want)
	}
}

func TestMigrateTwiceChangesNothing(t *testing.T) {
	conn := connect(t, dbtest.Fresh(t))
	ctx := context.Background()
	applied := func() map[int]time.Time {
		rows, err := conn.Query(ctx, `SELECT version, applied_at FROM schema_migrations`)
		if err != nil {
			t.Fatal(err)
		}
		defer rows.Close()
		m := map[int]time.Time{}
		for rows.Next() {
			var v int
			var at time.Time
			if err := rows.Scan(&v, &at); err != nil {
				t.Fatal(err)
			}
			m[v] = at
		}
		return m
	}

	if err := Migrate(ctx, conn, Params{EmbeddingDim: 3}); err != nil {
		t.Fatal(err)
	}
	first := applied()
	if err := Migrate(ctx, conn, Params{EmbeddingDim: 3}); err != nil {
		t.Fatalf("second run: %v", err)
	}
	second := applied()
	if len(second) != len(first) {
		t.Fatalf("rows: %d after the first run, %d after the second", len(first), len(second))
	}
	for v, at := range first {
		if !second[v].Equal(at) {
			t.Errorf("version %d re-applied: %v then %v", v, at, second[v])
		}
	}
}

// A database created by the code before versioned migrations has the
// documents table and its chunks but no schema_migrations. It is adopted
// in place: nothing is dropped or rebuilt.
func TestMigrateAdoptsPreMigrationDatabase(t *testing.T) {
	conn := connect(t, dbtest.Fresh(t))
	ctx := context.Background()
	old := append(slices.Clone(dbtest.PreMigrationSchema),
		`INSERT INTO documents (id, content, metadata, embedding)
			VALUES ('sync.txt#0', 'kept', '{"source": "sync.txt"}', '[1,2,3]')`)
	for _, q := range old {
		if _, err := conn.Exec(ctx, q); err != nil {
			t.Fatal(err)
		}
	}

	if err := Migrate(ctx, conn, Params{EmbeddingDim: 3}); err != nil {
		t.Fatal(err)
	}
	var content string
	if err := conn.QueryRow(ctx, `SELECT content FROM documents WHERE id = 'sync.txt#0'`).Scan(&content); err != nil {
		t.Fatalf("old chunk: %v", err)
	}
	if content != "kept" {
		t.Errorf("content = %q", content)
	}
	if got, want := appliedVersions(t, conn), embeddedVersions(t); !slices.Equal(got, want) {
		t.Errorf("applied = %v, want %v", got, want)
	}
}

// Upgrading gives every source already in documents a sources row, so
// the next start re-embeds nothing. A source whose chunks disagree on
// hash or scheme (rows written outside ReplaceSource) gets an empty hash,
// so the next enqueue re-indexes it, as SourceVersions does today.
func TestSourcesBackfillFromExistingChunks(t *testing.T) {
	conn := connect(t, dbtest.Fresh(t))
	ctx := context.Background()
	chunk := func(id, meta, at string) string {
		return `INSERT INTO documents (id, content, metadata, embedding, created_at)
			VALUES ('` + id + `', 'c', '` + meta + `', '[1,2,3]', '` + at + `')`
	}
	setup := append(slices.Clone(dbtest.PreMigrationSchema),
		chunk("sync.txt#0", `{"source":"sync.txt","embed_scheme":"s","content_sha256":"h1"}`, "2026-01-01T00:00:00Z"),
		chunk("sync.txt#1", `{"source":"sync.txt","embed_scheme":"s","content_sha256":"h1"}`, "2026-01-02T00:00:00Z"),
		chunk("mixed.txt#0", `{"source":"mixed.txt","embed_scheme":"s","content_sha256":"h1"}`, "2026-01-01T00:00:00Z"),
		chunk("mixed.txt#1", `{"source":"mixed.txt","embed_scheme":"s","content_sha256":"h2"}`, "2026-01-01T00:00:00Z"),
		chunk("schemes.txt#0", `{"source":"schemes.txt","embed_scheme":"s","content_sha256":"h1"}`, "2026-01-01T00:00:00Z"),
		chunk("schemes.txt#1", `{"source":"schemes.txt","embed_scheme":"t","content_sha256":"h1"}`, "2026-01-01T00:00:00Z"),
		chunk("orphan#0", `{}`, "2026-01-01T00:00:00Z"), // no source: no row
	)
	for _, q := range setup {
		if _, err := conn.Exec(ctx, q); err != nil {
			t.Fatal(err)
		}
	}

	if err := Migrate(ctx, conn, Params{EmbeddingDim: 3}); err != nil {
		t.Fatal(err)
	}
	rows, err := conn.Query(ctx, `
		SELECT name, status, content_sha256, embed_scheme, chunks, indexed_at, raw_text
		FROM sources ORDER BY name`)
	if err != nil {
		t.Fatal(err)
	}
	type source struct {
		name, status, hash, scheme string
		chunks                     int
		indexedAt                  time.Time
		rawText                    string
	}
	got, err := pgx.CollectRows(rows, func(r pgx.CollectableRow) (source, error) {
		var s source
		err := r.Scan(&s.name, &s.status, &s.hash, &s.scheme, &s.chunks, &s.indexedAt, &s.rawText)
		return s, err
	})
	if err != nil {
		t.Fatal(err)
	}
	want := []source{
		{"mixed.txt", "indexed", "", "", 2, time.Date(2026, 1, 1, 0, 0, 0, 0, time.UTC), ""},
		{"schemes.txt", "indexed", "", "", 2, time.Date(2026, 1, 1, 0, 0, 0, 0, time.UTC), ""},
		{"sync.txt", "indexed", "h1", "s", 2, time.Date(2026, 1, 2, 0, 0, 0, 0, time.UTC), ""},
	}
	if len(got) != len(want) {
		t.Fatalf("sources = %+v, want %+v", got, want)
	}
	for i := range want {
		g, w := got[i], want[i]
		if g.name != w.name || g.status != w.status || g.hash != w.hash || g.scheme != w.scheme ||
			g.chunks != w.chunks || !g.indexedAt.Equal(w.indexedAt) || g.rawText != w.rawText {
			t.Errorf("sources[%d] = %+v, want %+v", i, g, w)
		}
	}
	var jobs int
	if err := conn.QueryRow(ctx, `SELECT count(*) FROM index_jobs`).Scan(&jobs); err != nil {
		t.Fatal(err)
	}
	if jobs != 0 {
		t.Errorf("index_jobs = %d rows after the upgrade, want 0", jobs)
	}
}

// Replicas that start at the same moment all succeed, and each migration
// runs once.
func TestConcurrentMigrationsApplyOnce(t *testing.T) {
	dsn := dbtest.Fresh(t)
	const n = 4
	conns := make([]*pgx.Conn, n)
	for i := range conns {
		conns[i] = connect(t, dsn)
	}
	start := make(chan struct{})
	errs := make([]error, n)
	var wg sync.WaitGroup
	for i, c := range conns {
		wg.Go(func() {
			<-start
			errs[i] = Migrate(context.Background(), c, Params{EmbeddingDim: 3})
		})
	}
	close(start)
	wg.Wait()
	for i, err := range errs {
		if err != nil {
			t.Errorf("replica %d: %v", i, err)
		}
	}
	if got, want := appliedVersions(t, conns[0]), embeddedVersions(t); !slices.Equal(got, want) {
		t.Errorf("applied = %v, want %v", got, want)
	}
}

// Each migration commits together with its version row, so one that fails
// halfway leaves neither its changes nor its row.
func TestFailedMigrationLeavesNothingBehind(t *testing.T) {
	conn := connect(t, dbtest.Fresh(t))
	ctx := context.Background()
	fsys := fstest.MapFS{
		"0001_t1.sql": sqlFile(`CREATE TABLE t1 (id int)`),
		"0002_t2.sql": sqlFile(`CREATE TABLE t2 (id int); SELEC broken;`),
	}
	if err := migrate(ctx, conn, fsys, Params{}); err == nil {
		t.Fatal("migrate succeeded with a broken migration")
	}
	var t1, t2 *string
	if err := conn.QueryRow(ctx, `SELECT to_regclass('t1')::text, to_regclass('t2')::text`).Scan(&t1, &t2); err != nil {
		t.Fatal(err)
	}
	if t1 == nil {
		t.Error("t1 missing: the good migration before the broken one was lost")
	}
	if t2 != nil {
		t.Error("t2 exists: the broken migration was half-applied")
	}
	if got := appliedVersions(t, conn); !slices.Equal(got, []int{1}) {
		t.Errorf("applied = %v, want [1]", got)
	}
}

// After a rollback to an older release, the database may have migrations
// this binary doesn't know. Running against them could break the newer
// schema's assumptions, so it refuses to start.
func TestMigrateRefusesNewerDatabase(t *testing.T) {
	conn := connect(t, dbtest.Fresh(t))
	ctx := context.Background()
	if err := Migrate(ctx, conn, Params{EmbeddingDim: 3}); err != nil {
		t.Fatal(err)
	}
	if _, err := conn.Exec(ctx, `INSERT INTO schema_migrations (version, name) VALUES (999, '0999_future.sql')`); err != nil {
		t.Fatal(err)
	}
	err := Migrate(ctx, conn, Params{EmbeddingDim: 3})
	if err == nil || !strings.Contains(err.Error(), "newer") {
		t.Fatalf("err = %v, want one about a newer schema", err)
	}
}

// The dimension is fixed when the table is created. A later start with
// another EMBEDDING_DIM would only fail at the first insert or query, so
// it fails at startup instead.
func TestMigrateRejectsDifferentEmbeddingDim(t *testing.T) {
	conn := connect(t, dbtest.Fresh(t))
	ctx := context.Background()
	if err := Migrate(ctx, conn, Params{EmbeddingDim: 3}); err != nil {
		t.Fatal(err)
	}
	err := Migrate(ctx, conn, Params{EmbeddingDim: 4})
	if err == nil || !strings.Contains(err.Error(), "vector(3)") || !strings.Contains(err.Error(), "4") {
		t.Fatalf("err = %v, want one naming vector(3) and 4", err)
	}
}

// migrationsUpTo is the embedded migrations 1..last, so a test can stop a
// database at an older version, add rows the old code would write, and
// then upgrade it.
func migrationsUpTo(t *testing.T, last int) fstest.MapFS {
	t.Helper()
	names, err := fs.Glob(embedded, "migrations/*.sql")
	if err != nil {
		t.Fatal(err)
	}
	fsys := fstest.MapFS{}
	for _, name := range names {
		base := path.Base(name)
		if v, _ := strconv.Atoi(base[:4]); v > last {
			continue
		}
		data, err := fs.ReadFile(embedded, name)
		if err != nil {
			t.Fatal(err)
		}
		fsys[base] = &fstest.MapFile{Data: data}
	}
	return fsys
}

// Chunks written before chunks knew their source get linked to it by name,
// so project search finds them without re-embedding. An image chunk added
// after migration 2 has no sources row (images are indexed without the
// queue) and stays unlinked, like a chunk with no source at all.
func TestMigrationLinksExistingChunksToSources(t *testing.T) {
	dsn := dbtest.Fresh(t)
	conn := connect(t, dsn)
	ctx := context.Background()
	chunk := func(id, meta string) string {
		return `INSERT INTO documents (id, content, metadata, embedding)
			VALUES ('` + id + `', 'c', '` + meta + `', '[1,2,3]')`
	}
	dbtest.Exec(t, dsn, append(slices.Clone(dbtest.PreMigrationSchema),
		chunk("a.txt#0", `{"source":"a.txt"}`),
		chunk("a.txt#1", `{"source":"a.txt"}`),
		chunk("b.txt#0", `{"source":"b.txt"}`),
		chunk("orphan#0", `{}`),
	)...)
	if err := migrate(ctx, conn, migrationsUpTo(t, 2), Params{EmbeddingDim: 3}); err != nil {
		t.Fatal(err)
	}
	dbtest.Exec(t, dsn, chunk("img.png#0", `{"source":"img.png","type":"image"}`))

	if err := Migrate(ctx, conn, Params{EmbeddingDim: 3}); err != nil {
		t.Fatal(err)
	}
	rows, err := conn.Query(ctx, `
		SELECT d.id, coalesce(s.name, '')
		FROM documents d LEFT JOIN sources s ON s.id = d.source_id
		ORDER BY d.id`)
	if err != nil {
		t.Fatal(err)
	}
	got := map[string]string{}
	for rows.Next() {
		var id, source string
		if err := rows.Scan(&id, &source); err != nil {
			t.Fatal(err)
		}
		got[id] = source
	}
	if err := rows.Err(); err != nil {
		t.Fatal(err)
	}
	want := map[string]string{"a.txt#0": "a.txt", "a.txt#1": "a.txt", "b.txt#0": "b.txt", "orphan#0": "", "img.png#0": ""}
	if !maps.Equal(got, want) {
		t.Fatalf("chunk → linked source = %v, want %v", got, want)
	}
}

// Search must be exact, so an upgrade removes the HNSW index that older
// versions created, and keeps the chunks.
func TestMigrationDropsApproximateIndex(t *testing.T) {
	dsn := dbtest.Fresh(t)
	conn := connect(t, dsn)
	ctx := context.Background()
	dbtest.Exec(t, dsn, append(slices.Clone(dbtest.PreMigrationSchema),
		`INSERT INTO documents (id, content, metadata, embedding) VALUES ('a.txt#0', 'c', '{"source":"a.txt"}', '[1,2,3]')`)...)

	if err := Migrate(ctx, conn, Params{EmbeddingDim: 3}); err != nil {
		t.Fatal(err)
	}
	rows, err := conn.Query(ctx, `
		SELECT c.relname::text FROM pg_index i
		JOIN pg_class c ON c.oid = i.indexrelid
		JOIN pg_am a ON a.oid = c.relam
		WHERE i.indrelid = 'documents'::regclass AND a.amname IN ('hnsw', 'ivfflat')`)
	if err != nil {
		t.Fatal(err)
	}
	approximate, err := pgx.CollectRows(rows, pgx.RowTo[string])
	if err != nil {
		t.Fatal(err)
	}
	if len(approximate) != 0 {
		t.Errorf("approximate indexes on documents after the upgrade: %v, want none", approximate)
	}
	var chunks int
	if err := conn.QueryRow(ctx, `SELECT count(*) FROM documents`).Scan(&chunks); err != nil {
		t.Fatal(err)
	}
	if chunks != 1 {
		t.Errorf("%d chunks after the upgrade, want 1", chunks)
	}
}
