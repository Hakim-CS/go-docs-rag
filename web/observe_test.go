package web

import (
	"bytes"
	"encoding/json"
	"errors"
	"fmt"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"regexp"
	"strings"
	"sync"
	"testing"
)

// logBuffer collects log output; server goroutines may write while a
// test reads.
type logBuffer struct {
	mu sync.Mutex
	b  bytes.Buffer
}

func (l *logBuffer) Write(p []byte) (int, error) {
	l.mu.Lock()
	defer l.mu.Unlock()
	return l.b.Write(p)
}

func (l *logBuffer) String() string {
	l.mu.Lock()
	defer l.mu.Unlock()
	return l.b.String()
}

func captureLogs(level slog.Level) (*slog.Logger, *logBuffer) {
	buf := &logBuffer{}
	return slog.New(slog.NewJSONHandler(buf, &slog.HandlerOptions{Level: level})), buf
}

// records parses every line of buf as one JSON object, and fails the test
// on a line that isn't one.
func records(t *testing.T, buf *logBuffer) []map[string]any {
	t.Helper()
	var out []map[string]any
	for line := range strings.Lines(buf.String()) {
		var rec map[string]any
		if err := json.Unmarshal([]byte(line), &rec); err != nil {
			t.Fatalf("log line is not one JSON object: %q", line)
		}
		out = append(out, rec)
	}
	return out
}

func withMsg(recs []map[string]any, msg string) []map[string]any {
	var out []map[string]any
	for _, rec := range recs {
		if rec["msg"] == msg {
			out = append(out, rec)
		}
	}
	return out
}

var generatedID = regexp.MustCompile(`^[0-9a-f]{32}$`)

func TestRequestIDIsGeneratedAndEchoed(t *testing.T) {
	h := newTestServer(t, "", Options{}).Routes()
	seen := map[string]bool{}
	for range 2 {
		w := httptest.NewRecorder()
		h.ServeHTTP(w, httptest.NewRequest(http.MethodGet, "/healthz", nil))
		id := w.Header().Get("X-Request-Id")
		if !generatedID.MatchString(id) {
			t.Fatalf("X-Request-Id = %q, want 32 hex characters", id)
		}
		if seen[id] {
			t.Fatalf("request ID %s given twice", id)
		}
		seen[id] = true
	}
}

// A client's ID is kept, so its logs and ours can be joined, but only
// when it is short and plain: anything else could forge or split a log
// line.
func TestRequestIDFromClientIsKeptOnlyWhenSafe(t *testing.T) {
	h := newTestServer(t, "", Options{}).Routes()
	safe := strings.Repeat("aZ09._:-", 8) // 64 characters
	cases := []struct {
		name, id string
		kept     bool
	}{
		{"64 safe characters", safe, true},
		{"65 characters", safe + "a", false},
		{"space", "abc def", false},
		{"newline", "abc\n{\"level\":\"ERROR\"}", false},
		{"quote", `abc"`, false},
		{"empty", "", false},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			r := httptest.NewRequest(http.MethodGet, "/healthz", nil)
			r.Header.Set("X-Request-Id", c.id)
			w := httptest.NewRecorder()
			h.ServeHTTP(w, r)
			got := w.Header().Get("X-Request-Id")
			if c.kept && got != c.id {
				t.Fatalf("X-Request-Id = %q, want the client's %q", got, c.id)
			}
			if !c.kept && !generatedID.MatchString(got) {
				t.Fatalf("X-Request-Id = %q, want a new 32-hex ID instead of %q", got, c.id)
			}
		})
	}
}

