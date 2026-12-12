package jobs

import (
	"context"
	"errors"
	"fmt"
	"slices"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/Hakim-CS/go-docs-rag/db"
	"github.com/Hakim-CS/go-docs-rag/db/dbtest"
	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgxpool"
)

const scheme = "model-a"

func openPool(t *testing.T, dsn string) *pgxpool.Pool {
	t.Helper()
	pool, err := db.Open(context.Background(), dsn, 3)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(pool.Close)
	return pool
}

// newQueue returns a queue on a fresh, migrated database.
func newQueue(t *testing.T) (*Queue, *pgxpool.Pool) {
	t.Helper()
	pool := openPool(t, dbtest.Fresh(t))
	return NewQueue(pool, scheme), pool
}

func exec(t *testing.T, pool *pgxpool.Pool, sql string, args ...any) {
	t.Helper()
	if _, err := pool.Exec(context.Background(), sql, args...); err != nil {
		t.Fatalf("%s: %v", sql, err)
	}
}

func enqueue(t *testing.T, q *Queue, name, text string) Enqueued {
	t.Helper()
	e, err := q.Enqueue(context.Background(), name, text)
	if err != nil {
		t.Fatalf("Enqueue(%q): %v", name, err)
	}
	return e
}

type jobRow struct {
	ID        int64
	Status    string
	Attempts  int
	LastError string
	RunAfter  time.Time
}

func jobsOf(t *testing.T, pool *pgxpool.Pool, sourceID int64) []jobRow {
	t.Helper()
	rows, err := pool.Query(context.Background(), `
		SELECT id, status, attempts, last_error, run_after FROM index_jobs
		WHERE source_id = $1 ORDER BY id`, sourceID)
	if err != nil {
		t.Fatal(err)
	}
	out, err := pgx.CollectRows(rows, pgx.RowToStructByPos[jobRow])
	if err != nil {
		t.Fatal(err)
	}
	return out
}

type sourceRow struct {
	Status, RawText, Hash, LastError string
}

func sourceOf(t *testing.T, pool *pgxpool.Pool, name string) sourceRow {
	t.Helper()
	var s sourceRow
	err := pool.QueryRow(context.Background(), `
		SELECT status, raw_text, content_sha256, last_error FROM sources WHERE name = $1`, name).
		Scan(&s.Status, &s.RawText, &s.Hash, &s.LastError)
	if err != nil {
		t.Fatalf("source %q: %v", name, err)
	}
	return s
}

// markIndexed does what a finished worker will do (Task 5).
func markIndexed(t *testing.T, pool *pgxpool.Pool, e Enqueued, embedScheme string) {
	t.Helper()
	exec(t, pool, `UPDATE index_jobs SET status = 'done' WHERE id = $1`, e.JobID)
	exec(t, pool, `UPDATE sources SET status = 'indexed', embed_scheme = $2, indexed_at = now() WHERE id = $1`,
		e.SourceID, embedScheme)
}

// The chunk metadata (ingest) and the queue must agree on the hash, or
// the unchanged rule never fires.
func TestContentHashIsHexSHA256(t *testing.T) {
	// sha256("hello")
	const want = "2cf24dba5fb0a30e26e83b2ac5b9e29e1b161e5c1fa7425e73043362938b9824"
	if got := ContentHash("hello"); got != want {
		t.Fatalf("ContentHash = %s, want %s", got, want)
	}
}

func TestEnqueueNewSourceQueuesJob(t *testing.T) {
	q, pool := newQueue(t)
	e := enqueue(t, q, "sync.txt", "package sync")
	if e.SourceID == 0 || e.JobID == 0 || e.Unchanged {
		t.Fatalf("Enqueued = %+v, want a source, a job, not unchanged", e)
	}
	src := sourceOf(t, pool, "sync.txt")
	if src.Status != "queued" || src.RawText != "package sync" || src.Hash != ContentHash("package sync") {
		t.Errorf("source = %+v", src)
	}
	jobs := jobsOf(t, pool, e.SourceID)
	if len(jobs) != 1 || jobs[0].ID != e.JobID || jobs[0].Status != "queued" || jobs[0].Attempts != 0 {
		t.Errorf("jobs = %+v, want one queued job %d", jobs, e.JobID)
	}
}

