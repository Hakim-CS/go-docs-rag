package ingest

import (
	"context"
	"fmt"
	"log/slog"
	"os"
	"path/filepath"
	"strings"
	"time"

	"github.com/Hakim-CS/go-docs-rag/jobs"
)

// Enqueuer records a text as the wanted version of a source and queues
// the work (jobs.Queue). It decides whether anything needs indexing.
type Enqueuer interface {
	Enqueue(ctx context.Context, name, text string) (jobs.Enqueued, error)
}

// Seed enqueues every supported file directly in dir (not in subfolders)
// and leaves the files in place, unlike Watch. The queue skips a file
// already indexed with the same text and embedding scheme, so a restart
// queues only what changed. Sources are base names, as in Watch and the
// eval. A file that fails is logged and skipped; Seed returns an error
// only if it cannot list dir.
func Seed(ctx context.Context, dir string, q Enqueuer, logger *slog.Logger) error {
	entries, err := os.ReadDir(dir)
	if err != nil {
		return fmt.Errorf("read seed dir: %w", err)
	}

	start := time.Now()
	var queued, unchanged, failed int
	for _, e := range entries {
		name := e.Name()
		if e.IsDir() || strings.HasPrefix(name, ".") || !IsSupported(name) {
			continue
		}
		if err := ctx.Err(); err != nil {
			return err
		}
		raw, err := os.ReadFile(filepath.Join(dir, name))
		if err != nil {
			logger.ErrorContext(ctx, "seed file failed", "file", name, "err", err)
			failed++
			continue
		}
		res, err := q.Enqueue(ctx, name, string(raw))
		switch {
		case err != nil:
			logger.ErrorContext(ctx, "seed file failed", "file", name, "err", err)
			failed++
		case res.Unchanged:
			unchanged++
		default:
			queued++
		}
	}
	logger.InfoContext(ctx, "seeded", "dir", dir, "queued", queued, "unchanged", unchanged, "failed", failed,
		"duration_ms", time.Since(start).Milliseconds())
	return nil
}
