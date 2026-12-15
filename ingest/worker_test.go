package ingest

import (
	"bytes"
	"context"
	"errors"
	"log/slog"
	"maps"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/Hakim-CS/go-docs-rag/jobs"
	"github.com/Hakim-CS/go-docs-rag/vector"
	"github.com/prometheus/client_golang/prometheus"
)

// fakeQueue hands out its jobs one by one and records what the worker
// does with them.
type fakeQueue struct {
	mu             sync.Mutex
	jobs           []*jobs.Job
	claimErrs      []error // returned by the first Claims, before any job
	extendErr      error
	extends        int
	extended       chan struct{} // receives after each Extend, if not nil
	completed      map[int64][]vector.Document
	completeCtxErr error
	failed         map[int64]error
	written        bool           // what Complete reports
	superseded     map[int64]bool // jobs Complete reports as not written
}

func newFakeQueue(js ...*jobs.Job) *fakeQueue {
	return &fakeQueue{jobs: js, completed: map[int64][]vector.Document{}, failed: map[int64]error{}, written: true}
}

func (q *fakeQueue) Claim(context.Context, string, time.Duration) (*jobs.Job, error) {
	q.mu.Lock()
	defer q.mu.Unlock()
	if len(q.claimErrs) > 0 {
		err := q.claimErrs[0]
		q.claimErrs = q.claimErrs[1:]
		return nil, err
	}
	if len(q.jobs) == 0 {
		return nil, nil
	}
	j := q.jobs[0]
	q.jobs = q.jobs[1:]
	return j, nil
}

func (q *fakeQueue) Extend(context.Context, *jobs.Job, time.Duration) error {
	q.mu.Lock()
	q.extends++
	err := q.extendErr
	q.mu.Unlock()
	if q.extended != nil {
		select {
		case q.extended <- struct{}{}:
		default:
		}
	}
	return err
}

func (q *fakeQueue) Complete(ctx context.Context, j *jobs.Job, docs []vector.Document) (bool, error) {
	q.mu.Lock()
	defer q.mu.Unlock()
	q.completed[j.ID] = docs
	q.completeCtxErr = ctx.Err()
	return q.written && !q.superseded[j.ID], nil
}

func (q *fakeQueue) Fail(_ context.Context, j *jobs.Job, cause error) error {
	q.mu.Lock()
	defer q.mu.Unlock()
	q.failed[j.ID] = cause
	return nil
}

// outcome returns how many jobs were completed and failed.
func (q *fakeQueue) outcome() (completed, failed int) {
	q.mu.Lock()
	defer q.mu.Unlock()
	return len(q.completed), len(q.failed)
}

// embedFunc is an embedder whose EmbedDocuments is f.
type embedFunc func(ctx context.Context, texts []string) ([][]float32, error)

func (f embedFunc) EmbedDocuments(ctx context.Context, texts []string) ([][]float32, error) {
	return f(ctx, texts)
}
func (f embedFunc) EmbedQuery(context.Context, string) ([]float32, error) { return nil, nil }
func (f embedFunc) Scheme() string                                        { return "test-scheme" }

func vectors(texts []string) [][]float32 {
	out := make([][]float32, len(texts))
	for i := range out {
		out[i] = []float32{1, 0, 0}
	}
	return out
}

var quickEmbed = embedFunc(func(_ context.Context, texts []string) ([][]float32, error) {
	return vectors(texts), nil
})

func testJob(id int64, name, text string) *jobs.Job {
	return &jobs.Job{ID: id, SourceID: id, Name: name, Text: text,
		ContentSHA256: jobs.ContentHash(text), WorkerID: "w", Attempts: 1}
}

// newTestWorker returns a worker with short intervals.
func newTestWorker(q JobQueue, e embedFunc, logger *slog.Logger) *Worker {
	if logger == nil {
		logger = slog.New(slog.DiscardHandler)
	}
	w := NewWorker(q, e, logger, nil)
	w.lease = time.Second
	w.extendEvery = 10 * time.Millisecond
	w.idlePoll = 5 * time.Millisecond
	return w
}

// start runs w until the test ends; the returned cancel stops it and
// waits for Run to return.
func start(t *testing.T, w *Worker) (cancel func()) {
	t.Helper()
	ctx, stop := context.WithCancel(context.Background())
	done := make(chan struct{})
	go func() {
		defer close(done)
		w.Run(ctx)
	}()
	cancel = func() {
		stop()
		select {
		case <-done:
		case <-time.After(2 * time.Second):
			t.Fatal("Run did not return after cancel")
		}
	}
	t.Cleanup(cancel)
	return cancel
}

func waitFor(t *testing.T, what string, cond func() bool) {
	t.Helper()
	deadline := time.Now().Add(2 * time.Second)
	for !cond() {
		if time.Now().After(deadline) {
			t.Fatalf("timed out waiting for %s", what)
		}
		time.Sleep(2 * time.Millisecond)
	}
}

