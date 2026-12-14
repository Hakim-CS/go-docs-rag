package jobs

import (
	"context"
	"errors"
	"fmt"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/Hakim-CS/go-docs-rag/vector"
	"github.com/Hakim-CS/go-docs-rag/vector/pgvector"
	"github.com/jackc/pgx/v5/pgxpool"
)

const lease = time.Minute

func claim(t *testing.T, q *Queue, workerID string) *Job {
	t.Helper()
	j, err := q.Claim(context.Background(), workerID, lease)
	if err != nil {
		t.Fatalf("Claim(%s): %v", workerID, err)
	}
	return j
}

func mustClaim(t *testing.T, q *Queue, workerID string) *Job {
	t.Helper()
	j := claim(t, q, workerID)
	if j == nil {
		t.Fatalf("Claim(%s) = nil, want a job", workerID)
	}
	return j
}

// expireLeases makes every running job's lease run out.
func expireLeases(t *testing.T, pool *pgxpool.Pool) {
	t.Helper()
	exec(t, pool, `UPDATE index_jobs SET lease_until = now() - interval '1 second' WHERE status = 'running'`)
}

// chunksFor is what a worker would make from text: one chunk, embedding
// dimension 3 (the test databases' dimension).
func chunksFor(name, text string) []vector.Document {
	return []vector.Document{{
		ID:      name + "#0",
		Content: text,
		Metadata: map[string]string{
			"source": name, "embed_scheme": scheme, "content_sha256": ContentHash(text),
		},
		Embedding: []float32{1, 0, 0},
	}}
}

// storedContent returns the content of the source's chunks.
func storedContent(t *testing.T, pool *pgxpool.Pool, name string) []string {
	t.Helper()
	rows, err := pool.Query(context.Background(),
		`SELECT content FROM documents WHERE metadata->>'source' = $1 ORDER BY id`, name)
	if err != nil {
		t.Fatal(err)
	}
	defer rows.Close()
	var out []string
	for rows.Next() {
		var c string
		if err := rows.Scan(&c); err != nil {
			t.Fatal(err)
		}
		out = append(out, c)
	}
	if err := rows.Err(); err != nil {
		t.Fatal(err)
	}
	return out
}

func complete(t *testing.T, q *Queue, j *Job, docs []vector.Document) (bool, error) {
	t.Helper()
	return q.Complete(context.Background(), j, docs)
}

func TestBackoffDoublesAndCaps(t *testing.T) {
	for _, tc := range []struct {
		attempt int
		want    time.Duration
	}{
		{0, 10 * time.Second},
		{1, 10 * time.Second},
		{2, 20 * time.Second},
		{3, 40 * time.Second},
		{6, 320 * time.Second},
		{7, 10 * time.Minute},
		{100, 10 * time.Minute},
	} {
		if got := backoff(tc.attempt); got != tc.want {
			t.Errorf("backoff(%d) = %v, want %v", tc.attempt, got, tc.want)
		}
	}
}

func TestClaimHandsEachJobToOneWorker(t *testing.T) {
	q, _ := newQueue(t)
	for i := range 3 {
		enqueue(t, q, fmt.Sprintf("s%d.txt", i), fmt.Sprintf("text %d", i))
	}

	const workers = 8
	var (
		wg    sync.WaitGroup
		mu    sync.Mutex
		got   = map[int64]string{}
		nils  int
		errs  []error
		start = make(chan struct{})
	)
	for w := range workers {
		wg.Go(func() {
			<-start
			id := fmt.Sprintf("w%d", w)
			j, err := q.Claim(context.Background(), id, lease)
			mu.Lock()
			defer mu.Unlock()
			switch {
			case err != nil:
				errs = append(errs, err)
			case j == nil:
				nils++
			default:
				if prev, dup := got[j.ID]; dup {
					errs = append(errs, fmt.Errorf("job %d claimed by %s and %s", j.ID, prev, id))
				}
				got[j.ID] = id
			}
		})
	}
	close(start)
	wg.Wait()

	if len(errs) > 0 {
		t.Fatal(errs)
	}
	if len(got) != 3 || nils != workers-3 {
		t.Fatalf("claimed %d distinct jobs and %d nil, want 3 and %d", len(got), nils, workers-3)
	}
}

func TestClaimReturnsJobWithSourceText(t *testing.T) {
	q, _ := newQueue(t)
	e := enqueue(t, q, "sync.txt", "package sync")
	j := mustClaim(t, q, "w1")
	want := Job{ID: e.JobID, SourceID: e.SourceID, Name: "sync.txt", Text: "package sync",
		ContentSHA256: ContentHash("package sync"), WorkerID: "w1", Attempts: 1}
	if *j != want {
		t.Fatalf("Claim = %+v, want %+v", *j, want)
	}
	if again := claim(t, q, "w2"); again != nil {
		t.Fatalf("second Claim = %+v, want nil (the job is running)", *again)
	}
}

