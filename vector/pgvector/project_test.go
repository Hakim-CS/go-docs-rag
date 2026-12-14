package pgvector

import (
	"cmp"
	"context"
	"fmt"
	"math"
	"slices"
	"strings"
	"testing"

	"github.com/Hakim-CS/go-docs-rag/db"
	"github.com/Hakim-CS/go-docs-rag/db/dbtest"
	"github.com/Hakim-CS/go-docs-rag/vector"
	"github.com/pgvector/pgvector-go"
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
// an unknown project sees none. The exact path (the eval's ground truth)
// filters the same way.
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

	for _, q := range []struct {
		name  string
		query func(context.Context, []float32, int, string) ([]vector.Result, error)
	}{{"Query", s.Query}, {"QueryExact", s.QueryExact}} {
		for _, c := range []struct {
			project string
			want    []string
		}{
			{"A", []string{"a.txt#0"}},
			{"B", []string{"b.txt#0"}},
			{"", []string{"a.txt#0", "b.txt#0"}},
			{"nope", nil},
		} {
			got, err := q.query(ctx, vec3(1, 0, 0), 5, c.project)
			if err != nil {
				t.Fatal(err)
			}
			if !slices.Equal(ids(got), c.want) {
				t.Errorf("%s(project %q) = %v, want %v", q.name, c.project, ids(got), c.want)
			}
		}
	}
}

// A small project whose chunks are not among the HNSW scan's first
// ef_search (800) candidates: about 3000 chunks of another project are
// nearer to the question. The project filter runs after the scan, so
// without iterative scans the search finds none of them.
//
// The points are spread evenly over a sphere (a Fibonacci spiral), and
// the small project gets the ones at distance ranks 3000-3009. With
// separate tight clusters instead, HNSW kept too few links between them,
// and the scan missed the small cluster in 2 of 6 index builds whatever
// the settings.
// The planner must choose the HNSW index for this to test anything (with
// few rows it reads the project's chunks through documents_source_id,
// which is exact), hence 30000 chunks and the EXPLAIN check.
func TestFilteredQueryFindsSmallProjectFarFromQuery(t *testing.T) {
	s := openFresh(t)
	ctx := context.Background()
	addSources(t, s, "big.txt", "small.txt")
	// Building the graph once after the insert is much faster than
	// growing it row by row (this test's own database).
	if _, err := s.pool.Exec(ctx, `DROP INDEX documents_embedding_idx`); err != nil {
		t.Fatal(err)
	}

	const n = 30000
	query := vec3(1, 0, 0)
	points := make([][]float32, n)
	golden := math.Pi * (3 - math.Sqrt(5))
	for i := range n {
		y := 1 - 2*(float64(i)+0.5)/n
		r := math.Sqrt(1 - y*y)
		points[i] = vec3(float32(r*math.Cos(golden*float64(i))), float32(y), float32(r*math.Sin(golden*float64(i))))
	}
	byDistance := make([]int, n)
	for i := range byDistance {
		byDistance[i] = i
	}
	// Nearest to the query first: the largest x.
	slices.SortFunc(byDistance, func(a, b int) int { return cmp.Compare(points[b][0], points[a][0]) })
	inSmall := map[int]bool{}
	for _, i := range byDistance[3000:3010] {
		inSmall[i] = true
	}
	var big, small []vector.Document
	for i, p := range points {
		src, docs := "big.txt", &big
		if inSmall[i] {
			src, docs = "small.txt", &small
		}
		*docs = append(*docs, vector.Document{
			ID: fmt.Sprintf("%s#%d", src, i), Content: src,
			Metadata: map[string]string{"source": src}, Embedding: p,
		})
	}
	// The big project first. Inserted the other way round, the 10 small
	// chunks are the first nodes of an empty graph, scattered far apart;
	// HNSW later prunes the long links to them, nothing links to them any
	// more, and no scan finds them (4 of 4 runs, with a bulk build and
	// with row-by-row inserts). That is a property of the graph, not of
	// the filter, and the real-data check measures it.
	if err := s.ReplaceSource(ctx, "big.txt", big); err != nil {
		t.Fatal(err)
	}
	if err := s.ReplaceSource(ctx, "small.txt", small); err != nil {
		t.Fatal(err)
	}
	if _, err := s.pool.Exec(ctx, `CREATE INDEX documents_embedding_idx ON documents USING hnsw (embedding vector_cosine_ops)`); err != nil {
		t.Fatal(err)
	}
	addProject(t, s, "big", "big.txt")
	addProject(t, s, "small", "small.txt")
	if _, err := s.pool.Exec(ctx, `ANALYZE`); err != nil {
		t.Fatal(err)
	}

	var plan strings.Builder
	rows, err := s.pool.Query(ctx, "EXPLAIN "+queryProject, pgvector.NewVector(query), 5, "small")
	if err != nil {
		t.Fatal(err)
	}
	for rows.Next() {
		var line string
		if err := rows.Scan(&line); err != nil {
			t.Fatal(err)
		}
		plan.WriteString(line + "\n")
	}
	if err := rows.Err(); err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(plan.String(), "documents_embedding_idx") {
		t.Fatalf("the planner did not use the HNSW index, so this test checks nothing:\n%s", plan.String())
	}

	got, err := s.Query(ctx, query, 5, "small")
	if err != nil {
		t.Fatal(err)
	}
	want, err := s.QueryExact(ctx, query, 5, "small")
	if err != nil {
		t.Fatal(err)
	}
	for _, r := range got {
		if r.Metadata["source"] != "small.txt" {
			t.Fatalf("Query(small) returned %s, a chunk of another project", r.ID)
		}
	}
	if len(got) != 5 || !slices.Equal(ids(got), ids(want)) {
		t.Fatalf("Query(small) = %v, want the exact top 5 %v", ids(got), ids(want))
	}
}