func TestWorkerIndexesClaimedJob(t *testing.T) {
	q := newFakeQueue(testJob(1, "a.txt", "hello world"))
	start(t, newTestWorker(q, quickEmbed, nil))
	waitFor(t, "Complete", func() bool { c, _ := q.outcome(); return c == 1 })

	q.mu.Lock()
	defer q.mu.Unlock()
	docs := q.completed[1]
	if len(docs) != 1 || docs[0].Content != "hello world" || docs[0].ID != "a.txt#0" {
		t.Fatalf("docs = %+v, want one chunk a.txt#0 with the text", docs)
	}
	meta := docs[0].Metadata
	if meta["source"] != "a.txt" || meta["embed_scheme"] != "test-scheme" || meta["content_sha256"] != jobs.ContentHash("hello world") {
		t.Fatalf("metadata = %v", meta)
	}
}

func TestWorkerFailsJobWhenEmbeddingFails(t *testing.T) {
	q := newFakeQueue(testJob(1, "a.txt", "hello"))
	broken := embedFunc(func(context.Context, []string) ([][]float32, error) {
		return nil, errors.New("connection refused")
	})
	start(t, newTestWorker(q, broken, nil))
	waitFor(t, "Fail", func() bool { _, f := q.outcome(); return f == 1 })

	q.mu.Lock()
	defer q.mu.Unlock()
	if err := q.failed[1]; err == nil || !strings.Contains(err.Error(), "connection refused") {
		t.Fatalf("Fail cause = %v, want the embed error", err)
	}
	if len(q.completed) != 0 {
		t.Fatal("a failed job was completed")
	}
}

func TestWorkerExtendsLeaseDuringSlowEmbedding(t *testing.T) {
	q := newFakeQueue(testJob(1, "a.txt", "hello"))
	q.extended = make(chan struct{}, 1)
	// The embedding finishes only after the lease was extended twice.
	slow := embedFunc(func(ctx context.Context, texts []string) ([][]float32, error) {
		for range 2 {
			select {
			case <-q.extended:
			case <-ctx.Done():
				return nil, ctx.Err()
			}
		}
		return vectors(texts), nil
	})
	start(t, newTestWorker(q, slow, nil))
	waitFor(t, "Complete", func() bool { c, _ := q.outcome(); return c == 1 })
	q.mu.Lock()
	defer q.mu.Unlock()
	if q.extends < 2 {
		t.Fatalf("Extend called %d times, want at least 2", q.extends)
	}
}

// Another worker owns the job now: this one stops embedding and reports
// nothing, so it can't overwrite or fail the other's work.
func TestWorkerAbandonsJobWhenLeaseIsLost(t *testing.T) {
	q := newFakeQueue(testJob(1, "a.txt", "hello"))
	q.extendErr = jobs.ErrLeaseLost
	embedCancelled := make(chan struct{})
	blocked := embedFunc(func(ctx context.Context, _ []string) ([][]float32, error) {
		<-ctx.Done()
		close(embedCancelled)
		return nil, ctx.Err()
	})
	start(t, newTestWorker(q, blocked, nil))

	select {
	case <-embedCancelled:
	case <-time.After(2 * time.Second):
		t.Fatal("the embedding was not cancelled after the lease was lost")
	}
	time.Sleep(50 * time.Millisecond) // give a wrong Complete or Fail time to happen
	if c, f := q.outcome(); c != 0 || f != 0 {
		t.Fatalf("completed %d, failed %d; want neither", c, f)
	}
}

// SIGTERM mid-embed: the job is neither failed (no backoff, no error on
// the source) nor completed. Its lease runs out and a worker retries it.
func TestWorkerDoesNotFailJobOnShutdown(t *testing.T) {
	q := newFakeQueue(testJob(1, "a.txt", "hello"))
	embedding := make(chan struct{})
	blocked := embedFunc(func(ctx context.Context, _ []string) ([][]float32, error) {
		close(embedding)
		<-ctx.Done()
		return nil, ctx.Err()
	})
	cancel := start(t, newTestWorker(q, blocked, nil))
	select {
	case <-embedding:
	case <-time.After(2 * time.Second):
		t.Fatal("the job was never embedded")
	}
	cancel()
	if c, f := q.outcome(); c != 0 || f != 0 {
		t.Fatalf("completed %d, failed %d; want neither", c, f)
	}
}