func TestClaimSkipsJobsInBackoff(t *testing.T) {
	q, pool := newQueue(t)
	e := enqueue(t, q, "a.txt", "a")
	exec(t, pool, `UPDATE index_jobs SET run_after = now() + interval '1 hour' WHERE id = $1`, e.JobID)
	if j := claim(t, q, "w1"); j != nil {
		t.Fatalf("Claim = %+v, want nil while the job waits", *j)
	}
}

// A worker that died (or was stopped) mid-job: its lease runs out and
// another worker takes the job over.
func TestClaimRetakesExpiredLease(t *testing.T) {
	q, pool := newQueue(t)
	enqueue(t, q, "a.txt", "a")
	first := mustClaim(t, q, "w1")
	expireLeases(t, pool)

	second := mustClaim(t, q, "w2")
	if second.ID != first.ID || second.WorkerID != "w2" || second.Attempts != 2 {
		t.Fatalf("retaken job = %+v, want job %d for w2 at attempt 2", *second, first.ID)
	}
}

// A job that kills its worker every time must not loop forever.
func TestExpiredJobAtMaxAttemptsFails(t *testing.T) {
	q, pool := newQueue(t)
	e := enqueue(t, q, "a.txt", "a")
	mustClaim(t, q, "w1")
	exec(t, pool, `UPDATE index_jobs SET attempts = $2 WHERE id = $1`, e.JobID, MaxAttempts)
	expireLeases(t, pool)

	if j := claim(t, q, "w2"); j != nil {
		t.Fatalf("Claim = %+v, want nil", *j)
	}
	jobs := jobsOf(t, pool, e.SourceID)
	if len(jobs) != 1 || jobs[0].Status != "failed" || jobs[0].LastError == "" {
		t.Fatalf("jobs = %+v, want one failed job with an error", jobs)
	}
	if src := sourceOf(t, pool, "a.txt"); src.Status != "failed" || src.LastError == "" {
		t.Fatalf("source = %+v, want failed with an error", src)
	}
}

// The old text's last lease ran out, but a newer text waits: the source
// is not failed, because its queued job may still succeed.
func TestExpiredJobAtMaxAttemptsKeepsSourceQueuedWhenNewerJobWaits(t *testing.T) {
	q, pool := newQueue(t)
	e := enqueue(t, q, "a.txt", "old")
	mustClaim(t, q, "w1")
	exec(t, pool, `UPDATE index_jobs SET attempts = $2 WHERE id = $1`, e.JobID, MaxAttempts)
	enqueue(t, q, "a.txt", "new")
	expireLeases(t, pool)

	if j := mustClaim(t, q, "w2"); j.Text != "new" {
		t.Fatalf("claimed %+v, want the new text's job", *j)
	}
	if jobs := jobsOf(t, pool, e.SourceID); jobs[0].Status != "failed" || jobs[1].Status != "running" {
		t.Fatalf("jobs = %+v, want the old one failed and the new one running", jobs)
	}
	if src := sourceOf(t, pool, "a.txt"); src.Status != "queued" || src.LastError != "" {
		t.Fatalf("source = %+v, want queued without an error", src)
	}
}

func TestExtendKeepsLease(t *testing.T) {
	q, pool := newQueue(t)
	enqueue(t, q, "a.txt", "a")
	j := mustClaim(t, q, "w1")
	expireLeases(t, pool)
	if err := q.Extend(context.Background(), j, lease); err != nil {
		t.Fatalf("Extend: %v", err)
	}
	if other := claim(t, q, "w2"); other != nil {
		t.Fatalf("Claim after Extend = %+v, want nil", *other)
	}
}

func TestExtendAfterLeaseLostFails(t *testing.T) {
	q, pool := newQueue(t)
	enqueue(t, q, "a.txt", "a")
	j := mustClaim(t, q, "w1")
	expireLeases(t, pool)
	mustClaim(t, q, "w2")

	if err := q.Extend(context.Background(), j, lease); !errors.Is(err, ErrLeaseLost) {
		t.Fatalf("Extend = %v, want ErrLeaseLost", err)
	}
}

