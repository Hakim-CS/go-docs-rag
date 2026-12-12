// Package jobs is the index queue. It owns the sources and index_jobs
// tables: Enqueue records the text wanted for a source and queues the
// work in one transaction; workers claim the jobs and write the chunks.
package jobs

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"fmt"
	"strings"
	"time"
	"unicode/utf8"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgxpool"
)

var (
	// ErrNotFound means no source has the name.
	ErrNotFound = errors.New("source not found")
	// ErrInvalid wraps every input error, so callers can answer 400.
	ErrInvalid = errors.New("invalid source")
)

const maxNameBytes = 512

// Queue enqueues indexing work. scheme is the embed scheme of the
// running embedder: chunks stored under another one are re-embedded.
type Queue struct {
	pool   *pgxpool.Pool
	scheme string
}

func NewQueue(pool *pgxpool.Pool, scheme string) *Queue {
	return &Queue{pool: pool, scheme: scheme}
}

// Enqueued is the result of Enqueue. When Unchanged, the source is
// already indexed with this text and scheme, and JobID is 0.
type Enqueued struct {
	SourceID, JobID int64
	Unchanged       bool
}

// SourceStatus is a source and its latest job (JobID 0 if it has none,
// as for a source the upgrade backfilled).
type SourceStatus struct {
	Name, Status, LastError string
	Chunks                  int
	IndexedAt               *time.Time
	JobID                   int64
	JobStatus               string
	Attempts                int
}

// ContentHash is the version of a text: hex SHA-256. The chunks record
// it too (metadata content_sha256), so both sides must use this function.
func ContentHash(text string) string {
	sum := sha256.Sum256([]byte(text))
	return hex.EncodeToString(sum[:])
}

// validate rejects what Postgres would reject later (invalid UTF-8, NUL)
// with a clear error, and text that can never produce a chunk.
func validate(name, text string) error {
	switch {
	case name == "" || len(name) > maxNameBytes:
		return fmt.Errorf("%w: name must be 1 to %d bytes", ErrInvalid, maxNameBytes)
	case !utf8.ValidString(name) || strings.ContainsRune(name, 0):
		return fmt.Errorf("%w: name must be UTF-8 without NUL", ErrInvalid)
	case strings.TrimSpace(text) == "":
		return fmt.Errorf("%w: text is empty", ErrInvalid)
	case !utf8.ValidString(text) || strings.ContainsRune(text, 0):
		return fmt.Errorf("%w: text must be UTF-8 without NUL", ErrInvalid)
	}
	return nil
}

// Enqueue records text as the wanted version of the source name and
// queues a job for it, unless no work is needed:
//
//  1. Same text, already indexed with this scheme: Unchanged, no job.
//  2. Same text, a job queued or running: that job.
//  3. Otherwise the text is stored and a job queued. A queued job is
//     reused (it reads the newest text when it is claimed), with its
//     retry state reset; a running one gets a queued job next to it.
//
// The source row is locked for the whole transaction, so concurrent
// calls for one name take turns.
func (q *Queue) Enqueue(ctx context.Context, name, text string) (Enqueued, error) {
	if err := validate(name, text); err != nil {
		return Enqueued{}, err
	}
	var e Enqueued
	err := pgx.BeginFunc(ctx, q.pool, func(tx pgx.Tx) error {
		var err error
		e, err = q.enqueue(ctx, tx, name, text)
		return err
	})
	if err != nil {
		return Enqueued{}, fmt.Errorf("enqueue: %w", err)
	}
	return e, nil
}

func (q *Queue) enqueue(ctx context.Context, tx pgx.Tx, name, text string) (Enqueued, error) {
	// A new name needs a row before it can be locked. With DO NOTHING,
	// concurrent first uploads wait on the unique index instead of failing.
	if _, err := tx.Exec(ctx, `
		INSERT INTO sources (name, status) VALUES ($1, 'queued')
		ON CONFLICT (name) DO NOTHING`, name); err != nil {
		return Enqueued{}, err
	}
	var (
		id                   int64
		hash, status, scheme string
		noText               bool
	)
	if err := tx.QueryRow(ctx, `
		SELECT id, content_sha256, status, embed_scheme, raw_text = ''
		FROM sources WHERE name = $1 FOR UPDATE`, name).
		Scan(&id, &hash, &status, &scheme, &noText); err != nil {
		return Enqueued{}, err
	}
	want := ContentHash(text)

	if hash == want && status == "indexed" && scheme == q.scheme {
		// A source the upgrade backfilled has no text yet. This is that
		// text (same hash), so keep it for re-indexing under a new model.
		if noText {
			if _, err := tx.Exec(ctx, `
				UPDATE sources SET raw_text = $2, updated_at = now() WHERE id = $1`, id, text); err != nil {
				return Enqueued{}, err
			}
		}
		return Enqueued{SourceID: id, Unchanged: true}, nil
	}

	if hash == want {
		var jobID int64
		err := tx.QueryRow(ctx, `
			SELECT id FROM index_jobs
			WHERE source_id = $1 AND status IN ('queued', 'running')
			ORDER BY id DESC LIMIT 1`, id).Scan(&jobID)
		if err == nil {
			return Enqueued{SourceID: id, JobID: jobID}, nil
		}
		if !errors.Is(err, pgx.ErrNoRows) {
			return Enqueued{}, err
		}
	}

	if _, err := tx.Exec(ctx, `
		UPDATE sources
		SET raw_text = $2, content_sha256 = $3, status = 'queued', last_error = '', updated_at = now()
		WHERE id = $1`, id, text, want); err != nil {
		return Enqueued{}, err
	}
	var jobID int64
	if err := tx.QueryRow(ctx, `
		INSERT INTO index_jobs (source_id) VALUES ($1)
		ON CONFLICT (source_id) WHERE status = 'queued'
		DO UPDATE SET run_after = now(), attempts = 0, last_error = '', updated_at = now()
		RETURNING id`, id).Scan(&jobID); err != nil {
		return Enqueued{}, err
	}
	return Enqueued{SourceID: id, JobID: jobID}, nil
}

// Status reports the source name and its latest job.
func (q *Queue) Status(ctx context.Context, name string) (SourceStatus, error) {
	var st SourceStatus
	err := q.pool.QueryRow(ctx, `
		SELECT s.name, s.status, s.last_error, s.chunks, s.indexed_at,
		       coalesce(j.id, 0), coalesce(j.status, ''), coalesce(j.attempts, 0)
		FROM sources s
		LEFT JOIN LATERAL (
			SELECT id, status, attempts FROM index_jobs
			WHERE source_id = s.id ORDER BY id DESC LIMIT 1
		) j ON true
		WHERE s.name = $1`, name).
		Scan(&st.Name, &st.Status, &st.LastError, &st.Chunks, &st.IndexedAt,
			&st.JobID, &st.JobStatus, &st.Attempts)
	if errors.Is(err, pgx.ErrNoRows) {
		return SourceStatus{}, ErrNotFound
	}
	if err != nil {
		return SourceStatus{}, fmt.Errorf("source status: %w", err)
	}
	return st, nil
}
