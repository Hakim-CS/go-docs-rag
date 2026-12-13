package ingest

import (
	"context"
	"os"
	"path/filepath"
	"slices"
	"testing"
	"time"
)

// watch runs Watch on fresh in and out folders until the test ends.
func watch(t *testing.T, q Enqueuer, backlog map[string]string) (in, out string) {
	t.Helper()
	in, out = t.TempDir(), t.TempDir()
	writeFiles(t, in, backlog)
	ctx, cancel := context.WithCancel(context.Background())
	done := make(chan error, 1)
	go func() { done <- Watch(ctx, Options{SourceDir: in, ProcessedDir: out}, q, quiet) }()
	t.Cleanup(func() {
		cancel()
		if err := <-done; err != nil {
			t.Errorf("Watch: %v", err)
		}
	})
	return in, out
}

func exists(path string) bool {
	_, err := os.Stat(path)
	return err == nil
}

// Files already in the folder and files dropped in later are enqueued
// under their base name, then moved out. An unsupported file is left.
func TestWatchEnqueuesThenMovesFile(t *testing.T) {
	q := newFakeEnqueuer()
	// "0.pdf" sorts first, so the backlog has passed it once a.txt moved.
	in, out := watch(t, q, map[string]string{"0.pdf": "x", "a.txt": "alpha"})
	waitFor(t, "a.txt to move", func() bool { return exists(filepath.Join(out, "a.txt")) })

	writeFiles(t, in, map[string]string{"b.md": "beta"})
	waitFor(t, "b.md to move", func() bool { return exists(filepath.Join(out, "b.md")) })

	if got := q.names(); !slices.Equal(got, []string{"a.txt", "b.md"}) {
		t.Fatalf("enqueued %v, want [a.txt b.md]", got)
	}
	if q.texts["a.txt"] != "alpha" || q.texts["b.md"] != "beta" {
		t.Fatalf("texts = %v", q.texts)
	}
	if exists(filepath.Join(in, "a.txt")) || exists(filepath.Join(in, "b.md")) {
		t.Fatal("an enqueued file is still in the watched folder")
	}
	if !exists(filepath.Join(in, "0.pdf")) {
		t.Fatal("the unsupported file was moved")
	}
}

// A file the queue did not take stays, so it is not lost: the next start
// (or a new write) tries it again.
func TestWatchKeepsFileWhenEnqueueFails(t *testing.T) {
	q := newFakeEnqueuer()
	q.fail["a.txt"] = true
	in, out := watch(t, q, map[string]string{"a.txt": "alpha"})
	waitFor(t, "the enqueue attempt", func() bool { return q.attempted("a.txt") })
	time.Sleep(50 * time.Millisecond) // give a wrong move time to happen

	if !exists(filepath.Join(in, "a.txt")) || exists(filepath.Join(out, "a.txt")) {
		t.Fatal("a file the queue refused was moved")
	}
}
