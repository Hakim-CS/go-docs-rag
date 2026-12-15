package pgvector

import (
	"cmp"
	"context"
	"fmt"
	"math"
	"slices"
	"testing"

	"github.com/Hakim-CS/go-docs-rag/db"
	"github.com/Hakim-CS/go-docs-rag/db/dbtest"
	"github.com/Hakim-CS/go-docs-rag/vector"
)

// openFresh is a store on a new database of its own (embedding dimension
// 3), for tests that need sources and projects next to the chunks.
func openFresh(t *testing.T) *Store {
	t.Helper()
	pool, err := db.Open(context.Background(), dbtest.Fresh(t), 3)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(pool.Close)
	return New(pool)
}

// addSources creates an indexed sources row per name, as the queue would.
func addSources(t *testing.T, s *Store, names ...string) {
	t.Helper()
	for _, n := range names {
		if _, err := s.pool.Exec(context.Background(),
			`INSERT INTO sources (name, status) VALUES ($1, 'indexed')`, n); err != nil {
			t.Fatal(err)
		}
	}
}

// addProject creates project with the given sources as its set.
func addProject(t *testing.T, s *Store, project string, sources ...string) {
	t.Helper()
	ctx := context.Background()
	if _, err := s.pool.Exec(ctx, `INSERT INTO projects (name) VALUES ($1)`, project); err != nil {
		t.Fatal(err)
	}
	if _, err := s.pool.Exec(ctx, `
		INSERT INTO project_sources (project_id, source_id)
		SELECT p.id, s.id FROM projects p, sources s
		WHERE p.name = $1 AND s.name = ANY($2)`, project, sources); err != nil {
		t.Fatal(err)
	}
}

func vec3(x, y, z float32) []float32 { return []float32{x, y, z} }

func ids(rs []vector.Result) []string {
	var out []string
	for _, r := range rs {
		out = append(out, r.ID)
	}
	return out
}

// A chunk is linked to its source's row when there is one; image chunks,
// indexed without the queue, have none.
func TestReplaceSourceLinksChunksToItsSource(t *testing.T) {
	s := openFresh(t)
	ctx := context.Background()
	addSources(t, s, "a.txt")
	a := []vector.Document{
		{ID: "a.txt#0", Content: "a0", Metadata: map[string]string{"source": "a.txt"}, Embedding: vec3(1, 0, 0)},
		{ID: "a.txt#1", Content: "a1", Metadata: map[string]string{"source": "a.txt"}, Embedding: vec3(0, 1, 0)},
	}
	if err := s.ReplaceSource(ctx, "a.txt", a); err != nil {
		t.Fatal(err)
	}
	img := []vector.Document{{ID: "img.png#0", Content: "a cat", Metadata: map[string]string{"source": "img.png"}, Embedding: vec3(0, 0, 1)}}
	if err := s.ReplaceSource(ctx, "img.png", img); err != nil {
		t.Fatal(err)
	}

	rows, err := s.pool.Query(ctx, `
		SELECT d.id, coalesce(src.name, '')
		FROM documents d LEFT JOIN sources src ON src.id = d.source_id
		ORDER BY d.id`)
	if err != nil {
		t.Fatal(err)
	}
	defer rows.Close()
	got := map[string]string{}
	for rows.Next() {
		var id, source string
		if err := rows.Scan(&id, &source); err != nil {
			t.Fatal(err)
		}
		got[id] = source
	}
	if err := rows.Err(); err != nil {
		t.Fatal(err)
	}
	want := map[string]string{"a.txt#0": "a.txt", "a.txt#1": "a.txt", "img.png#0": ""}
	for id, src := range want {
		if got[id] != src {
			t.Errorf("%s linked to %q, want %q", id, got[id], src)
		}
	}
}