// The next start must re-embed nothing that is already indexed, both for
// a source a worker indexed and for one the upgrade backfilled.
func TestEnqueueUnchangedTextQueuesNothing(t *testing.T) {
	t.Run("indexed by a worker", func(t *testing.T) {
		q, pool := newQueue(t)
		first := enqueue(t, q, "sync.txt", "package sync")
		markIndexed(t, pool, first, scheme)

		e := enqueue(t, q, "sync.txt", "package sync")
		if !e.Unchanged || e.JobID != 0 || e.SourceID != first.SourceID {
			t.Fatalf("Enqueued = %+v, want unchanged source %d and no job", e, first.SourceID)
		}
		if jobs := jobsOf(t, pool, e.SourceID); len(jobs) != 1 {
			t.Errorf("jobs = %+v, want only the first one", jobs)
		}
	})

	t.Run("backfilled by the upgrade", func(t *testing.T) {
		dsn := dbtest.Fresh(t)
		meta := fmt.Sprintf(`{"source":"sync.txt","embed_scheme":%q,"content_sha256":%q}`, scheme, ContentHash("package sync"))
		dbtest.Exec(t, dsn, dbtest.PreMigrationSchema...)
		dbtest.Exec(t, dsn, `INSERT INTO documents (id, content, metadata, embedding)
			VALUES ('sync.txt#0', 'package sync', '`+meta+`', '[1,2,3]')`)
		pool := openPool(t, dsn)
		q := NewQueue(pool, scheme)

		e := enqueue(t, q, "sync.txt", "package sync")
		if !e.Unchanged || e.JobID != 0 {
			t.Fatalf("Enqueued = %+v, want unchanged", e)
		}
		if jobs := jobsOf(t, pool, e.SourceID); len(jobs) != 0 {
			t.Errorf("jobs = %+v, want none", jobs)
		}
		// The upgrade had no text to store; the first enqueue of the same
		// text fills it in, so a later model change can re-index from it.
		if src := sourceOf(t, pool, "sync.txt"); src.RawText != "package sync" || src.Status != "indexed" {
			t.Errorf("source = %+v, want indexed with its raw text stored", src)
		}
	})
}

// Uploading the same text again while it waits or runs adds no work.
func TestEnqueueSameTextWhilePendingReturnsPendingJob(t *testing.T) {
	for _, status := range []string{"queued", "running"} {
		t.Run(status, func(t *testing.T) {
			q, pool := newQueue(t)
			first := enqueue(t, q, "sync.txt", "package sync")
			exec(t, pool, `UPDATE index_jobs SET status = $2 WHERE id = $1`, first.JobID, status)

			e := enqueue(t, q, "sync.txt", "package sync")
			if e.JobID != first.JobID || e.Unchanged {
				t.Fatalf("Enqueued = %+v, want the pending job %d", e, first.JobID)
			}
			jobs := jobsOf(t, pool, first.SourceID)
			if len(jobs) != 1 || jobs[0].Status != status {
				t.Errorf("jobs = %+v, want one %s job", jobs, status)
			}
		})
	}
}

// A queued job reads the source's newest text when it is claimed, so new
// text reuses it, and the retry state of the old text is reset.
func TestEnqueueNewTextWhileQueuedKeepsOneQueuedJob(t *testing.T) {
	q, pool := newQueue(t)
	first := enqueue(t, q, "sync.txt", "v1")
	exec(t, pool, `UPDATE index_jobs SET attempts = 2, last_error = 'embed: timeout',
		run_after = now() + interval '1 hour' WHERE id = $1`, first.JobID)

	e := enqueue(t, q, "sync.txt", "v2")
	if e.JobID != first.JobID {
		t.Fatalf("job = %d, want the queued job %d reused", e.JobID, first.JobID)
	}
	jobs := jobsOf(t, pool, e.SourceID)
	if len(jobs) != 1 || jobs[0].Attempts != 0 || jobs[0].LastError != "" || jobs[0].RunAfter.After(time.Now()) {
		t.Errorf("jobs = %+v, want one job, attempts 0, no error, runnable now", jobs)
	}
	if src := sourceOf(t, pool, "sync.txt"); src.RawText != "v2" || src.Hash != ContentHash("v2") {
		t.Errorf("source = %+v, want v2", src)
	}
}

