package db

import (
	"context"
	"testing"
	"time"

	"github.com/Hakim-CS/go-docs-rag/db/dbtest"
	"github.com/jackc/pgx/v5/pgxpool"
	"github.com/prometheus/client_golang/prometheus"
)

// poolMetrics gathers c and returns each metric's single value by name.
func poolMetrics(t *testing.T, c prometheus.Collector) map[string]float64 {
	t.Helper()
	reg := prometheus.NewRegistry()
	reg.MustRegister(c)
	families, err := reg.Gather()
	if err != nil {
		t.Fatal(err)
	}
	out := map[string]float64{}
	for _, f := range families {
		m := f.GetMetric()[0]
		if m.Counter != nil {
			out[f.GetName()] = m.GetCounter().GetValue()
		} else {
			out[f.GetName()] = m.GetGauge().GetValue()
		}
	}
	return out
}

// The pool's numbers come from pgxpool.Stat. The wait counter grows while
// a caller waits for a connection: one being opened, or, the sign of a
// pool too small, one coming back from another caller.
func TestPoolCollectorReportsConnections(t *testing.T) {
	ctx := context.Background()
	cfg, err := pgxpool.ParseConfig(dbtest.Fresh(t))
	if err != nil {
		t.Fatal(err)
	}
	cfg.MaxConns = 2
	pool, err := pgxpool.NewWithConfig(ctx, cfg)
	if err != nil {
		t.Fatal(err)
	}
	defer pool.Close()
	c := NewPoolCollector(pool)

	held, err := pool.Acquire(ctx)
	if err != nil {
		t.Fatal(err)
	}
	defer held.Release() // before pool.Close, which waits for it
	m := poolMetrics(t, c)
	if m["db_pool_acquired_conns"] != 1 || m["db_pool_max_conns"] != 2 || m["db_pool_total_conns"] != 1 || m["db_pool_idle_conns"] != 0 {
		t.Fatalf("one held connection: %v", m)
	}
	before := m["db_pool_acquire_wait_seconds_total"] // opening the first connection

	second, err := pool.Acquire(ctx)
	if err != nil {
		t.Fatal(err)
	}
	// The pool is full: this Acquire waits until a connection comes back.
	waited := make(chan error, 1)
	go func() {
		c, err := pool.Acquire(ctx)
		if err == nil {
			c.Release()
		}
		waited <- err
	}()
	time.Sleep(100 * time.Millisecond)
	second.Release()
	if err := <-waited; err != nil {
		t.Fatal(err)
	}

	m = poolMetrics(t, c)
	if w := m["db_pool_acquire_wait_seconds_total"] - before; w < 0.09 {
		t.Fatalf("wait grew by %v s during a 100 ms wait for a full pool", w)
	}
	if m["db_pool_acquired_conns"] != 1 || m["db_pool_idle_conns"] != 1 || m["db_pool_total_conns"] != 2 {
		t.Fatalf("one held, one back in the pool: %v", m)
	}
}
