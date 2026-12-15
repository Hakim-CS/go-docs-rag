package ingest

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"os"
	"path/filepath"
	"strings"
	"time"

	"github.com/Hakim-CS/go-docs-rag/jobs"
	"github.com/Hakim-CS/go-docs-rag/projects"
)

// Enqueuer records a text as the wanted version of a source and queues
// the work (jobs.Queue). It decides whether anything needs indexing.
type Enqueuer interface {
	Enqueue(ctx context.Context, name, text string) (jobs.Enqueued, error)
}

// ProjectSetter creates a project and replaces its set of sources
// (projects.Store).
type ProjectSetter interface {
	Create(ctx context.Context, name string) error
	SetSources(ctx context.Context, project string, sources []string) (projects.Counts, error)
}

// Seed enqueues every supported file directly in dir (not in subfolders)
// and leaves the files in place, unlike Watch. The queue skips a file
// already indexed with the same text and embedding scheme, so a restart
// queues only what changed. Sources are base names, as in Watch and the
// eval. A file that fails is logged and skipped.
//
// The files belong to project, which Seed creates if it is missing. When
// every file was enqueued, the project's set becomes exactly these files,
// so a file removed from dir leaves the project. After a failure the old
// set stays: the seeded names are not the whole folder, and the next
// start tries again.
func Seed(ctx context.Context, dir, project string, q Enqueuer, p ProjectSetter, logger *slog.Logger) error {
	entries, err := os.ReadDir(dir)
	if err != nil {
		return fmt.Errorf("read seed dir: %w", err)
	}
	if err := p.Create(ctx, project); err != nil && !errors.Is(err, projects.ErrExists) {
		return fmt.Errorf("create seed project: %w", err)
	}

	start := time.Now()
	var queued, unchanged, failed int
	var names []string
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
			names = append(names, name)
		default:
			queued++
			names = append(names, name)
		}
	}
	logger.InfoContext(ctx, "seeded", "dir", dir, "project", project, "queued", queued, "unchanged", unchanged,
		"failed", failed, "duration_ms", time.Since(start).Milliseconds())
	if failed > 0 {
		logger.WarnContext(ctx, "seed project not updated: some files failed", "project", project, "failed", failed)
		return nil
	}
	if _, err := p.SetSources(ctx, project, names); err != nil {
		return fmt.Errorf("set seed project: %w", err)
	}
	return nil
}