// One line per request with what an operator needs, and nothing that
// could be a secret: the query string can name private code, and the
// Authorization header is a key.
func TestAccessLogHasRouteStatusAndNoQuery(t *testing.T) {
	logger, buf := captureLogs(slog.LevelDebug)
	h := newTestServer(t, "", Options{Logger: logger}).Routes()
	r := httptest.NewRequest(http.MethodGet, "/chat?q=secret-name", nil)
	r.Header.Set("Authorization", "Bearer secret-key")
	r.RemoteAddr = "192.0.2.7:4321"
	w := httptest.NewRecorder()
	h.ServeHTTP(w, r)

	if out := buf.String(); strings.Contains(out, "secret-name") || strings.Contains(out, "secret-key") {
		t.Fatalf("the log has the query or the key:\n%s", out)
	}
	lines := withMsg(records(t, buf), "http request")
	if len(lines) != 1 {
		t.Fatalf("%d access lines, want 1:\n%s", len(lines), buf)
	}
	rec := lines[0]
	want := map[string]any{
		"level": "INFO", "method": "GET", "route": "/chat", "path": "/chat", "status": float64(200),
		"request_id": w.Header().Get("X-Request-Id"), "remote_addr": "192.0.2.7:4321",
	}
	for k, v := range want {
		if rec[k] != v {
			t.Errorf("%s = %v, want %v", k, rec[k], v)
		}
	}
	if n, _ := rec["bytes"].(float64); n == 0 || n != float64(w.Body.Len()) {
		t.Errorf("bytes = %v, want %d", rec["bytes"], w.Body.Len())
	}
	if _, ok := rec["duration_ms"].(float64); !ok {
		t.Errorf("duration_ms = %v, want a number", rec["duration_ms"])
	}
}

// A path no route matches is logged as "unmatched", not as itself: the
// same value labels the metrics, where every scanned path would
// otherwise become a new series.
func TestAccessLogNamesUnmatchedRoutes(t *testing.T) {
	logger, buf := captureLogs(slog.LevelDebug)
	h := newTestServer(t, "", Options{Logger: logger}).Routes()
	h.ServeHTTP(httptest.NewRecorder(), httptest.NewRequest(http.MethodGet, "/wp-login.php", nil))
	lines := withMsg(records(t, buf), "http request")
	if len(lines) != 1 || lines[0]["route"] != "unmatched" || lines[0]["status"] != float64(404) {
		t.Fatalf("access lines = %v, want one with route unmatched and status 404", lines)
	}
}

// Health probes come every few seconds; at info they would bury the lines
// that matter.
func TestHealthProbesLogAtDebug(t *testing.T) {
	probe := func(level slog.Level) []map[string]any {
		logger, buf := captureLogs(level)
		h := newTestServer(t, "", Options{Logger: logger, Store: newMemStore()}).Routes()
		for _, path := range []string{"/healthz", "/readyz"} {
			h.ServeHTTP(httptest.NewRecorder(), httptest.NewRequest(http.MethodGet, path, nil))
		}
		return records(t, buf)
	}
	// Only the access lines: New logs its access mode at info once.
	if recs := withMsg(probe(slog.LevelInfo), "http request"); len(recs) != 0 {
		t.Fatalf("probes logged at info: %v", recs)
	}
	recs := withMsg(probe(slog.LevelDebug), "http request")
	if len(recs) != 2 || recs[0]["level"] != "DEBUG" || recs[1]["level"] != "DEBUG" {
		t.Fatalf("access lines at debug = %v, want two DEBUG lines", recs)
	}
}

// Every line a handler logs carries the request's ID, so an error can be
// found from the ID a client reports.
func TestErrorLogsCarryRequestID(t *testing.T) {
	logger, buf := captureLogs(slog.LevelDebug)
	store := newMemStore()
	store.pingErr = errors.New("connection refused")
	w := httptest.NewRecorder()
	newTestServer(t, "", Options{Logger: logger, Store: store}).Routes().
		ServeHTTP(w, httptest.NewRequest(http.MethodGet, "/readyz", nil))
	if w.Code != http.StatusServiceUnavailable {
		t.Fatalf("status = %d, want 503", w.Code)
	}
	var errs []map[string]any
	for _, rec := range records(t, buf) {
		if rec["level"] == "ERROR" {
			errs = append(errs, rec)
		}
	}
	id := w.Header().Get("X-Request-Id")
	if len(errs) != 1 || errs[0]["request_id"] != id || !strings.Contains(fmt.Sprint(errs[0]["err"]), "connection refused") {
		t.Fatalf("error lines = %v, want one with request_id %s and the ping error", errs, id)
	}
}

