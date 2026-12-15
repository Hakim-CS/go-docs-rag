package main

import (
	"context"
	"encoding/json"
	"github.com/Hakim-CS/go-docs-rag/db"
	"github.com/Hakim-CS/go-docs-rag/db/dbtest"
	"github.com/Hakim-CS/go-docs-rag/projects"
	"github.com/Hakim-CS/go-docs-rag/rag"
	"github.com/Hakim-CS/go-docs-rag/vector"
	"github.com/Hakim-CS/go-docs-rag/vector/pgvector"
	"math"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"
)

func TestJudgeAndScore(t *testing.T) {
	cases := []Case{
		{Question: "a", Source: "sync.txt", Contains: "WaitGroup"},
		{Question: "b", Source: "io.txt", Contains: "EOF"},
		{Question: "c", Source: "os.txt", Contains: "Getenv"},
		{Question: "out of scope"},
		{Question: "also out of scope"},
	}
	hits := [][]rag.SearchResult{
		{{Source: "sync.txt", Content: "a waitgroup waits"}},                     // rank 1 (case-insensitive)
		{{Source: "os.txt", Content: "EOF"}, {Source: "io.txt", Content: "EOF"}}, // wrong source first: rank 2
		{{Source: "os.txt", Content: "Setenv"}},                                  // right file, wrong passage: miss
		nil,                                                                      // abstained
		{{Source: "sync.txt"}},                                                   // answered out of scope
	}
	outs := make([]outcome, len(cases))
	for i := range cases {
		outs[i] = judge(cases[i], hits[i])
	}
	m := score(cases, outs)
	want := Metrics{RecallAt1: 1.0 / 3, RecallAtK: 2.0 / 3, MRR: 1.5 / 3, Abstention: 0.5}
	for name, pair := range map[string][2]float64{
		"recall@1": {m.RecallAt1, want.RecallAt1}, "recall@k": {m.RecallAtK, want.RecallAtK},
		"mrr": {m.MRR, want.MRR}, "abstention": {m.Abstention, want.Abstention},
	} {
		if math.Abs(pair[0]-pair[1]) > 1e-9 {
			t.Errorf("%s = %v, want %v", name, pair[0], pair[1])
		}
	}
}

func writeBaselineFile(t *testing.T, b Baseline) string {
	t.Helper()
	path := filepath.Join(t.TempDir(), "baseline.json")
	data, _ := json.Marshal(b)
	if err := os.WriteFile(path, data, 0o644); err != nil {
		t.Fatal(err)
	}
	return path
}

// One out-of-scope question moves abstention by 1/30, more than the flat
// tolerance, so a different Ollama build could fail CI with no regression.
// The gate lets every metric drop by slackQuestions questions, and no more.
func TestGateToleratesQuestionNoise(t *testing.T) {
	base := Baseline{Metrics: Metrics{RecallAt1: 0.4, RecallAtK: 0.7, MRR: 0.5, Abstention: 0.5}, K: 5, Cases: 147}
	path := writeBaselineFile(t, base)
	const pos, neg = 117, 30

	cur := func(m Metrics) Baseline { b := base; b.Metrics = m; return b }
	abstain := func(refused int) Metrics { m := base.Metrics; m.Abstention = float64(refused) / neg; return m }

	if err := gate(cur(abstain(15-slackQuestions)), path, 0.02, pos, neg); err != nil {
		t.Errorf("losing %d out-of-scope questions should pass: %v", slackQuestions, err)
	}
	if err := gate(cur(abstain(15-slackQuestions-1)), path, 0.02, pos, neg); err == nil {
		t.Errorf("losing %d out-of-scope questions should fail", slackQuestions+1)
	}
	// Recall: one question is under the tolerance, so the flat 0.02 still rules.
	m := base.Metrics
	m.RecallAtK -= 0.03
	if err := gate(cur(m), path, 0.02, pos, neg); err == nil {
		t.Error("a 0.03 recall drop should fail")
	}
}

// A slice is scored on its own questions only, so a keyword-style change can
// be judged where it should help without the rest of the set diluting it.
func TestSliceScoresOnlyItsKind(t *testing.T) {
	cases := []Case{
		{Question: "a", Source: "x.txt", Contains: "x", Kind: kindIdentifier},
		{Question: "b", Source: "x.txt", Contains: "x"},
		{Question: "c", Source: "x.txt", Contains: "x", Kind: kindIdentifier},
	}
	outs := []outcome{{rank: 1}, {rank: 0}, {rank: 0}}
	n, m := slice(cases, outs, kindIdentifier)
	if n != 2 || m.RecallAt1 != 0.5 || m.RecallAtK != 0.5 || m.MRR != 0.5 {
		t.Errorf("slice = %d %+v, want 2 questions at 0.5", n, m)
	}
	if n, _ := slice(cases, outs, "nothing"); n != 0 {
		t.Errorf("unknown kind matched %d questions", n)
	}
}

