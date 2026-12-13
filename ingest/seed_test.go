package ingest

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"log/slog"
	"maps"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"sync"
	"testing"

	"github.com/Hakim-CS/go-docs-rag/jobs"
)

// fakeEnqueuer records the texts it is given. Names in unchanged are
// reported as already indexed; names in fail return an error.
type fakeEnqueuer struct {
	mu        sync.Mutex
	texts     map[string]string
	attempts  map[string]int
	unchanged map[string]bool
	fail      map[string]bool
}

func newFakeEnqueuer() *fakeEnqueuer {
	return &fakeEnqueuer{texts: map[string]string{}, attempts: map[string]int{}, unchanged: map[string]bool{}, fail: map[string]bool{}}
}

func (q *fakeEnqueuer) Enqueue(_ context.Context, name, text string) (jobs.Enqueued, error) {
	q.mu.Lock()
	defer q.mu.Unlock()
	q.attempts[name]++
	if q.fail[name] {
		return jobs.Enqueued{}, errors.New("database is down")
	}
	q.texts[name] = text
	if q.unchanged[name] {
		return jobs.Enqueued{SourceID: 1, Unchanged: true}, nil
	}
	return jobs.Enqueued{SourceID: 1, JobID: int64(len(q.texts))}, nil
}

func (q *fakeEnqueuer) attempted(name string) bool {
	q.mu.Lock()
	defer q.mu.Unlock()
	return q.attempts[name] > 0
}

func (q *fakeEnqueuer) names() []string {
	q.mu.Lock()
	defer q.mu.Unlock()
	return slices.Sorted(maps.Keys(q.texts))
}

var quiet = slog.New(slog.DiscardHandler)

func writeFiles(t *testing.T, dir string, files map[string]string) {
	t.Helper()
	for name, content := range files {
		if err := os.WriteFile(filepath.Join(dir, name), []byte(content), 0o644); err != nil {
			t.Fatal(err)
		}
	}
}

// Supported files are enqueued under their base name, as the eval and
// the watcher name them, and stay where they are. Hidden, unsupported and
// nested files are ignored.
func TestSeedEnqueuesEachSupportedFile(t *testing.T) {
	dir := t.TempDir()
	writeFiles(t, dir, map[string]string{"a.txt": "alpha", "b.md": "beta", ".hidden.txt": "x", "c.pdf": "x"})
	if err := os.Mkdir(filepath.Join(dir, "sub"), 0o755); err != nil {
		t.Fatal(err)
	}
	writeFiles(t, filepath.Join(dir, "sub"), map[string]string{"d.txt": "delta"})

	q := newFakeEnqueuer()
	if err := Seed(context.Background(), dir, q, quiet); err != nil {
		t.Fatal(err)
	}
	if got := q.names(); !slices.Equal(got, []string{"a.txt", "b.md"}) {
		t.Fatalf("enqueued %v, want [a.txt b.md]", got)
	}
	if q.texts["a.txt"] != "alpha" || q.texts["b.md"] != "beta" {
		t.Fatalf("texts = %v", q.texts)
	}
	for _, name := range []string{"a.txt", "b.md"} {
		if _, err := os.Stat(filepath.Join(dir, name)); err != nil {
			t.Errorf("%s was moved or removed: %v", name, err)
		}
	}
}

// The startup line tells how much work the seed queued: after a restart
// with the same files, none.
func TestSeedCountsUnchangedFiles(t *testing.T) {
	dir := t.TempDir()
	writeFiles(t, dir, map[string]string{"a.txt": "alpha", "b.txt": "beta", "c.txt": "gamma", "d.txt": "delta"})
	q := newFakeEnqueuer()
	q.unchanged["a.txt"], q.unchanged["b.txt"] = true, true
	q.fail["d.txt"] = true

	var buf bytes.Buffer
	if err := Seed(context.Background(), dir, q, slog.New(slog.NewJSONHandler(&buf, nil))); err != nil {
		t.Fatal(err)
	}
	for _, want := range []string{`"msg":"seeded"`, `"queued":1`, `"unchanged":2`, `"failed":1`} {
		if !strings.Contains(buf.String(), want) {
			t.Errorf("log has no %s:\n%s", want, buf.String())
		}
	}
}

// One file that can't be enqueued does not stop the others.
func TestSeedContinuesAfterAFailedFile(t *testing.T) {
	dir := t.TempDir()
	writeFiles(t, dir, map[string]string{"a.txt": "alpha", "b.txt": "beta", "c.txt": "gamma"})
	q := newFakeEnqueuer()
	q.fail["b.txt"] = true
	if err := Seed(context.Background(), dir, q, quiet); err != nil {
		t.Fatal(err)
	}
	if got := q.names(); !slices.Equal(got, []string{"a.txt", "c.txt"}) {
		t.Fatalf("enqueued %v, want [a.txt c.txt]", got)
	}
}

// Every chunk records a hash of the indexed text, the same one the queue
// stores for the source (jobs.ContentHash).
func TestIndexRecordsContentHash(t *testing.T) {
	store := &recordingStore{}
	if _, err := index(context.Background(), "a.txt", "hello", nil, Options{}, fakeEmbedder{"m"}, store); err != nil {
		t.Fatal(err)
	}
	sum := sha256.Sum256([]byte("hello"))
	if got := store.docs[0].Metadata["content_sha256"]; got != hex.EncodeToString(sum[:]) {
		t.Fatalf("content_sha256 = %q, want sha256 of the text", got)
	}
}
