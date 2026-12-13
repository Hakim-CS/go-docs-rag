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
)

// JobQueue is the index queue as a worker uses it (jobs.Queue).
type JobQueue interface {
	Claim(ctx context.Context, workerID string, lease time.Duration) (*jobs.Job, error)
	Extend(ctx context.Context, job *jobs.Job, lease time.Duration) error
	Complete(ctx context.Context, job *jobs.Job, docs []vector.Document) (bool, error)
	Fail(ctx context.Context, job *jobs.Job, cause error) error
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
	id       string

	lease       time.Duration // how long a claim holds without Extend
	extendEvery time.Duration // well under lease, so one failed Extend is not fatal
	idlePoll    time.Duration // wait after an empty queue or a Claim error
	// finishTimeout bounds Complete or Fail after the embedding is done.
	// They run even during shutdown, so finished work is not lost.
	finishTimeout time.Duration
}

// NewWorker returns a worker with an ID unique among running processes:
// <hostname>-<pid>-<n>.
func NewWorker(q JobQueue, embedder llm.Embedder, logger *slog.Logger) *Worker {
	host, err := os.Hostname()
	if err != nil {
		host = "unknown"
	}
	return &Worker{
		q:             q,
		embedder:      embedder,
		logger:        logger,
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

	docs, err := prepare(jobCtx, job.Name, job.Text, nil, Options{}, w.embedder)
	cancelJob()
	<-extending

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
		w.fail(finishCtx, job, err, ms, log)
		return
	}
	written, err := w.q.Complete(finishCtx, job, docs)
	switch {
	case errors.Is(err, jobs.ErrLeaseLost):
		log.Warn("index job dropped: lease lost to another worker", "duration_ms", ms, "result", "lease_lost")
	case err != nil:
		// The job stays running; its lease runs out and it is retried.
		log.Error("complete index job", "duration_ms", ms, "err", err)
	case !written:
		log.Info("index job superseded by a newer text", "duration_ms", ms, "result", "superseded")
	default:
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
func (w *Worker) fail(ctx context.Context, job *jobs.Job, cause error, ms int64, log *slog.Logger) {
	err := w.q.Fail(ctx, job, cause)
	switch {
	case errors.Is(err, jobs.ErrLeaseLost):
		log.Warn("index job dropped: lease lost to another worker", "duration_ms", ms, "result", "lease_lost")
	case err != nil:
		log.Error("fail index job", "duration_ms", ms, "cause", cause, "err", err)
	case job.Attempts >= jobs.MaxAttempts:
		log.Error("index job failed", "duration_ms", ms, "result", "failed", "err", cause)
	default:
		log.Warn("index job will be retried", "duration_ms", ms, "result", "retry", "err", cause)
	}
}
