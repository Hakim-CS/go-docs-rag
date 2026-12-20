package app

import (
	"bytes"
	"context"
	"io"
	"log/slog"
	"net"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/Hakim-CS/go-docs-rag/config"
	"github.com/Hakim-CS/go-docs-rag/db/dbtest"
	"github.com/jackc/pgx/v5"
)

func serveConfig(t *testing.T, addr string) config.Config {
	dir := t.TempDir()
	return config.Config{
		BaseURL: "http://127.0.0.1:1/v1", Model: "m", EmbeddingModel: "e", EmbeddingDim: 3,
		IngestDir: dir + "/in", ProcessedDir: dir + "/out", HTTPAddr: addr,
		ChatTimeout: time.Minute, RateLimitPerMin: 30, Mode: config.ModeServe,
	}
}

// freeAddr returns a loopback address with a port that was free a moment ago.
func freeAddr(t *testing.T) string {
	l, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	addr := l.Addr().String()
	l.Close()
	return addr
}

// Serve mode runs the web server in the foreground, without the REPL,
// until the context is cancelled, and then returns cleanly.
func TestServeRunsUntilCancelled(t *testing.T) {
	addr := freeAddr(t)
	ctx, cancel := context.WithCancel(context.Background())
	done := make(chan error, 1)
	go func() { done <- Run(ctx, serveConfig(t, addr)) }()

	deadline := time.Now().Add(5 * time.Second)
	for {
		resp, err := http.Get("http://" + addr + "/healthz")
		if err == nil {
			resp.Body.Close()
			if resp.StatusCode != http.StatusOK {
				t.Fatalf("/healthz = %d", resp.StatusCode)
			}
			break
		}
		select {
		case err := <-done:
			t.Fatalf("Run returned before cancel: %v", err)
		default:
		}
		if time.Now().After(deadline) {
			t.Fatalf("server never came up: %v", err)
		}
		time.Sleep(20 * time.Millisecond)
	}

	cancel()
	select {
	case err := <-done:
		if err != nil {
			t.Fatalf("Run = %v, want nil after cancel", err)
		}
	case <-time.After(10 * time.Second):
		t.Fatal("Run did not return after cancel")
	}
}

// In serve mode the server is the whole process: if it cannot listen,
// Run must fail instead of idling with nothing to serve.
func TestServeFailsWhenAddressInUse(t *testing.T) {
	l, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	defer l.Close()

	done := make(chan error, 1)
	go func() { done <- Run(context.Background(), serveConfig(t, l.Addr().String())) }()
	select {
	case err := <-done:
		if err == nil {
			t.Fatal("Run = nil, want a listen error")
		}
	case <-time.After(10 * time.Second):
		t.Fatal("Run kept running although the address was taken")
	}
}

// workerConfig is a worker-mode config for dsn; the model endpoints point
// at a closed port, so a claimed job fails instead of being indexed.
func workerConfig(t *testing.T, dsn string) config.Config {
	cfg := serveConfig(t, freeAddr(t))
	cfg.Mode = config.ModeWorker
	cfg.DatabaseURL = dsn
	cfg.IndexWorkers = 1
	cfg.MetricsAddr = freeAddr(t)
	return cfg
}

// A worker replica is only workers and /metrics: no web server, no
// watcher and no seed, which the API replica runs.
func TestWorkerModeServesNoHTTP(t *testing.T) {
	dsn := dbtest.Fresh(t)
	cfg := workerConfig(t, dsn)
	cfg.SeedDir = t.TempDir()
	if err := os.WriteFile(filepath.Join(cfg.SeedDir, "a.txt"), []byte("hello"), 0o644); err != nil {
		t.Fatal(err)
	}
	ctx, cancel := context.WithCancel(context.Background())
	done := make(chan error, 1)
	go func() { done <- Run(ctx, cfg) }()

	// index_jobs is registered once the database is open.
	var body string
	deadline := time.Now().Add(10 * time.Second)
	for !strings.Contains(body, "index_jobs{") {
		select {
		case err := <-done:
			t.Fatalf("Run returned before cancel: %v", err)
		default:
		}
		if time.Now().After(deadline) {
			t.Fatalf("metrics never showed index_jobs; last body:\n%s", body)
		}
		time.Sleep(20 * time.Millisecond)
		if resp, err := http.Get("http://" + cfg.MetricsAddr + "/metrics"); err == nil {
			b, _ := io.ReadAll(resp.Body)
			resp.Body.Close()
			body = string(b)
		}
	}
	for _, m := range []string{"db_pool_max_conns", "index_jobs{status=\"queued\"}", "go_goroutines"} {
		if !strings.Contains(body, m) {
			t.Errorf("metrics have no %s", m)
		}
	}

	if c, err := net.DialTimeout("tcp", cfg.HTTPAddr, time.Second); err == nil {
		c.Close()
		t.Error("HTTP_ADDR accepts connections in worker mode")
	}
	if _, err := os.Stat(cfg.IngestDir); !os.IsNotExist(err) {
		t.Errorf("INGEST_DIR exists (err %v): the watcher ran in worker mode", err)
	}
	time.Sleep(300 * time.Millisecond) // a seed would have queued a.txt by now
	conn, err := pgx.Connect(context.Background(), dsn)
	if err != nil {
		t.Fatal(err)
	}
	defer conn.Close(context.Background())
	var jobs int
	if err := conn.QueryRow(context.Background(), "SELECT count(*) FROM index_jobs").Scan(&jobs); err != nil {
		t.Fatal(err)
	}
	if jobs != 0 {
		t.Errorf("%d index jobs: the seed ran in worker mode", jobs)
	}

	cancel()
	select {
	case err := <-done:
		if err != nil {
			t.Fatalf("Run = %v, want nil after cancel", err)
		}
	case <-time.After(10 * time.Second):
		t.Fatal("Run did not return after cancel")
	}
}

