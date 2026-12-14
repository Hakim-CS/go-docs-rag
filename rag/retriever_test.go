package rag

import (
	"context"
	"github.com/Hakim-CS/go-docs-rag/llm"
	"github.com/Hakim-CS/go-docs-rag/vector"
	"slices"
	"testing"
)

type stubEmbedder struct{}

func (stubEmbedder) EmbedDocuments(_ context.Context, texts []string) ([][]float32, error) {
	return make([][]float32, len(texts)), nil
}
func (stubEmbedder) EmbedQuery(context.Context, string) ([]float32, error) { return []float32{1}, nil }
func (stubEmbedder) Scheme() string                                        { return "stub" }

type stubStore struct{ hits []vector.Result }

func (stubStore) ReplaceSource(context.Context, string, []vector.Document) error { return nil }
func (s stubStore) Query(context.Context, []float32, int, string) ([]vector.Result, error) {
	return s.hits, nil
}
func (stubStore) Ping(context.Context) error { return nil }

func hit(id string, score float32) vector.Result {
	return vector.Result{Document: vector.Document{ID: id}, Score: score}
}

// MinScore decides whether the question is in scope at all, from its best
// hit. It must not drop weak hits next to a strong one: a hybrid ranker's
// keyword-only matches have a low cosine score but belong in the context.
func TestSearchGatesOnBestHit(t *testing.T) {
	for _, tc := range []struct {
		name string
		hits []vector.Result
		want []string
	}{
		{"best hit passes: keep every hit", []vector.Result{hit("a", 0.7), hit("b", 0.4)}, []string{"a", "b"}},
		{"best hit need not come first", []vector.Result{hit("a", 0.4), hit("b", 0.7)}, []string{"a", "b"}},
		{"best hit fails: nothing", []vector.Result{hit("a", 0.5), hit("b", 0.4)}, nil},
		{"no hits", nil, nil},
	} {
		t.Run(tc.name, func(t *testing.T) {
			r := New(stubEmbedder{}, stubStore{hits: tc.hits}, Options{MinScore: 0.6})
			got, err := r.Search(context.Background(), []llm.Message{{Role: "user", Content: "q"}})
			if err != nil {
				t.Fatal(err)
			}
			var ids []string
			for _, h := range got {
				ids = append(ids, h.ChunkID)
			}
			if !slices.Equal(ids, tc.want) {
				t.Fatalf("got %q, want %q", ids, tc.want)
			}
		})
	}
}

// scopeStore records the project and the hit count Search asked for.
type scopeStore struct {
	stubStore
	project string
	asked   int
}

func (s *scopeStore) Query(ctx context.Context, v []float32, k int, project string) ([]vector.Result, error) {
	s.project, s.asked = project, k
	return s.hits[:min(k, len(s.hits))], nil
}

// The scoped copy searches only its project; the retriever it came from
// still searches everything.
func TestWithScopeSearchesOnlyThatProject(t *testing.T) {
	store := &scopeStore{stubStore: stubStore{hits: []vector.Result{hit("a", 0.9)}}}
	r := New(stubEmbedder{}, store, Options{})
	history := []llm.Message{{Role: "user", Content: "q"}}

	if _, err := r.WithScope("std", 0).Search(context.Background(), history); err != nil {
		t.Fatal(err)
	}
	if store.project != "std" {
		t.Errorf("scoped search asked for project %q, want std", store.project)
	}
	if _, err := r.Search(context.Background(), history); err != nil {
		t.Fatal(err)
	}
	if store.project != "" {
		t.Errorf("original retriever asked for project %q, want \"\" (everything)", store.project)
	}
}

// topK <= 0 keeps the retriever's value. With a reranker the store is
// asked for the wider candidate list, as New computes it.
func TestWithScopeChangesTopK(t *testing.T) {
	var hits []vector.Result
	for i := range 40 {
		hits = append(hits, hitWithContent(string(rune('a'+i)), 0.9))
	}
	store := &scopeStore{stubStore: stubStore{hits: hits}}
	r := New(stubEmbedder{}, store, Options{TopK: 5})
	if got := searchIDs(t, r.WithScope("", 3)); len(got) != 3 || store.asked != 3 {
		t.Errorf("WithScope(3): %d hits, store asked for %d; want 3 and 3", len(got), store.asked)
	}
	if got := searchIDs(t, r.WithScope("", 0)); len(got) != 5 || store.asked != 5 {
		t.Errorf("WithScope(0): %d hits, store asked for %d; want 5 and 5", len(got), store.asked)
	}

	var calls int
	rr := New(stubEmbedder{}, store, Options{TopK: 5, Candidates: 20, Reranker: scoreByID(map[string]float64{}, &calls)})
	if got := searchIDs(t, rr.WithScope("", 30)); len(got) != 30 || store.asked != 30 {
		t.Errorf("reranked WithScope(30): %d hits, store asked for %d; want 30 and 30", len(got), store.asked)
	}
	if searchIDs(t, rr.WithScope("", 3)); store.asked != 20 {
		t.Errorf("reranked WithScope(3): store asked for %d, want the 20 candidates", store.asked)
	}
}