// The embedding finished just as shutdown began: the work is not thrown
// away, Complete still runs, with a context that is not cancelled.
func TestWorkerCompletesFinishedJobDuringShutdown(t *testing.T) {
	q := newFakeQueue(testJob(1, "a.txt", "hello"))
	ctx, stop := context.WithCancel(context.Background())
	finishing := embedFunc(func(_ context.Context, texts []string) ([][]float32, error) {
		stop() // shutdown arrives while the vectors are returned
		return vectors(texts), nil
	})
	w := newTestWorker(q, finishing, nil)
	done := make(chan struct{})
	go func() { defer close(done); w.Run(ctx) }()
	select {
	case <-done:
	case <-time.After(2 * time.Second):
		t.Fatal("Run did not return")
	}
	if c, f := q.outcome(); c != 1 || f != 0 {
		t.Fatalf("completed %d, failed %d; want the job completed", c, f)
	}
	if q.completeCtxErr != nil {
		t.Fatalf("Complete got a context with error %v", q.completeCtxErr)
	}
}

func TestWorkerStopsClaimingOnCancel(t *testing.T) {
	q := newFakeQueue()
	w := newTestWorker(q, quickEmbed, nil)
	w.idlePoll = time.Hour // must not wait out the poll interval
	ctx, stop := context.WithCancel(context.Background())
	done := make(chan struct{})
	go func() { defer close(done); w.Run(ctx) }()
	time.Sleep(20 * time.Millisecond) // let it reach the idle wait
	stop()
	select {
	case <-done:
	case <-time.After(100 * time.Millisecond):
		t.Fatal("Run did not return within 100 ms of cancel")
	}
}

// A database blip must not stop the worker for good.
func TestWorkerKeepsClaimingAfterClaimError(t *testing.T) {
	q := newFakeQueue(testJob(1, "a.txt", "hello"))
	q.claimErrs = []error{errors.New("connection reset"), errors.New("connection reset")}
	start(t, newTestWorker(q, quickEmbed, nil))
	waitFor(t, "Complete", func() bool { c, _ := q.outcome(); return c == 1 })
}

// One line per job with what an operator needs, and never the text:
// it can be private code.
func TestWorkerLogsJobWithoutText(t *testing.T) {
	const secret = "func internalPricingRule() {}"
	q := newFakeQueue(testJob(7, "upload/pricing.txt", secret))
	var buf bytes.Buffer
	var mu sync.Mutex
	logger := slog.New(slog.NewJSONHandler(&lockedWriter{w: &buf, mu: &mu}, nil))
	cancel := start(t, newTestWorker(q, quickEmbed, logger))
	waitFor(t, "Complete", func() bool { c, _ := q.outcome(); return c == 1 })
	cancel()

	mu.Lock()
	out := buf.String()
	mu.Unlock()
	for _, want := range []string{`"job_id":7`, `"source":"upload/pricing.txt"`, `"chunks":1`, `"duration_ms":`, `"result":"indexed"`} {
		if !strings.Contains(out, want) {
			t.Errorf("log has no %s:\n%s", want, out)
		}
	}
	if strings.Contains(out, "internalPricingRule") {
		t.Errorf("log contains the text:\n%s", out)
	}
}

type lockedWriter struct {
	w  *bytes.Buffer
	mu *sync.Mutex
}

func (l *lockedWriter) Write(p []byte) (int, error) {
	l.mu.Lock()
	defer l.mu.Unlock()
	return l.w.Write(p)
}

// gathered returns each series of the metric name in g: a counter's or
// gauge's value, or a histogram's sample count, keyed by its label
// values joined with ",".
func gathered(t *testing.T, g prometheus.Gatherer, name string) map[string]float64 {
	t.Helper()
	families, err := g.Gather()
	if err != nil {
		t.Fatal(err)
	}
	out := map[string]float64{}
	for _, f := range families {
		if f.GetName() != name {
			continue
		}
		for _, m := range f.GetMetric() {
			var labels []string
			for _, l := range m.GetLabel() {
				labels = append(labels, l.GetValue())
			}
			key := strings.Join(labels, ",")
			switch {
			case m.Counter != nil:
				out[key] = m.Counter.GetValue()
			case m.Gauge != nil:
				out[key] = m.Gauge.GetValue()
			case m.Histogram != nil:
				out[key] = float64(m.Histogram.GetSampleCount())
			}
		}
	}
	return out
}

