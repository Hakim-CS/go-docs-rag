package jobs

import (
	"context"
	"maps"
	"testing"

	"github.com/jackc/pgx/v5/pgxpool"
	"github.com/prometheus/client_golang/prometheus"
)

// depth returns the index_jobs gauge by status, and the Gather error.
func depth(c prometheus.Collector) (map[string]float64, error) {
	reg := prometheus.NewRegistry()
	reg.MustRegister(c)
	families, err := reg.Gather()
	out := map[string]float64{}
	for _, f := range families {
		if f.GetName() != "index_jobs" {
			continue
		}
		for _, m := range f.GetMetric() {
			out[m.GetLabel()[0].GetValue()] = m.GetGauge().GetValue()
		}
	}
	return out, err
}

// Every status is reported, 0 included, so an alert on
// index_jobs{status="failed"} > 0 has a series to watch from the start.
func TestQueueCollectorReportsDepthByStatus(t *testing.T) {
	q, pool := newQueue(t)
	enqueue(t, q, "a.txt", "a")
	enqueue(t, q, "b.txt", "b")
	enqueue(t, q, "c.txt", "c")
	mustClaim(t, q, "w1")

	got, err := depth(NewCollector(pool))
	if err != nil {
		t.Fatal(err)
	}
	want := map[string]float64{"queued": 2, "running": 1, "done": 0, "failed": 0, "superseded": 0}
	if !maps.Equal(got, want) {
		t.Fatalf("index_jobs = %v, want %v", got, want)
	}
}

// A database that can't answer must show as a scrape error, never as an
// empty queue.
func TestQueueCollectorReportsErrorNotZero(t *testing.T) {
	pool, err := pgxpool.New(context.Background(), "postgres://rag:x@127.0.0.1:1/none?connect_timeout=1")
	if err != nil {
		t.Fatal(err)
	}
	defer pool.Close()

	got, err := depth(NewCollector(pool))
	if err == nil {
		t.Fatal("Gather succeeded with no database")
	}
	if len(got) != 0 {
		t.Fatalf("index_jobs = %v, want no series", got)
	}
}
