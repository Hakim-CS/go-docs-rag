package web

import (
	"cmp"
	"context"
	"encoding/json"
	"errors"
	"log/slog"
	"maps"
	"net/http"
	"net/http/httptest"
	"net/url"
	"slices"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/Hakim-CS/go-docs-rag/config"
	"github.com/Hakim-CS/go-docs-rag/llm"
	"github.com/Hakim-CS/go-docs-rag/projects"
	"github.com/Hakim-CS/go-docs-rag/rag"
	"github.com/Hakim-CS/go-docs-rag/vector"
)

// testFloor is the relevance floor of the search tests' retriever.
const testFloor = 0.5

// chunk is one chunk of chunkStore, with the score every query gives it.
type chunk struct {
	project, source, id, text string
	score                     float32
	meta                      map[string]string // besides source
}

// testChunks holds two projects. std's best chunk outscores team-a's, and
// std has more chunks than the default k.
var testChunks = []chunk{
	{"std", "sync.txt", "sync.txt#0", "func (m *Mutex) Lock()", 0.9, nil},
	{"team-a", "acme.txt", "acme.txt#0", "func Retry(n int)", 0.8, nil},
	{"std", "io.txt", "io.txt#3", "func Copy(dst Writer, src Reader)", 0.7, nil},
	{"team-a", "acme.txt", "acme.txt#1", "type Backoff struct", 0.6, nil},
	{"std", "os.txt", "os.txt#1", "func Exit(code int)", 0.3, nil},
	{"std", "fmt.txt", "fmt.txt#2", "func Println(a ...any)", 0.2, nil},
}

// chunkStore is a vector.Store that answers every query with its chunks,
// best first, filtered by project as the real store does.
type chunkStore struct {
	chunks []chunk
	err    error
	block  bool // Query waits for its context to end
	panics bool // the first Query panics

	queries atomic.Int32
}

func (c *chunkStore) ReplaceSource(context.Context, string, []vector.Document) error { return nil }
func (c *chunkStore) Ping(context.Context) error                                     { return nil }

func (c *chunkStore) Query(ctx context.Context, _ []float32, k int, project string) ([]vector.Result, error) {
	if c.queries.Add(1) == 1 && c.panics {
		panic("boom")
	}
	if c.block {
		<-ctx.Done()
		return nil, ctx.Err()
	}
	if c.err != nil {
		return nil, c.err
	}
	sorted := slices.Clone(c.chunks)
	slices.SortStableFunc(sorted, func(a, b chunk) int { return cmp.Compare(b.score, a.score) })
	var out []vector.Result
	for _, ch := range sorted {
		if project != "" && ch.project != project {
			continue
		}
		meta := map[string]string{"source": ch.source}
		maps.Copy(meta, ch.meta)
		out = append(out, vector.Result{
			Document: vector.Document{ID: ch.id, Content: ch.text, Metadata: meta},
			Score:    ch.score,
		})
	}
	return out[:min(k, len(out))], nil
}

// searchServer is a loopback server whose retriever searches store with
// the floor testFloor and the real rewriter. Its chat model counts the
// calls it gets and fails each one.
func searchServer(t *testing.T, store vector.Store, opts Options) (http.Handler, *atomic.Int32) {
	t.Helper()
	calls := &atomic.Int32{}
	model := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		calls.Add(1)
		http.Error(w, "no model in this test", http.StatusInternalServerError)
	}))
	t.Cleanup(model.Close)
	client := llm.New(config.Config{BaseURL: model.URL, APIKey: "test", Model: "m"})
	retriever := rag.New(fixedEmbedder{}, store, rag.Options{MinScore: testFloor, Rewriter: rag.NewRewriter(client)})
	opts.HTTPAddr = loopbackAddr
	if opts.Projects == nil {
		opts.Projects = &fakeProjects{names: map[string]bool{"std": true, "team-a": true}}
	}
	s, err := New(client, fixedEmbedder{}, retriever, opts)
	if err != nil {
		t.Fatal(err)
	}
	return s.Routes(), calls
}

