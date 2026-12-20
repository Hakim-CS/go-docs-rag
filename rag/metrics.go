package rag

import (
	"context"
	"errors"
	"fmt"
	"time"

	"github.com/prometheus/client_golang/prometheus"
)

// Stages of a search, and how one ended.
const (
	stageEmbed = "embed" // the embedding model call
	stageDB    = "db"    // the vector query, with the wait for a connection

	resultHits     = "hits"
	resultRefused  = "refused"  // nothing reached the floor, or nothing is indexed
	resultError    = "error"    // a timeout too
	resultCanceled = "canceled" // the client went away
)

// Metrics split a search's time into its stages, so a slow search shows
// whether the model or the database is slow. One value serves every
// retriever of a process (a registry takes each metric once); a nil
// *Metrics records nothing, as in the eval.
type Metrics struct {
	stage    *prometheus.HistogramVec
	searches *prometheus.CounterVec
}

// NewMetrics registers the search metrics on reg.
func NewMetrics(reg prometheus.Registerer) (*Metrics, error) {
	m := &Metrics{
		stage: prometheus.NewHistogramVec(prometheus.HistogramOpts{
			Name:    "search_stage_duration_seconds",
			Help:    "Time of one search stage: embed (the model call) or db (the vector query, with the wait for a connection). Failed stages count too.",
			Buckets: []float64{.001, .0025, .005, .01, .025, .05, .1, .25, .5, 1, 2.5, 5, 10},
		}, []string{"stage"}),
		searches: prometheus.NewCounterVec(prometheus.CounterOpts{
			Name: "searches_total",
			Help: "Searches by result: hits, refused (nothing reached the floor), error (a timeout too) or canceled (the client went away).",
		}, []string{"result"}),
	}
	for _, c := range []prometheus.Collector{m.stage, m.searches} {
		if err := reg.Register(c); err != nil {
			return nil, fmt.Errorf("register search metrics: %w", err)
		}
	}
	// Every series exists from the start, so a rate is defined before the
	// first search and a missing one is a 0, not a gap.
	for _, s := range []string{stageEmbed, stageDB} {
		m.stage.WithLabelValues(s)
	}
	for _, r := range []string{resultHits, resultRefused, resultError, resultCanceled} {
		m.searches.WithLabelValues(r)
	}
	return m, nil
}

// observe records the time since start for stage.
func (m *Metrics) observe(stage string, start time.Time) {
	if m != nil {
		m.stage.WithLabelValues(stage).Observe(time.Since(start).Seconds())
	}
}

// searched counts a search that returned hits results and err.
func (m *Metrics) searched(ctx context.Context, hits int, err error) {
	if m == nil {
		return
	}
	result := resultHits
	switch {
	case err != nil && errors.Is(ctx.Err(), context.Canceled):
		result = resultCanceled
	case err != nil:
		result = resultError
	case hits == 0:
		result = resultRefused
	}
	m.searches.WithLabelValues(result).Inc()
}