// A running job embeds the text it read at claim time; newer text needs
// a job of its own.
func TestEnqueueNewTextWhileRunningQueuesSecondJob(t *testing.T) {
	q, pool := newQueue(t)
	first := enqueue(t, q, "sync.txt", "v1")
	exec(t, pool, `UPDATE index_jobs SET status = 'running' WHERE id = $1`, first.JobID)

	e := enqueue(t, q, "sync.txt", "v2")
	if e.JobID == first.JobID || e.JobID == 0 {
		t.Fatalf("job = %d, want a new job next to running %d", e.JobID, first.JobID)
	}
	var statuses []string
	for _, j := range jobsOf(t, pool, e.SourceID) {
		statuses = append(statuses, j.Status)
	}
	if !slices.Equal(statuses, []string{"running", "queued"}) {
		t.Errorf("job statuses = %v, want [running queued]", statuses)
	}
}

// Chunks embedded by another model must be re-embedded, even for the
// same text.
func TestEnqueueAfterSchemeChangeQueuesJob(t *testing.T) {
	q, pool := newQueue(t)
	first := enqueue(t, q, "sync.txt", "package sync")
	markIndexed(t, pool, first, "model-old")

	e := enqueue(t, q, "sync.txt", "package sync")
	if e.Unchanged || e.JobID == 0 || e.JobID == first.JobID {
		t.Fatalf("Enqueued = %+v, want a new job", e)
	}
}

// Sending the same text after a failure is how a user retries it.
func TestEnqueueRetriesFailedSource(t *testing.T) {
	q, pool := newQueue(t)
	first := enqueue(t, q, "sync.txt", "package sync")
	exec(t, pool, `UPDATE index_jobs SET status = 'failed', last_error = 'embed: refused' WHERE id = $1`, first.JobID)
	exec(t, pool, `UPDATE sources SET status = 'failed', last_error = 'embed: refused' WHERE id = $1`, first.SourceID)

	e := enqueue(t, q, "sync.txt", "package sync")
	if e.Unchanged || e.JobID == 0 || e.JobID == first.JobID {
		t.Fatalf("Enqueued = %+v, want a new job", e)
	}
	if src := sourceOf(t, pool, "sync.txt"); src.Status != "queued" || src.LastError != "" {
		t.Errorf("source = %+v, want queued with the error cleared", src)
	}
}

func TestEnqueueRejectsBadInput(t *testing.T) {
	q, pool := newQueue(t)
	cases := []struct{ name, text string }{
		{"", "text"},
		{strings.Repeat("a", 513), "text"},
		{"bad\xffname", "text"},
		{"nul\x00name", "text"},
		{"empty.txt", ""},
		{"blank.txt", " \n\t"},
		{"badtext.txt", "caf\xe9"},
		{"nultext.txt", "a\x00b"},
	}
	for _, c := range cases {
		if _, err := q.Enqueue(context.Background(), c.name, c.text); !errors.Is(err, ErrInvalid) {
			t.Errorf("Enqueue(%q, %q) = %v, want ErrInvalid", c.name, c.text, err)
		}
	}
	var n int
	if err := pool.QueryRow(context.Background(), `SELECT count(*) FROM sources`).Scan(&n); err != nil {
		t.Fatal(err)
	}
	if n != 0 {
		t.Errorf("sources = %d rows after bad input, want 0", n)
	}
	if _, err := q.Enqueue(context.Background(), strings.Repeat("a", 512), "text"); err != nil {
		t.Errorf("512-byte name rejected: %v", err)
	}
}

// Many uploads of one new name at once: one source row, one queued job,
// and the stored hash belongs to the stored text.
func TestConcurrentEnqueueKeepsOneQueuedJob(t *testing.T) {
	q, pool := newQueue(t)
	const n = 8
	var wg sync.WaitGroup
	errs := make([]error, n)
	for i := range n {
		wg.Go(func() {
			_, errs[i] = q.Enqueue(context.Background(), "sync.txt", fmt.Sprintf("v%d", i))
		})
	}
	wg.Wait()
	for i, err := range errs {
		if err != nil {
			t.Fatalf("Enqueue %d: %v", i, err)
		}
	}
	var sources, queued int
	err := pool.QueryRow(context.Background(), `
		SELECT (SELECT count(*) FROM sources), (SELECT count(*) FROM index_jobs WHERE status = 'queued')`).
		Scan(&sources, &queued)
	if err != nil {
		t.Fatal(err)
	}
	if sources != 1 || queued != 1 {
		t.Fatalf("sources = %d, queued jobs = %d, want 1 and 1", sources, queued)
	}
	if src := sourceOf(t, pool, "sync.txt"); src.Hash != ContentHash(src.RawText) {
		t.Errorf("hash %s doesn't match raw text %q", src.Hash, src.RawText)
	}
}

