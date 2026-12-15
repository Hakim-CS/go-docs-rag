package ingest

import (
	"context"
	"log/slog"
	"testing"
	"time"

	"github.com/Hakim-CS/go-docs-rag/db"
	"github.com/Hakim-CS/go-docs-rag/db/dbtest"
	"github.com/Hakim-CS/go-docs-rag/jobs"
	"github.com/Hakim-CS/go-docs-rag/llm"
	"github.com/Hakim-CS/go-docs-rag/projects"
	"github.com/Hakim-CS/go-docs-rag/rag"
	"github.com/Hakim-CS/go-docs-rag/vector/pgvector"
)

// The whole path on a real database: enqueue → a worker claims, embeds
// and completes → the source is indexed and its chunk is found.
func TestQueuedTextBecomesSearchable(t *testing.T) {
	ctx := context.Background()
	pool, err := db.Open(ctx, dbtest.Fresh(t), 3)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(pool.Close)
	q := jobs.NewQueue(pool, quickEmbed.Scheme())

	if _, err := q.Enqueue(ctx, "a.txt", "hello world"); err != nil {
		t.Fatal(err)
	}
	w := NewWorker(q, quickEmbed, slog.New(slog.DiscardHandler), nil)
	w.idlePoll = 10 * time.Millisecond
	start(t, w)

	waitFor(t, "the source to be indexed", func() bool {
		st, err := q.Status(ctx, "a.txt")
		return err == nil && st.Status == "indexed"
	})
	hits, err := pgvector.New(pool).Query(ctx, []float32{1, 0, 0}, 1, "")
	if err != nil {
		t.Fatal(err)
	}
	if len(hits) != 1 || hits[0].Content != "hello world" || hits[0].Metadata["source"] != "a.txt" {
		t.Fatalf("Query = %+v, want the chunk of a.txt", hits)
	}
	// Indexed under the queue's scheme: the same text again is a no-op.
	if e, err := q.Enqueue(ctx, "a.txt", "hello world"); err != nil || !e.Unchanged {
		t.Fatalf("re-enqueue = %+v, %v; want Unchanged", e, err)
	}
}

// The push path on a real database: enqueue a package → a worker indexes
// it → it joins a project → a search of that project returns its chunk
// with the package it came from.
func TestPushedPackageBecomesSearchableInItsProject(t *testing.T) {
	ctx := context.Background()
	pool, err := db.Open(ctx, dbtest.Fresh(t), 3)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(pool.Close)
	embedder := unitEmbedder{quickEmbed}
	q := jobs.NewQueue(pool, embedder.Scheme())
	pkg := jobs.Package{Module: "example.com/m", Version: "v1.2.3", Path: "example.com/m/sub"}
	if _, err := q.EnqueuePackage(ctx, pkg, "package sub has Frob"); err != nil {
		t.Fatal(err)
	}
	if _, err := q.Enqueue(ctx, "other.txt", "not in the project"); err != nil {
		t.Fatal(err)
	}
	w := NewWorker(q, embedder, slog.New(slog.DiscardHandler), nil)
	w.idlePoll = 10 * time.Millisecond
	start(t, w)
	for _, name := range []string{pkg.Name(), "other.txt"} {
		waitFor(t, name+" to be indexed", func() bool {
			st, err := q.Status(ctx, name)
			return err == nil && st.Status == "indexed"
		})
	}

	ps := projects.New(pool)
	if err := ps.Create(ctx, "team-a"); err != nil {
		t.Fatal(err)
	}
	if c, err := ps.SetSources(ctx, "team-a", []string{pkg.Name()}); err != nil || c != (projects.Counts{Sources: 1}) {
		t.Fatalf("SetSources = %+v, %v; want 1 source, all indexed", c, err)
	}
	hits, err := rag.New(embedder, pgvector.New(pool), rag.Options{}).WithScope("team-a", 5).
		Search(ctx, []llm.Message{{Role: "user", Content: "frob"}})
	if err != nil || len(hits) != 1 {
		t.Fatalf("Search = %+v, %v; want only the package's chunk", hits, err)
	}
	h := hits[0]
	if h.Source != pkg.Name() || h.Module != pkg.Module || h.Version != pkg.Version || h.Package != pkg.Path {
		t.Errorf("hit = %+v, want the package's fields", h)
	}
}

// unitEmbedder gives queries the vector embedFunc gives documents.
type unitEmbedder struct{ embedFunc }

func (unitEmbedder) EmbedQuery(context.Context, string) ([]float32, error) {
	return []float32{1, 0, 0}, nil
}