func search(h http.Handler, params url.Values) *httptest.ResponseRecorder {
	w := httptest.NewRecorder()
	h.ServeHTTP(w, newRequest(http.MethodGet, "/v1/search?"+params.Encode(), nil))
	return w
}

// searchBody decodes a 200 search answer into its top-level fields and
// its hits, and fails the test on any other answer.
func searchBody(t *testing.T, w *httptest.ResponseRecorder) (map[string]json.RawMessage, []map[string]any) {
	t.Helper()
	if w.Code != http.StatusOK {
		t.Fatalf("status = %d, body %q; want 200", w.Code, w.Body)
	}
	if ct := w.Header().Get("Content-Type"); ct != "application/json" {
		t.Fatalf("Content-Type = %q, want application/json", ct)
	}
	var body map[string]json.RawMessage
	if err := json.Unmarshal(w.Body.Bytes(), &body); err != nil {
		t.Fatalf("decode %q: %v", w.Body, err)
	}
	var hits []map[string]any
	if err := json.Unmarshal(body["hits"], &hits); err != nil {
		t.Fatalf("hits %s: %v", body["hits"], err)
	}
	return body, hits
}

func TestSearchReturnsHits(t *testing.T) {
	h, _ := searchServer(t, &chunkStore{chunks: testChunks}, Options{})

	body, hits := searchBody(t, search(h, url.Values{"q": {"how do I lock a mutex"}, "k": {"3"}}))
	if got := slices.Sorted(maps.Keys(body)); !slices.Equal(got, []string{"hits", "refused"}) {
		t.Errorf("fields = %v, want hits and refused (project and not_indexed only with a project)", got)
	}
	if string(body["refused"]) != "false" {
		t.Errorf("refused = %s, want false", body["refused"])
	}
	if len(hits) != 3 {
		t.Fatalf("got %d hits, want k=3", len(hits))
	}
	for _, hit := range hits {
		if got := slices.Sorted(maps.Keys(hit)); !slices.Equal(got, []string{"chunk_id", "score", "source", "text"}) {
			t.Errorf("hit fields = %v, want chunk_id, score, source, text", got)
		}
	}
	first := hits[0]
	if first["source"] != "sync.txt" || first["chunk_id"] != "sync.txt#0" || first["text"] != "func (m *Mutex) Lock()" {
		t.Errorf("first hit = %v, want the sync.txt#0 chunk", first)
	}
	// The stored score is a float32: 0.9, not its float64 widening
	// 0.8999999761581421.
	if !strings.Contains(string(body["hits"]), `"score":0.9,`) {
		t.Errorf("hits = %s, want the first score written as 0.9", body["hits"])
	}
	for i := 1; i < len(hits); i++ {
		if hits[i-1]["score"].(float64) < hits[i]["score"].(float64) {
			t.Errorf("scores not in descending order: %v", hits)
		}
	}

	if _, hits := searchBody(t, search(h, url.Values{"q": {"how do I lock a mutex"}})); len(hits) != 5 {
		t.Errorf("without k: %d hits, want the default 5", len(hits))
	}
}

// The floor gates the question: when even the best hit is below it, the
// answer is a refusal with an empty list, not null.
func TestSearchRefusesBelowFloor(t *testing.T) {
	h, _ := searchServer(t, &chunkStore{chunks: []chunk{{"std", "os.txt", "os.txt#1", "func Exit(code int)", 0.3, nil}}}, Options{})
	w := search(h, url.Values{"q": {"what is the weather"}})
	body, hits := searchBody(t, w)
	if string(body["refused"]) != "true" || len(hits) != 0 || !strings.Contains(w.Body.String(), `"hits":[]`) {
		t.Fatalf("body = %s, want refused true and hits []", w.Body)
	}
}