func TestStatusReportsSourceAndLatestJob(t *testing.T) {
	q, pool := newQueue(t)
	first := enqueue(t, q, "sync.txt", "v1")
	exec(t, pool, `UPDATE index_jobs SET status = 'running' WHERE id = $1`, first.JobID)
	second := enqueue(t, q, "sync.txt", "v2")
	indexedAt := time.Date(2026, 1, 2, 3, 4, 5, 0, time.UTC)
	exec(t, pool, `UPDATE sources SET chunks = 7, last_error = 'boom', indexed_at = $2 WHERE id = $1`,
		first.SourceID, indexedAt)

	st, err := q.Status(context.Background(), "sync.txt")
	if err != nil {
		t.Fatal(err)
	}
	if st.Name != "sync.txt" || st.Status != "queued" || st.LastError != "boom" || st.Chunks != 7 ||
		st.IndexedAt == nil || !st.IndexedAt.Equal(indexedAt) ||
		st.JobID != second.JobID || st.JobStatus != "queued" || st.Attempts != 0 {
		t.Fatalf("Status = %+v, want the source and its latest job %d", st, second.JobID)
	}
}

func TestStatusUnknownSourceIsNotFound(t *testing.T) {
	q, _ := newQueue(t)
	if _, err := q.Status(context.Background(), "nope.txt"); !errors.Is(err, ErrNotFound) {
		t.Fatalf("Status = %v, want ErrNotFound", err)
	}
}

// Enqueue decides on the source row only after taking its lock. Here a
// backfilled source (indexed, text A, no raw text) is locked by another
// enqueue, which then changes it to B and commits. Enqueue(A) must wait
// and see B; if it decided on the old row, it would answer Unchanged and
// then store text A next to the hash of B.
func TestEnqueueDecidesOnTheLockedRow(t *testing.T) {
	ctx := context.Background()
	dsn := dbtest.Fresh(t)
	meta := fmt.Sprintf(`{"source":"sync.txt","embed_scheme":%q,"content_sha256":%q}`, scheme, ContentHash("A"))
	dbtest.Exec(t, dsn, dbtest.PreMigrationSchema...)
	dbtest.Exec(t, dsn, `INSERT INTO documents (id, content, metadata, embedding)
		VALUES ('sync.txt#0', 'A', '`+meta+`', '[1,2,3]')`)
	pool := openPool(t, dsn)
	q := NewQueue(pool, scheme)

	other, err := pool.Begin(ctx)
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = other.Rollback(ctx) }()
	// Only the lock first, as Enqueue takes it: an uncommitted UPDATE
	// would also make Enqueue's INSERT wait, and hide a missing lock.
	if _, err := other.Exec(ctx, `SELECT id FROM sources WHERE name = 'sync.txt' FOR UPDATE`); err != nil {
		t.Fatal(err)
	}

	type result struct {
		e   Enqueued
		err error
	}
	done := make(chan result, 1)
	go func() {
		e, err := q.Enqueue(ctx, "sync.txt", "A")
		done <- result{e, err}
	}()
	// Wait until Enqueue is blocked on the row lock, then write B.
	for deadline := time.Now().Add(5 * time.Second); ; {
		var waiting int
		if err := pool.QueryRow(ctx, `SELECT count(*) FROM pg_stat_activity
			WHERE datname = current_database() AND wait_event_type = 'Lock'`).Scan(&waiting); err != nil {
			t.Fatal(err)
		}
		if waiting > 0 {
			break
		}
		if time.Now().After(deadline) {
			t.Fatal("Enqueue never waited for the row lock")
		}
		time.Sleep(10 * time.Millisecond)
	}
	if _, err := other.Exec(ctx, `UPDATE sources SET raw_text = 'B', content_sha256 = $1, status = 'queued'
		WHERE name = 'sync.txt'`, ContentHash("B")); err != nil {
		t.Fatal(err)
	}
	if err := other.Commit(ctx); err != nil {
		t.Fatal(err)
	}

	r := <-done
	if r.err != nil {
		t.Fatal(r.err)
	}
	if r.e.Unchanged || r.e.JobID == 0 {
		t.Errorf("Enqueued = %+v, want a job: the wanted text was B when Enqueue got the row", r.e)
	}
	if src := sourceOf(t, pool, "sync.txt"); src.Hash != ContentHash(src.RawText) {
		t.Errorf("raw text %q stored with hash %s (hash of A = %s, of B = %s)",
			src.RawText, src.Hash, ContentHash("A"), ContentHash("B"))
	}
}