func TestLoadCasesKindNeedsASource(t *testing.T) {
	path := filepath.Join(t.TempDir(), "g.jsonl")
	write := func(s string) {
		if err := os.WriteFile(path, []byte(s+"\n"), 0o644); err != nil {
			t.Fatal(err)
		}
	}

	write(`{"q":"a","source":"x.txt","contains":"x","kind":"identifier"}`)
	if cs, err := loadCases(path); err != nil || cs[0].Kind != kindIdentifier {
		t.Fatalf("valid identifier case: %v %+v", err, cs)
	}
	write(`{"q":"a","source":"x.txt","contains":"x","kind":"opaque"}`)
	if cs, err := loadCases(path); err != nil || cs[0].Kind != kindOpaque {
		t.Fatalf("valid opaque case: %v %+v", err, cs)
	}
	write(`{"q":"a","kind":"identifier"}`)
	if _, err := loadCases(path); err == nil {
		t.Error("an out-of-scope question cannot be an identifier question")
	}
	write(`{"q":"a","source":"x.txt","contains":"x","kind":"typo"}`)
	if _, err := loadCases(path); err == nil {
		t.Error("an unknown kind should be rejected, so a typo cannot hide a case")
	}
}

// A miss where the right file was retrieved is a ranking problem, not a
// coverage problem; the report counts the two separately.
func TestJudgeMarksRightFileWrongPassage(t *testing.T) {
	c := Case{Question: "q", Source: "os.txt", Contains: "Getenv"}
	o := judge(c, []rag.SearchResult{{Source: "io.txt", Content: "Getenv"}, {Source: "os.txt", Content: "Setenv"}})
	if o.rank != 0 || !o.sourceHit {
		t.Fatalf("rank=%d sourceHit=%v, want 0 and true", o.rank, o.sourceHit)
	}
	if o := judge(c, []rag.SearchResult{{Source: "io.txt", Content: "Getenv"}}); o.sourceHit {
		t.Fatal("sourceHit = true for a wrong-file miss")
	}
}

// The index agrees with an exact scan when both return the same scores in
// the same order. Ties may come back in a different order, so ids are not
// compared.
func TestSameScores(t *testing.T) {
	r := func(scores ...float32) []vector.Result {
		out := make([]vector.Result, len(scores))
		for i, s := range scores {
			out[i] = vector.Result{Score: s}
		}
		return out
	}
	if !sameScores(r(0.9, 0.8), r(0.9, 0.8000001)) {
		t.Error("scores within 1e-6 should agree")
	}
	if sameScores(r(0.9, 0.8), r(0.9, 0.7)) {
		t.Error("a different second score should disagree")
	}
	if sameScores(r(0.9, 0.8), r(0.9)) {
		t.Error("a missing hit should disagree")
	}
}

// stubEmbedder tags each query with its position in questions, and
// stubStore answers with that question's canned hits.
type stubEmbedder struct{ questions []string }

func (stubEmbedder) EmbedDocuments(_ context.Context, texts []string) ([][]float32, error) {
	return make([][]float32, len(texts)), nil
}
func (e stubEmbedder) EmbedQuery(_ context.Context, q string) ([]float32, error) {
	return []float32{float32(slices.Index(e.questions, q))}, nil
}
func (stubEmbedder) Scheme() string { return "stub" }

type stubStore struct{ hits [][]vector.Result }

func (stubStore) ReplaceSource(context.Context, string, []vector.Document) error { return nil }
func (s stubStore) Query(_ context.Context, vec []float32, _ int, _ string) ([]vector.Result, error) {
	return s.hits[int(vec[0])], nil
}
func (stubStore) Ping(context.Context) error { return nil }

// The sweep gates one unfiltered run instead of querying again at every
// floor. That only measures what ships while it agrees with the retriever,
// so check the two against each other at floors on both sides of every score.
func TestGatedMatchesRetrieverAtEveryFloor(t *testing.T) {
	cases := []Case{
		{Question: "strong", Source: "a.txt", Contains: "answer"},
		{Question: "right passage is weak", Source: "a.txt", Contains: "answer"},
		{Question: "out of scope"},
	}
	hit := func(id, source, content string, score float32) vector.Result {
		return vector.Result{
			Document: vector.Document{ID: id, Content: content, Metadata: map[string]string{"source": source}},
			Score:    score,
		}
	}
	store := stubStore{hits: [][]vector.Result{
		{hit("a#0", "a.txt", "the answer", 0.8), hit("b#0", "b.txt", "noise", 0.6)},
		{hit("b#1", "b.txt", "noise", 0.6), hit("a#5", "a.txt", "the answer", 0.5)},
		{hit("c#0", "c.txt", "noise", 0.52)},
	}}
	embedder := stubEmbedder{questions: []string{cases[0].Question, cases[1].Question, cases[2].Question}}
	ctx := context.Background()

	raw, scores, err := runCases(ctx, rag.New(embedder, store, rag.Options{}), cases)
	if err != nil {
		t.Fatal(err)
	}
	for _, floor := range []float64{0, 0.45, 0.51, 0.55, 0.61, 0.7, 0.81} {
		real, _, err := runCases(ctx, rag.New(embedder, store, rag.Options{MinScore: floor}), cases)
		if err != nil {
			t.Fatal(err)
		}
		got := gated(raw, scores, floor)
		for i, want := range real {
			if got[i].rank != want.rank || got[i].hits != want.hits {
				t.Errorf("floor %.2f, %q: gated rank/hits = %d/%d, retriever = %d/%d",
					floor, cases[i].Question, got[i].rank, got[i].hits, want.rank, want.hits)
			}
		}
	}
}

