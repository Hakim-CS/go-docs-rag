package ingest

import (
	"context"
	"log/slog"
	"testing"
	"time"

	"github.com/Hakim-CS/go-docs-rag/db"
	"github.com/Hakim-CS/go-docs-rag/db/dbtest"
	"github.com/Hakim-CS/go-docs-rag/jobs"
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
