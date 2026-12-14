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
	"github.com/Hakim-CS/go-docs-rag/projects"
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

// fakeProjects records what Seed asks of the projects store. exists makes
// Create report the project as already there, as on every restart.
type fakeProjects struct {
	created []string
	set     map[string][]string
	exists  bool
}

func (p *fakeProjects) Create(_ context.Context, name string) error {
	p.created = append(p.created, name)
	if p.exists {
		return projects.ErrExists
	}
	return nil
}

func (p *fakeProjects) SetSources(_ context.Context, project string, sources []string) (projects.Counts, error) {
	if p.set == nil {
		p.set = map[string][]string{}
	}
	p.set[project] = slices.Clone(sources)
	return projects.Counts{Sources: len(sources)}, nil
}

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
	if err := Seed(context.Background(), dir, "std", q, &fakeProjects{}, quiet); err != nil {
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
	if err := Seed(context.Background(), dir, "std", q, &fakeProjects{}, slog.New(slog.NewJSONHandler(&buf, nil))); err != nil {
		t.Fatal(err)
	}
	for _, want := range []string{`"msg":"seeded"`, `"project":"std"`, `"queued":1`, `"unchanged":2`, `"failed":1`} {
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
	if err := Seed(context.Background(), dir, "std", q, &fakeProjects{}, quiet); err != nil {
		t.Fatal(err)
	}
	if got := q.names(); !slices.Equal(got, []string{"a.txt", "c.txt"}) {
		t.Fatalf("enqueued %v, want [a.txt c.txt]", got)
	}
}

// The seed's project is exactly the seeded files: a file removed from the
// seed folder leaves the project at the next start. A project that
// already exists (every restart) is fine.
func TestSeedSetsProjectToSeededFiles(t *testing.T) {
	dir := t.TempDir()
	writeFiles(t, dir, map[string]string{"a.txt": "alpha", "b.md": "beta", "c.pdf": "x"})
	q := newFakeEnqueuer()
	q.unchanged["a.txt"] = true
	p := &fakeProjects{exists: true}
	if err := Seed(context.Background(), dir, "std", q, p, quiet); err != nil {
		t.Fatal(err)
	}
	if !slices.Equal(p.created, []string{"std"}) {
		t.Errorf("Create calls = %v, want [std]", p.created)
	}
	if got, want := p.set["std"], []string{"a.txt", "b.md"}; !slices.Equal(got, want) {
		t.Errorf("std set to %v, want %v", got, want)
	}
}

// After a failed file, the seeded names are not the whole folder: setting
// them would drop the failed file from the project until the next start.
// The old set stays, and the next start tries again.
func TestSeedKeepsProjectWhenAFileFails(t *testing.T) {
	dir := t.TempDir()
	writeFiles(t, dir, map[string]string{"a.txt": "alpha", "b.txt": "beta"})
	q := newFakeEnqueuer()
	q.fail["b.txt"] = true
	p := &fakeProjects{}
	var buf bytes.Buffer
	if err := Seed(context.Background(), dir, "std", q, p, slog.New(slog.NewJSONHandler(&buf, nil))); err != nil {
		t.Fatal(err)
	}
	if p.set != nil {
		t.Errorf("SetSources called with %v after a failed file", p.set)
	}
	warned := slices.ContainsFunc(strings.Split(buf.String(), "\n"), func(line string) bool {
		return strings.Contains(line, `"level":"WARN"`) && strings.Contains(line, `"failed":1`)
	})
	if !warned {
		t.Errorf("no warning line with the failed count:\n%s", buf.String())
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
