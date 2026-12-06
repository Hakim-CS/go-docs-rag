package db

import (
	"bytes"
	"context"
	"embed"
	"errors"
	"fmt"
	"io/fs"
	"path"
	"regexp"
	"slices"
	"strconv"
	"text/template"

	"github.com/jackc/pgx/v5"
)

//go:embed migrations/*.sql
var embedded embed.FS

// Params are the values migration files are rendered with.
type Params struct {
	// EmbeddingDim is fixed into the vector column type when the documents
	// table is created.
	EmbeddingDim int
}

type migration struct {
	version int
	name    string // file name, recorded with the version
	sql     string // rendered
}

var fileName = regexp.MustCompile(`^(\d{4})_[a-z0-9_]+\.sql$`)

// One key for every process migrating this database. Advisory locks are
// per database, so other databases on the server are not blocked.
const lockKey = `hashtextextended('go-docs-rag:migrate', 0)`

// Migrate brings conn's database up to the newest embedded migration, then
// checks that the documents table has the configured embedding dimension.
// It is safe to run from several replicas at once.
func Migrate(ctx context.Context, conn *pgx.Conn, p Params) error {
	sub, err := fs.Sub(embedded, "migrations")
	if err != nil {
		return err
	}
	if err := migrate(ctx, conn, sub, p); err != nil {
		return err
	}
	return checkEmbeddingDim(ctx, conn, p.EmbeddingDim)
}

func migrate(ctx context.Context, conn *pgx.Conn, fsys fs.FS, p Params) error {
	migs, err := load(fsys, p)
	if err != nil {
		return err
	}

	// Replicas that start together take turns. The lock belongs to the
	// session, so closing conn releases it too: a failed unlock (a broken
	// connection) needs no handling.
	if _, err := conn.Exec(ctx, `SELECT pg_advisory_lock(`+lockKey+`)`); err != nil {
		return fmt.Errorf("take migration lock: %w", err)
	}
	defer func() {
		_, _ = conn.Exec(context.WithoutCancel(ctx), `SELECT pg_advisory_unlock(`+lockKey+`)`)
	}()

	// Created under the lock: two concurrent CREATE TABLE IF NOT EXISTS can
	// both find no table and then collide in the system catalog.
	if _, err := conn.Exec(ctx, `CREATE TABLE IF NOT EXISTS schema_migrations (
		version    integer PRIMARY KEY,
		name       text NOT NULL,
		applied_at timestamptz NOT NULL DEFAULT now())`); err != nil {
		return fmt.Errorf("create schema_migrations: %w", err)
	}
	var current int
	if err := conn.QueryRow(ctx, `SELECT coalesce(max(version), 0) FROM schema_migrations`).Scan(&current); err != nil {
		return fmt.Errorf("read schema version: %w", err)
	}
	if current > len(migs) {
		return fmt.Errorf("database schema is at version %d, newer than this binary's %d: run a newer release", current, len(migs))
	}
	for _, m := range migs[current:] {
		if err := apply(ctx, conn, m); err != nil {
			return err
		}
	}
	return nil
}

// apply runs one migration and records it in the same transaction, so a
// failure leaves neither half of it behind (Postgres DDL is transactional).
func apply(ctx context.Context, conn *pgx.Conn, m migration) error {
	tx, err := conn.Begin(ctx)
	if err != nil {
		return err
	}
	defer tx.Rollback(ctx)
	// No arguments, so pgx uses the simple protocol, which allows several
	// statements in one call.
	if _, err := tx.Exec(ctx, m.sql); err != nil {
		return fmt.Errorf("migration %s: %w", m.name, err)
	}
	if _, err := tx.Exec(ctx, `INSERT INTO schema_migrations (version, name) VALUES ($1, $2)`, m.version, m.name); err != nil {
		return fmt.Errorf("record migration %s: %w", m.name, err)
	}
	if err := tx.Commit(ctx); err != nil {
		return fmt.Errorf("migration %s: %w", m.name, err)
	}
	return nil
}

// load reads and renders every migration in fsys, before anything touches
// the database: a misnumbered file or a template error stops the start.
func load(fsys fs.FS, p Params) ([]migration, error) {
	names, err := fs.Glob(fsys, "*.sql")
	if err != nil {
		return nil, err
	}
	var migs []migration
	for _, name := range names {
		match := fileName.FindStringSubmatch(path.Base(name))
		if match == nil {
			return nil, fmt.Errorf("migration %s: name must look like 0001_name.sql", name)
		}
		version, _ := strconv.Atoi(match[1])
		raw, err := fs.ReadFile(fsys, name)
		if err != nil {
			return nil, err
		}
		tmpl, err := template.New(name).Option("missingkey=error").Parse(string(raw))
		if err != nil {
			return nil, fmt.Errorf("migration %s: %w", name, err)
		}
		var sql bytes.Buffer
		if err := tmpl.Execute(&sql, p); err != nil {
			return nil, fmt.Errorf("migration %s: %w", name, err)
		}
		migs = append(migs, migration{version: version, name: name, sql: sql.String()})
	}
	if len(migs) == 0 {
		return nil, errors.New("no migrations found")
	}
	slices.SortFunc(migs, func(a, b migration) int { return a.version - b.version })
	for i, m := range migs {
		if m.version != i+1 {
			return nil, fmt.Errorf("migration %s: expected version %04d (versions run 1..N without gaps or duplicates)", m.name, i+1)
		}
	}
	return migs, nil
}

// checkEmbeddingDim fails fast when EMBEDDING_DIM no longer matches the
// column the table was created with; otherwise the first insert or query
// would fail much later, with a less helpful error.
func checkEmbeddingDim(ctx context.Context, conn *pgx.Conn, dim int) error {
	var got string
	err := conn.QueryRow(ctx, `
		SELECT format_type(atttypid, atttypmod) FROM pg_attribute
		WHERE attrelid = 'documents'::regclass AND attname = 'embedding'`).Scan(&got)
	if err != nil {
		return fmt.Errorf("read embedding column type: %w", err)
	}
	if want := fmt.Sprintf("vector(%d)", dim); got != want {
		return fmt.Errorf("documents.embedding is %s but EMBEDDING_DIM is %d: use the embedding model the index was built with, or a new database", got, dim)
	}
	return nil
}
