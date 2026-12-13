package ingest

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"time"

	"github.com/fsnotify/fsnotify"
)

// debounceDelay coalesces the burst of Create/Write events an editor or
// copy produces into one ingest.
const debounceDelay = 500 * time.Millisecond

// Watch enqueues the files already in opts.SourceDir, then every file
// created or written there until ctx is cancelled, under its base name.
// A file the queue took is moved to opts.ProcessedDir; one it did not
// (unsupported, unreadable, or a queue error) stays, so it is not lost.
func Watch(ctx context.Context, opts Options, q Enqueuer, logger *slog.Logger) error {
	if filepath.Clean(opts.SourceDir) == filepath.Clean(opts.ProcessedDir) {
		return errors.New("source and processed directories must differ")
	}
	if err := os.MkdirAll(opts.SourceDir, 0o755); err != nil {
		return fmt.Errorf("create source dir: %w", err)
	}
	if err := os.MkdirAll(opts.ProcessedDir, 0o755); err != nil {
		return fmt.Errorf("create processed dir: %w", err)
	}

	w, err := fsnotify.NewWatcher()
	if err != nil {
		return fmt.Errorf("create watcher: %w", err)
	}
	defer w.Close()

	if err := w.Add(opts.SourceDir); err != nil {
		return fmt.Errorf("watch source dir: %w", err)
	}

	processedAbs, err := filepath.Abs(opts.ProcessedDir)
	if err != nil {
		return fmt.Errorf("resolve processed dir: %w", err)
	}

	handle := func(path string) {
		name := filepath.Base(path)
		if !IsSupported(name) {
			logger.ErrorContext(ctx, "ingest failed", "file", name, "err", fmt.Errorf("unsupported format: %s", filepath.Ext(name)))
			return
		}
		raw, err := os.ReadFile(path)
		if err != nil {
			logger.ErrorContext(ctx, "ingest failed", "file", name, "err", err)
			return
		}
		res, err := q.Enqueue(ctx, name, string(raw))
		if err != nil {
			logger.ErrorContext(ctx, "ingest failed", "file", name, "err", err)
			return
		}
		if err := os.Rename(path, filepath.Join(opts.ProcessedDir, name)); err != nil {
			logger.ErrorContext(ctx, "move to processed failed", "file", name, "err", err)
			return
		}
		logger.InfoContext(ctx, "queued for indexing", "file", name, "job_id", res.JobID, "unchanged", res.Unchanged)
	}

	entries, err := os.ReadDir(opts.SourceDir)
	if err != nil {
		return fmt.Errorf("read source dir: %w", err)
	}
	// Backlog files are ingested one at a time so a large drop doesn't
	// fan out into one embedding request per file at once.
	go func() {
		for _, e := range entries {
			if e.IsDir() || strings.HasPrefix(e.Name(), ".") {
				continue
			}
			handle(filepath.Join(opts.SourceDir, e.Name()))
		}
	}()

	var (
		timersMu sync.Mutex
		timers   = make(map[string]*time.Timer)
	)

	schedule := func(path string) {
		timersMu.Lock()
		defer timersMu.Unlock()
		if t, ok := timers[path]; ok {
			t.Reset(debounceDelay)
			return
		}

		timers[path] = time.AfterFunc(debounceDelay, func() {
			timersMu.Lock()
			delete(timers, path)
			timersMu.Unlock()
			handle(path)
		})
	}

	for {
		select {
		case <-ctx.Done():
			return nil
		case ev, ok := <-w.Events:
			if !ok {
				return nil
			}
			if ev.Op&(fsnotify.Create|fsnotify.Write) == 0 {
				continue
			}
			if !shouldProcess(ev.Name, processedAbs) {
				continue
			}
			schedule(ev.Name)
		case err, ok := <-w.Errors:
			if !ok {
				return nil
			}
			logger.ErrorContext(ctx, "watcher error", "err", err)
		}
	}
}

func shouldProcess(path, processedAbs string) bool {
	if strings.HasPrefix(filepath.Base(path), ".") {
		return false
	}
	info, err := os.Stat(path)
	if err != nil || info.IsDir() {
		return false
	}
	abs, err := filepath.Abs(path)
	if err != nil {
		return false
	}
	if processedAbs != "" && strings.HasPrefix(abs, processedAbs+string(filepath.Separator)) {
		return false
	}
	return true
}