// The chat stream needs http.Flusher. A response writer wrapper that
// hides it turns every chat into "streaming unsupported".
func TestChatStreamFlushesThroughMiddleware(t *testing.T) {
	model := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		w.Header().Set("Content-Type", "text/event-stream")
		for _, part := range []string{"Hel", "lo"} {
			fmt.Fprintf(w, `data: {"id":"c1","object":"chat.completion.chunk","created":0,"model":"m","choices":[{"index":0,"delta":{"content":%q}}]}`+"\n\n", part)
		}
		fmt.Fprint(w, "data: [DONE]\n\n")
	}))
	defer model.Close()

	w := httptest.NewRecorder()
	newTestServer(t, model.URL, Options{HTTPAddr: loopbackAddr}).Routes().
		ServeHTTP(w, chatRequestWith("application/json", `{"messages":[{"role":"user","content":"hi"}]}`))
	body := w.Body.String()
	if w.Code != http.StatusOK || w.Header().Get("Content-Type") != "text/event-stream" ||
		!strings.Contains(body, "event: delta\ndata: \"Hel\"") || !strings.Contains(body, "event: done") {
		t.Fatalf("status = %d, Content-Type = %q, body = %q; want a streamed answer", w.Code, w.Header().Get("Content-Type"), body)
	}
}

// A panic is answered with 500 and logged as one JSON record with the
// request ID: a raw stack trace on stderr would break every log parser
// that reads the stream.
func TestPanicIsLoggedAsOneJSONRecord(t *testing.T) {
	logger, buf := captureLogs(slog.LevelDebug)
	h := newTestServer(t, "", Options{Logger: logger}).
		observe(http.HandlerFunc(func(http.ResponseWriter, *http.Request) { panic("boom") }))
	w := httptest.NewRecorder()
	h.ServeHTTP(w, httptest.NewRequest(http.MethodGet, "/x", nil))
	if w.Code != http.StatusInternalServerError {
		t.Fatalf("status = %d, want 500", w.Code)
	}
	recs := records(t, buf)
	id := w.Header().Get("X-Request-Id")
	panics, access := withMsg(recs, "panic"), withMsg(recs, "http request")
	if len(panics) != 1 || panics[0]["level"] != "ERROR" || panics[0]["request_id"] != id ||
		panics[0]["panic"] != "boom" || !strings.Contains(fmt.Sprint(panics[0]["stack"]), "goroutine") {
		t.Fatalf("panic records = %v, want one ERROR with the request ID, the value and the stack", panics)
	}
	if len(access) != 1 || access[0]["status"] != float64(500) {
		t.Fatalf("access lines = %v, want one with status 500", access)
	}
}

// net/http reports some errors itself, such as failed TLS handshakes.
// They must reach the same JSON log, not plain text on stderr.
func TestHTTPServerErrorsAreLogged(t *testing.T) {
	logger, buf := captureLogs(slog.LevelDebug)
	srv := newHTTPServer("127.0.0.1:0", http.NotFoundHandler(), logger)
	if srv.ErrorLog == nil {
		t.Fatal("http.Server.ErrorLog is nil: net/http would write plain text to stderr")
	}
	srv.ErrorLog.Print("http: TLS handshake error from 192.0.2.1:1234: EOF")
	recs := records(t, buf)
	if len(recs) != 1 || recs[0]["level"] != "ERROR" || !strings.Contains(fmt.Sprint(recs[0]["msg"]), "TLS handshake") {
		t.Fatalf("records = %v, want one ERROR record with the server's message", recs)
	}
}
