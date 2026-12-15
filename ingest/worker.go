package ingest

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"os"
	"sync/atomic"
	"time"

	"github.com/Hakim-CS/go-docs-rag/jobs"
	"github.com/Hakim-CS/go-docs-rag/llm"
	"github.com/Hakim-CS/go-docs-rag/vector"
	"github.com/prometheus/client_golang/prometheus"
)

// JobQueue is the index queue as a worker uses it (jobs.Queue).
type JobQueue interface {
	Claim(ctx context.Context, workerID string, lease time.Duration) (*jobs.Job, error)
	Extend(ctx context.Context, job *jobs.Job, lease time.Duration) error
	Complete(ctx context.Context, job *jobs.Job, docs []vector.Document) (bool, error)
	Fail(ctx context.Context, job *jobs.Job, cause error) error
}

// WorkerMetrics are shared by all the workers of a process: a registry
// takes each metric once.
type WorkerMetrics struct {
	finished *prometheus.CounterVec
	duration prometheus.Histogram
	chunks   prometheus.Counter
}

// NewWorkerMetrics registers the job metrics on reg.
func NewWorkerMetrics(reg prometheus.Registerer) (*WorkerMetrics, error) {
	m := &WorkerMetrics{
		finished: prometheus.NewCounterVec(prometheus.CounterOpts{
			Name: "index_jobs_finished_total",
			Help: "Index job attempts that ended, by result: done, superseded (a newer text came in), retry or failed (no attempts left).",
		}, []string{"result"}),
		// One attempt, claim to finish. Embedding on a CPU takes seconds
		// for a small file and minutes for a large one.
		duration: prometheus.NewHistogram(prometheus.HistogramOpts{
			Name:    "index_job_duration_seconds",
			Help:    "Time from claim to the end of an index job attempt.",
			Buckets: []float64{1, 2.5, 5, 10, 30, 60, 120, 300, 600, 1800, 3600},
		}),
		chunks: prometheus.NewCounter(prometheus.CounterOpts{
			Name: "index_chunks_embedded_total",
			Help: "Chunks embedded by index jobs, whether or not they were written.",
		}),
	}
	for _, c := range []prometheus.Collector{m.finished, m.duration, m.chunks} {
		if err := reg.Register(c); err != nil {
			return nil, fmt.Errorf("register index job metrics: %w", err)
		}
	}
	return m, nil
}

// finish records an attempt that ended with result. A nil m records
// nothing.
func (m *WorkerMetrics) finish(result string, d time.Duration) {
	if m == nil {
		return
	}
	m.finished.WithLabelValues(result).Inc()
	m.duration.Observe(d.Seconds())
}

func (m *WorkerMetrics) embedded(chunks int) {
	if m != nil {
		m.chunks.Add(float64(chunks))
	}
}

// workerSeq numbers the workers of this process, for their IDs.
var workerSeq atomic.Int64

// Worker runs index jobs one at a time: claim, chunk and embed, then
// complete (or fail, for a retry with backoff). It holds a lease on the
// job and extends it while the embedding runs, so a slow job is not
// taken by a second worker, and a crashed worker's job comes back.
type Worker struct {
	q        JobQueue
	embedder llm.Embedder
	logger   *slog.Logger
	metrics  *WorkerMetrics // nil: none
	id       string

	lease       time.Duration // how long a claim holds without Extend
	extendEvery time.Duration // well under lease, so one failed Extend is not fatal
	idlePoll    time.Duration // wait after an empty queue or a Claim error
	// finishTimeout bounds Complete or Fail after the embedding is done.
	// They run even during shutdown, so finished work is not lost.
	finishTimeout time.Duration
}

// NewWorker returns a worker with an ID unique among running processes:
// <hostname>-<pid>-<n>. metrics may be nil.
func NewWorker(q JobQueue, embedder llm.Embedder, logger *slog.Logger, metrics *WorkerMetrics) *Worker {
	host, err := os.Hostname()
	if err != nil {
		host = "unknown"
	}
	return &Worker{
		q:             q,
		embedder:      embedder,
		logger:        logger,
		metrics:       metrics,
		id:            fmt.Sprintf("%s-%d-%d", host, os.Getpid(), workerSeq.Add(1)),
		lease:         60 * time.Second,
		extendEvery:   20 * time.Second,
		idlePoll:      time.Second,
		finishTimeout: 10 * time.Second,
	}
}

// Run claims and runs jobs until ctx is done. On shutdown it stops
// claiming and cancels the embedding in progress; that job is neither
// failed nor completed, so its lease runs out and a worker retries it.
func (w *Worker) Run(ctx context.Context) {
	for ctx.Err() == nil {
		job, err := w.q.Claim(ctx, w.id, w.lease)
		if err != nil && ctx.Err() == nil {
			w.logger.Error("claim index job", "worker", w.id, "err", err)
		}
		if job == nil {
			select {
			case <-ctx.Done():
			case <-time.After(w.idlePoll):
			}
			continue
		}
		w.run(ctx, job)
	}
}