func TestCompleteWritesChunksAndMarksIndexed(t *testing.T) {
	q, pool := newQueue(t)
	enqueue(t, q, "a.txt", "alpha")
	j := mustClaim(t, q, "w1")

	written, err := complete(t, q, j, chunksFor("a.txt", "alpha"))
	if err != nil || !written {
		t.Fatalf("Complete = %v, %v; want true, nil", written, err)
	}
	st, err := q.Status(context.Background(), "a.txt")
	if err != nil {
		t.Fatal(err)
	}
	if st.Status != "indexed" || st.Chunks != 1 || st.IndexedAt == nil || st.JobStatus != "done" {
		t.Fatalf("Status = %+v, want indexed, 1 chunk, job done", st)
	}
	hits, err := pgvector.New(pool).Query(context.Background(), []float32{1, 0, 0}, 1, "")
	if err != nil {
		t.Fatal(err)
	}
	if len(hits) != 1 || hits[0].Content != "alpha" {
		t.Fatalf("Query = %+v, want the chunk", hits)
	}
	// Indexed with this text and scheme: the next upload of it is a no-op.
	if e := enqueue(t, q, "a.txt", "alpha"); !e.Unchanged {
		t.Fatalf("re-enqueue = %+v, want Unchanged", e)
	}
}

// A new upload arrives while a worker still embeds the old text.
func TestCompleteSkipsStaleText(t *testing.T) {
	q, pool := newQueue(t)
	enqueue(t, q, "a.txt", "old")
	j := mustClaim(t, q, "w1")
	enqueue(t, q, "a.txt", "new")

	written, err := complete(t, q, j, chunksFor("a.txt", "old"))
	if err != nil || written {
		t.Fatalf("Complete = %v, %v; want false, nil", written, err)
	}
	if got := storedContent(t, pool, "a.txt"); len(got) != 0 {
		t.Fatalf("documents = %q, want none (the stale text is not written)", got)
	}
	jobs := jobsOf(t, pool, j.SourceID)
	if len(jobs) != 2 || jobs[0].Status != "superseded" || jobs[1].Status != "queued" {
		t.Fatalf("jobs = %+v, want the old one superseded and the new one queued", jobs)
	}
	if src := sourceOf(t, pool, "a.txt"); src.Status != "queued" || src.RawText != "new" {
		t.Fatalf("source = %+v, want queued with the new text", src)
	}
}

// Worker 1's lease ran out while it was still running. Worker 2 retook
// the job, and a newer text was indexed after that. Worker 1 finishing
// late must not put the old text back.
func TestExpiredWorkerCannotOverwriteNewerText(t *testing.T) {
	q, pool := newQueue(t)
	enqueue(t, q, "a.txt", "A")
	stale := mustClaim(t, q, "w1")
	expireLeases(t, pool)
	mustClaim(t, q, "w2")

	enqueue(t, q, "a.txt", "B")
	b := mustClaim(t, q, "w3")
	if b.Text != "B" {
		t.Fatalf("claimed %+v, want the job for text B", *b)
	}
	if written, err := complete(t, q, b, chunksFor("a.txt", "B")); err != nil || !written {
		t.Fatalf("Complete(B) = %v, %v", written, err)
	}

	written, err := complete(t, q, stale, chunksFor("a.txt", "A"))
	if written || !errors.Is(err, ErrLeaseLost) {
		t.Fatalf("late Complete(A) = %v, %v; want false, ErrLeaseLost", written, err)
	}
	if got := storedContent(t, pool, "a.txt"); len(got) != 1 || got[0] != "B" {
		t.Fatalf("documents = %q, want B's", got)
	}
}

// Same text, but the job was taken over: the late worker writes nothing,
// even though its chunks would be the same.
func TestCompleteAfterLeaseLostWritesNothing(t *testing.T) {
	q, pool := newQueue(t)
	enqueue(t, q, "a.txt", "A")
	stale := mustClaim(t, q, "w1")
	expireLeases(t, pool)
	mustClaim(t, q, "w2")

	written, err := complete(t, q, stale, chunksFor("a.txt", "A"))
	if written || !errors.Is(err, ErrLeaseLost) {
		t.Fatalf("Complete = %v, %v; want false, ErrLeaseLost", written, err)
	}
	if got := storedContent(t, pool, "a.txt"); len(got) != 0 {
		t.Fatalf("documents = %q, want none", got)
	}
}