func TestSearchInProject(t *testing.T) {
	ps := &fakeProjects{
		names:  map[string]bool{"std": true, "team-a": true},
		counts: map[string]projects.Counts{"team-a": {Sources: 3, NotIndexed: 2}},
	}
	h, _ := searchServer(t, &chunkStore{chunks: testChunks}, Options{Projects: ps})

	body, hits := searchBody(t, search(h, url.Values{"q": {"retry with backoff"}, "project": {"team-a"}}))
	if string(body["project"]) != `"team-a"` || string(body["not_indexed"]) != "2" {
		t.Errorf("project = %s, not_indexed = %s; want \"team-a\" and 2", body["project"], body["not_indexed"])
	}
	if len(hits) != 2 {
		t.Fatalf("got %d hits, want team-a's 2 chunks: %v", len(hits), hits)
	}
	for _, hit := range hits {
		if hit["source"] != "acme.txt" {
			t.Errorf("hit from %v, want only team-a's acme.txt", hit["source"])
		}
	}

	// A project with nothing waiting still says so: 0, not a missing field.
	if body, _ := searchBody(t, search(h, url.Values{"q": {"lock"}, "project": {"std"}})); string(body["not_indexed"]) != "0" {
		t.Errorf("std: not_indexed = %q, want 0", body["not_indexed"])
	}
}

func TestSearchUnknownProjectIs404(t *testing.T) {
	h, _ := searchServer(t, &chunkStore{chunks: testChunks}, Options{})
	w := search(h, url.Values{"q": {"lock"}, "project": {"nope"}})
	if w.Code != http.StatusNotFound || w.Body.String() != "project not found\n" {
		t.Fatalf("status = %d, body %q; want 404 project not found", w.Code, w.Body)
	}
}

func TestSearchRejectsBadParams(t *testing.T) {
	h, _ := searchServer(t, &chunkStore{chunks: testChunks}, Options{})
	for _, params := range []url.Values{
		{},
		{"q": {"   "}},
		{"q": {strings.Repeat("a", 2049)}},
		{"q": {"\xff"}},
		{"q": {"x"}, "k": {"0"}},
		{"q": {"x"}, "k": {"21"}},
		{"q": {"x"}, "k": {"abc"}},
		{"q": {"x"}, "k": {""}},
		{"q": {"x"}, "project": {""}},
		{"q": {"x"}, "project": {"../x"}},
	} {
		if w := search(h, params); w.Code != http.StatusBadRequest {
			t.Errorf("%q: status %d, want 400", params.Encode(), w.Code)
		}
	}
	// The limits themselves pass; q is measured after trimming.
	for _, params := range []url.Values{
		{"q": {" " + strings.Repeat("a", 2048) + " "}},
		{"q": {"x"}, "k": {"1"}},
		{"q": {"x"}, "k": {"20"}},
	} {
		if w := search(h, params); w.Code != http.StatusOK {
			t.Errorf("%.40q: status %d, want 200", params.Encode(), w.Code)
		}
	}
}

// A query can name private code: the info line has only its length.
func TestSearchLogsQueryOnlyAtDebug(t *testing.T) {
	const query = "acme internal billing client retry"
	for _, level := range []slog.Level{slog.LevelInfo, slog.LevelDebug} {
		logger, buf := captureLogs(level)
		h, _ := searchServer(t, &chunkStore{chunks: testChunks}, Options{Logger: logger})
		searchBody(t, search(h, url.Values{"q": {query}, "project": {"std"}, "k": {"3"}}))

		recs := withMsg(records(t, buf), "search")
		if len(recs) != 1 {
			t.Fatalf("%v: %d search lines, want 1: %s", level, len(recs), buf)
		}
		rec := recs[0]
		if rec["level"] != "INFO" || rec["query_len"] != float64(len(query)) || rec["project"] != "std" ||
			rec["k"] != float64(3) || rec["hits"] != float64(3) || rec["refused"] != false {
			t.Errorf("%v: search line = %v", level, rec)
		}
		if logged := strings.Contains(buf.String(), query); logged != (level == slog.LevelDebug) {
			t.Errorf("%v: query text in the log = %v, want it only at debug", level, logged)
		}
	}
}

