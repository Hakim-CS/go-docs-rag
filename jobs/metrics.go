package jobs

import (
	"context"
	"fmt"
	"time"

	"github.com/jackc/pgx/v5/pgxpool"
	"github.com/prometheus/client_golang/prometheus"
)

// statuses are every index_jobs status (migration 0002's CHECK), so one
// with no jobs is reported as 0 instead of being left out.
var statuses = []string{"queued", "running", "done", "failed", "superseded"}

// collectTimeout bounds the count at scrape time: a slow database must
// not hold the scrape open.
const collectTimeout = 2 * time.Second

type collector struct {
	pool *pgxpool.Pool
	desc *prometheus.Desc
}

// NewCollector reports the index_jobs gauge, the jobs by status, counted
// in the database at scrape time: every worker process shares one queue,
// so no process could count it on its own.
func NewCollector(pool *pgxpool.Pool) prometheus.Collector {
	return &collector{pool: pool, desc: prometheus.NewDesc("index_jobs",
		"Index jobs in the database, by status.", []string{"status"}, nil)}
}

func (c *collector) Describe(ch chan<- *prometheus.Desc) { ch <- c.desc }

// Collect sends an error, not zeros, when the count fails: an empty queue
// and an unreachable database must not look the same.
func (c *collector) Collect(ch chan<- prometheus.Metric) {
	ctx, cancel := context.WithTimeout(context.Background(), collectTimeout)
	defer cancel()
	counts, err := c.count(ctx)
	if err != nil {
		ch <- prometheus.NewInvalidMetric(c.desc, fmt.Errorf("count index jobs: %w", err))
		return
	}
	for _, s := range statuses {
		ch <- prometheus.MustNewConstMetric(c.desc, prometheus.GaugeValue, float64(counts[s]), s)
	}
}

func (c *collector) count(ctx context.Context) (map[string]int64, error) {
	rows, err := c.pool.Query(ctx, `SELECT status, count(*) FROM index_jobs GROUP BY status`)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	counts := map[string]int64{}
	for rows.Next() {
		var status string
		var n int64
		if err := rows.Scan(&status, &n); err != nil {
			return nil, err
		}
		counts[status] = n
	}
	return counts, rows.Err()
}
