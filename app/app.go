// Package app wires the components together and owns their lifecycle:
// LLM clients, the vector store, the index workers, the ingest watcher,
// the web server and the foreground REPL.
package app

import (
	"context"
	"fmt"
	"github.com/Hakim-CS/go-docs-rag/chat"
	"github.com/Hakim-CS/go-docs-rag/config"
	"github.com/Hakim-CS/go-docs-rag/db"
	"github.com/Hakim-CS/go-docs-rag/ingest"
	"github.com/Hakim-CS/go-docs-rag/jobs"
	"github.com/Hakim-CS/go-docs-rag/keys"
	"github.com/Hakim-CS/go-docs-rag/llm"
	"github.com/Hakim-CS/go-docs-rag/projects"
	"github.com/Hakim-CS/go-docs-rag/rag"
	"github.com/Hakim-CS/go-docs-rag/vector"
	"github.com/Hakim-CS/go-docs-rag/vector/pgvector"
	"github.com/Hakim-CS/go-docs-rag/web"
	"log/slog"
	"os"
	"sync"

	"github.com/jackc/pgx/v5/pgxpool"
	"github.com/prometheus/client_golang/prometheus"
	"github.com/prometheus/client_golang/prometheus/collectors"
)

// Run starts the background services and blocks on the foreground one:
// the REPL, or in serve mode the web server. In worker mode only the
// index workers and the metrics server run, until ctx is cancelled. When
// the foreground exits (or ctx is cancelled) everything is shut down
// before Run returns.
func Run(parent context.Context, cfg config.Config) error {
	// JSON on stderr: one record per line for a log collector, and apart
	// from the chat on stdout.
	logger := slog.New(slog.NewJSONHandler(os.Stderr, &slog.HandlerOptions{Level: cfg.SlogLevel()}))
	warnRemovedSettings(logger)

	ctx, cancel := context.WithCancel(parent)

	client := llm.New(cfg)
	embedder := llm.NewEmbedder(cfg)
	var wg sync.WaitGroup
	var pool *pgxpool.Pool
	// On every return: stop the goroutines, wait for them (a worker may
	// still be writing a finished job), and only then close the pool.
	defer func() {
		cancel()
		wg.Wait()
		if pool != nil {
			pool.Close()
		}
	}()

	// One registry for every metric of the process; nil when METRICS_ADDR
	// is unset. It is typed as an interface only when set: a nil
	// *prometheus.Registry in a Registerer would not be nil.
	var reg *prometheus.Registry
	var metrics prometheus.Registerer
	if cfg.MetricsAddr != "" {
		reg = prometheus.NewRegistry()
		reg.MustRegister(collectors.NewGoCollector(), collectors.NewProcessCollector(collectors.ProcessCollectorOpts{}))
		metrics = reg
		wg.Go(func() {
			if err := web.RunMetrics(ctx, cfg.MetricsAddr, reg, logger); err != nil && ctx.Err() == nil {
				logger.Error("metrics server stopped", "err", err)
			}
		})
		logger.Info("metrics ready", "url", "http://"+cfg.MetricsAddr+"/metrics")
	}

	// Without a database the app still chats, just without retrieval. A
	// worker has nothing to do without one: it exits, so its supervisor
	// restarts it.
	var err error
	pool, err = openDatabase(ctx, cfg)
	if err != nil {
		if cfg.Mode == config.ModeWorker {
			return fmt.Errorf("worker mode: %w", err)
		}
		logger.Error("vector store disabled, chat works without retrieval", "err", err)
	}
	var retriever *rag.Retriever
	// An interface holding a nil *pgvector.Store would not be nil, so
	// store is only set when there is a pool.
	var store vector.Store
	var sources web.SourceQueue // same reason as store
	var keyStore web.KeyStore
	var projectStore web.ProjectStore
	if pool != nil {
		keyStore = keys.New(pool)
		projectStore = projects.New(pool)
		pg := pgvector.New(pool)
		store = pg
		logger.Info("vector store ready")
		// A mismatch still returns results, just worse ones, so say so.
		if err := pg.CheckScheme(ctx, embedder.Scheme()); err != nil {
			logger.Warn("embedding scheme mismatch", "err", err)
		}

		// Workers run every index job, whichever way its text came in.
		// On shutdown they stop claiming; a job cut short is retried
		// when its lease runs out.
		queue := jobs.NewQueue(pool, embedder.Scheme())
		sources = queue
		var jobMetrics *ingest.WorkerMetrics
		var searchMetrics *rag.Metrics
		if reg != nil {
			reg.MustRegister(db.NewPoolCollector(pool), jobs.NewCollector(pool))
			if jobMetrics, err = ingest.NewWorkerMetrics(reg); err != nil {
				return err
			}
			if searchMetrics, err = rag.NewMetrics(reg); err != nil {
				return err
			}
		}
		for range cfg.IndexWorkers {
			w := ingest.NewWorker(queue, embedder, logger, jobMetrics)
			wg.Go(func() { w.Run(ctx) })
		}
		logger.Info("index workers started", "workers", cfg.IndexWorkers)

		// A worker replica stops here: the API replica watches, seeds and
		// serves.
		if cfg.Mode == config.ModeWorker {
			logger.Info("worker mode: no web server, watcher or seed")
			<-ctx.Done()
			return nil
		}

		wg.Go(func() {
			opts := ingest.Options{SourceDir: cfg.IngestDir, ProcessedDir: cfg.ProcessedDir}
			if err := ingest.Watch(ctx, opts, queue, logger); err != nil && ctx.Err() == nil {
				logger.Error("watcher stopped", "err", err)
			}
		})
		logger.Info("watching for new documents", "dir", cfg.IngestDir)

		if cfg.SeedDir != "" {
			wg.Go(func() {
				if err := ingest.Seed(ctx, cfg.SeedDir, cfg.SeedProject, queue, projects.New(pool), logger); err != nil && ctx.Err() == nil {
					logger.Error("seeding stopped", "dir", cfg.SeedDir, "err", err)
				}
			})
		}

		retriever = rag.New(embedder, store, rag.Options{
			MinScore: cfg.MinScore,
			Rewriter: rag.NewRewriter(client),
			Metrics:  searchMetrics,
		})
	}

	srv, err := web.New(client, embedder, retriever, web.Options{
		SystemPromptFile: cfg.SystemPromptFile,
		Store:            store,
		Queue:            sources,
		ProcessedDir:     cfg.ProcessedDir,
		ImagesDir:        cfg.ImageDir,
		HTTPAddr:         cfg.HTTPAddr,
		Keys:             keyStore,
		Projects:         projectStore,
		PublicRead:       cfg.PublicRead,
		ChatDisabled:     !cfg.ChatEnabled(),
		ChatTimeout:      cfg.ChatTimeout,
		RateLimitPerMin:  cfg.RateLimitPerMin,
		Logger:           logger,
		Metrics:          metrics,
	})
	if cfg.Mode == config.ModeServe {
		// The server is the whole process here, so a failure to start or
		// listen ends Run instead of leaving it idle.
		if err == nil {
			logger.Info("web chat ready", "url", "http://"+cfg.HTTPAddr+"/chat")
			err = srv.Run(ctx)
		}
		cancel()
		wg.Wait()
		if err != nil {
			return fmt.Errorf("web server: %w", err)
		}
		return nil
	}
	if err != nil {
		logger.Error("web server disabled", "err", err)
	} else {
		wg.Go(func() {
			if err := srv.Run(ctx); err != nil && ctx.Err() == nil {
				logger.Error("web server stopped", "err", err)
			}
		})
		logger.Info("web chat ready", "url", "http://"+cfg.HTTPAddr+"/chat")
	}

	replErr := chat.RunREPL(ctx, client, retriever, chat.Options{
		SystemPromptFile: cfg.SystemPromptFile,
	})

	cancel()
	wg.Wait()
	return replErr
}

// openDatabase returns (nil, nil) when DATABASE_URL is unset: retrieval
// is disabled, not broken.
func openDatabase(ctx context.Context, cfg config.Config) (*pgxpool.Pool, error) {
	if cfg.DatabaseURL == "" {
		return nil, nil
	}
	return db.Open(ctx, cfg.DatabaseURL, cfg.EmbeddingDim)
}

// warnRemovedSettings names settings that no longer do anything, so an
// operator doesn't believe they still apply. UPLOAD_API_KEY was the one
// shared upload key; scoped keys replace it. Ignoring it fails closed:
// on a public bind, uploads need a write key.
func warnRemovedSettings(logger *slog.Logger) {
	if os.Getenv("UPLOAD_API_KEY") != "" {
		logger.Warn("UPLOAD_API_KEY is no longer used; create a key with rag admin create-key")
	}
}