// run processes one claimed job.
func (w *Worker) run(ctx context.Context, job *jobs.Job) {
	started := time.Now()
	log := w.logger.With("job_id", job.ID, "source", job.Name, "attempt", job.Attempts, "worker", w.id)

	jobCtx, cancelJob := context.WithCancel(ctx)
	var lost atomic.Bool
	extending := make(chan struct{})
	go func() {
		defer close(extending)
		w.extend(jobCtx, job, cancelJob, &lost, log)
	}()

	docs, err := prepare(jobCtx, job.Name, job.Text, packageMetadata(job.Pkg), Options{}, w.embedder)
	cancelJob()
	<-extending
	if err == nil {
		w.metrics.embedded(len(docs))
	}

	ms := time.Since(started).Milliseconds()
	switch {
	case lost.Load():
		log.Warn("index job dropped: lease lost to another worker", "duration_ms", ms, "result", "lease_lost")
		return
	case err != nil && ctx.Err() != nil:
		log.Info("index job left for retry: shutting down", "duration_ms", ms, "result", "interrupted")
		return
	}

	// Not ctx: a shutdown that starts now must not throw away a finished
	// embedding, or turn a real error into a silent retry.
	finishCtx, cancel := context.WithTimeout(context.WithoutCancel(ctx), w.finishTimeout)
	defer cancel()
	if err != nil {
		w.fail(finishCtx, job, err, started, log)
		return
	}
	written, err := w.q.Complete(finishCtx, job, docs)
	d := time.Since(started) // with the write, as for a failed attempt
	ms = d.Milliseconds()
	switch {
	case errors.Is(err, jobs.ErrLeaseLost):
		log.Warn("index job dropped: lease lost to another worker", "duration_ms", ms, "result", "lease_lost")
	case err != nil:
		// The job stays running; its lease runs out and it is retried.
		log.Error("complete index job", "duration_ms", ms, "err", err)
	case !written:
		w.metrics.finish("superseded", d)
		log.Info("index job superseded by a newer text", "duration_ms", ms, "result", "superseded")
	default:
		w.metrics.finish("done", d)
		log.Info("index job done", "chunks", len(docs), "duration_ms", ms, "result", "indexed")
	}
}

// extend renews the lease every extendEvery until ctx is done. When the
// lease is lost it cancels the job: another worker owns it now.
func (w *Worker) extend(ctx context.Context, job *jobs.Job, cancelJob context.CancelFunc, lost *atomic.Bool, log *slog.Logger) {
	t := time.NewTicker(w.extendEvery)
	defer t.Stop()
	for {
		select {
		case <-ctx.Done():
			return
		case <-t.C:
		}
		err := w.q.Extend(ctx, job, w.lease)
		switch {
		case errors.Is(err, jobs.ErrLeaseLost):
			lost.Store(true)
			cancelJob()
			return
		case err != nil && ctx.Err() == nil:
			// Keep embedding: the next tick may succeed before the lease ends.
			log.Warn("extend index job lease", "err", err)
		}
	}
}

// fail records a failed attempt: warn while it will be retried, error
// when it was the last one.
func (w *Worker) fail(ctx context.Context, job *jobs.Job, cause error, started time.Time, log *slog.Logger) {
	err := w.q.Fail(ctx, job, cause)
	d := time.Since(started)
	ms := d.Milliseconds()
	switch {
	case errors.Is(err, jobs.ErrLeaseLost):
		log.Warn("index job dropped: lease lost to another worker", "duration_ms", ms, "result", "lease_lost")
	case err != nil:
		log.Error("fail index job", "duration_ms", ms, "cause", cause, "err", err)
	case job.Attempts >= jobs.MaxAttempts:
		w.metrics.finish("failed", d)
		log.Error("index job failed", "duration_ms", ms, "result", "failed", "err", cause)
	default:
		w.metrics.finish("retry", d)
		log.Warn("index job will be retried", "duration_ms", ms, "result", "retry", "err", cause)
	}
}

// indexNextLease is never renewed, so it outlasts any single source.
const indexNextLease = time.Hour

// IndexNext runs the next queued job in the caller and returns its number
// of chunks. It is a Worker for one job that reports errors instead of
// retrying them: the eval builds its index with it, through the same
// steps as the app, and must stop when a source is not written.
func IndexNext(ctx context.Context, q JobQueue, embedder llm.Embedder) (int, error) {
	job, err := q.Claim(ctx, "index-next", indexNextLease)
	if err != nil {
		return 0, err
	}
	if job == nil {
		return 0, errors.New("no index job to run")
	}
	docs, err := prepare(ctx, job.Name, job.Text, packageMetadata(job.Pkg), Options{}, embedder)
	if err != nil {
		return 0, fmt.Errorf("index %s: %w", job.Name, err)
	}
	written, err := q.Complete(ctx, job, docs)
	if err != nil {
		return 0, fmt.Errorf("index %s: %w", job.Name, err)
	}
	if !written {
		return 0, fmt.Errorf("index %s: a newer text was queued meanwhile", job.Name)
	}
	return len(docs), nil
}

// packageMetadata records a pushed package's fields on its chunks, so
// search returns them without a join. A file has none.
func packageMetadata(p jobs.Package) map[string]string {
	if p == (jobs.Package{}) {
		return nil
	}
	return map[string]string{"module": p.Module, "version": p.Version, "package": p.Path}
}