// Each finished attempt is counted once, by its result. Chunks count as
// soon as they are embedded, even when a newer text supersedes them:
// the metric measures embedding work.
func TestWorkerCountsJobResults(t *testing.T) {
	last := testJob(4, "d.txt", "bad: last try")
	last.Attempts = jobs.MaxAttempts
	q := newFakeQueue(testJob(1, "a.txt", "hello"), testJob(2, "b.txt", "older text"),
		testJob(3, "c.txt", "bad: first try"), last)
	q.superseded = map[int64]bool{2: true}
	embed := embedFunc(func(_ context.Context, texts []string) ([][]float32, error) {
		if strings.Contains(texts[0], "bad") {
			return nil, errors.New("connection refused")
		}
		return vectors(texts), nil
	})
	reg := prometheus.NewRegistry()
	m, err := NewWorkerMetrics(reg)
	if err != nil {
		t.Fatal(err)
	}
	w := NewWorker(q, embed, slog.New(slog.DiscardHandler), m)
	w.idlePoll = 5 * time.Millisecond
	start(t, w)

	waitFor(t, "4 finished jobs", func() bool {
		n := 0.0
		for _, v := range gathered(t, reg, "index_jobs_finished_total") {
			n += v
		}
		return n == 4
	})
	want := map[string]float64{"done": 1, "superseded": 1, "retry": 1, "failed": 1}
	if got := gathered(t, reg, "index_jobs_finished_total"); !maps.Equal(got, want) {
		t.Fatalf("index_jobs_finished_total = %v, want %v", got, want)
	}
	if got := gathered(t, reg, "index_job_duration_seconds")[""]; got != 4 {
		t.Fatalf("index_job_duration_seconds count = %v, want 4", got)
	}
	if got := gathered(t, reg, "index_chunks_embedded_total")[""]; got != 2 {
		t.Fatalf("index_chunks_embedded_total = %v, want 2 (a.txt and the superseded b.txt)", got)
	}
}

func TestIndexNextCompletesTheJob(t *testing.T) {
	q := newFakeQueue(&jobs.Job{ID: 7, Name: "a.txt", Text: "hello world"})
	n, err := IndexNext(context.Background(), q, quickEmbed)
	if err != nil || n != 1 {
		t.Fatalf("IndexNext = %d, %v; want 1 chunk", n, err)
	}
	if docs := q.completed[7]; len(docs) != 1 || docs[0].ID != "a.txt#0" || docs[0].Content != "hello world" {
		t.Fatalf("completed with %+v, want the chunk of a.txt", docs)
	}
}

// Its caller needs a whole index, so anything short of a written source
// is an error: nothing is skipped or left for a retry.
func TestIndexNextReportsWhatItDidNotWrite(t *testing.T) {
	job := func() *jobs.Job { return &jobs.Job{ID: 7, Name: "a.txt", Text: "hello world"} }
	down := embedFunc(func(context.Context, []string) ([][]float32, error) { return nil, errors.New("embedder down") })

	superseded := newFakeQueue(job())
	superseded.written = false
	claimFails := newFakeQueue(job())
	claimFails.claimErrs = []error{errors.New("database down")}
	embedFails := newFakeQueue(job())

	for name, c := range map[string]struct {
		q     *fakeQueue
		embed embedFunc
	}{
		"nothing queued":            {newFakeQueue(), quickEmbed},
		"claim fails":               {claimFails, quickEmbed},
		"embedder fails":            {embedFails, down},
		"newer text queued already": {superseded, quickEmbed},
	} {
		if n, err := IndexNext(context.Background(), c.q, c.embed); err == nil {
			t.Errorf("%s: IndexNext = %d, nil; want an error", name, n)
		}
	}
	if len(embedFails.completed) != 0 {
		t.Errorf("completed %v after a failed embedding, want nothing written", embedFails.completed)
	}
}

// Both ways to run a job record the package on its chunks; a file's
// chunks have none of the three keys.
func TestWorkerAddsPackageMetadata(t *testing.T) {
	pkg := jobs.Package{Module: "example.com/m", Version: "v1.2.3", Path: "example.com/m/sub"}
	pkgJob := func(id int64) *jobs.Job {
		j := testJob(id, pkg.Name(), "package sub")
		j.Pkg = pkg
		return j
	}
	worked := newFakeQueue(pkgJob(1), testJob(2, "a.txt", "hello"))
	start(t, newTestWorker(worked, quickEmbed, nil))
	waitFor(t, "both jobs", func() bool { c, _ := worked.outcome(); return c == 2 })
	direct := newFakeQueue(pkgJob(1))
	if _, err := IndexNext(context.Background(), direct, quickEmbed); err != nil {
		t.Fatal(err)
	}

	worked.mu.Lock()
	defer worked.mu.Unlock()
	for how, docs := range map[string][]vector.Document{"Worker": worked.completed[1], "IndexNext": direct.completed[1]} {
		if len(docs) != 1 {
			t.Fatalf("%s: %d chunks, want 1", how, len(docs))
		}
		m := docs[0].Metadata
		if m["module"] != pkg.Module || m["version"] != pkg.Version || m["package"] != pkg.Path || m["source"] != pkg.Name() {
			t.Errorf("%s: metadata = %v, want the package's fields", how, m)
		}
	}
	for _, key := range []string{"module", "version", "package"} {
		if v, ok := worked.completed[2][0].Metadata[key]; ok {
			t.Errorf("a file's chunk has %s = %q, want no such key", key, v)
		}
	}
}