func TestSearchWithoutDatabaseIs503(t *testing.T) {
	h := newTestServer(t, "", Options{HTTPAddr: loopbackAddr}).Routes()
	if w := search(h, url.Values{"q": {"lock"}}); w.Code != http.StatusServiceUnavailable {
		t.Fatalf("status = %d, want 503", w.Code)
	}
}

// The client gets a generic message; the cause (here a host name) goes
// to the log.
func TestSearchErrorIs500(t *testing.T) {
	logger, buf := captureLogs(slog.LevelInfo)
	h, _ := searchServer(t, &chunkStore{err: errors.New("dial tcp db.internal:5432: connection refused")}, Options{Logger: logger})
	w := search(h, url.Values{"q": {"lock"}})
	if w.Code != http.StatusInternalServerError || strings.Contains(w.Body.String(), "db.internal") {
		t.Fatalf("status = %d, body %q; want a generic 500", w.Code, w.Body)
	}
	if !strings.Contains(buf.String(), "db.internal") {
		t.Errorf("the cause is not in the log: %s", buf)
	}
}

// One question has no assistant turn, so the rewriter returns it as it
// is: a search costs no chat-model call.
func TestSearchMakesNoModelCall(t *testing.T) {
	h, calls := searchServer(t, &chunkStore{chunks: testChunks}, Options{})
	searchBody(t, search(h, url.Values{"q": {"how do I lock a mutex"}}))
	if n := calls.Load(); n != 0 {
		t.Fatalf("chat model got %d calls, want 0", n)
	}
}

// A hung embedder or database must not hold a search open forever: the
// chat timeout bounds retrieval here too.
func TestSearchStopsAtChatTimeout(t *testing.T) {
	h, _ := searchServer(t, &chunkStore{block: true}, Options{ChatTimeout: 50 * time.Millisecond})
	ctx, cancel := context.WithTimeout(context.Background(), 3*time.Second)
	defer cancel()
	r := newRequest(http.MethodGet, "/v1/search?q=lock", nil).WithContext(ctx)
	w := httptest.NewRecorder()
	start := time.Now()
	h.ServeHTTP(w, r)
	if took := time.Since(start); took > time.Second || w.Code != http.StatusInternalServerError {
		t.Fatalf("status %d after %v, want 500 soon after the 50ms timeout", w.Code, took)
	}
}

// A pushed package's hit says which module, version and package it comes
// from. A file's hit has no such fields (TestSearchReturnsHits).
func TestSearchHitsCarryPackageFields(t *testing.T) {
	const name = "example.com/m@v1.2.3/sub"
	h, _ := searchServer(t, &chunkStore{chunks: []chunk{{"team-a", name, name + "#0", "func Frob()", 0.9,
		map[string]string{"module": "example.com/m", "version": "v1.2.3", "package": "example.com/m/sub"}}}}, Options{})
	_, hits := searchBody(t, search(h, url.Values{"q": {"frob"}}))
	if len(hits) != 1 {
		t.Fatalf("got %d hits, want 1", len(hits))
	}
	hit := hits[0]
	if hit["source"] != name || hit["module"] != "example.com/m" || hit["version"] != "v1.2.3" || hit["package"] != "example.com/m/sub" {
		t.Errorf("hit = %v, want the package's fields", hit)
	}
}

// Search needs only the embedding model: turning chat off changes nothing
// for /v1/search or MCP.
func TestSearchWorksWhenChatIsOff(t *testing.T) {
	h, calls := searchServer(t, &chunkStore{chunks: testChunks}, Options{ChatDisabled: true})
	if _, hits := searchBody(t, search(h, url.Values{"q": {"lock"}, "project": {"std"}})); len(hits) == 0 {
		t.Error("/v1/search found nothing")
	}
	if text, isError := callSearch(t, mcpConnect(t, h, "/mcp/std"), map[string]any{"query": "lock"}); isError || len(hitSources(text)) == 0 {
		t.Errorf("MCP: error %v, text %q; want hits", isError, text)
	}
	if n := calls.Load(); n != 0 {
		t.Errorf("the chat model got %d calls, want none", n)
	}
}
