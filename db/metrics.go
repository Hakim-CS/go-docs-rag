package db

import (
	"github.com/jackc/pgx/v5/pgxpool"
	"github.com/prometheus/client_golang/prometheus"
)

type poolCollector struct {
	pool                         *pgxpool.Pool
	acquired, idle, total, limit *prometheus.Desc
	wait                         *prometheus.Desc
}

// NewPoolCollector reports the pool's connections from pool.Stat() at
// scrape time. A busy pool shows as db_pool_acquired_conns near
// db_pool_max_conns and a growing db_pool_acquire_wait_seconds_total.
func NewPoolCollector(pool *pgxpool.Pool) prometheus.Collector {
	return &poolCollector{
		pool:     pool,
		acquired: prometheus.NewDesc("db_pool_acquired_conns", "Connections in use.", nil, nil),
		idle:     prometheus.NewDesc("db_pool_idle_conns", "Open connections not in use.", nil, nil),
		total:    prometheus.NewDesc("db_pool_total_conns", "Open connections, in use or idle.", nil, nil),
		limit:    prometheus.NewDesc("db_pool_max_conns", "The pool's connection limit.", nil, nil),
		wait: prometheus.NewDesc("db_pool_acquire_wait_seconds_total",
			"Time callers waited for a connection because none was idle: a new one was opening, or all were in use.", nil, nil),
	}
}

func (c *poolCollector) Describe(ch chan<- *prometheus.Desc) {
	for _, d := range []*prometheus.Desc{c.acquired, c.idle, c.total, c.limit, c.wait} {
		ch <- d
	}
}

func (c *poolCollector) Collect(ch chan<- prometheus.Metric) {
	s := c.pool.Stat()
	ch <- prometheus.MustNewConstMetric(c.acquired, prometheus.GaugeValue, float64(s.AcquiredConns()))
	ch <- prometheus.MustNewConstMetric(c.idle, prometheus.GaugeValue, float64(s.IdleConns()))
	ch <- prometheus.MustNewConstMetric(c.total, prometheus.GaugeValue, float64(s.TotalConns()))
	ch <- prometheus.MustNewConstMetric(c.limit, prometheus.GaugeValue, float64(s.MaxConns()))
	// EmptyAcquireWaitTime, not AcquireDuration: the latter adds up every
	// acquire, also the instant ones from idle connections, so it grows
	// with traffic, not with a shortage.
	ch <- prometheus.MustNewConstMetric(c.wait, prometheus.CounterValue, s.EmptyAcquireWaitTime().Seconds())
}
