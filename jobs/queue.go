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

	"github.com/Hakim-CS/go-docs-rag/vector"
	"github.com/Hakim-CS/go-docs-rag/vector/pgvector"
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
//
// name must not contain "@", which marks a pushed package's name (see
// EnqueuePackage): a file can never replace a package's docs.
func (q *Queue) Enqueue(ctx context.Context, name, text string) (Enqueued, error) {
	if strings.Contains(name, "@") {
		return Enqueued{}, fmt.Errorf("%w: name must not contain '@' (kept for pushed packages)", ErrInvalid)
	}
	return q.enqueueSource(ctx, name, Package{}, text)
}

func (q *Queue) enqueueSource(ctx context.Context, name string, p Package, text string) (Enqueued, error) {
	if err := validate(name, text); err != nil {
		return Enqueued{}, err
	}
	var e Enqueued
	err := pgx.BeginFunc(ctx, q.pool, func(tx pgx.Tx) error {
		var err error
		e, err = q.enqueue(ctx, tx, name, p, text)
		return err
	})
	if err != nil {
		return Enqueued{}, fmt.Errorf("enqueue: %w", err)
	}
	return e, nil
}

func (q *Queue) enqueue(ctx context.Context, tx pgx.Tx, name string, p Package, text string) (Enqueued, error) {
	// A new name needs a row before it can be locked. With DO NOTHING,
	// concurrent first uploads wait on the unique index instead of failing.
	if _, err := tx.Exec(ctx, `
		INSERT INTO sources (name, module_path, module_version, package_path, status)
		VALUES ($1, $2, $3, $4, 'queued')
		ON CONFLICT (name) DO NOTHING`, name, p.Module, p.Version, p.Path); err != nil {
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

// MaxAttempts is how often a job is tried before it and its source are
// marked failed. A lease that runs out counts as an attempt, so a text
// that crashes its worker every time cannot loop forever.
const MaxAttempts = 5

const (
	firstBackoff = 10 * time.Second
	maxBackoff   = 10 * time.Minute
	// maxErrorBytes caps a stored error: an embedding endpoint can answer
	// with a whole HTML page.
	maxErrorBytes = 1024
)

// ErrLeaseLost means the job is no longer this worker's: its lease ran
// out and another worker took it, or it was failed. The worker must drop
// it without writing anything.
var ErrLeaseLost = errors.New("job lease lost")

// Job is a claimed job and the text it indexes. ContentSHA256 is the
// version the worker embeds; Complete writes only if it is still the
// version wanted. Pkg is empty for files and uploads.
type Job struct {
	ID, SourceID                        int64
	Name, Text, ContentSHA256, WorkerID string
	Pkg                                 Package
	Attempts                            int
}

// backoff is the wait before retry number attempt+1: 10 s, doubling,
// capped at 10 min.
func backoff(attempt int) time.Duration {
	d := firstBackoff
	for i := 1; i < attempt; i++ {
		d *= 2
		if d >= maxBackoff {
			return maxBackoff
		}
	}
	return d
}

// Claim takes the oldest runnable job for workerID and holds it for
// lease: a queued job past its backoff, or a running one whose lease ran
// out. It returns nil, nil when there is nothing to do. SKIP LOCKED lets
// concurrent workers pass over a job another one is taking.
func (q *Queue) Claim(ctx context.Context, workerID string, lease time.Duration) (*Job, error) {
	if err := q.failDeadJobs(ctx); err != nil {
		return nil, fmt.Errorf("claim: %w", err)
	}
	var job *Job
	err := pgx.BeginFunc(ctx, q.pool, func(tx pgx.Tx) error {
		var j Job
		err := tx.QueryRow(ctx, `
			UPDATE index_jobs
			SET status = 'running', worker_id = $1, lease_until = now() + make_interval(secs => $2),
			    attempts = attempts + 1, updated_at = now()
			WHERE id = (
				SELECT id FROM index_jobs
				WHERE (status = 'queued' AND run_after <= now())
				   OR (status = 'running' AND lease_until < now() AND attempts < $3)
				ORDER BY run_after, id
				LIMIT 1
				FOR UPDATE SKIP LOCKED)
			RETURNING id, source_id, worker_id, attempts`,
			workerID, lease.Seconds(), MaxAttempts).
			Scan(&j.ID, &j.SourceID, &j.WorkerID, &j.Attempts)
		if errors.Is(err, pgx.ErrNoRows) {
			return nil
		}
		if err != nil {
			return err
		}
		// A statement of its own, so it reads the text committed by now,
		// not as of the moment the UPDATE above began. An Enqueue that
		// commits in between then never pairs its new text with this job
		// under the old hash.
		if err := tx.QueryRow(ctx, `
			SELECT name, raw_text, content_sha256, module_path, module_version, package_path
			FROM sources WHERE id = $1`, j.SourceID).
			Scan(&j.Name, &j.Text, &j.ContentSHA256, &j.Pkg.Module, &j.Pkg.Version, &j.Pkg.Path); err != nil {
			return err
		}
		job = &j
		return nil
	})
	if err != nil {
		return nil, fmt.Errorf("claim: %w", err)
	}
	return job, nil
}

// failDeadJobs fails the jobs whose lease ran out on their last attempt.
// Their source is failed too, unless another job for it is still live
// (a newer text, which may yet succeed). SKIP LOCKED on both rows: a
// worker completing the job holds the source row, and waiting for it in
// the opposite order could deadlock.
func (q *Queue) failDeadJobs(ctx context.Context) error {
	msg := fmt.Sprintf("lease expired on attempt %d of %d; the worker may have crashed on this text", MaxAttempts, MaxAttempts)
	_, err := q.pool.Exec(ctx, `
		WITH dead AS (
			SELECT j.id, j.source_id
			FROM index_jobs j JOIN sources s ON s.id = j.source_id
			WHERE j.status = 'running' AND j.lease_until < now() AND j.attempts >= $1
			FOR UPDATE OF j, s SKIP LOCKED
		), failed AS (
			UPDATE index_jobs j
			SET status = 'failed', last_error = $2, lease_until = NULL, updated_at = now()
			FROM dead WHERE j.id = dead.id
			RETURNING j.source_id
		)
		UPDATE sources s
		SET status = 'failed', last_error = $2, updated_at = now()
		FROM failed f
		WHERE s.id = f.source_id
		  AND NOT EXISTS (
			SELECT 1 FROM index_jobs o
			WHERE o.source_id = s.id AND o.status IN ('queued', 'running')
			  AND o.id NOT IN (SELECT id FROM dead))`,
		MaxAttempts, msg)
	return err
}

// Extend renews the lease of a job the worker still holds.
func (q *Queue) Extend(ctx context.Context, job *Job, lease time.Duration) error {
	tag, err := q.pool.Exec(ctx, `
		UPDATE index_jobs SET lease_until = now() + make_interval(secs => $3), updated_at = now()
		WHERE id = $1 AND worker_id = $2 AND status = 'running'`,
		job.ID, job.WorkerID, lease.Seconds())
	if err != nil {
		return fmt.Errorf("extend job %d: %w", job.ID, err)
	}
	if tag.RowsAffected() == 0 {
		return ErrLeaseLost
	}
	return nil
}

// Complete writes the job's chunks and marks the source indexed, in one
// transaction with the source row locked. It writes nothing and returns
// false when a newer text was enqueued since the claim (the job becomes
// superseded; the newer text's job does the work), and ErrLeaseLost when
// the job is no longer this worker's. The lock and the hash check keep a
// stale text out, even from a worker whose lease ran out mid-embed.
func (q *Queue) Complete(ctx context.Context, job *Job, docs []vector.Document) (bool, error) {
	var written bool
	err := pgx.BeginFunc(ctx, q.pool, func(tx pgx.Tx) error {
		var wanted string
		if err := tx.QueryRow(ctx, `
			SELECT content_sha256 FROM sources WHERE id = $1 FOR UPDATE`, job.SourceID).
			Scan(&wanted); err != nil {
			return err
		}
		status := "done"
		if wanted != job.ContentSHA256 {
			status = "superseded"
		}
		if err := finishJob(ctx, tx, job, status, ""); err != nil {
			return err
		}
		if status == "superseded" {
			return nil
		}
		if err := pgvector.ReplaceSourceTx(ctx, tx, job.Name, docs); err != nil {
			return err
		}
		scheme := q.scheme
		if len(docs) > 0 {
			scheme = docs[0].Metadata["embed_scheme"]
		}
		if _, err := tx.Exec(ctx, `
			UPDATE sources
			SET status = 'indexed', embed_scheme = $2, chunks = $3, last_error = '',
			    indexed_at = now(), updated_at = now()
			WHERE id = $1`, job.SourceID, scheme, len(docs)); err != nil {
			return err
		}
		written = true
		return nil
	})
	if errors.Is(err, ErrLeaseLost) {
		return false, err
	}
	if err != nil {
		return false, fmt.Errorf("complete job %d: %w", job.ID, err)
	}
	return written, nil
}

// finishJob moves a running job the worker still holds to status.
func finishJob(ctx context.Context, tx pgx.Tx, job *Job, status, lastError string) error {
	tag, err := tx.Exec(ctx, `
		UPDATE index_jobs SET status = $3, last_error = $4, lease_until = NULL, updated_at = now()
		WHERE id = $1 AND worker_id = $2 AND status = 'running'`,
		job.ID, job.WorkerID, status, lastError)
	if err != nil {
		return err
	}
	if tag.RowsAffected() == 0 {
		return ErrLeaseLost
	}
	return nil
}

// Fail records cause and queues the job again after a backoff. If a newer
// text is already queued, retrying the old one is pointless: the job is
// superseded. On the last attempt the job fails, and so does the source,
// unless another job for it is still live.
func (q *Queue) Fail(ctx context.Context, job *Job, cause error) error {
	msg := errorText(cause)
	err := pgx.BeginFunc(ctx, q.pool, func(tx pgx.Tx) error {
		// The source row first, in the same order as Enqueue and Complete.
		// Enqueue adds a queued job only under this lock, so the check
		// below holds until commit.
		if _, err := tx.Exec(ctx, `SELECT 1 FROM sources WHERE id = $1 FOR UPDATE`, job.SourceID); err != nil {
			return err
		}
		var newer bool
		if err := tx.QueryRow(ctx, `
			SELECT EXISTS (SELECT 1 FROM index_jobs WHERE source_id = $1 AND status = 'queued')`,
			job.SourceID).Scan(&newer); err != nil {
			return err
		}

		switch {
		case job.Attempts >= MaxAttempts:
			if err := finishJob(ctx, tx, job, "failed", msg); err != nil {
				return err
			}
			_, err := tx.Exec(ctx, `
				UPDATE sources SET status = 'failed', last_error = $2, updated_at = now()
				WHERE id = $1 AND NOT EXISTS (
					SELECT 1 FROM index_jobs
					WHERE source_id = $1 AND id <> $3 AND status IN ('queued', 'running'))`,
				job.SourceID, msg, job.ID)
			return err
		case newer:
			return finishJob(ctx, tx, job, "superseded", msg)
		default:
			tag, err := tx.Exec(ctx, `
				UPDATE index_jobs
				SET status = 'queued', last_error = $3, lease_until = NULL,
				    run_after = now() + make_interval(secs => $4), updated_at = now()
				WHERE id = $1 AND worker_id = $2 AND status = 'running'`,
				job.ID, job.WorkerID, msg, backoff(job.Attempts).Seconds())
			if err != nil {
				return err
			}
			if tag.RowsAffected() == 0 {
				return ErrLeaseLost
			}
			return nil
		}
	})
	if errors.Is(err, ErrLeaseLost) {
		return err
	}
	if err != nil {
		return fmt.Errorf("fail job %d: %w", job.ID, err)
	}
	return nil
}

// errorText makes cause storable: no NUL, valid UTF-8 (Postgres rejects
// both), at most maxErrorBytes, cut on a rune boundary.
func errorText(cause error) string {
	s := strings.ReplaceAll(cause.Error(), "\x00", "")
	s = strings.ToValidUTF8(s, "�")
	if len(s) > maxErrorBytes {
		n := maxErrorBytes
		for n > 0 && !utf8.RuneStart(s[n]) {
			n--
		}
		s = s[:n]
	}
	return s
}
