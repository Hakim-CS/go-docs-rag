package rag

import (
	"context"
	"errors"
	"testing"
	"time"

	"github.com/Hakim-CS/go-docs-rag/llm"
	"github.com/Hakim-CS/go-docs-rag/vector"
	"github.com/prometheus/client_golang/prometheus"
)

// slowEmbedder answers after wait, or fails with err; a cancelled or
// expired context ends the wait, as a real HTTP call would.
type slowEmbedder struct {
	wait time.Duration
	err  error
}

func (slowEmbedder) EmbedDocuments(context.Context, []string) ([][]float32, error) { return nil, nil }
func (slowEmbedder) Scheme() string                                                { return "stub" }
func (e slowEmbedder) EmbedQuery(ctx context.Context, _ string) ([]float32, error) {
	select {
	case <-time.After(e.wait):
	case <-ctx.Done():
		return nil, ctx.Err()
	}
	return []float32{1}, e.err
}

type slowStore struct {
	wait time.Duration
	hits []vector.Result
	err  error
}

func (slowStore) ReplaceSource(context.Context, string, []vector.Document) error { return nil }
func (slowStore) Ping(context.Context) error                                     { return nil }
func (s slowStore) Query(ctx context.Context, _ []float32, _ int, _ string) ([]vector.Result, error) {
	select {
	case <-time.After(s.wait):
	case <-ctx.Done():
		return nil, ctx.Err()
	}
	return s.hits, s.err
}

func scored(score float32) []vector.Result {
	return []vector.Result{{Document: vector.Document{ID: "1", Metadata: map[string]string{"source": "a.txt"}}, Score: score}}
}

func ask(q string) []llm.Message { return []llm.Message{{Role: "user", Content: q}} }

func newMetrics(t *testing.T) (*Metrics, *prometheus.Registry) {
	t.Helper()
	reg := prometheus.NewRegistry()
	m, err := NewMetrics(reg)
	if err != nil {
		t.Fatal(err)
	}
	return m, reg
}

// series returns the observation count and sum of a stage, or the value
// of a result counter. A missing series fails the test: every label value
// is created at 0, so dashboards see it before the first search.
func series(t *testing.T, reg *prometheus.Registry, name, label, value string) (float64, float64) {
	t.Helper()
	families, err := reg.Gather()
	if err != nil {
		t.Fatal(err)
	}
	for _, f := range families {
		if f.GetName() != name {
			continue
		}
		for _, m := range f.GetMetric() {
			for _, l := range m.GetLabel() {
				if l.GetName() != label || l.GetValue() != value {
					continue
				}
				if h := m.GetHistogram(); h != nil {
					return float64(h.GetSampleCount()), h.GetSampleSum()
				}
				return m.GetCounter().GetValue(), 0
			}
		}
	}
	t.Fatalf("no series %s{%s=%q}", name, label, value)
	return 0, 0
}

func stage(t *testing.T, reg *prometheus.Registry, s string) (count, seconds float64) {
	t.Helper()
	return series(t, reg, "search_stage_duration_seconds", "stage", s)
}

func searches(t *testing.T, reg *prometheus.Registry, result string) float64 {
	t.Helper()
	n, _ := series(t, reg, "searches_total", "result", result)
	return n
}

func TestSearchRecordsStages(t *testing.T) {
	m, reg := newMetrics(t)
	r := New(slowEmbedder{wait: 50 * time.Millisecond}, slowStore{wait: 5 * time.Millisecond, hits: scored(0.9)}, Options{Metrics: m})
	if _, err := r.Search(context.Background(), ask("lock a mutex")); err != nil {
		t.Fatal(err)
	}
	if n, s := stage(t, reg, "embed"); n != 1 || s < 0.05 {
		t.Errorf("embed: %v observations, %.4f s; want 1, at least 0.05 s", n, s)
	}
	if n, s := stage(t, reg, "db"); n != 1 || s < 0.005 || s >= 0.05 {
		t.Errorf("db: %v observations, %.4f s; want 1, from 0.005 s to under 0.05 s", n, s)
	}
}

// A slow failure is still slow: the stage that failed is recorded, the
// one that never ran is not.
func TestSearchRecordsAFailedStage(t *testing.T) {
	m, reg := newMetrics(t)
	r := New(slowEmbedder{err: errors.New("model down")}, slowStore{hits: scored(0.9)}, Options{Metrics: m})
	if _, err := r.Search(context.Background(), ask("lock a mutex")); err == nil {
		t.Fatal("search succeeded with a failing embedder")
	}
	if n, _ := stage(t, reg, "embed"); n != 1 {
		t.Errorf("embed: %v observations, want 1", n)
	}
	if n, _ := stage(t, reg, "db"); n != 0 {
		t.Errorf("db: %v observations, want 0", n)
	}
	if n := searches(t, reg, "error"); n != 1 {
		t.Errorf("searches{error} = %v, want 1", n)
	}
}

func TestSearchCountsResults(t *testing.T) {
	cancelled, cancel := context.WithCancel(context.Background())
	cancel()
	expired, cancel2 := context.WithTimeout(context.Background(), time.Millisecond)
	defer cancel2()
	<-expired.Done()

	for _, c := range []struct {
		name  string
		ctx   context.Context
		store slowStore
		want  string
	}{
		{"hits", context.Background(), slowStore{hits: scored(0.9)}, "hits"},
		{"below the floor", context.Background(), slowStore{hits: scored(0.1)}, "refused"},
		{"nothing indexed", context.Background(), slowStore{}, "refused"},
		{"store fails", context.Background(), slowStore{err: errors.New("db down")}, "error"},
		{"timeout", expired, slowStore{hits: scored(0.9)}, "error"},
		{"client went away", cancelled, slowStore{hits: scored(0.9)}, "canceled"},
	} {
		m, reg := newMetrics(t)
		r := New(slowEmbedder{wait: time.Millisecond}, c.store, Options{MinScore: 0.5, Metrics: m})
		_, _ = r.Search(c.ctx, ask("lock a mutex"))
		for _, result := range []string{"hits", "refused", "error", "canceled"} {
			want := 0.0
			if result == c.want {
				want = 1
			}
			if n := searches(t, reg, result); n != want {
				t.Errorf("%s: searches{%s} = %v, want %v", c.name, result, n, want)
			}
		}
	}
}

// The web layer searches through WithScope copies; they must record too.
func TestScopedRetrieverKeepsMetrics(t *testing.T) {
	m, reg := newMetrics(t)
	r := New(slowEmbedder{}, slowStore{hits: scored(0.9)}, Options{Metrics: m}).WithScope("std", 3)
	if _, err := r.Search(context.Background(), ask("lock a mutex")); err != nil {
		t.Fatal(err)
	}
	if n, _ := stage(t, reg, "embed"); n != 1 {
		t.Errorf("embed: %v observations, want 1", n)
	}
	if n := searches(t, reg, "hits"); n != 1 {
		t.Errorf("searches{hits} = %v, want 1", n)
	}
}