// agreementStore answers Query and QueryExact with one score per project.
// diff[project] names the question index where the index differs from
// the exact scan.
type agreementStore struct {
	diff map[string]int
}

func (s agreementStore) Query(_ context.Context, vec []float32, _ int, project string) ([]vector.Result, error) {
	score := float32(0.9)
	if i, ok := s.diff[project]; ok && i == int(vec[0]) {
		score = 0.5
	}
	return []vector.Result{{Score: score}}, nil
}

func (agreementStore) QueryExact(context.Context, []float32, int, string) ([]vector.Result, error) {
	return []vector.Result{{Score: 0.9}}, nil
}

// countingEmbedder counts EmbedQuery calls.
type countingEmbedder struct {
	stubEmbedder
	calls *int
}

func (e countingEmbedder) EmbedQuery(ctx context.Context, q string) ([]float32, error) {
	*e.calls++
	return e.stubEmbedder.EmbedQuery(ctx, q)
}

// Every scope is checked: the whole index first, then each project, each
// question embedded once.
func TestIndexAgreementCoversEveryScope(t *testing.T) {
	cases := []Case{{Question: "q0"}, {Question: "q1"}}
	var calls int
	embedder := countingEmbedder{stubEmbedder{questions: []string{"q0", "q1"}}, &calls}
	store := agreementStore{diff: map[string]int{"b": 1}}

	got, err := indexAgreement(context.Background(), store, embedder, cases, 5, []string{"a", "b"})
	if err != nil {
		t.Fatal(err)
	}
	want := []scopeAgreement{{Project: "", Agree: 2}, {Project: "a", Agree: 2}, {Project: "b", Agree: 1}}
	if !slices.Equal(got, want) {
		t.Errorf("agreement = %+v, want %+v", got, want)
	}
	if calls != len(cases) {
		t.Errorf("EmbedQuery called %d times, want %d (once per question)", calls, len(cases))
	}
}

// One report row per scope, the whole index first, and a warning naming
// each scope below N / N.
func TestAgreementRowsCoverEveryScope(t *testing.T) {
	rows, warnings := agreementReport(5, 3, []scopeAgreement{{Project: "", Agree: 3}, {Project: "std", Agree: 2}})
	wantRows := []string{
		"| Index matches exact search (top-5 scores), all | 3 / 3 |",
		"| Index matches exact search (top-5 scores), project std | 2 / 3 |",
	}
	if !slices.Equal(rows, wantRows) {
		t.Errorf("rows =\n%s\nwant\n%s", strings.Join(rows, "\n"), strings.Join(wantRows, "\n"))
	}
	if len(warnings) != 1 || !strings.Contains(warnings[0], "project std") || !strings.Contains(warnings[0], "1 question") {
		t.Errorf("warnings = %q, want one naming project std and 1 question", warnings)
	}
}

// flatEmbedder gives every text the same vector.
type flatEmbedder struct{}

func (flatEmbedder) EmbedDocuments(_ context.Context, texts []string) ([][]float32, error) {
	out := make([][]float32, len(texts))
	for i := range out {
		out[i] = []float32{1, 0, 0}
	}
	return out, nil
}
func (flatEmbedder) EmbedQuery(context.Context, string) ([]float32, error) {
	return []float32{1, 0, 0}, nil
}
func (flatEmbedder) Scheme() string { return "flat|" }

// The eval leaves the database as the app's workers would: every source
// indexed, its chunks findable through the project, and no job waiting.
func TestIndexCorpusLeavesEverySourceIndexed(t *testing.T) {
	ctx := context.Background()
	pool, err := db.Open(ctx, dbtest.Fresh(t), 3)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(pool.Close)
	dir := t.TempDir()
	for name, text := range map[string]string{"a.txt": "alpha text", "b.txt": "beta text"} {
		if err := os.WriteFile(filepath.Join(dir, name), []byte(text), 0o600); err != nil {
			t.Fatal(err)
		}
	}
	store := pgvector.New(pool)

	if err := indexCorpus(ctx, dir, "std", pool, flatEmbedder{}); err != nil {
		t.Fatal(err)
	}

	if c, err := projects.New(pool).Counts(ctx, "std"); err != nil || c != (projects.Counts{Sources: 2}) {
		t.Errorf("Counts = %+v, %v; want 2 sources, 0 not indexed", c, err)
	}
	var waiting int
	if err := pool.QueryRow(ctx, `SELECT count(*) FROM index_jobs WHERE status <> 'done'`).Scan(&waiting); err != nil || waiting != 0 {
		t.Errorf("%d jobs not done (%v), want 0", waiting, err)
	}
	hits, err := store.Query(ctx, []float32{1, 0, 0}, 5, "std")
	if err != nil || len(hits) != 2 {
		t.Errorf("Query = %+v, %v; want one chunk per file", hits, err)
	}
}