func TestFailRetriesWithBackoffThenFails(t *testing.T) {
	q, pool := newQueue(t)
	e := enqueue(t, q, "a.txt", "a")
	ctx := context.Background()

	for attempt := 1; attempt <= MaxAttempts; attempt++ {
		j := mustClaim(t, q, "w1")
		if j.Attempts != attempt {
			t.Fatalf("attempt %d: job.Attempts = %d", attempt, j.Attempts)
		}
		before := time.Now()
		if err := q.Fail(ctx, j, fmt.Errorf("embed: boom %d", attempt)); err != nil {
			t.Fatalf("Fail: %v", err)
		}
		job := jobsOf(t, pool, e.SourceID)[0]
		if attempt < MaxAttempts {
			wait := job.RunAfter.Sub(before)
			if job.Status != "queued" || wait < backoff(attempt)-2*time.Second || wait > backoff(attempt)+2*time.Second {
				t.Fatalf("attempt %d: job = %+v (wait %v), want queued after about %v", attempt, job, wait, backoff(attempt))
			}
			if !strings.Contains(job.LastError, fmt.Sprintf("boom %d", attempt)) {
				t.Fatalf("attempt %d: last_error = %q", attempt, job.LastError)
			}
			if j := claim(t, q, "w1"); j != nil {
				t.Fatalf("attempt %d: claimed during backoff", attempt)
			}
			exec(t, pool, `UPDATE index_jobs SET run_after = now() WHERE id = $1`, e.JobID)
			continue
		}
		if job.Status != "failed" {
			t.Fatalf("after %d attempts: job = %+v, want failed", attempt, job)
		}
	}
	src := sourceOf(t, pool, "a.txt")
	if src.Status != "failed" || !strings.Contains(src.LastError, fmt.Sprintf("boom %d", MaxAttempts)) {
		t.Fatalf("source = %+v, want failed with the last error", src)
	}
	if j := claim(t, q, "w1"); j != nil {
		t.Fatalf("claimed a failed job: %+v", *j)
	}
}

// Retrying the old text is pointless when a newer one is queued: the
// queued job does the work.
func TestFailSupersededWhenNewerJobQueued(t *testing.T) {
	q, pool := newQueue(t)
	enqueue(t, q, "a.txt", "old")
	j := mustClaim(t, q, "w1")
	enqueue(t, q, "a.txt", "new")

	if err := q.Fail(context.Background(), j, errors.New("boom")); err != nil {
		t.Fatalf("Fail: %v", err)
	}
	jobs := jobsOf(t, pool, j.SourceID)
	if len(jobs) != 2 || jobs[0].Status != "superseded" || jobs[1].Status != "queued" {
		t.Fatalf("jobs = %+v, want the old one superseded and the new one queued", jobs)
	}
	if src := sourceOf(t, pool, "a.txt"); src.Status != "queued" {
		t.Fatalf("source = %+v, want queued", src)
	}
}

// The last attempt at the old text fails, but a newer text waits: the
// source is not failed, because its queued job may still succeed.
func TestFinalFailKeepsSourceQueuedWhenNewerJobWaits(t *testing.T) {
	q, pool := newQueue(t)
	e := enqueue(t, q, "a.txt", "old")
	j := mustClaim(t, q, "w1")
	exec(t, pool, `UPDATE index_jobs SET attempts = $2 WHERE id = $1`, e.JobID, MaxAttempts)
	j.Attempts = MaxAttempts
	enqueue(t, q, "a.txt", "new")

	if err := q.Fail(context.Background(), j, errors.New("boom")); err != nil {
		t.Fatalf("Fail: %v", err)
	}
	if jobs := jobsOf(t, pool, j.SourceID); jobs[0].Status != "failed" || jobs[1].Status != "queued" {
		t.Fatalf("jobs = %+v, want the old one failed and the new one queued", jobs)
	}
	if src := sourceOf(t, pool, "a.txt"); src.Status != "queued" || src.LastError != "" {
		t.Fatalf("source = %+v, want queued without an error", src)
	}
}

func TestFailAfterLeaseLostChangesNothing(t *testing.T) {
	q, pool := newQueue(t)
	e := enqueue(t, q, "a.txt", "a")
	stale := mustClaim(t, q, "w1")
	expireLeases(t, pool)
	mustClaim(t, q, "w2")

	if err := q.Fail(context.Background(), stale, errors.New("boom")); !errors.Is(err, ErrLeaseLost) {
		t.Fatalf("Fail = %v, want ErrLeaseLost", err)
	}
	if job := jobsOf(t, pool, e.SourceID)[0]; job.Status != "running" || job.LastError != "" {
		t.Fatalf("job = %+v, want still running for w2", job)
	}
}

// An error from an embedding endpoint can be long or hold bytes Postgres
// rejects; Fail must still record it.
func TestFailStoresAnyErrorText(t *testing.T) {
	q, pool := newQueue(t)
	e := enqueue(t, q, "a.txt", "a")
	j := mustClaim(t, q, "w1")

	cause := errors.New("bad\x00body \xff" + strings.Repeat("x", 10_000))
	if err := q.Fail(context.Background(), j, cause); err != nil {
		t.Fatalf("Fail: %v", err)
	}
	job := jobsOf(t, pool, e.SourceID)[0]
	if job.Status != "queued" || !strings.HasPrefix(job.LastError, "bad") || len(job.LastError) > maxErrorBytes {
		t.Fatalf("job: status %s, error of %d bytes; want queued, a cut error starting with \"bad\"", job.Status, len(job.LastError))
	}
}