// A project search sees only the project's chunks; "" sees every chunk;
// an unknown project sees none.
func TestQueryFiltersByProject(t *testing.T) {
	s := openFresh(t)
	ctx := context.Background()
	addSources(t, s, "a.txt", "b.txt")
	for _, d := range []vector.Document{
		{ID: "a.txt#0", Content: "a", Metadata: map[string]string{"source": "a.txt"}, Embedding: vec3(1, 0, 0)},
		{ID: "b.txt#0", Content: "b", Metadata: map[string]string{"source": "b.txt"}, Embedding: vec3(0.9, 0.1, 0)},
	} {
		if err := s.ReplaceSource(ctx, d.Metadata["source"], []vector.Document{d}); err != nil {
			t.Fatal(err)
		}
	}
	addProject(t, s, "A", "a.txt")
	addProject(t, s, "B", "b.txt")

	for _, c := range []struct {
		project string
		want    []string
	}{
		{"A", []string{"a.txt#0"}},
		{"B", []string{"b.txt#0"}},
		{"", []string{"a.txt#0", "b.txt#0"}},
		{"nope", nil},
	} {
		got, err := s.Query(ctx, vec3(1, 0, 0), 5, c.project)
		if err != nil {
			t.Fatal(err)
		}
		if !slices.Equal(ids(got), c.want) {
			t.Errorf("Query(project %q) = %v, want %v", c.project, ids(got), c.want)
		}
	}
}

// Search must be exact: the top 5 equal a brute-force cosine computed here,
// with and without a project.
//
// The data is a case an HNSW index gets wrong. 30000 chunks (enough for
// the planner to prefer such an index) are spread evenly over a sphere (a
// Fibonacci spiral), and the small project's 10 chunks are inserted first.
// In an HNSW graph they are the first nodes, the long links to them are
// pruned as the big project grows, and then no scan reaches them. Adding
// an approximate index back to documents should fail here.
func TestQueryMatchesBruteForce(t *testing.T) {
	s := openFresh(t)
	ctx := context.Background()
	addSources(t, s, "big.txt", "small.txt")

	const n = 30000
	points := make([][]float32, n)
	golden := math.Pi * (3 - math.Sqrt(5))
	for i := range n {
		y := 1 - 2*(float64(i)+0.5)/n
		r := math.Sqrt(1 - y*y)
		points[i] = vec3(float32(r*math.Cos(golden*float64(i))), float32(y), float32(r*math.Sin(golden*float64(i))))
	}
	far := vec3(1, 0, 0)
	byDistance := make([]int, n)
	for i := range byDistance {
		byDistance[i] = i
	}
	slices.SortFunc(byDistance, func(a, b int) int { return cmp.Compare(points[b][0], points[a][0]) })
	// About 3000 chunks of the big project are nearer to far than these.
	smallRows := byDistance[3000:3010]

	var big, small []vector.Document
	for i, p := range points {
		src, docs := "big.txt", &big
		if slices.Contains(smallRows, i) {
			src, docs = "small.txt", &small
		}
		*docs = append(*docs, vector.Document{
			ID: fmt.Sprintf("%s#%d", src, i), Content: src,
			Metadata: map[string]string{"source": src}, Embedding: p,
		})
	}
	if err := s.ReplaceSource(ctx, "small.txt", small); err != nil {
		t.Fatal(err)
	}
	if err := s.ReplaceSource(ctx, "big.txt", big); err != nil {
		t.Fatal(err)
	}
	addProject(t, s, "big", "big.txt")
	addProject(t, s, "small", "small.txt")
	if _, err := s.pool.Exec(ctx, `ANALYZE`); err != nil {
		t.Fatal(err)
	}

	for _, c := range []struct {
		name, project string
		query         []float32
		docs          []vector.Document
	}{
		{"no project, next to a small chunk", "", points[smallRows[5]], append(slices.Clone(big), small...)},
		{"small project, far from the question", "small", far, small},
		{"big project", "big", far, big},
	} {
		got, err := s.Query(ctx, c.query, 5, c.project)
		if err != nil {
			t.Fatal(err)
		}
		var scores []float64
		for _, r := range got {
			scores = append(scores, float64(r.Score))
		}
		want := bruteForceTop(c.query, c.docs, 5)
		// Scores, not ids: equal scores are equal results up to ties.
		if !slices.EqualFunc(scores, want, func(a, b float64) bool { return math.Abs(a-b) < 1e-6 }) {
			t.Errorf("%s: scores %.6f, want %.6f (got %v)", c.name, scores, want, ids(got))
		}
	}
}

// bruteForceTop is the k best cosine similarities of docs to query. All
// vectors are unit length, so the dot product is the cosine.
func bruteForceTop(query []float32, docs []vector.Document, k int) []float64 {
	scores := make([]float64, len(docs))
	for i, d := range docs {
		for j := range query {
			scores[i] += float64(query[j]) * float64(d.Embedding[j])
		}
	}
	slices.SortFunc(scores, func(a, b float64) int { return cmp.Compare(b, a) })
	return scores[:k]
}