// The chat app runs on without a database; a worker can do nothing
// without one, so it must exit and let its supervisor restart it.
func TestWorkerModeFailsWithoutDatabase(t *testing.T) {
	cfg := workerConfig(t, "postgres://rag:x@127.0.0.1:1/none?connect_timeout=1")
	done := make(chan error, 1)
	go func() { done <- Run(context.Background(), cfg) }()
	select {
	case err := <-done:
		if err == nil {
			t.Fatal("Run = nil, want a database error")
		}
	case <-time.After(10 * time.Second):
		t.Fatal("Run kept running without a database")
	}
}

// UPLOAD_API_KEY is gone. A server that still sets it gets a warning, not
// an open upload route: writes need a key from rag admin create-key.
func TestUploadAPIKeyIsIgnoredWithAWarning(t *testing.T) {
	for _, c := range []struct {
		value string
		warn  bool
	}{{"s3cret", true}, {"", false}} {
		t.Setenv("UPLOAD_API_KEY", c.value)
		var buf bytes.Buffer
		warnRemovedSettings(slog.New(slog.NewJSONHandler(&buf, nil)))
		got := strings.Contains(buf.String(), "UPLOAD_API_KEY is no longer used; create a key with rag admin create-key")
		if got != c.warn || strings.Contains(buf.String(), "s3cret") {
			t.Errorf("UPLOAD_API_KEY=%q: log %q, want warning %v and never the value", c.value, buf.String(), c.warn)
		}
	}
}

// OPENAI_MODEL=none must reach the server: chat answers 503.
func TestServeWithoutChatModel(t *testing.T) {
	addr := freeAddr(t)
	cfg := serveConfig(t, addr)
	cfg.Model = config.ChatOff
	ctx, cancel := context.WithCancel(context.Background())
	done := make(chan error, 1)
	go func() { done <- Run(ctx, cfg) }()
	t.Cleanup(func() {
		cancel()
		if err := <-done; err != nil {
			t.Errorf("Run: %v", err)
		}
	})

	var resp *http.Response
	for deadline := time.Now().Add(5 * time.Second); ; {
		var err error
		resp, err = http.Post("http://"+addr+"/api/chat/stream", "application/json", strings.NewReader(`{"messages":[{"role":"user","content":"hi"}]}`))
		if err == nil {
			break
		}
		if time.Now().After(deadline) {
			t.Fatalf("server not up: %v", err)
		}
		time.Sleep(50 * time.Millisecond)
	}
	resp.Body.Close()
	if resp.StatusCode != http.StatusServiceUnavailable {
		t.Fatalf("chat: status %d, want 503", resp.StatusCode)
	}
}

// The retriever's metrics must reach /metrics: a search through the real
// app is counted there.
func TestSearchMetricsAreServed(t *testing.T) {
	embeddings := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		_, _ = io.WriteString(w, `{"object":"list","model":"e","data":[{"object":"embedding","index":0,"embedding":[1,0,0]}]}`)
	}))
	t.Cleanup(embeddings.Close)
	addr := freeAddr(t)
	cfg := serveConfig(t, addr)
	cfg.DatabaseURL = dbtest.Fresh(t)
	cfg.EmbeddingBaseURL = embeddings.URL + "/v1"
	cfg.MetricsAddr = freeAddr(t)
	ctx, cancel := context.WithCancel(context.Background())
	done := make(chan error, 1)
	go func() { done <- Run(ctx, cfg) }()
	t.Cleanup(func() {
		cancel()
		if err := <-done; err != nil {
			t.Errorf("Run: %v", err)
		}
	})

	var resp *http.Response
	for deadline := time.Now().Add(10 * time.Second); ; {
		var err error
		if resp, err = http.Get("http://" + addr + "/v1/search?q=lock+a+mutex"); err == nil {
			break
		}
		if time.Now().After(deadline) {
			t.Fatalf("server not up: %v", err)
		}
		time.Sleep(50 * time.Millisecond)
	}
	resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		t.Fatalf("search: status %d", resp.StatusCode)
	}

	resp, err := http.Get("http://" + cfg.MetricsAddr + "/metrics")
	if err != nil {
		t.Fatal(err)
	}
	body, _ := io.ReadAll(resp.Body)
	resp.Body.Close()
	for _, want := range []string{
		`search_stage_duration_seconds_count{stage="embed"} 1`,
		`search_stage_duration_seconds_count{stage="db"} 1`,
		`searches_total{result="refused"} 1`,
	} {
		if !strings.Contains(string(body), want) {
			t.Errorf("metrics have no %s", want)
		}
	}
}
