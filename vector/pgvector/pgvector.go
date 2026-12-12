// Package pgvector implements vector.Store on Postgres with the
// pgvector extension: one documents table, an HNSW cosine index, and
// JSONB metadata. The schema comes from the db package's migrations;
// the embedding dimension is baked into the column type, so changing
// models means a new database.
package pgvector

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"github.com/Hakim-CS/go-docs-rag/vector"
	"slices"
	"strings"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgxpool"
	"github.com/pgvector/pgvector-go"
)

type Store struct {
	pool *pgxpool.Pool
}

// New returns a store on pool, which db.Open has migrated and configured.
// The store does not own the pool: whoever opened it closes it.
func New(pool *pgxpool.Pool) *Store {
	return &Store{pool: pool}
}

// ReplaceSource deletes the source's old chunks and inserts docs in one
// transaction, so a failed insert leaves the previous version intact.
func (s *Store) ReplaceSource(ctx context.Context, source string, docs []vector.Document) error {
	return pgx.BeginFunc(ctx, s.pool, func(tx pgx.Tx) error {
		return ReplaceSourceTx(ctx, tx, source, docs)
	})
}

// ReplaceSourceTx is ReplaceSource inside the caller's transaction. The
// job queue uses it to write chunks and mark the job done atomically,
// under the lock that keeps a stale text from being written.
func ReplaceSourceTx(ctx context.Context, tx pgx.Tx, source string, docs []vector.Document) error {
	if source == "" {
		return errors.New("pgvector: source is required")
	}
	if _, err := tx.Exec(ctx, `DELETE FROM documents WHERE metadata->>'source' = $1`, source); err != nil {
		return fmt.Errorf("delete %s: %w", source, err)
	}

	const insert = `
		INSERT INTO documents (id, content, metadata, embedding)
		VALUES ($1, $2, $3, $4)
		ON CONFLICT (id) DO UPDATE SET
			content = EXCLUDED.content,
			metadata = EXCLUDED.metadata,
			embedding = EXCLUDED.embedding`

	batch := &pgx.Batch{}
	for _, d := range docs {
		meta, err := json.Marshal(d.Metadata)
		if err != nil {
			return fmt.Errorf("metadata for %s: %w", d.ID, err)
		}
		if d.Metadata == nil {
			meta = []byte("{}")
		}
		batch.Queue(insert, d.ID, d.Content, meta, pgvector.NewVector(d.Embedding))
	}
	if err := tx.SendBatch(ctx, batch).Close(); err != nil {
		return fmt.Errorf("insert %s: %w", source, err)
	}
	return nil
}

// Query returns the topK rows by cosine similarity (1 - cosine distance).
// ORDER BY uses the same <=> operator the HNSW index was built for, so
// the planner can use the index.
func (s *Store) Query(ctx context.Context, embedding []float32, topK int) ([]vector.Result, error) {
	if topK <= 0 {
		return nil, nil
	}
	return topByCosine(ctx, s.pool, embedding, topK)
}

// QueryExact is Query without the HNSW index: a sequential scan, which
// cannot miss a neighbour. Eval-only: it checks that retrieval does not
// depend on how the index was built.
func (s *Store) QueryExact(ctx context.Context, embedding []float32, topK int) ([]vector.Result, error) {
	if topK <= 0 {
		return nil, nil
	}
	tx, err := s.pool.Begin(ctx)
	if err != nil {
		return nil, err
	}
	defer tx.Rollback(ctx)
	if _, err := tx.Exec(ctx, "SET LOCAL enable_indexscan = off"); err != nil {
		return nil, err
	}
	return topByCosine(ctx, tx, embedding, topK)
}

// querier is what a pool and a transaction have in common.
type querier interface {
	Query(ctx context.Context, sql string, args ...any) (pgx.Rows, error)
}

func topByCosine(ctx context.Context, q querier, embedding []float32, topK int) ([]vector.Result, error) {
	rows, err := q.Query(ctx, `
		SELECT id, content, metadata, embedding <=> $1 AS distance
		FROM documents
		ORDER BY embedding <=> $1
		LIMIT $2`, pgvector.NewVector(embedding), topK)
	if err != nil {
		return nil, err
	}
	defer rows.Close()

	var results []vector.Result
	for rows.Next() {
		var (
			r        vector.Result
			metaRaw  []byte
			distance float64
		)
		if err := rows.Scan(&r.ID, &r.Content, &metaRaw, &distance); err != nil {
			return nil, err
		}
		if err := json.Unmarshal(metaRaw, &r.Metadata); err != nil {
			return nil, fmt.Errorf("metadata for %s: %w", r.ID, err)
		}
		r.Score = float32(1 - distance)
		results = append(results, r)
	}
	return results, rows.Err()
}

// SourceVersions groups rows by source, scheme and hash. ReplaceSource
// writes a source's chunks together, so more than one group per source
// only comes from rows written outside it; such a source is left out.
func (s *Store) SourceVersions(ctx context.Context) (map[string]vector.SourceVersion, error) {
	rows, err := s.pool.Query(ctx, `
		SELECT metadata->>'source',
		       coalesce(metadata->>'embed_scheme', ''),
		       coalesce(metadata->>'content_sha256', '')
		FROM documents
		WHERE metadata->>'source' IS NOT NULL
		GROUP BY 1, 2, 3`)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	versions := map[string]vector.SourceVersion{}
	mixed := map[string]bool{}
	for rows.Next() {
		var src string
		var v vector.SourceVersion
		if err := rows.Scan(&src, &v.EmbedScheme, &v.ContentSHA256); err != nil {
			return nil, err
		}
		if _, seen := versions[src]; seen {
			mixed[src] = true
		}
		versions[src] = v
	}
	for src := range mixed {
		delete(versions, src)
	}
	return versions, rows.Err()
}

// CheckScheme reports an error when stored chunks were embedded with a
// scheme other than want. Mixing schemes doesn't fail loudly: queries
// still return results, just worse ones.
func (s *Store) CheckScheme(ctx context.Context, want string) error {
	counts, err := s.embedSchemes(ctx)
	if err != nil {
		return err
	}
	return schemeErr(counts, want)
}

// embedSchemes counts rows by embed_scheme; rows without one count as "".
func (s *Store) embedSchemes(ctx context.Context) (map[string]int, error) {
	rows, err := s.pool.Query(ctx, `
		SELECT coalesce(metadata->>'embed_scheme', ''), count(*)
		FROM documents GROUP BY 1`)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	counts := map[string]int{}
	for rows.Next() {
		var scheme string
		var n int
		if err := rows.Scan(&scheme, &n); err != nil {
			return nil, err
		}
		counts[scheme] = n
	}
	return counts, rows.Err()
}

func schemeErr(counts map[string]int, want string) error {
	var other []string
	for scheme, n := range counts {
		if scheme != want {
			other = append(other, fmt.Sprintf("%d chunks as %q", n, scheme))
		}
	}
	if len(other) == 0 {
		return nil
	}
	slices.Sort(other)
	return fmt.Errorf("index has %s, but this run embeds as %q; re-ingest the documents", strings.Join(other, ", "), want)
}

// Reset deletes every row. Used by the eval harness, which owns its
// database; never called by the app.
func (s *Store) Reset(ctx context.Context) error {
	_, err := s.pool.Exec(ctx, `TRUNCATE documents`)
	return err
}

// Ping acquires a pooled connection and round-trips to the server.
func (s *Store) Ping(ctx context.Context) error {
	return s.pool.Ping(ctx)
}
