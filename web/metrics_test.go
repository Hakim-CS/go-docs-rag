package web

import (
	"context"
	"errors"
	"io"
	"log/slog"
	"net"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/prometheus/client_golang/prometheus"
	"github.com/prometheus/client_golang/prometheus/collectors"
)

// requestSeries returns one "method route code" string per series of
// http_request_duration_seconds in reg.
func requestSeries(t *testing.T, reg *prometheus.Registry) []string {
	t.Helper()
	families, err := reg.Gather()
	if err != nil {
		t.Fatal(err)
	}
	var out []string
	for _, f := range families {
		if f.GetName() != "http_request_duration_seconds" {
			continue
		}
		for _, m := range f.GetMetric() {
			labels := map[string]string{}
			for _, l := range m.GetLabel() {
				labels[l.GetName()] = l.GetValue()
			}
			out = append(out, labels["method"]+" "+labels["route"]+" "+labels["code"])
		}
	}
	slices.Sort(out)
	return out
}

// Random paths (404 scans, every image file) must not each create a
// series: the route label is the chi pattern.
func TestMetricsLabelRequestsByRoutePattern(t *testing.T) {
	dir := t.TempDir()
	for _, name := range []string{"a.png", "b.png"} {
		if err := os.WriteFile(filepath.Join(dir, name), []byte("png"), 0o644); err != nil {
			t.Fatal(err)
		}
	}
	reg := prometheus.NewRegistry()
	h := newTestServer(t, "", Options{Metrics: reg, ImagesDir: dir, HTTPAddr: loopbackAddr}).Routes()
	for _, p := range []string{"/images/a.png", "/images/b.png", "/nope-1", "/nope-2"} {
		h.ServeHTTP(httptest.NewRecorder(), httptest.NewRequest(http.MethodGet, p, nil))
	}
	want := []string{"GET /images/* 200", "GET unmatched 404"}
	if got := requestSeries(t, reg); !slices.Equal(got, want) {
		t.Fatalf("series = %q, want %q", got, want)
	}
}

// The method is client input too: an invented one must not add a series.
func TestMetricsGroupUnknownMethods(t *testing.T) {
	reg := prometheus.NewRegistry()
	h := newTestServer(t, "", Options{Metrics: reg}).Routes()
	for _, m := range []string{"BREW", "X-SCAN-1"} {
		h.ServeHTTP(httptest.NewRecorder(), httptest.NewRequest(m, "/healthz", nil))
	}
	got := requestSeries(t, reg)
	if len(got) != 1 || !strings.HasPrefix(got[0], "other ") {
		t.Fatalf("series = %q, want one with method=other", got)
	}
}

// Metrics are served only on METRICS_ADDR, which compose doesn't publish.
func TestMainRouterHasNoMetricsRoute(t *testing.T) {
	h := newTestServer(t, "", Options{Metrics: prometheus.NewRegistry()}).Routes()
	rec := httptest.NewRecorder()
	h.ServeHTTP(rec, httptest.NewRequest(http.MethodGet, "/metrics", nil))
	if rec.Code != http.StatusNotFound {
		t.Fatalf("GET /metrics on the main router = %d, want 404", rec.Code)
	}
}

// freeAddr returns a loopback address that was free a moment ago.
func freeAddr(t *testing.T) string {
	t.Helper()
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	addr := ln.Addr().String()
	_ = ln.Close()
	return addr
}

func get(t *testing.T, url string) (int, string) {
	t.Helper()
	resp, err := http.Get(url)
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = resp.Body.Close() }()
	body, err := io.ReadAll(resp.Body)
	if err != nil {
		t.Fatal(err)
	}
	return resp.StatusCode, string(body)
}

func TestRunMetricsServesRegistry(t *testing.T) {
	reg := prometheus.NewRegistry()
	reg.MustRegister(collectors.NewGoCollector())
	h := newTestServer(t, "", Options{Metrics: reg}).Routes()
	h.ServeHTTP(httptest.NewRecorder(), httptest.NewRequest(http.MethodGet, "/healthz", nil))

	addr := freeAddr(t)
	ctx, cancel := context.WithCancel(context.Background())
	done := make(chan error, 1)
	go func() { done <- RunMetrics(ctx, addr, reg, nil) }()

	var code int
	var body string
	for deadline := time.Now().Add(5 * time.Second); ; {
		if c, err := net.Dial("tcp", addr); err == nil {
			_ = c.Close()
			code, body = get(t, "http://"+addr+"/metrics")
			break
		}
		if time.Now().After(deadline) {
			t.Fatal("metrics server never listened")
		}
		time.Sleep(10 * time.Millisecond)
	}
	if code != http.StatusOK {
		t.Fatalf("GET /metrics = %d", code)
	}
	for _, s := range []string{"go_goroutines", `http_request_duration_seconds_count{code="200",method="GET",route="/healthz"} 1`, "http_requests_in_flight 0"} {
		if !strings.Contains(body, s) {
			t.Errorf("body lacks %q", s)
		}
	}
	if c, _ := get(t, "http://"+addr+"/chat"); c != http.StatusNotFound {
		t.Errorf("GET /chat on the metrics server = %d, want 404", c)
	}

	cancel()
	select {
	case err := <-done:
		if err != nil {
			t.Fatalf("RunMetrics after cancel = %v, want nil", err)
		}
	case <-time.After(5 * time.Second):
		t.Fatal("RunMetrics did not return after cancel")
	}
}

// brokenCollector fails every Collect, as the queue collector does while
// the database is down.
type brokenCollector struct{ desc *prometheus.Desc }

func (c brokenCollector) Describe(ch chan<- *prometheus.Desc) { ch <- c.desc }
func (c brokenCollector) Collect(ch chan<- prometheus.Metric) {
	ch <- prometheus.NewInvalidMetric(c.desc, errors.New("database down"))
}

// A database outage must not blank the whole page: the pool and HTTP
// metrics are what show the outage. The failing collector's series is
// left out (never reported as 0) and the error is logged.
func TestRunMetricsServesOtherSeriesWhenACollectorFails(t *testing.T) {
	reg := prometheus.NewRegistry()
	up := prometheus.NewGauge(prometheus.GaugeOpts{Name: "still_here", Help: "h"})
	up.Set(1)
	reg.MustRegister(up, brokenCollector{prometheus.NewDesc("broken_total", "h", nil, nil)})
	logger, logs := captureLogs(slog.LevelInfo)
	addr := freeAddr(t)
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	go func() { _ = RunMetrics(ctx, addr, reg, logger) }()

	for deadline := time.Now().Add(5 * time.Second); ; {
		if c, err := net.Dial("tcp", addr); err == nil {
			_ = c.Close()
			break
		}
		if time.Now().After(deadline) {
			t.Fatal("metrics server never listened")
		}
		time.Sleep(10 * time.Millisecond)
	}
	code, body := get(t, "http://"+addr+"/metrics")
	if code != http.StatusOK || !strings.Contains(body, "still_here 1") {
		t.Fatalf("GET /metrics = %d, body:\n%s", code, body)
	}
	if strings.Contains(body, "broken_total") {
		t.Fatalf("the failed series was served:\n%s", body)
	}
	if !strings.Contains(logs.String(), "database down") {
		t.Fatalf("collector error not logged; logs: %s", logs.String())
	}
}
